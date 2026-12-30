package generic_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestGenericMismatchReportCache_SingleFlight_MultiShape_Invalidation_AndRace(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	paramDecl := "@p1 bigint"
	stmtA := "SELECT id, name FROM dbo.alpha_items WHERE id = @p1"
	stmtB := "SELECT id, total, note FROM dbo.beta_orders WHERE id = @p1"
	batchSQL := "SELECT id, code FROM dbo.batch_lookup WHERE id = 12345"
	batchSQL2 := "SELECT id, code FROM dbo.batch_lookup WHERE id = 99999"

	var pool []*models.Mock
	var poolNames []string
	for i := 0; i < 40; i++ {
		mA := makeTDSGenericMock(
			fmt.Sprintf("alpha-%02d", i),
			buildTDSPauseRPCBigInt(stmtA, paramDecl, "@p1", int64(100+i)),
			buildTDSTabularResp(51, 1, "a"),
			base.Add(10*time.Second+time.Duration(i)*time.Millisecond),
			nil,
			models.LifetimeSession,
		)
		mB := makeTDSGenericMock(
			fmt.Sprintf("beta-%02d", i),
			buildTDSPauseRPCBigInt(stmtB, paramDecl, "@p1", int64(200+i)),
			buildTDSTabularResp(52, 1, "b"),
			base.Add(11*time.Second+time.Duration(i)*time.Millisecond),
			nil,
			models.LifetimeSession,
		)
		pool = append(pool, mA, mB)
		poolNames = append(poolNames, mA.Name, mB.Name)
	}
	mBatch := makeTDSGenericMock(
		"batch-00",
		buildTDSSQLBatch("SELECT id, code FROM dbo.batch_lookup WHERE id = 42"),
		buildTDSTabularResp(56, 1, "batch"),
		base.Add(12*time.Second),
		nil,
		models.LifetimeSession,
	)
	pool = append(pool, mBatch)
	poolNames = append(poolNames, mBatch.Name)

	t1Own := makeTDSGenericMock(
		"t1-own",
		buildTDSSQLBatch("SELECT 1"),
		buildTDSTabularResp(53, 1, "1"),
		base.Add(2*time.Second),
		nil,
		models.LifetimePerTest,
	)
	t2Own := makeTDSGenericMock(
		"t2-own",
		buildTDSSQLBatch("SELECT 2"),
		buildTDSTabularResp(54, 1, "2"),
		base.Add(20*time.Second),
		nil,
		models.LifetimePerTest,
	)

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.StageExactBackground(models.RecordedWithS12Routing)
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: base.Add(1 * time.Second), End: base.Add(5 * time.Second)},
		{TestCase: "test-2", Start: base.Add(19 * time.Second), End: base.Add(25 * time.Second)},
	})
	mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, pool, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, poolNames)
	mm.ServeExactPool(models.PoolKeyNone, poolNames)
	mm.ServeExactTest("test-2", []*models.Mock{t2Own})

	// 1. 200 concurrent callers of Shape A (TDS 0x03 RPC) build ONCE (1 scan,
	//    199 cache hits) and return closest mock from alpha-*.
	scansBefore := generic.GenericMismatchReportScanCountForTest()
	hitsBefore := generic.GenericMismatchReportCacheHitCountForTest()
	const nCallers = 200
	reportsA := make([]*models.MockMismatchReport, nCallers)
	startCh := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < nCallers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			req := [][]byte{buildTDSPauseRPCBigInt(stmtA, paramDecl, "@p1", int64(900000+idx))}
			reportsA[idx] = generic.BuildGenericMismatchReportForTest(context.Background(), req, mm, nil)
		}(i)
	}
	close(startCh)
	wg.Wait()

	scansA := generic.GenericMismatchReportScanCountForTest() - scansBefore
	hitsA := generic.GenericMismatchReportCacheHitCountForTest() - hitsBefore
	if scansA != 1 {
		t.Fatalf("200 concurrent Shape A misses performed %d scans, want 1", scansA)
	}
	if hitsA != nCallers-1 {
		t.Fatalf("200 concurrent Shape A misses had %d cache hits, want %d", hitsA, nCallers-1)
	}
	for i, r := range reportsA {
		if r == nil || !strings.HasPrefix(r.ClosestMock, "alpha-") {
			t.Fatalf("Shape A caller %d: ClosestMock=%v, want alpha-*", i, r)
		}
	}

	// 2. Shape B (different TDS 0x03 RPC) scans ONCE more and returns beta-*.
	reqB := [][]byte{buildTDSPauseRPCBigInt(stmtB, paramDecl, "@p1", 999999)}
	rB := generic.BuildGenericMismatchReportForTest(context.Background(), reqB, mm, nil)
	if rB == nil || !strings.HasPrefix(rB.ClosestMock, "beta-") {
		t.Fatalf("Shape B ClosestMock=%v, want beta-*", rB)
	}
	if got := generic.GenericMismatchReportScanCountForTest() - scansBefore; got != 2 {
		t.Fatalf("after Shape A + Shape B, scans=%d, want 2", got)
	}

	// 3. TDS 0x01 SQLBatch SELECT shares shape across literal IDs (1 scan + 1 hit).
	rBatch1 := generic.BuildGenericMismatchReportForTest(context.Background(), [][]byte{buildTDSSQLBatch(batchSQL)}, mm, nil)
	rBatch2 := generic.BuildGenericMismatchReportForTest(context.Background(), [][]byte{buildTDSSQLBatch(batchSQL2)}, mm, nil)
	if rBatch1 == nil || rBatch1.ClosestMock != "batch-00" || rBatch2 == nil || rBatch2.ClosestMock != "batch-00" {
		t.Fatalf("TDS 0x01 SQLBatch reports=%+v / %+v, want batch-00", rBatch1, rBatch2)
	}
	if got := generic.GenericMismatchReportScanCountForTest() - scansBefore; got != 3 {
		t.Fatalf("TDS 0x01 SQLBatch should scan once for both literals, scans=%d, want 3", got)
	}

	// 4. Unshaped opaque binary requests never collide or cache across payloads.
	opaque1 := [][]byte{{0xde, 0xad, 0xbe, 0xef, 0x01, 0x02, 0x03, 0x04, 0x05}}
	opaque2 := [][]byte{{0xca, 0xfe, 0xba, 0xbe, 0x09, 0x08, 0x07, 0x06, 0x05}}
	if k := generic.GenericMismatchShapeKeyForTest(opaque1); k != "" {
		t.Fatalf("unshaped opaque binary got shape key %q, want empty", k)
	}
	scansOpaqueBefore := generic.GenericMismatchReportScanCountForTest()
	_ = generic.BuildGenericMismatchReportForTest(context.Background(), opaque1, mm, nil)
	_ = generic.BuildGenericMismatchReportForTest(context.Background(), opaque2, mm, nil)
	if got := generic.GenericMismatchReportScanCountForTest() - scansOpaqueBefore; got != 2 {
		t.Fatalf("unshaped opaque requests performed %d scans, want 2", got)
	}

	// 5. Different answered list invalidates cleanly (different cache key).
	ansExtra := makeTDSGenericMock(
		"ans-exact-a",
		buildTDSPauseRPCBigInt(stmtA, paramDecl, "@p1", 900000),
		buildTDSTabularResp(55, 1, "ans"),
		base.Add(21*time.Second),
		nil,
		models.LifetimePerTest,
	)
	reqA0 := [][]byte{buildTDSPauseRPCBigInt(stmtA, paramDecl, "@p1", 900000)}
	rAns := generic.BuildGenericMismatchReportForTest(context.Background(), reqA0, mm, []*models.Mock{ansExtra})
	if rAns == nil || rAns.ClosestMock != "ans-exact-a" {
		t.Fatalf("with answered mock matching live call, ClosestMock=%q, want ans-exact-a", rAns.ClosestMock)
	}

	// 6. Cancelled caller ctx never poisons the cache for subsequent callers.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	stmtC := "SELECT id FROM dbo.gamma_audit WHERE id = @p1"
	reqC := [][]byte{buildTDSPauseRPCBigInt(stmtC, paramDecl, "@p1", 777777)}
	_ = generic.BuildGenericMismatchReportForTest(canceledCtx, reqC, mm, nil)
	rC := generic.BuildGenericMismatchReportForTest(context.Background(), reqC, mm, nil)
	if rC == nil || rC.MatchPhase != models.MatchPhaseExhausted || rC.ClosestMock == "" {
		t.Fatalf("post-cancel Shape C must build cleanly, got %+v", rC)
	}

	// 7. Moving to a new pause / restaging clears retained cache entries.
	mm.ServeExactPoolWithTrailing("gap-2", poolNames, nil, nil)
	scansGapBefore := generic.GenericMismatchReportScanCountForTest()
	rGap := generic.BuildGenericMismatchReportForTest(context.Background(), reqA0, mm, nil)
	if rGap == nil || !strings.HasPrefix(rGap.ClosestMock, "alpha-") {
		t.Fatalf("gap-2 Shape A ClosestMock=%v, want alpha-*", rGap)
	}
	if generic.GenericMismatchReportScanCountForTest()-scansGapBefore != 1 {
		t.Fatalf("moving from open test to gap-2 must build fresh for the new pause/view")
	}

	// Restage new set -> WhenRestaged drops all retained entries and pool slice.
	mm.SetMocksWithWindow(nil, pool[:2], models.BaseTime, base.Add(time.Hour))
	entriesAfter, poolAfter := generic.GenericMismatchCacheRetainedForTest(mm)
	if entriesAfter != 0 || poolAfter != 0 {
		t.Fatalf("WhenRestaged must clear cache: entries=%d poolLen=%d, want 0, 0", entriesAfter, poolAfter)
	}
}

func TestGenericMismatchReportCache_NonExactConsumeInvalidatesStageGen(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	paramDecl := "@p1 bigint"
	stmt := "SELECT id, name FROM dbo.m0_items WHERE id = @p1"

	m1 := makeTDSGenericMock(
		"m0-alpha-1",
		buildTDSPauseRPCBigInt(stmt, paramDecl, "@p1", 101),
		buildTDSTabularResp(61, 1, "1"),
		base.Add(1*time.Second),
		nil,
		models.LifetimeSession,
	)
	m2 := makeTDSGenericMock(
		"m0-alpha-2",
		buildTDSPauseRPCBigInt(stmt, paramDecl, "@p1", 202),
		buildTDSTabularResp(62, 1, "2"),
		base.Add(2*time.Second),
		nil,
		models.LifetimeSession,
	)

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(false)
	mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2}, models.BaseTime, base.Add(time.Hour))

	req := [][]byte{buildTDSPauseRPCBigInt(stmt, paramDecl, "@p1", 9999)}

	scansBefore := generic.GenericMismatchReportScanCountForTest()
	r1 := generic.BuildGenericMismatchReportForTest(context.Background(), req, mm, nil)
	r2 := generic.BuildGenericMismatchReportForTest(context.Background(), req, mm, nil)
	if r1 == nil || r2 == nil || r1.ClosestMock == "" || r1.ClosestMock != r2.ClosestMock {
		t.Fatalf("M0 cached mismatch mismatch: r1=%+v r2=%+v", r1, r2)
	}
	if got := generic.GenericMismatchReportScanCountForTest() - scansBefore; got != 1 {
		t.Fatalf("M0 identical shape without consumes should scan once, got %d", got)
	}

	// Consuming a mock in M0 advances StagingGeneration -> next miss rescans.
	if !mm.DeleteUnFilteredMock(*m1) {
		t.Fatalf("DeleteUnFilteredMock(%s) returned false", m1.Name)
	}
	r3 := generic.BuildGenericMismatchReportForTest(context.Background(), req, mm, nil)
	if r3 == nil || r3.ClosestMock != m2.Name || r3.CandidateCount != 1 {
		t.Fatalf("after M0 delete of %s, got ClosestMock=%q CandidateCount=%d, want %q / 1",
			m1.Name, r3.ClosestMock, r3.CandidateCount, m2.Name)
	}
	if got := generic.GenericMismatchReportScanCountForTest() - scansBefore; got != 2 {
		t.Fatalf("after M0 delete, scans=%d, want 2", got)
	}
}
