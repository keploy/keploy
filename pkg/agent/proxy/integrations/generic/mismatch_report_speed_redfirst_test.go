package generic_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestGenericMismatchReport_SQLServer200Concurrent6000_Speed reproduces the
// PN465 SQL Server cause (b) bottleneck: 200 concurrent callers sending 200
// distinct never-recorded SQL Server TDS RPC reads against 6,000 distinct
// recorded TDS reads while a test is open (and between tests). Uses only
// BuildGenericMismatchReportForTest (calling existing buildGenericMismatchReport)
// so it compiles cleanly on unmodified base 17bb2ebca5 for red-first proof.
func TestGenericMismatchReport_SQLServer200Concurrent6000_Speed(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 6000-recording mismatch burst benchmark in short mode")
	}
	const (
		totalRecs = 6000
		callers   = 200
	)
	stmt := "SELECT id, name, payload FROM dbo.items WHERE id = @p1"
	paramDecl := "@p1 bigint"
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	pool := make([]*models.Mock, 0, totalRecs)
	poolNames := make([]string, 0, totalRecs)
	for i := 0; i < totalRecs; i++ {
		reqBytes := buildTDSPauseRPCBigInt(stmt, paramDecl, "@p1", int64(10000+i))
		respBytes := buildTDSTabularResp(51, 1, fmt.Sprintf("row-%d", i))
		m := makeTDSGenericMock(
			fmt.Sprintf("mssql-read-%05d", i),
			reqBytes,
			respBytes,
			base.Add(10*time.Second+time.Duration(i)*time.Millisecond),
			nil,
			models.LifetimeSession,
		)
		pool = append(pool, m)
		poolNames = append(poolNames, m.Name)
	}
	tOwn := makeTDSGenericMock(
		"t2-own",
		buildTDSPauseRPCBigInt("SELECT id FROM dbo.orders WHERE id = @p1", paramDecl, "@p1", 1),
		buildTDSTabularResp(52, 1, "own"),
		base.Add(20*time.Second),
		nil,
		models.LifetimePerTest,
	)

	liveReqs := make([][][]byte, callers)
	for i := 0; i < callers; i++ {
		liveReqs[i] = [][]byte{buildTDSPauseRPCBigInt(stmt, paramDecl, "@p1", int64(8900000+i))}
	}

	for _, tc := range []struct {
		name     string
		openTest bool
	}{
		{name: "open_test_6000_200c", openTest: true},
		{name: "gap_6000_200c", openTest: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.StageExactBackground(models.RecordedWithS12Routing)
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "test-1", Start: base.Add(1 * time.Second), End: base.Add(5 * time.Second)},
				{TestCase: "test-2", Start: base.Add(19 * time.Second), End: base.Add(25 * time.Second)},
			})
			mm.SetMocksWithWindow([]*models.Mock{tOwn}, pool, models.BaseTime, base.Add(time.Hour))
			mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, poolNames)
			mm.ServeExactPool(models.PoolKeyNone, poolNames)
			if tc.openTest {
				mm.ServeExactTest("test-2", []*models.Mock{tOwn})
			} else {
				mm.ServeExactTest("test-1", nil)
				mm.ServeExactPoolWithTrailing("gap-1", poolNames, nil, nil)
			}

			reports := make([]*models.MockMismatchReport, callers)
			startCh := make(chan struct{})
			var wg sync.WaitGroup
			for i := 0; i < callers; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-startCh
					reports[idx] = generic.BuildGenericMismatchReportForTest(context.Background(), liveReqs[idx], mm, nil)
				}(i)
			}

			start := time.Now()
			close(startCh)
			wg.Wait()
			elapsed := time.Since(start)
			t.Logf("MSSQL_MISMATCH_200C_6000 %s: wall=%v per_caller=%v", tc.name, elapsed, elapsed/callers)

			for i, r := range reports {
				if r == nil {
					t.Fatalf("caller %d: nil report", i)
				}
				if r.MatchPhase != models.MatchPhaseExhausted {
					t.Fatalf("caller %d: phase=%q, want %q", i, r.MatchPhase, models.MatchPhaseExhausted)
				}
				if r.ClosestMock == "" {
					t.Fatalf("caller %d: empty ClosestMock", i)
				}
				if r.CandidateCount < totalRecs {
					t.Fatalf("caller %d: CandidateCount=%d, want >= %d", i, r.CandidateCount, totalRecs)
				}
			}
			// Under -race on 6,000 distinct recordings, a single cached scan +
			// 199 single-flight hits finishes in ~57-61ms non-race and ~400-500ms
			// under -race (uncached 200x full scans take >11s non-race).
			const wallBar = 2 * time.Second
			if elapsed > wallBar {
				t.Fatalf("%s took %v for 200 concurrent callers over 6000 distinct recordings (bar <= %v)", tc.name, elapsed, wallBar)
			}
		})
	}
}
