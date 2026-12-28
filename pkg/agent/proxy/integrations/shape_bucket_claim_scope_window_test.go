package integrations

import (
	"context"
	"fmt"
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
