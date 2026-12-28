package integrations

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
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
				_, _, cerr := idx.ClaimNextOrderedRepeatable(ctx, q.BucketSig, liveSlots, opts, nil,
					func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
						return ShapeBucketClaimWonKeepUnspent, nil
					})
				if cerr != nil {
					t.Errorf("caller %d: claim err=%v", id, cerr)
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
			// 200 distinct logins (2 recs each), 2 distinct recorded days (2026-12-27
			// and 2026-12-28) both matching live 2026-12-28 with AppZone=nil (one via
			// SameClockDistance, one via equal date) -- use two distinct recAt quarters
			// with the same day "2026-12-27" so both share exact dateRank=0 & nonEq=1.
			loginByName[nm] = uint64((i % 200) + 1)
			if i%2 == 0 {
				mocks[i].Spec.ReqTimestampMock = recAt
				dayByName[nm] = "2026-12-27"
			} else {
				mocks[i].Spec.ReqTimestampMock = recAt.Add(30 * time.Minute)
				dayByName[nm] = "2026-12-27"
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
		live := []ShapeBucketSlot{{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate}}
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
					ctx, db, models.HTTP, "batched-cut", "disk", lk, now, time.UTC, &stats,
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
					ctx, db, models.HTTP, "batched-mixed", "disk", lk, now, time.UTC, &stats,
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
			_, _ = RunShapeBucketBatchedFallback(ctx, db, models.HTTP, "batched-cancel", "disk", lk1, now, time.UTC, nil,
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
		_, err2 := RunShapeBucketBatchedFallback(c2, db, models.HTTP, "batched-cancel", "disk", lk2, now, time.UTC, nil,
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
		res3, err3 := RunShapeBucketBatchedFallback(ctx, db, models.HTTP, "batched-cancel", "disk", lk3, now, time.UTC, nil,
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

func TestShapeBucketD8_LeaderMidStreamCancel200WaitersNeverFalseMiss(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const numRecs = 200
	mocks := make([]*models.Mock, numRecs)
	for i := 0; i < numRecs; i++ {
		mocks[i] = &models.Mock{Name: fmt.Sprintf("rec-%03d", i), Kind: models.HTTP}
	}
	db := newShapeBucketTestDB(mocks)
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	// Wave 1 occupies the active slot so Wave 2 collects the cancelling leader
	// plus 199 surviving callers in the same wave.
	w1Started := make(chan struct{})
	w1Release := make(chan struct{})
	var w1WG sync.WaitGroup
	w1WG.Add(1)
	go func() {
		defer w1WG.Done()
		lk := BuildShapeBucketExactFallbackKey(db, models.HTTP, "mid-cancel", []ShapeBucketSlot{{FieldName: "k", Value: "w1"}}, now, time.UTC, ShapeBucketFallbackOpts{})
		_, _ = RunShapeBucketBatchedFallback(ctx, db, models.HTTP, "mid-cancel", "v1", lk, now, time.UTC, nil,
			func(_ context.Context, _ func(*models.Mock) bool) error {
				close(w1Started)
				<-w1Release
				return nil
			},
			func(*models.Mock) bool { return false },
		)
	}()
	<-w1Started

	const callers = 200
	leaderCtx, leaderCancel := context.WithCancel(ctx)
	defer leaderCancel()
	var leaderCancelled atomic.Bool
	var stats ShapeBucketStats

	// stream simulates a standard Go/store streamer that returns nil when visit
	// returns false (early stop on ctx cancellation).
	streamFn := func(sctx context.Context, visit func(*models.Mock) bool) error {
		isCancelledLead := sctx == leaderCtx
		for i, m := range mocks {
			if isCancelledLead && i == 5 {
				leaderCancel()
				leaderCancelled.Store(true)
			}
			if !visit(m) {
				return nil
			}
		}
		return nil
	}

	var wg sync.WaitGroup
	var queued atomic.Int32
	for c := 0; c < callers; c++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			useCtx := ctx
			if id == 0 {
				useCtx = leaderCtx
			}
			// Target lies at the end of mocks (after index 5) so a truncated
			// wave would falsely report NothingThere=true if not retried.
			target := fmt.Sprintf("rec-%03d", 100+(id%100))
			lk := BuildShapeBucketExactFallbackKey(db, models.HTTP, "mid-cancel", []ShapeBucketSlot{{FieldName: "k", Value: target}}, now, time.UTC, ShapeBucketFallbackOpts{})
			queued.Add(1)
			res, err := RunShapeBucketBatchedFallback(useCtx, db, models.HTTP, "mid-cancel", "v1", lk, now, time.UTC, &stats, streamFn,
				func(m *models.Mock) bool { return m.Name == target },
			)
			if id == 0 {
				// Caller 0 may either lead Wave 2 (cancelled) or ride a healthy leader.
				if err != nil && !errors.Is(err, context.Canceled) {
					t.Errorf("caller 0 unexpected err: %v", err)
				}
				return
			}
			if err != nil || res.NothingThere || len(res.CandidateNames) != 1 || res.CandidateNames[0] != target {
				t.Errorf("surviving caller %d: false miss or wrong candidate! want [%s], got res=%+v err=%v", id, target, res, err)
			}
		}(c)
	}
	for queued.Load() < callers {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(15 * time.Millisecond)
	close(w1Release)
	wg.Wait()
	w1WG.Wait()
}

func TestShapeBucketD8_BatchedCancelledWaiterMatchNeverRunsPostReturnAndViewTagAndZeroKey(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	mocks := []*models.Mock{
		{Name: "m-a", Kind: models.HTTP},
		{Name: "m-b", Kind: models.HTTP},
	}
	db := newShapeBucketTestDB(mocks)
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	t.Run("cancelled_waiter_match_never_runs_after_return", func(t *testing.T) {
		w1Started := make(chan struct{})
		w1Release := make(chan struct{})
		var w1WG sync.WaitGroup
		w1WG.Add(1)
		go func() {
			defer w1WG.Done()
			lk := BuildShapeBucketExactFallbackKey(db, models.HTTP, "no-uar", []ShapeBucketSlot{{FieldName: "k", Value: "w1"}}, now, time.UTC, ShapeBucketFallbackOpts{})
			_, _ = RunShapeBucketBatchedFallback(ctx, db, models.HTTP, "no-uar", "v1", lk, now, time.UTC, nil,
				func(_ context.Context, _ func(*models.Mock) bool) error {
					close(w1Started)
					<-w1Release
					return nil
				},
				func(*models.Mock) bool { return false },
			)
		}()
		<-w1Started

		sharedKey := BuildShapeBucketExactFallbackKey(db, models.HTTP, "no-uar", []ShapeBucketSlot{{FieldName: "k", Value: "same"}}, now, time.UTC, ShapeBucketFallbackOpts{})

		// Caller A joins first for sharedKey, then cancels BEFORE Wave 1 finishes.
		var aReturned atomic.Bool
		var aRanAfterReturn atomic.Bool
		aCtx, aCancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer aCancel()
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := RunShapeBucketBatchedFallback(aCtx, db, models.HTTP, "no-uar", "v1", sharedKey, now, time.UTC, nil,
				func(_ context.Context, visit func(*models.Mock) bool) error {
					for _, m := range mocks {
						visit(m)
					}
					return nil
				},
				func(m *models.Mock) bool {
					if aReturned.Load() {
						aRanAfterReturn.Store(true)
					}
					return m.Name == "m-a"
				},
			)
			aReturned.Store(true)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("caller A: want DeadlineExceeded, got %v", err)
			}
		}()
		time.Sleep(5 * time.Millisecond)

		// Caller B joins second for the same sharedKey and stays alive.
		var bRes ShapeBucketBatchMatchResult
		var bErr error
		wg.Add(1)
		go func() {
			defer wg.Done()
			bRes, bErr = RunShapeBucketBatchedFallback(ctx, db, models.HTTP, "no-uar", "v1", sharedKey, now, time.UTC, nil,
				func(_ context.Context, visit func(*models.Mock) bool) error {
					for _, m := range mocks {
						visit(m)
					}
					return nil
				},
				func(m *models.Mock) bool { return m.Name == "m-a" },
			)
		}()
		// Wait until Caller A has definitely timed out and returned.
		for !aReturned.Load() {
			time.Sleep(time.Millisecond)
		}
		close(w1Release)
		wg.Wait()
		w1WG.Wait()

		if aRanAfterReturn.Load() {
			t.Fatalf("cancelled waiter match callback was invoked AFTER RunShapeBucketBatchedFallback returned")
		}
		if bErr != nil || len(bRes.CandidateNames) != 1 || bRes.CandidateNames[0] != "m-a" {
			t.Fatalf("caller B: want [m-a], got res=%+v err=%v", bRes, bErr)
		}
	})

	t.Run("zero_exactLiveKey_never_merges_distinct_predicates_and_viewTag_separates_waves", func(t *testing.T) {
		var zeroKey [32]byte
		w1Started := make(chan struct{})
		w1Release := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = RunShapeBucketBatchedFallback(ctx, db, models.HTTP, "zero-key", "view-A", zeroKey, now, time.UTC, nil,
				func(_ context.Context, _ func(*models.Mock) bool) error {
					close(w1Started)
					<-w1Release
					return nil
				},
				func(*models.Mock) bool { return false },
			)
		}()
		<-w1Started

		// Two callers with zeroKey in Wave 2 must NOT share predicates.
		var resA, resB ShapeBucketBatchMatchResult
		var errA, errB error
		wg.Add(2)
		go func() {
			defer wg.Done()
			resA, errA = RunShapeBucketBatchedFallback(ctx, db, models.HTTP, "zero-key", "view-A", zeroKey, now, time.UTC, nil,
				func(_ context.Context, visit func(*models.Mock) bool) error {
					for _, m := range mocks {
						visit(m)
					}
					return nil
				},
				func(m *models.Mock) bool { return m.Name == "m-a" },
			)
		}()
		go func() {
			defer wg.Done()
			resB, errB = RunShapeBucketBatchedFallback(ctx, db, models.HTTP, "zero-key", "view-A", zeroKey, now, time.UTC, nil,
				func(_ context.Context, visit func(*models.Mock) bool) error {
					for _, m := range mocks {
						visit(m)
					}
					return nil
				},
				func(m *models.Mock) bool { return m.Name == "m-b" },
			)
		}()

		// Different viewTag ("view-B") must NOT block behind view-A's Wave 1!
		resViewB, errViewB := RunShapeBucketBatchedFallback(ctx, db, models.HTTP, "zero-key", "view-B", zeroKey, now, time.UTC, nil,
			func(_ context.Context, visit func(*models.Mock) bool) error {
				visit(mocks[1])
				return nil
			},
			func(m *models.Mock) bool { return m.Name == "m-b" },
		)
		if errViewB != nil || len(resViewB.CandidateNames) != 1 || resViewB.CandidateNames[0] != "m-b" {
			t.Fatalf("view-B collided with view-A: res=%+v err=%v", resViewB, errViewB)
		}

		time.Sleep(15 * time.Millisecond)
		close(w1Release)
		wg.Wait()

		if errA != nil || len(resA.CandidateNames) != 1 || resA.CandidateNames[0] != "m-a" {
			t.Fatalf("zero-key caller A: want [m-a], got res=%+v err=%v", resA, errA)
		}
		if errB != nil || len(resB.CandidateNames) != 1 || resB.CandidateNames[0] != "m-b" {
			t.Fatalf("zero-key caller B: want [m-b], got res=%+v err=%v", resB, errB)
		}
	})
}

func TestShapeBucketD7_ReleaseClaimed200CallersNoLostRecording(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	const n = 200
	mocks := make([]*models.Mock, n)
	for i := 0; i < n; i++ {
		mocks[i] = &models.Mock{Name: fmt.Sprintf("rel-%03d", i), Kind: models.HTTP}
	}
	idx := buildTestDateIndex(t, mocks, func(m *models.Mock) ShapeBucketExtracted {
		return ShapeBucketExtracted{
			Slots:         []ShapeBucketSlot{{FieldName: "x", Value: m.Name, Class: ShapeBucketSlotUnsafe}},
			AnswerHasData: true,
		}
	}, true)
	live := []ShapeBucketSlot{{FieldName: "x", Value: "live", Class: ShapeBucketSlotUnsafe}}
	q := idx.Query(live, ShapeBucketQueryOpts{})
	if !q.GiantBucket {
		t.Fatalf("expected GiantBucket, got %+v", q)
	}

	// Stress 200 concurrent callers claiming, releasing half back to the index
	// concurrently with other callers advancing firstUnspentPos, then draining
	// the entire bucket to confirm ZERO released recordings were skipped (ABA).
	var mu sync.Mutex
	inStore := make(map[uint32]bool, n)
	var releasedCount atomic.Int32
	gate := make(chan struct{})
	var wg sync.WaitGroup
	for c := 0; c < n; c++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-gate
			won, ri, err := idx.ClaimNextOrdered(ctx, q.BucketSig, live, ShapeBucketQueryOpts{}, nil,
				func(recIdx uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					mu.Lock()
					defer mu.Unlock()
					if inStore[recIdx] {
						return ShapeBucketClaimAlreadySpent, nil
					}
					inStore[recIdx] = true
					return ShapeBucketClaimWon, nil
				})
			if err != nil || !won {
				t.Errorf("wave1 caller %d: failed claim won=%v err=%v", id, won, err)
				return
			}
			// Half the callers give their recording back concurrently while
			// the other callers are still scanning firstUnspentPos.
			if id%2 == 0 {
				mu.Lock()
				delete(inStore, ri)
				mu.Unlock()
				idx.ReleaseClaimed(ri)
				releasedCount.Add(1)
			}
		}(c)
	}
	close(gate)
	wg.Wait()

	wantMore := int(releasedCount.Load())
	var wg2 sync.WaitGroup
	var wonMore atomic.Int32
	gate2 := make(chan struct{})
	for c := 0; c < wantMore; c++ {
		wg2.Add(1)
		go func(id int) {
			defer wg2.Done()
			<-gate2
			res, err := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, ShapeBucketQueryOpts{}, ShapeBucketClaimOpts{}, nil,
				func(recIdx uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					mu.Lock()
					defer mu.Unlock()
					if inStore[recIdx] {
						return ShapeBucketClaimAlreadySpent, nil
					}
					inStore[recIdx] = true
					return ShapeBucketClaimWon, nil
				})
			if err != nil || !res.Won {
				t.Errorf("drain caller %d: released recording was hidden! res=%+v err=%v", id, res, err)
				return
			}
			wonMore.Add(1)
		}(c)
	}
	close(gate2)
	wg2.Wait()

	if int(wonMore.Load()) != wantMore || len(inStore) != n {
		t.Fatalf("ABA lost released recordings: released=%d reclaimed=%d totalInStore=%d/%d",
			wantMore, wonMore.Load(), len(inStore), n)
	}
}

func TestShapeBucketD9_PauseTierBeatsEqualDateAndTwoDateTieBreakAndSharedJudgeFilter(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	t.Run("present_pause_clock_shifted_beats_earlier_pause_equal_date", func(t *testing.T) {
		const n = 40
		mocks := make([]*models.Mock, n)
		dayByName := make(map[string]string, n)
		for i := 0; i < n; i++ {
			nm := fmt.Sprintf("pt-%02d", i)
			mocks[i] = &models.Mock{
				Name: nm,
				Kind: models.HTTP,
				Spec: models.MockSpec{ReqTimestampMock: recAt},
			}
			if i == 0 {
				// Recorded in pause 1 with literal equal date "2026-12-28".
				dayByName[nm] = "2026-12-28"
			} else {
				// Recorded in pause 2 (present pause) with clock-shifted today "2026-12-27".
				dayByName[nm] = "2026-12-27"
			}
		}
		idx := buildTestDateIndex(t, mocks, func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Slots:         []ShapeBucketSlot{{FieldName: "day", Value: dayByName[m.Name], Class: ShapeBucketSlotDate}},
				AnswerHasData: true,
			}
		}, false)
		// Assign pause indices: rec 0 in pause 1 (earlier), recs 1..39 in pause 2 (present).
		idx.recs[0].PauseIdx = 1
		for i := 1; i < n; i++ {
			idx.recs[i].PauseIdx = 2
		}

		live := []ShapeBucketSlot{{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate}}
		opts := ShapeBucketQueryOpts{Now: now, AppZone: time.UTC, HasCurPause: true, CurPause: 2}
		q := idx.Query(live, opts)
		won, ri, err := idx.ClaimNextOrderedRepeatable(ctx, q.BucketSig, live, opts, nil,
			func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				return ShapeBucketClaimWonKeepUnspent, nil
			})
		if err != nil || !won || ri != 1 {
			t.Fatalf("present pause (rec 1) must beat earlier pause equal-date (rec 0): got won=%v ri=%d err=%v", won, ri, err)
		}
	})

	t.Run("two_date_tie_break_prefers_fewer_nonEqualDates", func(t *testing.T) {
		const n = 40
		mocks := make([]*models.Mock, n)
		visitByName := make(map[string]string, n)
		for i := 0; i < n; i++ {
			nm := fmt.Sprintf("td-%02d", i)
			mocks[i] = &models.Mock{
				Name: nm,
				Kind: models.HTTP,
				Spec: models.MockSpec{ReqTimestampMock: recAt},
			}
			if i == 25 {
				// Both dob AND visit_day equal live (nonEqualDates=0).
				visitByName[nm] = "2026-12-28"
			} else {
				// Only dob equals live; visit_day shifted (nonEqualDates=1, dateRank=0).
				visitByName[nm] = "2026-12-27"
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
		live := []ShapeBucketSlot{
			{FieldName: "dob", Value: "1990-05-01", Class: ShapeBucketSlotDate},
			{FieldName: "visit_day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
		}
		opts := ShapeBucketQueryOpts{Now: now, AppZone: time.UTC}
		q := idx.Query(live, opts)
		won, ri, err := idx.ClaimNextOrderedRepeatable(ctx, q.BucketSig, live, opts, nil,
			func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				return ShapeBucketClaimWonKeepUnspent, nil
			})
		if err != nil || !won || ri != 25 {
			t.Fatalf("2-date tie-break: want rec 25 (nonEqualDates=0) over rec 0 (nonEqualDates=1), got won=%v ri=%d err=%v", won, ri, err)
		}
	})

	t.Run("giant_bucket_filters_date_via_shared_judge_verdict", func(t *testing.T) {
		const n = 200
		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			mocks[i] = &models.Mock{
				Name: fmt.Sprintf("old-%03d", i),
				Kind: models.HTTP,
				Spec: models.MockSpec{ReqTimestampMock: recAt},
			}
		}
		idx := buildTestDateIndex(t, mocks, func(_ *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Slots:         []ShapeBucketSlot{{FieldName: "day", Value: "2026-12-27", Class: ShapeBucketSlotDate}},
				AnswerHasData: true,
			}
		}, false)
		live := []ShapeBucketSlot{{FieldName: "day", Value: "2019-03-04", Class: ShapeBucketSlotDate}}

		// (a) When shared judge says VerdictUnclear (off-shift date without known-value
		// origin), giant bucket MUST NOT refuse; candidate stays available for caller's
		// own judge (ranked DateZoneRankMismatch=2).
		optsUnclear := ShapeBucketQueryOpts{Now: now, AppZone: time.UTC}
		qUnclear := idx.Query(live, optsUnclear)
		resUnclear, err := idx.ClaimNextOrderedDetailed(ctx, qUnclear.BucketSig, live, optsUnclear, ShapeBucketClaimOpts{RepeatableRead: true}, nil,
			func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				return ShapeBucketClaimWonKeepUnspent, nil
			})
		if err != nil || !resUnclear.Won {
			t.Fatalf("VerdictUnclear date must remain available for own judge: got res=%+v err=%v", resUnclear, err)
		}

		// (b) When shared judge says VerdictDifferent (e.g. known business date),
		// giant bucket filters the distinct date profile out with 0 tryClaim loads.
		optsDiff := ShapeBucketQueryOpts{
			Now:     now,
			AppZone: time.UTC,
			BaseDynamicOpts: dynamicval.Options{
				IsKnownValue: func(v string) bool { return v == "2019-03-04" },
			},
		}
		qDiff := idx.Query(live, optsDiff)
		var loads atomic.Int64
		resDiff, err := idx.ClaimNextOrderedDetailed(ctx, qDiff.BucketSig, live, optsDiff, ShapeBucketClaimOpts{}, nil,
			func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				loads.Add(1)
				return ShapeBucketClaimWon, nil
			})
		if err != nil || resDiff.Won || resDiff.Outcome != ShapeBucketClaimOutcomeNoCandidates || loads.Load() != 0 {
			t.Fatalf("VerdictDifferent date on giant bucket: want NoCandidates with 0 loads, got res=%+v loads=%d err=%v", resDiff, loads.Load(), err)
		}
	})
}

func TestShapeBucketClaim_SpentHintReconcilesStoreGiveBack(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	// >32 recordings so the cohort enters the giant-bucket ClaimNextOrdered path.
	const n = 48
	mocks := make([]*models.Mock, n)
	for i := 0; i < n; i++ {
		mocks[i] = &models.Mock{
			Name: fmt.Sprintf("rep-%03d", i),
			Kind: models.HTTP,
			Spec: models.MockSpec{ReqTimestampMock: recAt},
		}
	}
	idx := buildTestDateIndex(t, mocks, func(_ *models.Mock) ShapeBucketExtracted {
		return ShapeBucketExtracted{
			Slots: []ShapeBucketSlot{
				{FieldName: "day", Value: "2026-12-27", Class: ShapeBucketSlotDate},
			},
			AnswerHasData: false,
		}
	}, true)

	live := []ShapeBucketSlot{{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate}}
	opts := ShapeBucketQueryOpts{Now: now, AppZone: time.UTC}
	q := idx.Query(live, opts)
	if !q.GiantBucket {
		t.Fatalf("expected GiantBucket=true for %d recordings, got %+v", n, q)
	}

	var mu sync.Mutex
	storeSpent := make(map[string]bool, n)
	isSpent := func(name string) bool {
		mu.Lock()
		v := storeSpent[name]
		mu.Unlock()
		return v
	}
	claimOne := func(t *testing.T) ShapeBucketClaimResult {
		t.Helper()
		res, err := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, opts, ShapeBucketClaimOpts{}, isSpent,
			func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				mu.Lock()
				defer mu.Unlock()
				if storeSpent[name] {
					return ShapeBucketClaimAlreadySpent, nil
				}
				storeSpent[name] = true
				return ShapeBucketClaimWon, nil
			})
		if err != nil {
			t.Fatalf("ClaimNextOrderedDetailed err: %v", err)
		}
		return res
	}

	t.Run("partial_run_then_repeated_test_restarts_from_rec0", func(t *testing.T) {
		// First test run consumes the first 20 of 48 recordings.
		for i := 0; i < 20; i++ {
			res := claimOne(t)
			if !res.Won || res.RecIdx != uint32(i) {
				t.Fatalf("run1 step %d: want won rec %d, got %+v", i, i, res)
			}
		}

		// Store gives back the test's recordings (e.g. repeated test / ReleaseExactTest)
		// WITHOUT calling idx.ReleaseClaimed.
		mu.Lock()
		clear(storeSpent)
		mu.Unlock()

		// Repeated test must start again from rec 0, NOT jump to rec 20.
		for i := 0; i < n; i++ {
			res := claimOne(t)
			if !res.Won || res.RecIdx != uint32(i) {
				t.Fatalf("run2 step %d: want won rec %d, got %+v", i, i, res)
			}
		}

		// All 48 are now genuinely spent in the store -> AllSpent.
		exhausted := claimOne(t)
		if exhausted.Won || exhausted.Outcome != ShapeBucketClaimOutcomeAllSpent {
			t.Fatalf("after consuming all %d: want AllSpent, got %+v", n, exhausted)
		}
	})

	t.Run("all_spent_then_repeated_test_and_isolated_middle_give_back", func(t *testing.T) {
		// Store gives back ONLY an isolated middle recording (rec 17) while all 48
		// spent hint bits are still set (0, 24, 47 remain spent).
		mu.Lock()
		delete(storeSpent, "rep-017")
		mu.Unlock()

		resMid := claimOne(t)
		if !resMid.Won || resMid.RecIdx != 17 {
			t.Fatalf("isolated middle give-back: want won rec 17, got %+v", resMid)
		}

		// Now store gives back ALL 48 recordings (test opened a third time) and
		// 48 concurrent callers each claim a distinct recording with zero AllSpent.
		mu.Lock()
		clear(storeSpent)
		mu.Unlock()

		var wg sync.WaitGroup
		seen := make([]atomic.Int32, n)
		start := make(chan struct{})
		for c := 0; c < n; c++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-start
				res := claimOne(t)
				if !res.Won || int(res.RecIdx) >= n {
					t.Errorf("concurrent rerun caller %d: want won < %d, got %+v", id, n, res)
					return
				}
				seen[res.RecIdx].Add(1)
			}(c)
		}
		close(start)
		wg.Wait()
		for i := 0; i < n; i++ {
			if got := seen[i].Load(); got != 1 {
				t.Fatalf("concurrent rerun rec %d claimed %d times, want 1", i, got)
			}
		}
	})
}
