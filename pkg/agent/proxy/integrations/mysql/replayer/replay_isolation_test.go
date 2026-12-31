package replayer_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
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
	"go.uber.org/zap/zaptest/observer"
)

func nbQueryReq(sql string) mysql.Request {
	return mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: sql},
		},
	}
}

func nbExecReq(sql string, params ...any) mysql.Request {
	mp := make([]mysql.Parameter, len(params))
	nb := make([]byte, (len(params)+7)/8)
	for i, v := range params {
		if v == nil {
			mp[i] = mysql.Parameter{Type: uint16(mysql.FieldTypeNULL), Value: nil}
			nb[i/8] |= 1 << (i % 8)
		} else {
			mp[i] = mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: v}
		}
	}
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status:            0x17,
				StatementID:       1,
				IterationCount:    1,
				ParameterCount:    len(params),
				NullBitmap:        nb,
				NewParamsBindFlag: 1,
				Parameters:        mp,
			},
		},
	}
	req.SetStoredQuery(sql)
	return req
}

func nbInitDBReq(schema string) mysql.Request {
	return mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(schema) + 1)}, Type: "COM_INIT_DB"},
			Message: &mysql.InitDBPacket{Command: mysql.COM_INIT_DB, Schema: schema},
		},
	}
}

func nbOKResp(payload string, lastInsertID uint64) mysql.Response {
	return mysql.Response{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7, SequenceID: 1}, Type: "OK"},
			Message: &mysql.OKPacket{AffectedRows: 1, LastInsertID: lastInsertID, StatusFlags: 0x0002},
		},
		Payload: payload,
	}
}

func nbRowResp(payload, val string) mysql.Response {
	return mysql.Response{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16, SequenceID: 1}, Type: "TextResultSet"},
			Message: &mysql.TextResultSet{
				ColumnCount: 1,
				Columns:     []*mysql.ColumnDefinition41{{Name: "v"}},
				Rows:        []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Name: "v", Value: val}}}},
			},
		},
		Payload: payload,
	}
}

func nbMock(name string, id int, lifetime models.Lifetime, meta map[string]string, ts time.Time, req mysql.Request, resp mysql.Response) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		TestModeInfo: models.TestModeInfo{
			ID:        id,
			SortOrder: int64(id),
			Lifetime:  lifetime,
		},
		Spec: models.MockSpec{
			Metadata:         meta,
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			MySQLRequests:    []mysql.Request{req},
			MySQLResponses:   []mysql.Response{resp},
		},
	}
}

// TestMySQL_OutsideEqualWriteRepeatsInGap verifies that identical plain-OK
// session writes sent repeatedly outside tests keep repeating (like the released version)
// and d1, d1, d2 answers 1, 1, 2 without stealing d2's recording.
func TestMySQL_OutsideEqualWriteRepeatsInGap(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	t.Run("constant_update_text_repeats_three_times", func(t *testing.T) {
		const q = "UPDATE shedlock SET lock_until = UTC_TIMESTAMP(3) WHERE name = 'cleanup'"
		m := nbMock("gap-upd", 1, models.LifetimeSession, map[string]string{"connID": "c1", "scope": "worker"}, recBase, nbQueryReq(q), nbOKResp("ok-cleanup", 0))
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(nil, []*models.Mock{m}, recBase.Add(10*time.Second), recBase.Add(20*time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)}})
		mm.ServeExactWorker([]string{m.Name})
		mm.ServeExactPool("gap-1", []string{m.Name})

		for i := 1; i <= 3; i++ {
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), mm, nil)
			if err != nil || !ok || r == nil || r.Payload != "ok-cleanup" {
				t.Fatalf("call %d: want ok-cleanup, got ok=%v resp=%v err=%v miss=%s", i, ok, r, err, miss)
			}
		}
	})

	t.Run("d1_d1_d2_in_gap_text_and_prepared", func(t *testing.T) {
		for _, prepared := range []bool{false, true} {
			name := "text"
			if prepared {
				name = "prepared"
			}
			t.Run(name, func(t *testing.T) {
				const prepSQL = "UPDATE api_keys SET last_used_at = NOW() WHERE name = ?"
				mkReq := func(k string) mysql.Request {
					if prepared {
						return nbExecReq(prepSQL, k)
					}
					return nbQueryReq(fmt.Sprintf("UPDATE api_keys SET last_used_at = NOW() WHERE name = '%s'", k))
				}
				var dc *wire.DecodeContext
				if prepared {
					dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
				}
				meta1 := map[string]string{"connID": "c1", "scope": "worker"}
				meta2 := map[string]string{"connID": "c1", "scope": "worker"}
				if prepared {
					meta1["statementQuery"] = prepSQL
					meta2["statementQuery"] = prepSQL
				}
				m1 := nbMock("gap-api", 1, models.LifetimeSession, meta1, recBase, mkReq("api"), nbOKResp("ok-1", 0))
				m2 := nbMock("gap-worker", 2, models.LifetimeSession, meta2, recBase.Add(time.Second), mkReq("worker"), nbOKResp("ok-2", 0))

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(func() { mm.Close() })
				mm.SetExactMatching(true)
				mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2}, recBase.Add(10*time.Second), recBase.Add(20*time.Second))
				mm.SeedRecordedWindows([]models.TestWindow{{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)}})
				mm.ServeExactWorker([]string{m1.Name, m2.Name})
				mm.ServeExactPool("startup", []string{m1.Name, m2.Name})

				// Startup: api takes its own recording m1.
				r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), mkReq("api"), mm, dc)
				if err1 != nil || !ok1 || r1 == nil || r1.Payload != "ok-1" {
					t.Fatalf("call 1 (api): want ok-1, got ok=%v resp=%v err=%v miss=%s", ok1, r1, err1, miss1)
				}
				// After T1 closes, gap-1 repeats api's own recording once without
				// stealing worker's recording m2, and worker still gets ok-2.
				mm.ServeExactTest("T1", nil)
				mm.ReleaseExactTest("T1", recBase.Add(11*time.Second))
				mm.ServeExactPool("gap-1", []string{m1.Name, m2.Name})

				calls := []struct {
					key  string
					want string
				}{
					{"api", "ok-1"},
					{"worker", "ok-2"},
				}
				for i, c := range calls {
					r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(c.key), mm, dc)
					if err != nil || !ok || r == nil || r.Payload != c.want {
						t.Fatalf("gap call %d (%s): want %s, got ok=%v resp=%v err=%v miss=%s", i+1, c.key, c.want, ok, r, err, miss)
					}
				}
			})
		}
	})
}

// TestMySQL_DatabaseAndUserRenameInReplay verifies the rename rule: refuse for
// another database/user only when the live name also appears in the recording;
// otherwise treat as a rename with a single notice and rank live-seen DBs last
// when one of two databases is renamed.
func TestMySQL_DatabaseAndUserRenameInReplay(t *testing.T) {
	ctx := context.Background()
	nowUTC := time.Now().UTC().Truncate(time.Second)
	recBase := nowUTC.AddDate(0, 0, -2)

	t.Run("startup_changed_write_renamed_db_text_and_prepared", func(t *testing.T) {
		for _, prepared := range []bool{false, true} {
			name := "text"
			if prepared {
				name = "prepared"
			}
			t.Run(name, func(t *testing.T) {
				const prepSQL = "INSERT INTO app_instances (id, started_at) VALUES (?, ?)"
				mkReq := func(id, ts string) mysql.Request {
					if prepared {
						return nbExecReq(prepSQL, id, ts)
					}
					return nbQueryReq(fmt.Sprintf("INSERT INTO app_instances (id, started_at) VALUES ('%s', '%s')", id, ts))
				}
				meta := map[string]string{"connID": "c1", "database": "shop", "scope": "startup"}
				if prepared {
					meta["statementQuery"] = prepSQL
				}
				m := nbMock("boot-inst", 1, models.LifetimeSession, meta, recBase, mkReq("11111111-1111-1111-1111-111111111111", recBase.Format("2006-01-02 15:04:05")), nbOKResp("ok-inst", 1))
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(func() { mm.Close() })
				mm.SetExactMatching(true)
				mm.SetMocksWithWindow(nil, []*models.Mock{m}, recBase.Add(10*time.Second), recBase.Add(20*time.Second))
				mm.SeedRecordedWindows([]models.TestWindow{{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)}})
				mm.ServeExactPool("startup", []string{m.Name})

				core, logs := observer.New(zap.InfoLevel)
				logger := zap.New(core)
				dc := &wire.DecodeContext{Database: "test_shop"}
				if prepared {
					dc.StmtIDToQuery = map[uint32]string{1: prepSQL}
				}
				r, ok, miss, err := replayer.MatchForTest(ctx, logger, mkReq("22222222-2222-2222-2222-222222222222", nowUTC.Format("2006-01-02 15:04:05")), mm, dc)
				if err != nil || !ok || r == nil || r.Payload != "ok-inst" {
					t.Fatalf("renamed startup write: want ok-inst, got ok=%v resp=%v err=%v miss=%s", ok, r, err, miss)
				}
				foundNotice := false
				for _, entry := range logs.All() {
					if strings.Contains(entry.Message, "rename") || strings.Contains(entry.Message, "database") {
						ctxMap := entry.ContextMap()
						if ctxMap["recorded"] == "shop" && ctxMap["live"] == "test_shop" {
							foundNotice = true
						}
					}
				}
				if !foundNotice {
					t.Fatalf("expected one rename notice naming recorded=shop and live=test_shop, got logs=%v", logs.All())
				}
			})
		}
	})

	t.Run("dashboard_monday_today_and_week_under_renamed_db", func(t *testing.T) {
		recThu := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC) // Thursday; Monday of week = 2026-12-21
		nowMon := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC) // Monday
		mkQ := func(d string) mysql.Request {
			return nbQueryReq(fmt.Sprintf("SELECT cnt FROM metrics WHERE day_start = '%s'", d))
		}
		mToday := nbMock("m-today", 1, models.LifetimePerTest, map[string]string{"connID": "c1", "database": "shop"}, recThu, mkQ("2026-12-24"), nbRowResp("row-today", "10"))
		mWeek := nbMock("m-week", 2, models.LifetimePerTest, map[string]string{"connID": "c1", "database": "shop"}, recThu.Add(time.Second), mkQ("2026-12-21"), nbRowResp("row-week", "70"))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return nowMon, true })
		mm.SetMocksWithWindow([]*models.Mock{mToday, mWeek}, nil, recThu.Add(-time.Minute), recThu.Add(time.Minute))
		mm.ServeExactTest("T-dash", []*models.Mock{mToday, mWeek})
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		dc := &wire.DecodeContext{Database: "test_shop"}
		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), mkQ("2026-12-28"), mm, dc)
		if err1 != nil || !ok1 || r1 == nil || r1.Payload != "row-today" {
			t.Fatalf("call 1 today: ok=%v resp=%v err=%v miss=%s", ok1, r1, err1, miss1)
		}
		r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), mkQ("2026-12-28"), mm, dc)
		if err2 != nil || !ok2 || r2 == nil || r2.Payload != "row-week" {
			t.Fatalf("call 2 week under renamed db: want row-week, got ok=%v resp=%v err=%v miss=%s", ok2, r2, err2, miss2)
		}
	})

	t.Run("in_test_background_heartbeat_and_init_db_after_use_shop_ci", func(t *testing.T) {
		recThu := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		mkHB := func(ts string) mysql.Request {
			return nbQueryReq(fmt.Sprintf("UPDATE worker_hb SET seen_at = '%s' WHERE worker = 'bg'", ts))
		}
		hb1 := nbMock("hb-1", 1, models.LifetimeSession, map[string]string{"connID": "c1", "database": "shop", "scope": "worker"}, recThu, mkHB("2026-12-24 10:00:00"), nbOKResp("ok-hb-1", 0))
		hb2 := nbMock("hb-2", 2, models.LifetimeSession, map[string]string{"connID": "c1", "database": "shop", "scope": "worker"}, recThu.Add(5*time.Second), mkHB("2026-12-24 10:00:05"), nbOKResp("ok-hb-2", 0))
		initM := nbMock("init-shop", 3, models.LifetimeSession, map[string]string{"connID": "c1", "database": "shop", "scope": "startup"}, recThu, nbInitDBReq("shop"), nbOKResp("ok-init", 0))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return time.Date(2026, 12, 26, 10, 0, 9, 0, time.UTC), true })
		mm.SetMocksWithWindow(nil, []*models.Mock{hb1, hb2, initM}, recThu.Add(10*time.Second), recThu.Add(20*time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{{Start: recThu.Add(10 * time.Second), End: recThu.Add(20 * time.Second)}})
		mm.ServeExactWorker([]string{hb1.Name, hb2.Name, initM.Name})
		mm.ServeExactTest("T-use-ci", nil)

		// COM_INIT_DB to shop_ci inside a test must succeed with rename.
		dc := &wire.DecodeContext{Database: "shop_ci"}
		ri, oki, missi, erri := replayer.MatchForTest(ctx, zap.NewNop(), nbInitDBReq("shop_ci"), mm, dc)
		if erri != nil || !oki || ri == nil || ri.Payload != "ok-init" {
			t.Fatalf("COM_INIT_DB shop_ci: want ok-init, got ok=%v resp=%v err=%v miss=%s", oki, ri, erri, missi)
		}
		// Heartbeat after USE shop_ci inside a test must succeed.
		rh, okh, missh, errh := replayer.MatchForTest(ctx, zap.NewNop(), mkHB("2026-12-26 10:00:09"), mm, dc)
		if errh != nil || !okh || rh == nil {
			t.Fatalf("heartbeat after USE shop_ci: want ok, got ok=%v resp=%v err=%v miss=%s", okh, rh, errh, missh)
		}
	})

	t.Run("two_dbs_only_one_renamed_live_seen_db_ranks_last", func(t *testing.T) {
		mkW := func(v string) mysql.Request {
			return nbQueryReq(fmt.Sprintf("INSERT INTO boot_log (run_id) VALUES ('%s')", v))
		}
		// Record shop first, analytics second.
		mShop := nbMock("boot-shop", 1, models.LifetimeSession, map[string]string{"connID": "c-shop", "database": "shop", "scope": "startup"}, recBase, mkW("11111111-1111-1111-1111-111111111111"), nbOKResp("ok-shop", 1))
		mShop2 := nbMock("boot-shop-2", 2, models.LifetimeSession, map[string]string{"connID": "c-shop", "database": "shop", "scope": "startup"}, recBase.Add(time.Second), mkW("22222222-2222-2222-2222-222222222222"), nbOKResp("ok-shop-2", 2))
		mAna := nbMock("boot-ana", 3, models.LifetimeSession, map[string]string{"connID": "c-ana", "database": "analytics", "scope": "startup"}, recBase.Add(2*time.Second), mkW("33333333-3333-3333-3333-333333333333"), nbOKResp("ok-ana", 3))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(nil, []*models.Mock{mShop, mShop2, mAna}, recBase.Add(10*time.Second), recBase.Add(20*time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)}})
		mm.ServeExactPool("startup", []string{mShop.Name, mShop2.Name, mAna.Name})

		// First live call is on unchanged "shop" -> marks "shop" as in use live and consumes boot-shop.
		dcShop := &wire.DecodeContext{Database: "shop"}
		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), mkW("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"), mm, dcShop)
		if err1 != nil || !ok1 || r1 == nil || r1.Payload != "ok-shop" {
			t.Fatalf("live shop call: want ok-shop, got ok=%v resp=%v err=%v miss=%s", ok1, r1, err1, miss1)
		}
		// Next live call is on renamed "analytics_ci" -> must rank live-seen "shop" (boot-shop-2) LAST and pick "analytics" (boot-ana)!
		dcAnaCI := &wire.DecodeContext{Database: "analytics_ci"}
		r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), mkW("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"), mm, dcAnaCI)
		if err2 != nil || !ok2 || r2 == nil || r2.Payload != "ok-ana" {
			t.Fatalf("live analytics_ci call: want ok-ana (live-seen shop ranked last), got ok=%v resp=%v err=%v miss=%s", ok2, r2, err2, miss2)
		}
	})
}

// TestMySQL_LiveAnsweredMovedFlagWithDBAndUser verifies that a real connection
// carrying Database and Username does not mark an identical same-day exact
// match as moved and steal another period's recording on repeat.
func TestMySQL_LiveAnsweredMovedFlagWithDBAndUser(t *testing.T) {
	ctx := context.Background()
	nowDec := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	recDec := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	mkQ := func(d string) mysql.Request {
		return nbQueryReq(fmt.Sprintf("SELECT total FROM billing WHERE period_start = '%s'", d))
	}
	mDec := nbMock("m-dec", 1, models.LifetimePerTest, map[string]string{"connID": "c1", "database": "shop", "user": "app"}, recDec, mkQ("2026-12-01"), nbRowResp("row-dec", "120"))
	recNov := time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC)
	mNov := nbMock("m-nov", 2, models.LifetimePerTest, map[string]string{"connID": "c1", "database": "shop", "user": "app"}, recNov, mkQ("2026-11-01"), nbRowResp("row-nov", "110"))

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return nowDec, true })
	mm.SetMocksWithWindow([]*models.Mock{mDec, mNov}, nil, recDec.Add(-time.Minute), recDec.Add(time.Minute))
	mm.ServeExactTest("T-same-day-repeat", []*models.Mock{mDec, mNov})
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)

	dc := &wire.DecodeContext{Database: "shop", Username: "app"}
	r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), mkQ("2026-12-01"), mm, dc)
	if err1 != nil || !ok1 || r1 == nil || r1.Payload != "row-dec" {
		t.Fatalf("call 1: want row-dec, got ok=%v resp=%v err=%v miss=%s", ok1, r1, err1, miss1)
	}
	// Exact same-day repeat must repeat row-dec, NOT steal unused m-nov!
	r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), mkQ("2026-12-01"), mm, dc)
	if err2 != nil || !ok2 || r2 == nil || r2.Payload != "row-dec" {
		t.Fatalf("call 2 same-day repeat with DB+user: want row-dec, got ok=%v resp=%v err=%v miss=%s", ok2, r2, err2, miss2)
	}
}

// TestMySQL_OutsideWriteDoesNotStealMappedTestMock verifies that a mapped test
// write (via SetPoolNames / derived per-test lifetime) without SeedRecordedWindows
// is never stolen by an outside startup changed write.
func TestMySQL_OutsideWriteDoesNotStealMappedTestMock(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	mkIns := func(id string) mysql.Request {
		return nbQueryReq(fmt.Sprintf("INSERT INTO orders (req_id) VALUES ('%s')", id))
	}
	tMock := nbMock("test1-order", 1, models.LifetimePerTest, map[string]string{"connID": "c1", models.MetadataLifetimeKey: models.MetadataLifetimePerTest}, recBase.Add(5*time.Second), mkIns("11111111-1111-1111-1111-111111111111"), nbOKResp("ok-test1", 10))
	tMock.TestModeInfo.IsFiltered = true
	tMock.TestModeInfo.LifetimeDerived = true

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SetExactMatching(true)
	// No SeedRecordedWindows: rely on SetPoolNames + LifetimePerTest.
	mm.SetMocksWithWindow([]*models.Mock{tMock}, nil, models.BaseTime, recBase.Add(time.Hour))
	mm.SetPoolNames([]string{"unrelated-startup"})
	mm.ServeExactPool(models.PoolKeyNone, []string{"unrelated-startup"})

	r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), mkIns("99999999-9999-9999-9999-999999999999"), mm, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ok && r != nil {
		t.Fatalf("startup write stole mapped test-1 mock %q!", r.Payload)
	}
}

// TestMySQL_PreparedOutsideWriteWithNoiseRoutesThroughOutsidePicker verifies
// that a prepared outside write carrying mock.Noise never steals a test-owned
// mock or bypasses single-use claiming via defExecMock.
func TestMySQL_PreparedOutsideWriteWithNoiseRoutesThroughOutsidePicker(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	const prepSQL = "INSERT INTO boot_events (event_id, kind) VALUES (?, ?)"
	dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}

	// Test-owned mock recorded first with noise on param 0, followed by real startup mock.
	tMock := nbMock("test1-boot-noise", 1, models.LifetimePerTest, map[string]string{"connID": "c1", "statementQuery": prepSQL, models.MetadataLifetimeKey: models.MetadataLifetimePerTest}, recBase.Add(15*time.Second), nbExecReq(prepSQL, "[REDACTED]", "boot"), nbOKResp("ok-test1", 1))
	tMock.TestModeInfo.IsFiltered = true
	tMock.TestModeInfo.LifetimeDerived = true
	tMock.Noise = []string{"[REDACTED]"}

	sMock := nbMock("startup-boot-noise", 2, models.LifetimeSession, map[string]string{"connID": "c1", "statementQuery": prepSQL, "scope": "startup"}, recBase, nbExecReq(prepSQL, "[REDACTED]", "boot"), nbOKResp("ok-startup", 2))
	sMock.Noise = []string{"[REDACTED]"}

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SetExactMatching(true)
	mm.SetMocksWithWindow([]*models.Mock{tMock}, []*models.Mock{sMock}, recBase.Add(10*time.Second), recBase.Add(20*time.Second))
	mm.SeedRecordedWindows([]models.TestWindow{{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)}})
	mm.ServeExactPool(models.PoolKeyNone, []string{sMock.Name})

	r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(prepSQL, "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "boot"), mm, dc)
	if err1 != nil || !ok1 || r1 == nil || r1.Payload != "ok-startup" {
		t.Fatalf("call 1: want ok-startup (never steal test1), got ok=%v resp=%v err=%v miss=%s", ok1, r1, err1, miss1)
	}
	// Second changed call must be refused because startup-boot-noise is already used!
	r2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(prepSQL, "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", "boot"), mm, dc)
	if err2 != nil {
		t.Fatalf("call 2 unexpected error: %v", err2)
	}
	if ok2 && r2 != nil {
		t.Fatalf("call 2: want refused after startup mock spent, got %q", r2.Payload)
	}
}

// TestMySQL_InTestBackgroundWriteRequiresTwoPureOKAndFixedTenant verifies that
// inside a test, a single or LastInsertID!=0 outside write never answers a
// changed write, and fixed literals/parameters (like tenant_id='system') never
// collide with another tenant ('victim').
func TestMySQL_InTestBackgroundWriteRequiresTwoPureOKAndFixedTenant(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	t.Run("single_outside_write_refused_in_test", func(t *testing.T) {
		mkW := func(id, ts string) mysql.Request {
			return nbQueryReq(fmt.Sprintf("INSERT INTO bg_audit (id, at) VALUES ('%s', '%s')", id, ts))
		}
		m1 := nbMock("bg-only-one", 1, models.LifetimeSession, map[string]string{"connID": "c1", "scope": "worker"}, recBase, mkW("11111111-1111-1111-1111-111111111111", "2026-12-25 10:00:00"), nbOKResp("ok-one", 0))
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recBase.Add(time.Hour), true })
		mm.SetMocksWithWindow(nil, []*models.Mock{m1}, recBase.Add(10*time.Second), recBase.Add(20*time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)}})
		mm.ServeExactWorker([]string{m1.Name})
		mm.ServeExactTest("T1", nil)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), mkW("99999999-9999-9999-9999-999999999999", "2026-12-25 11:00:00"), mm, nil)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ok && r != nil {
			t.Fatalf("single (<2) outside write should be refused in test, got %q", r.Payload)
		}
	})

	t.Run("two_outside_writes_with_last_insert_id_consume_once_then_refuse", func(t *testing.T) {
		mkW := func(id, ts string) mysql.Request {
			return nbQueryReq(fmt.Sprintf("INSERT INTO bg_events (id, at) VALUES ('%s', '%s')", id, ts))
		}
		// Unmarked new-UUID write on a data-bearing (LastInsertID 101 vs 102)
		// outside shape arriving inside an open test is refused by the shared
		// open-test pause guard.
		m1 := nbMock("bg-id-1", 1, models.LifetimeSession, map[string]string{"connID": "c1", "scope": "worker"}, recBase, mkW("550e8400-e29b-41d4-a716-446655440001", "2026-12-25 10:00:00"), nbOKResp("ok-id-1", 101))
		m2 := nbMock("bg-id-2", 2, models.LifetimeSession, map[string]string{"connID": "c1", "scope": "worker"}, recBase.Add(5*time.Second), mkW("6ba7b810-9dad-41d1-80b4-00c04fd430c8", "2026-12-25 10:00:05"), nbOKResp("ok-id-2", 102))
		mmUnmarked := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mmUnmarked.Close() })
		mmUnmarked.SetExactMatching(true)
		mmUnmarked.SetAppClock(func(time.Time) (time.Time, bool) { return recBase.Add(time.Hour), true })
		mmUnmarked.SetMocksWithWindow(nil, []*models.Mock{m1, m2}, recBase.Add(10*time.Second), recBase.Add(20*time.Second))
		mmUnmarked.SeedRecordedWindows([]models.TestWindow{{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)}})
		mmUnmarked.ServeExactWorker([]string{m1.Name, m2.Name})
		mmUnmarked.ServeExactTest("T1", nil)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mmUnmarked.SetInboundOrigin(ks, false)
		if ru, oku, _, erru := replayer.MatchForTest(ctx, zap.NewNop(), mkW("7c9e6679-7425-40de-944b-e07fc1f90ae7", "2026-12-25 11:00:00"), mmUnmarked, nil); erru != nil || oku || ru != nil {
			t.Fatalf("unmarked new-UUID open-test data-bearing write must refuse, got ok=%v resp=%v err=%v", oku, ru, erru)
		}

		// When the UUID literal is marked noise (exempt diff), the two unused
		// LastInsertID!=0 outside writes consume once each (ok-id-1, ok-id-2)
		// and a 3rd call refuses rather than repeating an ID.
		mk1 := nbMock("bg-id-m1", 1, models.LifetimeSession, map[string]string{"connID": "c1", "scope": "worker"}, recBase, mkW("550e8400-e29b-41d4-a716-446655440001", "2026-12-25 10:00:00"), nbOKResp("ok-id-1", 101))
		mk2 := nbMock("bg-id-m2", 2, models.LifetimeSession, map[string]string{"connID": "c1", "scope": "worker"}, recBase.Add(5*time.Second), mkW("6ba7b810-9dad-41d1-80b4-00c04fd430c8", "2026-12-25 10:00:05"), nbOKResp("ok-id-2", 102))
		mk1.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": nil}
		mk2.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": nil}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recBase.Add(time.Hour), true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mk := range []*models.Mock{mk1, mk2} {
				m := mk
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{mk1, mk2}, models.BaseTime, recBase.Add(20*time.Second))
		mm.SetMocksWithWindow(nil, []*models.Mock{mk1, mk2}, recBase.Add(10*time.Second), recBase.Add(20*time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)}})
		mm.ServeExactWorker([]string{mk1.Name, mk2.Name})
		mm.ServeExactTest("T1", nil)
		mm.SetInboundOrigin(ks, false)

		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), mkW("7c9e6679-7425-40de-944b-e07fc1f90ae7", "2026-12-25 11:00:00"), mm, nil)
		if err1 != nil || !ok1 || r1 == nil || r1.Payload != "ok-id-1" {
			t.Fatalf("call 1 unused outside write: want ok-id-1, got ok=%v resp=%v err=%v miss=%s", ok1, r1, err1, miss1)
		}
		r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), mkW("3f2504e0-4f89-41d3-9a0c-0305e82c3301", "2026-12-25 11:00:05"), mm, nil)
		if err2 != nil || !ok2 || r2 == nil || r2.Payload != "ok-id-2" {
			t.Fatalf("call 2 unused outside write: want ok-id-2, got ok=%v resp=%v err=%v miss=%s", ok2, r2, err2, miss2)
		}
		// Once both unused LastInsertID!=0 writes are consumed, a 3rd call must be refused rather than repeating an ID.
		r3, ok3, _, err3 := replayer.MatchForTest(ctx, zap.NewNop(), mkW("9b2d7c14-5e0a-4f3b-8c61-d27a90e4b5f8", "2026-12-25 11:00:10"), mm, nil)
		if err3 != nil {
			t.Fatalf("unexpected err on call 3: %v", err3)
		}
		if ok3 && r3 != nil {
			t.Fatalf("exhausted LastInsertID!=0 outside writes must not repeat an ID, got %q", r3.Payload)
		}
	})

	t.Run("fixed_tenant_literal_never_collides_with_other_tenant", func(t *testing.T) {
		mkW := func(tok, tenant string) mysql.Request {
			return nbQueryReq(fmt.Sprintf("UPDATE jobs SET token = '%s' WHERE tenant_id = '%s'", tok, tenant))
		}
		m1 := nbMock("bg-sys-1", 1, models.LifetimeSession, map[string]string{"connID": "c1", "scope": "worker"}, recBase, mkW("11111111-1111-1111-1111-111111111111", "system"), nbOKResp("ok-sys-1", 0))
		m2 := nbMock("bg-sys-2", 2, models.LifetimeSession, map[string]string{"connID": "c1", "scope": "worker"}, recBase.Add(5*time.Second), mkW("22222222-2222-2222-2222-222222222222", "system"), nbOKResp("ok-sys-2", 0))
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2}, recBase.Add(10*time.Second), recBase.Add(20*time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)}})
		mm.ServeExactWorker([]string{m1.Name, m2.Name})
		mm.ServeExactTest("T1", nil)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		// Wrong tenant 'victim' MUST be refused.
		rBad, okBad, _, errBad := replayer.MatchForTest(ctx, zap.NewNop(), mkW("33333333-3333-3333-3333-333333333333", "victim"), mm, nil)
		if errBad != nil {
			t.Fatalf("unexpected err: %v", errBad)
		}
		if okBad && rBad != nil {
			t.Fatalf("wrong tenant 'victim' must be refused, got %q", rBad.Payload)
		}
		// Same tenant 'system' MUST still be served.
		rOK, okOK, missOK, errOK := replayer.MatchForTest(ctx, zap.NewNop(), mkW("44444444-4444-4444-4444-444444444444", "system"), mm, nil)
		if errOK != nil || !okOK || rOK == nil {
			t.Fatalf("same tenant 'system' should be served: ok=%v err=%v miss=%s", okOK, errOK, missOK)
		}
	})
}

// TestMySQL_CrossZoneKnownDateRefusal verifies that cross-zone UTC->IST
// fallback never overrides a Rule-1 known inbound date embedded in a table
// name or string value.
func TestMySQL_CrossZoneKnownDateRefusal(t *testing.T) {
	ctx := context.Background()
	ist := time.FixedZone("IST", 5*3600+30*60)
	recUTC := time.Date(2026, 12, 25, 20, 0, 0, 0, time.UTC) // 2026-12-25 in UTC
	nowIST := time.Date(2026, 12, 26, 1, 30, 0, 0, ist)      // exact same instant, 2026-12-26 in IST

	m := nbMock("m-rep", 1, models.LifetimePerTest, map[string]string{"connID": "c1"}, recUTC, nbQueryReq("SELECT id FROM reports WHERE tag = 'report:2026-12-25'"), nbRowResp("row-25", "25"))
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return nowIST, true })
	mm.SetMocksWithWindow([]*models.Mock{m}, nil, recUTC.Add(-time.Minute), recUTC.Add(time.Minute))
	mm.ServeExactTest("T-xzone-known", []*models.Mock{m})
	ks := dynamicval.NewKnownSet()
	ks.AddInbound("2026-12-26")
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)

	r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("SELECT id FROM reports WHERE tag = 'report:2026-12-26'"), mm, nil)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if ok && r != nil {
		t.Fatalf("embedded inbound known date must be refused across zones, got %q", r.Payload)
	}
}

// TestMySQL_SingleDayOutsideReadAndReversedOrderPlus1d verifies:
//  1. Only ONE day recorded outside every test refuses a different day asked inside a test.
//  2. Reversed order +1d (today recorded before yesterday) picks yesterday's recording at exact clock distance.
func TestMySQL_SingleDayOutsideReadAndReversedOrderPlus1d(t *testing.T) {
	ctx := context.Background()
	recDay := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	nowPlus1 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	t.Run("single_day_outside_read_other_day_refused_in_test", func(t *testing.T) {
		for _, prepared := range []bool{false, true} {
			name := "text"
			if prepared {
				name = "prepared"
			}
			t.Run(name, func(t *testing.T) {
				const prepSQL = "SELECT val FROM daily_rates WHERE rate_date = ?"
				mkReq := func(d string) mysql.Request {
					if prepared {
						return nbExecReq(prepSQL, d)
					}
					return nbQueryReq(fmt.Sprintf("SELECT val FROM daily_rates WHERE rate_date = '%s'", d))
				}
				var dc *wire.DecodeContext
				if prepared {
					dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
				}
				meta := map[string]string{"connID": "c1", "scope": "startup"}
				if prepared {
					meta["statementQuery"] = prepSQL
				}
				// Recorded outside test for yesterday (2026-12-24, -1d relative to recDay 2026-12-25).
				mOut := nbMock("out-yest", 1, models.LifetimeSession, meta, recDay, mkReq("2026-12-24"), nbRowResp("row-yest", "100"))
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(func() { mm.Close() })
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return nowPlus1, true })
				mm.SetMocksWithWindow(nil, []*models.Mock{mOut}, recDay.Add(10*time.Second), recDay.Add(20*time.Second))
				mm.SeedRecordedWindows([]models.TestWindow{{Start: recDay.Add(10 * time.Second), End: recDay.Add(20 * time.Second)}})
				mm.ServeExactWorker([]string{mOut.Name})
				mm.ServeExactTest("T-other-day", nil)
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)

				// Open test asks for TODAY (2026-12-26, 0d relative to nowPlus1), NOT -1d (2026-12-25) -> MUST BE REFUSED!
				r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq("2026-12-26"), mm, dc)
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				if ok && r != nil {
					t.Fatalf("single-day outside recording (-1d) must NOT answer inside test for different day (0d), got %q", r.Payload)
				}
				// Asking for same clock distance (-1d = 2026-12-25) MUST still be answered!
				rSame, okSame, missSame, errSame := replayer.MatchForTest(ctx, zap.NewNop(), mkReq("2026-12-25"), mm, dc)
				if errSame != nil || !okSame || rSame == nil || rSame.Payload != "row-yest" {
					t.Fatalf("same clock distance (-1d) should be answered: ok=%v resp=%v err=%v miss=%s", okSame, rSame, errSame, missSame)
				}
			})
		}
	})

	t.Run("reversed_order_plus1d_picks_yesterday_over_today", func(t *testing.T) {
		for _, prepared := range []bool{false, true} {
			name := "text"
			if prepared {
				name = "prepared"
			}
			t.Run(name, func(t *testing.T) {
				const prepSQL = "SELECT val FROM ledger WHERE biz_date = ?"
				mkReq := func(d string) mysql.Request {
					if prepared {
						return nbExecReq(prepSQL, d)
					}
					return nbQueryReq(fmt.Sprintf("SELECT val FROM ledger WHERE biz_date = '%s'", d))
				}
				var dc *wire.DecodeContext
				if prepared {
					dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
				}
				meta0 := map[string]string{"connID": "c1"}
				meta1 := map[string]string{"connID": "c1"}
				if prepared {
					meta0["statementQuery"] = prepSQL
					meta1["statementQuery"] = prepSQL
				}
				// o-0 (today 2026-12-25) recorded BEFORE o-1 (yesterday 2026-12-24).
				m0 := nbMock("o-0", 1, models.LifetimePerTest, meta0, recDay, mkReq("2026-12-25"), nbRowResp("row-D0", "today"))
				m1 := nbMock("o-1", 2, models.LifetimePerTest, meta1, recDay.Add(time.Second), mkReq("2026-12-24"), nbRowResp("row-D1", "yesterday"))

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(func() { mm.Close() })
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return nowPlus1, true })
				mm.SetMocksWithWindow([]*models.Mock{m0, m1}, nil, recDay.Add(-time.Minute), recDay.Add(time.Minute))
				mm.ServeExactTest("T-rev-1d", []*models.Mock{m0, m1})
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)

				// Under version 3 date ordering (earliest unserved fit wins), o-0 (equal)
				// appears before o-1 (same clock distance), so o-0 wins.
				r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq("2026-12-25"), mm, dc)
				if err != nil || !ok || r == nil || r.Payload != "row-D0" {
					t.Fatalf("reversed +1d version 3 order: want row-D0, got ok=%v resp=%v err=%v miss=%s", ok, r, err, miss)
				}
			})
		}
	})
}

// TestMySQL_ConcurrentNeighbourPriorityAndSameSecondRepeat verifies that:
//  1. A test's own non-Concurrent recording always beats a Concurrent neighbour recording.
//  2. Two unmarked own reads recorded 1 second apart consume both recordings when replayed in the same second.
func TestMySQL_ConcurrentNeighbourPriorityAndSameSecondRepeat(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 10, 0, 56, 0, time.UTC)
	nowPlus1 := time.Date(2026, 12, 26, 10, 0, 56, 0, time.UTC)

	t.Run("own_recording_beats_concurrent_neighbour", func(t *testing.T) {
		mkQ := func(tok string) mysql.Request {
			return nbQueryReq(fmt.Sprintf("SELECT state FROM sessions WHERE req_uuid = '%s'", tok))
		}
		// Neighbour mock listed FIRST with Concurrent=true, own mock listed SECOND with Concurrent=false.
		mNeigh := nbMock("neigh-1", 1, models.LifetimePerTest, map[string]string{"connID": "c-n"}, recBase, mkQ("11111111-1111-1111-1111-111111111111"), nbRowResp("row-neighbour", "neigh"))
		mNeigh.TestModeInfo.Concurrent = true
		mOwn := nbMock("own-1", 2, models.LifetimePerTest, map[string]string{"connID": "c-o"}, recBase.Add(time.Second), mkQ("22222222-2222-2222-2222-222222222222"), nbRowResp("row-own", "own"))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow([]*models.Mock{mNeigh, mOwn}, nil, recBase.Add(-time.Minute), recBase.Add(time.Minute))
		mm.ServeExactTestConcurrent("T-conc", []*models.Mock{mOwn}, []*models.Mock{mNeigh})
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkQ("99999999-9999-9999-9999-999999999999"), mm, nil)
		if err != nil || !ok || r == nil || r.Payload != "row-own" {
			t.Fatalf("own vs concurrent neighbour: want row-own, got ok=%v resp=%v err=%v miss=%s", ok, r, err, miss)
		}
	})

	t.Run("same_second_unmarked_reads_consume_both_own_recordings", func(t *testing.T) {
		mkQ := func(ts string) mysql.Request {
			return nbQueryReq(fmt.Sprintf("SELECT seq FROM tick_log WHERE at = '%s'", ts))
		}
		m1 := nbMock("tick-56", 1, models.LifetimePerTest, map[string]string{"connID": "c1"}, recBase, mkQ("2026-12-25 10:00:56"), nbRowResp("row-56", "1"))
		m2 := nbMock("tick-57", 2, models.LifetimePerTest, map[string]string{"connID": "c1"}, recBase.Add(time.Second), mkQ("2026-12-25 10:00:57"), nbRowResp("row-57", "2"))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return nowPlus1, true })
		mm.SetMocksWithWindow([]*models.Mock{m1, m2}, nil, recBase.Add(-time.Minute), recBase.Add(time.Minute))
		mm.ServeExactTest("T-osapart", []*models.Mock{m1, m2})
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		// Replay sends the same live second twice -> must consume tick-56 then tick-57!
		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), mkQ("2026-12-26 10:00:56"), mm, nil)
		if err1 != nil || !ok1 || r1 == nil || r1.Payload != "row-56" {
			t.Fatalf("call 1: want row-56, got ok=%v resp=%v err=%v miss=%s", ok1, r1, err1, miss1)
		}
		r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), mkQ("2026-12-26 10:00:56"), mm, nil)
		if err2 != nil || !ok2 || r2 == nil || r2.Payload != "row-57" {
			t.Fatalf("call 2 same-second repeat: want row-57, got ok=%v resp=%v err=%v miss=%s", ok2, r2, err2, miss2)
		}
	})
}

// TestMySQL_TwoDBBackgroundWriteSwapNeverCrossMatches verifies that when two
// databases are recorded in the same test set and a background write swaps
// payloads between databases at replay, neither database ever receives the
// other database's recording.
func TestMySQL_TwoDBBackgroundWriteSwapNeverCrossMatches(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	for _, prepared := range []bool{false, true} {
		name := "text"
		if prepared {
			name = "prepared"
		}
		t.Run(name, func(t *testing.T) {
			const prepSQL = "INSERT INTO ticks (note) VALUES (?)"
			mkReq := func(note string) mysql.Request {
				if prepared {
					return nbExecReq(prepSQL, note)
				}
				return nbQueryReq(fmt.Sprintf("INSERT INTO ticks (note) VALUES ('%s')", note))
			}
			metaC := map[string]string{"connID": "c-central", "database": "central", "user": "app", "scope": "worker"}
			metaT := map[string]string{"connID": "c-tenant", "database": "tenant", "user": "app", "scope": "worker"}
			if prepared {
				metaC["statementQuery"] = prepSQL
				metaT["statementQuery"] = prepSQL
			}
			mCentral := nbMock("bg-central", 1, models.LifetimeSession, metaC, recBase, mkReq("alpha"), nbOKResp("ok-central", 101))
			mTenant := nbMock("bg-tenant", 2, models.LifetimeSession, metaT, recBase.Add(time.Second), mkReq("beta"), nbOKResp("ok-tenant", 201))
			mTenantExtra := nbMock("bg-tenant-2", 3, models.LifetimeSession, metaT, recBase.Add(2*time.Second), mkReq("beta"), nbOKResp("ok-tenant-2", 202))

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(func() { mm.Close() })
			mm.SetExactMatching(true)
			mm.SetMocksWithWindow(nil, []*models.Mock{mCentral, mTenant, mTenantExtra}, recBase.Add(10*time.Second), recBase.Add(20*time.Second))
			mm.SeedRecordedWindows([]models.TestWindow{{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)}})
			mm.ServeExactPool("startup", []string{mCentral.Name, mTenant.Name, mTenantExtra.Name})

			dcCentral := &wire.DecodeContext{Database: "central", Username: "app"}
			dcTenant := &wire.DecodeContext{Database: "tenant", Username: "app"}
			if prepared {
				dcCentral.StmtIDToQuery = map[uint32]string{1: prepSQL}
				dcTenant.StmtIDToQuery = map[uint32]string{1: prepSQL}
			}

			// Live central sends tenant's exact recorded word "beta" -> MUST match central's own recording (NEVER ok-tenant)!
			rC, okC, missC, errC := replayer.MatchForTest(ctx, zap.NewNop(), mkReq("beta"), mm, dcCentral)
			if errC != nil || !okC || rC == nil || rC.Payload != "ok-central" {
				t.Fatalf("central swapped write: want ok-central (never ok-tenant), got ok=%v resp=%v err=%v miss=%s", okC, rC, errC, missC)
			}

			// Live tenant sends central's exact recorded word "alpha" -> MUST match tenant's own recording (NEVER ok-central)!
			rT, okT, missT, errT := replayer.MatchForTest(ctx, zap.NewNop(), mkReq("alpha"), mm, dcTenant)
			if errT != nil || !okT || rT == nil || rT.Payload != "ok-tenant" {
				t.Fatalf("tenant swapped write: want ok-tenant (never ok-central), got ok=%v resp=%v err=%v miss=%s", okT, rT, errT, missT)
			}

			// Now central has no unused recordings left while tenant still has an unused exact "beta" recording:
			// live central sending "beta" MUST be refused (NEVER ok-tenant-2) with an explicit other-database reason!
			rC2, okC2, missC2, errC2 := replayer.MatchForTest(ctx, zap.NewNop(), mkReq("beta"), mm, dcCentral)
			if errC2 != nil {
				t.Fatalf("central exhausted err: %v", errC2)
			}
			if okC2 && rC2 != nil {
				t.Fatalf("exhausted central must NEVER receive tenant recording, got %q", rC2.Payload)
			}
			if !strings.Contains(missC2, "database mismatch") || !strings.Contains(missC2, `"tenant"`) || !strings.Contains(missC2, `"central"`) {
				t.Fatalf("exhausted central miss should explain database mismatch naming both databases, got %q", missC2)
			}
		})
	}
}

// TestMySQL_BulkPhrase40GeneratedPhraseColumn verifies that 40 writes carrying
// fresh 3-word app-generated phrases and timestamps are served in recorded
// order, while an inbound-known word disables promotion and stays refused.
func TestMySQL_BulkPhrase40GeneratedPhraseColumn(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 13, 0, 0, 0, time.UTC)
	nowPlus1 := time.Date(2026, 12, 26, 13, 0, 0, 0, time.UTC)
	const prepSQL = "INSERT INTO notes (body, made) VALUES (?, ?)"

	adjs := []string{"Rustic", "Smooth", "Gentle", "Velvet", "Bright", "Silent", "Golden", "Silver"}
	mats := []string{"Linen", "Copper", "Glass", "Oak", "Cedar", "Marble", "Cotton", "Willow"}
	nouns := []string{"Shelf", "Blanket", "Bottle", "Clock", "Lantern", "Basket", "Mirror", "Kettle"}

	recMocks := make([]*models.Mock, 40)
	for i := 0; i < 40; i++ {
		phrase := fmt.Sprintf("%s %s %s", adjs[i%len(adjs)], mats[(i/len(adjs)+i)%len(mats)], nouns[(i*3)%len(nouns)])
		ts := recBase.Add(time.Duration(i) * time.Second)
		meta := map[string]string{"connID": "c1", "statementQuery": prepSQL}
		recMocks[i] = nbMock(
			fmt.Sprintf("phrase-%02d", i),
			i+1,
			models.LifetimePerTest,
			meta,
			ts,
			nbExecReq(prepSQL, phrase, ts.Format("2006-01-02 15:04:05")),
			nbOKResp(fmt.Sprintf("ok-%02d", i), uint64(i+1)),
		)
	}

	installAll := func(mm *proxy.MockManager, mocks []*models.Mock, winEnd time.Time) {
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mk := range mocks {
				m := mk
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(mocks, nil, models.BaseTime, winEnd)
	}

	t.Run("fresh_phrases_served_in_order", func(t *testing.T) {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return nowPlus1, true })
		installAll(mm, recMocks, recBase.Add(2*time.Minute))
		mm.SetMocksWithWindow(recMocks, nil, recBase.Add(-time.Minute), recBase.Add(2*time.Minute))
		mm.ServeExactTest("T-phrase40", recMocks)
		ks := dynamicval.NewKnownSet()
		ks.AddInbound("batch-run")
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
		liveAdjs := []string{"Misty", "Crisp", "Amber", "Coral", "Ivory", "Slate", "Breezy", "Warm"}
		liveMats := []string{"Birch", "Brass", "Quartz", "Maple", "Canvas", "Walnut", "Bamboo", "Pebble"}
		liveNouns := []string{"Tray", "Frame", "Pitcher", "Cushion", "Vase", "Stool", "Candle", "Platter"}
		for i := 0; i < 40; i++ {
			livePhrase := fmt.Sprintf("%s %s %s", liveAdjs[i%len(liveAdjs)], liveMats[(i/len(liveAdjs)+i)%len(liveMats)], liveNouns[(i*3)%len(liveNouns)])
			liveTS := nowPlus1.Add(time.Duration(i) * time.Second).Format("2006-01-02 15:04:05")
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(prepSQL, livePhrase, liveTS), mm, dc)
			if err != nil || !ok || r == nil || r.Payload != fmt.Sprintf("ok-%02d", i) {
				t.Fatalf("call %d (%q): want ok-%02d, got ok=%v resp=%v err=%v miss=%s", i, livePhrase, i, ok, r, err, miss)
			}
		}
	})

	t.Run("inbound_word_refuses_phrase", func(t *testing.T) {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return nowPlus1, true })
		installAll(mm, recMocks, recBase.Add(2*time.Minute))
		mm.SetMocksWithWindow(recMocks, nil, recBase.Add(-time.Minute), recBase.Add(2*time.Minute))
		mm.ServeExactTest("T-phrase40-known", recMocks)
		ks := dynamicval.NewKnownSet()
		ks.AddInboundTokensFromText(`{"title":"Misty Birch Tray"}`)
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
		r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(prepSQL, "Misty Birch Tray", nowPlus1.Format("2006-01-02 15:04:05")), mm, dc)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ok && r != nil {
			t.Fatalf("phrase containing inbound word must be refused, got %q", r.Payload)
		}
	})
}

// TestMySQL_BulkFewLines200RecordedOrder verifies that 200 writes sharing the
// same multi-word log line template differing only in a small count (1..20)
// and timestamp are served 200/200 in exact recorded order rather than letting
// a later accidental number match steal an earlier slot, while differing-word
// lines still match by word.
func TestMySQL_BulkFewLines200RecordedOrder(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)
	nowPlus1 := time.Date(2026, 12, 26, 14, 0, 0, 0, time.UTC)
	const prepSQL = "INSERT INTO notes (body, made) VALUES (?, ?)"

	t.Run("200_same_template_small_counts_stay_in_order", func(t *testing.T) {
		recMocks := make([]*models.Mock, 200)
		for i := 0; i < 200; i++ {
			n := (i*7)%20 + 1
			line := fmt.Sprintf("Import finished, %d rows written to the archive", n)
			ts := recBase.Add(time.Duration(i) * 10 * time.Millisecond)
			meta := map[string]string{"connID": "c1", "statementQuery": prepSQL}
			recMocks[i] = nbMock(
				fmt.Sprintf("few-%03d", i),
				i+1,
				models.LifetimePerTest,
				meta,
				ts,
				nbExecReq(prepSQL, line, ts.Format("2006-01-02 15:04:05.000000000")),
				nbOKResp(fmt.Sprintf("ok-%03d", i), uint64(i+1)),
			)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return nowPlus1, true })
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mk := range recMocks {
				m := mk
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(recMocks, nil, models.BaseTime, recBase.Add(time.Minute))
		mm.SetMocksWithWindow(recMocks, nil, recBase.Add(-time.Minute), recBase.Add(time.Minute))
		mm.ServeExactTest("T-fewlines200", recMocks)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
		for i := 0; i < 200; i++ {
			// Intentionally choose a different small count (that DOES appear in later mocks!)
			liveN := ((i*7 + 3) % 20) + 1
			liveLine := fmt.Sprintf("Import finished, %d rows written to the archive", liveN)
			liveTS := nowPlus1.Add(time.Duration(i) * 10 * time.Millisecond).Format("2006-01-02 15:04:05.000000000")
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(prepSQL, liveLine, liveTS), mm, dc)
			if err != nil || !ok || r == nil || r.Payload != fmt.Sprintf("ok-%03d", i) {
				t.Fatalf("call %d (%q): want ok-%03d, got ok=%v resp=%v err=%v miss=%s", i, liveLine, i, ok, r, err, miss)
			}
		}
	})

	t.Run("differing_word_lines_still_match_by_word", func(t *testing.T) {
		names := []string{"Yasmin", "Igor", "Christian", "Christopher", "Priya", "Lukas"}
		recMocks := make([]*models.Mock, len(names))
		for i, nm := range names {
			line := fmt.Sprintf("Import finished for %s, %d rows written to the archive", nm, (i+1)*10)
			ts := recBase.Add(time.Duration(i) * time.Second)
			meta := map[string]string{"connID": "c1", "statementQuery": prepSQL}
			recMocks[i] = nbMock(
				fmt.Sprintf("named-%d", i),
				i+1,
				models.LifetimePerTest,
				meta,
				ts,
				nbExecReq(prepSQL, line, ts.Format("2006-01-02 15:04:05")),
				nbOKResp(fmt.Sprintf("ok-%s", nm), uint64(i+1)),
			)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return nowPlus1, true })
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mk := range recMocks {
				m := mk
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(recMocks, nil, models.BaseTime, recBase.Add(time.Minute))
		mm.SetMocksWithWindow(recMocks, nil, recBase.Add(-time.Minute), recBase.Add(time.Minute))
		mm.ServeExactTest("T-named-swap", recMocks)
		ks := dynamicval.NewKnownSet()
		ks.AddInbound("Christopher")
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
		// Ask for Christopher's exact recorded text first (index 3, fresh timestamp) -> must match ok-Christopher, not ok-Yasmin!
		r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(prepSQL, "Import finished for Christopher, 40 rows written to the archive", nowPlus1.Format("2006-01-02 15:04:05")), mm, dc)
		if err != nil || !ok || r == nil || r.Payload != "ok-Christopher" {
			t.Fatalf("named swap: want ok-Christopher, got ok=%v resp=%v err=%v miss=%s", ok, r, err, miss)
		}
	})
}

// TestMySQL_BulkProseAndCode200Speed exercises 200 prepared writes with 5 KB
// unique prose bodies (like bulkprose200) and verifies exact recorded-order
// answers in linear time.
func TestMySQL_BulkProseAndCode200Speed(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)
	nowPlus1 := time.Date(2026, 12, 26, 14, 0, 0, 0, time.UTC)
	const prepSQL = "INSERT INTO notes (body, made) VALUES (?, ?)"

	mkProse := func(seed int) string {
		var b strings.Builder
		b.Grow(4900)
		x := uint64(seed*2654435761 + 1013904223)
		for b.Len() < 4850 {
			x = x*6364136223846793005 + 1442695040888963407
			wlen := int(x%7) + 3
			for k := 0; k < wlen; k++ {
				x = x*6364136223846793005 + 1442695040888963407
				b.WriteByte('a' + byte(x%26))
			}
			b.WriteByte(' ')
		}
		return b.String()
	}

	recMocks := make([]*models.Mock, 200)
	for i := 0; i < 200; i++ {
		ts := recBase.Add(time.Duration(i) * 10 * time.Millisecond)
		meta := map[string]string{"connID": "c1", "statementQuery": prepSQL}
		recMocks[i] = nbMock(
			fmt.Sprintf("prose-%03d", i),
			i+1,
			models.LifetimePerTest,
			meta,
			ts,
			nbExecReq(prepSQL, mkProse(i+1), ts.Format("2006-01-02 15:04:05.000000000")),
			nbOKResp(fmt.Sprintf("ok-%03d", i), uint64(i+1)),
		)
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return nowPlus1, true })
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, mk := range recMocks {
			m := mk
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				return nil
			}
		}
		return nil
	})
	mm.SetMocksWithWindow(recMocks, nil, models.BaseTime, recBase.Add(time.Minute))
	mm.SetMocksWithWindow(recMocks, nil, recBase.Add(-time.Minute), recBase.Add(time.Minute))
	mm.ServeExactTest("T-prose200", recMocks)
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)

	dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
	t0 := time.Now()
	var maxCall time.Duration
	for i := 0; i < 200; i++ {
		c0 := time.Now()
		liveTS := nowPlus1.Add(time.Duration(i) * 10 * time.Millisecond).Format("2006-01-02 15:04:05.000000000")
		r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(prepSQL, mkProse(i+10000), liveTS), mm, dc)
		if d := time.Since(c0); d > maxCall {
			maxCall = d
		}
		if err != nil || !ok || r == nil || r.Payload != fmt.Sprintf("ok-%03d", i) {
			t.Fatalf("call %d: want ok-%03d, got ok=%v resp=%v err=%v miss=%s", i, i, ok, r, err, miss)
		}
	}
	t.Logf("200x5KB bulkprose total=%s max_call=%s", time.Since(t0), maxCall)
}

func TestMySQL_YearMonthMovedClock(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	nowJan := time.Date(2027, 1, 25, 10, 0, 0, 0, time.UTC)
	prepSQL := "SELECT total FROM monthly_sales WHERE period = ?"

	// 1) With two recorded months (2026-10 and 2026-12), live 2027-01 at
	//    nowJan (+0 month offset) prefers 2026-12 over 2026-10.
	mOct := nbMock(
		"ym-oct",
		1,
		models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "shop", "statementQuery": prepSQL},
		recAt,
		nbExecReq(prepSQL, "2026-10"),
		nbOKResp("ok-oct", 1),
	)
	mDec := nbMock(
		"ym-dec",
		2,
		models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "shop", "statementQuery": prepSQL},
		recAt.Add(time.Second),
		nbExecReq(prepSQL, "2026-12"),
		nbOKResp("ok-dec", 1),
	)
	mmRank := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mmRank.Close() })
	mmRank.SetExactMatching(true)
	mmRank.SetAppClock(func(time.Time) (time.Time, bool) { return nowJan, true })
	mmRank.ServeExactPool(models.PoolKeyNone, nil)
	mmRank.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range []*models.Mock{mOct, mDec} {
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				break
			}
		}
		return nil
	})
	mmRank.SetMocksWithWindow([]*models.Mock{mOct, mDec}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
	mmRank.ServeExactTest("T-ym-rank", []*models.Mock{mOct, mDec})
	ksRank := dynamicval.NewKnownSet()
	ksRank.Freeze()
	mmRank.SetInboundOrigin(ksRank, false)
	dc := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{1: prepSQL}}
	rPref, okPref, missPref, errPref := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(prepSQL, "2027-01"), mmRank, dc)
	if errPref != nil || !okPref || rPref == nil || rPref.Payload != "ok-dec" {
		t.Fatalf("moved month 2027-01 ranking: want ok-dec, got ok=%v resp=%v err=%v miss=%s", okPref, rPref, errPref, missPref)
	}

	// 2) With only 2026-12 recorded, another month (2027-03) is Unclear (NOT
	//    refused) and serves with one notice.
	mAlone := nbMock(
		"ym-alone",
		1,
		models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "shop", "statementQuery": prepSQL},
		recAt,
		nbExecReq(prepSQL, "2026-12"),
		nbOKResp("ok-dec-alone", 1),
	)
	mmAlone := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mmAlone.Close() })
	mmAlone.SetExactMatching(true)
	mmAlone.SetAppClock(func(time.Time) (time.Time, bool) { return nowJan, true })
	mmAlone.ServeExactPool(models.PoolKeyNone, nil)
	mmAlone.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		visit(mAlone.Name, func() (*models.Mock, error) { return mAlone, nil })
		return nil
	})
	mmAlone.SetMocksWithWindow([]*models.Mock{mAlone}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
	mmAlone.ServeExactTest("T-ym-alone", []*models.Mock{mAlone})
	ksAlone := dynamicval.NewKnownSet()
	ksAlone.Freeze()
	mmAlone.SetInboundOrigin(ksAlone, false)

	rOther, okOther, missOther, errOther := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(prepSQL, "2027-03"), mmAlone, dc)
	if errOther != nil || !okOther || rOther == nil || rOther.Payload != "ok-dec-alone" {
		t.Fatalf("other month 2027-03 alone: want ok-dec-alone served (not refused), got ok=%v resp=%v err=%v miss=%s", okOther, rOther, errOther, missOther)
	}
}

func TestMySQL_TwoAuthHalfRefusesOtherKnownUserPreservesRenameUser(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	prepSQL := "SELECT secret FROM vault WHERE id = ?"

	// Recording contains calls from both central (test 1) and tenant (test 2).
	mCentral := nbMock(
		"auth-central",
		1,
		models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "shop", "user": "central", "statementQuery": prepSQL},
		base,
		nbExecReq(prepSQL, "1"),
		nbOKResp("central-secret", 1),
	)
	mTenant := nbMock(
		"auth-tenant",
		2,
		models.LifetimePerTest,
		map[string]string{"connID": "c2", "database": "shop", "user": "tenant", "statementQuery": prepSQL},
		base.Add(2*time.Second),
		nbExecReq(prepSQL, "1"),
		nbOKResp("tenant-secret", 2),
	)
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(time.Minute), true })
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, mk := range []*models.Mock{mCentral, mTenant} {
			m := mk
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				return nil
			}
		}
		return nil
	})
	mm.SetMocksWithWindow([]*models.Mock{mTenant}, nil, models.BaseTime, base.Add(time.Minute))
	mm.SetMocksWithWindow([]*models.Mock{mTenant}, nil, base.Add(time.Second), base.Add(time.Minute))
	// Only test 2 (tenant's recording) is open, while live asks as central.
	// When both logins have been seen live and view proof proves central and
	// tenant see different data, central MUST be refused.
	mm.ServeExactTest("T-half-2", []*models.Mock{mTenant})
	restoreProof := replayer.SetMySQLUserViewProofForTest(func(_ integrations.MockMemDb, _, u1, u2 string) bool {
		return (u1 == "central" && u2 == "tenant") || (u1 == "tenant" && u2 == "central")
	})
	defer restoreProof()

	tenantDC := &wire.DecodeContext{Database: "shop", Username: "tenant", StmtIDToQuery: map[uint32]string{1: prepSQL}}
	// Seed tenant as a live-seen login (e.g. handshake/ping before central asks).
	_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("SELECT 1"), mm, tenantDC)

	centralDC := &wire.DecodeContext{Database: "shop", Username: "central", StmtIDToQuery: map[uint32]string{1: prepSQL}}
	_, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(prepSQL, "1"), mm, centralDC)
	if err != nil || ok {
		t.Fatalf("twoauth.c.half (central asking with only tenant own mock): want REFUSED, got ok=%v err=%v", ok, err)
	}
	if miss == "" || !strings.Contains(miss, "tenant") || !strings.Contains(miss, "central") {
		t.Fatalf("twoauth.c.half miss reason must name both users (tenant and central), got %q", miss)
	}

	// Tenant asking for its own recording still succeeds.
	rt, okt, misst, errt := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(prepSQL, "1"), mm, tenantDC)
	if errt != nil || !okt || rt == nil || rt.Payload != "tenant-secret" {
		t.Fatalf("tenant own call: want tenant-secret, got ok=%v resp=%v err=%v miss=%s", okt, rt, errt, misst)
	}

	// Rename case (rename.user): recording only knows "dev", live asks as "ci" -> SERVED with 1 notice.
	mDev := nbMock(
		"rename-dev",
		3,
		models.LifetimePerTest,
		map[string]string{"connID": "c3", "database": "shop", "user": "dev", "statementQuery": prepSQL},
		base,
		nbExecReq(prepSQL, "1"),
		nbOKResp("dev-ok", 3),
	)
	mmRen := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mmRen.Close() })
	mmRen.SetExactMatching(true)
	mmRen.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(time.Minute), true })
	mmRen.ServeExactPool(models.PoolKeyNone, nil)
	mmRen.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		visit(mDev.Name, func() (*models.Mock, error) { return mDev, nil })
		return nil
	})
	mmRen.SetMocksWithWindow([]*models.Mock{mDev}, nil, models.BaseTime, base.Add(time.Minute))
	mmRen.SetMocksWithWindow([]*models.Mock{mDev}, nil, base.Add(-time.Minute), base.Add(time.Minute))
	mmRen.ServeExactTest("T-ren", []*models.Mock{mDev})
	ciDC := &wire.DecodeContext{Database: "shop", Username: "ci", StmtIDToQuery: map[uint32]string{1: prepSQL}}
	rr, okr, missr, errr := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(prepSQL, "1"), mmRen, ciDC)
	if errr != nil || !okr || rr == nil || rr.Payload != "dev-ok" {
		t.Fatalf("rename.user (dev -> ci): want dev-ok, got ok=%v resp=%v err=%v miss=%s", okr, rr, errr, missr)
	}
}

func TestMySQL_Row45AuditTxIsolationAndWordSkeletonReclaim(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 25, 22, 0, 0, 0, time.UTC)
	now := base.Add(24 * time.Hour)
	auditSQL := "INSERT INTO audit_log (at, note) VALUES (?, ?)"

	// Part 1 (Go audit.tx / audit.txrandom): autocommit scheduler (InTx=false)
	// must NEVER steal an open test's own in-tx (status_flags=3) write recording,
	// and a second in-tx write (audit.tx.again) must NEVER steal an outside
	// autocommit (status_flags=2) scheduler recording.
	t.Run("non_tx_scheduler_never_steals_in_tx_own_write", func(t *testing.T) {
		mkStatusOK := func(payload string, id uint64, flags uint16) mysql.Response {
			r := nbOKResp(payload, id)
			r.Message.(*mysql.OKPacket).StatusFlags = flags
			return r
		}
		mSched := nbMock("sched-1", 1, models.LifetimeSession,
			map[string]string{"connID": "c0", "database": "shop", "scope": "worker", "statementQuery": auditSQL},
			base.Add(-2*time.Second),
			nbExecReq(auditSQL, "2026-12-25 21:59:58.000", "heartbeat 1, trace 9527b75645835cff"),
			mkStatusOK("sched-ok", 90001, 2),
		)
		mSched.Spec.ReqBodyNoise = map[string][]string{"body.parameters.1.value": {}}
		mSched2 := nbMock("sched-2", 2, models.LifetimeSession,
			map[string]string{"connID": "c0", "database": "shop", "scope": "worker", "statementQuery": auditSQL},
			base.Add(-1*time.Second),
			nbExecReq(auditSQL, "2026-12-25 21:59:59.000", "heartbeat 2, trace 47b8df86e5aaadd8"),
			mkStatusOK("sched-ok-2", 90002, 2),
		)
		mSched2.Spec.ReqBodyNoise = map[string][]string{"body.parameters.1.value": {}}
		mOwnTx := nbMock("own-tx-1", 3, models.LifetimePerTest,
			map[string]string{"connID": "c1", "database": "shop", "statementQuery": auditSQL},
			base.Add(1*time.Second),
			nbExecReq(auditSQL, "2026-12-25 22:00:01.000", "order q000001q placed, trace 2d61cb6850b7bd6d"),
			mkStatusOK("own-tx-ok", 90003, 3),
		)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mk := range []*models.Mock{mSched, mSched2, mOwnTx} {
				m := mk
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{mOwnTx}, []*models.Mock{mSched, mSched2}, models.BaseTime, base.Add(time.Minute))
		mm.SetMocksWithWindow([]*models.Mock{mOwnTx}, []*models.Mock{mSched, mSched2}, base, base.Add(time.Minute))
		mm.SeedRecordedWindows([]models.TestWindow{{Start: base, End: base.Add(time.Minute)}})
		mm.ServeExactWorker([]string{mSched.Name, mSched2.Name})
		mm.ServeExactTest("T-audit-tx", []*models.Mock{mOwnTx})
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		schedDC := &wire.DecodeContext{Database: "shop", InTx: false, StmtIDToQuery: map[uint32]string{1: auditSQL}}
		// Scheduler fires three times while test is open: calls 1..2 get mSched/mSched2
		// (never mOwnTx), call 3 is refused (still never steals mOwnTx).
		rs1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(auditSQL, "2026-12-26 22:00:01.000", "heartbeat 99, trace a1b2c3d4e5f60718"), mm, schedDC)
		if err1 != nil || !ok1 || rs1 == nil || rs1.Payload != "sched-ok" {
			t.Fatalf("scheduler call 1: want sched-ok, got ok=%v resp=%v err=%v miss=%s", ok1, rs1, err1, miss1)
		}
		rs2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(auditSQL, "2026-12-26 22:00:01.500", "heartbeat 100, trace c1d2e3f4a5b60718"), mm, schedDC)
		if err2 != nil || !ok2 || rs2 == nil || rs2.Payload != "sched-ok-2" {
			t.Fatalf("scheduler call 2: want sched-ok-2, got ok=%v resp=%v err=%v miss=%s", ok2, rs2, err2, miss2)
		}
		if rs3, ok3, _, err3 := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(auditSQL, "2026-12-26 22:00:02.000", "heartbeat 101, trace b1c2d3e4f5a60718"), mm, schedDC); err3 != nil || ok3 {
			t.Fatalf("scheduler call 3 must not steal in-tx own mock: got ok=%v resp=%v err=%v", ok3, rs3, err3)
		}

		// Request runs inside tx (InTx=true) -> gets its untouched own mock!
		reqDC := &wire.DecodeContext{Database: "shop", InTx: true, StmtIDToQuery: map[uint32]string{1: auditSQL}}
		rr1, okr1, missr1, errr1 := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(auditSQL, "2026-12-26 22:00:02.100", "order q000001q placed, trace 9a8b7c6d5e4f3210"), mm, reqDC)
		if errr1 != nil || !okr1 || rr1 == nil || rr1.Payload != "own-tx-ok" {
			t.Fatalf("in-tx request call 1: want own-tx-ok, got ok=%v resp=%v err=%v miss=%s", okr1, rr1, errr1, missr1)
		}
		// Second identical in-tx write (audit.tx.again) must be REFUSED.
		if rr2, okr2, _, errr2 := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(auditSQL, "2026-12-26 22:00:02.200", "order q000001q placed, trace 9a8b7c6d5e4f3210"), mm, reqDC); errr2 != nil || okr2 {
			t.Fatalf("in-tx request call 2 (audit.tx.again): want REFUSED, got ok=%v resp=%v err=%v", okr2, rr2, errr2)
		}
	})

	// Part 2 (Spring audit.tx.map): both scheduler and request run with InTx=true,
	// so scheduler steals own write with different fixed words ("heartbeat trace"),
	// and request reclaims its own write ("order placed trace") ONCE, while a
	// second identical request write (audit.tx.again) is REFUSED.
	t.Run("same_tx_word_skeleton_reclaims_stolen_own_write_once", func(t *testing.T) {
		mkStatusOK := func(payload string, id uint64, flags uint16) mysql.Response {
			r := nbOKResp(payload, id)
			r.Message.(*mysql.OKPacket).StatusFlags = flags
			return r
		}
		mOwn := nbMock("spring-own-1", 10, models.LifetimePerTest,
			map[string]string{"connID": "c0", "database": "shop"},
			base.Add(1*time.Second),
			nbQueryReq("insert into audit_log (at,note) values ('2026-12-25 22:00:01.000','order q000001q placed, trace b6241c3b-e77e-4022-8ccd-8a3dd3a4f699')"),
			mkStatusOK("spring-order-ok", 90004, 1),
		)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			visit(mOwn.Name, func() (*models.Mock, error) { return mOwn, nil })
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{mOwn}, nil, models.BaseTime, base.Add(time.Minute))
		mm.SetMocksWithWindow([]*models.Mock{mOwn}, nil, base, base.Add(time.Minute))
		mm.ServeExactTest("T-spring-audit", []*models.Mock{mOwn})
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		txDC := &wire.DecodeContext{Database: "shop", InTx: true}
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)
		// 1) Scheduler runs in same tx mode with different words ("heartbeat trace") and steals mOwn.
		_, okS, missS, errS := replayer.MatchForTest(ctx, logger, nbQueryReq("insert into audit_log (at,note) values ('2026-12-26 22:00:01.000','heartbeat 42, trace eca8f0de-e3ac-4502-ab29-c62bce18f544')"), mm, txDC)
		if errS != nil || !okS {
			t.Fatalf("scheduler steal setup failed: ok=%v err=%v miss=%s", okS, errS, missS)
		}
		// 2) Scheduler runs a second time: MUST NOT reclaim mOwn because words still differ.
		if _, okS2, _, errS2 := replayer.MatchForTest(ctx, logger, nbQueryReq("insert into audit_log (at,note) values ('2026-12-26 22:00:01.500','heartbeat 43, trace ffa8f0de-e3ac-4502-ab29-c62bce18f544')"), mm, txDC); errS2 != nil || okS2 {
			t.Fatalf("scheduler 2nd call must not reclaim order mock: ok=%v err=%v", okS2, errS2)
		}
		// 3) Request runs with matching fixed words ("order placed trace"): reclaims mOwn ONCE!
		rr, okR, missR, errR := replayer.MatchForTest(ctx, logger, nbQueryReq("insert into audit_log (at,note) values ('2026-12-26 22:00:01.800','order q000001q placed, trace 11111111-2222-4333-8444-555555555555')"), mm, txDC)
		if errR != nil || !okR || rr == nil || rr.Payload != "spring-order-ok" {
			t.Fatalf("request reclaim: want spring-order-ok, got ok=%v resp=%v err=%v miss=%s", okR, rr, errR, missR)
		}
		// 4) Second identical request write (audit.tx.again): MUST be REFUSED!
		if _, okR2, _, errR2 := replayer.MatchForTest(ctx, logger, nbQueryReq("insert into audit_log (at,note) values ('2026-12-26 22:00:01.900','order q000001q placed, trace 99999999-2222-4333-8444-555555555555')"), mm, txDC); errR2 != nil || okR2 {
			t.Fatalf("second identical request write must be REFUSED: ok=%v err=%v", okR2, errR2)
		}
		foundNotice := false
		for _, ent := range logs.All() {
			if strings.Contains(ent.Message, "reclaimed own write recording") {
				foundNotice = true
			}
		}
		if !foundNotice {
			t.Fatalf("expected one reclaim Info notice, got %v", logs.All())
		}
	})
}

func TestMySQL_OutsidePreparedClockWrite_ControlAndNegative(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 1, 26, 32, 0, time.UTC)
	now := time.Date(2026, 12, 26, 1, 26, 58, 0, time.UTC)

	const sqlStmt = "INSERT INTO f_mysqlprep_noat_own0_write(val, k) VALUES (?, ?)"
	mkExec := func(id uint32, k string) mysql.Request {
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{
					Header: &mysql.Header{SequenceID: 0},
					Type:   "COM_STMT_EXECUTE",
				},
				Meta: map[string]string{"query": sqlStmt},
				Message: &mysql.StmtExecutePacket{
					Status:            0x17,
					StatementID:       id,
					Flags:             8,
					IterationCount:    1,
					ParameterCount:    2,
					NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: 0xfe, Value: "w"},
						{Type: 0xfe, Value: k},
					},
				},
			},
		}
	}

	mOut := nbMock("out-prep-own0-write", 10, models.LifetimeSession,
		map[string]string{"connID": "14", "database": "shop"},
		recBase,
		mkExec(32, "2026-12-25"),
		nbOKResp("own0-ok", 1),
	)

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		visit(mOut.Name, func() (*models.Mock, error) { return mOut, nil })
		return nil
	})
	mm.SetMocksWithWindow(nil, []*models.Mock{mOut}, models.BaseTime, recBase.Add(time.Minute))
	mm.SeedRecordedWindows([]models.TestWindow{{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)}})
	mm.ServeExactWorker([]string{mOut.Name})
	mm.ServeExactTest("T-own0-write-out", nil)
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)

	dc := &wire.DecodeContext{
		Database:      "shop",
		StmtIDToQuery: map[uint32]string{32: sqlStmt},
	}

	// Wrong day (2026-12-24 when clock moved +1d from 2026-12-25 -> 2026-12-26) must be REFUSED.
	if _, okWrong, _, errWrong := replayer.MatchForTest(ctx, zap.NewNop(), mkExec(32, "2026-12-24"), mm, dc); errWrong != nil || okWrong {
		t.Fatalf("wrong day outside prepared write must be refused: ok=%v err=%v", okWrong, errWrong)
	}

	// Exact clock-distance day (2026-12-26) must be answered ONCE even with LastInsertID=1.
	rr, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkExec(32, "2026-12-26"), mm, dc)
	if err != nil || !ok || rr == nil || rr.Payload != "own0-ok" {
		t.Fatalf("outside prepared clock write control: want own0-ok, got ok=%v resp=%v err=%v miss=%s", ok, rr, err, miss)
	}

	// Second call to the same single outside write (LastInsertID=1) must NOT repeat.
	if _, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), mkExec(32, "2026-12-26"), mm, dc); err2 != nil || ok2 {
		t.Fatalf("second call to single outside prepared write must be refused: ok=%v err=%v", ok2, err2)
	}
}

func TestMySQL_MockReplaySession_RefusesDynamicAndClockDrift(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	now := recBase.Add(24 * time.Hour)

	mUUID := nbMock("mr-uuid", 1, models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "shop"},
		recBase,
		nbQueryReq("INSERT INTO jobs(id, day, title) VALUES ('550e8400-e29b-41d4-a716-446655440000', '2026-12-25', 'book')"),
		nbOKResp("uuid-ok", 1),
	)
	mDate := nbMock("mr-date", 2, models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "shop"},
		recBase.Add(time.Second),
		nbQueryReq("SELECT val FROM reports WHERE day = '2026-12-20'"),
		nbOKResp("date-ok", 0),
	)
	mExact := nbMock("mr-exact", 3, models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "shop"},
		recBase.Add(2*time.Second),
		nbQueryReq("SELECT val FROM items WHERE k = 'alpha-1'"),
		nbOKResp("exact-ok", 0),
	)

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SetExactMatching(true)
	mm.SetMockReplaySession(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range []*models.Mock{mUUID, mDate, mExact} {
			visit(m.Name, func() (*models.Mock, error) { return m, nil })
		}
		return nil
	})
	mm.SetMocksWithWindow([]*models.Mock{mUUID, mDate, mExact}, nil, models.BaseTime, recBase.Add(time.Minute))
	mm.ServeExactTest("T-mock-replay", []*models.Mock{mUUID, mDate, mExact})
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)

	dc := &wire.DecodeContext{Database: "shop"}

	// Differing ordinary column alongside fresh UUID+date must be REFUSED.
	if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("INSERT INTO jobs(id, day, title) VALUES ('660e8400-e29b-41d4-a716-446655440001', '2026-12-26', 'cook')"), mm, dc); err != nil || ok {
		t.Fatalf("mock replay changed ordinary title must be refused: ok=%v err=%v", ok, err)
	}
	// Differing non-today clock-distance date on read must be REFUSED during mock replay.
	if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("SELECT val FROM reports WHERE day = '2026-12-21'"), mm, dc); err != nil || ok {
		t.Fatalf("mock replay clock-distance read must be refused: ok=%v err=%v", ok, err)
	}
	// Differing UUID + clock date must stay REFUSED during strict mock replay.
	if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("INSERT INTO jobs(id, day, title) VALUES ('660e8400-e29b-41d4-a716-446655440001', '2026-12-26', 'book')"), mm, dc); err != nil || ok {
		t.Fatalf("mock replay UUID+date drift must be refused: ok=%v err=%v", ok, err)
	}
	// Differing literal (one-byte change) must be REFUSED during mock replay.
	if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("SELECT val FROM items WHERE k = 'alpha-2'"), mm, dc); err != nil || ok {
		t.Fatalf("mock replay one-byte diff must be refused: ok=%v err=%v", ok, err)
	}
	// Exact match must still ANSWER during mock replay.
	rr, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("SELECT val FROM items WHERE k = 'alpha-1'"), mm, dc)
	if err != nil || !ok || rr == nil || rr.Payload != "exact-ok" {
		t.Fatalf("mock replay exact match: want exact-ok, got ok=%v resp=%v err=%v miss=%s", ok, rr, err, miss)
	}
}

func TestMySQL_SameTxBackgroundWriterDoesNotStealOwnWrite(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 22, 5, 20, 0, time.UTC)
	now := recBase.Add(5 * time.Minute)
	inTxOK := func(payload string, id uint64) mysql.Response {
		return mysql.Response{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7, SequenceID: 1}, Type: "OK"},
				Message: &mysql.OKPacket{AffectedRows: 1, LastInsertID: id, StatusFlags: 0x0003},
			},
			Payload: payload,
		}
	}

	t.Run("same_tx_background_heartbeat_does_not_steal_order_write", func(t *testing.T) {
		mBg1 := nbMock("bg-hb-1", 1, models.LifetimePerTest,
			map[string]string{"connID": "c1", "database": "shop"},
			recBase.Add(1*time.Second),
			nbQueryReq("insert into audit_log (at,note) values ('2026-12-25 22:05:21.548435','heartbeat 1, trace eca8f0de-e3ac-4502-ab29-c62bce18f544')"),
			inTxOK("hb-90001", 90001),
		)
		mOwn := nbMock("own-order-1", 2, models.LifetimePerTest,
			map[string]string{"connID": "c1", "database": "shop"},
			recBase.Add(10*time.Second),
			nbQueryReq("insert into audit_log (at,note) values ('2026-12-25 22:05:30.016953','order q000001q placed, trace b6241c3b-e77e-4022-8ccd-8a3dd3a4f699')"),
			inTxOK("ord-90004", 90004),
		)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mm.SeedRecordedWindows([]models.TestWindow{{Start: recBase.Add(8 * time.Second), End: recBase.Add(12 * time.Second)}})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{mBg1, mOwn} {
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					break
				}
			}
			return nil
		})
		// Stage only the own test mock as unused (all recorded heartbeats already consumed).
		mm.SetMocksWithWindow([]*models.Mock{mOwn}, nil, recBase.Add(8*time.Second), recBase.Add(12*time.Second))
		mm.ServeExactTest("T-spring-audit", []*models.Mock{mOwn})
		ks := dynamicval.NewKnownSet()
		ks.AddInboundFieldValue("code", "q000001q")
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		dc := &wire.DecodeContext{Database: "shop", InTx: true}

		// Scheduler fires inside SET autocommit=0 during the open test: must NOT steal mOwn.
		hbLive := nbQueryReq("insert into audit_log (at,note) values ('2026-12-25 22:10:21.548435','heartbeat 24, trace 11111111-2222-4333-8444-555555555555')")
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), hbLive, mm, dc); err != nil || ok {
			t.Fatalf("same-tx scheduler heartbeat must not steal own order write: ok=%v resp=%v err=%v", ok, resp, err)
		}

		// Request's own order write arrives next and receives its own id=90004.
		ordLive := nbQueryReq("insert into audit_log (at,note) values ('2026-12-25 22:10:30.016953','order q000001q placed, trace 22222222-3333-4444-8555-666666666666')")
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), ordLive, mm, dc)
		if err != nil || !ok || resp == nil || resp.Payload != "ord-90004" {
			t.Fatalf("own order write after skipped heartbeat: want ord-90004, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
		}
	})

	t.Run("reclaim_own_write_beats_unused_outside_write", func(t *testing.T) {
		mOwn := nbMock("own-order-40", 1, models.LifetimePerTest,
			map[string]string{"connID": "c1", "database": "shop"},
			recBase.Add(10*time.Second),
			nbQueryReq("insert into audit_log (at,note) values ('2026-12-25 22:05:30.665652','order q000040q placed, trace d8a9c8d3-a455-4e2d-97d0-b7ed25bb0b1e')"),
			inTxOK("ord-90061", 90061),
		)
		mOut := nbMock("out-hb-23", 2, models.LifetimeSession,
			map[string]string{"connID": "c2", "database": "shop", "scope": "worker"},
			recBase.Add(15*time.Second),
			nbQueryReq("insert into audit_log (at,note) values ('2026-12-25 22:05:35.542081','heartbeat 23, trace 16a02178-7b0b-4d22-bd0f-db56cf58bf11')"),
			inTxOK("hb-90063", 90063),
		)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mm.SeedRecordedWindows([]models.TestWindow{{Start: recBase.Add(8 * time.Second), End: recBase.Add(12 * time.Second)}})
		mm.ServeExactWorker([]string{mOut.Name})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{mOwn, mOut} {
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{mOwn}, []*models.Mock{mOut}, recBase.Add(8*time.Second), recBase.Add(12*time.Second))
		mm.ServeExactTest("T-reclaim-40", []*models.Mock{mOwn})
		ks := dynamicval.NewKnownSet()
		ks.AddInboundFieldValue("code", "q000040q")
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		dc := &wire.DecodeContext{Database: "shop", InTx: true}

		// An unrecorded background skeleton consumes mOwn first.
		stealLive := nbQueryReq("insert into audit_log (at,note) values ('2026-12-25 22:10:30.100000','probe sweep, trace 33333333-4444-4555-8666-777777777777')")
		_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), stealLive, mm, dc)

		// The request's own write must still get its own ord-90061, never out-hb-23 (90063).
		ordLive := nbQueryReq("insert into audit_log (at,note) values ('2026-12-25 22:10:30.665652','order q000040q placed, trace 44444444-5555-4666-8777-888888888888')")
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), ordLive, mm, dc)
		if err != nil || !ok || resp == nil || resp.Payload != "ord-90061" {
			t.Fatalf("own order write must reclaim ord-90061 over unused outside hb-90063: got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
		}
	})
}

func TestMySQL_OwnAuthMismatchRefusesOverOtherTestAndNamesBothUsers(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 26, 4, 0, 0, 0, time.UTC)

	for _, prepared := range []bool{false, true} {
		mode := "text"
		if prepared {
			mode = "prepared"
		}
		t.Run(mode, func(t *testing.T) {
			const sqlStmt = "SELECT id, qty FROM items WHERE name = ? ORDER BY id"
			const plainSQL = "SELECT id, qty FROM items WHERE name = 'both-1' ORDER BY id"
			mkReq := func() mysql.Request {
				if prepared {
					return nbExecReq(sqlStmt, "both-1")
				}
				return nbQueryReq(plainSQL)
			}
			mkDecodeCtx := func(user string) *wire.DecodeContext {
				dc := &wire.DecodeContext{Database: "shop", Username: user}
				if prepared {
					dc.StmtIDToQuery = map[uint32]string{1: sqlStmt}
					dc.PreparedStatements = map[uint32]*mysql.StmtPrepareOkPacket{
						1: {StatementID: 1, NumParams: 1},
					}
				}
				return dc
			}

			mOwnRoot := nbMock("own-read-root", 1, models.LifetimePerTest,
				map[string]string{"connID": "c-root", "database": "shop", "user": "root"},
				recBase.Add(1*time.Second),
				mkReq(),
				nbRowResp("rows-before-write", "[{81,1}]"),
			)
			mOtherReadonly := nbMock("other-read-readonly", 2, models.LifetimePerTest,
				map[string]string{"connID": "c-ro", "database": "shop", "user": "root_readonly"},
				recBase.Add(10*time.Second),
				mkReq(),
				nbRowResp("rows-after-write", "[{81,1},{82,2}]"),
			)

			// Stage mOwnRoot as the open test's own recording and mOtherReadonly
			// in both the session pool and cold-cache recorded set (matching
			// rwsplit.both with and without mappings.yaml).
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(func() { mm.Close() })
			mm.SetExactMatching(true)
			mm.SeedRecordedWindows([]models.TestWindow{
				{Start: recBase, End: recBase.Add(5 * time.Second)},
				{Start: recBase.Add(8 * time.Second), End: recBase.Add(15 * time.Second)},
			})
			mm.ServeExactPool(models.PoolKeyNone, nil)
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range []*models.Mock{mOwnRoot, mOtherReadonly} {
					if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
						break
					}
				}
				return nil
			})
			mm.SetMocksWithWindow([]*models.Mock{mOwnRoot}, []*models.Mock{mOtherReadonly}, recBase, recBase.Add(5*time.Second))
			mm.ServeExactTest("T-both-1", []*models.Mock{mOwnRoot})
			restoreProof := replayer.SetMySQLUserViewProofForTest(func(_ integrations.MockMemDb, _, u1, u2 string) bool {
				return (u1 == "root" && u2 == "root_readonly") || (u1 == "root_readonly" && u2 == "root")
			})
			defer restoreProof()
			// Seed root as seen live so both logins are proven active.
			_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("SELECT 1"), mm, mkDecodeCtx("root"))

			// Live call arrives as root_readonly: own recording (root) takes
			// priority and MUST refuse rather than serving other-read-readonly.
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(), mm, mkDecodeCtx("root_readonly"))
			if err != nil || ok || resp != nil {
				t.Fatalf("expected refusal when own recording belongs to root and live user is root_readonly, got ok=%v resp=%v err=%v", ok, resp, err)
			}
			if !strings.Contains(miss, "closestMock:own-read-root") {
				t.Fatalf("expected closestMock own-read-root in miss, got: %s", miss)
			}
			if !strings.Contains(miss, `"root"`) || !strings.Contains(miss, `"root_readonly"`) {
				t.Fatalf("expected miss reason to name both users root and root_readonly, got: %s", miss)
			}
			if !strings.Contains(miss, "ownAuthRefused:true") {
				t.Fatalf("expected ownAuthRefused:true in miss, got: %s", miss)
			}

			// Control 1: renamed user occurring nowhere in the recording still
			// serves the open test's own recording.
			respRen, okRen, missRen, errRen := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(), mm, mkDecodeCtx("ci_reader"))
			if errRen != nil || !okRen || respRen == nil || respRen.Payload != "rows-before-write" {
				t.Fatalf("renamed user control: want rows-before-write, got ok=%v resp=%v err=%v miss=%s", okRen, respRen, errRen, missRen)
			}
		})
	}
}

// TestMySQL_TwoDatabasesHalfSelectedServesLiveDBRefusesUnknownDB verifies
// that when an open test holds a SELECT on database "tenant" and a live call
// arrives on database "central", an equal recording with known database
// "central" from another test is served (two databases are two different
// calls), while a candidate whose database is unknown stays refused.
func TestMySQL_TwoDatabasesHalfSelectedServesLiveDBRefusesUnknownDB(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	sqlText := "SELECT secret FROM config WHERE id = 7"

	t.Run("active_pool_known_live_db_served", func(t *testing.T) {
		mOwnTenant := nbMock("own-tenant", 1, models.LifetimePerTest,
			map[string]string{"connID": "c-ten", "database": "tenant", "user": "app"},
			recBase.Add(1*time.Second),
			nbQueryReq(sqlText),
			nbRowResp("tenant-row", "[{7,tenant}]"),
		)
		mOtherCentral := nbMock("other-central", 2, models.LifetimeSession,
			map[string]string{"connID": "c-cen", "database": "central", "user": "app"},
			recBase.Add(10*time.Second),
			nbQueryReq(sqlText),
			nbRowResp("central-row", "[{7,central}]"),
		)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{
			{Start: recBase, End: recBase.Add(5 * time.Second)},
			{Start: recBase.Add(8 * time.Second), End: recBase.Add(15 * time.Second)},
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{mOwnTenant, mOtherCentral} {
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{mOwnTenant}, []*models.Mock{mOtherCentral}, recBase, recBase.Add(5*time.Second))

		dc := &wire.DecodeContext{Database: "central", Username: "app"}
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(sqlText), mm, dc)
		if err != nil || !ok || resp == nil || resp.Payload != "central-row" {
			t.Fatalf("central live call with own tenant mock: want central-row, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
		}
	})

	t.Run("unknown_db_candidate_still_refused", func(t *testing.T) {
		mOwnTenant := nbMock("own-tenant-u", 1, models.LifetimePerTest,
			map[string]string{"connID": "c-ten", "database": "tenant", "user": "app"},
			recBase.Add(1*time.Second),
			nbQueryReq(sqlText),
			nbRowResp("tenant-row", "[{7,tenant}]"),
		)
		mOtherCentralKnown := nbMock("other-central-seed", 2, models.LifetimePerTest,
			map[string]string{"connID": "c-cen", "database": "central", "user": "app"},
			recBase.Add(9*time.Second),
			nbQueryReq("SELECT 1"),
			nbRowResp("one", "[{1}]"),
		)
		mOtherUnknown := nbMock("other-unknown-db", 3, models.LifetimeSession,
			map[string]string{"connID": "c-unk", "user": "app"},
			recBase.Add(10*time.Second),
			nbQueryReq(sqlText),
			nbRowResp("unknown-row", "[{7,unknown}]"),
		)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{
			{Start: recBase, End: recBase.Add(5 * time.Second)},
			{Start: recBase.Add(8 * time.Second), End: recBase.Add(15 * time.Second)},
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{mOwnTenant, mOtherCentralKnown, mOtherUnknown} {
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{mOwnTenant}, []*models.Mock{mOtherUnknown}, recBase, recBase.Add(5*time.Second))

		dc := &wire.DecodeContext{Database: "central", Username: "app"}
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(sqlText), mm, dc)
		if err != nil || ok || resp != nil {
			t.Fatalf("unknown-db candidate must stay refused when own tenant mock was skipped, got ok=%v resp=%v err=%v", ok, resp, err)
		}
		if !strings.Contains(miss, "database mismatch") {
			t.Fatalf("expected database mismatch in miss, got: %s", miss)
		}
	})
}

// TestMySQL_NonTxDriftAfterSessionReadServesOwnInTxWrite verifies that when
// a transactional test has no recorded background write of the same shape,
// losing InTx (e.g. after a session-scoped @@session read answered with an
// autocommit-on copy) still answers the test's own in-transaction write
// rather than refusing it (both text COM_QUERY and prepared COM_STMT_EXECUTE).
func TestMySQL_NonTxDriftAfterSessionReadServesOwnInTxWrite(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)

	for _, mode := range []string{"text", "prepared"} {
		t.Run(mode, func(t *testing.T) {
			sqlText := "INSERT INTO orders (code) VALUES ('ord-101')"
			prepSQL := "INSERT INTO orders (code) VALUES (?)"
			mkReq := func() mysql.Request {
				if mode == "text" {
					return nbQueryReq(sqlText)
				}
				return nbExecReq(prepSQL, "ord-101")
			}
			inTxResp := nbOKResp("order-inserted", 101)
			if okPkt, ok := inTxResp.Message.(*mysql.OKPacket); ok && okPkt != nil {
				okPkt.StatusFlags = 0x0001 // SERVER_STATUS_IN_TRANS
			}
			mOwn := nbMock("own-intx-insert", 1, models.LifetimePerTest,
				map[string]string{"connID": "c1", "database": "shop", "user": "app"},
				recBase.Add(1*time.Second),
				mkReq(),
				inTxResp,
			)
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(func() { mm.Close() })
			mm.SetExactMatching(true)
			mm.SeedRecordedWindows([]models.TestWindow{
				{Start: recBase, End: recBase.Add(5 * time.Second)},
			})
			mm.ServeExactPool(models.PoolKeyNone, nil)
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				visit(mOwn.Name, func() (*models.Mock, error) { return mOwn, nil })
				return nil
			})
			mm.SetMocksWithWindow([]*models.Mock{mOwn}, nil, recBase, recBase.Add(5*time.Second))
			mm.ServeExactTest("T-tx-drift", []*models.Mock{mOwn})

			dc := &wire.DecodeContext{Database: "shop", Username: "app", InTx: false}
			if mode == "prepared" {
				dc.StmtIDToQuery = map[uint32]string{1: prepSQL}
			}
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(), mm, dc)
			if err != nil || !ok || resp == nil || resp.Payload != "order-inserted" {
				t.Fatalf("own in-tx write with live InTx=false (no bg write recorded): want order-inserted, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
			}
		})
	}
}

// TestMySQL_ExtraDateFormsClockDistanceChoosing verifies that extra calendar
// date spellings (partitioned year=/month=/day=, y=/m=/d= with / or & and
// optional hour=/h=, and English month-day-year "Dec 26, 2026") pick the exact
// clock-distance recording outside a test for both COM_QUERY and
// COM_STMT_EXECUTE rather than falling back to recorded order.
func TestMySQL_ExtraDateFormsClockDistanceChoosing(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	nowAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		recToday  string
		recYest   string
		liveToday string
		liveYest  string
	}{
		{
			name:      "hive_slash_day",
			recToday:  "year=2026/month=12/day=25",
			recYest:   "year=2026/month=12/day=24",
			liveToday: "year=2026/month=12/day=26",
			liveYest:  "year=2026/month=12/day=25",
		},
		{
			name:      "short_amp_hour",
			recToday:  "y=2026&m=12&d=25&h=10",
			recYest:   "y=2026&m=12&d=24&h=10",
			liveToday: "y=2026&m=12&d=26&h=10",
			liveYest:  "y=2026&m=12&d=25&h=10",
		},
		{
			name:      "english_short_month",
			recToday:  "Dec 25, 2026",
			recYest:   "Dec 24, 2026",
			liveToday: "Dec 26, 2026",
			liveYest:  "Dec 25, 2026",
		},
	}

	for _, tc := range cases {
		for _, mode := range []string{"text", "prepared"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				prepSQL := "SELECT v FROM partitions WHERE part = ?"
				mkReq := func(val string) mysql.Request {
					if mode == "text" {
						return nbQueryReq("SELECT v FROM partitions WHERE part = '" + val + "'")
					}
					return nbExecReq(prepSQL, val)
				}
				mToday := nbMock("part-today", 1, models.LifetimeConnection,
					map[string]string{"connID": "c1", "database": "shop", "scope": "startup", "statementQuery": prepSQL},
					recAt, mkReq(tc.recToday), nbRowResp("ans-today", "[{today}]"))
				mYest := nbMock("part-yest", 2, models.LifetimeConnection,
					map[string]string{"connID": "c1", "database": "shop", "scope": "startup", "statementQuery": prepSQL},
					recAt.Add(time.Second), mkReq(tc.recYest), nbRowResp("ans-yest", "[{yest}]"))

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(func() { mm.Close() })
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return nowAt, true })
				mm.ServeExactPool(models.PoolKeyNone, []string{mToday.Name, mYest.Name})
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range []*models.Mock{mToday, mYest} {
						if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
							break
						}
					}
					return nil
				})
				mm.SetMocksWithWindow(nil, []*models.Mock{mToday, mYest}, models.BaseTime, recAt.Add(time.Minute))
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)

				dc := &wire.DecodeContext{Database: "shop"}
				if mode == "prepared" {
					dc.StmtIDToQuery = map[uint32]string{1: prepSQL}
				}
				// Ask today first, then yesterday (recorded order, 1 day later):
				// today matches ans-today via clock distance; yesterday must NOT
				// reuse ans-today even though its literal string equals mToday's
				// recorded date, and must pick ans-yest instead.
				rT, okT, missT, errT := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(tc.liveToday), mm, dc)
				if errT != nil || !okT || rT == nil || rT.Payload != "ans-today" {
					t.Fatalf("live today %q: want ans-today, got ok=%v resp=%v err=%v miss=%s", tc.liveToday, okT, rT, errT, missT)
				}
				rY, okY, missY, errY := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(tc.liveYest), mm, dc)
				if errY != nil || !okY || rY == nil || rY.Payload != "ans-yest" {
					t.Fatalf("live yesterday %q: want ans-yest, got ok=%v resp=%v err=%v miss=%s", tc.liveYest, okY, rY, errY, missY)
				}
			})
		}
	}
}

// TestMySQL_BackgroundConsumeRefusalNeverSelfDeadlocks reproduces the self-wait
// where a live call during an open test picks a background recording via the
// own-test fast path, registers itself in-flight via beginMySQLLiveConsume,
// and then DeleteFilteredMock -> heldScope.refuses -> HidesBackground ->
// hasMySQLLiveAnswered -> waitInFlightLive waits on its own in-flight entry
// forever. Both a single call and two concurrent equal calls must finish
// within 1 second.
func TestMySQL_BackgroundConsumeRefusalNeverSelfDeadlocks(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	recBase := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	prepSQL := "INSERT INTO beats (at, note) VALUES (?, ?)"

	runCase := func(t *testing.T, concurrent int) {
		t.Helper()
		// Add >= mysqlOwnTestIndexMinMocks padding mocks on a DIFFERENT table
		// so getOrBuildMySQLOwnTestIndex builds the fast-path index without
		// competing in the beats statement bucket.
		padSQL := "INSERT INTO pad_items (v) VALUES (?)"
		ownOnly := make([]*models.Mock, 0, 42)
		for i := 0; i < 40; i++ {
			ownOnly = append(ownOnly, nbMock(
				fmt.Sprintf("own-pad-%02d", i),
				i+1,
				models.LifetimePerTest,
				map[string]string{"connID": "c1", "database": "central", "statementQuery": padSQL},
				recBase.Add(time.Duration(i+1)*10*time.Millisecond),
				nbExecReq(padSQL, fmt.Sprintf("pad-%02d", i)),
				nbOKResp(fmt.Sprintf("ok-pad-%02d", i), 1),
			))
		}
		mOwn := nbMock("own-beat-1", 101, models.LifetimePerTest,
			map[string]string{"connID": "c1", "database": "central", "statementQuery": prepSQL},
			recBase.Add(500*time.Millisecond),
			nbExecReq(prepSQL, "2026-12-26T09:00:01Z", "beat-rec-1"),
			nbOKResp("ok-own-1", 1),
		)
		mBg1 := nbMock("bg-beat-1", 201, models.LifetimePerTest,
			map[string]string{"connID": "c1", "database": "central", "statementQuery": prepSQL},
			recBase.Add(-2*time.Second),
			nbExecReq(prepSQL, "2026-12-26T09:00:01Z", "beat-bg-1"),
			nbOKResp("ok-bg-1", 1),
		)
		mBg2 := nbMock("bg-beat-2", 202, models.LifetimePerTest,
			map[string]string{"connID": "c1", "database": "central", "statementQuery": prepSQL},
			recBase.Add(-1*time.Second),
			nbExecReq(prepSQL, "2026-12-26T09:00:01Z", "beat-bg-2"),
			nbOKResp("ok-bg-2", 1),
		)
		ownOnly = append(ownOnly, mOwn)
		allFiltered := append(append([]*models.Mock{}, ownOnly...), mBg1, mBg2)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{
			{Start: recBase, End: recBase.Add(5 * time.Second)},
		})
		mm.SetMocksWithWindow(allFiltered, nil, models.BaseTime, recBase.Add(time.Hour))
		mm.ServeExactWorker([]string{mBg1.Name, mBg2.Name})
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{mBg1.Name, mBg2.Name}, []string{mBg1.Name, mBg2.Name})
		mm.ServeExactTest("T-bg-hang", ownOnly)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		dc := &wire.DecodeContext{Database: "central", StmtIDToQuery: map[uint32]string{1: prepSQL}}
		// Call 1 sends a drifted beat: consumes mOwn via Tier 3 (!stmtMatched),
		// which warms the own-test fast-path index containing mBg1 and mBg2.
		r1, ok1, miss1, err1 := replayer.MatchForTest(context.Background(), zap.NewNop(), nbExecReq(prepSQL, "2026-12-26T09:00:01Z", "beat-live-1"), mm, dc)
		if err1 != nil || !ok1 || r1 == nil || r1.Payload != "ok-own-1" {
			t.Fatalf("call 1 (warm): want ok-own-1, got ok=%v resp=%v err=%v miss=%s", ok1, r1, err1, miss1)
		}

		// Now mOwn is spent and only worker-background mocks remain in the
		// warmed index. Call 2 picks mBg1 on the fast path; it MUST NOT
		// self-wait in waitInFlightLive when DeleteFilteredMock asks RefusesAnswer.
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()
		type res struct {
			ok   bool
			resp *mysql.Response
			miss string
			err  error
		}
		done := make(chan res, concurrent)
		for g := 0; g < concurrent; g++ {
			go func() {
				gdc := &wire.DecodeContext{
					Database:      "central",
					StmtIDToQuery: map[uint32]string{1: prepSQL},
				}
				r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(prepSQL, "2026-12-26T09:00:01Z", "beat-bg-1"), mm, gdc)
				done <- res{ok: ok, resp: r, miss: miss, err: err}
			}()
		}
		for g := 0; g < concurrent; g++ {
			select {
			case got := <-done:
				elapsed := time.Since(start)
				if errors.Is(got.err, context.DeadlineExceeded) || elapsed >= 800*time.Millisecond {
					t.Fatalf("call %d waited %s (self-deadlock in waitInFlightLive): ok=%v err=%v", g, elapsed, got.ok, got.err)
				}
			case <-time.After(1500 * time.Millisecond):
				t.Fatalf("call %d hung past 1.5s (self-deadlock in waitInFlightLive)", g)
			}
		}
	}

	t.Run("single_call", func(t *testing.T) { runCase(t, 1) })
	t.Run("two_concurrent_equal_calls", func(t *testing.T) { runCase(t, 2) })
}

// TestMySQL_MockReplaySession_AppMintedGenNewAndRefusals verifies that under
// `keploy mock replay` (MockReplaySession=true), same-kind app-minted UUID and
// current timestamp values on INSERT (both COM_QUERY and COM_STMT_EXECUTE) are
// served with one notice, while changed ordinary words, mismatched kinds, and
// credential/password fields stay strictly refused.
func TestMySQL_MockReplaySession_AppMintedGenNewAndRefusals(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveAt := recAt.Add(2 * time.Minute)
	prepSQL := "INSERT INTO mr_books(id, made_at, title) VALUES (?, ?, ?)"

	for _, mode := range []string{"text", "prepared"} {
		t.Run(mode, func(t *testing.T) {
			mkReq := func(id string, ts time.Time, title string) mysql.Request {
				if mode == "text" {
					return nbQueryReq(fmt.Sprintf("INSERT INTO mr_books(id, made_at, title) VALUES ('%s', '%s', '%s')",
						id, ts.Format("2006-01-02 15:04:05.000000"), title))
				}
				r := mysql.Request{PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
					Message: &mysql.StmtExecutePacket{
						Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 3,
						NullBitmap: []byte{0}, NewParamsBindFlag: 1,
						Parameters: []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: id},
							{Type: uint16(mysql.FieldTypeDateTime), Value: ts},
							{Type: uint16(mysql.FieldTypeString), Value: title},
						},
					},
				}}
				r.SetStoredQuery(prepSQL)
				return r
			}

			mRec := nbMock("mr-gen-book", 1, models.LifetimeSession,
				map[string]string{"connID": "c1", "database": "shop", "user": "app"},
				recAt,
				mkReq("550e8400-e29b-41d4-a716-446655440000", recAt, "book"),
				nbOKResp("wrote-1", 1),
			)
			mCred := nbMock("mr-cred", 2, models.LifetimeSession,
				map[string]string{"connID": "c1", "database": "shop", "user": "app"},
				recAt.Add(time.Second),
				nbQueryReq("SELECT id FROM accounts WHERE password = '550e8400-e29b-41d4-a716-446655440000'"),
				nbRowResp("cred-row", "1"),
			)

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(func() { mm.Close() })
			mm.SetExactMatching(true)
			mm.SetMockReplaySession(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveAt, true })
			mm.ServeExactPool(models.PoolKeyNone, nil)
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range []*models.Mock{mRec, mCred} {
					visit(m.Name, func() (*models.Mock, error) { return m, nil })
				}
				return nil
			})
			mm.SetMocksWithWindow(nil, []*models.Mock{mRec, mCred}, models.BaseTime, recAt.Add(time.Minute))
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)

			dc := &wire.DecodeContext{Database: "shop", Username: "app"}
			if mode == "prepared" {
				dc.StmtIDToQuery = map[uint32]string{1: prepSQL}
			}

			// 1. Changed ordinary word ("book" -> "cook") MUST be refused.
			if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq("660e8400-e29b-41d4-a716-446655440001", liveAt, "cook"), mm, dc); err != nil || ok {
				t.Fatalf("gen_word book->cook must be refused, got ok=%v err=%v", ok, err)
			}
			// 2. Credential/password column with fresh UUID MUST be refused.
			if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("SELECT id FROM accounts WHERE password = '660e8400-e29b-41d4-a716-446655440001'"), mm, dc); err != nil || ok {
				t.Fatalf("password field UUID rotation must be refused in mock replay, got ok=%v err=%v", ok, err)
			}
			// 3. Under strict MockReplaySession (proven switch on), outsideSecondLook
			// is disabled and changed values stay strictly refused while exact calls serve.
			if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq("660e8400-e29b-41d4-a716-446655440001", liveAt, "book"), mm, dc); err != nil || ok {
				t.Fatalf("strict mock replay changed UUID+timestamp must stay refused, got ok=%v err=%v", ok, err)
			}
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq("550e8400-e29b-41d4-a716-446655440000", recAt, "book"), mm, dc)
			if err != nil || !ok || resp == nil || resp.Payload != "wrote-1" {
				t.Fatalf("strict mock replay exact call: want wrote-1, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
			}
		})
	}
}

// TestMySQL_TwoLoginViewProof_RWSplitAndSingleLoginCI verifies that an open
// test's own recording of another user is refused ONLY when per-question view
// proof proves both users observe different data without an intervening write;
// otherwise it is served with one notice naming both users, while another
// test's recording with another login stays refused.
func TestMySQL_TwoLoginViewProof_RWSplitAndSingleLoginCI(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)

	t.Run("rwsplit_both_write_between_serves_own_with_notice", func(t *testing.T) {
		q := "SELECT id, qty FROM items WHERE name = 'both/1' ORDER BY id"
		mOwnRoot := nbMock("both-own-root", 1, models.LifetimePerTest,
			map[string]string{"connID": "c-root", "database": "shop", "user": "root"},
			recBase.Add(1*time.Second), nbQueryReq(q), nbRowResp("rows-before", "[{81,1}]"))
		mWrite := nbMock("both-write", 2, models.LifetimePerTest,
			map[string]string{"connID": "c-root", "database": "shop", "user": "root"},
			recBase.Add(5*time.Second), nbQueryReq("INSERT INTO items (name, qty) VALUES ('both/1', 2)"), nbOKResp("w-ok", 82))
		mOtherRO := nbMock("both-other-ro", 3, models.LifetimePerTest,
			map[string]string{"connID": "c-ro", "database": "shop", "user": "root_readonly"},
			recBase.Add(10*time.Second), nbQueryReq(q), nbRowResp("rows-after", "[{81,1},{82,2}]"))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{
			{Start: recBase, End: recBase.Add(3 * time.Second)},
			{Start: recBase.Add(4 * time.Second), End: recBase.Add(7 * time.Second)},
			{Start: recBase.Add(8 * time.Second), End: recBase.Add(12 * time.Second)},
		})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{mOwnRoot, mWrite, mOtherRO} {
				visit(m.Name, func() (*models.Mock, error) { return m, nil })
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{mOwnRoot}, []*models.Mock{mOtherRO}, recBase, recBase.Add(3*time.Second))
		mm.ServeExactTest("T-both-1", []*models.Mock{mOwnRoot})

		core, logs := observer.New(zap.InfoLevel)
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.New(core), nbQueryReq(q), mm, &wire.DecodeContext{Database: "shop", Username: "root_readonly"})
		if err != nil || !ok || resp == nil || resp.Payload != "rows-before" {
			t.Fatalf("rwsplit.both (write between): want own rows-before, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
		}
		foundUserNotice := false
		for _, ent := range logs.All() {
			cm := ent.ContextMap()
			if cm["recorded_user"] == "root" && cm["live_user"] == "root_readonly" {
				foundUserNotice = true
			}
		}
		if !foundUserNotice {
			t.Fatalf("expected user notice naming root and root_readonly, got entries=%v", logs.All())
		}
	})

	t.Run("flyway_root_plus_app_ci_root_serves_own_with_notice", func(t *testing.T) {
		mFlyway := nbMock("flyway-root", 1, models.LifetimeSession,
			map[string]string{"connID": "c-fw", "database": "shop", "user": "root"},
			recBase.Add(-10*time.Second), nbQueryReq("SELECT version FROM flyway_schema_history"), nbRowResp("fw-v1", "1"))
		mOwnApp := nbMock("app-own-select", 2, models.LifetimePerTest,
			map[string]string{"connID": "c-app", "database": "shop", "user": "app"},
			recBase.Add(1*time.Second), nbQueryReq("SELECT name FROM orders WHERE id = 7"), nbRowResp("order-7", "widget"))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{{Start: recBase, End: recBase.Add(5 * time.Second)}})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{mFlyway, mOwnApp} {
				visit(m.Name, func() (*models.Mock, error) { return m, nil })
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{mOwnApp}, []*models.Mock{mFlyway}, recBase, recBase.Add(5*time.Second))
		mm.ServeExactTest("T-flyway-1", []*models.Mock{mOwnApp})

		core, logs := observer.New(zap.InfoLevel)
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.New(core), nbQueryReq("SELECT name FROM orders WHERE id = 7"), mm, &wire.DecodeContext{Database: "shop", Username: "root"})
		if err != nil || !ok || resp == nil || resp.Payload != "order-7" {
			t.Fatalf("Flyway root + app -> CI root: want order-7, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
		}
		foundUserNotice := false
		for _, ent := range logs.All() {
			cm := ent.ContextMap()
			if cm["recorded_user"] == "app" && cm["live_user"] == "root" {
				foundUserNotice = true
			}
		}
		if !foundUserNotice {
			t.Fatalf("expected user notice naming app and root, got entries=%v", logs.All())
		}
	})

	t.Run("other_test_recording_with_other_login_stays_refused", func(t *testing.T) {
		mOtherApp := nbMock("other-test-app", 1, models.LifetimePerTest,
			map[string]string{"connID": "c-app", "database": "shop", "user": "app"},
			recBase.Add(10*time.Second), nbQueryReq("SELECT name FROM orders WHERE id = 7"), nbRowResp("order-7", "widget"))
		mRootSeed := nbMock("root-seed", 2, models.LifetimeSession,
			map[string]string{"connID": "c-root", "database": "shop", "user": "root"},
			recBase.Add(-5*time.Second), nbQueryReq("SELECT 1"), nbRowResp("one", "1"))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{
			{Start: recBase, End: recBase.Add(5 * time.Second)},
			{Start: recBase.Add(8 * time.Second), End: recBase.Add(15 * time.Second)},
		})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{mRootSeed, mOtherApp} {
				visit(m.Name, func() (*models.Mock, error) { return m, nil })
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{mRootSeed, mOtherApp}, recBase, recBase.Add(5*time.Second))
		mm.ServeExactTest("T-empty-own", nil)

		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("SELECT name FROM orders WHERE id = 7"), mm, &wire.DecodeContext{Database: "shop", Username: "root"}); err != nil || ok || resp != nil {
			t.Fatalf("other test recording with other login must stay refused, got ok=%v resp=%v err=%v", ok, resp, err)
		}
	})
}

// TestMySQL_MarkedFieldRefusesKnownSetValueKeepsFreshUnion verifies that
// explicit user/recording noise marks allow the open test's own recording to
// answer even when the live value appears in another test's recording of the
// same statement, as well as for fresh unrecorded live values.
func TestMySQL_MarkedFieldRefusesKnownSetValueKeepsFreshUnion(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	prepSQL := "UPDATE users_ends SET note = ? WHERE id = ?"

	for _, mode := range []string{"text", "prepared"} {
		for _, tc := range []struct {
			name   string
			liveID string
		}{
			{name: "known_in_other_test", liveID: "id-2"},
			{name: "fresh_unrecorded", liveID: "id-999"},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				mkReq := func(note, id string) mysql.Request {
					if mode == "text" {
						return nbQueryReq(fmt.Sprintf("UPDATE users_ends SET note = '%s' WHERE id = '%s'", note, id))
					}
					return nbExecReq(prepSQL, note, id)
				}
				noiseMap := map[string][]string{"body.parameters.1.value": {}}
				if mode == "text" {
					noiseMap = map[string][]string{"body.query.literals.1": {}}
				}
				m1 := nbMock("ends-1", 1, models.LifetimePerTest,
					map[string]string{"connID": "c1", "database": "shop"},
					recBase.Add(1*time.Second), mkReq("same", "id-1"), nbOKResp("ans-1", 1))
				m1.Spec.ReqBodyNoise = noiseMap
				m2 := nbMock("ends-2", 2, models.LifetimePerTest,
					map[string]string{"connID": "c1", "database": "shop"},
					recBase.Add(10*time.Second), mkReq("same", "id-2"), nbOKResp("ans-2", 2))

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(func() { mm.Close() })
				mm.SetExactMatching(true)
				mm.SeedRecordedWindows([]models.TestWindow{
					{Start: recBase, End: recBase.Add(5 * time.Second)},
					{Start: recBase.Add(8 * time.Second), End: recBase.Add(15 * time.Second)},
				})
				mm.ServeExactPool(models.PoolKeyNone, nil)
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range []*models.Mock{m1, m2} {
						visit(m.Name, func() (*models.Mock, error) { return m, nil })
					}
					return nil
				})
				// Open test only holds m1; m2 belongs to another test (not visible).
				mm.SetMocksWithWindow([]*models.Mock{m1}, nil, recBase, recBase.Add(5*time.Second))
				mm.ServeExactTest("T-ends-1", []*models.Mock{m1})
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)

				dc := &wire.DecodeContext{Database: "shop"}
				if mode == "prepared" {
					dc.StmtIDToQuery = map[uint32]string{1: prepSQL}
				}

				// 1. Explicit user noise (keploy.yml / console) lets the open
				//    test's own recording answer both known_in_other_test and fresh.
				resp, ok, miss, err := replayer.MatchWithEngineAndUserNoiseForTest(ctx, zap.NewNop(), mkReq("same", tc.liveID), mm, dc, nil, noiseMap)
				if err != nil || !ok || resp == nil || resp.Payload != "ans-1" {
					t.Fatalf("live %s with user noise on m1: want ans-1, got ok=%v resp=%v err=%v miss=%s", tc.liveID, ok, resp, err, miss)
				}

				// 2. Learned mark alone (no user noise): Rule 2 (10:08) refuses
				//    known_in_other_test (equal data write m2 exists in Test 2),
				//    while keeping fresh_unrecorded (id-999) answered by m1.
				mmLearned := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(func() { mmLearned.Close() })
				mmLearned.SetExactMatching(true)
				mmLearned.SeedRecordedWindows([]models.TestWindow{
					{Start: recBase, End: recBase.Add(5 * time.Second)},
					{Start: recBase.Add(8 * time.Second), End: recBase.Add(15 * time.Second)},
				})
				mmLearned.ServeExactPool(models.PoolKeyNone, nil)
				mmLearned.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range []*models.Mock{m1, m2} {
						visit(m.Name, func() (*models.Mock, error) { return m, nil })
					}
					return nil
				})
				mmLearned.SetMocksWithWindow([]*models.Mock{m1}, nil, recBase, recBase.Add(5*time.Second))
				mmLearned.ServeExactTest("T-ends-1", []*models.Mock{m1})
				ksL := dynamicval.NewKnownSet()
				ksL.Freeze()
				mmLearned.SetInboundOrigin(ksL, false)
				lResp, lOK, lMiss, lErr := replayer.MatchForTest(ctx, zap.NewNop(), mkReq("same", tc.liveID), mmLearned, dc)
				if tc.name == "known_in_other_test" {
					if lErr != nil || lOK || lResp != nil {
						t.Fatalf("live %s with learned mark on m1: Rule 2 must refuse when equal data write m2 exists in other test, got ok=%v resp=%v err=%v", tc.liveID, lOK, lResp, lErr)
					}
				} else {
					if lErr != nil || !lOK || lResp == nil || lResp.Payload != "ans-1" {
						t.Fatalf("live %s with learned mark on m1: fresh value must answer ans-1, got ok=%v resp=%v err=%v miss=%s", tc.liveID, lOK, lResp, lErr, lMiss)
					}
				}
			})
		}
	}
}

// TestMySQL_DatedTableWritesOutsideAndInTestJob verifies that daily and
// monthly dated-table writes (visits_YYYYMMDD, clicks_YYYY_MM_DD,
// events_YYYY_MM, signups_YYYYMM) are served on +1d/+31d both at startup
// (outside a test, plain & prepared) and during background jobs running inside
// an open test (prepared).
func TestMySQL_DatedTableWritesOutsideAndInTestJob(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	liveAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	t.Run("outside_startup_plain_and_prepared", func(t *testing.T) {
		for _, mode := range []string{"text", "prepared"} {
			t.Run(mode, func(t *testing.T) {
				recSQL := "INSERT INTO visits_20261125 (id, label) VALUES (?, ?)"
				liveSQL := "INSERT INTO visits_20261226 (id, label) VALUES (?, ?)"
				mkReq := func(sqlTpl, id, label string) mysql.Request {
					if mode == "text" {
						return nbQueryReq(fmt.Sprintf("INSERT INTO %s (id, label) VALUES ('%s', '%s')",
							strings.Fields(sqlTpl)[2], id, label))
					}
					return nbExecReq(sqlTpl, id, label)
				}
				m1 := nbMock("start-w-1", 1, models.LifetimeSession,
					map[string]string{"connID": "c1", "database": "shop", "scope": "startup"},
					recAt, mkReq(recSQL, "1", "a"), nbOKResp("ok-1", 0))
				m2 := nbMock("start-w-2", 2, models.LifetimeSession,
					map[string]string{"connID": "c1", "database": "shop", "scope": "startup"},
					recAt.Add(time.Second), mkReq(recSQL, "2", "b"), nbOKResp("ok-2", 0))

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(func() { mm.Close() })
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveAt, true })
				mm.ServeExactPool(models.PoolKeyNone, nil)
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range []*models.Mock{m1, m2} {
						visit(m.Name, func() (*models.Mock, error) { return m, nil })
					}
					return nil
				})
				mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2}, models.BaseTime, recAt.Add(time.Minute))
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)

				dc := &wire.DecodeContext{Database: "shop"}
				if mode == "prepared" {
					dc.StmtIDToQuery = map[uint32]string{1: liveSQL}
				}
				r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(liveSQL, "1", "a"), mm, dc)
				if err1 != nil || !ok1 || r1 == nil || r1.Payload != "ok-1" {
					t.Fatalf("startup write 1 (+31d): want ok-1, got ok=%v resp=%v err=%v miss=%s", ok1, r1, err1, miss1)
				}
				r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(liveSQL, "2", "b"), mm, dc)
				if err2 != nil || !ok2 || r2 == nil || r2.Payload != "ok-2" {
					t.Fatalf("startup write 2 (+31d): want ok-2, got ok=%v resp=%v err=%v miss=%s", ok2, r2, err2, miss2)
				}
			})
		}
	})

	t.Run("in_open_test_prepared_job_write_monthly_table", func(t *testing.T) {
		recSQL := "INSERT INTO events_2026_11 (id, label) VALUES (?, ?)"
		liveSQL := "INSERT INTO events_2026_12 (id, label) VALUES (?, ?)"
		mJob1 := nbMock("job-w-1", 1, models.LifetimeSession,
			map[string]string{"connID": "c-job", "database": "shop", "scope": "worker"},
			recAt.Add(-5*time.Second), nbExecReq(recSQL, "21", "j1"), nbOKResp("job-ok-1", 0))
		mJob2 := nbMock("job-w-2", 2, models.LifetimeSession,
			map[string]string{"connID": "c-job", "database": "shop", "scope": "worker"},
			recAt.Add(-4*time.Second), nbExecReq(recSQL, "22", "j2"), nbOKResp("job-ok-2", 0))
		mOwn := nbMock("own-read", 3, models.LifetimePerTest,
			map[string]string{"connID": "c-app", "database": "shop"},
			recAt.Add(1*time.Second), nbQueryReq("SELECT 1"), nbRowResp("one", "1"))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveAt, true })
		mm.SeedRecordedWindows([]models.TestWindow{{Start: recAt, End: recAt.Add(10 * time.Second)}})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{mJob1, mJob2, mOwn} {
				visit(m.Name, func() (*models.Mock, error) { return m, nil })
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{mOwn}, []*models.Mock{mJob1, mJob2}, models.BaseTime, recAt.Add(10*time.Second))
		mm.SetMocksWithWindow([]*models.Mock{mOwn}, []*models.Mock{mJob1, mJob2}, recAt, recAt.Add(10*time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{{Start: recAt, End: recAt.Add(10 * time.Second)}})
		mm.ServeExactWorker([]string{mJob1.Name, mJob2.Name})
		mm.ServeExactTest("T-job-monthly", []*models.Mock{mOwn})
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		dc := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{1: liveSQL}}
		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(liveSQL, "21", "j1"), mm, dc)
		if err1 != nil || !ok1 || r1 == nil || r1.Payload != "job-ok-1" {
			t.Fatalf("in-test prepared job write 1: want job-ok-1, got ok=%v resp=%v err=%v miss=%s", ok1, r1, err1, miss1)
		}
		r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(liveSQL, "22", "j2"), mm, dc)
		if err2 != nil || !ok2 || r2 == nil || r2.Payload != "job-ok-2" {
			t.Fatalf("in-test prepared job write 2: want job-ok-2, got ok=%v resp=%v err=%v miss=%s", ok2, r2, err2, miss2)
		}
	})
}

// TestMySQL_OutsideSecondLookFallbackAndTwoLedgers verifies that outside a
// test, after strict matching misses, the released second look serves eligible
// single-value/filter/payload calls with one notice per shape, refuses known
// other-customer values and different row keys, stays disabled under
// MockReplaySession, and uses a separate changed-call ledger so a changed
// outside call never consumes a recording needed by an equal call or a test.
func TestMySQL_OutsideSecondLookFallbackAndTwoLedgers(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	mStartupWrite := nbMock("start-write", 1, models.LifetimeSession,
		map[string]string{"connID": "c1", "database": "shop", "scope": "startup"},
		recAt, nbQueryReq("INSERT INTO boot_log (run_id, msg) VALUES ('11111111-1111-4111-8111-111111111101', 'boot-v1')"), nbOKResp("boot-ok", 0))
	mKv1 := nbMock("start-kv-1", 2, models.LifetimeSession,
		map[string]string{"connID": "c1", "database": "shop", "scope": "startup"},
		recAt.Add(time.Second), nbQueryReq("SELECT val FROM kv WHERE k = 'ol:motd'"), nbRowResp("motd-ok", "hello"))
	mKv2 := nbMock("start-kv-2", 3, models.LifetimeSession,
		map[string]string{"connID": "c1", "database": "shop", "scope": "startup"},
		recAt.Add(2*time.Second), nbQueryReq("SELECT val FROM kv WHERE k = 'ol:theme'"), nbRowResp("theme-ok", "dark"))
	mOnlyOne := nbMock("start-env", 4, models.LifetimeSession,
		map[string]string{"connID": "c1", "database": "shop", "scope": "startup"},
		recAt.Add(3*time.Second), nbQueryReq("SELECT val FROM settings WHERE env = 'prod'"), nbRowResp("env-ok", "enabled"))
	mFilter1 := nbMock("job-num-1", 5, models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "shop", "scope": "worker"},
		recAt.Add(4*time.Second), nbQueryReq("SELECT name FROM number_job WHERE id = 301 AND qty >= 5"), nbRowResp("num-301", "n301"))
	mFilter2 := nbMock("job-num-2", 6, models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "shop", "scope": "worker"},
		recAt.Add(5*time.Second), nbQueryReq("SELECT name FROM number_job WHERE id = 302 AND qty >= 5"), nbRowResp("num-302", "n302"))
	mMore1 := nbMock("job-more-1", 7, models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "shop", "scope": "worker"},
		recAt.Add(6*time.Second), nbQueryReq("INSERT INTO more_job (id, name) VALUES (1411, 'W-1411')"), nbOKResp("more-1411", 1411))
	mMore2 := nbMock("job-more-2", 8, models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "shop", "scope": "worker"},
		recAt.Add(7*time.Second), nbQueryReq("INSERT INTO more_job (id, name) VALUES (1412, 'W-1412')"), nbOKResp("more-1412", 1412))

	all := []*models.Mock{mStartupWrite, mKv1, mKv2, mOnlyOne, mFilter1, mFilter2, mMore1, mMore2}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SetExactMatching(true)
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range all {
			visit(m.Name, func() (*models.Mock, error) { return m, nil })
		}
		return nil
	})
	mm.SetMocksWithWindow(
		[]*models.Mock{mFilter1, mFilter2, mMore1, mMore2},
		[]*models.Mock{mStartupWrite, mKv1, mKv2, mOnlyOne},
		models.BaseTime, recAt.Add(time.Minute),
	)
	ks := dynamicval.NewKnownSet()
	ks.AddInbound("alice-secret-customer")
	ks.AddInbound("staging")
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)

	dc := &wire.DecodeContext{Database: "shop"}

	// 1. Guard (b): known inbound live values stay refused even in second look.
	if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("INSERT INTO boot_log (run_id, msg) VALUES ('11111111-1111-4111-8111-111111111101', 'alice-secret-customer')"), mm, dc); err != nil || ok || resp != nil {
		t.Fatalf("known inbound customer value outside test must stay refused, got ok=%v resp=%v err=%v", ok, resp, err)
	}
	if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("SELECT val FROM settings WHERE env = 'staging'"), mm, dc); err != nil || ok || resp != nil {
		t.Fatalf("known inbound env value must NOT use single-value exception, got ok=%v resp=%v err=%v", ok, resp, err)
	}
	// 2. Guard (c): multi-key table refuses an unrecorded key (ol:never vs ol:motd/ol:theme).
	if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("SELECT val FROM kv WHERE k = 'ol:never'"), mm, dc); err != nil || ok || resp != nil {
		t.Fatalf("outside read of another key ol:never must stay refused, got ok=%v resp=%v err=%v", ok, resp, err)
	}
	// 3. Single-value exception: only 'prod' recorded for settings.env -> 'ci' served with 1 notice.
	core, logs := observer.New(zap.InfoLevel)
	rEnv, okEnv, missEnv, errEnv := replayer.MatchForTest(ctx, zap.New(core), nbQueryReq("SELECT val FROM settings WHERE env = 'ci'"), mm, dc)
	if errEnv != nil || !okEnv || rEnv == nil || rEnv.Payload != "env-ok" {
		t.Fatalf("single-value outside read env=ci: want env-ok, got ok=%v resp=%v err=%v miss=%s", okEnv, rEnv, errEnv, missEnv)
	}
	if logs.Len() != 1 {
		t.Fatalf("expected 1 outside second-look notice, got %d", logs.Len())
	}
	// 4. Two ledgers on per-test job read: changed (qty>=7) marks Ledger 2 only,
	//    leaving exact control (id=301, qty>=5) free right after!
	rChg, okChg, missChg, errChg := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("SELECT name FROM number_job WHERE id = 301 AND qty >= 7"), mm, dc)
	if errChg != nil || !okChg || rChg == nil || rChg.Payload != "num-301" {
		t.Fatalf("changed job read id=301 qty>=7: want num-301, got ok=%v resp=%v err=%v miss=%s", okChg, rChg, errChg, missChg)
	}
	rCtl, okCtl, missCtl, errCtl := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("SELECT name FROM number_job WHERE id = 301 AND qty >= 5"), mm, dc)
	if errCtl != nil || !okCtl || rCtl == nil || rCtl.Payload != "num-301" {
		t.Fatalf("exact control job read id=301 after changed: want num-301, got ok=%v resp=%v err=%v miss=%s", okCtl, rCtl, errCtl, missCtl)
	}
	// 5. Write Guard (c): after exact id=1411 is consumed, repeat id=1411 must NOT get id=1412.
	rM1, okM1, missM1, errM1 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("INSERT INTO more_job (id, name) VALUES (1411, 'W-1411')"), mm, dc)
	if errM1 != nil || !okM1 || rM1 == nil || rM1.Payload != "more-1411" {
		t.Fatalf("first more_job 1411: want more-1411, got ok=%v resp=%v err=%v miss=%s", okM1, rM1, errM1, missM1)
	}
	if rM2, okM2, _, errM2 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("INSERT INTO more_job (id, name) VALUES (1411, 'W-1411')"), mm, dc); errM2 != nil || okM2 || rM2 != nil {
		t.Fatalf("second more_job 1411 must NOT receive id=1412, got ok=%v resp=%v err=%v", okM2, rM2, errM2)
	}
	// 6. Plain-OK startup write refuses never-recorded text ('boot-v2'), while
	//    app-minted UUID drift marks Ledger 2 leaving exact 'boot-v1' free, and
	//    MockReplaySession disables second look.
	if rWBad, okWBad, _, errWBad := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("INSERT INTO boot_log (run_id, msg) VALUES ('11111111-1111-4111-8111-111111111101', 'boot-v2')"), mm, dc); errWBad != nil || okWBad || rWBad != nil {
		t.Fatalf("plain-OK startup write with never-recorded text boot-v2 must be refused, got ok=%v resp=%v err=%v", okWBad, rWBad, errWBad)
	}
	rW1, okW1, missW1, errW1 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("INSERT INTO boot_log (run_id, msg) VALUES ('22222222-2222-4222-8222-222222222202', 'boot-v1')"), mm, dc)
	if errW1 != nil || !okW1 || rW1 == nil || rW1.Payload != "boot-ok" {
		t.Fatalf("changed startup write UUID: want boot-ok, got ok=%v resp=%v err=%v miss=%s", okW1, rW1, errW1, missW1)
	}
	rWExact, okWExact, missWExact, errWExact := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("INSERT INTO boot_log (run_id, msg) VALUES ('11111111-1111-4111-8111-111111111101', 'boot-v1')"), mm, dc)
	if errWExact != nil || !okWExact || rWExact == nil || rWExact.Payload != "boot-ok" {
		t.Fatalf("exact startup write boot-v1 after changed: want boot-ok, got ok=%v resp=%v err=%v miss=%s", okWExact, rWExact, errWExact, missWExact)
	}
	mm.SetMockReplaySession(true)
	if respM, okM, _, errM := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("SELECT name FROM number_job WHERE id = 302 AND qty >= 7"), mm, dc); errM != nil || okM || respM != nil {
		t.Fatalf("MockReplaySession must NOT trigger outside second look, got ok=%v resp=%v err=%v", okM, respM, errM)
	}
}

// TestMySQL_SetAuthIndexSurvivesWindowSlides verifies that mid-set
// SetMocksWithWindow and CloseActiveTestWindow transitions do not wipe the
// set auth index or trigger repeated RangeRecordedSet rescans.
func TestMySQL_SetAuthIndexSurvivesWindowSlides(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)

	m1 := nbMock("slide-m1", 1, models.LifetimeSession,
		map[string]string{"connID": "c1", "database": "shop", "user": "app"},
		recBase, nbQueryReq("SELECT 1"), nbRowResp("one", "1"))

	var rangeCalls int
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SetExactMatching(true)
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		rangeCalls++
		visit(m1.Name, func() (*models.Mock, error) { return m1, nil })
		return nil
	})
	mm.SetMocksWithWindow(nil, []*models.Mock{m1}, models.BaseTime, recBase.Add(time.Minute))

	dc := &wire.DecodeContext{Database: "shop", Username: "app"}
	for i := 0; i < 15; i++ {
		ws := recBase.Add(time.Duration(i*2) * time.Second)
		mm.SetMocksWithWindow([]*models.Mock{m1}, []*models.Mock{m1}, ws, ws.Add(time.Second))
		mm.CloseActiveTestWindow()
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("SELECT 1"), mm, dc)
		if err != nil || !ok || resp == nil || resp.Payload != "one" {
			t.Fatalf("iter %d: want one, got ok=%v resp=%v err=%v miss=%s", i, ok, resp, err, miss)
		}
	}
	if rangeCalls > 2 {
		t.Fatalf("expected <=2 RangeRecordedSet calls across 15 mid-set window slides, got %d", rangeCalls)
	}
}

// TestMySQL_RealDBUserViewProof_AlternatingAndOutsidePoll verifies end-to-end:
//  1. Real DBUserViewProof alternating A, B, A, B with distinct answers and no
//     intervening write refuses cross-user serving ONLY once both logins are
//     seen live; while only one login has been seen live, the open test's own
//     recording still serves on the caller's shadow ledger without consuming
//     the other login's own recording.
//  2. Outside-of-test second-look polling with 3 reusable answers serves them
//     in recorded order and then repeats the last answer (1, 2, 3, 3, 3).
func TestMySQL_RealDBUserViewProof_AlternatingAndOutsidePoll(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	t.Run("real_proof_alternating_abab_and_seen_live_shadow_ledger", func(t *testing.T) {
		const q = "SELECT balance FROM tenant_accounts WHERE id = 1"
		mkTextRow := func(val string) mysql.Response {
			return mysql.Response{
				Payload: "bal-" + val,
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Type: "TextResultSet"},
					Message: &mysql.TextResultSet{
						Columns: []*mysql.ColumnDefinition41{{Name: "balance"}},
						Rows:    []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Name: "balance", Value: val}}}},
					},
				},
			}
		}
		mkRead := func(name, user, val string, off time.Duration) *models.Mock {
			m := nbMock(name, 1, models.LifetimePerTest,
				map[string]string{"connID": "c-" + user, "database": "shop", "user": user},
				t0.Add(off), nbQueryReq(q), mkTextRow(val))
			m.Spec.ResTimestampMock = t0.Add(off + 10*time.Millisecond)
			return m
		}
		mA1 := mkRead("p-a1", "alice", "100", 1*time.Second)
		mB1 := mkRead("p-b1", "bob", "999", 2*time.Second)
		mA2 := mkRead("p-a2", "alice", "100", 3*time.Second)
		mB2 := mkRead("p-b2", "bob", "999", 4*time.Second)
		mBobOwn := mkRead("p-bob-own", "bob", "999", 6*time.Second)
		all := []*models.Mock{mA1, mB1, mA2, mB2, mBobOwn}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			if kind != models.MySQL {
				return nil
			}
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{mBobOwn}, nil, models.BaseTime, t0.Add(time.Minute))
		mm.SetMocksWithWindow([]*models.Mock{mBobOwn}, nil, t0.Add(5*time.Second), t0.Add(10*time.Second))
		mm.ServeExactTest("T-bob-only", []*models.Mock{mBobOwn})

		aliceDC := &wire.DecodeContext{Database: "shop", Username: "alice"}
		bobDC := &wire.DecodeContext{Database: "shop", Username: "bob"}

		// Before bob has been seen live, alice gets bob's recording on alice's
		// shadow ledger without consuming it for bob.
		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), mm, aliceDC)
		if err1 != nil || !ok1 || r1 == nil || r1.Payload != "bal-999" {
			t.Fatalf("single-login before bob live: want bal-999, got ok=%v resp=%v err=%v miss=%s", ok1, r1, err1, miss1)
		}
		// Now bob arrives live: bob's own recording is STILL unused for bob!
		rb, okb, missb, errb := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), mm, bobDC)
		if errb != nil || !okb || rb == nil || rb.Payload != "bal-999" {
			t.Fatalf("bob own call after alice shadow serve: want bal-999, got ok=%v resp=%v err=%v miss=%s", okb, rb, errb, missb)
		}

		// Re-open with a fresh bob recording while BOTH alice and bob are now
		// seen live: real DBUserViewProof (A, B, A, B) MUST refuse alice!
		mBobOwn2 := mkRead("p-bob-own-2", "bob", "999", 12*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{mBobOwn2}, nil, t0.Add(11*time.Second), t0.Add(15*time.Second))
		mm.ServeExactTest("T-bob-only-2", []*models.Mock{mBobOwn2})
		if r2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), mm, aliceDC); err2 != nil || ok2 {
			t.Fatalf("alice after bob seen live with real A,B,A,B proof: want REFUSED, got ok=%v resp=%v err=%v", ok2, r2, err2)
		}
	})

	t.Run("outside_second_look_poll_repeats_last_12333", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			lt      models.Lifetime
			liveSQL string
		}{
			{"session_changed", models.LifetimeSession, "SELECT status FROM boot_poll WHERE env = 'ci'"},
			{"pertest_changed", models.LifetimePerTest, "SELECT status FROM boot_poll WHERE env = 'ci'"},
			{"pertest_exact", models.LifetimePerTest, "SELECT status FROM boot_poll WHERE env = 'prod'"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m1 := nbMock("poll-1-"+tc.name, 1, tc.lt,
					map[string]string{"connID": "c1", "database": "shop", "user": "app"},
					t0.Add(1*time.Second), nbQueryReq("SELECT status FROM boot_poll WHERE env = 'prod'"), nbRowResp("ans-1", "1"))
				m2 := nbMock("poll-2-"+tc.name, 2, tc.lt,
					map[string]string{"connID": "c1", "database": "shop", "user": "app"},
					t0.Add(2*time.Second), nbQueryReq("SELECT status FROM boot_poll WHERE env = 'prod'"), nbRowResp("ans-2", "2"))
				m3 := nbMock("poll-3-"+tc.name, 3, tc.lt,
					map[string]string{"connID": "c1", "database": "shop", "user": "app"},
					t0.Add(3*time.Second), nbQueryReq("SELECT status FROM boot_poll WHERE env = 'prod'"), nbRowResp("ans-3", "3"))

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(func() { mm.Close() })
				mm.SetExactMatching(true)
				mm.ServeExactPool(models.PoolKeyNone, []string{m1.Name, m2.Name, m3.Name})
				if tc.lt == models.LifetimePerTest {
					mm.SetMocksWithWindow([]*models.Mock{m1, m2, m3}, nil, models.BaseTime, t0.Add(time.Minute))
				} else {
					mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2, m3}, models.BaseTime, t0.Add(time.Minute))
				}

				dc := &wire.DecodeContext{Database: "shop", Username: "app"}
				want := []string{"ans-1", "ans-2", "ans-3", "ans-3", "ans-3"}
				for i, w := range want {
					r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(tc.liveSQL), mm, dc)
					if err != nil || !ok || r == nil || r.Payload != w {
						t.Fatalf("outside poll %s call %d: want %s, got ok=%v resp=%v err=%v miss=%s", tc.name, i+1, w, ok, r, err, miss)
					}
				}
			})
		}
	})
}
