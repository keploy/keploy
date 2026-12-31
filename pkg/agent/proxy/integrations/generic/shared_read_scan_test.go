package generic_test

import (
	"context"
	"crypto/sha256"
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
				return 30 * time.Second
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
	prevBypass := generic.SetShapeBucketBypassForTest(true)
	t.Cleanup(func() { generic.SetShapeBucketBypassForTest(prevBypass) })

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
	prevBypass := generic.SetShapeBucketBypassForTest(true)
	t.Cleanup(func() { generic.SetShapeBucketBypassForTest(prevBypass) })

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

// TestSQLServer_MarkedNoiseOnlyRead_OpenTest covers the Fold-30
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

// TestGeneric_200NeverRecordedPlainReads_6000Equal_FastEqualsFull verifies
// that 200 concurrent never-recorded plain-text Generic reads (e.g.
// "READ own 8900001\n") against 6,000 equal recorded reads + 6,000 equal
// recorded writes finish quickly with 0/200 answered, matching full uncached
// parity, and that FindStagedNotOwned stays fast and accurate under 200 misses.
func TestGeneric_200NeverRecordedPlainReads_6000Equal_FastEqualsFull(t *testing.T) {
	logger := zap.NewNop()
	recDay := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	liveDay := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recDay.Add(10 * time.Second), End: recDay.Add(15 * time.Second)},
		{TestCase: "test-2", Start: recDay.Add(30 * time.Second), End: recDay.Add(35 * time.Second)},
	}
	const nPerKind = 6000
	bg := make([]*models.Mock, 0, 2*nPerKind+2)
	bgNames := make([]string, 0, 2*nPerKind)
	readReq := []byte("READ own 1500001\n")
	readResp := []byte("own-1500001\n")
	writeReq := []byte("WRITE log 1600001\n")
	writeResp := []byte("wrote-1600001\n")
	for i := 0; i < nPerKind; i++ {
		ts := recDay.Add(18*time.Second + time.Duration(i)*time.Millisecond)
		rName := fmt.Sprintf("gen-read-%d", i)
		wName := fmt.Sprintf("gen-write-%d", i)
		bgNames = append(bgNames, rName, wName)
		bg = append(bg, makeTDSGenericMock(
			rName,
			readReq, readResp, ts,
			map[string]string{"type": "config", "connID": "1", models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
			models.LifetimePerTest,
		))
		bg = append(bg, makeTDSGenericMock(
			wName,
			writeReq, writeResp, ts,
			map[string]string{"type": "config", "connID": "1", models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
			models.LifetimePerTest,
		))
	}
	// Include one distinct other-test per-test mock to verify FindStagedNotOwned
	// still names an exact other-test recording accurately.
	otherReq := []byte("READ own 7777777\n")
	otherMock := makeTDSGenericMock(
		"gen-other-pertest",
		otherReq, []byte("own-7777777\n"), recDay.Add(12*time.Second),
		map[string]string{"type": "config", "connID": "1", models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
		models.LifetimePerTest,
	)
	bg = append(bg, otherMock)

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
	mm.SeedRecordedWindows(windows)
	mm.SetMocksWithWindow(nil, bg, models.BaseTime, liveDay.Add(time.Hour))
	mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
	mm.ServeExactTest("test-2", nil)

	// 1. Parity: fast path vs bypass full path on a single never-recorded read.
	probe := []byte("READ own 8900000\n")
	generic.SetOutsideRuleABypassFastPathForTest(false)
	fastOK, _, fastErr := generic.FuzzyMatchForTest(context.Background(), logger, [][]byte{probe}, mm)
	if fastErr != nil {
		t.Fatalf("fast err: %v", fastErr)
	}
	generic.SetOutsideRuleABypassFastPathForTest(true)
	fullOK, _, fullErr := generic.FuzzyMatchForTest(context.Background(), logger, [][]byte{probe}, mm)
	generic.SetOutsideRuleABypassFastPathForTest(false)
	if fullErr != nil {
		t.Fatalf("full err: %v", fullErr)
	}
	if fastOK != fullOK || fastOK {
		t.Fatalf("parity mismatch: fastOK=%v fullOK=%v want false", fastOK, fullOK)
	}

	// 2. 200 concurrent never-recorded reads + FindStagedNotOwned misses.
	const callers = 200
	var wg sync.WaitGroup
	var answered atomic.Int32
	var errs atomic.Int32
	start := time.Now()
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			live := []byte(fmt.Sprintf("READ own %d\n", 8900001+id))
			ok, _, err := generic.FuzzyMatchForTest(context.Background(), logger, [][]byte{live}, mm)
			if err != nil {
				errs.Add(1)
				return
			}
			if ok {
				answered.Add(1)
			}
			call := mm.MarkCallRound()
			present, known, moved := mm.HasStagedGenericPerTestDigest(call, sha256.Sum256(live))
			if moved || !known || present {
				errs.Add(1)
			}
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(start)
	if errs.Load() != 0 {
		t.Fatalf("got %d errors/false-names", errs.Load())
	}
	if answered.Load() != 0 {
		t.Fatalf("want 0/200 answered, got %d", answered.Load())
	}
	t.Logf("200 concurrent plain Generic reads + FindStagedNotOwned over 12000 mocks finished in %v", elapsed)
	if maxWall := sqlServerSharedScanMaxWall(); elapsed > maxWall {
		t.Fatalf("200 concurrent plain Generic reads over 12000 background mocks took %s (want <= %s)", elapsed, maxWall)
	}

	// 3. Exact match on other-test per-test mock is still named once.
	otherB64 := base64.StdEncoding.EncodeToString(otherReq)
	call := mm.MarkCallRound()
	gotName, restaged := mm.FindStagedNotOwned(models.GENERIC, call, func(mk *models.Mock) bool {
		return mk != nil && mk.Spec.Metadata[models.MetadataLifetimeKey] == models.MetadataLifetimePerTest &&
			len(mk.Spec.GenericRequests) == 1 && len(mk.Spec.GenericRequests[0].Message) == 1 &&
			mk.Spec.GenericRequests[0].Message[0].Data == otherB64
	})
	if restaged || gotName != "gen-other-pertest" {
		t.Fatalf("FindStagedNotOwned(other) = (%q, %v), want (%q, false)", gotName, restaged, "gen-other-pertest")
	}
	// Second call must NOT re-name the already-named mock.
	gotAgain, _ := mm.FindStagedNotOwned(models.GENERIC, mm.MarkCallRound(), func(mk *models.Mock) bool {
		return mk != nil && mk.Name == "gen-other-pertest"
	})
	if gotAgain != "" {
		t.Fatalf("FindStagedNotOwned re-named %q, want empty", gotAgain)
	}

	// 4. Verify StagedGenericPerTestDigestChecker pre-filter:
	// never-recorded digest -> (present=false, known=true, restaged=false);
	// recorded digest -> (present=true, known=true, restaged=false).
	missDigest := sha256.Sum256([]byte("READ own 9999999\n"))
	present, known, moved := mm.HasStagedGenericPerTestDigest(mm.MarkCallRound(), missDigest)
	if present || !known || moved {
		t.Fatalf("HasStagedGenericPerTestDigest(miss) = (%v,%v,%v), want (false,true,false)", present, known, moved)
	}
	hitDigest := sha256.Sum256(otherReq)
	present, known, moved = mm.HasStagedGenericPerTestDigest(mm.MarkCallRound(), hitDigest)
	if !present || !known || moved {
		t.Fatalf("HasStagedGenericPerTestDigest(hit) = (%v,%v,%v), want (true,true,false)", present, known, moved)
	}

	// 5. Same 200-caller open-test burst when outside recordings sit in
	// unfiltered without ServeExactBackground (InBackground == false, matching
	// the live kit-gapx open-test path): must still finish well under maxWall
	// with exact fast==full parity.
	mmUnf := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mmUnf.Close)
	mmUnf.SetExactMatching(true)
	mmUnf.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
	mmUnf.SeedRecordedWindows(windows)
	mmUnf.SetMocksWithWindow(nil, bg, models.BaseTime, liveDay.Add(time.Hour))
	mmUnf.ServeExactTest("test-2", nil)
	generic.SetOutsideRuleABypassFastPathForTest(false)
	fastUnfOK, _, fastUnfErr := generic.FuzzyMatchForTest(context.Background(), logger, [][]byte{probe}, mmUnf)
	generic.SetOutsideRuleABypassFastPathForTest(true)
	fullUnfOK, _, fullUnfErr := generic.FuzzyMatchForTest(context.Background(), logger, [][]byte{probe}, mmUnf)
	generic.SetOutsideRuleABypassFastPathForTest(false)
	if fastUnfErr != nil || fullUnfErr != nil || fastUnfOK != fullUnfOK || fastUnfOK {
		t.Fatalf("unfiltered open-test parity mismatch: fast=(%v,%v) full=(%v,%v)", fastUnfOK, fastUnfErr, fullUnfOK, fullUnfErr)
	}
	var answeredUnf, errsUnf atomic.Int32
	startUnf := time.Now()
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			live := []byte(fmt.Sprintf("READ own %d\n", 8910001+id))
			ok, _, err := generic.FuzzyMatchForTest(context.Background(), logger, [][]byte{live}, mmUnf)
			if err != nil {
				errsUnf.Add(1)
				return
			}
			if ok {
				answeredUnf.Add(1)
			}
		}(i)
	}
	wg.Wait()
	elapsedUnf := time.Since(startUnf)
	if errsUnf.Load() != 0 || answeredUnf.Load() != 0 {
		t.Fatalf("unfiltered open-test burst: answered=%d errs=%d want 0/0", answeredUnf.Load(), errsUnf.Load())
	}
	t.Logf("200 concurrent plain Generic reads (unfiltered open-test, InBackground=false) finished in %v", elapsedUnf)
	if maxWall := sqlServerSharedScanMaxWall(); elapsedUnf > maxWall {
		t.Fatalf("200 concurrent plain Generic reads (unfiltered open-test) took %s (want <= %s)", elapsedUnf, maxWall)
	}
}

// TestGeneric_OpenTest_200NeverRecordedReads_DoesNotStealOwnUnused checks
// that with test 2 open and 5 own unused recordings
// (READ own 1000002, 1700020..1700023), 200 concurrent never-recorded reads
// (READ own 8900100..299) MUST all refuse (0/200 answered) and leave all 5 of
// test 2's own unused recordings intact so test 2's own exact calls still hit.
func TestGeneric_OpenTest_200NeverRecordedReads_DoesNotStealOwnUnused(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recDay := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	liveDay := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recDay.Add(10 * time.Second), End: recDay.Add(15 * time.Second)},
		{TestCase: "test-2", Start: recDay.Add(30 * time.Second), End: recDay.Add(35 * time.Second)},
	}
	ownIDs := []string{"1000002", "1700020", "1700021", "1700022", "1700023"}
	ownMocks := make([]*models.Mock, 0, len(ownIDs))
	for i, id := range ownIDs {
		m := makeTDSGenericMock(
			"own-t2-"+id,
			[]byte("READ own "+id+"\n"),
			[]byte("own-"+id+"\n"),
			recDay.Add(31*time.Second+time.Duration(i)*100*time.Millisecond),
			map[string]string{"type": "mocks", "connID": "1"},
			models.LifetimePerTest,
		)
		m.TestModeInfo.IsFiltered = true
		ownMocks = append(ownMocks, m)
	}
	bg := []*models.Mock{
		makeTDSGenericMock("bg-r-1", []byte("READ own 1500001\n"), []byte("own-1500001\n"), recDay.Add(18*time.Second), map[string]string{"type": "config", "connID": "1"}, models.LifetimeSession),
	}

	for _, tc := range []struct {
		name  string
		exact bool
	}{
		{name: "M0_default", exact: false},
		{name: "M1_exact", exact: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ownCopy := make([]*models.Mock, 0, len(ownMocks))
			for _, m := range ownMocks {
				cp := *m
				ownCopy = append(ownCopy, &cp)
			}
			bgCopy := make([]*models.Mock, 0, len(bg))
			for _, m := range bg {
				cp := *m
				bgCopy = append(bgCopy, &cp)
			}

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(tc.exact)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
			mm.SeedRecordedWindows(windows)
			mm.SetMocksWithWindow(ownCopy, bgCopy, models.BaseTime, liveDay.Add(time.Hour))
			if tc.exact {
				mm.ServeExactBackground(models.RecordedWithS12Routing, []string{"bg-r-1"}, nil)
				mm.ServeExactTest("test-2", ownCopy)
			}

			const callers = 200
			var wg sync.WaitGroup
			var answered, errs atomic.Int32
			for i := 0; i < callers; i++ {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					live := []byte(fmt.Sprintf("READ own %d\n", 8900100+id))
					ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
					if err != nil {
						errs.Add(1)
						return
					}
					if ok {
						answered.Add(1)
					}
				}(i)
			}
			wg.Wait()
			if errs.Load() != 0 || answered.Load() != 0 {
				t.Fatalf("%s open-test 200 never-recorded reads stole own/bg recordings: answered=%d errs=%d (want 0/0)", tc.name, answered.Load(), errs.Load())
			}
			// Verify all 5 own recordings of test 2 remain intact and answer their exact calls.
			for _, id := range ownIDs {
				ok, resps, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("READ own " + id + "\n")}, mm)
				if err != nil || !ok || len(resps) == 0 {
					t.Fatalf("%s test-2 own recording %s lost or unanswered after never-recorded burst: ok=%v err=%v", tc.name, id, ok, err)
				}
				gotBytes, decErr := base64.StdEncoding.DecodeString(resps[0].Message[0].Data)
				if decErr != nil {
					gotBytes = []byte(resps[0].Message[0].Data)
				}
				want := "own-" + id + "\n"
				if string(gotBytes) != want {
					t.Fatalf("%s test-2 own recording %s got %q, want %q", tc.name, id, string(gotBytes), want)
				}
			}
		})
	}
}

// TestGeneric_OpenTest_NonProvenWrites_NeverStealOwnUnused verifies that when
// a test is open with unused own recordings, never-recorded non-write calls
// (Redis RESP GET/HGET/LRANGE, memcached gets, plain-text READ, and unknown
// binary calls both with embedded numbers and pure opaque frames) never steal
// the open test's own recordings, while proven writes keep matching.
func TestGeneric_OpenTest_NonProvenWrites_NeverStealOwnUnused(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recDay := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	liveDay := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recDay.Add(10 * time.Second), End: recDay.Add(15 * time.Second)},
		{TestCase: "test-2", Start: recDay.Add(30 * time.Second), End: recDay.Add(35 * time.Second)},
	}
	mkRESP := func(args ...string) []byte {
		var b strings.Builder
		fmt.Fprintf(&b, "*%d\r\n", len(args))
		for _, a := range args {
			fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(a), a)
		}
		return []byte(b.String())
	}
	mkOpaqueBin := func(id uint64) []byte {
		// 32-byte unknown binary frame: 26-byte common header + 6-byte record ID.
		// Jaccard similarity between different IDs is ~0.65 (>0.4, <0.9):
		// the released version refuses on filtered own recordings (0.9 floor), so strict
		// replay must not steal test-2's own recording.
		out := []byte{
			0xde, 0xad, 0xbe, 0xef, 0x01, 0x02, 0x03, 0x04,
			0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c,
			0x0d, 0x0e, 0x0f, 0x10, 0x11, 0x12, 0x13, 0x14,
			0x15, 0x16, 0, 0, 0, 0, 0, 0,
		}
		out[26] = byte(id >> 40)
		out[27] = byte(id >> 32)
		out[28] = byte(id >> 24)
		out[29] = byte(id >> 16)
		out[30] = byte(id >> 8)
		out[31] = byte(id)
		return out
	}

	cases := []struct {
		name  string
		mkReq func(id string, num uint64) []byte
	}{
		{
			name:  "redis_resp_GET",
			mkReq: func(id string, _ uint64) []byte { return mkRESP("GET", id) },
		},
		{
			name:  "redis_resp_HGET",
			mkReq: func(id string, _ uint64) []byte { return mkRESP("HGET", "own", id) },
		},
		{
			name:  "redis_resp_LRANGE",
			mkReq: func(id string, _ uint64) []byte { return mkRESP("LRANGE", "own", id, "10") },
		},
		{
			name:  "memcached_gets",
			mkReq: func(id string, _ uint64) []byte { return []byte("gets " + id + "\r\n") },
		},
		{
			name: "unknown_binary_embedded_number",
			mkReq: func(id string, _ uint64) []byte {
				out := []byte{0xca, 0xfe, 0x01, 0x00}
				out = append(out, []byte("item "+id)...)
				return append(out, 0x00, 0xff)
			},
		},
		{
			name:  "unknown_binary_opaque_frame",
			mkReq: func(_ string, num uint64) []byte { return mkOpaqueBin(num) },
		},
	}

	ownIDs := []struct {
		s string
		n uint64
	}{
		{"1000002", 0x112233445566},
		{"1700020", 0x223344556677},
		{"1700021", 0x334455667788},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, exactMode := range []bool{true, false} {
				modeName := "M0_default"
				if exactMode {
					modeName = "M1_exact"
				}
				t.Run(modeName, func(t *testing.T) {
					ownMocks := make([]*models.Mock, 0, len(ownIDs))
					for i, oid := range ownIDs {
						m := makeTDSGenericMock(
							"own-t2-"+tc.name+"-"+oid.s,
							tc.mkReq(oid.s, oid.n),
							[]byte("own-"+oid.s+"\n"),
							recDay.Add(31*time.Second+time.Duration(i)*100*time.Millisecond),
							map[string]string{"type": "mocks", "connID": "1"},
							models.LifetimePerTest,
						)
						m.TestModeInfo.IsFiltered = true
						ownMocks = append(ownMocks, m)
					}
					bg := []*models.Mock{
						makeTDSGenericMock("bg-other-1", []byte("PING\r\n"), []byte("+PONG\r\n"), recDay.Add(18*time.Second), map[string]string{"type": "config", "connID": "1"}, models.LifetimeSession),
					}

					mm := proxy.NewMockManager(nil, nil, logger)
					t.Cleanup(mm.Close)
					mm.SetExactMatching(exactMode)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
					mm.SeedRecordedWindows(windows)
					mm.SetMocksWithWindow(ownMocks, bg, models.BaseTime, liveDay.Add(time.Hour))
					if exactMode {
						mm.ServeExactBackground(models.RecordedWithS12Routing, []string{"bg-other-1"}, nil)
						mm.ServeExactTest("test-2", ownMocks)
					}

					for i := 0; i < 20; i++ {
						live := tc.mkReq(fmt.Sprintf("%d", 8900100+i), 0x8899aabbcc00+uint64(i))
						ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
						if err != nil {
							t.Fatalf("live %d unexpected err: %v", i, err)
						}
						if ok {
							t.Fatalf("%s/%s: never-recorded live call %d stole test-2 own recording", tc.name, modeName, i)
						}
					}
					for _, oid := range ownIDs {
						ok, resps, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{tc.mkReq(oid.s, oid.n)}, mm)
						if err != nil || !ok || len(resps) == 0 {
							t.Fatalf("%s/%s: own recording %s lost after burst: ok=%v err=%v", tc.name, modeName, oid.s, ok, err)
						}
						gotBytes, decErr := base64.StdEncoding.DecodeString(resps[0].Message[0].Data)
						if decErr != nil {
							gotBytes = []byte(resps[0].Message[0].Data)
						}
						if want := "own-" + oid.s + "\n"; string(gotBytes) != want {
							t.Fatalf("%s/%s: own recording %s got %q, want %q", tc.name, modeName, oid.s, string(gotBytes), want)
						}
					}
				})
			}
		})
	}
}

func TestPlainNumberNeverRecordedWrite_RefusedInAllStates_GenericAndTDS(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recDay := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveDay := recDay.Add(2 * time.Hour)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recDay.Add(5 * time.Second), End: recDay.Add(10 * time.Second)},
		{TestCase: "test-2", Start: recDay.Add(30 * time.Second), End: recDay.Add(35 * time.Second)},
		{TestCase: "test-3", Start: recDay.Add(55 * time.Second), End: recDay.Add(60 * time.Second)},
	}

	buildTDSBatch := func(sql string) []byte {
		u16 := make([]byte, 0, len(sql)*2)
		for _, r := range sql {
			u16 = append(u16, byte(r), byte(r>>8))
		}
		pktLen := 8 + len(u16)
		hdr := []byte{0x01, 0x01, byte(pktLen >> 8), byte(pktLen), 0x00, 0x00, 0x01, 0x00}
		return append(hdr, u16...)
	}
	tdsReceipt := []byte{
		0x04, 0x01, 0x00, 0x15, 0x00, 0x34, 0x01, 0x00,
		0xfd, 0x10, 0x00, 0xc3, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	}
	buildTDSData := func(val string) []byte {
		body := []byte{0x81, 0x01, 0x00, 0xd1, byte(len(val)), 0x00}
		body = append(body, val...)
		body = append(body, 0xfd, 0x00, 0x00)
		pktLen := 8 + len(body)
		hdr := []byte{0x04, 0x01, byte(pktLen >> 8), byte(pktLen), 0x00, 0x34, 0x01, 0x00}
		return append(hdr, body...)
	}
	tdsData := buildTDSData("wrote-1600001")

	type protoCase struct {
		name      string
		mkReq     func(id int) []byte
		resp      []byte
		wantCount int32
	}
	cases := []protoCase{
		{
			name:      "generic_plain_write_data_refused",
			mkReq:     func(id int) []byte { return []byte(fmt.Sprintf("WRITE log %d\n", id)) },
			resp:      []byte("wrote-1600001\n"),
			wantCount: 0,
		},
		{
			name: "tds_unnamed_number_data_write_refused",
			mkReq: func(id int) []byte {
				return buildTDSBatch(fmt.Sprintf("INSERT INTO log (id) OUTPUT INSERTED.id VALUES (%d)", id))
			},
			resp:      tdsData,
			wantCount: 0,
		},
		{
			name: "tds_unnamed_number_receipt_write_refused_after_start",
			mkReq: func(id int) []byte {
				return buildTDSBatch(fmt.Sprintf("INSERT INTO log (id) VALUES (%d)", id))
			},
			resp:      tdsReceipt,
			wantCount: 0,
		},
	}

	type stateCase struct {
		name     string
		exact    bool
		openTest bool
		appStart bool
		recPause int // 1 = present pause (between test-1 and test-2), 2 = next pause (between test-2 and test-3)
	}
	states := []stateCase{
		{name: "app_start_1st_half", exact: true, openTest: false, appStart: true, recPause: 1},
		{name: "between_tests_present_pause_default", exact: false, openTest: false, recPause: 1},
		{name: "between_tests_next_pause_default", exact: false, openTest: false, recPause: 2},
		{name: "between_tests_next_pause_exact", exact: true, openTest: false, recPause: 2},
		{name: "open_test_default", exact: false, openTest: true, recPause: 1},
		{name: "open_test_exact", exact: true, openTest: true, recPause: 1},
	}

	for _, pc := range cases {
		t.Run(pc.name, func(t *testing.T) {
			for _, sc := range states {
				t.Run(sc.name, func(t *testing.T) {
					recBase := recDay.Add(15 * time.Second)
					if sc.recPause == 2 {
						recBase = recDay.Add(40 * time.Second)
					}
					bg := make([]*models.Mock, 64)
					bgNames := make([]string, len(bg))
					for i := range bg {
						nm := fmt.Sprintf("bg-w-%d", i)
						bg[i] = makeTDSGenericMock(
							nm, pc.mkReq(1600001), pc.resp,
							recBase.Add(time.Duration(i)*time.Millisecond),
							map[string]string{"type": "config", "connID": "1"},
							models.LifetimeSession,
						)
						bgNames[i] = nm
					}
					t1Own := makeTDSGenericMock("own-t1", []byte("READ own 1000001\n"), []byte("own-1000001\n"), recDay.Add(7*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
					t1Own.TestModeInfo.IsFiltered = true
					t2Own := makeTDSGenericMock("own-t2", []byte("READ own 1000002\n"), []byte("own-1000002\n"), recDay.Add(32*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
					t2Own.TestModeInfo.IsFiltered = true

					mm := proxy.NewMockManager(nil, nil, logger)
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
					mm.SeedRecordedWindows(windows)
					if sc.openTest {
						mm.SetMocksWithWindow([]*models.Mock{t2Own}, bg, windows[1].Start, windows[1].End)
						if sc.exact {
							mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
							mm.ServeExactTest("test-2", []*models.Mock{t2Own})
						}
					} else if sc.appStart {
						mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, liveDay.Add(time.Hour))
						mm.ServeExactPool(models.PoolKeyNone, bgNames)
					} else {
						mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, liveDay.Add(time.Hour))
						mm.ServeExactTest("test-1", []*models.Mock{t1Own})
						mm.ServeExactPool("after-test-1", bgNames)
					}

					const callers = 200
					var answered, errs atomic.Int32
					var wg sync.WaitGroup
					gate := make(chan struct{})
					for i := 0; i < callers; i++ {
						wg.Add(1)
						go func(id int) {
							defer wg.Done()
							<-gate
							ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{pc.mkReq(8900001 + id)}, mm)
							if err != nil {
								errs.Add(1)
								return
							}
							if ok {
								answered.Add(1)
							}
						}(i)
					}
					close(gate)
					wg.Wait()
					want := pc.wantCount
					if pc.name == "tds_unnamed_number_receipt_write_refused_after_start" && sc.appStart {
						want = callers
					}
					if errs.Load() != 0 || answered.Load() != want {
						t.Fatalf("%s/%s: answered=%d/200 errs=%d, want %d/0", pc.name, sc.name, answered.Load(), errs.Load(), want)
					}
				})
			}
		})
	}
}
