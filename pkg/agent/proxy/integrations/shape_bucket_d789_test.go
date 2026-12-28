package integrations

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func buildTestDateIndex(t *testing.T, mocks []*models.Mock, slotsFn func(m *models.Mock) ShapeBucketExtracted, isWrite bool) *ShapeBucketIndex {
	t.Helper()
	db := newShapeBucketTestDB(mocks)
	cfg := ShapeBucketConfig{
		Kind:    models.HTTP,
		Shape:   "d789-test-" + t.Name(),
		IsWrite: isWrite,
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range mocks {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: slotsFn,
	}
	idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
	if err != nil || idx == nil || !idx.Complete {
		t.Fatalf("build index: err=%v idx=%v", err, idx)
	}
	return idx
}

func TestShapeBucketD7_RepeatableReadConcurrentBest(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	const n = 40
	mocks := make([]*models.Mock, n)
	days := make([]string, n)
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("sel-%02d", i)
		mocks[i] = &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{ReqTimestampMock: recAt},
		}
		if i == 0 {
			// Today at recording time (2026-12-27 -> matches live 2026-12-28).
			days[i] = "2026-12-27"
		} else {
			days[i] = "2026-12-10"
		}
	}
	dayByName := make(map[string]string, n)
	for i, m := range mocks {
		dayByName[m.Name] = days[i]
	}

	idx := buildTestDateIndex(t, mocks, func(m *models.Mock) ShapeBucketExtracted {
		return ShapeBucketExtracted{
			Slots: []ShapeBucketSlot{
				{FieldName: "day", Value: dayByName[m.Name], Class: ShapeBucketSlotDate},
			},
			AnswerHasData: true,
		}
	}, false)

	liveSlots := []ShapeBucketSlot{{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate}}
	opts := ShapeBucketQueryOpts{Now: now, AppZone: time.UTC}
	q := idx.Query(liveSlots, opts)
	if !q.GiantBucket {
		t.Fatalf("expected GiantBucket=true, got %+v", q)
	}

	t.Run("repeatable_mode_no_exclusivity_all_get_pos0", func(t *testing.T) {
		const callers = 20
		var inPos0 atomic.Int32
		var maxConcurrentPos0 atomic.Int32
		var wg sync.WaitGroup
		gate := make(chan struct{})
		for c := 0; c < callers; c++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-gate
				won, ri, err := idx.ClaimNextOrderedRepeatable(ctx, q.BucketSig, liveSlots, opts, nil,
					func(recIdx uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
						if recIdx == 0 {
							cur := inPos0.Add(1)
							for {
								prev := maxConcurrentPos0.Load()
								if cur <= prev || maxConcurrentPos0.CompareAndSwap(prev, cur) {
									break
								}
							}
							time.Sleep(15 * time.Millisecond)
							inPos0.Add(-1)
						}
						return ShapeBucketClaimWonKeepUnspent, nil
					})
				if err != nil || !won || ri != 0 {
					t.Errorf("caller %d: want won=true ri=0, got won=%v ri=%d err=%v", id, won, ri, err)
				}
			}(c)
		}
		close(gate)
		wg.Wait()
		if idx.countSpentInIndex() != 0 {
			t.Fatalf("repeatable read must take no spent mark, got spent=%d", idx.countSpentInIndex())
		}
		if maxConcurrentPos0.Load() < 2 {
			t.Fatalf("expected concurrent repeatable reads on pos 0 without exclusivity, maxConcurrent=%d", maxConcurrentPos0.Load())
		}
	})

	t.Run("default_claim_waits_for_better_rank_tier_before_falling_to_worse_tier", func(t *testing.T) {
		// Even without RepeatableRead=true, caller 2 must wait while caller 1
		// examines pos 0 (date rank 0) rather than skipping to pos 1 (date rank 2).
		started := make(chan struct{})
		release := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			won, ri, err := idx.ClaimNextOrdered(ctx, q.BucketSig, liveSlots, opts, nil,
				func(recIdx uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					if recIdx == 0 {
						close(started)
						<-release
					}
					return ShapeBucketClaimWonKeepUnspent, nil
				})
			if err != nil || !won || ri != 0 {
				t.Errorf("caller 1: want won=true ri=0, got won=%v ri=%d err=%v", won, ri, err)
			}
		}()
		<-started
		go func() {
			defer wg.Done()
			won, ri, err := idx.ClaimNextOrdered(ctx, q.BucketSig, liveSlots, opts, nil,
				func(recIdx uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					return ShapeBucketClaimWonKeepUnspent, nil
				})
			if err != nil || !won || ri != 0 {
				t.Errorf("caller 2: want won=true ri=0 after waiting, got won=%v ri=%d err=%v", won, ri, err)
			}
		}()
		time.Sleep(15 * time.Millisecond)
		close(release)
		wg.Wait()
	})
}

func TestShapeBucketD7_WaitAndRecheckInFlight200Callers(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	const n = 200
	mocks := make([]*models.Mock, n)
	for i := 0; i < n; i++ {
		mocks[i] = &models.Mock{
			Name: fmt.Sprintf("ord-%03d", i),
			Kind: models.HTTP,
		}
	}
	idx := buildTestDateIndex(t, mocks, func(m *models.Mock) ShapeBucketExtracted {
		return ShapeBucketExtracted{
			Slots: []ShapeBucketSlot{
				{FieldName: "order_no", Value: m.Name, Class: ShapeBucketSlotUnsafe},
			},
			AnswerHasData: true,
		}
	}, true)

	liveSlots := []ShapeBucketSlot{{FieldName: "order_no", Value: "live", Class: ShapeBucketSlotUnsafe}}
	q := idx.Query(liveSlots, ShapeBucketQueryOpts{})
	if !q.GiantBucket {
		t.Fatalf("expected GiantBucket=true, got %+v", q)
	}

	var mu sync.Mutex
	claimed := make(map[string]int, n)
	gate := make(chan struct{})
	var wg sync.WaitGroup
	for c := 0; c < n; c++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			wantName := fmt.Sprintf("ord-%03d", id)
			<-gate
			res, err := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, liveSlots, ShapeBucketQueryOpts{}, ShapeBucketClaimOpts{}, nil,
				func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					if name != wantName {
						return ShapeBucketClaimSkipCaller, nil
					}
					mu.Lock()
					defer mu.Unlock()
					if _, dup := claimed[name]; dup {
						return ShapeBucketClaimAlreadySpent, nil
					}
					claimed[name] = id
					return ShapeBucketClaimWon, nil
				})
			if err != nil || !res.Won || res.Outcome != ShapeBucketClaimOutcomeWon || idx.RecName(res.RecIdx) != wantName {
				t.Errorf("caller %d: want %s, got res=%+v name=%s err=%v", id, wantName, res, idx.RecName(res.RecIdx), err)
			}
		}(c)
	}
	close(gate)
	wg.Wait()
	if len(claimed) != n {
		t.Fatalf("want %d distinct claims, got %d", n, len(claimed))
	}
}

func TestShapeBucketD7_PanicUnknownStatusOutcomesAndRelease(t *testing.T) {
	ctx := context.Background()
	const n = 40
	mocks := make([]*models.Mock, n)
	for i := 0; i < n; i++ {
		mocks[i] = &models.Mock{Name: fmt.Sprintf("rec-%02d", i), Kind: models.HTTP}
	}
	idx := buildTestDateIndex(t, mocks, func(m *models.Mock) ShapeBucketExtracted {
		return ShapeBucketExtracted{
			Slots:         []ShapeBucketSlot{{FieldName: "x", Value: m.Name, Class: ShapeBucketSlotUnsafe}},
			AnswerHasData: true,
		}
	}, true)
	live := []ShapeBucketSlot{{FieldName: "x", Value: "v", Class: ShapeBucketSlotUnsafe}}
	q := idx.Query(live, ShapeBucketQueryOpts{})

	// L1: Panic in tryClaim must release inFlight so rec-00 is immediately available.
	func() {
		defer func() { _ = recover() }()
		_, _, _ = idx.ClaimNextOrdered(ctx, q.BucketSig, live, ShapeBucketQueryOpts{}, nil,
			func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				panic("simulated parser panic")
			})
	}()

	// L1: Unknown status must release inFlight without marking spent.
	resSkip, err := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, ShapeBucketQueryOpts{}, ShapeBucketClaimOpts{}, nil,
		func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
			return ShapeBucketClaimStatus(99), nil
		})
	if err != nil || resSkip.Won || resSkip.Outcome != ShapeBucketClaimOutcomeSkippedAll {
		t.Fatalf("unknown status: want SkippedAll, got res=%+v err=%v", resSkip, err)
	}

	// Now rec-00 must still be claimable cleanly!
	res0, err := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, ShapeBucketQueryOpts{}, ShapeBucketClaimOpts{}, nil,
		func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
			return ShapeBucketClaimWon, nil
		})
	if err != nil || !res0.Won || res0.RecIdx != 0 || res0.Outcome != ShapeBucketClaimOutcomeWon {
		t.Fatalf("post-panic claim: want rec 0 won, got res=%+v err=%v", res0, err)
	}

	// L2: Spent mark is index-wide across DIFFERENT rank keys (different login/now).
	optsOther := ShapeBucketQueryOpts{LoginHash: 12345}
	res1, err := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, optsOther, ShapeBucketClaimOpts{}, nil,
		func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
			return ShapeBucketClaimWon, nil
		})
	if err != nil || !res1.Won || res1.RecIdx != 1 {
		t.Fatalf("second rank key must see rec 0 already spent and claim rec 1: got res=%+v err=%v", res1, err)
	}

	// L2: ReleaseClaimed gives back rec 0 so the next caller receives rec 0 again.
	idx.ReleaseClaimed(0)
	res0Again, err := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, ShapeBucketQueryOpts{}, ShapeBucketClaimOpts{}, nil,
		func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
			return ShapeBucketClaimWon, nil
		})
	if err != nil || !res0Again.Won || res0Again.RecIdx != 0 {
		t.Fatalf("after ReleaseClaimed(0), want rec 0 again, got res=%+v err=%v", res0Again, err)
	}

	// L4: Stop returns OutcomeStopped.
	resStop, err := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, ShapeBucketQueryOpts{}, ShapeBucketClaimOpts{}, nil,
		func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
			return ShapeBucketClaimStop, nil
		})
	if err != nil || resStop.Won || resStop.Outcome != ShapeBucketClaimOutcomeStopped {
		t.Fatalf("want OutcomeStopped, got res=%+v err=%v", resStop, err)
	}

	// L4 / B3: Busy returns OutcomeBusy when ctx expires while candidate is held inFlight.
	// Claim all remaining except rec 2..39 -> actually use a fresh 1-rec-in-tier wait.
	idxBusy := buildTestDateIndex(t, mocks, func(m *models.Mock) ShapeBucketExtracted {
		return ShapeBucketExtracted{
			Slots:         []ShapeBucketSlot{{FieldName: "x", Value: m.Name, Class: ShapeBucketSlotUnsafe}},
			AnswerHasData: true,
		}
	}, true)
	qBusy := idxBusy.Query(live, ShapeBucketQueryOpts{})
	// Mark 1..39 spent so only rec 0 is unspent.
	for i := 1; i < n; i++ {
		idxBusy.getOrInitClaimState().markSpent(uint32(i))
	}
	held := make(chan struct{})
	unhold := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _, _ = idxBusy.ClaimNextOrdered(ctx, qBusy.BucketSig, live, ShapeBucketQueryOpts{}, nil,
			func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				close(held)
				<-unhold
				return ShapeBucketClaimSkipCaller, nil
			})
	}()
	<-held
	shortCtx, shortCancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer shortCancel()
	resBusy, busyErr := idxBusy.ClaimNextOrderedDetailed(shortCtx, qBusy.BucketSig, live, ShapeBucketQueryOpts{}, ShapeBucketClaimOpts{}, nil,
		func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
			return ShapeBucketClaimWon, nil
		})
	close(unhold)
	wg.Wait()
	if !errors.Is(busyErr, context.DeadlineExceeded) || resBusy.Outcome != ShapeBucketClaimOutcomeBusy {
		t.Fatalf("want OutcomeBusy + DeadlineExceeded, got res=%+v err=%v", resBusy, busyErr)
	}
}

func TestShapeBucketD9_RankPerDistinctDateAndFixedBirthDate(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	ist := time.FixedZone("IST", 5*3600+30*60)

	t.Run("12000_recs_200_different_live_dates_ranks_only_distinct_dates", func(t *testing.T) {
		const n = 12000
		distinctDays := []string{"2026-12-23", "2026-12-24", "2026-12-25", "2026-12-26", "2026-12-27"}
		mocks := make([]*models.Mock, n)
		dayIdx := make(map[string]string, n)
		for i := 0; i < n; i++ {
			name := fmt.Sprintf("cal-%05d", i)
			mocks[i] = &models.Mock{
				Name: name,
				Kind: models.HTTP,
				Spec: models.MockSpec{ReqTimestampMock: recAt},
			}
			dayIdx[name] = distinctDays[i%len(distinctDays)]
		}
		var stats ShapeBucketStats
		db := newShapeBucketTestDB(mocks)
		cfg := ShapeBucketConfig{
			Kind:  models.HTTP,
			Shape: "d9-calendar-12k",
			Stats: &stats,
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeBucketExtracted {
				return ShapeBucketExtracted{
					Slots: []ShapeBucketSlot{
						{FieldName: "day", Value: dayIdx[m.Name], Class: ShapeBucketSlotDate},
					},
					AnswerHasData: true,
				}
			},
		}
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, cfg)
		if err != nil || !idx.Complete {
			t.Fatalf("build 12k: err=%v complete=%v", err, idx.Complete)
		}

		shapeBucketDateRankEvalCount.Store(0)
		const callers = 200
		var wg sync.WaitGroup
		for c := 0; c < callers; c++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				liveDay := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, id).Format("2006-01-02")
				liveSlots := []ShapeBucketSlot{{FieldName: "day", Value: liveDay, Class: ShapeBucketSlotDate}}
				opts := ShapeBucketQueryOpts{Now: now, AppZone: ist, Stats: &stats}
				q := idx.Query(liveSlots, opts)
				if !q.GiantBucket {
					t.Errorf("caller %d: expected GiantBucket", id)
					return
				}
				won, _, cerr := idx.ClaimNextOrderedRepeatable(ctx, q.BucketSig, liveSlots, opts, nil,
					func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
						return ShapeBucketClaimWonKeepUnspent, nil
					})
				if cerr != nil || !won {
					t.Errorf("caller %d: claim failed won=%v err=%v", id, won, cerr)
				}
			}(c)
		}
		wg.Wait()

		evals := shapeBucketDateRankEvalCount.Load()
		// 200 distinct live dates x 5 distinct recorded dates = at most 1,000 evals
		// (vs 200 x 12,000 = 2,400,000 per-recording evals before D9).
		if evals > int64(callers*len(distinctDays)) {
			t.Fatalf("D9 violated: ClockDateZoneRank called %d times, want <= %d", evals, callers*len(distinctDays))
		}
		if got := stats.RankPasses.Load(); got != 1 {
			t.Fatalf("bucket partition must build ONCE across 200 distinct live dates, got RankPasses=%d", got)
		}
	})

	t.Run("fixed_birth_date_beside_today_known_zone_not_penalized", func(t *testing.T) {
		const n = 40
		mocks := make([]*models.Mock, n)
		visitByName := make(map[string]string, n)
		for i := 0; i < n; i++ {
			name := fmt.Sprintf("dob-%02d", i)
			mocks[i] = &models.Mock{
				Name: name,
				Kind: models.HTTP,
				Spec: models.MockSpec{ReqTimestampMock: recAt},
			}
			if i == 35 {
				// Today at recording time (2026-12-27 -> matches 2026-12-28 in IST).
				visitByName[name] = "2026-12-27"
			} else {
				visitByName[name] = "2026-12-01"
			}
		}
		idx := buildTestDateIndex(t, mocks, func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Slots: []ShapeBucketSlot{
					{FieldName: "dob", Value: "1990-05-01", Class: ShapeBucketSlotDate},
					{FieldName: "visit_day", Value: visitByName[m.Name], Class: ShapeBucketSlotDate},
				},
				AnswerHasData: true,
			}
		}, false)

		liveSlots := []ShapeBucketSlot{
			{FieldName: "dob", Value: "1990-05-01", Class: ShapeBucketSlotDate},
			{FieldName: "visit_day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
		}
		opts := ShapeBucketQueryOpts{Now: now, AppZone: ist}
		q := idx.Query(liveSlots, opts)
		if !q.GiantBucket {
			t.Fatalf("expected GiantBucket, got %+v", q)
		}
		won, ri, err := idx.ClaimNextOrderedRepeatable(ctx, q.BucketSig, liveSlots, opts, nil,
			func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				return ShapeBucketClaimWonKeepUnspent, nil
			})
		if err != nil || !won || ri != 35 {
			t.Fatalf("fixed dob + moved visit_day: want rec 35 (today), got won=%v ri=%d err=%v", won, ri, err)
		}
	})

	t.Run("interleaved_leaves_same_tier_preserve_recorded_order_and_200_logins", func(t *testing.T) {
		const n = 400
		mocks := make([]*models.Mock, n)
		loginByName := make(map[string]uint64, n)
		dayByName := make(map[string]string, n)
		for i := 0; i < n; i++ {
			nm := fmt.Sprintf("il-%03d", i)
			mocks[i] = &models.Mock{
				Name: nm,
				Kind: models.HTTP,
				Spec: models.MockSpec{ReqTimestampMock: recAt},
			}
			// 200 distinct logins (2 recs each), 2 distinct dates that both mismatch
			// against live 2020-01-01 so they share the exact same tierKey.
			loginByName[nm] = uint64((i % 200) + 1)
			if i%2 == 0 {
				dayByName[nm] = "2026-12-20"
			} else {
				dayByName[nm] = "2026-12-21"
			}
		}
		var stats ShapeBucketStats
		db := newShapeBucketTestDB(mocks)
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
			Kind:  models.HTTP,
			Shape: "d9-interleaved-logins",
			Stats: &stats,
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeBucketExtracted {
				return ShapeBucketExtracted{
					Slots:         []ShapeBucketSlot{{FieldName: "day", Value: dayByName[m.Name], Class: ShapeBucketSlotDate}},
					LoginHash:     loginByName[m.Name],
					AnswerHasData: true,
				}
			},
		})
		if err != nil || !idx.Complete {
			t.Fatalf("build interleaved: err=%v", err)
		}
		live := []ShapeBucketSlot{{FieldName: "day", Value: "2020-01-01", Class: ShapeBucketSlotDate}}
		// With LoginHash=0, all 400 recs share tier 0 (2 leaves interleaved at even/odd recIdx).
		// Must yield exact ascending recorded order 0, 1, 2, ..., 9!
		opts0 := ShapeBucketQueryOpts{Now: now, AppZone: time.UTC, Stats: &stats}
		q0 := idx.Query(live, opts0)
		for want := uint32(0); want < 10; want++ {
			won, got, cerr := idx.ClaimNextOrdered(ctx, q0.BucketSig, live, opts0, nil,
				func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					return ShapeBucketClaimWon, nil
				})
			if cerr != nil || !won || got != want {
				t.Fatalf("interleaved order step %d: want rec %d, got won=%v rec=%d err=%v", want, want, won, got, cerr)
			}
		}
		// Now query across 200 different logins: partition still builds only ONCE!
		for l := uint64(1); l <= 200; l++ {
			optsL := ShapeBucketQueryOpts{Now: now, AppZone: time.UTC, LoginHash: l, Stats: &stats}
			won, got, cerr := idx.ClaimNextOrderedRepeatable(ctx, q0.BucketSig, live, optsL, nil,
				func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					return ShapeBucketClaimWonKeepUnspent, nil
				})
			if cerr != nil || !won {
				t.Fatalf("login %d: claim failed won=%v err=%v", l, won, cerr)
			}
			meta, _ := idx.RecMeta(got)
			if meta.LoginHash != l {
				t.Fatalf("login %d: got wrong login %d (rec %d)", l, meta.LoginHash, got)
			}
		}
		if stats.RankPasses.Load() != 1 {
			t.Fatalf("200 distinct logins must build partition ONCE, got RankPasses=%d", stats.RankPasses.Load())
		}
	})
}

func TestShapeBucketD8_ExactFallbackKeyNoLossyCollisions(t *testing.T) {
	db := newShapeBucketTestDB(nil)
	nowMorning := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	nowEvening := time.Date(2026, 12, 28, 21, 0, 0, 0, time.UTC)

	pairs := []struct {
		name  string
		a     []ShapeBucketSlot
		b     []ShapeBucketSlot
		optsA ShapeBucketFallbackOpts
		optsB ShapeBucketFallbackOpts
		nowA  time.Time
		nowB  time.Time
	}{
		{
			name: "order_numbers_YYYY_NNNN",
			a:    []ShapeBucketSlot{{FieldName: "ord", Value: "2026-0012"}},
			b:    []ShapeBucketSlot{{FieldName: "ord", Value: "2026-0013"}},
		},
		{
			name: "months_YYYY_MM",
			a:    []ShapeBucketSlot{{FieldName: "m", Value: "2026-11"}},
			b:    []ShapeBucketSlot{{FieldName: "m", Value: "2026-12"}},
		},
		{
			name: "embedded_date_different_text",
			a:    []ShapeBucketSlot{{FieldName: "memo", Value: "Invoice alice 2026-12-28"}},
			b:    []ShapeBucketSlot{{FieldName: "memo", Value: "Invoice bob 2026-12-28"}},
		},
		{
			name: "slash_dates_dd_mm_yyyy",
			a:    []ShapeBucketSlot{{FieldName: "d", Value: "28/12/2026", Class: ShapeBucketSlotDate}},
			b:    []ShapeBucketSlot{{FieldName: "d", Value: "29/12/2026", Class: ShapeBucketSlotDate}},
		},
		{
			name: "appointments_same_day_different_hour",
			a:    []ShapeBucketSlot{{FieldName: "ts", Value: "2026-12-28 10:00:00", Class: ShapeBucketSlotDate}},
			b:    []ShapeBucketSlot{{FieldName: "ts", Value: "2026-12-28 15:00:00", Class: ShapeBucketSlotDate}},
		},
		{
			name: "leading_zero_number",
			a:    []ShapeBucketSlot{{FieldName: "n", Value: "007"}},
			b:    []ShapeBucketSlot{{FieldName: "n", Value: "7"}},
		},
		{
			name: "plus_sign_number",
			a:    []ShapeBucketSlot{{FieldName: "n", Value: "+1"}},
			b:    []ShapeBucketSlot{{FieldName: "n", Value: "1"}},
		},
		{
			name:  "different_login",
			a:     []ShapeBucketSlot{{FieldName: "k", Value: "v"}},
			b:     []ShapeBucketSlot{{FieldName: "k", Value: "v"}},
			optsA: ShapeBucketFallbackOpts{LoginHash: 1},
			optsB: ShapeBucketFallbackOpts{LoginHash: 2},
		},
		{
			name:  "different_database",
			a:     []ShapeBucketSlot{{FieldName: "k", Value: "v"}},
			b:     []ShapeBucketSlot{{FieldName: "k", Value: "v"}},
			optsA: ShapeBucketFallbackOpts{Database: "db1"},
			optsB: ShapeBucketFallbackOpts{Database: "db2"},
		},
		{
			name:  "different_pause_option",
			a:     []ShapeBucketSlot{{FieldName: "k", Value: "v"}},
			b:     []ShapeBucketSlot{{FieldName: "k", Value: "v"}},
			optsA: ShapeBucketFallbackOpts{PresentPauseOnly: true, HasCurPause: true, CurPause: 1},
			optsB: ShapeBucketFallbackOpts{PresentPauseOnly: false, HasCurPause: true, CurPause: 1},
		},
		{
			name: "morning_vs_evening_now",
			a:    []ShapeBucketSlot{{FieldName: "d", Value: "2026-12-28", Class: ShapeBucketSlotDate}},
			b:    []ShapeBucketSlot{{FieldName: "d", Value: "2026-12-28", Class: ShapeBucketSlotDate}},
			nowA: nowMorning,
			nowB: nowEvening,
		},
	}

	for _, tc := range pairs {
		t.Run(tc.name, func(t *testing.T) {
			na := tc.nowA
			if na.IsZero() {
				na = nowMorning
			}
			nb := tc.nowB
			if nb.IsZero() {
				nb = nowMorning
			}
			ka := BuildShapeBucketExactFallbackKey(db, models.HTTP, "s", tc.a, na, time.UTC, tc.optsA)
			kb := BuildShapeBucketExactFallbackKey(db, models.HTTP, "s", tc.b, nb, time.UTC, tc.optsB)
			if ka == kb {
				t.Fatalf("exact fallback key collided for %s", tc.name)
			}
		})
	}
}

func TestShapeBucketD8_SharesOnlyNothingThereNeverRecording(t *testing.T) {
	ctx := context.Background()
	db := newShapeBucketTestDB(nil)
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	slots := []ShapeBucketSlot{{FieldName: "k", Value: "same-value"}}

	t.Run("200_equal_insert_returning_never_shares_recording", func(t *testing.T) {
		const callers = 200
		var seq atomic.Int64
		var mu sync.Mutex
		gotIDs := make(map[string]int, callers)
		gate := make(chan struct{})
		var wg sync.WaitGroup
		for c := 0; c < callers; c++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-gate
				m, shared, err := RunShapeBucketSharedFallback[*models.Mock](
					ctx, db, models.HTTP, "insert-returning", slots, now, time.UTC, nil,
					func(context.Context) (*models.Mock, error) {
						time.Sleep(2 * time.Millisecond)
						id := seq.Add(1)
						return &models.Mock{Name: fmt.Sprintf("rec-%03d", id)}, nil
					},
				)
				if err != nil || m == nil || shared {
					t.Errorf("want distinct unshared mock, got mock=%v shared=%v err=%v", m, shared, err)
					return
				}
				mu.Lock()
				gotIDs[m.Name]++
				mu.Unlock()
			}()
		}
		close(gate)
		wg.Wait()
		if len(gotIDs) != callers {
			t.Fatalf("200 equal INSERT RETURNING must yield 200 distinct recordings, got %d unique", len(gotIDs))
		}
	})

	t.Run("200_equal_nothing_there_coalesces_to_1_pass", func(t *testing.T) {
		const callers = 200
		var stats ShapeBucketStats
		gate := make(chan struct{})
		var wg sync.WaitGroup
		for c := 0; c < callers; c++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-gate
				m, _, err := RunShapeBucketSharedFallback[*models.Mock](
					ctx, db, models.HTTP, "never-recorded-miss", slots, now, time.UTC, &stats,
					func(context.Context) (*models.Mock, error) {
						time.Sleep(15 * time.Millisecond)
						return nil, nil
					},
				)
				if err != nil || m != nil {
					t.Errorf("want nil miss, got mock=%v err=%v", m, err)
				}
			}()
		}
		close(gate)
		wg.Wait()
		if got := stats.FallbackPasses.Load(); got != 1 {
			t.Fatalf("200 equal nothing-there calls: want FallbackPasses=1, got %d", got)
		}
	})

	t.Run("leader_non_cancel_error_propagates_without_retry_storm", func(t *testing.T) {
		sentinel := errors.New("disk read failed")
		var stats ShapeBucketStats
		const callers = 50
		gate := make(chan struct{})
		var wg sync.WaitGroup
		for c := 0; c < callers; c++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-gate
				_, _, err := RunShapeBucketSharedFallback[*models.Mock](
					ctx, db, models.HTTP, "err-shape", slots, now, time.UTC, &stats,
					func(context.Context) (*models.Mock, error) {
						time.Sleep(15 * time.Millisecond)
						return nil, sentinel
					},
				)
				if !errors.Is(err, sentinel) {
					t.Errorf("want sentinel err, got %v", err)
				}
			}()
		}
		close(gate)
		wg.Wait()
		if got := stats.FallbackPasses.Load(); got != 1 {
			t.Fatalf("leader non-cancel error must not trigger 50 passes, got %d", got)
		}
	})
}

func TestShapeBucketD8_NoStreamSlotDeadlock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	db := newShapeBucketTestDB(nil)
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	// 8 DIFFERENT live calls concurrently enter RunShapeBucketSharedFallback and
	// each acquires one of the 4 AcquireShapeScanStreamSlot slots inside run.
	// Holding a stream slot around run would deadlock all 4+ callers forever.
	const callers = 8
	var wg sync.WaitGroup
	for c := 0; c < callers; c++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			slots := []ShapeBucketSlot{{FieldName: "k", Value: fmt.Sprintf("unique-%d", id)}}
			_, _, err := RunShapeBucketSharedFallback[*models.Mock](
				ctx, db, models.HTTP, "nested-slot-shape", slots, now, time.UTC, nil,
				func(rctx context.Context) (*models.Mock, error) {
					rel, ok := AcquireShapeScanStreamSlot(rctx, db, models.HTTP, 4)
					if !ok {
						return nil, rctx.Err()
					}
					defer rel()
					time.Sleep(10 * time.Millisecond)
					return nil, nil
				},
			)
			if err != nil {
				t.Errorf("caller %d deadlocked or errored: %v", id, err)
			}
		}(c)
	}
	wg.Wait()
}

func TestShapeBucketD8_BatchedFallback200DifferentValuesOnePass(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const numRecs = 500
	mocks := make([]*models.Mock, numRecs)
	for i := 0; i < numRecs; i++ {
		mocks[i] = &models.Mock{
			Name: fmt.Sprintf("m-%04d", i),
			Kind: models.HTTP,
		}
	}
	db := newShapeBucketTestDB(mocks)
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	t.Run("200_different_never_recorded_values_share_at_most_2_passes", func(t *testing.T) {
		const callers = 200
		var stats ShapeBucketStats
		gate := make(chan struct{})
		var wg sync.WaitGroup
		for c := 0; c < callers; c++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				email := fmt.Sprintf("never-%03d@example.test", id)
				lk := BuildShapeBucketExactFallbackKey(db, models.HTTP, "batched-cut", []ShapeBucketSlot{{FieldName: "email", Value: email}}, now, time.UTC, ShapeBucketFallbackOpts{})
				<-gate
				res, err := RunShapeBucketBatchedFallback(
					ctx, db, models.HTTP, "batched-cut", lk, now, time.UTC, &stats,
					func(_ context.Context, visit func(*models.Mock) bool) error {
						time.Sleep(25 * time.Millisecond)
						for _, m := range mocks {
							if !visit(m) {
								break
							}
						}
						return nil
					},
					func(m *models.Mock) bool {
						return m.Name == email
					},
				)
				if err != nil || !res.NothingThere || len(res.CandidateNames) != 0 {
					t.Errorf("caller %d: want NothingThere, got res=%+v err=%v", id, res, err)
				}
			}(c)
		}
		close(gate)
		wg.Wait()

		// Wave 1 serves the first arriver; Wave 2 serves all remaining 199
		// distinct live values in ONE single pass!
		if got := stats.FallbackPasses.Load(); got > 2 {
			t.Fatalf("200 different values on batched fallback: want <= 2 passes, got %d", got)
		}
	})

	t.Run("mixed_matches_and_misses_get_own_readonly_candidate_names", func(t *testing.T) {
		const callers = 40
		var stats ShapeBucketStats
		gate := make(chan struct{})
		var wg sync.WaitGroup
		for c := 0; c < callers; c++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				wantMatch := id%2 == 0
				target := fmt.Sprintf("m-%04d", id)
				if !wantMatch {
					target = fmt.Sprintf("missing-%04d", id)
				}
				lk := BuildShapeBucketExactFallbackKey(db, models.HTTP, "batched-mixed", []ShapeBucketSlot{{FieldName: "id", Value: target}}, now, time.UTC, ShapeBucketFallbackOpts{})
				<-gate
				res, err := RunShapeBucketBatchedFallback(
					ctx, db, models.HTTP, "batched-mixed", lk, now, time.UTC, &stats,
					func(sctx context.Context, visit func(*models.Mock) bool) error {
						// Verify no stream slot deadlock inside batched stream too.
						rel, ok := AcquireShapeScanStreamSlot(sctx, db, models.HTTP, 4)
						if !ok {
							return sctx.Err()
						}
						defer rel()
						time.Sleep(15 * time.Millisecond)
						for _, m := range mocks {
							if !visit(m) {
								break
							}
						}
						return nil
					},
					func(m *models.Mock) bool {
						return m.Name == target
					},
				)
				if err != nil {
					t.Errorf("caller %d err: %v", id, err)
					return
				}
				if wantMatch {
					if res.NothingThere || len(res.CandidateNames) != 1 || res.CandidateNames[0] != target {
						t.Errorf("caller %d: want [%s], got %+v", id, target, res)
					}
				} else {
					if !res.NothingThere || len(res.CandidateNames) != 0 {
						t.Errorf("caller %d: want NothingThere, got %+v", id, res)
					}
				}
			}(c)
		}
		close(gate)
		wg.Wait()
		if got := stats.FallbackPasses.Load(); got > 2 {
			t.Fatalf("mixed batched fallback: want <= 2 passes, got %d", got)
		}
	})

	t.Run("cancelled_wave_waiters_never_strand_subsequent_wave", func(t *testing.T) {
		wave1Started := make(chan struct{})
		wave1Release := make(chan struct{})
		var wg sync.WaitGroup
		lk1 := BuildShapeBucketExactFallbackKey(db, models.HTTP, "batched-cancel", []ShapeBucketSlot{{FieldName: "k", Value: "1"}}, now, time.UTC, ShapeBucketFallbackOpts{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = RunShapeBucketBatchedFallback(ctx, db, models.HTTP, "batched-cancel", lk1, now, time.UTC, nil,
				func(_ context.Context, visit func(*models.Mock) bool) error {
					close(wave1Started)
					<-wave1Release
					return nil
				},
				func(*models.Mock) bool { return false },
			)
		}()
		<-wave1Started

		// Enqueue waiter 2 with a short ctx that cancels BEFORE wave 1 finishes.
		c2, cancel2 := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel2()
		lk2 := BuildShapeBucketExactFallbackKey(db, models.HTTP, "batched-cancel", []ShapeBucketSlot{{FieldName: "k", Value: "2"}}, now, time.UTC, ShapeBucketFallbackOpts{})
		_, err2 := RunShapeBucketBatchedFallback(c2, db, models.HTTP, "batched-cancel", lk2, now, time.UTC, nil,
			func(_ context.Context, _ func(*models.Mock) bool) error { return nil },
			func(*models.Mock) bool { return false },
		)
		if !errors.Is(err2, context.DeadlineExceeded) {
			t.Fatalf("waiter 2: want DeadlineExceeded, got %v", err2)
		}
		close(wave1Release)
		wg.Wait()

		// Subsequent caller must run cleanly without hanging!
		lk3 := BuildShapeBucketExactFallbackKey(db, models.HTTP, "batched-cancel", []ShapeBucketSlot{{FieldName: "k", Value: "3"}}, now, time.UTC, ShapeBucketFallbackOpts{})
		res3, err3 := RunShapeBucketBatchedFallback(ctx, db, models.HTTP, "batched-cancel", lk3, now, time.UTC, nil,
			func(_ context.Context, visit func(*models.Mock) bool) error {
				visit(mocks[0])
				return nil
			},
			func(m *models.Mock) bool { return m.Name == "m-0000" },
		)
		if err3 != nil || len(res3.CandidateNames) != 1 || res3.CandidateNames[0] != "m-0000" {
			t.Fatalf("post-cancel caller: want [m-0000], got res=%+v err=%v", res3, err3)
		}
	})
}
