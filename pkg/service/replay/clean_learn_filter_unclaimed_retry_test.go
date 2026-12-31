package replay

import (
	"context"
	"sync"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

type lateRefusalConsumedHooks struct {
	prHooks
	mu      sync.Mutex
	calls   int
	perCall [][]models.MockState
}

func (l *lateRefusalConsumedHooks) GetConsumedMocks(context.Context) ([]models.MockState, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	idx := l.calls
	l.calls++
	if idx < len(l.perCall) {
		return l.perCall[idx], nil
	}
	return nil, nil
}

func TestLearnCleanTracker_UnclaimedLateRefusalAndRetryMerge(t *testing.T) {
	mkState := func(name, field string) models.MockState {
		return models.MockState{
			Name:             name,
			Kind:             models.HTTP,
			ReqBodyNoise:     map[string][]string{field: {}},
			AutoLearnedNoise: field,
		}
	}

	t.Run("last_test_late_refusal_in_unclaimed_calls_strips_learned_noise", func(t *testing.T) {
		provenOn(t, false)
		h := newPartialRunHarness(t, 2, 0)
		h.replayer.config.Test.RemoveUnusedMocks = true

		mT1 := mkState("m-t1-clean", "body.region")
		mT2 := mkState("m-t2-write", "body.status")
		h.replayer.hookImpl = &lateRefusalConsumedHooks{
			perCall: [][]models.MockState{
				nil,   // initial setup drain before test-1
				{mT1}, // test-1 drain
				{mT2}, // test-2 (last test) drain
			},
		}

		// test-1 read: clean; test-2 (last test) read: clean (refusal still in flight);
		// unclaimedCalls set-end read: last test's pre-response MissInTest arrives late.
		h.instr.mockErrorsFor = misses(
			nil,
			nil,
			func() ([]models.UnmatchedCall, error) {
				return []models.UnmatchedCall{{
					Protocol:      "HTTP",
					ActualSummary: "GET /payments/999",
					Kind:          models.MissInTest,
				}}, nil
			},
		)

		_ = h.run(t)

		h.mocks.mu.Lock()
		kept := h.mocks.kept
		calls := h.mocks.updateCalls
		h.mocks.mu.Unlock()
		if calls == 0 {
			t.Fatalf("expected UpdateMocks to be called at end of set")
		}
		gotT2, ok := kept["m-t2-write"]
		if !ok {
			t.Fatalf("expected m-t2-write in UpdateMocks kept map; got %+v", kept)
		}
		if gotT2.AutoLearnedNoise != "" || len(gotT2.ReqBodyNoise) > 0 {
			t.Fatalf("last test late pre-response refusal arriving in unclaimedCalls must strip m-t2-write learned noise; got %+v", gotT2)
		}
	})

	t.Run("retry_same_test_name_merges_consumed_mocks_for_late_refusal", func(t *testing.T) {
		tr := NewLearnCleanTracker()
		mCycle1 := mkState("m-t1-write", "body.status")
		mCycle2 := mkState("m-t1-other", "body.region")

		// Cycle 1 runs test-1 consuming m-t1-write; late refusal arrives during test-2 drain.
		tr.ObserveTestNamed("test-1", true, nil, 0, nil, []models.MockState{mCycle1})
		tr.NoteLateInTestCalls([]models.UnmatchedCall{{
			Protocol:      "http",
			ActualSummary: "GET /payments/999",
			Late:          true,
			MadeIn:        "test-1",
		}})
		// Cycle 2 retries test-1 consuming only m-t1-other (or empty).
		tr.ObserveTestNamed("test-1", true, nil, 0, nil, []models.MockState{mCycle2})

		persist := tr.FilterCleanForPersist(map[string]models.MockState{
			"m-t1-write": mCycle1,
			"m-t1-other": mCycle2,
		})
		if _, leaked := persist["m-t1-write"]; leaked {
			t.Fatalf("retry of test-1 overwrote testMetaByName and failed to dirty cycle-1 mock m-t1-write; got %+v", persist)
		}
	})
}
