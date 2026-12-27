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

type stubStartHerdDB struct {
	MockMemDb
	mu         sync.Mutex
	setGen     uint64
	stageGen   uint64
	outsideRev uint64
	rewinds    uint64
	outside    bool
	beforeTest bool
	curPause   int
	testName   string
	kept       map[any]any
	restaged   map[any]func()
	closed     bool
}

func newStubStartHerdDB() *stubStartHerdDB {
	return &stubStartHerdDB{
		setGen:     1,
		stageGen:   1,
		outsideRev: 1,
		outside:    true,
		beforeTest: true,
		curPause:   0,
		kept:       make(map[any]any),
		restaged:   make(map[any]func()),
	}
}

func (s *stubStartHerdDB) RecordedSetGen() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.setGen
}

func (s *stubStartHerdDB) StagingEpoch() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.setGen
}

func (s *stubStartHerdDB) StagingGeneration() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stageGen
}

func (s *stubStartHerdDB) StagingGenerationByKind(models.Kind) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stageGen
}

func (s *stubStartHerdDB) MockSpent(string) bool { return false }

func (s *stubStartHerdDB) OutsidePoolRevision(models.Kind) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.outsideRev
}

func (s *stubStartHerdDB) OutsideTestView() (bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.outside, true
}

func (s *stubStartHerdDB) MarkCallRound() CallRound {
	s.mu.Lock()
	before := s.beforeTest
	s.mu.Unlock()
	var cr CallRound
	return cr.WithBeforeFirstTest(before)
}

func (s *stubStartHerdDB) SequenceView() (SequenceView, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return SequenceView{Test: s.testName}, true
}

func (s *stubStartHerdDB) WindowRewinds() (uint64, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rewinds, time.Time{}
}

func (s *stubStartHerdDB) Keep(slot any, mk func() any) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.kept[slot]; ok {
		return v, true
	}
	v := mk()
	s.kept[slot] = v
	return v, true
}

func (s *stubStartHerdDB) WhenRestaged(slot any, release func()) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		release()
		return
	}
	s.restaged[slot] = release
	s.mu.Unlock()
}

func (s *stubStartHerdDB) fireRestage(nextSetGen uint64) {
	s.mu.Lock()
	s.setGen = nextSetGen
	s.stageGen++
	s.outsideRev++
	cbs := make([]func(), 0, len(s.restaged))
	for k, fn := range s.restaged {
		delete(s.restaged, k)
		cbs = append(cbs, fn)
	}
	s.mu.Unlock()
	for _, fn := range cbs {
		fn()
	}
}

func (s *stubStartHerdDB) bumpLoad() {
	s.mu.Lock()
	s.stageGen++
	s.outsideRev++
	s.mu.Unlock()
}

func (s *stubStartHerdDB) bumpRewind() {
	s.mu.Lock()
	s.rewinds++
	s.mu.Unlock()
}

func (s *stubStartHerdDB) setPhase(outside, beforeTest bool, testName string) {
	s.mu.Lock()
	s.outside = outside
	s.beforeTest = beforeTest
	s.testName = testName
	s.stageGen++
	s.mu.Unlock()
}

func TestStartHerdMiss_200Equal_SharesOnlyNothingThere(t *testing.T) {
	db := newStubStartHerdDB()
	const callers = 200
	shape := "cmd=find|db=app|user=alice|coll=users|hdr=x-tenant:a"

	var probeCalls atomic.Int32
	gate := make(chan struct{})
	leaderIn := make(chan struct{}, 1)

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			sharedMiss, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, func(context.Context) (bool, error) {
				probeCalls.Add(1)
				select {
				case leaderIn <- struct{}{}:
				default:
				}
				<-gate
				return false, nil
			})
			if err != nil {
				errs <- fmt.Errorf("unexpected err: %w", err)
				return
			}
			if !sharedMiss {
				errs <- errors.New("expected sharedMiss=true for cold miss")
			}
		}()
	}
	close(start)
	<-leaderIn
	time.Sleep(15 * time.Millisecond)
	close(gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := probeCalls.Load(); got != 1 {
		t.Fatalf("200 equal cold-miss callers must run probe ONCE, got %d", got)
	}

	// Second wave of 200 equal calls hits cached miss with 0 extra probes.
	for i := 0; i < callers; i++ {
		sharedMiss, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, func(context.Context) (bool, error) {
			probeCalls.Add(1)
			return false, nil
		})
		if err != nil || !sharedMiss {
			t.Fatalf("cached wave call %d: sharedMiss=%v err=%v", i, sharedMiss, err)
		}
	}
	if got := probeCalls.Load(); got != 1 {
		t.Fatalf("cached 200-call wave must execute 0 extra probes, total=%d", got)
	}

	// Positive result (recording found): NEVER shares a recording; every caller
	// runs its own probe against the store.
	foundShape := "cmd=find|db=app|user=alice|coll=present"
	var foundProbes atomic.Int32
	foundGate := make(chan struct{})
	foundLeaderIn := make(chan struct{}, 1)
	start2 := make(chan struct{})
	var wg2 sync.WaitGroup
	errs2 := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			<-start2
			sharedMiss, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.Mongo, CallShape: foundShape}, func(context.Context) (bool, error) {
				if foundProbes.Add(1) == 1 {
					select {
					case foundLeaderIn <- struct{}{}:
					default:
					}
					<-foundGate
				}
				return true, nil
			})
			if err != nil {
				errs2 <- err
				return
			}
			if sharedMiss {
				errs2 <- errors.New("found=true must NEVER return sharedMiss=true")
			}
		}()
	}
	close(start2)
	<-foundLeaderIn
	time.Sleep(15 * time.Millisecond)
	close(foundGate)
	wg2.Wait()
	close(errs2)
	for err := range errs2 {
		t.Fatal(err)
	}
	if got := foundProbes.Load(); got != callers {
		t.Fatalf("found=true must never share a recording: want %d independent probes, got %d", callers, got)
	}

	// One recording that fits + 199 misses: caller 1 gets the 1 recording,
	// caller 2 probes once and sees nothing left, and the remaining 198
	// callers coalesce onto that single miss (2 probes total, not 200!).
	oneShape := "cmd=insert|db=app|user=alice|coll=one-rec"
	var oneLeft atomic.Int32
	oneLeft.Store(1)
	var oneProbes atomic.Int32
	var oneHits atomic.Int32
	var oneMisses atomic.Int32
	oneGate := make(chan struct{})
	oneLeaderIn := make(chan struct{}, 1)
	start3 := make(chan struct{})
	var wg3 sync.WaitGroup
	errs3 := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg3.Add(1)
		go func() {
			defer wg3.Done()
			<-start3
			sharedMiss, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.Mongo, CallShape: oneShape}, func(context.Context) (bool, error) {
				n := oneProbes.Add(1)
				if n == 1 {
					select {
					case oneLeaderIn <- struct{}{}:
					default:
					}
					<-oneGate
				}
				if oneLeft.Add(-1) >= 0 {
					return true, nil
				}
				time.Sleep(10 * time.Millisecond)
				return false, nil
			})
			if err != nil {
				errs3 <- err
				return
			}
			if sharedMiss {
				oneMisses.Add(1)
			} else {
				oneHits.Add(1)
			}
		}()
	}
	close(start3)
	<-oneLeaderIn
	time.Sleep(15 * time.Millisecond)
	close(oneGate)
	wg3.Wait()
	close(errs3)
	for err := range errs3 {
		t.Fatal(err)
	}
	if oneHits.Load() != 1 || oneMisses.Load() != callers-1 {
		t.Fatalf("1-recording herd want 1 hit + %d misses, got hits=%d misses=%d", callers-1, oneHits.Load(), oneMisses.Load())
	}
	if got := oneProbes.Load(); got != 2 {
		t.Fatalf("1-recording + 199-miss herd must coalesce to 2 probes, got %d", got)
	}
}

func TestStartHerdMiss_200Different_IndependentAndIsolated(t *testing.T) {
	db := newStubStartHerdDB()
	const callers = 200

	var probeCalls atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			// Distinct call shapes (distinct login/db/headers/shape).
			shape := fmt.Sprintf("cmd=select|db=db%d|user=u%d|hdr=t%d", id%4, id, id)
			<-start
			sharedMiss, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.PostgresV2, CallShape: shape}, func(context.Context) (bool, error) {
				probeCalls.Add(1)
				// Only id==77 has a recorded match; other users' misses must never hide it.
				return id == 77, nil
			})
			if err != nil {
				errs <- err
				return
			}
			wantMiss := id != 77
			if sharedMiss != wantMiss {
				errs <- fmt.Errorf("id=%d: sharedMiss=%v want %v", id, sharedMiss, wantMiss)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := probeCalls.Load(); got != callers {
		t.Fatalf("200 different shapes must probe independently: want %d, got %d", callers, got)
	}
}

func TestStartHerdMiss_CancelledLeader_HandsOverToWaiter(t *testing.T) {
	db := newStubStartHerdDB()
	shape := "cmd=get|db=0|key=cold-handover"

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderStarted := make(chan struct{})
	var leaderDone sync.WaitGroup
	leaderDone.Add(1)

	var totalProbes atomic.Int32
	var leaderErr error
	go func() {
		defer leaderDone.Done()
		_, leaderErr = RunStartHerdMiss(leaderCtx, db, StartHerdMissKey{Kind: models.REDIS, CallShape: shape}, func(pctx context.Context) (bool, error) {
			totalProbes.Add(1)
			close(leaderStarted)
			<-pctx.Done()
			return false, pctx.Err()
		})
	}()

	<-leaderStarted

	const waiters = 16
	var waiterProbes atomic.Int32
	var wg sync.WaitGroup
	errs := make(chan error, waiters)
	for i := 0; i < waiters; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sharedMiss, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.REDIS, CallShape: shape}, func(context.Context) (bool, error) {
				waiterProbes.Add(1)
				totalProbes.Add(1)
				time.Sleep(10 * time.Millisecond)
				return false, nil
			})
			if err != nil {
				errs <- fmt.Errorf("live waiter must not fail on leader cancel: %w", err)
				return
			}
			if !sharedMiss {
				errs <- errors.New("live waiter expected sharedMiss=true after handover")
			}
		}()
	}

	// Give waiters a moment to park on the leader's flight, then cancel leader.
	time.Sleep(15 * time.Millisecond)
	cancelLeader()

	leaderDone.Wait()
	if !errors.Is(leaderErr, context.Canceled) {
		t.Fatalf("cancelled leader want context.Canceled, got %v", leaderErr)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := waiterProbes.Load(); got != 1 {
		t.Fatalf("handover must elect ONE waiter as new leader, got %d waiter probes", got)
	}
	if got := totalProbes.Load(); got != 2 {
		t.Fatalf("want 2 total probes (1 cancelled leader + 1 handover leader), got %d", got)
	}

	// Also verify a single waiter cancelling does not affect the live leader.
	shape2 := "cmd=get|db=0|key=waiter-cancel"
	l2Start := make(chan struct{})
	l2Release := make(chan struct{})
	var l2Wg sync.WaitGroup
	l2Wg.Add(1)
	var l2Miss bool
	var l2Err error
	go func() {
		defer l2Wg.Done()
		l2Miss, l2Err = RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.REDIS, CallShape: shape2}, func(context.Context) (bool, error) {
			close(l2Start)
			<-l2Release
			return false, nil
		})
	}()
	<-l2Start

	wCtx, wCancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		wCancel()
	}()
	if _, err := RunStartHerdMiss(wCtx, db, StartHerdMissKey{Kind: models.REDIS, CallShape: shape2}, func(context.Context) (bool, error) {
		t.Error("cancelled waiter must not run probe")
		return false, nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter want context.Canceled, got %v", err)
	}
	close(l2Release)
	l2Wg.Wait()
	if l2Err != nil || !l2Miss {
		t.Fatalf("live leader must finish cleanly after waiter cancel: miss=%v err=%v", l2Miss, l2Err)
	}
}

func TestStartHerdMiss_LoadedOrGivenBackMeanwhile_EmptiesCache(t *testing.T) {
	// Subtest A: recording loaded while leader is mid-probe -> stale miss MUST NOT be cached.
	t.Run("loaded_mid_probe_not_cached", func(t *testing.T) {
		db := newStubStartHerdDB()
		shape := "cmd=find|db=app|coll=loaded-mid"
		var hasRecording atomic.Bool
		var probes atomic.Int32

		sharedMiss, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, func(context.Context) (bool, error) {
			n := probes.Add(1)
			if n == 1 {
				// Recording arrives in store while attempt 1 is scanning old state.
				hasRecording.Store(true)
				db.bumpLoad()
				return false, nil
			}
			return hasRecording.Load(), nil
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if sharedMiss {
			t.Fatalf("mid-probe load must retry and find recording (sharedMiss=false), got sharedMiss=true")
		}
		if got := probes.Load(); got != 2 {
			t.Fatalf("want 2 probes (stale miss + fresh hit), got %d", got)
		}
	})

	// Subtest B: recording loaded AFTER miss was cached -> bumpLoad empties/bypasses cache.
	t.Run("loaded_after_cached_miss", func(t *testing.T) {
		db := newStubStartHerdDB()
		shape := "cmd=find|db=app|coll=loaded-after"
		var hasRec atomic.Bool

		miss, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, func(context.Context) (bool, error) {
			return hasRec.Load(), nil
		})
		if err != nil || !miss {
			t.Fatalf("initial miss want true, got miss=%v err=%v", miss, err)
		}

		hasRec.Store(true)
		db.bumpLoad()

		miss2, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, func(context.Context) (bool, error) {
			return hasRec.Load(), nil
		})
		if err != nil || miss2 {
			t.Fatalf("after load want sharedMiss=false (found), got miss=%v err=%v", miss2, err)
		}
	})

	// Subtest C: recording given back (rewind OR explicit InvalidateStartHerdMiss) empties cache.
	t.Run("given_back_empties_cache", func(t *testing.T) {
		db := newStubStartHerdDB()
		shape := "cmd=query|db=app|sql=select-1"
		var available atomic.Bool

		miss, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.PostgresV2, CallShape: shape}, func(context.Context) (bool, error) {
			return available.Load(), nil
		})
		if err != nil || !miss {
			t.Fatalf("initial miss want true, got miss=%v err=%v", miss, err)
		}

		// Case C1: given back via explicit InvalidateStartHerdMissKind.
		available.Store(true)
		InvalidateStartHerdMissKind(db, models.PostgresV2)
		miss2, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.PostgresV2, CallShape: shape}, func(context.Context) (bool, error) {
			return available.Load(), nil
		})
		if err != nil || miss2 {
			t.Fatalf("after InvalidateStartHerdMissKind want found (sharedMiss=false), got miss=%v err=%v", miss2, err)
		}

		// Case C2: miss again, then given back via WindowRewinds bump.
		available.Store(false)
		miss3, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.PostgresV2, CallShape: shape}, func(context.Context) (bool, error) {
			return available.Load(), nil
		})
		if err != nil || !miss3 {
			t.Fatalf("second miss want true, got miss=%v err=%v", miss3, err)
		}
		available.Store(true)
		db.bumpRewind()
		miss4, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.PostgresV2, CallShape: shape}, func(context.Context) (bool, error) {
			return available.Load(), nil
		})
		if err != nil || miss4 {
			t.Fatalf("after rewind give-back want found (sharedMiss=false), got miss=%v err=%v", miss4, err)
		}
	})
}

func TestStartHerdMiss_NextSetAndPhaseTransitions_EmptiesCache(t *testing.T) {
	db := newStubStartHerdDB()
	shape := "h2|GET|/health|hdr=x-a:1"
	var probes atomic.Int32

	runMiss := func() {
		t.Helper()
		miss, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.HTTP2, CallShape: shape}, func(context.Context) (bool, error) {
			probes.Add(1)
			return false, nil
		})
		if err != nil || !miss {
			t.Fatalf("want miss=true err=nil, got miss=%v err=%v", miss, err)
		}
	}

	// Phase 1: app start (1 probe + 1 cache hit).
	runMiss()
	runMiss()
	if got := probes.Load(); got != 1 {
		t.Fatalf("app start: want 1 probe, got %d", got)
	}

	// Phase 2: open test-0 (must NOT reuse app-start miss).
	db.setPhase(false, false, "test-0")
	runMiss()
	runMiss()
	if got := probes.Load(); got != 2 {
		t.Fatalf("open test-0: want 2 probes, got %d", got)
	}

	// Phase 3: gap between tests (must NOT reuse test-0 or app-start miss).
	db.setPhase(true, false, "")
	runMiss()
	if got := probes.Load(); got != 3 {
		t.Fatalf("gap phase: want 3 probes, got %d", got)
	}

	// Next set (WhenRestaged + setGen++): cache emptied, probes fresh.
	db.fireRestage(2)
	db.setPhase(true, true, "")
	c, _ := startHerdCacheFor(db)
	c.mu.Lock()
	cachedAfterRestage := len(c.misses)
	c.mu.Unlock()
	if cachedAfterRestage != 0 {
		t.Fatalf("WhenRestaged must empty cached misses, still had %d", cachedAfterRestage)
	}
	runMiss()
	if got := probes.Load(); got != 4 {
		t.Fatalf("next set: want 4 probes, got %d", got)
	}

	// Non-kept generation (RestagedGeneration / ElsewhereGeneration) bypasses cache.
	db.mu.Lock()
	db.stageGen = ElsewhereGeneration
	db.mu.Unlock()
	runMiss()
	runMiss()
	if got := probes.Load(); got != 6 {
		t.Fatalf("non-kept ElsewhereGeneration must bypass cache (2 direct probes), got %d", got)
	}
}

func TestStartHerdMiss_ConcurrentMixedStorm_Race(t *testing.T) {
	db := newStubStartHerdDB()
	const workers = 64
	const iters = 25

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for it := 0; it < iters; it++ {
				ctx := context.Background()
				var cancel context.CancelFunc
				if (id+it)%11 == 0 {
					ctx, cancel = context.WithTimeout(ctx, 2*time.Millisecond)
				}
				shape := fmt.Sprintf("shape-%d", (id+it)%6)
				_, _ = RunStartHerdMiss(ctx, db, StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, func(pctx context.Context) (bool, error) {
					if pctx.Err() != nil {
						return false, pctx.Err()
					}
					if (id+it)%7 == 0 {
						return true, nil
					}
					return false, nil
				})
				if cancel != nil {
					cancel()
				}
				if id%16 == 0 && it%8 == 0 {
					InvalidateStartHerdMiss(db)
				}
				if id%24 == 0 && it%12 == 0 {
					db.fireRestage(uint64(it + 2))
				}
			}
		}(w)
	}
	wg.Wait()
}
