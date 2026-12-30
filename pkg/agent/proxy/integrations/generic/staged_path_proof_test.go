package generic_test

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestQ17_StagedPathCounterAndSeededRandomParity proves with hard counters that
// real default-mode tests enter the staged snapshot path (StagedSnapHits > 0,
// slowPathMockManager == 0), that 2,000 default-mode writes build and use the
// staged own-leaf index (StagedOwnLeafBuilds > 0), and that staged vs slow
// paths match identically on response bytes, refusals, and used marks across a
// seeded random call sequence.
func TestQ17_StagedPathCounterAndSeededRandomParity(t *testing.T) {
	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Second)
	t1Start := base.Add(-20 * time.Second)
	t1End := base.Add(-15 * time.Second)
	t2Start := base.Add(-5 * time.Second)
	t2End := base.Add(5 * time.Second)
	windows := []models.TestWindow{
		{Start: t1Start, End: t1End},
		{Start: t2Start, End: t2End},
	}

	t.Run("FA3_staged_leaf_index_built_counter", func(t *testing.T) {
		recAt := t1Start.Add(time.Second)
		recTS := recAt.Format(time.RFC3339)
		liveTS := base.Format(time.RFC3339)
		const total = 2000
		mocks := make([]*models.Mock, total)
		for i := 0; i < total; i++ {
			sql := fmt.Sprintf("INSERT INTO orders_leaf_%04d(sku, created_at) VALUES ('sku-%04d', '%s')", i, i, recTS)
			mocks[i] = mkTDSWriteMock(fmt.Sprintf("lf-%04d", i), sql, fmt.Sprintf("r-%04d", i), recAt)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return base, true })
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, models.BaseTime)
		mm.SetMocksWithWindow(nil, mocks, t1Start, t1End)

		generic.ResetStagedSnapCountersForTest()
		start := time.Now()
		for i := 0; i < 40; i++ {
			idx := (i * 37) % total
			live := buildTDSBatchBytes(fmt.Sprintf("INSERT INTO orders_leaf_%04d(sku, created_at) VALUES ('sku-%04d', '%s')", idx, idx, liveTS))
			ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm)
			if err != nil || !ok {
				t.Fatalf("leaf write %d failed: ok=%v err=%v", i, ok, err)
			}
		}
		elapsed := time.Since(start)
		hits := generic.StagedSnapHitsForTest()
		leafBuilds := generic.StagedOwnLeafBuildsForTest()
		t.Logf("FA3 staged proof: hits=%d leafBuilds=%d elapsed=%v (%v/call)", hits, leafBuilds, elapsed, elapsed/40)
		if hits < 40 {
			t.Fatalf("expected >=40 staged snapshot hits, got %d", hits)
		}
		if leafBuilds < 1 {
			t.Fatalf("expected >=1 staged own-leaf index build, got %d", leafBuilds)
		}
	})

	for _, mapped := range []bool{false, true} {
		subName := "seeded_random_staged_vs_slow_parity"
		if mapped {
			subName = "seeded_random_staged_vs_slow_parity_mapped_pool"
		}
		t.Run(subName, func(t *testing.T) {
			buildStore := func() (*proxy.MockManager, []*models.Mock) {
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return base, true })
				mm.SeedRecordedWindows(windows)
				all := []*models.Mock{
					mkTDSWriteMock("rnd-in-t1-a", fmt.Sprintf("INSERT INTO audit_rnd(note, ts) VALUES ('order-a', '%s')", t1End.Add(-10*time.Millisecond).Format(time.RFC3339)), "in-t1-a", t1End.Add(-10*time.Millisecond)),
					mkTDSWriteMock("rnd-in-t1-b", fmt.Sprintf("INSERT INTO audit_rnd(note, ts) VALUES ('order-b', '%s')", t1End.Add(-5*time.Millisecond).Format(time.RFC3339)), "in-t1-b", t1End.Add(-5*time.Millisecond)),
					mkTDSWriteMock("rnd-gap-1", fmt.Sprintf("INSERT INTO audit_rnd(note, ts) VALUES ('bg-sync', '%s')", t1End.Add(time.Second).Format(time.RFC3339)), "gap-1", t1End.Add(time.Second)),
					mkTDSWriteMock("rnd-gap-2", fmt.Sprintf("INSERT INTO audit_rnd(note, ts) VALUES ('bg-clean', '%s')", t1End.Add(2*time.Second).Format(time.RFC3339)), "gap-2", t1End.Add(2*time.Second)),
					mkTDSWriteMock("rnd-in-t2", fmt.Sprintf("INSERT INTO audit_rnd(note, ts) VALUES ('bg-sync', '%s')", t2Start.Add(time.Second).Format(time.RFC3339)), "in-t2", t2Start.Add(time.Second)),
				}
				if mapped {
					loginReq := []byte{0x12, 0x01, 0x00, 0x10, 0x00, 0x00, 0x01, 0x00, 'P', 'R', 'E', 'L', 'O', 'G', 'I', 'N'}
					loginResp := []byte{0x04, 0x01, 0x00, 0x0c, 0x00, 0x00, 0x01, 0x00, 'O', 'K', 'P', 'R'}
					loginMock := mkFinalReviewBinMock("rnd-tds-login", loginReq, loginResp, t1Start.Add(-8*time.Second), models.LifetimeSession)
					loginMock.Spec.Metadata["type"] = "config"
					all = pkg.FilterConfigMocksMapping(ctx, zap.NewNop(), append([]*models.Mock{loginMock}, all...), []string{"rnd-tds-login"})
				}
				mm.SetMocksWithWindow(nil, all, models.BaseTime, models.BaseTime)
				mm.SetMocksWithWindow(nil, all, t1Start, t1End)
				mm.CloseActiveTestWindow()
				return mm, all
			}

			mmStaged, mocksStaged := buildStore()
			t.Cleanup(mmStaged.Close)
			mmSlow, mocksSlow := buildStore()
			t.Cleanup(mmSlow.Close)
			slowDB := &slowPathMockManager{MockManager: mmSlow}

			notes := []string{"order-a", "order-b", "bg-sync", "bg-clean", "bg-extra"}
			fixedGap1 := buildTDSBatchBytes(fmt.Sprintf("INSERT INTO audit_rnd(note, ts) VALUES ('bg-sync', '%s')", t1End.Add(time.Second).Format(time.RFC3339)))
			fixedGap2 := buildTDSBatchBytes(fmt.Sprintf("INSERT INTO audit_rnd(note, ts) VALUES ('bg-clean', '%s')", t1End.Add(2*time.Second).Format(time.RFC3339)))
			rng := rand.New(rand.NewSource(20261227))
			var stagedHitsTotal int64
			for step := 0; step < 36; step++ {
				var label string
				var live []byte
				switch step % 6 {
				case 0:
					label = "literal-eq-gap-1"
					live = fixedGap1
				case 3:
					label = "literal-eq-gap-2"
					live = fixedGap2
				default:
					note := notes[rng.Intn(len(notes))]
					label = note
					live = buildTDSBatchBytes(fmt.Sprintf("INSERT INTO audit_rnd(note, ts) VALUES ('%s', '%s')", note, base.Add(time.Duration(step)*time.Second).Format(time.RFC3339)))
				}

				generic.ResetStagedSnapCountersForTest()
				okS, respS, errS := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mmStaged)
				stagedHitsTotal += generic.StagedSnapHitsForTest()

				generic.ResetStagedSnapCountersForTest()
				okL, respL, errL := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, slowDB)
				if slowHits := generic.StagedSnapHitsForTest(); slowHits != 0 {
					t.Fatalf("step %d: slowPathMockManager MUST have 0 staged hits, got %d", step, slowHits)
				}
				if errS != nil || errL != nil {
					t.Fatalf("step %d err mismatch: staged=%v slow=%v", step, errS, errL)
				}
				bS, bL := decodePayloadBytes(t, respS), decodePayloadBytes(t, respL)
				if okS != okL || !bytes.Equal(bS, bL) {
					t.Fatalf("step %d (%s) parity mismatch: staged=(ok=%v resp=%q) slow=(ok=%v resp=%q)", step, label, okS, string(bS), okL, string(bL))
				}
				for i := range mocksStaged {
					uS := integrations.IsRecordingUsed(mmStaged, mocksStaged[i])
					uL := integrations.IsRecordingUsed(mmSlow, mocksSlow[i])
					if uS != uL {
						t.Fatalf("step %d mock %s used mismatch: staged=%v slow=%v", step, mocksStaged[i].Name, uS, uL)
					}
				}
			}
			if stagedHitsTotal < 36 {
				t.Fatalf("expected >=36 staged hits across 36 random+equal steps, got %d", stagedHitsTotal)
			}
		})
	}

	t.Run("default_mode_AAB_isolation_and_concurrent_partition_race", func(t *testing.T) {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return base, true })
		mm.SeedRecordedWindows(windows)

		stmt := "INSERT INTO v_more_aab(payload) OUTPUT INSERTED.n VALUES (@p1)"
		mkAAB := func(name, worker string, amt string, rowID int, ts time.Time) *models.Mock {
			payload := fmt.Sprintf(`{"worker":"%s","amt":%s}`, worker, amt)
			req := buildTDSPauseRPC(stmt, fmt.Sprintf("@p1 nvarchar(%d)", len(payload)), []string{"@p1"}, []string{payload})
			m := mkFinalReviewBinMock(name, req, buildChgvalTDSResp(rowID), ts, models.LifetimePerTest)
			m.Spec.Metadata["type"] = "config"
			return m
		}
		mA := mkAAB("aab-a1", "worker-A", "12.5", 101, t1End.Add(1*time.Second))
		mB := mkAAB("aab-b1", "worker-B", "12.5", 201, t1End.Add(2*time.Second))
		all := []*models.Mock{mA, mB}
		mm.SetMocksWithWindow(nil, all, models.BaseTime, models.BaseTime)
		mm.SetMocksWithWindow(nil, all, t1Start, t1End)
		mm.CloseActiveTestWindow()

		liveA := buildTDSPauseRPC(stmt, `@p1 nvarchar(32)`, []string{"@p1"}, []string{`{"worker":"worker-A","amt":13.7}`})
		liveB := buildTDSPauseRPC(stmt, `@p1 nvarchar(32)`, []string{"@p1"}, []string{`{"worker":"worker-B","amt":13.7}`})

		// Concurrent callers hitting nonExactOutsidePartition under -race.
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				req := liveA
				if id%2 == 1 {
					req = liveB
				}
				_, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{req}, mm)
				if err != nil {
					errs <- err
				}
			}(g)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("concurrent default-mode write err: %v", err)
		}
		// Sequential A, A, B verification on fresh store: A gets A, second A is
		// refused (never stealing B), and B gets B.
		mm2 := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm2.Close)
		mm2.SetExactMatching(true)
		mm2.SetAppClock(func(time.Time) (time.Time, bool) { return base, true })
		mm2.SeedRecordedWindows(windows)
		mA2 := mkAAB("aab2-a1", "worker-A", "12.5", 101, t1End.Add(1*time.Second))
		mB2 := mkAAB("aab2-b1", "worker-B", "12.5", 201, t1End.Add(2*time.Second))
		all2 := []*models.Mock{mA2, mB2}
		mm2.SetMocksWithWindow(nil, all2, models.BaseTime, models.BaseTime)
		mm2.SetMocksWithWindow(nil, all2, t1Start, t1End)
		mm2.CloseActiveTestWindow()

		okA1, respA1, errA1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveA}, mm2)
		if errA1 != nil || !okA1 || !bytes.Equal(decodePayloadBytes(t, respA1), buildChgvalTDSResp(101)) {
			t.Fatalf("A#1 want 101, got ok=%v err=%v resp=%q", okA1, errA1, string(decodePayloadBytes(t, respA1)))
		}
		okA2, respA2, errA2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveA}, mm2)
		if errA2 == nil && okA2 {
			t.Fatalf("A#2 MUST be refused (never stealing B), got resp=%q", string(decodePayloadBytes(t, respA2)))
		}
		okB1, respB1, errB1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveB}, mm2)
		if errB1 != nil || !okB1 || !bytes.Equal(decodePayloadBytes(t, respB1), buildChgvalTDSResp(201)) {
			t.Fatalf("B#1 MUST still get its own 201, got ok=%v err=%v resp=%q", okB1, errB1, string(decodePayloadBytes(t, respB1)))
		}
	})
}
