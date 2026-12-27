package generic

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

type r2StagedWaiterDB struct {
	integrations.MockMemDb
	mu     sync.Mutex
	active bool
	outRev uint64
	gen    uint64
	reads  atomic.Int64
}

func (d *r2StagedWaiterDB) WindowSnapshot() models.WindowSnapshot {
	d.mu.Lock()
	defer d.mu.Unlock()
	return models.WindowSnapshot{Active: d.active, FirstTestFired: true}
}

func (d *r2StagedWaiterDB) OutsidePoolRevision(models.Kind) uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.outRev
}

func (d *r2StagedWaiterDB) StagingGeneration() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.gen
}

func (d *r2StagedWaiterDB) StagingGenerationByKind(models.Kind) uint64 {
	return d.StagingGeneration()
}

func (d *r2StagedWaiterDB) MockSpent(string) bool { return false }

var _ integrations.StagingGenerations = (*r2StagedWaiterDB)(nil)

func (d *r2StagedWaiterDB) GetFilteredMocks() ([]*models.Mock, error) { return nil, nil }

func (d *r2StagedWaiterDB) GetUnFilteredMocks() ([]*models.Mock, error) {
	return []*models.Mock{{Name: "fresh-m1", Kind: models.GENERIC}}, nil
}

func (d *r2StagedWaiterDB) GetSessionMocks() ([]*models.Mock, error) {
	d.reads.Add(1)
	time.Sleep(15 * time.Millisecond)
	return []*models.Mock{{Name: "fresh-m1", Kind: models.GENERIC}}, nil
}

// TestOrderOutsideCandidates_NoSharedSliceMutation proves FA1: the fast-path
// slice returned by orderOutsideGenericCandidates has cap == len and
// appendOutsideMocks allocates a fresh slice so snapshot slices are never
// mutated by callers appending promoted mocks.
func TestOrderOutsideCandidates_NoSharedSliceMutation(t *testing.T) {
	backing := make([]*models.Mock, 2, 6)
	backing[0] = &models.Mock{Name: "u1"}
	backing[1] = &models.Mock{Name: "u2"}
	sentinel := &models.Mock{Name: "sentinel-slot"}
	fullBacking := backing[:3]
	fullBacking[2] = sentinel

	cache := &genericOutsideCache{}
	got := orderOutsideGenericCandidates(backing, nil, cache, 0, time.Time{})
	if cap(got) != len(got) {
		t.Fatalf("fast-path return must cap slice to len (%d), got cap=%d", len(got), cap(got))
	}
	promoted := []*models.Mock{{Name: "p1"}}
	merged := appendOutsideMocks(got, promoted)
	if len(merged) != 3 || merged[2].Name != "p1" {
		t.Fatalf("appendOutsideMocks merged=%v want [u1 u2 p1]", merged)
	}
	if fullBacking[2] != sentinel {
		t.Fatalf("snapshot backing array was mutated: slot 2=%v want sentinel", fullBacking[2])
	}
}

// TestGetOrBuildStagedSnapshot_WaiterRespectsCancelAndRechecksGen proves FA2:
// (a) a waiter blocked on an in-flight snapshot build returns ctx.Err()
// promptly when its context is canceled, and (b) a waiter woken with a stale
// snapshot generation re-checks and rebuilds instead of returning the stale
// snapshot.
func TestGetOrBuildStagedSnapshot_WaiterRespectsCancelAndRechecksGen(t *testing.T) {
	db := &r2StagedWaiterDB{outRev: 1, gen: 9}
	scopeKey := genericDynamicScopeKey{scope: "generic"}
	neKey := genericNonExactSnapKey{
		scope:  scopeKey,
		outRev: 1,
		winSig: genericWindowSigOf(db),
	}

	t.Run("waiter_respects_ctx_cancel", func(t *testing.T) {
		echo := &genericDynamicEchoState{}
		blocker := &genericStagedBuildCall{done: make(chan struct{})}
		echo.nonExactInFlight = map[genericNonExactSnapKey]*genericStagedBuildCall{neKey: blocker}
		defer close(blocker.done)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := echo.getOrBuildStagedSnapshot(ctx, db, scopeKey, 5)
			done <- err
		}()
		time.Sleep(15 * time.Millisecond)
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("waiter on canceled ctx: want context.Canceled, got %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("waiter ignored ctx.Done() and hung")
		}
	})

	t.Run("waiter_rechecks_stale_gen_and_rebuilds", func(t *testing.T) {
		echo := &genericDynamicEchoState{}
		staleSnap := &genericStagedSnapshot{gen: 1, nonExact: true, nonExactBaseGen: 1}
		call := &genericStagedBuildCall{done: make(chan struct{})}
		echo.nonExactInFlight = map[genericNonExactSnapKey]*genericStagedBuildCall{neKey: call}

		type res struct {
			snap *genericStagedSnapshot
			err  error
		}
		out := make(chan res, 1)
		go func() {
			s, err := echo.getOrBuildStagedSnapshot(context.Background(), db, scopeKey, 9)
			out <- res{snap: s, err: err}
		}()
		time.Sleep(15 * time.Millisecond)
		// Complete the in-flight call with a stale gen (1 != 9, not allowed).
		echo.mu.Lock()
		delete(echo.nonExactInFlight, neKey)
		call.snap = staleSnap
		close(call.done)
		echo.mu.Unlock()

		select {
		case r := <-out:
			if r.err != nil || r.snap == nil {
				t.Fatalf("expected rebuilt snapshot for gen 9, got snap=%v err=%v", r.snap, r.err)
			}
			if r.snap == staleSnap || r.snap.gen != 9 {
				t.Fatalf("waiter returned stale snapshot gen=%d (want fresh gen=9)", r.snap.gen)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("waiter timed out after stale in-flight completion")
		}
	})

	t.Run("waiters_rekey_and_coalesce_on_window_move", func(t *testing.T) {
		moveDB := &r2StagedWaiterDB{outRev: 1, gen: 5, active: false}
		echo := &genericDynamicEchoState{}
		oldKey := genericNonExactSnapKey{
			scope:  scopeKey,
			outRev: 1,
			winSig: genericWindowSigOf(moveDB),
		}
		call := &genericStagedBuildCall{done: make(chan struct{})}
		echo.nonExactInFlight = map[genericNonExactSnapKey]*genericStagedBuildCall{oldKey: call}

		const waiters = 16
		var wg sync.WaitGroup
		snaps := make([]*genericStagedSnapshot, waiters)
		errs := make([]error, waiters)
		for i := 0; i < waiters; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				snaps[idx], errs[idx] = echo.getOrBuildStagedSnapshot(context.Background(), moveDB, scopeKey, 5)
			}(i)
		}
		time.Sleep(20 * time.Millisecond)

		// Move the window and generation before releasing the old build with
		// a non-cached snapshot (nonExact == false, as when postWin != winSig).
		moveDB.mu.Lock()
		moveDB.active = true
		moveDB.gen = 12
		moveDB.mu.Unlock()

		echo.mu.Lock()
		delete(echo.nonExactInFlight, oldKey)
		call.snap = &genericStagedSnapshot{gen: 5, nonExact: false}
		close(call.done)
		echo.mu.Unlock()

		wg.Wait()
		for i := 0; i < waiters; i++ {
			if errs[i] != nil || snaps[i] == nil || snaps[i].gen != 12 {
				t.Fatalf("waiter %d: want coalesced gen=12 snap, got snap=%v err=%v", i, snaps[i], errs[i])
			}
		}
		if gotReads := moveDB.reads.Load(); gotReads != 1 {
			t.Fatalf("expected 16 waiters to coalesce onto 1 rebuild after window move, got %d rebuilds", gotReads)
		}
	})
}
