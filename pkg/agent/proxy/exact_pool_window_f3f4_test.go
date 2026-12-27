package proxy

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestExactPoolWindow_WayB_F3_F4_AndOpenTestHidden proves INBOX 12:14 #2 + #3:
//   - F3: bumping publishGen while caller #1 holds the equal-giant reservation
//     never lets 199 waiting callers decode the cohort side by side
//     (maxConcurrentDecoders == 1, totalDecoders == 1 after the stale leader
//     aborts and exactly one fresh-gen leader admits the cohort).
//   - F4: a key is NEVER present in both completeKeys and giantKeys across
//     admission, eviction, and concurrent re-admission.
//   - 12:14 #3: when the first calls for a 4,200+ equal cohort arrive INSIDE
//     an open test where pool entries are hidden by visibleInOpenTest, the key
//     is NEVER marked in giantKeys, so the first gap call after the test closes
//     admits the equal-giant group into resident memory cleanly.
func TestExactPoolWindow_WayB_F3_F4_AndOpenTestHidden(t *testing.T) {
	t.Cleanup(func() { SetWayBEqualGiantDisabledForTest(false) })
	t.Cleanup(models.RegisterRequestKeys(models.GRPC_EXPORT, func(m *models.Mock) []string {
		if m == nil || m.Spec.GRPCReq == nil {
			return nil
		}
		p := m.Spec.GRPCReq.Headers.PseudoHeaders[":path"]
		return []string{"@call:" + p + ":" + m.Spec.GRPCReq.Body.DecodedData, "@m:" + p}
	}))
	t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(models.GRPC_EXPORT))

	const nEqual = 4200
	const eqKey = `@call:/svc.Job/Status:1: "same"`
	const eqCompKey = string(models.GRPC_EXPORT) + "\x00" + eqKey

	base := time.Date(2026, 12, 27, 11, 0, 0, 0, time.UTC)
	t1Start := base.Add(1 * time.Minute)
	t1End := base.Add(2 * time.Minute)
	gapStart := base.Add(3 * time.Minute)

	buildFixture := func(t *testing.T) (*DiskMocks, *ExactPoolWindow, *MockManager, []string) {
		t.Helper()
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)

		poolNames := make([]string, 0, nEqual)
		for i := 0; i < nEqual; i++ {
			nm := fmt.Sprintf("f3f4-eq-%05d", i)
			poolNames = append(poolNames, nm)
			if err := disk.Add(makeWayBGrpcMock(nm, "/svc.Job/Status", `1: "same"`, gapStart.Add(time.Duration(i)*time.Millisecond))); err != nil {
				t.Fatal(err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		pw, err := NewExactPoolWindow(disk, 32<<20, poolNames, false, t1Start, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: t1Start, End: t1End}})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, gapStart.Add(time.Hour))
		return disk, pw, mm, poolNames
	}

	assertDisjoint := func(t *testing.T, pw *ExactPoolWindow, stage string) {
		t.Helper()
		pw.mu.Lock()
		defer pw.mu.Unlock()
		for ck := range pw.completeKeys {
			if _, alsoGiant := pw.giantKeys[ck]; alsoGiant {
				t.Fatalf("%s: F4 violation: key %q present in BOTH completeKeys and giantKeys", stage, ck)
			}
		}
	}

	t.Run("F3_publishGen_moves_mid_decode_single_decoder_only", func(t *testing.T) {
		_, pw, mm, poolNames := buildFixture(t)
		mm.ServeExactPool("gap-f3", poolNames)

		var hookFired atomic.Bool
		leaderEntered := make(chan struct{})
		releaseLeader := make(chan struct{})

		pw.mu.Lock()
		pw.beforeEqualGiantDecodeHook = func() {
			if hookFired.CompareAndSwap(false, true) {
				close(leaderEntered)
				<-releaseLeader
			}
		}
		pw.mu.Unlock()

		const callers = 200
		var wg sync.WaitGroup
		var errs atomic.Int64
		start := make(chan struct{})

		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := pw.EnsureCohortIn(mm, mm.activeReadView(), models.GRPC_EXPORT, eqKey); err != nil {
					errs.Add(1)
				}
			}()
		}
		close(start)

		// Wait until caller #1 has reserved equalGiantKey and entered the hook,
		// give the 199 waiters time to queue on inflightKeys/equalGiantResDone,
		// then bump publishGen mid-decode and release caller #1.
		<-leaderEntered
		time.Sleep(15 * time.Millisecond)
		pw.publishGen.Add(1)
		close(releaseLeader)

		wg.Wait()
		if errs.Load() != 0 {
			t.Fatalf("F3 concurrent burst had %d errors", errs.Load())
		}
		// One follow-up call guarantees admission settled after the mid-flight
		// publishGen bump (in case all 200 completed right as publishGen moved).
		if err := pw.EnsureCohortIn(mm, mm.activeReadView(), models.GRPC_EXPORT, eqKey); err != nil {
			t.Fatalf("post-bump EnsureCohortIn: %v", err)
		}

		maxConc := pw.equalGiantMaxConcurrentDecoders.Load()
		totalDec := pw.equalGiantDecodeCount.Load()
		if maxConc != 1 {
			t.Fatalf("F3 violation: maxConcurrentDecoders=%d, want 1", maxConc)
		}
		if totalDec != 1 {
			t.Fatalf("F3 violation: totalDecoders=%d, want 1", totalDec)
		}
		if got := pw.ResidentEqualGiantKey(); got != eqCompKey {
			t.Fatalf("F3: expected equalGiantKey=%q resident after recovery, got %q", eqCompKey, got)
		}
		pw.mu.Lock()
		resCount := len(pw.resident)
		pw.mu.Unlock()
		if resCount != nEqual {
			t.Fatalf("F3: resident=%d, want %d", resCount, nEqual)
		}
		assertDisjoint(t, pw, "after_F3")
		t.Logf("WAYB_F3_OK callers=%d maxConcurrentDecoders=%d totalDecoders=%d resident=%d", callers, maxConc, totalDec, resCount)
	})

	t.Run("F4_and_1214_3_open_test_hidden_never_marks_giant", func(t *testing.T) {
		_, pw, mm, poolNames := buildFixture(t)

		// 1. Open test with empty pool (100% hidden): 50 concurrent callers hit
		// EnsureCohortIn inside test-1 -> must NEVER mark giantKeys.
		mm.ServeExactTest("test-1", nil)
		var wg sync.WaitGroup
		for i := 0; i < 50; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = pw.EnsureCohortIn(mm, mm.activeReadView(), models.GRPC_EXPORT, eqKey)
			}()
		}
		wg.Wait()
		pw.mu.Lock()
		_, markedGiantEmpty := pw.giantKeys[eqCompKey]
		pw.mu.Unlock()
		if markedGiantEmpty {
			t.Fatalf("12:14 #3 violation: open test (empty pool) marked %q in giantKeys", eqCompKey)
		}

		// 2. Open test with partial worker visibility (only 1 of 4,200 visible,
		// 4,199 hidden by visibleInOpenTest): must STILL never mark giantKeys.
		mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames[:1], nil)
		mm.ServeExactTest("test-1", nil)
		if err := pw.EnsureCohortIn(mm, mm.activeReadView(), models.GRPC_EXPORT, eqKey); err != nil {
			t.Fatalf("open test partial EnsureCohortIn: %v", err)
		}
		pw.mu.Lock()
		_, markedGiantPartial := pw.giantKeys[eqCompKey]
		pw.mu.Unlock()
		if markedGiantPartial {
			t.Fatalf("12:14 #3 violation: open test (partial pool) marked %q in giantKeys", eqCompKey)
		}

		// 3. Test closes -> Gap 1 opens: first gap call MUST admit all 4,200
		// into Way B resident memory with decoders == 1 and completeKeys/giantKeys disjoint.
		mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
		mm.ServeExactPool("gap-1", poolNames)
		if err := pw.EnsureCohortIn(mm, mm.activeReadView(), models.GRPC_EXPORT, eqKey); err != nil {
			t.Fatalf("gap-1 EnsureCohortIn: %v", err)
		}
		if got := pw.ResidentEqualGiantKey(); got != eqCompKey {
			t.Fatalf("after open-test -> gap-1: ResidentEqualGiantKey=%q, want %q", got, eqCompKey)
		}
		pw.mu.Lock()
		resCount := len(pw.resident)
		_, inComplete := pw.completeKeys[eqCompKey]
		_, inGiant := pw.giantKeys[eqCompKey]
		pw.mu.Unlock()
		if resCount != nEqual || !inComplete || inGiant {
			t.Fatalf("F4/12:14 #3 post-gap state invalid: resident=%d inComplete=%v inGiant=%v", resCount, inComplete, inGiant)
		}
		assertDisjoint(t, pw, "after_open_test_to_gap")
		t.Logf("WAYB_F4_OPEN_TEST_OK resident=%d decoders=%d inComplete=%v inGiant=%v",
			resCount, pw.equalGiantDecodeCount.Load(), inComplete, inGiant)
	})
}
