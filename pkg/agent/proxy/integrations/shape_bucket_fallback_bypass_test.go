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

func TestShapeBucketSharedFallback_LeaderMidStreamCancelNilErrNeverSharesNothingThere(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const numRecs = 200
	mocks := make([]*models.Mock, numRecs)
	for i := 0; i < numRecs; i++ {
		mocks[i] = &models.Mock{Name: fmt.Sprintf("rec-%03d", i), Kind: models.HTTP}
	}
	db := newShapeBucketTestDB(mocks)
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	slots := []ShapeBucketSlot{{FieldName: "id", Value: "1500001"}}

	const callers = 200
	leaderCtx, leaderCancel := context.WithCancel(ctx)
	defer leaderCancel()

	leaderEntered := make(chan struct{})
	releaseLeader := make(chan struct{})
	var leaderStartedOnce sync.Once
	var stats ShapeBucketStats

	// Simulate a store streamer (such as streamOffHeapCohortPrimaryIn) that
	// stops early on ctx cancellation and returns nil, causing run to return
	// (nil, nil) when interrupted mid-walk.
	runFn := func(rctx context.Context) (*models.Mock, error) {
		isCancelledLead := rctx == leaderCtx
		if isCancelledLead {
			leaderStartedOnce.Do(func() {
				close(leaderEntered)
			})
			<-releaseLeader
		}
		var found *models.Mock
		stream := func(visit func(*models.Mock) bool) error {
			for i, m := range mocks {
				if isCancelledLead && i == 5 {
					leaderCancel()
				}
				if rctx.Err() != nil {
					return nil
				}
				if !visit(m) {
					return nil
				}
			}
			return nil
		}
		err := stream(func(m *models.Mock) bool {
			if m.Name == "rec-150" {
				found = m
				return false
			}
			return true
		})
		return found, err
	}

	var wg sync.WaitGroup
	wg.Add(1)
	var leaderErr error
	go func() {
		defer wg.Done()
		_, _, leaderErr = RunShapeBucketSharedFallback[*models.Mock](
			leaderCtx, db, models.HTTP, "shared-mid-cancel", slots, now, time.UTC, &stats, runFn,
		)
	}()

	<-leaderEntered

	for c := 1; c < callers; c++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			m, shared, err := RunShapeBucketSharedFallback[*models.Mock](
				ctx, db, models.HTTP, "shared-mid-cancel", slots, now, time.UTC, &stats, runFn,
			)
			if err != nil {
				t.Errorf("surviving caller %d unexpected err: %v", id, err)
				return
			}
			if shared || m == nil || m.Name != "rec-150" {
				t.Errorf("surviving caller %d got false shared miss or wrong mock: shared=%v mock=%v", id, shared, m)
			}
		}(c)
	}

	// Wait until surviving callers are queued on the cancelling leader before
	// letting the leader abort mid-stream with (nil, nil).
	deadline := time.Now().Add(3 * time.Second)
	for stats.SingleflightWaits.Load() < callers-1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	close(releaseLeader)
	wg.Wait()

	if !errors.Is(leaderErr, context.Canceled) {
		t.Fatalf("cancelled leader want context.Canceled, got err=%v", leaderErr)
	}
}

func TestShapeBucketBatchedFallback_OwnRepeatAndBypassNeitherLeadNorJoin(t *testing.T) {
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	t.Run("own_repeat_never_leads_worker_wave", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		db := newStagingBucketTestDB()
		db.outsideView = false
		db.openTest = "test-open-1"

		ownWrap := &stagingHeldViewWrap{stagingBucketTestDB: db, ownRepeat: true}
		bgRec := &models.Mock{Name: "bg-worker-1", Kind: models.HTTP}
		ownRec := &models.Mock{Name: "own-rec-1", Kind: models.HTTP}

		ownStarted := make(chan struct{})
		releaseOwn := make(chan struct{})
		var ownStats, workerStats ShapeBucketStats

		ownKey := BuildShapeBucketExactFallbackKey(ownWrap, models.HTTP, "GET /items", []ShapeBucketSlot{{FieldName: "id", Value: "own"}}, now, time.UTC, ShapeBucketFallbackOpts{})
		workerKey := BuildShapeBucketExactFallbackKey(db, models.HTTP, "GET /items", []ShapeBucketSlot{{FieldName: "id", Value: "worker"}}, now, time.UTC, ShapeBucketFallbackOpts{})

		// OwnRepeat caller's held view hides background mocks; it must run
		// directly and never become the wave leader for a normal worker call.
		var ownRes ShapeBucketBatchMatchResult
		var ownErr error
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			ownRes, ownErr = RunShapeBucketBatchedFallback(
				ctx, ownWrap, models.HTTP, "GET /items", "open", ownKey, now, time.UTC, &ownStats,
				func(_ context.Context, visit func(*models.Mock) bool) error {
					close(ownStarted)
					<-releaseOwn
					visit(ownRec)
					return nil
				},
				func(m *models.Mock) bool { return m.Name == "own-rec-1" },
			)
		}()

		<-ownStarted

		workerRes, workerErr := RunShapeBucketBatchedFallback(
			ctx, db, models.HTTP, "GET /items", "open", workerKey, now, time.UTC, &workerStats,
			func(_ context.Context, visit func(*models.Mock) bool) error {
				visit(ownRec)
				visit(bgRec)
				return nil
			},
			func(m *models.Mock) bool { return m.Name == "bg-worker-1" },
		)
		close(releaseOwn)
		wg.Wait()

		if ownErr != nil || ownRes.SharedPass || len(ownRes.CandidateNames) != 1 || ownRes.CandidateNames[0] != "own-rec-1" {
			t.Fatalf("own-repeat caller should run directly: res=%+v err=%v", ownRes, ownErr)
		}
		if workerErr != nil || workerRes.NothingThere || len(workerRes.CandidateNames) != 1 || workerRes.CandidateNames[0] != "bg-worker-1" {
			t.Fatalf("worker caller must see its background recording without joining own-repeat wave: res=%+v err=%v", workerRes, workerErr)
		}
		if workerStats.SingleflightWaits.Load() != 0 {
			t.Fatalf("worker caller must not wait on own-repeat caller, waits=%d", workerStats.SingleflightWaits.Load())
		}
	})

	t.Run("own_repeat_never_joins_normal_wave", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		db := newStagingBucketTestDB()
		db.outsideView = false
		db.openTest = "test-open-1"
		ownWrap := &stagingHeldViewWrap{stagingBucketTestDB: db, ownRepeat: true}

		leadStarted := make(chan struct{})
		releaseLead := make(chan struct{})
		var ownStats ShapeBucketStats

		leadKey := BuildShapeBucketExactFallbackKey(db, models.HTTP, "GET /items", []ShapeBucketSlot{{FieldName: "id", Value: "lead"}}, now, time.UTC, ShapeBucketFallbackOpts{})
		ownKey := BuildShapeBucketExactFallbackKey(ownWrap, models.HTTP, "GET /items", []ShapeBucketSlot{{FieldName: "id", Value: "own"}}, now, time.UTC, ShapeBucketFallbackOpts{})

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = RunShapeBucketBatchedFallback(
				ctx, db, models.HTTP, "GET /items", "open", leadKey, now, time.UTC, nil,
				func(_ context.Context, visit func(*models.Mock) bool) error {
					close(leadStarted)
					<-releaseLead
					visit(&models.Mock{Name: "bg-hidden-from-own", Kind: models.HTTP})
					return nil
				},
				func(m *models.Mock) bool { return m.Name == "bg-hidden-from-own" },
			)
		}()

		<-leadStarted

		// OwnRepeat caller must run immediately without waiting for releaseLead
		// and without seeing bg-hidden-from-own from the normal leader's stream.
		ownRes, ownErr := RunShapeBucketBatchedFallback(
			ctx, ownWrap, models.HTTP, "GET /items", "open", ownKey, now, time.UTC, &ownStats,
			func(_ context.Context, visit func(*models.Mock) bool) error {
				visit(&models.Mock{Name: "own-only", Kind: models.HTTP})
				return nil
			},
			func(m *models.Mock) bool { return m.Name == "bg-hidden-from-own" },
		)
		close(releaseLead)
		wg.Wait()

		if ownErr != nil || !ownRes.NothingThere || ownRes.SharedPass {
			t.Fatalf("own-repeat caller must bypass normal wave and see only its own stream: res=%+v err=%v", ownRes, ownErr)
		}
		if ownStats.SingleflightWaits.Load() != 0 {
			t.Fatalf("own-repeat caller must not wait on normal wave, waits=%d", ownStats.SingleflightWaits.Load())
		}
	})

	t.Run("suppressed_and_opted_out_bypass_batched_fallback", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			suppressed bool
			optedOut   bool
		}{
			{name: "exact_matching_suppressed", suppressed: true},
			{name: "strict_window_opted_out", optedOut: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				db := newStagingBucketTestDB()
				db.suppressed = tc.suppressed
				db.optedOut = tc.optedOut

				inStream := make(chan struct{})
				release := make(chan struct{})
				var stats1, stats2 ShapeBucketStats
				k1 := BuildShapeBucketExactFallbackKey(db, models.HTTP, "GET /bypass", []ShapeBucketSlot{{FieldName: "k", Value: "1"}}, now, time.UTC, ShapeBucketFallbackOpts{})
				k2 := BuildShapeBucketExactFallbackKey(db, models.HTTP, "GET /bypass", []ShapeBucketSlot{{FieldName: "k", Value: "2"}}, now, time.UTC, ShapeBucketFallbackOpts{})

				var wg sync.WaitGroup
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, _ = RunShapeBucketBatchedFallback(
						ctx, db, models.HTTP, "GET /bypass", "v", k1, now, time.UTC, &stats1,
						func(_ context.Context, visit func(*models.Mock) bool) error {
							close(inStream)
							<-release
							visit(&models.Mock{Name: "m1", Kind: models.HTTP})
							return nil
						},
						func(m *models.Mock) bool { return m.Name == "m1" },
					)
				}()

				<-inStream
				res2, err2 := RunShapeBucketBatchedFallback(
					ctx, db, models.HTTP, "GET /bypass", "v", k2, now, time.UTC, &stats2,
					func(_ context.Context, visit func(*models.Mock) bool) error {
						visit(&models.Mock{Name: "m2", Kind: models.HTTP})
						return nil
					},
					func(m *models.Mock) bool { return m.Name == "m2" },
				)
				close(release)
				wg.Wait()

				if err2 != nil || res2.SharedPass || len(res2.CandidateNames) != 1 || res2.CandidateNames[0] != "m2" {
					t.Fatalf("bypassed caller must run directly without waiting: res=%+v err=%v", res2, err2)
				}
				if stats2.SingleflightWaits.Load() != 0 {
					t.Fatalf("bypassed caller must not wait on coalescer, waits=%d", stats2.SingleflightWaits.Load())
				}
			})
		}
	})
}

func TestShapeBucketSharedFallback_OwnRepeatAndBypassNeitherLeadNorJoin(t *testing.T) {
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	slots := []ShapeBucketSlot{{FieldName: "id", Value: "shared-key"}}

	t.Run("own_repeat_never_leads_or_publishes_nothing_to_worker", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		db := newStagingBucketTestDB()
		db.outsideView = false
		db.openTest = "test-open-1"
		ownWrap := &stagingHeldViewWrap{stagingBucketTestDB: db, ownRepeat: true}

		ownEntered := make(chan struct{})
		releaseOwn := make(chan struct{})
		var workerStats ShapeBucketStats

		var ownRes string
		var ownShared bool
		var ownErr error
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			ownRes, ownShared, ownErr = RunShapeBucketSharedFallback[string](
				ctx, ownWrap, models.HTTP, "GET /items", slots, now, time.UTC, nil,
				func(context.Context) (string, error) {
					close(ownEntered)
					<-releaseOwn
					return "", nil
				},
			)
		}()

		<-ownEntered

		workerRes, workerShared, workerErr := RunShapeBucketSharedFallback[string](
			ctx, db, models.HTTP, "GET /items", slots, now, time.UTC, &workerStats,
			func(context.Context) (string, error) {
				return "bg-worker-1", nil
			},
		)
		close(releaseOwn)
		wg.Wait()

		if ownErr != nil || ownShared || ownRes != "" {
			t.Fatalf("own-repeat caller unexpected result: res=%q shared=%v err=%v", ownRes, ownShared, ownErr)
		}
		if workerErr != nil || workerShared || workerRes != "bg-worker-1" {
			t.Fatalf("worker must run directly and not receive own-repeat nothing-there: res=%q shared=%v err=%v", workerRes, workerShared, workerErr)
		}
		if workerStats.SingleflightWaits.Load() != 0 {
			t.Fatalf("worker must not wait on own-repeat caller, waits=%d", workerStats.SingleflightWaits.Load())
		}
	})

	t.Run("own_repeat_never_joins_normal_leader", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		db := newStagingBucketTestDB()
		db.outsideView = false
		db.openTest = "test-open-1"
		ownWrap := &stagingHeldViewWrap{stagingBucketTestDB: db, ownRepeat: true}

		leadEntered := make(chan struct{})
		releaseLead := make(chan struct{})
		var ownStats ShapeBucketStats
		var ownRuns atomic.Int64

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = RunShapeBucketSharedFallback[string](
				ctx, db, models.HTTP, "GET /items", slots, now, time.UTC, nil,
				func(context.Context) (string, error) {
					close(leadEntered)
					<-releaseLead
					return "", nil
				},
			)
		}()

		<-leadEntered

		ownRes, ownShared, ownErr := RunShapeBucketSharedFallback[string](
			ctx, ownWrap, models.HTTP, "GET /items", slots, now, time.UTC, &ownStats,
			func(context.Context) (string, error) {
				ownRuns.Add(1)
				return "own-direct", nil
			},
		)
		close(releaseLead)
		wg.Wait()

		if ownErr != nil || ownShared || ownRes != "own-direct" || ownRuns.Load() != 1 {
			t.Fatalf("own-repeat caller must bypass normal leader: res=%q shared=%v err=%v runs=%d", ownRes, ownShared, ownErr, ownRuns.Load())
		}
		if ownStats.SingleflightWaits.Load() != 0 {
			t.Fatalf("own-repeat caller must not wait on normal leader, waits=%d", ownStats.SingleflightWaits.Load())
		}
	})

	t.Run("suppressed_and_opted_out_bypass_shared_fallback", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			suppressed bool
			optedOut   bool
		}{
			{name: "exact_matching_suppressed", suppressed: true},
			{name: "strict_window_opted_out", optedOut: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				db := newStagingBucketTestDB()
				db.suppressed = tc.suppressed
				db.optedOut = tc.optedOut

				inRun := make(chan struct{})
				release := make(chan struct{})
				var stats2 ShapeBucketStats

				var wg sync.WaitGroup
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, _, _ = RunShapeBucketSharedFallback[string](
						ctx, db, models.HTTP, "GET /bypass", slots, now, time.UTC, nil,
						func(context.Context) (string, error) {
							close(inRun)
							<-release
							return "", nil
						},
					)
				}()

				<-inRun
				res2, shared2, err2 := RunShapeBucketSharedFallback[string](
					ctx, db, models.HTTP, "GET /bypass", slots, now, time.UTC, &stats2,
					func(context.Context) (string, error) {
						return "direct-2", nil
					},
				)
				close(release)
				wg.Wait()

				if err2 != nil || shared2 || res2 != "direct-2" {
					t.Fatalf("bypassed caller must run directly without waiting: res=%q shared=%v err=%v", res2, shared2, err2)
				}
				if stats2.SingleflightWaits.Load() != 0 {
					t.Fatalf("bypassed caller must not wait on coalescer, waits=%d", stats2.SingleflightWaits.Load())
				}
			})
		}
	})
}
