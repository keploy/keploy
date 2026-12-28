package replayer_test

import (
	"context"
	"fmt"
	"sync"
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

// TestMySQLGiantExact_Counted200EqualCallersOnePass proves the INBOX 09:37 #3
// counted row: 200 concurrent equal MySQL callers on a 6,003-copy off-heap
// giant cohort share a single-flight chunked bucket so total decoded mocks
// stay <= 1 pass (~1.28 decodes/caller, never 200 * 6,003), and single-caller
// sequential bursts decode <= 64 mocks once per 64 calls across gap, served,
// and open-test worker states.
func TestMySQLGiantExact_Counted200EqualCallersOnePass(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recBase := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveAt := recBase.Add(24 * time.Hour)

	const equalCopies = 6003
	const otherDistinct = 500
	const equalSQL = "SELECT value FROM own WHERE id = 1500001"
	const callers = 200

	pool := make([]*models.Mock, 0, equalCopies+otherDistinct)
	for i := 1; i <= otherDistinct; i++ {
		pool = append(pool, mkDiskStoreQueryMock(
			fmt.Sprintf("other-%04d", i),
			"shop",
			fmt.Sprintf("SELECT value FROM own WHERE id = %d", i),
			fmt.Sprintf("other-%04d", i),
			recBase.Add(time.Duration(i)*time.Microsecond),
		))
	}
	for i := 1; i <= equalCopies; i++ {
		m := mkDiskStoreQueryMock(
			fmt.Sprintf("eq-%04d", i),
			"shop",
			equalSQL,
			fmt.Sprintf("eq-%04d", i),
			recBase.Add(time.Second+time.Duration(i)*time.Microsecond),
		)
		// SERVER_STATUS_AUTOCOMMIT (0x0002): matches real MySQL autocommit OK responses
		// so sequential 1c calls on one connection do not flip AutocommitOff/InTx.
		m.Spec.MySQLResponses[0].PacketBundle.Message = &mysql.OKPacket{
			AffectedRows: 0,
			LastInsertID: 0,
			StatusFlags:  0x0002,
		}
		pool = append(pool, m)
	}

	pair := setupMySQLDiskVsMemoryBetweenTests(t, recBase, liveAt, pool)
	req := mkDiskStoreQueryReq(equalSQL)

	runBurst := func(t *testing.T, label string, db integrations.MockMemDb, wantDistinct bool) {
		t.Helper()
		served0, streams0, decoded0, _ := replayer.MySQLGiantExactStatsForTest()
		rangeKeys0 := replayer.MySQLSetExactKeyedRangeScansForTest()

		start := make(chan struct{})
		var wg sync.WaitGroup
		results := make([]string, callers)
		errs := make([]error, callers)
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				// Each connection has its own DecodeContext (never shared across conns).
				dc := &wire.DecodeContext{Database: "shop", Username: "app"}
				<-start
				resp, ok, miss, err := replayer.MatchForTest(ctx, logger, req, db, dc)
				if err != nil {
					errs[idx] = err
					return
				}
				if !ok || resp == nil {
					errs[idx] = fmt.Errorf("caller %d missed: %s", idx, miss)
					return
				}
				results[idx] = resp.Payload
			}(i)
		}
		close(start)
		wg.Wait()

		seen := make(map[string]int, callers)
		for i := 0; i < callers; i++ {
			if errs[i] != nil {
				t.Fatalf("%s: %v", label, errs[i])
			}
			if results[i] == "" {
				t.Fatalf("%s: caller %d got empty payload", label, i)
			}
			seen[results[i]]++
		}
		served1, streams1, decoded1, lastBail := replayer.MySQLGiantExactStatsForTest()
		rangeKeys1 := replayer.MySQLSetExactKeyedRangeScansForTest()
		fastServed := served1 - served0
		streams := streams1 - streams0
		decoded := decoded1 - decoded0
		rangeKeys := rangeKeys1 - rangeKeys0
		t.Logf("%s: 200c fastServed=%d streamCalls=%d decodedMocks=%d rangeKeyCalls=%d unique=%d lastBail=%q",
			label, fastServed, streams, decoded, rangeKeys, len(seen), lastBail)
		if fastServed < callers {
			t.Fatalf("%s: expected giant exact fast path to serve all %d callers, served %d (lastBail=%q)",
				label, callers, fastServed, lastBail)
		}
		if wantDistinct && len(seen) != callers {
			t.Fatalf("%s: expected %d distinct unused mocks across 200 concurrent callers, got %d unique",
				label, callers, len(seen))
		}
		// 200 equal callers = <= 1 pass (4 chunks of 64 = 256; allow tiny slack
		// for concurrent retry), never 200 * 6,003.
		if decoded > 512 {
			t.Fatalf("%s: 200 equal callers decoded %d off-heap mocks (want <= 512, < 1 pass)", label, decoded)
		}
		if rangeKeys > 1 {
			t.Fatalf("%s: RangeRecordedSetByKeys ran %d times across 200 callers (want <= 1)", label, rangeKeys)
		}
	}

	t.Run("gap_200_concurrent", func(t *testing.T) {
		runBurst(t, "gap", pair.diskMM, true)
	})

	t.Run("served_200_concurrent", func(t *testing.T) {
		runBurst(t, "served", pair.diskMM, true)
	})

	t.Run("1c_sequential_20_calls", func(t *testing.T) {
		served0, streams0, decoded0, _ := replayer.MySQLGiantExactStatsForTest()
		rangeKeys0 := replayer.MySQLSetExactKeyedRangeScansForTest()
		dc := &wire.DecodeContext{Database: "shop", Username: "app"}
		for i := 0; i < 20; i++ {
			resp, ok, miss, err := replayer.MatchForTest(ctx, logger, req, pair.diskMM, dc)
			if err != nil || !ok || resp == nil {
				t.Fatalf("1c call %d failed: ok=%v miss=%s err=%v", i, ok, miss, err)
			}
		}
		served1, streams1, decoded1, lastBail := replayer.MySQLGiantExactStatsForTest()
		rangeKeys1 := replayer.MySQLSetExactKeyedRangeScansForTest()
		decoded := decoded1 - decoded0
		t.Logf("1c_20: fastServed=%d streamCalls=%d decodedMocks=%d rangeKeyCalls=%d lastBail=%q",
			served1-served0, streams1-streams0, decoded, rangeKeys1-rangeKeys0, lastBail)
		if served1-served0 < 20 {
			t.Fatalf("1c_20: expected giant exact fast path to serve all 20 calls, served %d (lastBail=%q)",
				served1-served0, lastBail)
		}
		if decoded > 64 {
			t.Fatalf("1c 20 sequential calls decoded %d mocks (want <= 64)", decoded)
		}
	})

	t.Run("open_test_worker_200_concurrent", func(t *testing.T) {
		ownOther := mkDiskStoreQueryMock(
			"t2-own-other",
			"shop",
			"SELECT value FROM own WHERE id = 9999999",
			"t2-own-other",
			recBase.Add(2*time.Hour+time.Second),
		)
		pair.diskMM.ServeExactWorker(pair.poolNames)
		pair.diskMM.ServeExactTest("t2", []*models.Mock{ownOther})
		runBurst(t, "open_worker", pair.diskMM, true)
	})
}

// TestMySQLGiantExact_SafetyAndKeyedCacheParity verifies that:
//  1. An open test's own recording in perTestTier is never stolen by the giant
//     off-heap bucket.
//  2. Fast-path ON and fast-path OFF pick the identical recording when a prior
//     gap recording exists ahead of a giant cohort.
//  3. Even with the giant exact bucket bypassed, RangeRecordedSetByKeys in
//     mysqlSetExactRecordedMatchForDB is single-flight cached across concurrent
//     callers (<= 1 scan instead of N).
func TestMySQLGiantExact_SafetyAndKeyedCacheParity(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recBase := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveAt := recBase.Add(24 * time.Hour)

	const equalCopies = 4500
	const equalSQL = "SELECT value FROM own WHERE id = 1500001"
	req := mkDiskStoreQueryReq(equalSQL)

	t.Run("open_test_own_mock_not_stolen", func(t *testing.T) {
		pool := make([]*models.Mock, 0, equalCopies)
		for i := 1; i <= equalCopies; i++ {
			pool = append(pool, mkDiskStoreQueryMock(
				fmt.Sprintf("eq-%04d", i),
				"shop",
				equalSQL,
				fmt.Sprintf("worker-%04d", i),
				recBase.Add(time.Duration(i)*time.Microsecond),
			))
		}
		pair := setupMySQLDiskVsMemoryBetweenTests(t, recBase, liveAt, pool)
		ownExact := mkDiskStoreQueryMock(
			"t2-own-exact",
			"shop",
			equalSQL,
			"t2-own-exact-val",
			recBase.Add(2*time.Hour+time.Second),
		)
		pair.diskMM.ServeExactWorker(pair.poolNames)
		pair.diskMM.ServeExactTest("t2", []*models.Mock{ownExact})

		dc := &wire.DecodeContext{Database: "shop", Username: "app"}
		resp, ok, miss, err := replayer.MatchForTest(ctx, logger, req, pair.diskMM, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("open test own exact failed: ok=%v miss=%s err=%v", ok, miss, err)
		}
		if resp.Payload != "t2-own-exact-val" {
			t.Fatalf("giant bucket stole open test's own recording: got %q, want %q", resp.Payload, "t2-own-exact-val")
		}
	})

	t.Run("earlier_gap_fast_vs_full_parity", func(t *testing.T) {
		pool := make([]*models.Mock, 0, equalCopies+1)
		pool = append(pool, mkDiskStoreQueryMock(
			"gap0-first",
			"shop",
			equalSQL,
			"gap0-val",
			recBase.Add(-60*time.Second),
		))
		for i := 1; i <= equalCopies; i++ {
			pool = append(pool, mkDiskStoreQueryMock(
				fmt.Sprintf("gap1-%04d", i),
				"shop",
				equalSQL,
				fmt.Sprintf("gap1-%04d", i),
				recBase.Add(time.Duration(i)*time.Microsecond),
			))
		}

		pairFast := setupMySQLDiskVsMemoryBetweenTests(t, recBase, liveAt, pool)
		dcFast := &wire.DecodeContext{Database: "shop", Username: "app"}
		respFast, okFast, missFast, errFast := replayer.MatchForTest(ctx, logger, req, pairFast.diskMM, dcFast)
		if errFast != nil || !okFast || respFast == nil {
			t.Fatalf("fast match failed: ok=%v miss=%s err=%v", okFast, missFast, errFast)
		}

		replayer.SetMySQLGiantExactBypassForTest(true)
		defer replayer.SetMySQLGiantExactBypassForTest(false)
		pairFull := setupMySQLDiskVsMemoryBetweenTests(t, recBase, liveAt, pool)
		dcFull := &wire.DecodeContext{Database: "shop", Username: "app"}
		respFull, okFull, missFull, errFull := replayer.MatchForTest(ctx, logger, req, pairFull.diskMM, dcFull)
		if errFull != nil || !okFull || respFull == nil {
			t.Fatalf("full match failed: ok=%v miss=%s err=%v", okFull, missFull, errFull)
		}
		if respFast.Payload != respFull.Payload {
			t.Fatalf("fast vs full parity mismatch: fast=%q full=%q", respFast.Payload, respFull.Payload)
		}
	})

	t.Run("bypass_fallback_still_singleflights_range_recorded_set_by_keys", func(t *testing.T) {
		pool := make([]*models.Mock, 0, equalCopies)
		for i := 1; i <= equalCopies; i++ {
			pool = append(pool, mkDiskStoreQueryMock(
				fmt.Sprintf("eq-%04d", i),
				"shop",
				equalSQL,
				fmt.Sprintf("eq-%04d", i),
				recBase.Add(time.Duration(i)*time.Microsecond),
			))
		}
		pair := setupMySQLDiskVsMemoryBetweenTests(t, recBase, liveAt, pool)
		pair.diskMM.SetRecordedDiskStores([]*proxy.DiskMocks{pair.disk})

		replayer.SetMySQLGiantExactBypassForTest(true)
		defer replayer.SetMySQLGiantExactBypassForTest(false)

		rangeKeys0 := replayer.MySQLSetExactKeyedRangeScansForTest()
		const n = 32
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]error, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				dc := &wire.DecodeContext{Database: "shop", Username: "app"}
				<-start
				resp, ok, miss, err := replayer.MatchForTest(ctx, logger, req, pair.diskMM, dc)
				if err != nil {
					errs[idx] = err
				} else if !ok || resp == nil {
					errs[idx] = fmt.Errorf("caller %d missed: %s", idx, miss)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				t.Fatalf("bypass caller failed: %v", err)
			}
		}
		got := replayer.MySQLSetExactKeyedRangeScansForTest() - rangeKeys0
		t.Logf("bypass_32c: rangeKeyScans=%d", got)
		if got != 1 {
			t.Fatalf("expected RangeRecordedSetByKeys single-flight == 1 across %d callers, got %d", n, got)
		}
	})

	t.Run("b1_wrong_db_outside_giant_cohort_refused", func(t *testing.T) {
		pool := make([]*models.Mock, 0, equalCopies+1)
		// Seed a recording in db "other_db" so "other_db" is a known recorded DB.
		pool = append(pool, mkDiskStoreQueryMock(
			"other-db-seed",
			"other_db",
			"SELECT value FROM seed WHERE id = 1",
			"seed-val",
			recBase.Add(-5*time.Second),
		))
		for i := 1; i <= equalCopies; i++ {
			pool = append(pool, mkDiskStoreQueryMock(
				fmt.Sprintf("shop-eq-%04d", i),
				"shop",
				equalSQL,
				fmt.Sprintf("shop-val-%04d", i),
				recBase.Add(time.Duration(i)*time.Microsecond),
			))
		}
		pair := setupMySQLDiskVsMemoryBetweenTests(t, recBase, liveAt, pool)

		// Live call from "other_db" must NOT be served a "shop" recording.
		dcWrong := &wire.DecodeContext{Database: "other_db", Username: "app"}
		resp, ok, _, err := replayer.MatchForTest(ctx, logger, req, pair.diskMM, dcWrong)
		if err != nil {
			t.Fatalf("wrong-db call returned err: %v", err)
		}
		if ok && resp != nil {
			t.Fatalf("B1 regression: wrong-db outside call served %q from shop giant cohort", resp.Payload)
		}
	})

	t.Run("b1_date_literal_outside_giant_bails_to_clock_check", func(t *testing.T) {
		const dateSQL = "SELECT value FROM events WHERE day = '2026-12-26'"
		dateReq := mkDiskStoreQueryReq(dateSQL)
		pool := make([]*models.Mock, 0, equalCopies)
		for i := 1; i <= equalCopies; i++ {
			pool = append(pool, mkDiskStoreQueryMock(
				fmt.Sprintf("date-eq-%04d", i),
				"shop",
				dateSQL,
				fmt.Sprintf("date-val-%04d", i),
				recBase.Add(time.Duration(i)*time.Microsecond),
			))
		}
		pairFast := setupMySQLDiskVsMemoryBetweenTests(t, recBase, liveAt, pool)
		dcFast := &wire.DecodeContext{Database: "shop", Username: "app"}
		respFast, okFast, _, errFast := replayer.MatchForTest(ctx, logger, dateReq, pairFast.diskMM, dcFast)
		if errFast != nil {
			t.Fatalf("date fast call err: %v", errFast)
		}

		replayer.SetMySQLGiantExactBypassForTest(true)
		defer replayer.SetMySQLGiantExactBypassForTest(false)
		pairFull := setupMySQLDiskVsMemoryBetweenTests(t, recBase, liveAt, pool)
		dcFull := &wire.DecodeContext{Database: "shop", Username: "app"}
		respFull, okFull, _, errFull := replayer.MatchForTest(ctx, logger, dateReq, pairFull.diskMM, dcFull)
		if errFull != nil {
			t.Fatalf("date full call err: %v", errFull)
		}
		if okFast != okFull || (okFast && respFast.Payload != respFull.Payload) {
			t.Fatalf("B1 date-literal parity mismatch: fast=(ok=%v,payload=%v) full=(ok=%v,payload=%v)",
				okFast, respFast, okFull, respFull)
		}
	})

	t.Run("b2_incomplete_exchange_giant_worker_not_lent", func(t *testing.T) {
		pool := make([]*models.Mock, 0, equalCopies)
		for i := 1; i <= equalCopies; i++ {
			m := mkDiskStoreQueryMock(
				fmt.Sprintf("cursor-eq-%04d", i),
				"shop",
				equalSQL,
				fmt.Sprintf("cursor-val-%04d", i),
				recBase.Add(time.Duration(i)*time.Microsecond),
			)
			// SERVER_STATUS_CURSOR_EXISTS (0x0040) marks an incomplete exchange.
			m.Spec.MySQLResponses[0].PacketBundle.Message = &mysql.OKPacket{
				AffectedRows: 0,
				LastInsertID: 0,
				StatusFlags:  0x0040,
			}
			pool = append(pool, m)
		}
		pair := setupMySQLDiskVsMemoryBetweenTests(t, recBase, liveAt, pool)
		ownOther := mkDiskStoreQueryMock(
			"t2-own-other",
			"shop",
			"SELECT value FROM own WHERE id = 9999999",
			"t2-own-other",
			recBase.Add(2*time.Hour+time.Second),
		)
		pair.diskMM.ServeExactWorker(pair.poolNames)
		pair.diskMM.ServeExactTest("t2", []*models.Mock{ownOther})

		dc := &wire.DecodeContext{Database: "shop", Username: "app"}
		resp, ok, _, err := replayer.MatchForTest(ctx, logger, req, pair.diskMM, dc)
		if err != nil {
			t.Fatalf("incomplete-exchange call returned err: %v", err)
		}
		if ok && resp != nil {
			t.Fatalf("B2 regression: lent incomplete-exchange worker recording %q in open test", resp.Payload)
		}
	})

	t.Run("b3_m0_cross_connection_intx_isolated", func(t *testing.T) {
		pool := make([]*models.Mock, 0, equalCopies)
		for i := 1; i <= equalCopies; i++ {
			m := mkDiskStoreQueryMock(
				fmt.Sprintf("nontx-eq-%04d", i),
				"shop",
				equalSQL,
				fmt.Sprintf("nontx-val-%04d", i),
				recBase.Add(time.Duration(i)*time.Microsecond),
			)
			// Non-tx recorded response (StatusFlags=0x0002 AUTOCOMMIT, no IN_TRANS).
			m.Spec.MySQLResponses[0].PacketBundle.Message = &mysql.OKPacket{
				AffectedRows: 0,
				LastInsertID: 0,
				StatusFlags:  0x0002,
			}
			pool = append(pool, m)
		}
		pair := setupMySQLDiskVsMemoryBetweenTests(t, recBase, liveAt, pool)
		pair.diskMM.SetExactMatching(false)

		// Warm the bucket with a non-tx connection (InTx=false).
		dcNoTx := &wire.DecodeContext{Database: "shop", Username: "app", InTx: false}
		resp1, ok1, miss1, err1 := replayer.MatchForTest(ctx, logger, req, pair.diskMM, dcNoTx)
		if err1 != nil || !ok1 || resp1 == nil {
			t.Fatalf("non-tx warm call failed: ok=%v miss=%s err=%v", ok1, miss1, err1)
		}

		// Second connection with InTx=true must NOT reuse the non-tx bucket in M0
		// without matching full-walk parity (fast ON == fast OFF).
		dcInTx := &wire.DecodeContext{Database: "shop", Username: "app", InTx: true}
		respFast, okFast, _, errFast := replayer.MatchForTest(ctx, logger, req, pair.diskMM, dcInTx)
		if errFast != nil {
			t.Fatalf("in-tx fast call failed: %v", errFast)
		}

		replayer.SetMySQLGiantExactBypassForTest(true)
		defer replayer.SetMySQLGiantExactBypassForTest(false)
		pairFull := setupMySQLDiskVsMemoryBetweenTests(t, recBase, liveAt, pool)
		pairFull.diskMM.SetExactMatching(false)
		dcNoTxFull := &wire.DecodeContext{Database: "shop", Username: "app", InTx: false}
		if _, okW, _, errW := replayer.MatchForTest(ctx, logger, req, pairFull.diskMM, dcNoTxFull); errW != nil || !okW {
			t.Fatalf("full non-tx warm call failed: ok=%v err=%v", okW, errW)
		}
		dcInTxFull := &wire.DecodeContext{Database: "shop", Username: "app", InTx: true}
		respFull, okFull, _, errFull := replayer.MatchForTest(ctx, logger, req, pairFull.diskMM, dcInTxFull)
		if errFull != nil {
			t.Fatalf("in-tx full call failed: %v", errFull)
		}
		if okFast != okFull || (okFast && respFast.Payload != respFull.Payload) {
			t.Fatalf("B3 regression: M0 InTx parity mismatch fast=(ok=%v,payload=%v) full=(ok=%v,payload=%v)",
				okFast, respFast, okFull, respFull)
		}
	})
}
