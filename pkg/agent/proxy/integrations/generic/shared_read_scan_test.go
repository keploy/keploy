package generic_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func sqlServerSharedScanMaxWall() time.Duration {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "-race" && s.Value == "true" {
				return 15 * time.Second
			}
		}
	}
	return 2 * time.Second
}

func buildSQLServerOwnSelectRPC(idVal string) []byte {
	return buildTDSPauseRPC(
		"SELECT value FROM own WHERE id = @p1",
		"@p1 bigint",
		[]string{"@p1"},
		[]string{idVal},
	)
}

func buildSQLServerOwnInsertRPC(idVal, val string) []byte {
	return buildTDSPauseRPC(
		"INSERT INTO own (id, value) VALUES (@p1, @p2)",
		"@p1 bigint,@p2 nvarchar(4000)",
		[]string{"@p1", "@p2"},
		[]string{idVal, val},
	)
}

func setupOpenTestSQLServerBurstMM(t *testing.T, recDay, liveDay time.Time, outside []*models.Mock, own []*models.Mock) (*proxy.MockManager, []models.TestWindow) {
	t.Helper()
	logger := zap.NewNop()
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recDay.Add(10 * time.Second), End: recDay.Add(15 * time.Second)},
		{TestCase: "test-2", Start: recDay.Add(30 * time.Second), End: recDay.Add(35 * time.Second)},
		{TestCase: "test-3", Start: recDay.Add(50 * time.Second), End: recDay.Add(55 * time.Second)},
	}
	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
	mm.SeedRecordedWindows(windows)
	mm.SetMocksWithWindow(own, outside, models.BaseTime, liveDay.Add(time.Hour))
	mm.ServeExactTest("test-2", own)
	return mm, windows
}

// TestSQLServer_200NeverRecordedReads_6000Equal_OpenTest reproduces the
// kit-gapms STOPALL=open BURST=changed workload: 6,000 equal outside SELECT
// copies (each with its own recorded timestamp across pauses) plus 6,000 equal
// outside INSERT copies, with test-2 open and 200 concurrent callers sending
// 200 distinct never-recorded IDs. All 200 must refuse and finish well under
// 1 second total (before the shared scan this takes tens of seconds).
func TestSQLServer_200NeverRecordedReads_6000Equal_OpenTest(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recDay := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	liveDay := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	meta := map[string]string{"type": "config", "connID": "1"}

	selRaw := buildSQLServerOwnSelectRPC("1500001")
	selResp := mkTDSPauseRowResp("own-1500001")
	selOtherRaw := buildSQLServerOwnSelectRPC("1500002")
	selOtherResp := mkTDSPauseRowResp("own-1500002")
	insRaw := buildSQLServerOwnInsertRPC("2000001", "v-2000001")
	insResp := mkTDSPauseRowResp("ok-ins")

	const copies = 6000
	outside := make([]*models.Mock, 0, copies*2+1)
	for i := 0; i < copies; i++ {
		ts := recDay.Add(16*time.Second + time.Duration(i)*time.Millisecond)
		if i%2 == 1 {
			ts = recDay.Add(36*time.Second + time.Duration(i)*time.Millisecond)
		}
		outside = append(outside, makeTDSGenericMock(fmt.Sprintf("mock-sel-%d", i), selRaw, selResp, ts, meta, models.LifetimeSession))
		outside = append(outside, makeTDSGenericMock(fmt.Sprintf("mock-ins-%d", i), insRaw, insResp, ts.Add(100*time.Microsecond), meta, models.LifetimeSession))
	}
	outside = append(outside, makeTDSGenericMock("mock-sel-other", selOtherRaw, selOtherResp, recDay.Add(17*time.Second), meta, models.LifetimeSession))

	ownRaw := buildSQLServerOwnSelectRPC("1000001")
	ownMock := makeTDSGenericMock("own-t2", ownRaw, mkTDSPauseRowResp("own-1000001"), recDay.Add(31*time.Second), meta, models.LifetimePerTest)
	ownMock.TestModeInfo.IsFiltered = true

	mm, _ := setupOpenTestSQLServerBurstMM(t, recDay, liveDay, outside, []*models.Mock{ownMock})

	const callers = 200
	liveReqs := make([][]byte, callers)
	for i := 0; i < callers; i++ {
		liveReqs[i] = buildSQLServerOwnSelectRPC(fmt.Sprintf("%d", 8900100+i))
	}

	generic.ResetSharedReadScanCountersForTest()
	var matchedCount atomic.Int64
	var errCount atomic.Int64
	start := time.Now()
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		req := liveReqs[i]
		go func() {
			defer wg.Done()
			ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm)
			if err != nil {
				errCount.Add(1)
				return
			}
			if ok {
				matchedCount.Add(1)
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)
	outBuilds := generic.SharedOutsideReadBuildsForTest()
	dynBuilds := generic.SharedTDSDynBuildsForTest()
	t.Logf("6000 equal SELECT + 6000 INSERT x 200 never-recorded callers: matched=%d err=%d elapsed=%s outBuilds=%d dynBuilds=%d", matchedCount.Load(), errCount.Load(), elapsed, outBuilds, dynBuilds)
	if errCount.Load() != 0 {
		t.Fatalf("unexpected match errors: %d", errCount.Load())
	}
	if matchedCount.Load() != 0 {
		t.Fatalf("expected 0/200 never-recorded reads answered, got %d/200", matchedCount.Load())
	}
	if outBuilds < 1 || outBuilds > 2 {
		t.Fatalf("expected 1..2 shared outside-read builds across 200 callers, got %d", outBuilds)
	}
	if dynBuilds < 1 || dynBuilds > 2 {
		t.Fatalf("expected 1..2 shared TDS dyn builds across 200 callers, got %d", dynBuilds)
	}
	maxWall := sqlServerSharedScanMaxWall()
	if elapsed > maxWall {
		t.Fatalf("200 never-recorded reads over 6000 equal mocks took %s (want <= %s)", elapsed, maxWall)
	}
}

// TestSQLServer_200NeverRecordedReads_6000Differing_OpenTest verifies the
// shared scan handles 6,000 DIFFERING recorded SELECT IDs (id=1..6000, each
// with its own distinct answer) under 200 concurrent never-recorded callers
// without repeating per-caller full scans.
func TestSQLServer_200NeverRecordedReads_6000Differing_OpenTest(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recDay := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	liveDay := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	meta := map[string]string{"type": "config", "connID": "1"}

	const distinct = 6000
	outside := make([]*models.Mock, 0, distinct)
	for i := 1; i <= distinct; i++ {
		ts := recDay.Add(16*time.Second + time.Duration(i)*time.Millisecond)
		if i%2 == 0 {
			ts = recDay.Add(36*time.Second + time.Duration(i)*time.Millisecond)
		}
		raw := buildSQLServerOwnSelectRPC(fmt.Sprintf("%d", i))
		resp := mkTDSPauseRowResp(fmt.Sprintf("own-%d", i))
		outside = append(outside, makeTDSGenericMock(fmt.Sprintf("mock-diff-%d", i), raw, resp, ts, meta, models.LifetimeSession))
	}
	ownMock := makeTDSGenericMock("own-t2", buildSQLServerOwnSelectRPC("1000001"), mkTDSPauseRowResp("own-1000001"), recDay.Add(31*time.Second), meta, models.LifetimePerTest)
	ownMock.TestModeInfo.IsFiltered = true

	mm, _ := setupOpenTestSQLServerBurstMM(t, recDay, liveDay, outside, []*models.Mock{ownMock})

	const callers = 200
	liveReqs := make([][]byte, callers)
	for i := 0; i < callers; i++ {
		liveReqs[i] = buildSQLServerOwnSelectRPC(fmt.Sprintf("%d", 8900100+i))
	}

	generic.ResetSharedReadScanCountersForTest()
	var matchedCount atomic.Int64
	var errCount atomic.Int64
	start := time.Now()
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		req := liveReqs[i]
		go func() {
			defer wg.Done()
			ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm)
			if err != nil {
				errCount.Add(1)
				return
			}
			if ok {
				matchedCount.Add(1)
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)
	outBuilds := generic.SharedOutsideReadBuildsForTest()
	dynBuilds := generic.SharedTDSDynBuildsForTest()
	t.Logf("6000 differing SELECT x 200 never-recorded callers: matched=%d err=%d elapsed=%s outBuilds=%d dynBuilds=%d", matchedCount.Load(), errCount.Load(), elapsed, outBuilds, dynBuilds)
	if errCount.Load() != 0 {
		t.Fatalf("unexpected match errors: %d", errCount.Load())
	}
	if matchedCount.Load() != 0 {
		t.Fatalf("expected 0/200 never-recorded reads answered, got %d/200", matchedCount.Load())
	}
	if outBuilds < 1 || outBuilds > 2 {
		t.Fatalf("expected 1..2 shared outside-read builds across 200 callers, got %d", outBuilds)
	}
	if dynBuilds < 1 || dynBuilds > 2 {
		t.Fatalf("expected 1..2 shared TDS dyn builds across 200 callers, got %d", dynBuilds)
	}
	maxWall := sqlServerSharedScanMaxWall()
	if elapsed > maxWall {
		t.Fatalf("200 never-recorded reads over 6000 differing mocks took %s (want <= %s)", elapsed, maxWall)
	}
}

// TestSQLServer_MarkedNoiseOnlyRead_OpenTest covers the INBOX 22:06 Fold-30
// row: a changed SQL Server outside read whose ONLY difference is a value
// marked as noise must still be answered while test n+1 is open (both whole-
// piece marked noise via sentReq and inline slot-value noise).
func TestSQLServer_MarkedNoiseOnlyRead_OpenTest(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recDay := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	liveDay := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	meta := map[string]string{"type": "config", "connID": "1"}

	rec1 := buildSQLServerOwnSelectRPC("1500001")
	rec2 := buildSQLServerOwnSelectRPC("1500002")
	live := buildSQLServerOwnSelectRPC("9999999")

	t.Run("whole_piece_noise_via_sentReq", func(t *testing.T) {
		m1 := makeTDSGenericMock("p1-noisy-piece", rec1, mkTDSPauseRowResp("NOISY-A"), recDay.Add(18*time.Second), meta, models.LifetimeSession)
		m1.Noise = []string{base64.StdEncoding.EncodeToString(rec1)}
		m2 := makeTDSGenericMock("p1-other", rec2, mkTDSPauseRowResp("OTHER-B"), recDay.Add(19*time.Second), meta, models.LifetimeSession)
		ownMock := makeTDSGenericMock("own-t2", buildSQLServerOwnSelectRPC("1000001"), mkTDSPauseRowResp("OWN"), recDay.Add(31*time.Second), meta, models.LifetimePerTest)
		ownMock.TestModeInfo.IsFiltered = true

		mm, _ := setupOpenTestSQLServerBurstMM(t, recDay, liveDay, []*models.Mock{m1, m2}, []*models.Mock{ownMock})
		ok, resps, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !ok || !strings.Contains(decodeTDSPauseResp(resps), "NOISY-A") {
			t.Fatalf("marked-noise-only SQL Server read in open test must be answered (want NOISY-A), got ok=%v resp=%q", ok, decodeTDSPauseResp(resps))
		}
	})

	t.Run("inline_slot_value_noise", func(t *testing.T) {
		m1 := makeTDSGenericMock("p1-noisy-slot", rec1, mkTDSPauseRowResp("NOISY-SLOT"), recDay.Add(18*time.Second), meta, models.LifetimeSession)
		m1.Noise = []string{"1500001"}
		m2 := makeTDSGenericMock("p1-other", rec2, mkTDSPauseRowResp("OTHER-B"), recDay.Add(19*time.Second), meta, models.LifetimeSession)
		ownMock := makeTDSGenericMock("own-t2", buildSQLServerOwnSelectRPC("1000001"), mkTDSPauseRowResp("OWN"), recDay.Add(31*time.Second), meta, models.LifetimePerTest)
		ownMock.TestModeInfo.IsFiltered = true

		mm, _ := setupOpenTestSQLServerBurstMM(t, recDay, liveDay, []*models.Mock{m1, m2}, []*models.Mock{ownMock})
		ok, resps, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !ok || !strings.Contains(decodeTDSPauseResp(resps), "NOISY-SLOT") {
			t.Fatalf("inline slot-noise SQL Server read in open test must be answered (want NOISY-SLOT), got ok=%v resp=%q", ok, decodeTDSPauseResp(resps))
		}
	})
}

// TestSQLServer_SharedScan_FastEqualsFull_Parity proves bit-for-bit parity
// between the shared scan fast path and the uncached full path
// (SetOutsideRuleABypassFastPathForTest(true)) across never-recorded reads,
// exact hits, UUIDs, timestamps, same-answer numeric counters, distinct-answer
// entity IDs, and marked-noise reads.
func TestSQLServer_SharedScan_FastEqualsFull_Parity(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recDay := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	liveDay := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	meta := map[string]string{"type": "config", "connID": "1"}

	const (
		uuidRec   = "11111111-2222-4333-8444-555555555501"
		uuidFresh = "99999999-aaaa-4bbb-8ccc-dddddddddd01"
	)

	buildPool := func() ([]*models.Mock, []*models.Mock) {
		var outside []*models.Mock
		// 40 distinct-answer entity SELECTs (id=1..40).
		for i := 1; i <= 40; i++ {
			ts := recDay.Add(16*time.Second + time.Duration(i)*10*time.Millisecond)
			outside = append(outside, makeTDSGenericMock(
				fmt.Sprintf("ent-%d", i),
				buildSQLServerOwnSelectRPC(fmt.Sprintf("%d", i)),
				mkTDSPauseRowResp(fmt.Sprintf("ENT-%d", i)),
				ts, meta, models.LifetimeSession,
			))
		}
		// 20 equal copies of same-answer counter SELECT (id=101,102 -> SAME-OK).
		for i := 0; i < 20; i++ {
			idVal := "101"
			if i%2 == 1 {
				idVal = "102"
			}
			raw := buildTDSPauseRPC(
				"SELECT status FROM dbo.counter_read WHERE seq = @p1",
				"@p1 bigint", []string{"@p1"}, []string{idVal},
			)
			outside = append(outside, makeTDSGenericMock(
				fmt.Sprintf("ctr-%d", i), raw, mkTDSPauseRowResp("SAME-OK"),
				recDay.Add(18*time.Second+time.Duration(i)*time.Millisecond), meta, models.LifetimeSession,
			))
		}
		// UUID read in pause 1.
		uuidRaw := buildTDSPauseRPC(
			"SELECT payload FROM dbo.uuid_items WHERE uid = @p1",
			"@p1 nvarchar(64)", []string{"@p1"}, []string{uuidRec},
		)
		outside = append(outside, makeTDSGenericMock(
			"uuid-p1", uuidRaw, mkTDSPauseRowResp("UUID-OK"),
			recDay.Add(20*time.Second), meta, models.LifetimeSession,
		))
		// Timestamp read in pause 1.
		tsRaw := buildTDSPauseRPC(
			"SELECT tag FROM dbo.audit_log WHERE created_at >= @p1",
			"@p1 nvarchar(64)", []string{"@p1"}, []string{"2026-11-30T10:00:21Z"},
		)
		outside = append(outside, makeTDSGenericMock(
			"ts-p1", tsRaw, mkTDSPauseRowResp("TS-OK"),
			recDay.Add(21*time.Second), meta, models.LifetimeSession,
		))
		// Text entity ID read (U7 -> U11 must refuse).
		u7Raw := buildTDSPauseRPC(
			"SELECT name FROM dbo.customers WHERE code = @p1",
			"@p1 nvarchar(32)", []string{"@p1"}, []string{"U7"},
		)
		outside = append(outside, makeTDSGenericMock(
			"cust-u7", u7Raw, mkTDSPauseRowResp("CUST-U7"),
			recDay.Add(22*time.Second), meta, models.LifetimeSession,
		))
		// Marked-noise read.
		noisyRaw := buildTDSPauseRPC(
			"SELECT val FROM dbo.noisy_tbl WHERE k = @p1",
			"@p1 bigint", []string{"@p1"}, []string{"555"},
		)
		noisyM := makeTDSGenericMock(
			"noisy-555", noisyRaw, mkTDSPauseRowResp("NOISY-555"),
			recDay.Add(23*time.Second), meta, models.LifetimeSession,
		)
		noisyM.Noise = []string{"555"}
		outside = append(outside, noisyM)
		outside = append(outside, makeTDSGenericMock(
			"noisy-556",
			buildTDSPauseRPC("SELECT val FROM dbo.noisy_tbl WHERE k = @p1", "@p1 bigint", []string{"@p1"}, []string{"556"}),
			mkTDSPauseRowResp("NOISY-556"),
			recDay.Add(23*time.Second+50*time.Millisecond), meta, models.LifetimeSession,
		))

		ownMock := makeTDSGenericMock("own-t2", buildSQLServerOwnSelectRPC("1000001"), mkTDSPauseRowResp("OWN"), recDay.Add(31*time.Second), meta, models.LifetimePerTest)
		ownMock.TestModeInfo.IsFiltered = true
		return outside, []*models.Mock{ownMock}
	}

	cases := []struct {
		name string
		req  []byte
		want bool
	}{
		{name: "never_recorded_entity_id", req: buildSQLServerOwnSelectRPC("8900100"), want: false},
		{name: "exact_recorded_entity_id", req: buildSQLServerOwnSelectRPC("25"), want: true},
		{name: "same_answer_counter", req: buildTDSPauseRPC("SELECT status FROM dbo.counter_read WHERE seq = @p1", "@p1 bigint", []string{"@p1"}, []string{"999"}), want: true},
		{name: "fresh_uuid_read", req: buildTDSPauseRPC("SELECT payload FROM dbo.uuid_items WHERE uid = @p1", "@p1 nvarchar(64)", []string{"@p1"}, []string{uuidFresh}), want: true},
		{name: "moved_timestamp_read", req: buildTDSPauseRPC("SELECT tag FROM dbo.audit_log WHERE created_at >= @p1", "@p1 nvarchar(64)", []string{"@p1"}, []string{"2026-12-27T14:00:21Z"}), want: true},
		{name: "text_entity_u7_to_u11", req: buildTDSPauseRPC("SELECT name FROM dbo.customers WHERE code = @p1", "@p1 nvarchar(32)", []string{"@p1"}, []string{"U11"}), want: false},
		{name: "marked_noise_read", req: buildTDSPauseRPC("SELECT val FROM dbo.noisy_tbl WHERE k = @p1", "@p1 bigint", []string{"@p1"}, []string{"777"}), want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runMode := func(bypass bool) (bool, string) {
				prev := generic.SetOutsideRuleABypassFastPathForTest(bypass)
				defer generic.SetOutsideRuleABypassFastPathForTest(prev)
				outside, own := buildPool()
				mm, _ := setupOpenTestSQLServerBurstMM(t, recDay, liveDay, outside, own)
				ok, resps, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{tc.req}, mm)
				if err != nil {
					t.Fatalf("bypass=%v err: %v", bypass, err)
				}
				return ok, decodeTDSPauseResp(resps)
			}
			fastOK, fastResp := runMode(false)
			fullOK, fullResp := runMode(true)
			if fastOK != fullOK || fastResp != fullResp {
				t.Fatalf("parity mismatch: fast=(%v,%q) full=(%v,%q)", fastOK, fastResp, fullOK, fullResp)
			}
			if fastOK != tc.want {
				t.Fatalf("want matched=%v, got matched=%v resp=%q", tc.want, fastOK, fastResp)
			}
		})
	}
}

// TestSQLServer_SharedScan_NeverSharesNothingFound_AndClearedOnRestage verifies
// that an empty or cancelled scan never poisons subsequent calls and that
// restaging clears cached shared scan indices.
func TestSQLServer_SharedScan_NeverSharesNothingFound_AndClearedOnRestage(t *testing.T) {
	logger := zap.NewNop()
	recDay := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	liveDay := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	meta := map[string]string{"type": "config", "connID": "1"}
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recDay.Add(10 * time.Second), End: recDay.Add(15 * time.Second)},
		{TestCase: "test-2", Start: recDay.Add(30 * time.Second), End: recDay.Add(35 * time.Second)},
	}
	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
	mm.SeedRecordedWindows(windows)

	live := buildTDSPauseRPC("SELECT status FROM dbo.counter_read WHERE seq = @p1", "@p1 bigint", []string{"@p1"}, []string{"999"})

	// 1. Empty pool: returns miss ("nothing found" must NOT be cached).
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, liveDay.Add(time.Hour))
	mm.ServeExactTest("test-2", nil)
	if ok, _, err := generic.FuzzyMatchForTest(context.Background(), logger, [][]byte{live}, mm); err != nil || ok {
		t.Fatalf("empty pool want miss, got ok=%v err=%v", ok, err)
	}

	// 2. Restage with real recordings, first call uses cancelled context -> must NOT poison cache.
	rec := makeTDSGenericMock(
		"ctr-1",
		buildTDSPauseRPC("SELECT status FROM dbo.counter_read WHERE seq = @p1", "@p1 bigint", []string{"@p1"}, []string{"101"}),
		mkTDSPauseRowResp("RESTAGED-OK"),
		recDay.Add(18*time.Second), meta, models.LifetimeSession,
	)
	mm.SetMocksWithWindow(nil, []*models.Mock{rec}, models.BaseTime, liveDay.Add(time.Hour))
	mm.ServeExactTest("test-2", nil)

	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, _ = generic.FuzzyMatchForTest(cctx, logger, [][]byte{live}, mm)

	// 3. Uncancelled call immediately after cancelled call MUST succeed.
	ok, resps, err := generic.FuzzyMatchForTest(context.Background(), logger, [][]byte{live}, mm)
	if err != nil {
		t.Fatalf("unexpected err after restage: %v", err)
	}
	if !ok || !strings.Contains(decodeTDSPauseResp(resps), "RESTAGED-OK") {
		t.Fatalf("expected RESTAGED-OK after restage/cancelled call, got ok=%v resp=%q", ok, decodeTDSPauseResp(resps))
	}
}
