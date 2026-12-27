package replayer_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func mkInTestPrepExecMock(name, prepSQL string, id int64, okRows uint64, at time.Time) *models.Mock {
	params := []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeLongLong), Value: id},
	}
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE)},
			Message: &mysql.StmtExecutePacket{
				StatementID:       1,
				ParameterCount:    len(params),
				NewParamsBindFlag: 1,
				Parameters:        params,
			},
		},
	}
	req.SetStoredQuery(prepSQL)
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.MySQL,
		TestModeInfo: models.TestModeInfo{
			Lifetime:   models.LifetimePerTest,
			IsFiltered: true,
		},
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "mocks",
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				"connID":                   "1",
				"database":                 "shop",
				"user":                     "app",
			},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
			MySQLRequests:    []mysql.Request{req},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{
						Header: &mysql.Header{PayloadLength: 7, SequenceID: 1},
						Type:   mysql.CommandStatusToString(mysql.OK),
					},
					Message: &mysql.OKPacket{AffectedRows: okRows},
				},
			}},
		},
	}
}

func mkInTestPrepExecLive(prepSQL string, id int64) (mysql.Request, *wire.DecodeContext) {
	params := []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeLongLong), Value: id},
	}
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE)},
			Message: &mysql.StmtExecutePacket{
				StatementID:       1,
				ParameterCount:    len(params),
				NewParamsBindFlag: 1,
				Parameters:        params,
			},
		},
	}
	req.SetStoredQuery(prepSQL)
	dc := &wire.DecodeContext{
		Database: "shop",
		Username: "app",
		StmtIDToQuery: map[uint32]string{
			1: prepSQL,
		},
		PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
			1: {StatementID: 1, NumParams: uint16(len(params))},
		},
	}
	return req, dc
}

// TestMySQL_InTestRefusalCache_TextAndPreparedRepeatFast verifies that
// repeating a refused never-recorded COM_QUERY or COM_STMT_EXECUTE inside an
// open exact test hits the per-test refusal cache in sub-millisecond time
// instead of rescanning thousands of in-test recordings on every repeat.
func TestMySQL_InTestRefusalCache_TextAndPreparedRepeatFast(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	const numPerKind = 1000
	const prepSQL = "SELECT value FROM own_prep WHERE id = ?"

	mocks := make([]*models.Mock, 0, numPerKind*2)
	for i := 0; i < numPerKind; i++ {
		at := base.Add(time.Duration(i+1) * time.Millisecond)
		qm := mkAutoLearnQueryMock(fmt.Sprintf("text-%04d", i), fmt.Sprintf("SELECT value FROM own_text WHERE id = %d", i+1), uint64(i+1), at)
		qm.Spec.Metadata["database"] = "shop"
		qm.Spec.Metadata["user"] = "app"
		qm.TestModeInfo.Lifetime = models.LifetimePerTest
		qm.TestModeInfo.IsFiltered = true
		mocks = append(mocks, qm)

		pm := mkInTestPrepExecMock(fmt.Sprintf("prep-%04d", i), prepSQL, int64(i+1), uint64(i+1), at.Add(time.Second))
		mocks = append(mocks, pm)
	}

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetMocksWithWindow(mocks, nil, base, base.Add(time.Hour))
	mm.ServeExactTest("test-1", mocks)

	// 1. Text query: first miss computes refusal; 10 repeats must hit cache.
	t.Run("text_query", func(t *testing.T) {
		textReq, textDC := mkAutoLearnQueryLive("SELECT value FROM own_text WHERE id = 9000001")
		textDC.Database = "shop"
		textDC.Username = "app"

		t0 := time.Now()
		resp, ok, firstTextMiss, err := replayer.MatchForTest(ctx, logger, textReq, mm, textDC)
		firstTextDur := time.Since(t0)
		if err != nil || ok || resp != nil {
			t.Fatalf("first never-recorded text call must refuse, got ok=%v resp=%v err=%v", ok, resp, err)
		}
		if firstTextMiss == "" {
			t.Fatal("first never-recorded text call returned empty miss diagnostics")
		}

		const repeats = 10
		entriesBefore, hitsBefore := replayer.InTestRefusalCacheStatsForTest(mm)
		if entriesBefore < 1 {
			t.Fatalf("expected at least 1 cached in-test refusal entry after first text miss, got %d", entriesBefore)
		}
		t1 := time.Now()
		for i := 0; i < repeats; i++ {
			r, okR, missR, errR := replayer.MatchForTest(ctx, logger, textReq, mm, textDC)
			if errR != nil || okR || r != nil {
				t.Fatalf("repeat text call %d must refuse, got ok=%v resp=%v err=%v", i+1, okR, r, errR)
			}
			if missR == "" {
				t.Fatalf("repeat text call %d returned empty miss diagnostics", i+1)
			}
		}
		repeatTextAvg := time.Since(t1) / repeats
		_, hitsAfter := replayer.InTestRefusalCacheStatsForTest(mm)
		t.Logf("in-test text refusal (%d mocks): first=%v repeat_avg=%v cache_hits=%d", numPerKind, firstTextDur, repeatTextAvg, hitsAfter-hitsBefore)
		if hitsAfter-hitsBefore != repeats {
			t.Fatalf("expected %d in-test refusal cache hits for text repeats, got %d", repeats, hitsAfter-hitsBefore)
		}
		if repeatTextAvg > 2*time.Millisecond || (firstTextDur >= 5*time.Millisecond && repeatTextAvg*5 >= firstTextDur) {
			t.Fatalf("in-test text repeat refusal was not cached: first=%v repeat_avg=%v", firstTextDur, repeatTextAvg)
		}
	})

	// 2. Prepared statement: first miss computes refusal; 10 repeats must hit cache.
	t.Run("prepared_statement", func(t *testing.T) {
		prepReq, prepDC := mkInTestPrepExecLive(prepSQL, 9000001)
		p0 := time.Now()
		resp, ok, firstPrepMiss, err := replayer.MatchForTest(ctx, logger, prepReq, mm, prepDC)
		firstPrepDur := time.Since(p0)
		if err != nil || ok || resp != nil {
			t.Fatalf("first never-recorded prepared call must refuse, got ok=%v resp=%v err=%v", ok, resp, err)
		}
		if firstPrepMiss == "" {
			t.Fatal("first never-recorded prepared call returned empty miss diagnostics")
		}

		const repeats = 10
		entriesBefore, hitsBefore := replayer.InTestRefusalCacheStatsForTest(mm)
		if entriesBefore < 1 {
			t.Fatalf("expected at least 1 cached in-test refusal entry after first prepared miss, got %d", entriesBefore)
		}
		p1 := time.Now()
		for i := 0; i < repeats; i++ {
			r, okR, missR, errR := replayer.MatchForTest(ctx, logger, prepReq, mm, prepDC)
			if errR != nil || okR || r != nil {
				t.Fatalf("repeat prepared call %d must refuse, got ok=%v resp=%v err=%v", i+1, okR, r, errR)
			}
			if missR == "" {
				t.Fatalf("repeat prepared call %d returned empty miss diagnostics", i+1)
			}
		}
		repeatPrepAvg := time.Since(p1) / repeats
		_, hitsAfter := replayer.InTestRefusalCacheStatsForTest(mm)
		t.Logf("in-test prepared refusal (%d mocks): first=%v repeat_avg=%v cache_hits=%d", numPerKind, firstPrepDur, repeatPrepAvg, hitsAfter-hitsBefore)
		if hitsAfter-hitsBefore != repeats {
			t.Fatalf("expected %d in-test refusal cache hits for prepared repeats, got %d", repeats, hitsAfter-hitsBefore)
		}
		if repeatPrepAvg > 2*time.Millisecond || (firstPrepDur >= 5*time.Millisecond && repeatPrepAvg*5 >= firstPrepDur) {
			t.Fatalf("in-test prepared repeat refusal was not cached: first=%v repeat_avg=%v", firstPrepDur, repeatPrepAvg)
		}
	})

	// Closing test-1 via ServeExactPool must drop all test-1 refusal entries via AtViewEnd.
	mm.ServeExactPool("gap-after-test-1", nil)
	if entriesAfterEnd, _ := replayer.InTestRefusalCacheStatsForTest(mm); entriesAfterEnd != 0 {
		t.Fatalf("AtViewEnd did not drop test-1 refusal cache entries: got %d, want 0", entriesAfterEnd)
	}
}

// TestMySQL_InTestRefusalCache_AnsweredWhenRecordingBecomesFree verifies that
// cached in-test refusals are invalidated whenever a recording becomes free
// (ReleaseExactTest), when the test's recordings change (ServeExactTest),
// across test boundaries, and across differing database/tx/parameter contexts.
func TestMySQL_InTestRefusalCache_AnsweredWhenRecordingBecomesFree(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const prepWriteSQL = "INSERT INTO items (id) VALUES (?)"

	t.Run("release_exact_test_reclaims_text", func(t *testing.T) {
		rec := mkAutoLearnQueryMock("own-42", "INSERT INTO items (id) VALUES (42)", 42, base.Add(time.Second))
		rec.Spec.Metadata["database"] = "shop"
		rec.Spec.Metadata["user"] = "app"
		rec.TestModeInfo.Lifetime = models.LifetimePerTest
		rec.TestModeInfo.IsFiltered = true

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow([]*models.Mock{rec}, nil, base, base.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{rec})

		req, dc := mkAutoLearnQueryLive("INSERT INTO items (id) VALUES (42)")
		dc.Database = "shop"
		dc.Username = "app"

		// Consume the sole write recording before reqSentAt.
		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, logger, req, mm, dc)
		if err1 != nil || !ok1 || okRowsOf(r1) != 42 {
			t.Fatalf("initial consume failed: ok=%v rows=%d miss=%s err=%v", ok1, okRowsOf(r1), miss1, err1)
		}
		// Ensure notBefore is strictly after consumedAt.
		time.Sleep(2 * time.Millisecond)
		releaseAt := time.Now()

		// Trigger a refusal while the recording is consumed (populates refusal cache).
		if r2, ok2, _, err2 := replayer.MatchForTest(ctx, logger, req, mm, dc); err2 != nil || ok2 || r2 != nil {
			t.Fatalf("expected refusal while recording is consumed, got ok=%v resp=%v err=%v", ok2, r2, err2)
		}
		// Prove the refusal is actually cached and hit on repeat before ReleaseExactTest.
		entries, hits0 := replayer.InTestRefusalCacheStatsForTest(mm)
		if entries != 1 {
			t.Fatalf("expected 1 cached refusal entry before ReleaseExactTest, got %d", entries)
		}
		if r2b, ok2b, _, err2b := replayer.MatchForTest(ctx, logger, req, mm, dc); err2b != nil || ok2b || r2b != nil {
			t.Fatalf("expected cached refusal on repeat while consumed, got ok=%v resp=%v err=%v", ok2b, r2b, err2b)
		}
		if _, hits1 := replayer.InTestRefusalCacheStatsForTest(mm); hits1 != hits0+1 {
			t.Fatalf("expected repeat refusal while consumed to hit cache, hits %d -> %d", hits0, hits1)
		}

		// Reclaim the early-taken recording via ReleaseExactTest: it is free again!
		mm.ReleaseExactTest("test-1", releaseAt)

		// The exact same call MUST now be answered (never served stale cached refusal).
		r3, ok3, miss3, err3 := replayer.MatchForTest(ctx, logger, req, mm, dc)
		if err3 != nil || !ok3 || okRowsOf(r3) != 42 {
			t.Fatalf("same text call must be answered after ReleaseExactTest freed recording: ok=%v rows=%d miss=%s err=%v", ok3, okRowsOf(r3), miss3, err3)
		}
	})

	t.Run("release_exact_test_reclaims_prepared", func(t *testing.T) {
		rec := mkInTestPrepExecMock("own-prep-42", prepWriteSQL, 42, 42, base.Add(time.Second))

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow([]*models.Mock{rec}, nil, base, base.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{rec})

		req, dc := mkInTestPrepExecLive(prepWriteSQL, 42)
		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, logger, req, mm, dc)
		if err1 != nil || !ok1 || okRowsOf(r1) != 42 {
			t.Fatalf("initial prepared consume failed: ok=%v rows=%d miss=%s err=%v", ok1, okRowsOf(r1), miss1, err1)
		}
		time.Sleep(2 * time.Millisecond)
		releaseAt := time.Now()

		if r2, ok2, _, err2 := replayer.MatchForTest(ctx, logger, req, mm, dc); err2 != nil || ok2 || r2 != nil {
			t.Fatalf("expected prepared refusal while recording is consumed, got ok=%v resp=%v err=%v", ok2, r2, err2)
		}
		entries, hits0 := replayer.InTestRefusalCacheStatsForTest(mm)
		if entries != 1 {
			t.Fatalf("expected 1 cached prepared refusal entry before ReleaseExactTest, got %d", entries)
		}
		if r2b, ok2b, _, err2b := replayer.MatchForTest(ctx, logger, req, mm, dc); err2b != nil || ok2b || r2b != nil {
			t.Fatalf("expected cached prepared refusal on repeat while consumed, got ok=%v resp=%v err=%v", ok2b, r2b, err2b)
		}
		if _, hits1 := replayer.InTestRefusalCacheStatsForTest(mm); hits1 != hits0+1 {
			t.Fatalf("expected repeat prepared refusal while consumed to hit cache, hits %d -> %d", hits0, hits1)
		}

		mm.ReleaseExactTest("test-1", releaseAt)

		r3, ok3, miss3, err3 := replayer.MatchForTest(ctx, logger, req, mm, dc)
		if err3 != nil || !ok3 || okRowsOf(r3) != 42 {
			t.Fatalf("same prepared call must be answered after ReleaseExactTest freed recording: ok=%v rows=%d miss=%s err=%v", ok3, okRowsOf(r3), miss3, err3)
		}
	})

	t.Run("test_recordings_changed_via_serve_exact_test", func(t *testing.T) {
		rec1 := mkAutoLearnQueryMock("own-1", "SELECT value FROM items WHERE id = 1", 1, base.Add(time.Second))
		rec1.Spec.Metadata["database"] = "shop"
		rec1.Spec.Metadata["user"] = "app"
		rec1.TestModeInfo.Lifetime = models.LifetimePerTest
		rec1.TestModeInfo.IsFiltered = true

		rec77 := mkAutoLearnQueryMock("own-77", "SELECT value FROM items WHERE id = 77", 77, base.Add(2*time.Second))
		rec77.Spec.Metadata["database"] = "shop"
		rec77.Spec.Metadata["user"] = "app"
		rec77.TestModeInfo.Lifetime = models.LifetimePerTest
		rec77.TestModeInfo.IsFiltered = true

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow([]*models.Mock{rec1, rec77}, nil, base, base.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{rec1})

		req77, dc := mkAutoLearnQueryLive("SELECT value FROM items WHERE id = 77")
		dc.Database = "shop"
		dc.Username = "app"

		if r, ok, _, err := replayer.MatchForTest(ctx, logger, req77, mm, dc); err != nil || ok || r != nil {
			t.Fatalf("expected refusal before own-77 is in test-1, got ok=%v resp=%v err=%v", ok, r, err)
		}

		// Update test-1's recordings so own-77 is now available.
		mm.ServeExactTest("test-1", []*models.Mock{rec1, rec77})

		r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, logger, req77, mm, dc)
		if err2 != nil || !ok2 || okRowsOf(r2) != 77 {
			t.Fatalf("call must be answered once test-1's recordings include own-77: ok=%v rows=%d miss=%s err=%v", ok2, okRowsOf(r2), miss2, err2)
		}
	})

	t.Run("different_test_and_context_isolated", func(t *testing.T) {
		recShopOther := mkAutoLearnQueryMock("own-shop-other", "SELECT value FROM other_tbl WHERE id = 1", 1, base)
		recShopOther.Spec.Metadata["database"] = "shop"
		recShopOther.Spec.Metadata["user"] = "app"
		recShopOther.TestModeInfo.Lifetime = models.LifetimePerTest
		recShopOther.TestModeInfo.IsFiltered = true

		recBilling := mkAutoLearnQueryMock("own-billing-55", "SELECT value FROM items WHERE id = 55", 55, base.Add(time.Second))
		recBilling.Spec.Metadata["database"] = "billing"
		recBilling.Spec.Metadata["user"] = "app"
		recBilling.TestModeInfo.Lifetime = models.LifetimePerTest
		recBilling.TestModeInfo.IsFiltered = true

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow([]*models.Mock{recShopOther, recBilling}, nil, base, base.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{recShopOther, recBilling})

		// Wrong DB ("shop") refuses inside test-1; right DB ("billing") must still answer!
		req55, dcShop := mkAutoLearnQueryLive("SELECT value FROM items WHERE id = 55")
		dcShop.Database = "shop"
		dcShop.Username = "app"
		if r, ok, _, err := replayer.MatchForTest(ctx, logger, req55, mm, dcShop); err != nil || ok || r != nil {
			t.Fatalf("expected refusal on wrong DB shop, got ok=%v resp=%v err=%v", ok, r, err)
		}

		dcBilling := &wire.DecodeContext{Database: "billing", Username: "app"}
		rB, okB, missB, errB := replayer.MatchForTest(ctx, logger, req55, mm, dcBilling)
		if errB != nil || !okB || okRowsOf(rB) != 55 {
			t.Fatalf("different DB billing must not hit shop refusal cache: ok=%v rows=%d miss=%s err=%v", okB, okRowsOf(rB), missB, errB)
		}

		// Switch from test-1 to test-2: test-2 owns own-55 in shop and must answer.
		recShop55 := mkAutoLearnQueryMock("own-shop-55", "SELECT value FROM items WHERE id = 55", 56, base.Add(2*time.Second))
		recShop55.Spec.Metadata["database"] = "shop"
		recShop55.Spec.Metadata["user"] = "app"
		recShop55.TestModeInfo.Lifetime = models.LifetimePerTest
		recShop55.TestModeInfo.IsFiltered = true
		mm.SetMocksWithWindow([]*models.Mock{recBilling, recShop55}, nil, base, base.Add(time.Hour))
		mm.ServeExactTest("test-2", []*models.Mock{recShop55})

		rT2, okT2, missT2, errT2 := replayer.MatchForTest(ctx, logger, req55, mm, dcShop)
		if errT2 != nil || !okT2 || okRowsOf(rT2) != 56 {
			t.Fatalf("test-2 must not hit test-1 refusal cache: ok=%v rows=%d miss=%s err=%v", okT2, okRowsOf(rT2), missT2, errT2)
		}
	})
}

// TestMySQL_InTestRefusalCache_ConcurrentRace exercises concurrent refused
// text/prepared repeats alongside live answers and ReleaseExactTest under -race.
func TestMySQL_InTestRefusalCache_ConcurrentRace(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const prepSQL = "SELECT value FROM conc_prep WHERE id = ?"

	mocks := make([]*models.Mock, 0, 40)
	for i := 0; i < 20; i++ {
		at := base.Add(time.Duration(i+1) * time.Millisecond)
		qm := mkAutoLearnQueryMock(fmt.Sprintf("conc-q-%d", i), fmt.Sprintf("SELECT value FROM conc_q WHERE id = %d", i+1), uint64(i+1), at)
		qm.Spec.Metadata["database"] = "shop"
		qm.Spec.Metadata["user"] = "app"
		qm.TestModeInfo.Lifetime = models.LifetimePerTest
		qm.TestModeInfo.IsFiltered = true
		mocks = append(mocks, qm)
		mocks = append(mocks, mkInTestPrepExecMock(fmt.Sprintf("conc-p-%d", i), prepSQL, int64(i+1), uint64(i+1), at.Add(time.Second)))
	}

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetMocksWithWindow(mocks, nil, base, base.Add(time.Hour))
	mm.ServeExactTest("test-conc", mocks)

	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		g := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				if g%2 == 0 {
					qReq, qDC := mkAutoLearnQueryLive(fmt.Sprintf("SELECT value FROM conc_q WHERE id = %d", 9000+g))
					qDC.Database = "shop"
					qDC.Username = "app"
					_, _, _, _ = replayer.MatchForTest(ctx, logger, qReq, mm, qDC)
				} else {
					pReq, pDC := mkInTestPrepExecLive(prepSQL, int64(9000+g))
					_, _, _, _ = replayer.MatchForTest(ctx, logger, pReq, mm, pDC)
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 5; i++ {
			qReq, qDC := mkAutoLearnQueryLive(fmt.Sprintf("SELECT value FROM conc_q WHERE id = %d", i+1))
			qDC.Database = "shop"
			qDC.Username = "app"
			_, _, _, _ = replayer.MatchForTest(ctx, logger, qReq, mm, qDC)
			mm.ReleaseExactTest("test-conc", time.Now())
		}
	}()
	wg.Wait()
}
