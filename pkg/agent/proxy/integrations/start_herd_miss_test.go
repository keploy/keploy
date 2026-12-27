package integrations

import (
	"context"
	"crypto/sha256"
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

func (s *stubStartHerdDB) HasFirstTestFired() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.beforeTest
}

func (s *stubStartHerdDB) CurrentTestWindow() (time.Time, time.Time) {
	return time.Time{}, time.Time{}
}

func (s *stubStartHerdDB) WindowRewinds() (uint64, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rewinds, time.Time{}
}

func (s *stubStartHerdDB) Keep(slot any, mk func() any) (any, bool) {
	s.mu.Lock()
	if v, ok := s.kept[slot]; ok {
		s.mu.Unlock()
		return v, true
	}
	s.mu.Unlock()
	v := mk()
	s.mu.Lock()
	if cur, ok := s.kept[slot]; ok {
		s.mu.Unlock()
		return cur, true
	}
	s.kept[slot] = v
	s.mu.Unlock()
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
			sharedMiss, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, func(context.Context) (StartHerdProbeResult, error) {
				probeCalls.Add(1)
				select {
				case leaderIn <- struct{}{}:
				default:
				}
				<-gate
				return StartHerdNothingThere, nil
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
		sharedMiss, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, func(context.Context) (StartHerdProbeResult, error) {
			probeCalls.Add(1)
			return StartHerdNothingThere, nil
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
			sharedMiss, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.Mongo, CallShape: foundShape}, func(context.Context) (StartHerdProbeResult, error) {
				if foundProbes.Add(1) == 1 {
					select {
					case foundLeaderIn <- struct{}{}:
					default:
					}
					<-foundGate
				}
				return StartHerdFound, nil
			})
			if err != nil {
				errs2 <- err
				return
			}
			if sharedMiss {
				errs2 <- errors.New("StartHerdFound must NEVER return sharedMiss=true")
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
		t.Fatalf("StartHerdFound must never share a recording: want %d independent probes, got %d", callers, got)
	}

	// One recording that fits (non-moving hit) + 199 misses: caller 1 gets the
	// 1 recording, caller 2 probes once and sees nothing left, and the
	// remaining 198 callers coalesce onto that single miss (2 probes total).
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
			sharedMiss, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.Mongo, CallShape: oneShape}, func(context.Context) (StartHerdProbeResult, error) {
				n := oneProbes.Add(1)
				if n == 1 {
					select {
					case oneLeaderIn <- struct{}{}:
					default:
					}
					<-oneGate
				}
				if oneLeft.Add(-1) >= 0 {
					return StartHerdFound, nil
				}
				time.Sleep(10 * time.Millisecond)
				return StartHerdNothingThere, nil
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
			shape := fmt.Sprintf("cmd=select|db=db%d|user=u%d|hdr=t%d", id%4, id, id)
			<-start
			sharedMiss, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.PostgresV2, CallShape: shape}, func(context.Context) (StartHerdProbeResult, error) {
				probeCalls.Add(1)
				if id == 77 {
					return StartHerdFound, nil
				}
				return StartHerdNothingThere, nil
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
		_, leaderErr = RunStartHerdMiss(leaderCtx, db, StartHerdMissKey{Kind: models.REDIS, CallShape: shape}, func(pctx context.Context) (StartHerdProbeResult, error) {
			totalProbes.Add(1)
			close(leaderStarted)
			<-pctx.Done()
			return StartHerdNothingThere, pctx.Err()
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
			sharedMiss, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.REDIS, CallShape: shape}, func(context.Context) (StartHerdProbeResult, error) {
				waiterProbes.Add(1)
				totalProbes.Add(1)
				time.Sleep(10 * time.Millisecond)
				return StartHerdNothingThere, nil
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

	// A single waiter cancelling does not affect the live leader.
	shape2 := "cmd=get|db=0|key=waiter-cancel"
	l2Start := make(chan struct{})
	l2Release := make(chan struct{})
	var l2Wg sync.WaitGroup
	l2Wg.Add(1)
	var l2Miss bool
	var l2Err error
	go func() {
		defer l2Wg.Done()
		l2Miss, l2Err = RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.REDIS, CallShape: shape2}, func(context.Context) (StartHerdProbeResult, error) {
			close(l2Start)
			<-l2Release
			return StartHerdNothingThere, nil
		})
	}()
	<-l2Start

	wCtx, wCancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		wCancel()
	}()
	if _, err := RunStartHerdMiss(wCtx, db, StartHerdMissKey{Kind: models.REDIS, CallShape: shape2}, func(context.Context) (StartHerdProbeResult, error) {
		t.Error("cancelled waiter must not run probe")
		return StartHerdNothingThere, nil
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
	// Subtest A: recording loaded while leader is mid-probe -> leader ALWAYS
	// returns its own finished miss once (never probes twice!) and MUST NOT
	// cache/share the stale miss, so the next caller finds the recording.
	t.Run("loaded_mid_probe_leader_returns_once_not_cached", func(t *testing.T) {
		db := newStubStartHerdDB()
		shape := "cmd=find|db=app|coll=loaded-mid"
		var hasRecording atomic.Bool
		var probes atomic.Int32

		sharedMiss, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, func(context.Context) (StartHerdProbeResult, error) {
			probes.Add(1)
			// Recording arrives in store while leader is scanning old state.
			hasRecording.Store(true)
			db.bumpLoad()
			return StartHerdNothingThere, nil
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !sharedMiss {
			t.Fatalf("leader must return its own finished miss (sharedMiss=true), got false")
		}
		if got := probes.Load(); got != 1 {
			t.Fatalf("leader must run probe AT MOST ONCE when snapshot moves mid-probe, got %d", got)
		}

		// Subsequent caller must NOT see a stale cached miss and must find the recording.
		sharedMiss2, err2 := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, func(context.Context) (StartHerdProbeResult, error) {
			probes.Add(1)
			if hasRecording.Load() {
				return StartHerdFound, nil
			}
			return StartHerdNothingThere, nil
		})
		if err2 != nil || sharedMiss2 || probes.Load() != 2 {
			t.Fatalf("next caller after mid-probe load must find recording: miss=%v err=%v probes=%d", sharedMiss2, err2, probes.Load())
		}
	})

	// Subtest B: recording loaded AFTER miss was cached -> bumpLoad empties/bypasses cache.
	t.Run("loaded_after_cached_miss", func(t *testing.T) {
		db := newStubStartHerdDB()
		shape := "cmd=find|db=app|coll=loaded-after"
		var hasRec atomic.Bool

		probe := func(context.Context) (StartHerdProbeResult, error) {
			if hasRec.Load() {
				return StartHerdFound, nil
			}
			return StartHerdNothingThere, nil
		}
		miss, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, probe)
		if err != nil || !miss {
			t.Fatalf("initial miss want true, got miss=%v err=%v", miss, err)
		}

		hasRec.Store(true)
		db.bumpLoad()

		miss2, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, probe)
		if err != nil || miss2 {
			t.Fatalf("after load want sharedMiss=false (found), got miss=%v err=%v", miss2, err)
		}
	})

	// Subtest C: recording given back (rewind OR explicit InvalidateStartHerdMiss) empties cache.
	t.Run("given_back_empties_cache", func(t *testing.T) {
		db := newStubStartHerdDB()
		shape := "cmd=query|db=app|sql=select-1"
		var available atomic.Bool
		probe := func(context.Context) (StartHerdProbeResult, error) {
			if available.Load() {
				return StartHerdFound, nil
			}
			return StartHerdNothingThere, nil
		}

		miss, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.PostgresV2, CallShape: shape}, probe)
		if err != nil || !miss {
			t.Fatalf("initial miss want true, got miss=%v err=%v", miss, err)
		}

		available.Store(true)
		InvalidateStartHerdMissKind(db, models.PostgresV2)
		miss2, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.PostgresV2, CallShape: shape}, probe)
		if err != nil || miss2 {
			t.Fatalf("after InvalidateStartHerdMissKind want found (sharedMiss=false), got miss=%v err=%v", miss2, err)
		}

		available.Store(false)
		miss3, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.PostgresV2, CallShape: shape}, probe)
		if err != nil || !miss3 {
			t.Fatalf("second miss want true, got miss=%v err=%v", miss3, err)
		}
		available.Store(true)
		db.bumpRewind()
		miss4, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.PostgresV2, CallShape: shape}, probe)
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
		miss, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.HTTP2, CallShape: shape}, func(context.Context) (StartHerdProbeResult, error) {
			probes.Add(1)
			return StartHerdNothingThere, nil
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

	// Phase 2: open test-0 -> NO sharing inside a test at all (2 direct probes).
	db.setPhase(false, false, "test-0")
	runMiss()
	runMiss()
	if got := probes.Load(); got != 3 {
		t.Fatalf("open test-0 must never share misses (2 direct probes): want 3 total, got %d", got)
	}

	// Phase 3: gap between tests (must NOT reuse app-start miss; caches within gap).
	db.setPhase(true, false, "")
	runMiss()
	runMiss()
	if got := probes.Load(); got != 4 {
		t.Fatalf("gap phase: want 4 probes, got %d", got)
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
	if got := probes.Load(); got != 5 {
		t.Fatalf("next set: want 5 probes, got %d", got)
	}

	// Non-kept generation (RestagedGeneration / ElsewhereGeneration) bypasses cache.
	db.mu.Lock()
	db.stageGen = ElsewhereGeneration
	db.mu.Unlock()
	runMiss()
	runMiss()
	if got := probes.Load(); got != 7 {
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
				_, _ = RunStartHerdMiss(ctx, db, StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, func(pctx context.Context) (StartHerdProbeResult, error) {
					if pctx.Err() != nil {
						return StartHerdNothingThere, pctx.Err()
					}
					switch (id + it) % 9 {
					case 0:
						return StartHerdFound, nil
					case 1:
						return StartHerdNothingThereDoNotShare, nil
					default:
						return StartHerdNothingThere, nil
					}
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

// TestStartHerdMiss_MidCommitInvalidationRace_NoStaleStoreOrRegression exercises
// the window between a leader confirming after==snap and acquiring c.mu in
// defer: a concurrent InvalidateStartHerdMiss (plus a newer-gen miss) must NOT
// let the stale leader regress invSeq, wipe the newer miss, or store a stale
// miss for waiters, while the leader still returns its own finished miss once.
func TestStartHerdMiss_MidCommitInvalidationRace_NoStaleStoreOrRegression(t *testing.T) {
	db := newStubStartHerdDB()
	keyA := StartHerdMissKey{Kind: models.Mongo, CallShape: "db=shop|col=orders|op=find|a"}
	keyB := StartHerdMissKey{Kind: models.Mongo, CallShape: "db=shop|col=orders|op=find|b"}

	var recordAvailable atomic.Bool
	var leaderProbes atomic.Int32
	var waiterProbes atomic.Int32
	inProbe := make(chan struct{})
	releaseProbe := make(chan struct{})
	var hookFired atomic.Bool

	c, _ := startHerdCacheFor(db)
	c.mu.Lock()
	c.beforeCommit = func(k StartHerdMissKey) {
		if k == keyA && hookFired.CompareAndSwap(false, true) {
			recordAvailable.Store(true)
			InvalidateStartHerdMiss(db)
			missB, errB := RunStartHerdMiss(context.Background(), db, keyB, func(context.Context) (StartHerdProbeResult, error) {
				return StartHerdNothingThere, nil
			})
			if errB != nil || !missB {
				t.Errorf("fresh missB during hook failed: miss=%v err=%v", missB, errB)
			}
		}
	}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.beforeCommit = nil
		c.mu.Unlock()
	}()

	var wg sync.WaitGroup
	wg.Add(2)

	var leaderMiss bool
	var leaderErr error
	go func() {
		defer wg.Done()
		leaderMiss, leaderErr = RunStartHerdMiss(context.Background(), db, keyA, func(context.Context) (StartHerdProbeResult, error) {
			leaderProbes.Add(1)
			close(inProbe)
			<-releaseProbe
			return StartHerdNothingThere, nil
		})
	}()

	<-inProbe
	var waiterMiss bool
	var waiterErr error
	go func() {
		defer wg.Done()
		waiterMiss, waiterErr = RunStartHerdMiss(context.Background(), db, keyA, func(context.Context) (StartHerdProbeResult, error) {
			waiterProbes.Add(1)
			if recordAvailable.Load() {
				return StartHerdFound, nil
			}
			return StartHerdNothingThere, nil
		})
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		n := len(c.inFlight)
		c.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(10 * time.Millisecond)
	close(releaseProbe)
	wg.Wait()

	if leaderErr != nil || waiterErr != nil {
		t.Fatalf("unexpected errors: leaderErr=%v waiterErr=%v", leaderErr, waiterErr)
	}
	// Leader returns its own finished miss once without probing again; waiter
	// does NOT receive a stale cached miss and sees the newly loaded recording.
	if !leaderMiss || leaderProbes.Load() != 1 {
		t.Fatalf("leader must return its own finished miss once: miss=%v probes=%d", leaderMiss, leaderProbes.Load())
	}
	if waiterMiss || waiterProbes.Load() != 1 {
		t.Fatalf("waiter must probe and find newly loaded recording: miss=%v probes=%d", waiterMiss, waiterProbes.Load())
	}

	// keyB's newer-generation miss must NOT be wiped by the stale leader.
	var probesB atomic.Int32
	missB2, errB2 := RunStartHerdMiss(context.Background(), db, keyB, func(context.Context) (StartHerdProbeResult, error) {
		probesB.Add(1)
		return StartHerdNothingThere, nil
	})
	if errB2 != nil || !missB2 || probesB.Load() != 0 {
		t.Fatalf("newer-gen keyB miss was wiped! miss=%v err=%v probes=%d", missB2, errB2, probesB.Load())
	}
	c.mu.Lock()
	gotInv := c.invSeq
	c.mu.Unlock()
	if gotInv < 1 {
		t.Fatalf("invSeq regressed: got %d, want >= 1", gotInv)
	}
}

type unheldStubWrapper struct {
	*stubStartHerdDB
	why string
}

func (u *unheldStubWrapper) Unheld() string           { return u.why }
func (u *unheldStubWrapper) RootMockMemDb() MockMemDb { return u.stubStartHerdDB }

type goneStubWrapper struct {
	*stubStartHerdDB
	why string
}

func (g *goneStubWrapper) CallViewGoneWhy() string  { return g.why }
func (g *goneStubWrapper) RootMockMemDb() MockMemDb { return g.stubStartHerdDB }

func TestStartHerdMiss_UnheldFailClosedView_NeverPoisonsSharedCache(t *testing.T) {
	root := newStubStartHerdDB()
	key := StartHerdMissKey{Kind: models.Mongo, CallShape: "db=prod|col=users|op=find"}

	unheld := &unheldStubWrapper{stubStartHerdDB: root, why: UnheldNote}
	var unheldProbes atomic.Int32
	for i := 0; i < 2; i++ {
		miss, err := RunStartHerdMiss(context.Background(), unheld, key, func(context.Context) (StartHerdProbeResult, error) {
			unheldProbes.Add(1)
			return StartHerdNothingThere, nil
		})
		if err != nil || !miss {
			t.Fatalf("unheld call %d: want miss=true err=nil, got miss=%v err=%v", i, miss, err)
		}
	}
	if unheldProbes.Load() != 2 {
		t.Fatalf("unheld view must bypass cache (2 direct probes), got %d", unheldProbes.Load())
	}

	gone := &goneStubWrapper{stubStartHerdDB: root, why: "view moved"}
	var goneProbes atomic.Int32
	miss, err := RunStartHerdMiss(context.Background(), gone, key, func(context.Context) (StartHerdProbeResult, error) {
		goneProbes.Add(1)
		return StartHerdNothingThere, nil
	})
	if err != nil || !miss || goneProbes.Load() != 1 {
		t.Fatalf("gone view must bypass cache: miss=%v err=%v probes=%d", miss, err, goneProbes.Load())
	}

	var realProbes atomic.Int32
	miss, err = RunStartHerdMiss(context.Background(), root, key, func(context.Context) (StartHerdProbeResult, error) {
		realProbes.Add(1)
		return StartHerdFound, nil
	})
	if err != nil || miss || realProbes.Load() != 1 {
		t.Fatalf("real held caller was poisoned! miss=%v err=%v probes=%d", miss, err, realProbes.Load())
	}
}

func TestStartHerdMiss_InvalidateKind_PreservesOtherKindsWithZeroDeadKeys(t *testing.T) {
	db := newStubStartHerdDB()
	mongoKey := StartHerdMissKey{Kind: models.Mongo, CallShape: "db=app|col=items|find"}
	pgKey := StartHerdMissKey{Kind: models.PostgresV2, CallShape: "db=app|user=svc|SELECT 1"}

	var mongoProbes, pgProbes atomic.Int32
	for _, tc := range []struct {
		key    StartHerdMissKey
		probes *atomic.Int32
	}{
		{mongoKey, &mongoProbes},
		{pgKey, &pgProbes},
	} {
		miss, err := RunStartHerdMiss(context.Background(), db, tc.key, func(context.Context) (StartHerdProbeResult, error) {
			tc.probes.Add(1)
			return StartHerdNothingThere, nil
		})
		if err != nil || !miss {
			t.Fatalf("seed %v failed: miss=%v err=%v", tc.key.Kind, miss, err)
		}
	}

	InvalidateStartHerdMissKind(db, models.Mongo)

	c, _ := startHerdCacheFor(db)
	c.mu.Lock()
	cacheLen := len(c.misses)
	c.mu.Unlock()
	if cacheLen != 1 {
		t.Fatalf("want exactly 1 live miss entry (PostgresV2), got %d", cacheLen)
	}

	miss, err := RunStartHerdMiss(context.Background(), db, pgKey, func(context.Context) (StartHerdProbeResult, error) {
		pgProbes.Add(1)
		return StartHerdNothingThere, nil
	})
	if err != nil || !miss || pgProbes.Load() != 1 {
		t.Fatalf("PostgresV2 should stay cached after Mongo invalidation: miss=%v err=%v probes=%d", miss, err, pgProbes.Load())
	}

	miss, err = RunStartHerdMiss(context.Background(), db, mongoKey, func(context.Context) (StartHerdProbeResult, error) {
		mongoProbes.Add(1)
		return StartHerdFound, nil
	})
	if err != nil || miss || mongoProbes.Load() != 2 {
		t.Fatalf("Mongo must re-probe after kind invalidation: miss=%v err=%v probes=%d", miss, err, mongoProbes.Load())
	}
}

type thinNoRewindWrapper struct {
	MockMemDb
	root *stubStartHerdDB
}

func (w *thinNoRewindWrapper) RecordedSetGen() uint64    { return w.root.RecordedSetGen() }
func (w *thinNoRewindWrapper) StagingGeneration() uint64 { return w.root.StagingGeneration() }
func (w *thinNoRewindWrapper) StagingGenerationByKind(k models.Kind) uint64 {
	return w.root.StagingGenerationByKind(k)
}
func (w *thinNoRewindWrapper) OutsidePoolRevision(k models.Kind) uint64 {
	return w.root.OutsidePoolRevision(k)
}
func (w *thinNoRewindWrapper) OutsideTestView() (bool, bool)      { return w.root.OutsideTestView() }
func (w *thinNoRewindWrapper) MarkCallRound() CallRound           { return w.root.MarkCallRound() }
func (w *thinNoRewindWrapper) SequenceView() (SequenceView, bool) { return w.root.SequenceView() }
func (w *thinNoRewindWrapper) HasFirstTestFired() bool            { return w.root.HasFirstTestFired() }
func (w *thinNoRewindWrapper) CurrentTestWindow() (time.Time, time.Time) {
	return w.root.CurrentTestWindow()
}
func (w *thinNoRewindWrapper) RootMockMemDb() MockMemDb { return w.root }

func TestStartHerdMiss_WindowRewindsRootFallback_EmptiesCache(t *testing.T) {
	root := newStubStartHerdDB()
	wrap := &thinNoRewindWrapper{root: root}
	key := StartHerdMissKey{Kind: models.REDIS, CallShape: "db=0|cmd=GET|k=cfg"}

	var probes atomic.Int32
	miss, err := RunStartHerdMiss(context.Background(), wrap, key, func(context.Context) (StartHerdProbeResult, error) {
		probes.Add(1)
		return StartHerdNothingThere, nil
	})
	if err != nil || !miss || probes.Load() != 1 {
		t.Fatalf("initial probe failed: miss=%v err=%v probes=%d", miss, err, probes.Load())
	}

	root.bumpRewind()

	miss, err = RunStartHerdMiss(context.Background(), wrap, key, func(context.Context) (StartHerdProbeResult, error) {
		probes.Add(1)
		return StartHerdFound, nil
	})
	if err != nil || miss || probes.Load() != 2 {
		t.Fatalf("root WindowRewinds bump must invalidate through thin wrapper: miss=%v err=%v probes=%d", miss, err, probes.Load())
	}
}

func TestStartHerdMiss_ShapeDiffersOnlyInLoginDatabaseOrTenant_NeverShares(t *testing.T) {
	cases := []struct {
		name   string
		kind   models.Kind
		shapeA string
		shapeB string
	}{
		{
			name:   "login_only",
			kind:   models.PostgresV2,
			shapeA: "login=alice|db=orders|tenant=acme|sql=SELECT id FROM items",
			shapeB: "login=bob|db=orders|tenant=acme|sql=SELECT id FROM items",
		},
		{
			name:   "database_only",
			kind:   models.Mongo,
			shapeA: "login=svc|db=orders_a|tenant=acme|col=items|op=find",
			shapeB: "login=svc|db=orders_b|tenant=acme|col=items|op=find",
		},
		{
			name:   "tenant_only",
			kind:   models.HTTP,
			shapeA: "login=svc|db=default|tenant=tenant-1|method=GET|path=/v1/cfg",
			shapeB: "login=svc|db=default|tenant=tenant-2|method=GET|path=/v1/cfg",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := newStubStartHerdDB()
			var probesA, probesB atomic.Int32

			missA, errA := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: tc.kind, CallShape: tc.shapeA}, func(context.Context) (StartHerdProbeResult, error) {
				probesA.Add(1)
				return StartHerdNothingThere, nil
			})
			if errA != nil || !missA || probesA.Load() != 1 {
				t.Fatalf("caller A miss failed: miss=%v err=%v probes=%d", missA, errA, probesA.Load())
			}

			missB, errB := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: tc.kind, CallShape: tc.shapeB}, func(context.Context) (StartHerdProbeResult, error) {
				probesB.Add(1)
				return StartHerdFound, nil
			})
			if errB != nil || missB || probesB.Load() != 1 {
				t.Fatalf("caller B shared caller A's miss! miss=%v err=%v probes=%d", missB, errB, probesB.Load())
			}
		})
	}
}

func TestStartHerdMiss_PanickingLeader_HandsOverWithoutDeadlock(t *testing.T) {
	db := newStubStartHerdDB()
	key := StartHerdMissKey{Kind: models.HTTP2, CallShape: "GET|/v2/health"}

	leaderEntered := make(chan struct{})
	releasePanic := make(chan struct{})

	var wg sync.WaitGroup
	wg.Add(2)

	var panicCaught atomic.Bool
	go func() {
		defer wg.Done()
		defer func() {
			if r := recover(); r != nil {
				panicCaught.Store(true)
			}
		}()
		_, _ = RunStartHerdMiss(context.Background(), db, key, func(context.Context) (StartHerdProbeResult, error) {
			close(leaderEntered)
			<-releasePanic
			panic("boom in leader probe")
		})
	}()

	<-leaderEntered
	var waiterProbes atomic.Int32
	var waiterMiss bool
	var waiterErr error
	go func() {
		defer wg.Done()
		waiterMiss, waiterErr = RunStartHerdMiss(context.Background(), db, key, func(context.Context) (StartHerdProbeResult, error) {
			waiterProbes.Add(1)
			return StartHerdNothingThere, nil
		})
	}()

	time.Sleep(15 * time.Millisecond)
	close(releasePanic)

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("deadlock: waiter hung after leader panicked")
	}

	if !panicCaught.Load() {
		t.Fatalf("expected leader panic to propagate to leader")
	}
	if waiterErr != nil || !waiterMiss || waiterProbes.Load() != 1 {
		t.Fatalf("waiter handover after panic failed: miss=%v err=%v probes=%d", waiterMiss, waiterErr, waiterProbes.Load())
	}
}

type stubNonExactDB struct {
	MockMemDb
	mu         sync.Mutex
	setGen     uint64
	stageGen   uint64
	outsideRev uint64
	active     bool
	firstFired bool
	winStart   time.Time
	winEnd     time.Time
	kept       map[any]any
	restaged   map[any]func()
}

func (s *stubNonExactDB) RecordedSetGen() uint64 { s.mu.Lock(); defer s.mu.Unlock(); return s.setGen }
func (s *stubNonExactDB) StagingGeneration() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stageGen
}
func (s *stubNonExactDB) StagingGenerationByKind(models.Kind) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stageGen
}
func (s *stubNonExactDB) MockSpent(string) bool { return false }
func (s *stubNonExactDB) OutsidePoolRevision(models.Kind) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.outsideRev
}
func (s *stubNonExactDB) IsTestWindowActive() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.active }
func (s *stubNonExactDB) HasFirstTestFired() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.firstFired
}
func (s *stubNonExactDB) CurrentTestWindow() (time.Time, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.winStart, s.winEnd
}
func (s *stubNonExactDB) Keep(slot any, mk func() any) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.kept == nil {
		s.kept = make(map[any]any)
	}
	if v, ok := s.kept[slot]; ok {
		return v, true
	}
	v := mk()
	s.kept[slot] = v
	return v, true
}
func (s *stubNonExactDB) WhenRestaged(slot any, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.restaged == nil {
		s.restaged = make(map[any]func())
	}
	s.restaged[slot] = release
}

// TestStartHerdMiss_NonExactPhaseIsolation_NoInTestSharing verifies that in
// legacy non-exact mode (no SequenceView), appStart and gap share independently
// while any active test window never shares.
func TestStartHerdMiss_NonExactPhaseIsolation_NoInTestSharing(t *testing.T) {
	db := &stubNonExactDB{setGen: 1, stageGen: 1, outsideRev: 1}
	key := StartHerdMissKey{Kind: models.HTTP, CallShape: "GET|/legacy"}
	var probes atomic.Int32
	run := func() {
		miss, err := RunStartHerdMiss(context.Background(), db, key, func(context.Context) (StartHerdProbeResult, error) {
			probes.Add(1)
			return StartHerdNothingThere, nil
		})
		if err != nil || !miss {
			t.Fatalf("unexpected result: miss=%v err=%v", miss, err)
		}
	}

	// 1) appStart (!active && !firstFired): 1 probe + 1 cache hit.
	run()
	run()
	if probes.Load() != 1 {
		t.Fatalf("non-exact appStart: want 1 probe, got %d", probes.Load())
	}

	// 2) gap (!active && firstFired): must NOT share appStart miss; caches within gap.
	db.mu.Lock()
	db.firstFired = true
	db.mu.Unlock()
	run()
	run()
	if probes.Load() != 2 {
		t.Fatalf("non-exact gap: want 2 probes, got %d", probes.Load())
	}

	// 3) inTest (active == true): NO sharing inside a test at all!
	t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	db.mu.Lock()
	db.active = true
	db.winStart = t0
	db.winEnd = t0.Add(time.Second)
	db.mu.Unlock()
	run()
	run()
	if probes.Load() != 4 {
		t.Fatalf("non-exact in-test must never share (2 direct probes), got %d", probes.Load())
	}
}

func TestStartHerdMiss_FoundWithConcurrentCtxCancel_PreservesFound(t *testing.T) {
	db := newStubStartHerdDB()
	key := StartHerdMissKey{Kind: models.Mongo, CallShape: "db=app|col=orders|find"}

	ctx, cancel := context.WithCancel(context.Background())
	miss, err := RunStartHerdMiss(ctx, db, key, func(context.Context) (StartHerdProbeResult, error) {
		cancel()
		return StartHerdFound, nil
	})
	if err != nil || miss {
		t.Fatalf("found recording with concurrent ctx cancel must return (false, nil), got miss=%v err=%v", miss, err)
	}
}

// TestStartHerdMiss_AlwaysSHA256AndPrunesOldPhase verifies that EVERY CallShape
// (short or large) is stored exclusively as its 32-byte SHA-256 digest and old
// phase entries are pruned on phase transition.
func TestStartHerdMiss_AlwaysSHA256AndPrunesOldPhase(t *testing.T) {
	db := newStubStartHerdDB()
	secretShape := "login=alice|pass=s3cr3t|GET|/v1/private"
	wantDigest := sha256.Sum256([]byte(secretShape))

	var probesA atomic.Int32
	for i := 0; i < 2; i++ {
		miss, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.HTTP, CallShape: secretShape}, func(context.Context) (StartHerdProbeResult, error) {
			probesA.Add(1)
			return StartHerdNothingThere, nil
		})
		if err != nil || !miss {
			t.Fatalf("secretShape iter %d failed: miss=%v err=%v", i, miss, err)
		}
	}
	if probesA.Load() != 1 {
		t.Fatalf("secretShape must coalesce to 1 probe, got %d", probesA.Load())
	}

	c, _ := startHerdCacheFor(db)
	c.mu.Lock()
	if len(c.misses) != 1 {
		c.mu.Unlock()
		t.Fatalf("expected 1 miss entry, got %d", len(c.misses))
	}
	for k := range c.misses {
		if k.shape != wantDigest {
			c.mu.Unlock()
			t.Fatalf("expected SHA-256 digest %x, got %x", wantDigest, k.shape)
		}
	}
	c.mu.Unlock()

	// Move from app-start to gap phase: old app-start entry must be pruned.
	db.setPhase(true, false, "")
	missGap, errGap := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.HTTP, CallShape: "GET|/gap-only"}, func(context.Context) (StartHerdProbeResult, error) {
		return StartHerdNothingThere, nil
	})
	if errGap != nil || !missGap {
		t.Fatalf("gap miss failed: miss=%v err=%v", missGap, errGap)
	}
	c.mu.Lock()
	for k := range c.misses {
		if k.snap.phase != startHerdPhaseGap {
			c.mu.Unlock()
			t.Fatalf("stale app-start entry survived phase transition into gap: %+v", k.snap)
		}
	}
	c.mu.Unlock()
}

// TestStartHerdMiss_DoNotShareResult_NeverCachesAndReleasesWaiters verifies
// StartHerdNothingThereDoNotShare (and zero-value fail-safe) never caches a
// miss, never retries the leader, and releases waiters to run their own probe.
func TestStartHerdMiss_DoNotShareResult_NeverCachesAndReleasesWaiters(t *testing.T) {
	for _, tc := range []struct {
		name string
		res  StartHerdProbeResult
	}{
		{"explicit_do_not_share", StartHerdNothingThereDoNotShare},
		{"zero_value_fails_safe", StartHerdProbeResult(0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newStubStartHerdDB()
			key := StartHerdMissKey{Kind: models.HTTP, CallShape: "POST|/jobs/claim|" + tc.name}

			leaderIn := make(chan struct{})
			releaseLeader := make(chan struct{})
			var probes atomic.Int32

			var wg sync.WaitGroup
			wg.Add(2)
			var m1, m2 bool
			var e1, e2 error
			go func() {
				defer wg.Done()
				m1, e1 = RunStartHerdMiss(context.Background(), db, key, func(context.Context) (StartHerdProbeResult, error) {
					probes.Add(1)
					close(leaderIn)
					<-releaseLeader
					return tc.res, nil
				})
			}()
			<-leaderIn
			go func() {
				defer wg.Done()
				m2, e2 = RunStartHerdMiss(context.Background(), db, key, func(context.Context) (StartHerdProbeResult, error) {
					probes.Add(1)
					return StartHerdFound, nil
				})
			}()
			time.Sleep(15 * time.Millisecond)
			close(releaseLeader)
			wg.Wait()

			if e1 != nil || !m1 {
				t.Fatalf("leader expected (true, nil), got (%v, %v)", m1, e1)
			}
			if e2 != nil || m2 {
				t.Fatalf("waiter expected (false, nil) via own probe, got (%v, %v)", m2, e2)
			}
			if probes.Load() != 2 {
				t.Fatalf("expected 2 probes (leader + waiter), got %d", probes.Load())
			}
		})
	}
}

// TestStartHerdMiss_LeaderTakeoverOnTimeout_TotalDeadline_AndHangingFlight
// verifies the takeover cap, total caller deadline, hanging-flight eviction,
// miss-map re-check + direct-probe commit, and pre-wait round check.
func TestStartHerdMiss_LeaderTakeoverOnTimeout_TotalDeadline_AndHangingFlight(t *testing.T) {
	if defaultStartHerdWaitCap != 1*time.Second {
		t.Fatalf("defaultStartHerdWaitCap = %v, want 1s", defaultStartHerdWaitCap)
	}
	if defaultStartHerdTotalCap != 2*time.Second {
		t.Fatalf("defaultStartHerdTotalCap = %v, want 2s", defaultStartHerdTotalCap)
	}

	t.Run("slow_leader_over_wait_cap_one_waiter_takes_over_rest_wait_on", func(t *testing.T) {
		origWait, origTotal := startHerdWaitCap, startHerdTotalCap
		startHerdWaitCap = 45 * time.Millisecond
		startHerdTotalCap = 800 * time.Millisecond
		defer func() {
			startHerdWaitCap = origWait
			startHerdTotalCap = origTotal
		}()

		db := newStubStartHerdDB()
		key := StartHerdMissKey{Kind: models.Mongo, CallShape: "db=app|col=slow30k|find"}

		const callers = 25
		var probes atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make(chan error, callers)
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				miss, err := RunStartHerdMiss(context.Background(), db, key, func(context.Context) (StartHerdProbeResult, error) {
					n := probes.Add(1)
					if n == 1 {
						time.Sleep(110 * time.Millisecond)
					} else {
						time.Sleep(180 * time.Millisecond)
					}
					return StartHerdNothingThere, nil
				})
				if err != nil {
					errs <- err
					return
				}
				if !miss {
					errs <- fmt.Errorf("expected miss=true")
				}
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		if got := probes.Load(); got < 2 || got > 3 {
			t.Fatalf("slow leader over waitCap must trigger takeover (2..3 probes), not thundering herd; got %d", got)
		}
	})

	t.Run("hanging_flight_older_than_cap_not_waited_for_by_new_callers", func(t *testing.T) {
		origWait, origTotal := startHerdWaitCap, startHerdTotalCap
		startHerdWaitCap = 50 * time.Millisecond
		startHerdTotalCap = 500 * time.Millisecond
		defer func() {
			startHerdWaitCap = origWait
			startHerdTotalCap = origTotal
		}()

		db := newStubStartHerdDB()
		key := StartHerdMissKey{Kind: models.Mongo, CallShape: "db=app|col=hung|find"}

		leaderIn := make(chan struct{})
		releaseHang := make(chan struct{})
		var leaderWg sync.WaitGroup
		leaderWg.Add(1)
		go func() {
			defer leaderWg.Done()
			_, _ = RunStartHerdMiss(context.Background(), db, key, func(context.Context) (StartHerdProbeResult, error) {
				close(leaderIn)
				<-releaseHang
				return StartHerdNothingThere, nil
			})
		}()
		<-leaderIn
		// Let the hanging flight age past startHerdWaitCap.
		time.Sleep(70 * time.Millisecond)

		var probes atomic.Int32
		t0 := time.Now()
		miss, err := RunStartHerdMiss(context.Background(), db, key, func(context.Context) (StartHerdProbeResult, error) {
			probes.Add(1)
			return StartHerdNothingThere, nil
		})
		elapsed := time.Since(t0)
		if err != nil || !miss || probes.Load() != 1 {
			close(releaseHang)
			leaderWg.Wait()
			t.Fatalf("new caller behind aged hanging flight must take over and return miss: miss=%v err=%v probes=%d", miss, err, probes.Load())
		}
		if elapsed > 35*time.Millisecond {
			close(releaseHang)
			leaderWg.Wait()
			t.Fatalf("new caller behind aged hanging flight must not wait another cap; elapsed=%v", elapsed)
		}

		// Subsequent caller hits the cached miss stored by the takeover leader.
		miss2, err2 := RunStartHerdMiss(context.Background(), db, key, func(context.Context) (StartHerdProbeResult, error) {
			probes.Add(1)
			return StartHerdFound, nil
		})
		close(releaseHang)
		leaderWg.Wait()
		if err2 != nil || !miss2 || probes.Load() != 1 {
			t.Fatalf("subsequent caller must hit cached miss from takeover leader: miss=%v err=%v probes=%d", miss2, err2, probes.Load())
		}
	})

	t.Run("total_deadline_direct_probe_commits_miss_and_prewait_round_limit", func(t *testing.T) {
		origWait, origTotal := startHerdWaitCap, startHerdTotalCap
		startHerdWaitCap = 30 * time.Millisecond
		startHerdTotalCap = 75 * time.Millisecond
		defer func() {
			startHerdWaitCap = origWait
			startHerdTotalCap = origTotal
		}()

		db := newStubStartHerdDB()
		key := StartHerdMissKey{Kind: models.Mongo, CallShape: "db=app|col=deadline|find"}

		// Leader 1 hangs, Waiter 2 takes over at 30ms and hangs, Waiter 3
		// takes over at 60ms and hangs; Waiter 4 hits totalDeadline at 75ms,
		// runs a direct probe returning NothingThere, and stores it in misses.
		releaseAll := make(chan struct{})
		var hangWg sync.WaitGroup
		var directRan atomic.Bool
		var totalProbes atomic.Int32

		start := make(chan struct{})
		doneDirect := make(chan error, 4)
		for i := 0; i < 4; i++ {
			hangWg.Add(1)
			go func() {
				defer hangWg.Done()
				<-start
				var ranDirect bool
				miss, err := RunStartHerdMiss(context.Background(), db, key, func(context.Context) (StartHerdProbeResult, error) {
					n := totalProbes.Add(1)
					if n <= 3 {
						<-releaseAll
						return StartHerdNothingThereDoNotShare, nil
					}
					ranDirect = true
					directRan.Store(true)
					return StartHerdNothingThere, nil
				})
				if ranDirect {
					if err != nil || !miss {
						doneDirect <- fmt.Errorf("expected miss=true err=nil, got miss=%v err=%v", miss, err)
					} else {
						doneDirect <- nil
					}
				}
			}()
		}
		close(start)

		select {
		case err := <-doneDirect:
			if err != nil {
				close(releaseAll)
				hangWg.Wait()
				t.Fatal(err)
			}
		case <-time.After(1 * time.Second):
			close(releaseAll)
			hangWg.Wait()
			t.Fatal("timed out waiting for totalDeadline caller")
		}

		if !directRan.Load() {
			close(releaseAll)
			hangWg.Wait()
			t.Fatal("expected totalDeadline caller to run direct probe")
		}
		// Clean direct NothingThere under unchanged snapshot must be stored so
		// the next caller hits the miss cache with 0 extra probes.
		before := totalProbes.Load()
		missAfter, errAfter := RunStartHerdMiss(context.Background(), db, key, func(context.Context) (StartHerdProbeResult, error) {
			totalProbes.Add(1)
			return StartHerdFound, nil
		})
		close(releaseAll)
		hangWg.Wait()
		if errAfter != nil || !missAfter || totalProbes.Load() != before {
			t.Fatalf("direct probe clean miss must be cached for subsequent caller: miss=%v err=%v probes=%d->%d", missAfter, errAfter, before, totalProbes.Load())
		}
	})

	t.Run("handover_round_count_checked_before_waiting_at_most_two_waits", func(t *testing.T) {
		origWait, origTotal := startHerdWaitCap, startHerdTotalCap
		startHerdWaitCap = 200 * time.Millisecond
		startHerdTotalCap = 2 * time.Second
		defer func() {
			startHerdWaitCap = origWait
			startHerdTotalCap = origTotal
		}()

		db := newStubStartHerdDB()
		key := StartHerdMissKey{Kind: models.Mongo, CallShape: "db=app|col=rounds|find"}

		// Run 2 handover leaders back-to-back, then hold leader 3 open: the
		// waiter must park at most maxStartHerdWaiterRounds (2) times and run
		// its own probe immediately on round 3 without parking a 3rd time.
		c, _ := startHerdCacheFor(db)
		snap1, ok := startHerdSnapshotOf(db, db, key.Kind, c)
		if !ok {
			t.Fatal("expected valid snapshot")
		}
		shapeHash := sha256.Sum256([]byte(key.CallShape))
		ck1 := startHerdCacheKey{snap: snap1, kind: key.Kind, shape: shapeHash}
		f1 := &startHerdFlight{startedAt: time.Now(), done: make(chan struct{}), missReady: make(chan struct{})}
		c.mu.Lock()
		c.inFlight = map[startHerdCacheKey]*startHerdFlight{ck1: f1}
		c.mu.Unlock()

		var waiterProbes atomic.Int32
		waiterDone := make(chan struct{})
		go func() {
			defer close(waiterDone)
			_, _ = RunStartHerdMiss(context.Background(), db, key, func(context.Context) (StartHerdProbeResult, error) {
				waiterProbes.Add(1)
				return StartHerdNothingThere, nil
			})
		}()

		// Give waiter time to park on f1 (wait #1), then release f1 as Handover
		// with f2 already installed on the next stageGen (wait #2).
		time.Sleep(15 * time.Millisecond)
		db.mu.Lock()
		db.stageGen++
		db.mu.Unlock()
		snap2, _ := startHerdSnapshotOf(db, db, key.Kind, c)
		ck2 := startHerdCacheKey{snap: snap2, kind: key.Kind, shape: shapeHash}
		f2 := &startHerdFlight{startedAt: time.Now(), done: make(chan struct{}), missReady: make(chan struct{})}
		c.mu.Lock()
		c.inFlight[ck2] = f2
		delete(c.inFlight, ck1)
		f1.outcome = startHerdHandover
		c.mu.Unlock()
		close(f1.done)

		// Give waiter time to park on f2 (wait #2), then release f2 as Handover
		// with f3 held open forever on stageGen+2: waiter must NOT park a 3rd time!
		time.Sleep(15 * time.Millisecond)
		db.mu.Lock()
		db.stageGen++
		db.mu.Unlock()
		snap3, _ := startHerdSnapshotOf(db, db, key.Kind, c)
		ck3 := startHerdCacheKey{snap: snap3, kind: key.Kind, shape: shapeHash}
		f3 := &startHerdFlight{startedAt: time.Now(), done: make(chan struct{}), missReady: make(chan struct{})}
		c.mu.Lock()
		c.inFlight[ck3] = f3
		delete(c.inFlight, ck2)
		f2.outcome = startHerdHandover
		c.mu.Unlock()
		close(f2.done)

		select {
		case <-waiterDone:
		case <-time.After(120 * time.Millisecond):
			t.Fatal("waiter parked a 3rd time instead of checking round limit before waiting")
		}
		if waiterProbes.Load() != 1 {
			t.Fatalf("expected waiter to run its own probe after 2 handover waits, got %d", waiterProbes.Load())
		}
	})
}

// TestStartHerdProbeResultFromPauseDecision_AllActionsAndReasons verifies that
// EVERY OutsidePauseRefuseEarlierUnused refusal (including with empty TickedOff)
// maps to StartHerdNothingThereDoNotShare and is never cached.
func TestStartHerdProbeResultFromPauseDecision_AllActionsAndReasons(t *testing.T) {
	mk := &models.Mock{Name: "m-1"}
	cases := []struct {
		name string
		dec  OutsidePauseDecision[*models.Mock]
		want StartHerdProbeResult
	}{
		{"serve_non_nil", OutsidePauseDecision[*models.Mock]{Action: OutsidePauseServe, Mock: mk}, StartHerdFound},
		{"serve_nil_mock_fail_closed", OutsidePauseDecision[*models.Mock]{Action: OutsidePauseServe}, StartHerdNothingThereDoNotShare},
		{"earlier_unused_with_tickoff", OutsidePauseDecision[*models.Mock]{Action: OutsidePauseRefuse, Reason: OutsidePauseRefuseEarlierUnused, TickedOff: "r1"}, StartHerdNothingThereDoNotShare},
		{"earlier_unused_empty_tickoff", OutsidePauseDecision[*models.Mock]{Action: OutsidePauseRefuse, Reason: OutsidePauseRefuseEarlierUnused, TickedOff: ""}, StartHerdNothingThereDoNotShare},
		{"all_used_shareable", OutsidePauseDecision[*models.Mock]{Action: OutsidePauseRefuse, Reason: OutsidePauseRefuseAllUsed}, StartHerdNothingThere},
		{"no_present_pause_shareable", OutsidePauseDecision[*models.Mock]{Action: OutsidePauseRefuse, Reason: OutsidePauseRefuseNoPresentPause}, StartHerdNothingThere},
		{"in_open_test_fail_closed", OutsidePauseDecision[*models.Mock]{Action: OutsidePauseRefuse, Reason: OutsidePauseRefuseInOpenTestDisallowed}, StartHerdNothingThereDoNotShare},
		{"as_today_fail_closed", OutsidePauseDecision[*models.Mock]{Action: OutsidePauseAsToday}, StartHerdNothingThereDoNotShare},
		{"fallback_released_fail_closed", OutsidePauseDecision[*models.Mock]{Action: OutsidePauseFallbackReleased}, StartHerdNothingThereDoNotShare},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := StartHerdProbeResultFromPauseDecision(tc.dec); got != tc.want {
				t.Fatalf("StartHerdProbeResultFromPauseDecision(%+v) = %v, want %v", tc.dec, got, tc.want)
			}
		})
	}

	// Verify EarlierUnused with empty TickedOff is never cached by RunStartHerdMiss.
	db := newStubStartHerdDB()
	key := StartHerdMissKey{Kind: models.PostgresV3, CallShape: "db=shop|POST|/jobs"}
	var probes atomic.Int32
	for i := 0; i < 2; i++ {
		miss, err := RunStartHerdMiss(context.Background(), db, key, func(context.Context) (StartHerdProbeResult, error) {
			probes.Add(1)
			return StartHerdProbeResultFromPauseDecision(OutsidePauseDecision[*models.Mock]{
				Action:    OutsidePauseRefuse,
				Reason:    OutsidePauseRefuseEarlierUnused,
				TickedOff: "",
			}), nil
		})
		if err != nil || !miss {
			t.Fatalf("call %d failed: miss=%v err=%v", i, miss, err)
		}
	}
	if probes.Load() != 2 {
		t.Fatalf("EarlierUnused with empty TickedOff must never share (want 2 probes), got %d", probes.Load())
	}
}

// TestStartHerdMiss_EmptyOrUnstagedKind_DisablesSharing verifies that empty
// Kind or stageGen == 0 refuses to share misses.
func TestStartHerdMiss_EmptyOrUnstagedKind_DisablesSharing(t *testing.T) {
	db := newStubStartHerdDB()
	var probes atomic.Int32
	for i := 0; i < 2; i++ {
		miss, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: "", CallShape: "op=x"}, func(context.Context) (StartHerdProbeResult, error) {
			probes.Add(1)
			return StartHerdNothingThere, nil
		})
		if err != nil || !miss {
			t.Fatalf("empty kind call %d failed: miss=%v err=%v", i, miss, err)
		}
	}
	if probes.Load() != 2 {
		t.Fatalf("empty Kind must not share, got %d probes", probes.Load())
	}

	db.mu.Lock()
	db.stageGen = 0
	db.mu.Unlock()
	probes.Store(0)
	for i := 0; i < 2; i++ {
		miss, err := RunStartHerdMiss(context.Background(), db, StartHerdMissKey{Kind: models.GRPC_EXPORT, CallShape: "svc/Method"}, func(context.Context) (StartHerdProbeResult, error) {
			probes.Add(1)
			return StartHerdNothingThere, nil
		})
		if err != nil || !miss {
			t.Fatalf("stageGen=0 call %d failed: miss=%v err=%v", i, miss, err)
		}
	}
	if probes.Load() != 2 {
		t.Fatalf("stageGen==0 must not share, got %d probes", probes.Load())
	}
}

type missingStageGenWrapper struct {
	MockMemDb
	root *stubStartHerdDB
}

func (w *missingStageGenWrapper) RecordedSetGen() uint64 { return w.root.RecordedSetGen() }
func (w *missingStageGenWrapper) OutsidePoolRevision(k models.Kind) uint64 {
	return w.root.OutsidePoolRevision(k)
}
func (w *missingStageGenWrapper) OutsideTestView() (bool, bool)      { return w.root.OutsideTestView() }
func (w *missingStageGenWrapper) MarkCallRound() CallRound           { return w.root.MarkCallRound() }
func (w *missingStageGenWrapper) SequenceView() (SequenceView, bool) { return w.root.SequenceView() }
func (w *missingStageGenWrapper) HasFirstTestFired() bool            { return w.root.HasFirstTestFired() }
func (w *missingStageGenWrapper) RootMockMemDb() MockMemDb           { return w.root }

type missingOutRevWrapper struct {
	MockMemDb
	root *stubStartHerdDB
}

func (w *missingOutRevWrapper) RecordedSetGen() uint64    { return w.root.RecordedSetGen() }
func (w *missingOutRevWrapper) StagingGeneration() uint64 { return w.root.StagingGeneration() }
func (w *missingOutRevWrapper) StagingGenerationByKind(k models.Kind) uint64 {
	return w.root.StagingGenerationByKind(k)
}
func (w *missingOutRevWrapper) OutsideTestView() (bool, bool)      { return w.root.OutsideTestView() }
func (w *missingOutRevWrapper) MarkCallRound() CallRound           { return w.root.MarkCallRound() }
func (w *missingOutRevWrapper) SequenceView() (SequenceView, bool) { return w.root.SequenceView() }
func (w *missingOutRevWrapper) HasFirstTestFired() bool            { return w.root.HasFirstTestFired() }
func (w *missingOutRevWrapper) RootMockMemDb() MockMemDb           { return w.root }

// TestStartHerdMiss_MissingCounters_DisablesSharing verifies that a store
// wrapper lacking StagingGenerationOf or OutsidePoolRevision never shares.
func TestStartHerdMiss_MissingCounters_DisablesSharing(t *testing.T) {
	root := newStubStartHerdDB()
	key := StartHerdMissKey{Kind: models.Mongo, CallShape: "db=app|col=x|find"}

	for _, tc := range []struct {
		name string
		db   MockMemDb
	}{
		{"missing_stage_gen", &missingStageGenWrapper{root: root}},
		{"missing_outside_rev", &missingOutRevWrapper{root: root}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probes atomic.Int32
			for i := 0; i < 2; i++ {
				miss, err := RunStartHerdMiss(context.Background(), tc.db, key, func(context.Context) (StartHerdProbeResult, error) {
					probes.Add(1)
					return StartHerdNothingThere, nil
				})
				if err != nil || !miss {
					t.Fatalf("iter %d failed: miss=%v err=%v", i, miss, err)
				}
			}
			if probes.Load() != 2 {
				t.Fatalf("%s must disable sharing (2 direct probes), got %d", tc.name, probes.Load())
			}
		})
	}
}

type syncOnceRestageStub struct {
	*stubStartHerdDB
	armCalls atomic.Int32
	fireOnce atomic.Bool
}

func (s *syncOnceRestageStub) WhenRestaged(slot any, release func()) {
	s.armCalls.Add(1)
	if s.fireOnce.CompareAndSwap(false, true) {
		// Simulate callback firing synchronously while arm() is still in flight.
		release()
		return
	}
	s.stubStartHerdDB.WhenRestaged(slot, release)
}

// TestStartHerdMiss_WhenRestagedFiredDuringArm_RearmsAndClosedStoreDoesNotSpin
// verifies L5: if WhenRestaged fires while arm() is running, arm() re-arms so
// subsequent restages still invalidate, while an already-closed store terminates
// cleanly without spinning.
func TestStartHerdMiss_WhenRestagedFiredDuringArm_RearmsAndClosedStoreDoesNotSpin(t *testing.T) {
	// Case 1: callback fires during first arm -> must re-arm and catch next restage.
	live := &syncOnceRestageStub{stubStartHerdDB: newStubStartHerdDB()}
	key := StartHerdMissKey{Kind: models.Mongo, CallShape: "db=app|col=rearm|find"}
	var probes atomic.Int32
	miss, err := RunStartHerdMiss(context.Background(), live, key, func(context.Context) (StartHerdProbeResult, error) {
		probes.Add(1)
		return StartHerdNothingThere, nil
	})
	if err != nil || !miss || probes.Load() != 1 {
		t.Fatalf("initial probe failed: miss=%v err=%v probes=%d", miss, err, probes.Load())
	}
	if live.armCalls.Load() < 2 {
		t.Fatalf("expected re-arm after callback fired during arming, got armCalls=%d", live.armCalls.Load())
	}
	live.fireRestage(2)
	c, _ := startHerdCacheFor(live)
	c.mu.Lock()
	remaining := len(c.misses)
	c.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("re-armed callback must empty cache on next restage, still had %d", remaining)
	}

	// Case 2: already-closed store (fires synchronously every time) must terminate cleanly.
	closedDB := newStubStartHerdDB()
	closedDB.closed = true
	missClosed, errClosed := RunStartHerdMiss(context.Background(), closedDB, key, func(context.Context) (StartHerdProbeResult, error) {
		return StartHerdNothingThere, nil
	})
	if errClosed != nil || !missClosed {
		t.Fatalf("closed store call failed: miss=%v err=%v", missClosed, errClosed)
	}
}

// TestStartHerdMiss_OutsidePauseClaimRelease_InvalidatesCache verifies L1:
// releasing a claim held beside the store invalidates cached misses cleanly.
func TestStartHerdMiss_OutsidePauseClaimRelease_InvalidatesCache(t *testing.T) {
	db := newStubStartHerdDB()
	type testClaimSlot struct{}
	claims := NewOutsidePauseClaimSet(testClaimSlot{})
	if !claims.TryClaim(db, "m-claim-1") {
		t.Fatalf("expected TryClaim to succeed")
	}

	key := StartHerdMissKey{Kind: models.HTTP, CallShape: "POST|/jobs/claim"}
	var probes atomic.Int32
	miss, err := RunStartHerdMiss(context.Background(), db, key, func(context.Context) (StartHerdProbeResult, error) {
		probes.Add(1)
		return StartHerdNothingThere, nil
	})
	if err != nil || !miss || probes.Load() != 1 {
		t.Fatalf("seed miss failed: miss=%v err=%v probes=%d", miss, err, probes.Load())
	}

	claims.Release(db, "m-claim-1")

	miss2, err2 := RunStartHerdMiss(context.Background(), db, key, func(context.Context) (StartHerdProbeResult, error) {
		probes.Add(1)
		return StartHerdFound, nil
	})
	if err2 != nil || miss2 || probes.Load() != 2 {
		t.Fatalf("after OutsidePauseClaimSet.Release, next caller must re-probe and find recording: miss=%v err=%v probes=%d", miss2, err2, probes.Load())
	}
}
