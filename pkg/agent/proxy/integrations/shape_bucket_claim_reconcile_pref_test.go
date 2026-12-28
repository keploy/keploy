package integrations

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func TestShapeBucket_ReconcileMarkedWithSkipped(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowTS := recTS.Add(24 * time.Hour)

	const n = 40
	mocks := make([]*models.Mock, n)
	for i := 0; i < n; i++ {
		mocks[i] = makeTestRecMock(fmt.Sprintf("rec-mark-%02d", i), recTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
			"tenant": "acme",
			"day":    "2026-12-27",
		})
	}
	db := newShapeBucketTestDB(mocks)
	idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
		Kind:    models.HTTP,
		IsWrite: true,
		Shape:   "reconcile-earlier-mark-skipped-rec0",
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
					{FieldName: "tenant", Value: m.Spec.Metadata["tenant"]},
					{FieldName: "extra", Value: m.Name, Class: ShapeBucketSlotUnsafe},
					{FieldName: "day", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
				},
				AnswerHasData: true,
				Flags:         ShapeBucketRecOutside,
				LoginHash:     1,
			}
		},
	})
	if err != nil || !idx.Complete {
		t.Fatalf("build failed: %v", err)
	}

	opts := ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC, LoginHash: 1}
	live := []ShapeBucketSlot{
		{FieldName: "tenant", Value: "acme"},
		{FieldName: "extra", Value: "live-only-rec5", Class: ShapeBucketSlotUnsafe},
		{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
	}
	q := idx.Query(live, opts)
	if !q.GiantBucket {
		t.Fatalf("expected GiantBucket, got %+v", q)
	}

	// Subcase A: recording 0 is always skipped (firstUnspentPos stays 0).
	// Test 1 claims rec 5 (setting its index-wide spent mark).
	// Test 2 opens with a fresh view where isSpent("rec-mark-05") == false.
	// The live write only fits rec 5 (skips 0..4 and 6..39). It MUST win rec 5.
	t.Run("rec0_skipped_rec5_used_in_test1_fresh_in_test2", func(t *testing.T) {
		test1Used := map[string]bool{}
		r1, err := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, opts, ShapeBucketClaimOpts{},
			func(name string) bool { return test1Used[name] },
			func(ri uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				if ri != 5 {
					return ShapeBucketClaimSkipCaller, nil
				}
				test1Used[name] = true
				return ShapeBucketClaimWon, nil
			})
		if err != nil || !r1.Won || r1.RecIdx != 5 {
			t.Fatalf("test 1 must claim rec 5, got %+v err=%v", r1, err)
		}

		// Test 2 opens: fresh store view (rec 5 is NOT spent in test 2).
		test2Used := map[string]bool{}
		r2, err := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, opts, ShapeBucketClaimOpts{},
			func(name string) bool { return test2Used[name] },
			func(ri uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				if ri != 5 {
					return ShapeBucketClaimSkipCaller, nil
				}
				test2Used[name] = true
				return ShapeBucketClaimWon, nil
			})
		if err != nil || !r2.Won || r2.RecIdx != 5 || r2.Outcome != ShapeBucketClaimOutcomeWon {
			t.Fatalf("test 2 must win fresh rec 5 (never SkippedAll), got %+v err=%v", r2, err)
		}
	})

	// Subcase B: rec 0..4 spent in test 1 (prefix advances to 5); in test 2
	// probes 0, 2, 4 are spent while rec 1 is fresh and rec 5..39 are skipped.
	// Full reconciliation before SkippedAll must rescue rec 1.
	t.Run("unprobed_hole_before_prefix_with_later_skips_rescued_before_SkippedAll", func(t *testing.T) {
		test1Used := map[string]bool{}
		for want := uint32(0); want < 5; want++ {
			r, err := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, opts, ShapeBucketClaimOpts{},
				func(name string) bool { return test1Used[name] },
				func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					test1Used[name] = true
					return ShapeBucketClaimWon, nil
				})
			if err != nil || !r.Won || r.RecIdx != want {
				t.Fatalf("setup claim %d: got %+v err=%v", want, r, err)
			}
		}
		// Advance leaf prefix past 0..4 by scanning once with 0..4 still spent.
		_, _ = idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, opts, ShapeBucketClaimOpts{},
			func(name string) bool { return test1Used[name] },
			func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				return ShapeBucketClaimStop, nil
			})

		// In test 2, probes 0, 2, 4 are spent, rec 1 is fresh, and rec 5..39 do not fit.
		test2Used := map[string]bool{
			"rec-mark-00": true,
			"rec-mark-02": true,
			"rec-mark-04": true,
		}
		r, err := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, opts, ShapeBucketClaimOpts{},
			func(name string) bool { return test2Used[name] },
			func(ri uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				if ri != 1 {
					return ShapeBucketClaimSkipCaller, nil
				}
				test2Used[name] = true
				return ShapeBucketClaimWon, nil
			})
		if err != nil || !r.Won || r.RecIdx != 1 || r.Outcome != ShapeBucketClaimOutcomeWon {
			t.Fatalf("test 2 must rescue unprobed fresh rec 1 before SkippedAll, got %+v err=%v", r, err)
		}
	})
}

func TestShapeBucket_UnclearPreferenceUnbounded(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowTS := recTS.Add(24 * time.Hour)

	// 20 workers x 300 recordings = 6,000 recordings of one shape, told apart
	// only by an unclear value ("batch-0000" .. "batch-0019").
	const (
		nWorkers   = 20
		perWorker  = 300
		totalMocks = nWorkers * perWorker
	)
	mocks := make([]*models.Mock, 0, totalMocks)
	for w := 0; w < nWorkers; w++ {
		batch := fmt.Sprintf("batch-%04d", w)
		for i := 0; i < perWorker; i++ {
			mocks = append(mocks, makeTestRecMock(
				fmt.Sprintf("w%02d-r%03d", w, i),
				recTS.Add(time.Duration(len(mocks))*time.Millisecond),
				map[string]string{
					"tenant": "acme",
					"batch":  batch,
					"day":    "2026-12-27",
				},
			))
		}
	}
	db := newShapeBucketTestDB(mocks)
	idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
		Kind:    models.PostgresV3,
		IsWrite: true,
		Shape:   "unclear-pref-unbounded",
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
					{FieldName: "tenant", Value: m.Spec.Metadata["tenant"]},
					{FieldName: "batch", Value: m.Spec.Metadata["batch"]},
					{FieldName: "day", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
				},
				AnswerHasData: true,
				LoginHash:     1,
			}
		},
	})
	if err != nil || !idx.Complete {
		t.Fatalf("build failed: %v", err)
	}

	opts := ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC, LoginHash: 1}
	liveW3 := []ShapeBucketSlot{
		{FieldName: "tenant", Value: "acme"},
		{FieldName: "batch", Value: "batch-0003"},
		{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
	}
	q := idx.Query(liveW3, opts)
	if !q.GiantBucket {
		t.Fatalf("expected GiantBucket, got %+v", q)
	}

	// Explicit 257-hit check (one past the old 256 cap) with 40 other
	// recordings before worker 1's 257 hits.
	t.Run("257_hits_picks_own_worker_first", func(t *testing.T) {
		m257 := make([]*models.Mock, 0, 300)
		for i := 0; i < 40; i++ {
			m257 = append(m257, makeTestRecMock(
				fmt.Sprintf("other-%03d", i),
				recTS.Add(time.Duration(i)*time.Millisecond),
				map[string]string{"tenant": "acme", "batch": "batch-other", "day": "2026-12-27"},
			))
		}
		for i := 0; i < 257; i++ {
			m257 = append(m257, makeTestRecMock(
				fmt.Sprintf("hit257-%03d", i),
				recTS.Add(time.Duration(40+i)*time.Millisecond),
				map[string]string{"tenant": "acme", "batch": "batch-257", "day": "2026-12-27"},
			))
		}
		db257 := newShapeBucketTestDB(m257)
		idx257, _, err := GetOrBuildShapeBucketIndex(ctx, db257, ShapeBucketConfig{
			Kind:    models.PostgresV3,
			IsWrite: true,
			Shape:   "unclear-pref-exact-257-hits",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range m257 {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeBucketExtracted {
				return ShapeBucketExtracted{
					Slots: []ShapeBucketSlot{
						{FieldName: "tenant", Value: m.Spec.Metadata["tenant"]},
						{FieldName: "batch", Value: m.Spec.Metadata["batch"]},
						{FieldName: "day", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
					},
					AnswerHasData: true,
					LoginHash:     1,
				}
			},
		})
		if err != nil || !idx257.Complete {
			t.Fatalf("build 257 failed: %v", err)
		}
		live257 := []ShapeBucketSlot{
			{FieldName: "tenant", Value: "acme"},
			{FieldName: "batch", Value: "batch-257"},
			{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
		}
		q257 := idx257.Query(live257, opts)
		if !q257.GiantBucket {
			t.Fatalf("expected GiantBucket for 257 hits, got %+v", q257)
		}
		used257 := map[string]bool{}
		res, err := idx257.ClaimNextOrderedDetailed(ctx, q257.BucketSig, live257, opts, ShapeBucketClaimOpts{},
			func(name string) bool { return used257[name] },
			func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				used257[name] = true
				return ShapeBucketClaimWon, nil
			})
		if err != nil || !res.Won || idx257.RecName(res.RecIdx) != "hit257-000" {
			t.Fatalf("257 hits must prefer hit257-000 over other-000, got %+v (%q) err=%v", res, idx257.RecName(res.RecIdx), err)
		}
	})

	// Repeatable read with 300 preferred hits must still pick worker 3's first
	// recording (w03-r000), never worker 0's w00-r000.
	t.Run("repeatable_read_300_hits_picks_own_worker_first", func(t *testing.T) {
		res, err := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, liveW3, opts, ShapeBucketClaimOpts{RepeatableRead: true}, nil,
			func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				return ShapeBucketClaimWonKeepUnspent, nil
			})
		if err != nil || !res.Won || idx.RecName(res.RecIdx) != "w03-r000" {
			t.Fatalf("repeatable read with 300 pref hits must pick w03-r000, got %+v (%q) err=%v", res, idx.RecName(res.RecIdx), err)
		}
	})

	// Consuming claims: all 300 calls for worker 3 (including calls 257..300!)
	// must win worker 3's own recordings w03-r000..w03-r299; call 301 falls
	// back cleanly to the base list (w00-r000).
	t.Run("consuming_all_300_hits_including_257_to_300_then_fallback", func(t *testing.T) {
		used := make(map[string]bool, perWorker+1)
		isSpent := func(name string) bool { return used[name] }
		tryClaim := func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
			if used[name] {
				return ShapeBucketClaimAlreadySpent, nil
			}
			used[name] = true
			return ShapeBucketClaimWon, nil
		}
		for i := 0; i < perWorker; i++ {
			want := fmt.Sprintf("w03-r%03d", i)
			res, err := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, liveW3, opts, ShapeBucketClaimOpts{}, isSpent, tryClaim)
			if err != nil || !res.Won || idx.RecName(res.RecIdx) != want {
				t.Fatalf("call %d (of 300): want %s, got %+v (%q) err=%v", i+1, want, res, idx.RecName(res.RecIdx), err)
			}
		}
		// Call 301: worker 3's 300 preferred hits are all spent -> fallback to w00-r000.
		res301, err := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, liveW3, opts, ShapeBucketClaimOpts{}, isSpent, tryClaim)
		if err != nil || !res301.Won || idx.RecName(res301.RecIdx) != "w00-r000" {
			t.Fatalf("call 301 after 300 pref hits spent must fall back to w00-r000, got %+v (%q) err=%v", res301, idx.RecName(res301.RecIdx), err)
		}
	})

	// When 299 of worker 4's 300 hits are pre-spent in the store (outside the
	// index), skipping spent entries must NOT consume the 256-try bound; call
	// must still find w04-r299.
	t.Run("299_pre_spent_in_store_still_finds_300th_preferred_hit", func(t *testing.T) {
		liveW4 := []ShapeBucketSlot{
			{FieldName: "tenant", Value: "acme"},
			{FieldName: "batch", Value: "batch-0004"},
			{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
		}
		q4 := idx.Query(liveW4, opts)
		used := make(map[string]bool, perWorker)
		for i := 0; i < perWorker-1; i++ {
			used[fmt.Sprintf("w04-r%03d", i)] = true
		}
		res, err := idx.ClaimNextOrderedDetailed(ctx, q4.BucketSig, liveW4, opts, ShapeBucketClaimOpts{},
			func(name string) bool { return used[name] },
			func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				if used[name] {
					return ShapeBucketClaimAlreadySpent, nil
				}
				used[name] = true
				return ShapeBucketClaimWon, nil
			})
		if err != nil || !res.Won || idx.RecName(res.RecIdx) != "w04-r299" {
			t.Fatalf("want w04-r299 (300th pref hit), got %+v (%q) err=%v", res, idx.RecName(res.RecIdx), err)
		}
	})

	// Bounded tries: if caller skips every preferred hit of worker 5 (300 hits),
	// preference sub-pass stops after shapeBucketPrefMaxTries (256) tries and
	// falls back to non-preferred recordings cleanly.
	t.Run("skips_bound_preference_tries_to_256_then_fallback", func(t *testing.T) {
		liveW5 := []ShapeBucketSlot{
			{FieldName: "tenant", Value: "acme"},
			{FieldName: "batch", Value: "batch-0005"},
			{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
		}
		q5 := idx.Query(liveW5, opts)
		w5Tries := 0
		res, err := idx.ClaimNextOrderedDetailed(ctx, q5.BucketSig, liveW5, opts, ShapeBucketClaimOpts{},
			func(string) bool { return false },
			func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				if len(name) >= 3 && name[:3] == "w05" {
					w5Tries++
					return ShapeBucketClaimSkipCaller, nil
				}
				return ShapeBucketClaimWonKeepUnspent, nil
			})
		if err != nil || !res.Won {
			t.Fatalf("want fallback win after bounded pref skips, got %+v err=%v", res, err)
		}
		if w5Tries > shapeBucketPrefMaxTries {
			t.Fatalf("expected at most %d preference tries before fallback, got %d", shapeBucketPrefMaxTries, w5Tries)
		}
		if idx.RecName(res.RecIdx) != "w00-r000" {
			t.Fatalf("expected fallback to base list w00-r000, got %q", idx.RecName(res.RecIdx))
		}
	})
}

func TestShapeBucket_UnclearPreferenceScale200x6000(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowTS := recTS.Add(24 * time.Hour)

	const (
		totalMocks = 6000
		nCallers   = 200
	)
	mocks := make([]*models.Mock, totalMocks)
	for i := 0; i < totalMocks; i++ {
		batch := "order-1500001"
		if i < 50 {
			batch = fmt.Sprintf("order-%07d", 1400000+i)
		}
		mocks[i] = makeTestRecMock(
			fmt.Sprintf("scale-%04d", i),
			recTS.Add(time.Duration(i)*time.Millisecond),
			map[string]string{
				"tenant": "acme",
				"batch":  batch,
				"day":    "2026-12-27",
			},
		)
	}
	db := newShapeBucketTestDB(mocks)
	idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
		Kind:    models.PostgresV3,
		IsWrite: true,
		Shape:   "unclear-pref-scale-200x6000",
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
					{FieldName: "tenant", Value: m.Spec.Metadata["tenant"]},
					{FieldName: "batch", Value: m.Spec.Metadata["batch"]},
					{FieldName: "day", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
				},
				AnswerHasData: true,
				LoginHash:     1,
			}
		},
	})
	if err != nil || !idx.Complete {
		t.Fatalf("build failed: %v", err)
	}

	opts := ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC, LoginHash: 1}
	live := []ShapeBucketSlot{
		{FieldName: "tenant", Value: "acme"},
		{FieldName: "batch", Value: "order-1500001"},
		{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
	}
	q := idx.Query(live, opts)
	if !q.GiantBucket {
		t.Fatalf("expected GiantBucket, got %+v", q)
	}

	// Subtest 1: 200 concurrent repeatable callers sharing 5,950 unclear hits.
	t.Run("repeatable_200_callers_6000_recs_bounded_work", func(t *testing.T) {
		var tryCount atomic.Int64
		start := time.Now()
		var wg sync.WaitGroup
		errs := make([]error, nCallers)
		got := make([]uint32, nCallers)
		gate := make(chan struct{})
		for c := 0; c < nCallers; c++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-gate
				res, cerr := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, opts, ShapeBucketClaimOpts{RepeatableRead: true}, nil,
					func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
						tryCount.Add(1)
						return ShapeBucketClaimWonKeepUnspent, nil
					})
				if cerr != nil {
					errs[id] = cerr
					return
				}
				if !res.Won {
					errs[id] = fmt.Errorf("caller %d did not win: %+v", id, res)
					return
				}
				got[id] = res.RecIdx
			}(c)
		}
		close(gate)
		wg.Wait()
		elapsed := time.Since(start)
		for i, cerr := range errs {
			if cerr != nil {
				t.Fatalf("repeatable caller %d failed: %v", i, cerr)
			}
			if got[i] != 50 {
				t.Fatalf("repeatable caller %d got rec %d, want preferred rec 50", i, got[i])
			}
		}
		if tryCount.Load() != nCallers {
			t.Fatalf("expected %d tryClaim calls, got %d", nCallers, tryCount.Load())
		}
		if elapsed > 2*time.Second {
			t.Fatalf("200 repeatable callers x 6000 shared unclear hits took %v, expected fast O(1) lookup", elapsed)
		}
	})

	// Subtest 2: 200 concurrent consuming callers sharing 5,950 unclear hits:
	// persistent minUnspent cursor must keep isSpent calls linear (not O(callers^2)),
	// produce zero duplicate claims, and finish quickly under -race.
	t.Run("consuming_200_callers_6000_recs_linear_isSpent_and_no_duplicates", func(t *testing.T) {
		var (
			mu           sync.Mutex
			used         = make(map[string]bool, nCallers)
			isSpentCalls atomic.Int64
		)
		isSpent := func(name string) bool {
			isSpentCalls.Add(1)
			mu.Lock()
			v := used[name]
			mu.Unlock()
			return v
		}
		tryClaim := func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
			mu.Lock()
			if used[name] {
				mu.Unlock()
				return ShapeBucketClaimAlreadySpent, nil
			}
			used[name] = true
			mu.Unlock()
			return ShapeBucketClaimWon, nil
		}

		start := time.Now()
		var wg sync.WaitGroup
		errs := make([]error, nCallers)
		got := make([]uint32, nCallers)
		gate := make(chan struct{})
		for c := 0; c < nCallers; c++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-gate
				res, cerr := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, opts, ShapeBucketClaimOpts{}, isSpent, tryClaim)
				if cerr != nil {
					errs[id] = cerr
					return
				}
				if !res.Won {
					errs[id] = fmt.Errorf("caller %d did not win: %+v", id, res)
					return
				}
				got[id] = res.RecIdx
			}(c)
		}
		close(gate)
		wg.Wait()
		elapsed := time.Since(start)
		seen := make(map[uint32]bool, nCallers)
		for i, cerr := range errs {
			if cerr != nil {
				t.Fatalf("consuming caller %d failed: %v", i, cerr)
			}
			if got[i] < 50 || got[i] >= 50+nCallers {
				t.Fatalf("caller %d got rec %d, want preferred range [50, %d)", i, got[i], 50+nCallers)
			}
			if seen[got[i]] {
				t.Fatalf("duplicate claim of rec %d", got[i])
			}
			seen[got[i]] = true
		}
		// Without a persistent minUnspent cursor, 200 callers would perform
		// ~20,000+ index-0 isSpent scans; with the cursor it stays O(callers).
		if calls := isSpentCalls.Load(); calls > int64(nCallers*15) {
			t.Fatalf("expected O(callers) isSpent calls with persistent cursor, got %d", calls)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("200 consuming callers x 6000 shared unclear hits took %v, expected fast O(1) cursor", elapsed)
		}
	})
}

func TestShapeBucket_LoginPauseAboveUnclearPref(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowTS := recTS.Add(24 * time.Hour)

	const (
		loginA uint64 = 101
		loginB uint64 = 202
	)

	// Subtest 1: Small list (<= 32 candidates) -- Login B holds order-1050,
	// Login A holds order-1001..order-1002 in pause 1, and Login A holds
	// order-1050 in pause 2. Live call from Login A in pause 1 carrying
	// order-1050 MUST sort ALL Login A pause-1 recordings strictly BEFORE
	// Login A pause-2 and Login B.
	t.Run("small_list_login_above_unclear_preference", func(t *testing.T) {
		p1TS := recTS.Add(25 * time.Second)
		p2TS := recTS.Add(55 * time.Second)
		mocks := []*models.Mock{
			makeTestRecMock("loginB-1050", p1TS, map[string]string{"tenant": "acme", "order": "order-1050", "day": "2026-12-27", "login": "B"}),
			makeTestRecMock("loginA-1001", p1TS.Add(time.Millisecond), map[string]string{"tenant": "acme", "order": "order-1001", "day": "2026-12-27", "login": "A"}),
			makeTestRecMock("loginA-1002", p1TS.Add(2*time.Millisecond), map[string]string{"tenant": "acme", "order": "order-1002", "day": "2026-12-27", "login": "A"}),
			makeTestRecMock("loginA-p2-1050", p2TS, map[string]string{"tenant": "acme", "order": "order-1050", "day": "2026-12-27", "login": "A"}),
		}
		db := newShapeBucketTestDB(mocks)
		db.mu.Lock()
		db.sched = models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "tc-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
			{TestCase: "tc-2", Start: recTS.Add(40 * time.Second), End: recTS.Add(50 * time.Second)},
		})
		db.hasPause = true
		db.mu.Unlock()
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
			Kind:    models.PostgresV3,
			IsWrite: true,
			Shape:   "login-pause-small-above-pref",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeBucketExtracted {
				lh := loginA
				if m.Spec.Metadata["login"] == "B" {
					lh = loginB
				}
				return ShapeBucketExtracted{
					Slots: []ShapeBucketSlot{
						{FieldName: "tenant", Value: m.Spec.Metadata["tenant"]},
						{FieldName: "order", Value: m.Spec.Metadata["order"]},
						{FieldName: "day", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
					},
					AnswerHasData: true,
					LoginHash:     lh,
				}
			},
		})
		if err != nil || !idx.Complete {
			t.Fatalf("build failed: %v", err)
		}

		live := []ShapeBucketSlot{
			{FieldName: "tenant", Value: "acme"},
			{FieldName: "order", Value: "order-1050"},
			{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
		}
		opts := ShapeBucketQueryOpts{
			Now:         nowTS,
			AppZone:     time.UTC,
			LoginHash:   loginA,
			CurPause:    1,
			HasCurPause: true,
		}
		q := idx.Query(live, opts)
		if q.Status != ShapeBucketQueryMatched || q.GiantBucket || len(q.Candidates) != 4 {
			t.Fatalf("expected 4 small-list candidates, got %+v", q)
		}
		got := make([]string, len(q.Candidates))
		for i, ri := range q.Candidates {
			got[i] = idx.RecName(ri)
		}
		want := []string{"loginA-1001", "loginA-1002", "loginA-p2-1050", "loginB-1050"}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("small-list order mismatch: got %v, want %v", got, want)
			}
		}
	})

	// Subtest 2: Giant bucket (> 32 candidates) -- Login B holds order-1050 and
	// Login A pause 2 holds order-1050; Login A pause 1 has 40 recordings
	// (order-1000..order-1039). Both consuming and repeatable claims for Login A
	// in pause 1 with order-1050 MUST offer Login A pause 1 FIRST (never Login B
	// or pause 2 ahead of Login A pause 1).
	t.Run("giant_bucket_login_and_pause_above_unclear_preference", func(t *testing.T) {
		p1TS := recTS.Add(25 * time.Second)
		p2TS := recTS.Add(55 * time.Second)
		mocks := make([]*models.Mock, 0, 44)
		mocks = append(mocks, makeTestRecMock("gb-loginB-p1-1050", p1TS, map[string]string{
			"tenant": "acme", "order": "order-1050", "day": "2026-12-27", "login": "B",
		}))
		mocks = append(mocks, makeTestRecMock("gb-loginA-p2-1050", p2TS, map[string]string{
			"tenant": "acme", "order": "order-1050", "day": "2026-12-27", "login": "A",
		}))
		for i := 0; i < 40; i++ {
			mocks = append(mocks, makeTestRecMock(fmt.Sprintf("gb-loginA-p1-%02d", i), p1TS.Add(time.Duration(i+2)*time.Millisecond), map[string]string{
				"tenant": "acme", "order": fmt.Sprintf("order-%04d", 1000+i), "day": "2026-12-27", "login": "A",
			}))
		}
		db := newShapeBucketTestDB(mocks)
		db.mu.Lock()
		db.sched = models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "tc-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
			{TestCase: "tc-2", Start: recTS.Add(40 * time.Second), End: recTS.Add(50 * time.Second)},
		})
		db.hasPause = true
		db.mu.Unlock()
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
			Kind:    models.PostgresV3,
			IsWrite: true,
			Shape:   "login-pause-giant-above-pref",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeBucketExtracted {
				lh := loginA
				if m.Spec.Metadata["login"] == "B" {
					lh = loginB
				}
				return ShapeBucketExtracted{
					Slots: []ShapeBucketSlot{
						{FieldName: "tenant", Value: m.Spec.Metadata["tenant"]},
						{FieldName: "order", Value: m.Spec.Metadata["order"]},
						{FieldName: "day", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
					},
					AnswerHasData: true,
					LoginHash:     lh,
				}
			},
		})
		if err != nil || !idx.Complete {
			t.Fatalf("build failed: %v", err)
		}

		live := []ShapeBucketSlot{
			{FieldName: "tenant", Value: "acme"},
			{FieldName: "order", Value: "order-1050"},
			{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
		}
		opts := ShapeBucketQueryOpts{
			Now:         nowTS,
			AppZone:     time.UTC,
			LoginHash:   loginA,
			CurPause:    1,
			HasCurPause: true,
		}
		q := idx.Query(live, opts)
		if !q.GiantBucket {
			t.Fatalf("expected GiantBucket, got %+v", q)
		}

		// Repeatable read must see gb-loginA-p1-00 first (never loginB or pause 2).
		rRep, err := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, opts, ShapeBucketClaimOpts{RepeatableRead: true}, nil,
			func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				return ShapeBucketClaimWonKeepUnspent, nil
			})
		if err != nil || !rRep.Won || idx.RecName(rRep.RecIdx) != "gb-loginA-p1-00" {
			t.Fatalf("repeatable giant claim must offer Login A pause 1 first, got %+v (%q) err=%v", rRep, idx.RecName(rRep.RecIdx), err)
		}

		// Consuming claim must also offer Login A pause 1 first, then pause 2,
		// and Login B strictly LAST.
		used := map[string]bool{}
		isSpent := func(name string) bool { return used[name] }
		tryClaim := func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
			if used[name] {
				return ShapeBucketClaimAlreadySpent, nil
			}
			used[name] = true
			return ShapeBucketClaimWon, nil
		}
		for i := 0; i < 40; i++ {
			want := fmt.Sprintf("gb-loginA-p1-%02d", i)
			r, err := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, opts, ShapeBucketClaimOpts{}, isSpent, tryClaim)
			if err != nil || !r.Won || idx.RecName(r.RecIdx) != want {
				t.Fatalf("claim %d: want %s, got %+v (%q) err=%v", i, want, r, idx.RecName(r.RecIdx), err)
			}
		}
		rP2, err := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, opts, ShapeBucketClaimOpts{}, isSpent, tryClaim)
		if err != nil || !rP2.Won || idx.RecName(rP2.RecIdx) != "gb-loginA-p2-1050" {
			t.Fatalf("claim 41 must take Login A pause 2 before Login B, got %+v (%q) err=%v", rP2, idx.RecName(rP2.RecIdx), err)
		}
		rB, err := idx.ClaimNextOrderedDetailed(ctx, q.BucketSig, live, opts, ShapeBucketClaimOpts{}, isSpent, tryClaim)
		if err != nil || !rB.Won || idx.RecName(rB.RecIdx) != "gb-loginB-p1-1050" {
			t.Fatalf("claim 42 must take Login B last, got %+v (%q) err=%v", rB, idx.RecName(rB.RecIdx), err)
		}
	})
}

func TestShapeBucket_ClearSpentRewindsAllPartitions(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowTS := recTS.Add(24 * time.Hour)

	const n = 40
	mocks := make([]*models.Mock, n)
	for i := 0; i < n; i++ {
		ord := fmt.Sprintf("order-%04d", 1000+i)
		if i == 17 {
			ord = "order-1050"
		}
		mocks[i] = makeTestRecMock(fmt.Sprintf("rewind-rec-%02d", i), recTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
			"tenant": "acme",
			"order":  ord,
			"day":    "2026-12-27",
		})
	}
	db := newShapeBucketTestDB(mocks)
	idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
		Kind:    models.PostgresV3,
		IsWrite: true,
		Shape:   "clear-spent-rewinds-all-partitions",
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
					{FieldName: "tenant", Value: m.Spec.Metadata["tenant"]},
					{FieldName: "order", Value: m.Spec.Metadata["order"]},
					{FieldName: "day", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
				},
				AnswerHasData: true,
				LoginHash:     1,
			}
		},
	})
	if err != nil || !idx.Complete {
		t.Fatalf("build failed: %v", err)
	}

	opts := ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC, LoginHash: 1}
	liveNew := []ShapeBucketSlot{
		{FieldName: "tenant", Value: "acme"},
		{FieldName: "order", Value: "order-9999"},
		{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
	}
	live1050 := []ShapeBucketSlot{
		{FieldName: "tenant", Value: "acme"},
		{FieldName: "order", Value: "order-1050"},
		{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
	}
	qNew := idx.Query(liveNew, opts)
	if !qNew.GiantBucket {
		t.Fatalf("expected GiantBucket, got %+v", qNew)
	}

	// Subcase A: single partition -- spend all 40 recordings so prefix advances
	// to 40, give back rec 17, clear its mark during preference SkipCaller, and
	// verify next call with a new value immediately wins rec 17.
	t.Run("pref_skip_rewind_and_pre_prefix_rescue", func(t *testing.T) {
		used := make(map[string]bool, n)
		isSpent := func(name string) bool { return used[name] }
		for i := 0; i < n; i++ {
			r, err := idx.ClaimNextOrderedDetailed(ctx, qNew.BucketSig, liveNew, opts, ShapeBucketClaimOpts{}, isSpent,
				func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					used[name] = true
					return ShapeBucketClaimWon, nil
				})
			if err != nil || !r.Won {
				t.Fatalf("setup spend %d failed: %+v err=%v", i, r, err)
			}
		}
		rAll, err := idx.ClaimNextOrderedDetailed(ctx, qNew.BucketSig, liveNew, opts, ShapeBucketClaimOpts{}, isSpent,
			func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				return ShapeBucketClaimAlreadySpent, nil
			})
		if err != nil || rAll.Outcome != ShapeBucketClaimOutcomeAllSpent {
			t.Fatalf("expected AllSpent setup, got %+v err=%v", rAll, err)
		}

		delete(used, "rewind-rec-17")

		q1050 := idx.Query(live1050, opts)
		rSkip, err := idx.ClaimNextOrderedDetailed(ctx, q1050.BucketSig, live1050, opts, ShapeBucketClaimOpts{}, isSpent,
			func(ri uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				if ri == 17 {
					return ShapeBucketClaimSkipCaller, nil
				}
				return ShapeBucketClaimAlreadySpent, nil
			})
		if err != nil || rSkip.Won {
			t.Fatalf("call 1 (order-1050 SkipCaller) must not win, got %+v err=%v", rSkip, err)
		}

		r2, err := idx.ClaimNextOrderedDetailed(ctx, qNew.BucketSig, liveNew, opts, ShapeBucketClaimOpts{}, isSpent,
			func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				if used[name] {
					return ShapeBucketClaimAlreadySpent, nil
				}
				used[name] = true
				return ShapeBucketClaimWon, nil
			})
		if err != nil || !r2.Won || r2.RecIdx != 17 || r2.Outcome != ShapeBucketClaimOutcomeWon {
			t.Fatalf("call 2 (order-9999) must win unspent rec 17 (never AllSpent), got %+v err=%v", r2, err)
		}

		// Explicitly clear rec 17's bit without rewinding prefix and verify
		// full reconciliation rescues it via k < prefixPos.
		delete(used, "rewind-rec-17")
		st := idx.getOrInitClaimState()
		st.clearSpent(17)
		r3, err := idx.ClaimNextOrderedDetailed(ctx, qNew.BucketSig, liveNew, opts, ShapeBucketClaimOpts{}, isSpent,
			func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				if used[name] {
					return ShapeBucketClaimAlreadySpent, nil
				}
				used[name] = true
				return ShapeBucketClaimWon, nil
			})
		if err != nil || !r3.Won || r3.RecIdx != 17 || r3.Outcome != ShapeBucketClaimOutcomeWon {
			t.Fatalf("must rescue stranded pre-prefix rec 17, got %+v err=%v", r3, err)
		}
	})

	// Subcase B: Two distinct cached partitions (sigA, sigB) sharing the same
	// recordings. Partition B advances its leaf prefix past rec 0..4 (leaving
	// rec 5..39 free). Store gives back rec 2 (NOT probed by boundary probes
	// 0/4/2? Use rec 1 so boundary probes 0, 4, 2 are all spent!). Partition A
	// clears the stale index-wide spent mark on rec 1 via forEachRecInTier and
	// skips it. Partition B MUST then immediately win rec 1 ahead of worse
	// recording rec 5 (never skipping rec 1 behind Partition B's stale prefix).
	t.Run("cross_partition_stale_mark_clear_rewinds_sibling_partition", func(t *testing.T) {
		db2 := newShapeBucketTestDB(mocks)
		idx2, _, err := GetOrBuildShapeBucketIndex(ctx, db2, ShapeBucketConfig{
			Kind:    models.PostgresV3,
			IsWrite: true,
			Shape:   "cross-partition-rewind",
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
						{FieldName: "tenant", Value: m.Spec.Metadata["tenant"]},
						{FieldName: "order", Value: m.Spec.Metadata["order"]},
						{FieldName: "day", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
					},
					AnswerHasData: true,
					LoginHash:     1,
				}
			},
		})
		if err != nil || !idx2.Complete {
			t.Fatalf("build idx2 failed: %v", err)
		}

		sigA := qNew.BucketSig
		sigB := qNew.BucketSig
		sigB[0] ^= 0xff // distinct cached partition containing the same recordings

		used := make(map[string]bool, n)
		isSpent := func(name string) bool { return used[name] }

		// Spend rec 0..4 through Partition B and advance Partition B's prefix to 5.
		for want := uint32(0); want < 5; want++ {
			r, err := idx2.ClaimNextOrderedDetailed(ctx, sigB, liveNew, opts, ShapeBucketClaimOpts{}, isSpent,
				func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					used[name] = true
					return ShapeBucketClaimWon, nil
				})
			if err != nil || !r.Won || r.RecIdx != want {
				t.Fatalf("partition B setup spend %d: got %+v err=%v", want, r, err)
			}
		}
		// One probe on Partition B advances its leaf minUnspent prefix to 5.
		_, _ = idx2.ClaimNextOrderedDetailed(ctx, sigB, liveNew, opts, ShapeBucketClaimOpts{}, isSpent,
			func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				return ShapeBucketClaimStop, nil
			})

		// Warm Partition A so both partitions exist in idx2.rankEntries,
		// with Partition A's prefix still at 0 (rec 0 skipped).
		_, _ = idx2.ClaimNextOrderedDetailed(ctx, sigA, liveNew, opts, ShapeBucketClaimOpts{}, isSpent,
			func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				return ShapeBucketClaimStop, nil
			})

		// Store gives back rec 1 (unprobed by Partition B's boundary probes 0, 4, 2).
		delete(used, "rewind-rec-01")

		// Partition A walks from 0, encounters stale-marked rec 1 inside
		// forEachRecInLeafGroups, clears its mark (and MUST rewind Partition B!),
		// then stops without taking rec 1.
		partA, perr := idx2.getOrBuildBucketPartition(ctx, sigA, liveNew, opts)
		if perr != nil || partA == nil {
			t.Fatalf("get partition A: %v", perr)
		}
		for i := range partA.leaves {
			partA.leaves[i].resetMinUnspentEpoch()
		}
		_, _ = idx2.ClaimNextOrderedDetailed(ctx, sigA, liveNew, opts, ShapeBucketClaimOpts{}, isSpent,
			func(ri uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				if ri == 1 {
					return ShapeBucketClaimStop, nil
				}
				return ShapeBucketClaimSkipCaller, nil
			})

		// Partition B now claims: rec 5..39 are free, so Partition B will NOT hit
		// reconcileAllPartitionSpentHints. It MUST win rec 1 (NOT rec 5)!
		rB, err := idx2.ClaimNextOrderedDetailed(ctx, sigB, liveNew, opts, ShapeBucketClaimOpts{}, isSpent,
			func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				if used[name] {
					return ShapeBucketClaimAlreadySpent, nil
				}
				used[name] = true
				return ShapeBucketClaimWon, nil
			})
		if err != nil || !rB.Won || rB.RecIdx != 1 {
			t.Fatalf("partition B must immediately claim rewound rec 1 ahead of rec 5, got %+v err=%v", rB, err)
		}
	})
}
