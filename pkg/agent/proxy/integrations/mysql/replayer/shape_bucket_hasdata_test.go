package replayer_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestMySQL_ShapeBucket_HasDataOneBitPerShape_R4Red is the RED-BEFORE test suite
// covering the five failure modes of per-shape
// answer-has-data classification on MySQL write shapes:
//  1. two_users_same_db_isolated: two MySQL users on the same database share
//     the same SQL shape; a data-bearing user must not poison a no-data user.
//  2. single_recording_in_active_pause_honors_whole_shape_has_data: a shape
//     with 1 recording in the active pause and distinct data in another pause
//     must still enforce hasData=true (never fall back to released on totalCount==1).
//  3. data_bearing_65_rows_never_fails_open: a >64-row TextResultSet shape with
//     distinct customer rows must keep hasData=true and refuse extra writes past
//     the recorded count.
//  4. data_bearing_20kib_cells_never_fails_open: a 20 KiB cell TextResultSet
//     shape with distinct customer cells must keep hasData=true without a 16 KiB
//     cap dropping it to hasData=false.
//  5. 600_shapes_never_evict_has_data_bit: building 600 distinct write shapes
//     must never evict or forget shape #0's hasData=true bit while its bucket
//     index remains active.
func TestMySQL_ShapeBucket_HasDataOneBitPerShape_R4Red(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	w1Start := base.Add(10 * time.Minute)
	w1End := w1Start.Add(10 * time.Second)
	w2Start := w1End.Add(10 * time.Minute)
	w2End := w2Start.Add(10 * time.Second)
	windows := []models.TestWindow{
		{TestCase: "t1", Start: w1Start, End: w1End},
		{TestCase: "t2", Start: w2Start, End: w2End},
	}

	mkUUID := func(tag string, i int) string {
		sum := sha256.Sum256([]byte(fmt.Sprintf("r4-red-%s-%d", tag, i)))
		sum[6] = (sum[6] & 0x0f) | 0x40
		sum[8] = (sum[8] & 0x3f) | 0x80
		return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
	}

	wireDiskMM := func(t *testing.T, recs []*models.Mock, startupNames []string) (*proxy.MockManager, *proxy.DiskMocks) {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(32 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		poolNames := make([]string, 0, len(recs))
		for _, r := range recs {
			if err := disk.Add(r); err != nil {
				t.Fatalf("disk.Add(%s): %v", r.Name, err)
			}
			poolNames = append(poolNames, r.Name)
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()
		pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, true, w1Start, logger)
		if err != nil {
			t.Fatalf("NewExactPoolWindow: %v", err)
		}
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedStartupCutoff(w1Start)
		mm.SeedRecordedWindows(windows)
		mm.SetExactPoolWindow(pw)
		mm.SeedBackgroundRecordingsWithStartupOwned(nil, startupNames)
		mm.SetExplicitWorkerStartupMocks(startupNames)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, w2End.Add(time.Hour))
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			return disk.RangeAll(visit)
		})
		mm.SetAppStartRecordingSource(disk.RangeKeys)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordedOfKindRequestsOnly(disk.RangeKindRequestsOnly)
		mm.SetRecordedOfKindFiltered(disk.RangeKindFiltered)
		mm.SetRecordedOfKindPinned(disk.RangePinnedKind)
		mm.ServeExactBackground(models.RecordedWithS12Routing, startupNames, nil)
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		return mm, disk
	}

	mkExecReq := func(stmtID uint32, sqlText string, params ...string) mysql.Request {
		ps := make([]mysql.Parameter, len(params))
		for i, p := range params {
			ps[i] = mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: p}
		}
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{
					Header: &mysql.Header{PayloadLength: 160, SequenceID: 0},
					Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
				},
				Message: &mysql.StmtExecutePacket{
					Status:            0x17,
					StatementID:       stmtID,
					IterationCount:    1,
					ParameterCount:    len(ps),
					NullBitmap:        []byte{0},
					NewParamsBindFlag: 1,
					Parameters:        ps,
				},
				Meta: map[string]string{"query": sqlText},
			},
		}
	}

	mkExecMock := func(name, db, user string, ts time.Time, req mysql.Request, respType string, respMsg any) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.MySQL,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "mocks",
					"database":                 db,
					"username":                 user,
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				MySQLRequests:    []mysql.Request{req},
				MySQLResponses: []mysql.Response{{
					Payload: name,
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16, SequenceID: 1}, Type: respType},
						Message: respMsg,
					},
				}},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
	}

	mkDecodeCtx := func(db, user string, stmtID uint32, sqlText string, numParams uint16) *wire.DecodeContext {
		return &wire.DecodeContext{
			Database:           db,
			Username:           user,
			StmtIDToQuery:      map[uint32]string{stmtID: sqlText},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{stmtID: {StatementID: stmtID, NumParams: numParams}},
		}
	}

	// 1. Two users on the SAME database ("shop"): shop/otherusr returns distinct
	// data, while shop/app returns plain empty-Info OK. Running shop/otherusr
	// first must NEVER poison shop/app's no-data repeatability in OutsidePauseState.
	t.Run("two_users_same_db_isolated", func(t *testing.T) {
		const sqlText = "INSERT INTO audit_same_db (tenant, seen_at) VALUES (?, ?)"
		gap1TS := w1End.Add(10 * time.Second)
		var recs []*models.Mock
		var poolNames []string

		// 70 recordings for shop/otherusr with distinct OKPacket.Info (data-bearing).
		for i := 0; i < 70; i++ {
			ts := gap1TS.Add(time.Duration(i) * time.Second)
			tenant := "othercust1"
			if i >= 2 {
				tenant = fmt.Sprintf("othercust%d", i+1)
			}
			name := fmt.Sprintf("otherusr-%d", i)
			req := mkExecReq(1, sqlText, tenant, ts.Format(time.RFC3339))
			recs = append(recs, mkExecMock(name, "shop", "otherusr", ts, req, "OK", &mysql.OKPacket{
				AffectedRows: 1,
				Info:         fmt.Sprintf("other-data-%d", i),
			}))
			poolNames = append(poolNames, name)
		}

		// 70 recordings for shop/app with identical plain OK (no-data repeatable).
		for i := 0; i < 70; i++ {
			ts := gap1TS.Add(time.Duration(100+i) * time.Second)
			tenant := "customer1"
			if i >= 2 {
				tenant = fmt.Sprintf("customer%d", i+1)
			}
			name := fmt.Sprintf("appusr-%d", i)
			req := mkExecReq(1, sqlText, tenant, ts.Format(time.RFC3339))
			recs = append(recs, mkExecMock(name, "shop", "app", ts, req, "OK", &mysql.OKPacket{
				AffectedRows: 1,
			}))
			poolNames = append(poolNames, name)
		}

		restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
		defer restore()
		mm, _ := wireDiskMM(t, recs, nil)
		liveClock := gap1TS.Add(5 * time.Minute)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveClock, true })
		mm.ServeExactTest("t1", nil)
		mm.ReleaseExactTest("t1", w1End)
		mm.ServeExactPool("gap1", poolNames)
		eng := replayer.NoiseEngineForTest(false, false)

		// First: shop/otherusr runs a changed call (primes shape cache under shop/otherusr).
		dcOther := mkDecodeCtx("shop", "otherusr", 1, sqlText, 2)
		otherReq := mkExecReq(1, sqlText, "othercust1", liveClock.Add(time.Second).Format(time.RFC3339))
		resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, logger, otherReq, mm, dcOther, eng)
		if err != nil || !ok || resp == nil {
			t.Fatalf("shop/otherusr call 1 failed: ok=%v resp=%v err=%v miss=%+v", ok, resp, err, miss)
		}

		// Second: shop/app runs 3 calls for customer1 (only 2 recorded copies).
		// Under Rule 4 (plain OK = no data), ALL 3 must stay SERVED; shop/otherusr
		// must not poison shop/app via a user-less OutsidePauseState shape key.
		dcApp := mkDecodeCtx("shop", "app", 1, sqlText, 2)
		for callIdx := 1; callIdx <= 3; callIdx++ {
			liveTS := liveClock.Add(time.Duration(callIdx+10) * time.Second).Format(time.RFC3339)
			appReq := mkExecReq(1, sqlText, "customer1", liveTS)
			resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, logger, appReq, mm, dcApp, eng)
			if err != nil || !ok || resp == nil {
				t.Fatalf("shop/app call %d refused (poisoned by shop/otherusr on same DB): ok=%v resp=%v err=%v miss=%+v",
					callIdx, ok, resp, err, miss)
			}
		}
	})

	// 2. Single recording in active pause while distinct data exists in another
	// pause of the same shape (user + database + shape): Gap 1 holds ONLY 1
	// recording ("plain OK") for customer1 while Gap 2 holds 70 recordings with
	// distinct data ("tier-silver"), so the active-pause peer probe in Gap 1
	// returns nil (totalCount == 1). Call 2 for customer1 in Gap 1 (exceeding
	// its 1 recorded copy on a data-bearing shape) MUST be refused (never
	// repeated via OutsidePauseFallbackReleased single-OK repeat).
	t.Run("single_recording_in_active_pause_honors_whole_shape_has_data", func(t *testing.T) {
		const sqlText = "INSERT INTO single_pause_tier (customer, request_id) VALUES (?, ?)"
		gap1TS := w1End.Add(10 * time.Second)
		gap2TS := w2End.Add(10 * time.Second)
		var recs []*models.Mock
		var poolNames []string

		// Gap 1 (Pause 1): ONLY 1 recording for customer1 (plain empty-Info OK).
		recs = append(recs, mkExecMock(
			"g1-only", "shop", "app", gap1TS,
			mkExecReq(2, sqlText, "customer1", mkUUID("single-g1", 0)),
			"OK", &mysql.OKPacket{AffectedRows: 1},
		))
		poolNames = append(poolNames, "g1-only")

		// Gap 2 (Pause 2): 70 recordings with distinct data ("tier-silver").
		for i := 0; i < 70; i++ {
			ts := gap2TS.Add(time.Duration(i) * time.Second)
			name := fmt.Sprintf("g2-%d", i)
			recs = append(recs, mkExecMock(
				name, "shop", "app", ts,
				mkExecReq(2, sqlText, fmt.Sprintf("customer%d", i+2), mkUUID("single-g2", i)),
				"OK", &mysql.OKPacket{AffectedRows: 1, Info: "tier-silver"},
			))
			poolNames = append(poolNames, name)
		}

		restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
		defer restore()
		mm, _ := wireDiskMM(t, recs, nil)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return gap1TS.Add(5 * time.Minute), true })
		mm.ServeExactTest("t1", nil)
		mm.ReleaseExactTest("t1", w1End)
		mm.ServeExactPool("gap1", poolNames)
		dc := mkDecodeCtx("shop", "app", 2, sqlText, 2)
		eng := replayer.NoiseEngineForTest(false, false)

		// Call 1 in Gap 1 serves the 1 recorded copy (g1-only).
		req1 := mkExecReq(2, sqlText, "customer1", mkUUID("single-live", 1))
		resp1, ok1, miss1, err1 := replayer.MatchWithEngineForTest(ctx, logger, req1, mm, dc, eng)
		if err1 != nil || !ok1 || resp1 == nil {
			t.Fatalf("gap-1 call 1 should serve g1-only: ok=%v resp=%v err=%v miss=%+v", ok1, resp1, err1, miss1)
		}

		// Call 2 in Gap 1 exceeds the 1 recorded copy on a data-bearing shape
		// (Gap 1 plain OK vs Gap 2 "tier-silver"): MUST REFUSE, never repeat
		// g1-only via OutsidePauseFallbackReleased on totalCount==1.
		req2 := mkExecReq(2, sqlText, "customer1", mkUUID("single-live", 2))
		resp2, ok2, _, err2 := replayer.MatchWithEngineForTest(ctx, logger, req2, mm, dc, eng)
		if err2 == nil && ok2 && resp2 != nil {
			t.Fatalf("gap-1 call 2 on data-bearing shape with 1 active-pause recording must be REFUSED, but served %+v", resp2)
		}
	})

	// 3. Data-bearing 65-row TextResultSet shape: 2 identical 65-row copies for
	// customer1 + 68 distinct 65-row copies for customer2..customer69. Exceeding
	// 64 rows must NOT drop the shape to hasData=false; Call 3 for customer1
	// (beyond its 2 recorded copies) in gap 1 MUST be refused.
	t.Run("data_bearing_65_rows_never_fails_open", func(t *testing.T) {
		const sqlText = "INSERT INTO report_65rows (customer, request_id) VALUES (?, ?)"
		gap1TS := w1End.Add(10 * time.Second)
		mk65RowRS := func(tag string) *mysql.TextResultSet {
			rows := make([]*mysql.TextRow, 65)
			for r := 0; r < 65; r++ {
				rows[r] = &mysql.TextRow{
					Values: []mysql.ColumnEntry{
						{Name: "k", Value: fmt.Sprintf("row-%02d", r)},
						{Name: "v", Value: fmt.Sprintf("%s-val-%02d", tag, r)},
					},
				}
			}
			return &mysql.TextResultSet{
				Columns: []*mysql.ColumnDefinition41{{Name: "k"}, {Name: "v"}},
				Rows:    rows,
			}
		}

		var recs []*models.Mock
		var poolNames []string
		for i := 0; i < 70; i++ {
			ts := gap1TS.Add(time.Duration(i) * time.Second)
			cust := "customer1"
			rsTag := "cust1-data"
			if i >= 2 {
				cust = fmt.Sprintf("customer%d", i+1)
				rsTag = fmt.Sprintf("cust%d-data", i+1)
			}
			name := fmt.Sprintf("r65-%d", i)
			recs = append(recs, mkExecMock(
				name, "shop", "app", ts,
				mkExecReq(3, sqlText, cust, mkUUID("r65-rec", i)),
				"TextResultSet", mk65RowRS(rsTag),
			))
			poolNames = append(poolNames, name)
		}

		restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
		defer restore()
		mm, _ := wireDiskMM(t, recs, nil)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return gap1TS.Add(5 * time.Minute), true })
		mm.ServeExactTest("t1", nil)
		mm.ReleaseExactTest("t1", w1End)
		mm.ServeExactPool("gap1", poolNames)
		dc := mkDecodeCtx("shop", "app", 3, sqlText, 2)
		eng := replayer.NoiseEngineForTest(false, false)

		for callIdx := 1; callIdx <= 2; callIdx++ {
			req := mkExecReq(3, sqlText, "customer1", mkUUID("r65-live", callIdx))
			resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, logger, req, mm, dc, eng)
			if err != nil || !ok || resp == nil {
				t.Fatalf("65-row call %d should serve recorded copy: ok=%v resp=%v err=%v miss=%+v", callIdx, ok, resp, err, miss)
			}
		}
		// Call 3 exceeds customer1's 2 recorded data-bearing copies: MUST REFUSE.
		req3 := mkExecReq(3, sqlText, "customer1", mkUUID("r65-live", 3))
		resp3, ok3, _, err3 := replayer.MatchWithEngineForTest(ctx, logger, req3, mm, dc, eng)
		if err3 == nil && ok3 && resp3 != nil {
			t.Fatalf("65-row data-bearing shape must REFUSE call 3 past 2 recorded copies (failed open as hasData=false), got %+v", resp3)
		}
	})

	// 4. Data-bearing 20 KiB cell TextResultSet shape: 2 identical 20 KiB copies
	// for customer1 + 68 distinct 20 KiB copies for customer2..customer69.
	// Exceeding 16 KiB must NOT drop the shape to hasData=false; Call 3 for
	// customer1 in gap 1 MUST be refused.
	t.Run("data_bearing_20kib_cells_never_fails_open", func(t *testing.T) {
		const sqlText = "INSERT INTO payload_20kib (customer, request_id) VALUES (?, ?)"
		gap1TS := w1End.Add(10 * time.Second)
		padA := strings.Repeat("A", 20*1024)
		padB := strings.Repeat("B", 20*1024)
		mk20KiBRS := func(prefix, tag string) *mysql.TextResultSet {
			return &mysql.TextResultSet{
				Columns: []*mysql.ColumnDefinition41{{Name: "blob"}},
				Rows: []*mysql.TextRow{{
					Values: []mysql.ColumnEntry{
						{Name: "blob", Value: prefix + "-" + tag},
					},
				}},
			}
		}

		var recs []*models.Mock
		var poolNames []string
		for i := 0; i < 70; i++ {
			ts := gap1TS.Add(time.Duration(i) * time.Second)
			cust := "customer1"
			rs := mk20KiBRS(padA, "cust1")
			if i >= 2 {
				cust = fmt.Sprintf("customer%d", i+1)
				rs = mk20KiBRS(padB, fmt.Sprintf("cust%d", i+1))
			}
			name := fmt.Sprintf("r20k-%d", i)
			recs = append(recs, mkExecMock(
				name, "shop", "app", ts,
				mkExecReq(4, sqlText, cust, mkUUID("r20k-rec", i)),
				"TextResultSet", rs,
			))
			poolNames = append(poolNames, name)
		}

		restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
		defer restore()
		mm, _ := wireDiskMM(t, recs, nil)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return gap1TS.Add(5 * time.Minute), true })
		mm.ServeExactTest("t1", nil)
		mm.ReleaseExactTest("t1", w1End)
		mm.ServeExactPool("gap1", poolNames)
		dc := mkDecodeCtx("shop", "app", 4, sqlText, 2)
		eng := replayer.NoiseEngineForTest(false, false)

		for callIdx := 1; callIdx <= 2; callIdx++ {
			req := mkExecReq(4, sqlText, "customer1", mkUUID("r20k-live", callIdx))
			resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, logger, req, mm, dc, eng)
			if err != nil || !ok || resp == nil {
				t.Fatalf("20KiB call %d should serve recorded copy: ok=%v resp=%v err=%v miss=%+v", callIdx, ok, resp, err, miss)
			}
		}
		// Call 3 exceeds customer1's 2 recorded data-bearing copies: MUST REFUSE.
		req3 := mkExecReq(4, sqlText, "customer1", mkUUID("r20k-live", 3))
		resp3, ok3, _, err3 := replayer.MatchWithEngineForTest(ctx, logger, req3, mm, dc, eng)
		if err3 == nil && ok3 && resp3 != nil {
			t.Fatalf("20KiB data-bearing shape must REFUSE call 3 past 2 recorded copies (failed open as hasData=false), got %+v", resp3)
		}
	})

	// 5. 600 distinct write shapes: shape #0 has 65 recordings (2 copies
	// "tier-gold" for cust0 + 63 copies "tier-silver" for cust2..64, activating
	// ShapeBucketIndex), while shapes #1..#599 hold 1 recording each. Probing
	// all 600 shapes (keeping shape #0 hot in ShapeBucketIndex's 64-entry LRU)
	// must NEVER evict shape #0's hasData=true bit; a changed counter write for
	// cust0 on shape #0 MUST still see hasData=true and serve "tier-gold"
	// (never drop to hasData=false and refuse after 512-entry cache clear).
	t.Run("600_shapes_never_evict_has_data_bit", func(t *testing.T) {
		const numShapes = 600
		cust0 := mkUUID("sh600-cust", 0)
		sqlFor := func(s int) string {
			return fmt.Sprintf("INSERT INTO shape_tbl_%03d (tag, body, created_at) VALUES (?, ?, ?)", s)
		}
		mkBody := func(ctr, cust string) string {
			return fmt.Sprintf(`{"request_id":%q,"customer":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-30"}]}`, ctr, cust)
		}

		var recs []*models.Mock
		var startNames []string
		for s := 0; s < numShapes; s++ {
			q := sqlFor(s)
			perShape := 1
			if s == 0 {
				perShape = 65
			}
			for i := 0; i < perShape; i++ {
				ts := base.Add(time.Duration(s*100+i) * time.Millisecond)
				ctr := fmt.Sprintf("req-61%04d", i+1)
				cust := mkUUID(fmt.Sprintf("sh%03d-cust", s), i)
				info := "tier-silver"
				if (s == 0 && i >= perShape-2) || (s > 0 && i < 2) {
					cust = cust0
					info = "tier-gold"
				}
				name := fmt.Sprintf("sh%03d-r%d", s, i)
				recs = append(recs, mkExecMock(
					name, "shop", "app", ts,
					mkExecReq(uint32(100+s), q, "boot", mkBody(ctr, cust), "2026-12-30"),
					"OK", &mysql.OKPacket{AffectedRows: 1, Info: info},
				))
				startNames = append(startNames, name)
			}
		}

		restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
		defer restore()
		mm, _ := wireDiskMM(t, recs, startNames)
		eng := replayer.NoiseEngineForTest(false, false)

		// Build shape #0's ShapeBucketIndex via an unrecorded probe so
		// OutsidePauseState stays unprimed, then touch all 599 sibling shapes
		// (keeping shape #0 hot in ShapeBucketIndex's 64-entry LRU) across the
		// 512-entry threshold.
		touchShape0 := func() {
			q0 := sqlFor(0)
			dc0 := mkDecodeCtx("shop", "app", 100, q0, 3)
			req := mkExecReq(100, q0, "boot", mkBody("req-999999", mkUUID("sh0-miss", 999)), "2026-12-30")
			_, _, _, _ = replayer.MatchWithEngineForTest(ctx, logger, req, mm, dc0, eng)
		}
		touchShape0()
		for s := 1; s < numShapes; s++ {
			q := sqlFor(s)
			stmtID := uint32(100 + s)
			dc := mkDecodeCtx("shop", "app", stmtID, q, 3)
			req := mkExecReq(stmtID, q, "boot", mkBody("req-888888", cust0), "2026-12-30")
			_, _, _, _ = replayer.MatchWithEngineForTest(ctx, logger, req, mm, dc, eng)
			if s%32 == 0 {
				touchShape0()
			}
		}

		// Now exercise shape #0 with a changed counter write for cust0 (only 2
		// recorded copies, both "tier-gold", while cust2..64 hold "tier-silver").
		// With hasData=true preserved (never evicted by 512-shape clear), Call 1
		// MUST serve "tier-gold" (matching cached_shape_upgraded_by_whole_shape_has_data;
		// verified to PASS with 10 shapes and FAIL RED with 600 shapes on 6072a2f551aa).
		q0 := sqlFor(0)
		dc0 := mkDecodeCtx("shop", "app", 100, q0, 3)
		req1 := mkExecReq(100, q0, "boot", mkBody("req-619901", cust0), "2026-12-30")
		resp1, ok1, miss1, err1 := replayer.MatchWithEngineForTest(ctx, logger, req1, mm, dc0, eng)
		if err1 != nil || !ok1 || resp1 == nil || (resp1.Payload != "sh000-r63" && resp1.Payload != "sh000-r64") {
			t.Fatalf("shape #0 call 1 refused after 600 shapes (hasData bit evicted by 512-entry clear): ok=%v resp=%v err=%v miss=%+v",
				ok1, resp1, err1, miss1)
		}
	})
}
