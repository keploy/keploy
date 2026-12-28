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

func buildScopeWindowTestIndex(t *testing.T, shape string, n int) (*shapeBucketTestDB, *ShapeBucketIndex, []ShapeBucketSlot, ShapeBucketQueryOpts, [32]byte) {
	t.Helper()
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowTS := recTS.Add(24 * time.Hour)

	mocks := make([]*models.Mock, n)
	for i := 0; i < n; i++ {
		mocks[i] = makeTestRecMock(fmt.Sprintf("sw-%04d", i), recTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
			"tenant": "acme",
			"day":    "2026-12-27",
		})
	}
	db := newShapeBucketTestDB(mocks)
	idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
		Kind:    models.HTTP,
		IsWrite: true,
		Shape:   shape,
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
		{FieldName: "extra", Value: "live", Class: ShapeBucketSlotUnsafe},
		{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
	}
	q := idx.Query(live, opts)
	if !q.GiantBucket {
		t.Fatalf("expected GiantBucket, got %+v", q)
	}
	return db, idx, live, opts, q.BucketSig
}

// TestShapeBucket_ScopeChangeClearsStaleMarksBeforeEarlyStop verifies that when
// the test view (DynamicScopeKey) changes, stale spent marks from an earlier
// test are cleared and rewound ONCE before claiming — so a recording freed in
// test 2 behind 3+ old marks is offered immediately even when tryClaim stops
// early (before end-of-scan reconciliation), while repeated claims within the
// SAME scope stay O(1) without clearing or walking spent prefixes.
func TestShapeBucket_ScopeChangeClearsStaleMarksBeforeEarlyStop(t *testing.T) {
	ctx := context.Background()
	db, idx, live, opts, bsig := buildScopeWindowTestIndex(t, "scope-change-early-stop", 300)

	// Test 1: mark recordings 1, 2, 3, 4 spent while keeping recording 0 skipped
	// so firstUnspentPos stays at 0 and recordings 1..4 are visited via spent marks.
	db.mu.Lock()
	db.dynScope = "exact:1"
	db.mu.Unlock()

	test1Used := map[string]bool{}
	for want := uint32(1); want <= 4; want++ {
		res, err := idx.ClaimNextOrderedDetailed(ctx, bsig, live, opts, ShapeBucketClaimOpts{},
			func(name string) bool { return test1Used[name] },
			func(ri uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				if ri < want {
					return ShapeBucketClaimSkipCaller, nil
				}
				test1Used[name] = true
				return ShapeBucketClaimWon, nil
			})
		if err != nil || !res.Won || res.RecIdx != want {
			t.Fatalf("test 1 claim %d: got %+v err=%v", want, res, err)
		}
	}

	// Test 2 opens: DynamicScopeKey changes from "exact:1" to "exact:2".
	// Recordings 1 and 2 are still spent (confirming 2 spent probes), recording 3
	// is NOW FREE in test 2, and tryClaim returns Stop on recording 5 (early end,
	// so end-of-scan reconciliation is never reached).
	db.mu.Lock()
	db.dynScope = "exact:2"
	db.mu.Unlock()

	test2Used := map[string]bool{
		"sw-0001": true,
		"sw-0002": true,
	}
	res, err := idx.ClaimNextOrderedDetailed(ctx, bsig, live, opts, ShapeBucketClaimOpts{},
		func(name string) bool { return test2Used[name] },
		func(ri uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
			if ri == 3 {
				test2Used[name] = true
				return ShapeBucketClaimWon, nil
			}
			if ri >= 5 {
				return ShapeBucketClaimStop, nil
			}
			return ShapeBucketClaimSkipCaller, nil
		})
	if err != nil || !res.Won || res.RecIdx != 3 || res.Outcome != ShapeBucketClaimOutcomeWon {
		t.Fatalf("test 2 must win freed rec 3 despite 3+ old marks and early Stop: got %+v err=%v", res, err)
	}

	// Same scope ("exact:2"): claiming 100 consecutive recordings must NOT re-clear
	// spent marks or re-walk the spent prefix per claim.
	test2Used["sw-0000"] = true
	var isSpentCalls atomic.Int64
	for i := 0; i < 100; i++ {
		r, err := idx.ClaimNextOrderedDetailed(ctx, bsig, live, opts, ShapeBucketClaimOpts{},
			func(name string) bool {
				isSpentCalls.Add(1)
				return test2Used[name]
			},
			func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				test2Used[name] = true
				return ShapeBucketClaimWon, nil
			})
		if err != nil || !r.Won {
			t.Fatalf("same-scope claim %d: got %+v err=%v", i, r, err)
		}
	}
	if got := isSpentCalls.Load(); got > 500 {
		t.Fatalf("same-scope 100 claims walked spent prefix: isSpentCalls=%d (want <= 500)", got)
	}
}

// TestShapeBucket_MaxLooksRechecksInFlightBeforeWindowEnded verifies that when
// MaxLooks is reached while another caller is merely comparing a recording, the
// index waits on and re-checks the passed-over in-flight recording before
// returning ShapeBucketClaimOutcomeWindowEnded — winning it when it fits and
// returning WindowEnded (never NoCandidates/AllSpent/Stopped) when none fits.
func TestShapeBucket_MaxLooksRechecksInFlightBeforeWindowEnded(t *testing.T) {
	ctx := context.Background()

	t.Run("passed_over_inflight_recording_won_at_window_end", func(t *testing.T) {
		_, idx, live, opts, bsig := buildScopeWindowTestIndex(t, "maxlooks-inflight-win", 120)

		holderEntered := make(chan struct{})
		releaseHolder := make(chan struct{})
		holderDone := make(chan ShapeBucketClaimResult, 1)

		// Caller A grabs recording 0 in-flight and holds it while Caller B exhausts
		// all 64 looks on recordings 1..64.
		go func() {
			r, _ := idx.ClaimNextOrderedDetailed(ctx, bsig, live, opts, ShapeBucketClaimOpts{MaxLooks: 1},
				nil,
				func(ri uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					if ri == 0 {
						close(holderEntered)
						<-releaseHolder
					}
					return ShapeBucketClaimSkipCaller, nil
				})
			holderDone <- r
		}()

		<-holderEntered
		var bLooks atomic.Int64
		var releasedOnce sync.Once
		resB, err := idx.ClaimNextOrderedDetailed(ctx, bsig, live, opts, ShapeBucketClaimOpts{MaxLooks: 64},
			nil,
			func(ri uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				if ri == 0 {
					return ShapeBucketClaimWon, nil
				}
				if bLooks.Add(1) == 64 {
					// Release Caller A right as Caller B finishes its 64th look.
					releasedOnce.Do(func() { close(releaseHolder) })
				}
				return ShapeBucketClaimSkipCaller, nil
			})
		releasedOnce.Do(func() { close(releaseHolder) })
		resA := <-holderDone

		if err != nil || !resB.Won || resB.RecIdx != 0 || resB.Outcome != ShapeBucketClaimOutcomeWon {
			t.Fatalf("caller B must win passed-over rec 0 at window end: got %+v err=%v (looks=%d)", resB, err, bLooks.Load())
		}
		if resA.Outcome != ShapeBucketClaimOutcomeWindowEnded {
			t.Fatalf("caller A (MaxLooks=1, skipped rec 0) must get WindowEnded, got %+v", resA)
		}
	})

	t.Run("window_ended_when_neither_window_nor_inflight_fits", func(t *testing.T) {
		_, idx, live, opts, bsig := buildScopeWindowTestIndex(t, "maxlooks-window-ended", 120)

		holderEntered := make(chan struct{})
		releaseHolder := make(chan struct{})
		holderDone := make(chan struct{})
		go func() {
			defer close(holderDone)
			_, _ = idx.ClaimNextOrderedDetailed(ctx, bsig, live, opts, ShapeBucketClaimOpts{MaxLooks: 1},
				nil,
				func(ri uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					if ri == 0 {
						close(holderEntered)
						<-releaseHolder
					}
					return ShapeBucketClaimSkipCaller, nil
				})
		}()

		<-holderEntered
		var sawRec0 atomic.Bool
		var looks atomic.Int64
		var releaseOnce sync.Once
		res, err := idx.ClaimNextOrderedDetailed(ctx, bsig, live, opts, ShapeBucketClaimOpts{MaxLooks: 64},
			nil,
			func(ri uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				if ri == 0 {
					sawRec0.Store(true)
					return ShapeBucketClaimSkipCaller, nil
				}
				if looks.Add(1) == 64 {
					releaseOnce.Do(func() { close(releaseHolder) })
				}
				return ShapeBucketClaimSkipCaller, nil
			})
		releaseOnce.Do(func() { close(releaseHolder) })
		<-holderDone

		if err != nil || res.Won || res.Outcome != ShapeBucketClaimOutcomeWindowEnded {
			t.Fatalf("expected WindowEnded, got %+v err=%v", res, err)
		}
		if !sawRec0.Load() {
			t.Fatalf("expected passed-over in-flight rec 0 to be re-checked before WindowEnded")
		}
		if got := looks.Load(); got != 64 {
			t.Fatalf("expected exactly 64 non-inflight looks before recheck, got %d", got)
		}
	})
}

// TestShapeBucket_MaxLooksConcurrent200CallersOneRecordingPerCaller verifies
// that 200 concurrent callers with one recording per caller all win their own
// recording with zero duplicates and zero false WindowEnded outcomes even when
// every caller encounters in-flight contention.
func TestShapeBucket_MaxLooksConcurrent200CallersOneRecordingPerCaller(t *testing.T) {
	ctx := context.Background()
	const callers = 200
	_, idx, live, opts, bsig := buildScopeWindowTestIndex(t, "maxlooks-200-callers", callers)

	var (
		mu      sync.Mutex
		spent   = make(map[string]bool, callers)
		winners = make([]int, callers)
	)
	for i := range winners {
		winners[i] = -1
	}

	// Run 200 callers in 4 overlapping waves of 50 with MaxLooks=64 so every
	// caller's own recording sits inside the 64-recording sliding window while
	// peer callers actively hold recordings in-flight during comparison.
	const waveSize = 50
	for base := 0; base < callers; base += waveSize {
		start := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, waveSize)
		for off := 0; off < waveSize; off++ {
			cid := base + off
			// Assign each caller a unique target recording inside its wave in
			// reverse order so callers contend on earlier in-flight recordings.
			target := uint32(base + (waveSize - 1 - off))
			wg.Add(1)
			go func(callerID int, wantRI uint32) {
				defer wg.Done()
				<-start
				res, err := idx.ClaimNextOrderedDetailed(ctx, bsig, live, opts, ShapeBucketClaimOpts{MaxLooks: 64},
					func(name string) bool {
						mu.Lock()
						v := spent[name]
						mu.Unlock()
						return v
					},
					func(ri uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
						if ri != wantRI {
							// Brief yield while holding ri in-flight so its true owner
							// passes over it and must re-check it at window end.
							time.Sleep(100 * time.Microsecond)
							return ShapeBucketClaimSkipCaller, nil
						}
						mu.Lock()
						defer mu.Unlock()
						if spent[name] {
							return ShapeBucketClaimAlreadySpent, nil
						}
						spent[name] = true
						winners[ri] = callerID
						return ShapeBucketClaimWon, nil
					})
				if err != nil {
					errCh <- fmt.Errorf("caller %d (want %d): err=%v", callerID, wantRI, err)
					return
				}
				if !res.Won || res.RecIdx != wantRI || res.Outcome != ShapeBucketClaimOutcomeWon {
					errCh <- fmt.Errorf("caller %d (want %d): got %+v", callerID, wantRI, res)
				}
			}(cid, target)
		}
		close(start)
		wg.Wait()
		close(errCh)
		for e := range errCh {
			t.Fatal(e)
		}
	}

	for i, w := range winners {
		if w < 0 {
			t.Fatalf("recording %d was never won", i)
		}
	}

	// Also verify all 200 callers launched simultaneously on a single barrier
	// (one recording per caller, MaxLooks=200) all win without false WindowEnded.
	_, idx2, live2, opts2, bsig2 := buildScopeWindowTestIndex(t, "maxlooks-200-simultaneous", callers)
	var (
		mu2    sync.Mutex
		spent2 = make(map[string]bool, callers)
	)
	start2 := make(chan struct{})
	var wg2 sync.WaitGroup
	errCh2 := make(chan error, callers)
	for cid := 0; cid < callers; cid++ {
		wantRI := uint32(callers - 1 - cid)
		wg2.Add(1)
		go func(callerID int, target uint32) {
			defer wg2.Done()
			<-start2
			res, err := idx2.ClaimNextOrderedDetailed(ctx, bsig2, live2, opts2, ShapeBucketClaimOpts{MaxLooks: callers},
				func(name string) bool {
					mu2.Lock()
					v := spent2[name]
					mu2.Unlock()
					return v
				},
				func(ri uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					if ri != target {
						return ShapeBucketClaimSkipCaller, nil
					}
					mu2.Lock()
					defer mu2.Unlock()
					if spent2[name] {
						return ShapeBucketClaimAlreadySpent, nil
					}
					spent2[name] = true
					return ShapeBucketClaimWon, nil
				})
			if err != nil || !res.Won || res.RecIdx != target || res.Outcome != ShapeBucketClaimOutcomeWon {
				errCh2 <- fmt.Errorf("simultaneous caller %d (want %d): got %+v err=%v", callerID, target, res, err)
			}
		}(cid, wantRI)
	}
	close(start2)
	wg2.Wait()
	close(errCh2)
	for e := range errCh2 {
		t.Fatal(e)
	}
}
