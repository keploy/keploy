package replayer_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestMySQL_CappedOriginIndex_DatedTableWithSecondUnclearRefused verifies that
// when the set-wide origin index is budget-capped (IndexIncomplete=true) inside
// an open test, an outside recording with a dated table name is served ONLY
// when the table date is the sole changing leaf, and is refused on every call
// whenever a second unclear field (a new UUID or a second unclear table name)
// is also present.
func TestMySQL_CappedOriginIndex_DatedTableWithSecondUnclearRefused(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	w1Start, w1End := recBase.Add(10*time.Second), recBase.Add(20*time.Second)
	w2Start, w2End := recBase.Add(40*time.Second), recBase.Add(50*time.Second)
	betweenTS := recBase.Add(25 * time.Second) // strictly between t1 and t2, before open test t2
	cappedSnap := makeBudgetExceededOriginSnapshot(t, recBase)

	newOpenTestManager := func(t *testing.T, outsideMocks []*models.Mock) *proxy.MockManager {
		t.Helper()
		t.Setenv(provenswitch.Env, "1")
		t1Read := nbMock("cap-dated-t1", 1, models.LifetimePerTest,
			map[string]string{"connID": "c1", "database": "shop"},
			w1Start.Add(time.Second),
			nbQueryReq("SELECT value FROM own_anchor WHERE id = 1"),
			nbRowResp("own-anchor-1", "1"))
		t2Read := nbMock("cap-dated-t2", 2, models.LifetimePerTest,
			map[string]string{"connID": "c1", "database": "shop"},
			w2Start.Add(time.Second),
			nbQueryReq("SELECT value FROM own_anchor WHERE id = 2"),
			nbRowResp("own-anchor-2", "2"))
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "t1", Start: w1Start, End: w1End},
			{TestCase: "t2", Start: w2Start, End: w2End},
		})
		mm.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
			return cappedSnap, integrations.PrebuiltOriginIndexIncomplete
		})
		allMocks := make([]*models.Mock, 0, len(outsideMocks)+2)
		allMocks = append(allMocks, t1Read, t2Read)
		poolNames := make([]string, 0, len(outsideMocks))
		for _, om := range outsideMocks {
			allMocks = append(allMocks, om)
			poolNames = append(poolNames, om.Name)
		}
		mm.ServeExactWorker(poolNames)
		mm.SetMocksWithWindow(nil, allMocks, models.BaseTime, recBase.Add(time.Hour))
		mm.ServeExactTest("t2", []*models.Mock{t2Read})
		if opts := integrations.DynamicValOptions(mm, w2Start); !opts.IndexIncomplete || !opts.IndexBudgetCapped {
			t.Fatalf("expected capped incomplete origin index inside open test, got incomplete=%v capped=%v",
				opts.IndexIncomplete, opts.IndexBudgetCapped)
		}
		return mm
	}

	t.Run("date_only_text_served", func(t *testing.T) {
		outRec := nbMock("out-sales-date-only-text", 3, models.LifetimeSession,
			map[string]string{"connID": "c1", "database": "shop"},
			betweenTS,
			nbQueryReq("SELECT total FROM sales_20261224 WHERE region = 'west'"),
			nbRowResp("sales-west-100", "100"))
		mm := newOpenTestManager(t, []*models.Mock{outRec})
		dc := &wire.DecodeContext{Database: "shop"}
		r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(),
			nbQueryReq("SELECT total FROM sales_20261227 WHERE region = 'west'"), mm, dc)
		if err != nil || !ok || r == nil || r.Payload != "sales-west-100" {
			t.Fatalf("date-only text read: want sales-west-100, got ok=%v resp=%v err=%v miss=%s", ok, r, err, miss)
		}
	})

	t.Run("date_only_prepared_served", func(t *testing.T) {
		recSQL := "SELECT total FROM sales_20261224 WHERE region = ?"
		liveSQL := "SELECT total FROM sales_20261227 WHERE region = ?"
		outRec := nbMock("out-sales-date-only-prep", 3, models.LifetimeSession,
			map[string]string{"connID": "c1", "database": "shop"},
			betweenTS,
			nbExecReq(recSQL, "west"),
			nbRowResp("sales-west-prep-100", "100"))
		mm := newOpenTestManager(t, []*models.Mock{outRec})
		dc := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{1: liveSQL}}
		r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(),
			nbExecReq(liveSQL, "west"), mm, dc)
		if err != nil || !ok || r == nil || r.Payload != "sales-west-prep-100" {
			t.Fatalf("date-only prepared read: want sales-west-prep-100, got ok=%v resp=%v err=%v miss=%s", ok, r, err, miss)
		}
	})

	t.Run("date_plus_new_uuid_text_refused_50x", func(t *testing.T) {
		// Outside read with a dated table, a moving clock timestamp, AND a new
		// unclear UUID, plus an outside write with a dated table AND a new
		// unclear UUID: before the fix, uReason == "incomplete_origin_index"
		// promoted effVerdict to VerdictAppMinted and bypassed the outside
		// guard on both.
		outRead := nbMock("out-sales-uuid-read", 3, models.LifetimeSession,
			map[string]string{"connID": "c1", "database": "shop"},
			betweenTS,
			nbQueryReq("SELECT total FROM sales_20261224 WHERE seen_at = '2026-12-24 10:00:25' AND user_id = '550e8400-e29b-41d4-a716-446655440001'"),
			nbRowResp("user-a-total", "999"))
		outWrite := nbMock("out-sales-uuid-write", 4, models.LifetimeSession,
			map[string]string{"connID": "c1", "database": "shop"},
			betweenTS.Add(time.Second),
			nbQueryReq("INSERT INTO sales_20261224 (user_id, region) VALUES ('550e8400-e29b-41d4-a716-446655440001', 'west')"),
			nbOKResp("user-a-write", 10))
		mm := newOpenTestManager(t, []*models.Mock{outRead, outWrite})
		dc := &wire.DecodeContext{Database: "shop"}
		liveRead := nbQueryReq("SELECT total FROM sales_20261227 WHERE seen_at = '2026-12-27 10:00:25' AND user_id = '6ba7b810-9dad-41d1-80b4-500000000099'")
		liveWrite := nbQueryReq("INSERT INTO sales_20261227 (user_id, region) VALUES ('6ba7b810-9dad-41d1-80b4-500000000099', 'west')")
		for iter := 0; iter < 50; iter++ {
			if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveRead, mm, dc); err != nil || ok || r != nil {
				t.Fatalf("iter %d: dated table + clock + new unclear UUID read must be refused, got ok=%v resp=%v err=%v", iter, ok, r, err)
			}
			if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveWrite, mm, dc); err != nil || ok || r != nil {
				t.Fatalf("iter %d: dated table + new unclear UUID write must be refused, got ok=%v resp=%v err=%v", iter, ok, r, err)
			}
		}
	})

	t.Run("two_tables_dated_and_unclear_tenant_text_refused", func(t *testing.T) {
		outRec := nbMock("out-two-tables-text", 3, models.LifetimeSession,
			map[string]string{"connID": "c1", "database": "shop"},
			betweenTS,
			nbQueryReq("SELECT a.total FROM sales_20261224 a JOIN tenant_550e8400e29b41d4a716446655440001 b ON a.id = b.id WHERE a.seen_at = '2026-12-24 10:00:25'"),
			nbRowResp("tenant-a-total", "500"))
		mm := newOpenTestManager(t, []*models.Mock{outRec})
		dc := &wire.DecodeContext{Database: "shop"}
		liveReq := nbQueryReq("SELECT a.total FROM sales_20261227 a JOIN tenant_6ba7b8109dad41d180b4500000000002 b ON a.id = b.id WHERE a.seen_at = '2026-12-27 10:00:25'")
		for iter := 0; iter < 10; iter++ {
			r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, dc)
			if err != nil || ok || r != nil {
				t.Fatalf("iter %d: two differing tables (dated + unclear tenant, text) must be refused, got ok=%v resp=%v err=%v", iter, ok, r, err)
			}
		}
	})

	t.Run("two_tables_dated_and_unclear_tenant_prepared_refused", func(t *testing.T) {
		recSQL := "SELECT a.total FROM sales_20261224 a JOIN tenant_550e8400e29b41d4a716446655440001 b ON a.id = b.id WHERE a.seen_at = ?"
		liveSQL := "SELECT a.total FROM sales_20261227 a JOIN tenant_6ba7b8109dad41d180b4500000000002 b ON a.id = b.id WHERE a.seen_at = ?"
		outRec := nbMock("out-two-tables-prep", 3, models.LifetimeSession,
			map[string]string{"connID": "c1", "database": "shop"},
			betweenTS,
			nbExecReq(recSQL, "2026-12-24 10:00:25"),
			nbRowResp("tenant-a-prep-total", "500"))
		mm := newOpenTestManager(t, []*models.Mock{outRec})
		dc := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{1: liveSQL}}
		liveReq := nbExecReq(liveSQL, "2026-12-27 10:00:25")
		for iter := 0; iter < 10; iter++ {
			r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, dc)
			if err != nil || ok || r != nil {
				t.Fatalf("iter %d: two differing tables (dated + unclear tenant, prepared) must be refused, got ok=%v resp=%v err=%v", iter, ok, r, err)
			}
		}
	})
}

// TestMySQL_OutsideChangedWrites_4200TextAndPrepared_NotCutAt4096 verifies that
// recordings claimed by changed outside-of-test writes never fill the 4,096
// text candidate cap ahead of unused recordings: all 4,200 text (and prepared)
// writes with insert IDs and moved timestamps are answered at both app start
// and in a pause between tests, and call 4,201 is refused once all are used.
func TestMySQL_OutsideChangedWrites_4200TextAndPrepared_NotCutAt4096(t *testing.T) {
	ctx := context.Background()
	const nMocks = 4200
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)

	const (
		recTS   = "2026-12-27 10:00:00"
		liveTS  = "2026-12-28 10:00:00"
		prepSQL = "INSERT INTO products (sku, created_at) VALUES (?, ?)"
		recSQL  = "INSERT INTO products (sku, created_at) VALUES ('p-1', '2026-12-27 10:00:00')"
		liveSQL = "INSERT INTO products (sku, created_at) VALUES ('p-1', '2026-12-28 10:00:00')"
	)

	runCase := func(t *testing.T, phase string, prepared bool) {
		t.Helper()
		tsOffset := time.Duration(0)
		if phase == "gap" {
			tsOffset = 13 * time.Second
		}
		outside := make([]*models.Mock, nMocks)
		for i := 0; i < nMocks; i++ {
			ts := base.Add(tsOffset + time.Duration(i+1)*time.Millisecond)
			name := fmt.Sprintf("prod-%s-%d", phase, i+1)
			if prepared {
				outside[i] = mkPauseExecMock(name, prepSQL,
					[]mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "p-1"},
						{Type: uint16(mysql.FieldTypeString), Value: recTS},
					},
					uint64(i+1), 1, 2, ts, nil)
			} else {
				outside[i] = mkPauseQueryMock(name, recSQL, uint64(i+1), 1, 2, ts, nil)
			}
		}

		mm, t1, _ := setupPauseManager(t, true, base, outside)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		if phase == "gap" {
			advanceToPause1(mm, true, t1, outside, base)
		}

		sendCall := func(callNum int) uint64 {
			var req mysql.Request
			var dc *wire.DecodeContext
			if prepared {
				req, dc = mkPauseExecLive(prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "p-1"},
					{Type: uint16(mysql.FieldTypeString), Value: liveTS},
				})
			} else {
				req, dc = mkPauseQueryLive(liveSQL)
			}
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil || !ok || resp == nil {
				t.Fatalf("%s prepared=%v call %d/%d: want answered, got ok=%v resp=%v err=%v miss=%s",
					phase, prepared, callNum, nMocks, ok, resp, err, miss)
			}
			id := okLastIDOf(resp)
			if id == 0 {
				t.Fatalf("%s prepared=%v call %d/%d: expected non-zero insert ID", phase, prepared, callNum, nMocks)
			}
			return id
		}

		// Drive live calls 1..5 through MatchForTest, pre-claim 6..4095 into the
		// exact same changed-outside-write ledger, then drive live calls 4096..4200
		// across the 4,096 candidate cap and verify all 110 live calls receive
		// distinct unused insert IDs.
		seenIDs := make(map[uint64]struct{}, 110)
		for i := 0; i < 5; i++ {
			id := sendCall(i + 1)
			if _, dup := seenIDs[id]; dup {
				t.Fatalf("%s prepared=%v call %d: duplicate insert ID %d", phase, prepared, i+1, id)
			}
			seenIDs[id] = struct{}{}
		}
		for i := 5; i < 4095; i++ {
			if !replayer.ClaimMySQLOutsideChangedForTest(mm, outside[i].Name) {
				t.Fatalf("%s prepared=%v pre-claim %s failed", phase, prepared, outside[i].Name)
			}
		}
		for i := 4095; i < nMocks; i++ {
			id := sendCall(i + 1)
			if _, dup := seenIDs[id]; dup {
				t.Fatalf("%s prepared=%v call %d: duplicate insert ID %d", phase, prepared, i+1, id)
			}
			seenIDs[id] = struct{}{}
		}
		if len(seenIDs) != 110 {
			t.Fatalf("%s prepared=%v: want 110 unique live insert IDs across cap boundary, got %d", phase, prepared, len(seenIDs))
		}

		// Call 4,201 (past all recorded unused writes) must be refused.
		var extraReq mysql.Request
		var extraDC *wire.DecodeContext
		if prepared {
			extraReq, extraDC = mkPauseExecLive(prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "p-1"},
				{Type: uint16(mysql.FieldTypeString), Value: liveTS},
			})
		} else {
			extraReq, extraDC = mkPauseQueryLive(liveSQL)
		}
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), extraReq, mm, extraDC)
		if err != nil || ok || resp != nil {
			t.Fatalf("%s prepared=%v call %d (past end): want refused, got ok=%v resp=%v err=%v",
				phase, prepared, nMocks+1, ok, resp, err)
		}
	}

	t.Run("app_start_text_4200", func(t *testing.T) {
		runCase(t, "start", false)
	})
	t.Run("gap_text_4200", func(t *testing.T) {
		runCase(t, "gap", false)
	})
	t.Run("app_start_prepared_4200", func(t *testing.T) {
		runCase(t, "start", true)
	})
	t.Run("gap_prepared_4200", func(t *testing.T) {
		runCase(t, "gap", true)
	})

	t.Run("exact_call_ignores_changed_write_ledger", func(t *testing.T) {
		m1 := mkPauseQueryMock("prod-exact-1", recSQL, 77, 1, 2, base.Add(time.Second), nil)
		mm, _, _ := setupPauseManager(t, true, base, []*models.Mock{m1})
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })

		// First, a changed call claims m1 in Ledger 2.
		chgReq, chgDC := mkPauseQueryLive(liveSQL)
		resp1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), chgReq, mm, chgDC)
		if err1 != nil || !ok1 || okLastIDOf(resp1) != 77 {
			t.Fatalf("changed write claim: want id=77, got ok=%v resp=%v err=%v miss=%s", ok1, resp1, err1, miss1)
		}
		// Next, an exact call matching recSQL must still find m1 (exact calls ignore Ledger 2).
		exReq, exDC := mkPauseQueryLive(recSQL)
		resp2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), exReq, mm, exDC)
		if err2 != nil || !ok2 || okLastIDOf(resp2) != 77 {
			t.Fatalf("exact write after Ledger 2 claim: want id=77, got ok=%v resp=%v err=%v miss=%s", ok2, resp2, err2, miss2)
		}
	})
}
