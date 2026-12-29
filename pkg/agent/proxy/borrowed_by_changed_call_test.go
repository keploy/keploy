package proxy

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestMappedToOtherTest_NoOpenTestAndNonSetOwner(t *testing.T) {
	t.Parallel()

	mk := func(name string) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
				ResTimestampMock: time.Date(2026, 12, 26, 10, 0, 0, 1000000, time.UTC),
			},
		}
	}

	m1 := mk("r1")
	m2 := mk("r2")
	mRenamed := mk("r-renamed")
	mMultiRenamedOnly := mk("r-multi-renamed")
	mMultiMixed := mk("r-multi-mixed")
	pGap := mk("pool-gap")

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow([]*models.Mock{m1, m2, mRenamed, mMultiRenamedOnly, mMultiMixed, pGap}, nil, models.BaseTime, time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
	mm.SetColdCacheOwnersWithSource(
		map[string]string{
			m1.Name:       "test-1",
			m2.Name:       "test-1",
			mRenamed.Name: "test-3-old",
		},
		[]string{"test-1", "test-2", "checkout"},
		nil,
		false,
		true,
	)

	t.Run("no_open_test_pool_returns_false", func(t *testing.T) {
		mm.ServeExactPool(models.PoolKeyNone, []string{pGap.Name})
		if got := integrations.MappedToOtherTest(mm, m1.Name); got {
			t.Fatalf("ServeExactPool: MappedToOtherTest(%q) = true, want false when no test is open", m1.Name)
		}
		if got := integrations.BorrowedByChangedCall(mm, m1.Name, dynamicval.VerdictDifferent); got {
			t.Fatalf("ServeExactPool: BorrowedByChangedCall(%q, Different) = true, want false when no test is open", m1.Name)
		}
	})

	t.Run("no_open_test_presend_returns_false", func(t *testing.T) {
		mm.ServeExactTestPreSend("test-2", []*models.Mock{m2}, nil, true, nil, []string{pGap.Name})
		if got := integrations.MappedToOtherTest(mm, m1.Name); got {
			t.Fatalf("ServeExactTestPreSend: MappedToOtherTest(%q) = true, want false before release", m1.Name)
		}
	})

	t.Run("renamed_owner_not_in_set_returns_false", func(t *testing.T) {
		mm.ServeExactTestConcurrent("checkout", nil, []*models.Mock{mRenamed})
		if got := integrations.MappedToOtherTest(mm, mRenamed.Name); got {
			t.Fatalf("renamed owner: MappedToOtherTest(%q) = true, want false when owner test-3-old is not in set order", mRenamed.Name)
		}
		if got := integrations.BorrowedByChangedCall(mm, mRenamed.Name, dynamicval.VerdictDifferent); got {
			t.Fatalf("renamed owner: BorrowedByChangedCall(%q, Different) = true, want false", mRenamed.Name)
		}
		// Active neighbour test-1 IS in set order, so m1 still reports true.
		if got := integrations.MappedToOtherTest(mm, m1.Name); !got {
			t.Fatalf("active neighbour owner: MappedToOtherTest(%q) = false, want true", m1.Name)
		}
	})

	t.Run("multi_owner_pool_tests_renamed_vs_active", func(t *testing.T) {
		mmPool := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmPool.Close)
		mmPool.SetMocksWithWindow([]*models.Mock{mMultiRenamedOnly, mMultiMixed}, nil, models.BaseTime, time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
		mmPool.SetColdCacheOwnersWithSource(
			map[string]string{mMultiRenamedOnly.Name: "test-3-old", mMultiMixed.Name: "test-3-old"},
			[]string{"test-1", "checkout"},
			nil,
			false,
			true,
		)
		mmPool.SetPoolTests(map[string][]string{
			"test-3-old": {mMultiRenamedOnly.Name, mMultiMixed.Name},
			"test-1":     {mMultiMixed.Name},
		})
		mmPool.ServeExactTestConcurrent("checkout", nil, []*models.Mock{mMultiRenamedOnly, mMultiMixed})
		if integrations.BorrowedByChangedCall(mmPool, mMultiRenamedOnly.Name, dynamicval.VerdictDifferent) {
			t.Fatalf("multi-owner with only renamed owner must return false")
		}
		if !integrations.BorrowedByChangedCall(mmPool, mMultiMixed.Name, dynamicval.VerdictDifferent) {
			t.Fatalf("multi-owner with an active neighbour owner must return true")
		}
	})

	t.Run("omitted_owner_partial_run_returns_false", func(t *testing.T) {
		mmPartial := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmPartial.Close)
		mmPartial.SetMocksWithWindow([]*models.Mock{m1, m2}, nil, models.BaseTime, time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
		mmPartial.SetColdCacheOwnersWithSource(
			map[string]string{m1.Name: "test-1", m2.Name: "test-1"},
			[]string{"test-2"},
			nil,
			false,
			true,
		)
		mmPartial.ServeExactTestConcurrent("test-2", nil, []*models.Mock{m2})
		if got := integrations.MappedToOtherTest(mmPartial, m2.Name); got {
			t.Fatalf("omitted owner in partial run: MappedToOtherTest(%q) = true, want false", m2.Name)
		}
	})

	t.Run("closed_worker_scope_returns_false", func(t *testing.T) {
		p := &Proxy{}
		p.SetMappedUniverse([]string{"r1", "r2"})
		mmNonExact := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmNonExact.Close)
		scoped := &scopedMockDb{
			MockMemDb: mmNonExact,
			src:       p,
			chain:     []uint32{42},
		}
		if got := integrations.MappedToOtherTest(scoped, "r1"); got {
			t.Fatalf("closed scopedMockDb: MappedToOtherTest(r1) = true, want false when no worker test is open")
		}
	})
}

func TestBorrowedByChangedCall_SharedCandidateOverlapAndChangedAmount(t *testing.T) {
	t.Parallel()

	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 27, 0, 15, 0, 0, time.UTC)

	mk := func(name string) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				ResTimestampMock: recAt.Add(time.Millisecond),
			},
		}
	}

	r1 := mk("r1")
	r2 := mk("r2")

	// Simulate overlapping requests recorded with static dedup: mappings.yaml
	// lists both r1 and r2 under test-1 while test-2 lists nothing; replay
	// stages r2 into test-2's view as a shared Concurrent candidate.
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow([]*models.Mock{r1, r2}, nil, models.BaseTime, recAt.Add(time.Hour))
	mm.SetColdCacheOwnersWithSource(
		map[string]string{
			r1.Name: "test-1",
			r2.Name: "test-1",
		},
		[]string{"test-1", "test-2"},
		nil,
		false,
		true,
	)
	mm.ServeExactTestConcurrent("test-2", nil, []*models.Mock{r2})

	call := mm.MarkCallRound()
	held, _ := mm.HoldToRound(call)

	opts := integrations.DynamicValOptions(held, recAt)
	opts.Now = liveNow
	opts.IndexIncomplete = false
	if opts.IsKnownValue == nil {
		opts.IsKnownValue = func(string) bool { return false }
	}

	// Minimal parser-style candidate selector: compares fields with dynamicval
	// first, then calls ONLY BorrowedByChangedCall on the chosen candidate.
	selectShared := func(fieldName, recVal, liveVal string) (served *models.Mock) {
		if recVal == liveVal {
			return r2
		}
		verdict, _, _ := dynamicval.MatchFieldValueVerdict(fieldName, recVal, liveVal, opts)
		if integrations.BorrowedByChangedCall(held, r2.Name, verdict) {
			return nil
		}
		if verdict == dynamicval.VerdictAppMinted {
			return r2
		}
		return nil
	}

	t.Run("own_uuid_and_now_on_shared_candidate_served", func(t *testing.T) {
		vUUID, kindUUID, reasonUUID := dynamicval.MatchFieldValueVerdict("id", "f47ac10b-58cc-4372-a567-0e02b2c3d479", "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d", opts)
		if vUUID != dynamicval.VerdictAppMinted {
			t.Fatalf("MatchFieldValueVerdict(id, UUID) = (%v, %v, %q), want VerdictAppMinted", vUUID, kindUUID, reasonUUID)
		}
		gotUUID := selectShared("id", "f47ac10b-58cc-4372-a567-0e02b2c3d479", "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d")
		if gotUUID == nil || gotUUID.Name != r2.Name {
			t.Fatalf("shared candidate with own UUID: got %v, want %q served", gotUUID, r2.Name)
		}
		vNow, kindNow, reasonNow := dynamicval.MatchFieldValueVerdict("created_at", recAt.Format(time.RFC3339), liveNow.Format(time.RFC3339), opts)
		if vNow != dynamicval.VerdictAppMinted {
			t.Fatalf("MatchFieldValueVerdict(created_at, now) = (%v, %v, %q), want VerdictAppMinted", vNow, kindNow, reasonNow)
		}
		gotNow := selectShared("created_at", recAt.Format(time.RFC3339), liveNow.Format(time.RFC3339))
		if gotNow == nil || gotNow.Name != r2.Name {
			t.Fatalf("shared candidate with own now(): got %v, want %q served", gotNow, r2.Name)
		}
	})

	t.Run("changed_amount_on_shared_candidate_skipped", func(t *testing.T) {
		verdict, _, _ := dynamicval.MatchFieldValueVerdict("amount", "100", "250", opts)
		if verdict != dynamicval.VerdictDifferent {
			t.Fatalf("MatchFieldValueVerdict(amount, 100, 250) = %v, want VerdictDifferent", verdict)
		}
		if !integrations.BorrowedByChangedCall(held, r2.Name, verdict) {
			t.Fatalf("shared candidate with changed amount: BorrowedByChangedCall = false, want true (skipped)")
		}
		if got := selectShared("amount", "100", "250"); got != nil {
			t.Fatalf("shared candidate with changed amount: got %v, want nil (skipped)", got)
		}
	})

	t.Run("unclear_value_on_shared_candidate_skipped", func(t *testing.T) {
		if !integrations.BorrowedByChangedCall(held, r2.Name, dynamicval.VerdictUnclear) {
			t.Fatalf("shared candidate with VerdictUnclear: BorrowedByChangedCall = false, want true (skipped)")
		}
	})
}
