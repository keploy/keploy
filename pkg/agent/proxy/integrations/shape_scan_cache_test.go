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

type fakeShapeScanStore struct {
	MockMemDb
	mu          sync.Mutex
	kept        map[any]any
	restageCbs  map[any]func()
	recGen      uint64
	stageGen    uint64
	stageByKind map[models.Kind]uint64
	outsideRev  uint64
	revByKind   map[models.Kind]uint64
	curPause    int
	hasPause    bool
	openTest    string
}

func newFakeShapeScanStore(recGen uint64) *fakeShapeScanStore {
	return &fakeShapeScanStore{
		kept:       make(map[any]any),
		restageCbs: make(map[any]func()),
		recGen:     recGen,
		outsideRev: 1,
		curPause:   0,
		hasPause:   true,
	}
}

func (s *fakeShapeScanStore) Keep(slot any, mk func() any) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.kept[slot]; ok {
		return v, true
	}
	v := mk()
	s.kept[slot] = v
	return v, true
}

func (s *fakeShapeScanStore) WhenRestaged(slot any, release func()) {
	s.mu.Lock()
	s.restageCbs[slot] = release
	s.mu.Unlock()
}

func (s *fakeShapeScanStore) fireRestage() {
	s.mu.Lock()
	cbs := make([]func(), 0, len(s.restageCbs))
	for k, fn := range s.restageCbs {
		cbs = append(cbs, fn)
		delete(s.restageCbs, k)
	}
	s.mu.Unlock()
	for _, fn := range cbs {
		fn()
	}
}

func (s *fakeShapeScanStore) RecordedSetGen() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recGen
}

func (s *fakeShapeScanStore) StagingGeneration() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stageGen
}

func (s *fakeShapeScanStore) StagingGenerationByKind(k models.Kind) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.stageByKind[k]; ok {
		return v
	}
	return s.stageGen
}

func (s *fakeShapeScanStore) MockSpent(_ string) bool { return false }

func (s *fakeShapeScanStore) OutsidePoolRevision(k models.Kind) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.revByKind[k]; ok {
		return v
	}
	return s.outsideRev
}

func (s *fakeShapeScanStore) SequenceView() (SequenceView, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.openTest == "" {
		return SequenceView{}, false
	}
	return SequenceView{Test: s.openTest}, true
}

func (s *fakeShapeScanStore) RunPlace() models.RunPlace {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.hasPause {
		return models.RunPlace{}
	}
	t0 := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	return models.RunPlace{
		Windows: models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "t1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
			{TestCase: "t2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
			{TestCase: "t3", Start: t0.Add(50 * time.Second), End: t0.Add(60 * time.Second)},
		}),
		Reached: 2 * s.curPause,
	}
}

func (s *fakeShapeScanStore) IsTestWindowActive() bool { return false }
func (s *fakeShapeScanStore) CurrentTestWindow() (time.Time, time.Time) {
	return time.Time{}, time.Time{}
}
func (s *fakeShapeScanStore) RunPlaceChanged() <-chan struct{} { return nil }
func (s *fakeShapeScanStore) IdleUntilRunPlaceChanges(<-chan struct{}, func() func()) (func(), bool) {
	return func() {}, false
}
func (s *fakeShapeScanStore) OpenTestRecordings() []*models.Mock { return nil }
func (s *fakeShapeScanStore) ClaimHold(string) bool              { return false }

var _ RunPlacer = (*fakeShapeScanStore)(nil)

// fakeHeldView simulates a heldScope pinned to an older snapshot while
// unwrapping to the shared root store for Keep/WhenRestaged.
type fakeHeldView struct {
	MockMemDb
	root       *fakeShapeScanStore
	recGen     uint64
	stageGen   uint64
	outsideRev uint64
	curPause   int
	hasPause   bool
	openTest   string
}

func (h *fakeHeldView) RootMockMemDb() MockMemDb                   { return h.root }
func (h *fakeHeldView) RecordedSetGen() uint64                     { return h.recGen }
func (h *fakeHeldView) StagingGeneration() uint64                  { return h.stageGen }
func (h *fakeHeldView) StagingGenerationByKind(models.Kind) uint64 { return h.stageGen }
func (h *fakeHeldView) MockSpent(string) bool                      { return false }
func (h *fakeHeldView) OutsidePoolRevision(models.Kind) uint64     { return h.outsideRev }
func (h *fakeHeldView) RunPlace() models.RunPlace {
	if !h.hasPause {
		return models.RunPlace{}
	}
	t0 := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	return models.RunPlace{
		Windows: models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "t1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
			{TestCase: "t2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
			{TestCase: "t3", Start: t0.Add(50 * time.Second), End: t0.Add(60 * time.Second)},
		}),
		Reached: 2 * h.curPause,
	}
}

func (h *fakeHeldView) IsTestWindowActive() bool { return false }
func (h *fakeHeldView) CurrentTestWindow() (time.Time, time.Time) {
	return time.Time{}, time.Time{}
}
func (h *fakeHeldView) RunPlaceChanged() <-chan struct{} { return nil }
func (h *fakeHeldView) IdleUntilRunPlaceChanges(<-chan struct{}, func() func()) (func(), bool) {
	return func() {}, false
}
func (h *fakeHeldView) OpenTestRecordings() []*models.Mock { return nil }
func (h *fakeHeldView) ClaimHold(string) bool              { return false }

var _ RunPlacer = (*fakeHeldView)(nil)

func (h *fakeHeldView) SequenceView() (SequenceView, bool) {
	if h.openTest == "" {
		return SequenceView{}, false
	}
	return SequenceView{Test: h.openTest}, true
}

func TestRunSharedShapeScan_200ConcurrentCallersSingleBuildAndClippedSlice(t *testing.T) {
	db := newFakeShapeScanStore(10)
	key := ShapeScanKey{Kind: models.HTTP, SubKind: 1, Shape: "POST /orders target=PutItem"}

	const callers = 200
	var buildCalls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, _, err := RunSharedShapeScan(context.Background(), db, key, ShapeScanLimits{}, func(_ context.Context, emit func(*models.Mock, int64) bool) error {
				if buildCalls.Add(1) == 1 {
					close(started)
					<-release
				}
				for j := 0; j < 25; j++ {
					m := &models.Mock{Name: fmt.Sprintf("m-%d", j), Kind: models.HTTP}
					if !emit(m, 512) {
						return nil
					}
				}
				return nil
			})
			if err != nil {
				errs <- err
				return
			}
			if !res.Complete || res.Truncated || len(res.Items) != 25 {
				errs <- fmt.Errorf("unexpected result: complete=%v truncated=%v len=%d", res.Complete, res.Truncated, len(res.Items))
				return
			}
			// Appending to returned slice MUST allocate a fresh backing array
			// (cap == len) and never race or corrupt the cache.
			if cap(res.Items) != len(res.Items) {
				errs <- fmt.Errorf("slice not clipped: cap=%d len=%d", cap(res.Items), len(res.Items))
				return
			}
			_ = append(res.Items, &models.Mock{Name: "mutator"})
		}()
	}

	<-started
	// Confirm cache mutex is NOT held during build: another shape can run
	// concurrently while leader is blocked in I/O.
	otherRes, otherHit, otherErr := RunSharedShapeScan(context.Background(), db, ShapeScanKey{Kind: models.HTTP, SubKind: 1, Shape: "POST /other"}, ShapeScanLimits{}, func(_ context.Context, emit func(*models.Mock, int64) bool) error {
		emit(&models.Mock{Name: "other-1"}, 512)
		return nil
	})
	if otherErr != nil || otherHit || len(otherRes.Items) != 1 {
		t.Fatalf("independent shape blocked during leader I/O: err=%v hit=%v len=%d", otherErr, otherHit, len(otherRes.Items))
	}
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := buildCalls.Load(); got != 1 {
		t.Fatalf("build calls = %d, want 1 (singleflight)", got)
	}

	// Subsequent caller gets an instant cache hit.
	res2, fromCache, err := RunSharedShapeScan(context.Background(), db, key, ShapeScanLimits{}, func(_ context.Context, _ func(*models.Mock, int64) bool) error {
		t.Fatal("cached hit must not call build")
		return nil
	})
	if err != nil || !fromCache || !res2.Complete || len(res2.Items) != 25 {
		t.Fatalf("expected cache hit: err=%v fromCache=%v complete=%v len=%d", err, fromCache, res2.Complete, len(res2.Items))
	}
}

func TestRunSharedShapeScan_NeverSharesErrorsCancelPanicOrNothingFound(t *testing.T) {
	db := newFakeShapeScanStore(11)
	key := ShapeScanKey{Kind: models.HTTP2, SubKind: 2, Shape: "POST /rpc"}

	// 1. Leader returns an error -> waiter MUST NOT inherit error; waiter becomes leader and succeeds.
	leaderErr := errors.New("disk io fail")
	leaderEntered := make(chan struct{})
	letLeaderFail := make(chan struct{})
	var calls atomic.Int32

	var wg sync.WaitGroup
	wg.Add(1)
	var leaderRetErr error
	go func() {
		defer wg.Done()
		_, _, leaderRetErr = RunSharedShapeScan(context.Background(), db, key, ShapeScanLimits{}, func(_ context.Context, _ func(string, int64) bool) error {
			calls.Add(1)
			close(leaderEntered)
			<-letLeaderFail
			return leaderErr
		})
	}()
	<-leaderEntered

	waiterDone := make(chan struct{})
	var waiterRes ShapeScanResult[string]
	var waiterErr error
	go func() {
		defer close(waiterDone)
		waiterRes, _, waiterErr = RunSharedShapeScan(context.Background(), db, key, ShapeScanLimits{}, func(_ context.Context, emit func(string, int64) bool) error {
			calls.Add(1)
			emit("ok-after-error", 64)
			return nil
		})
	}()
	time.Sleep(15 * time.Millisecond)
	close(letLeaderFail)
	wg.Wait()
	<-waiterDone

	if !errors.Is(leaderRetErr, leaderErr) {
		t.Fatalf("leader err = %v, want %v", leaderRetErr, leaderErr)
	}
	if waiterErr != nil || len(waiterRes.Items) != 1 || waiterRes.Items[0] != "ok-after-error" {
		t.Fatalf("waiter after leader error failed: res=%+v err=%v", waiterRes, waiterErr)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}

	// 2. Cancelled leader does not break healthy waiter; cancelled waiter returns ctx.Err immediately.
	keyCancel := ShapeScanKey{Kind: models.GRPC_EXPORT, SubKind: 1, Shape: "/svc/Call"}
	leaderCtx, leaderCancel := context.WithCancel(context.Background())
	inBuild := make(chan struct{})
	var cancelLeaderErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _, cancelLeaderErr = RunSharedShapeScan(leaderCtx, db, keyCancel, ShapeScanLimits{}, func(ctx context.Context, _ func(string, int64) bool) error {
			close(inBuild)
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	<-inBuild

	// Waiter A cancels while waiting.
	wACtx, wACancel := context.WithCancel(context.Background())
	wADone := make(chan error, 1)
	go func() {
		_, _, err := RunSharedShapeScan(wACtx, db, keyCancel, ShapeScanLimits{}, func(_ context.Context, _ func(string, int64) bool) error {
			return nil
		})
		wADone <- err
	}()
	time.Sleep(10 * time.Millisecond)
	wACancel()
	if err := <-wADone; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter err = %v, want context.Canceled", err)
	}

	// Waiter B stays healthy and succeeds after leader cancels.
	wBRes := make(chan ShapeScanResult[string], 1)
	wBErr := make(chan error, 1)
	go func() {
		r, _, err := RunSharedShapeScan(context.Background(), db, keyCancel, ShapeScanLimits{}, func(_ context.Context, emit func(string, int64) bool) error {
			emit("healthy-waiter", 32)
			return nil
		})
		wBRes <- r
		wBErr <- err
	}()
	time.Sleep(10 * time.Millisecond)
	leaderCancel()
	wg.Wait()
	if !errors.Is(cancelLeaderErr, context.Canceled) {
		t.Fatalf("cancelled leader err = %v, want context.Canceled", cancelLeaderErr)
	}
	if err := <-wBErr; err != nil {
		t.Fatalf("healthy waiter err = %v", err)
	}
	if r := <-wBRes; len(r.Items) != 1 || r.Items[0] != "healthy-waiter" {
		t.Fatalf("healthy waiter res = %+v", r)
	}

	// 3. Nothing found (0 emitted items) is NEVER cached and NEVER shared.
	keyEmpty := ShapeScanKey{Kind: models.HTTP, SubKind: 1, Shape: "POST /empty"}
	var emptyCalls atomic.Int32
	r1, hit1, err1 := RunSharedShapeScan(context.Background(), db, keyEmpty, ShapeScanLimits{}, func(_ context.Context, _ func(string, int64) bool) error {
		emptyCalls.Add(1)
		return nil
	})
	if err1 != nil || hit1 || len(r1.Items) != 0 || !r1.Complete || r1.Truncated {
		t.Fatalf("first empty call: res=%+v hit=%v err=%v", r1, hit1, err1)
	}
	// Next call MUST NOT get a cached empty; it runs build fresh and finds the item.
	r2, hit2, err2 := RunSharedShapeScan(context.Background(), db, keyEmpty, ShapeScanLimits{}, func(_ context.Context, emit func(string, int64) bool) error {
		emptyCalls.Add(1)
		emit("now-present", 16)
		return nil
	})
	if err2 != nil || hit2 || len(r2.Items) != 1 || r2.Items[0] != "now-present" {
		t.Fatalf("second call after empty: res=%+v hit=%v err=%v", r2, hit2, err2)
	}
	if emptyCalls.Load() != 2 {
		t.Fatalf("empty calls = %d, want 2", emptyCalls.Load())
	}

	// 4. Leader panic wakes waiters cleanly without deadlocking.
	keyPanic := ShapeScanKey{Kind: models.HTTP, SubKind: 1, Shape: "POST /panic"}
	panicEntered := make(chan struct{})
	letPanic := make(chan struct{})
	panicCaught := make(chan any, 1)
	go func() {
		defer func() { panicCaught <- recover() }()
		_, _, _ = RunSharedShapeScan(context.Background(), db, keyPanic, ShapeScanLimits{}, func(_ context.Context, _ func(string, int64) bool) error {
			close(panicEntered)
			<-letPanic
			panic("boom")
		})
	}()
	<-panicEntered
	afterPanic := make(chan ShapeScanResult[string], 1)
	go func() {
		r, _, err := RunSharedShapeScan(context.Background(), db, keyPanic, ShapeScanLimits{}, func(_ context.Context, emit func(string, int64) bool) error {
			emit("survived-panic", 16)
			return nil
		})
		if err != nil {
			t.Errorf("waiter after panic err: %v", err)
		}
		afterPanic <- r
	}()
	time.Sleep(10 * time.Millisecond)
	close(letPanic)
	if p := <-panicCaught; p != "boom" {
		t.Fatalf("expected leader panic 'boom', got %v", p)
	}
	if r := <-afterPanic; len(r.Items) != 1 || r.Items[0] != "survived-panic" {
		t.Fatalf("waiter after panic res = %+v", r)
	}
}

func TestRunSharedShapeScan_CutOffByteAndItemLimitsNeverProveNeverRecorded(t *testing.T) {
	db := newFakeShapeScanStore(12)

	// 1. Item count cut-off: Truncated=true, Complete=false even if sloppy builder ignores false.
	keyCount := ShapeScanKey{Kind: models.HTTP, SubKind: 1, Shape: "POST /many"}
	limCount := ShapeScanLimits{MaxItems: 5, MaxBytes: 1 << 20}
	res, hit, err := RunSharedShapeScan(context.Background(), db, keyCount, limCount, func(_ context.Context, emit func(int, int64) bool) error {
		for i := 0; i < 20; i++ {
			emit(i, 64) // intentionally ignores false to verify hard cap
		}
		return nil
	})
	if err != nil || hit || !res.Truncated || res.Complete || len(res.Items) != 5 {
		t.Fatalf("count cut-off: res=%+v hit=%v err=%v", res, hit, err)
	}
	// Cached hit preserves Truncated=true, Complete=false.
	resHit, hit2, err2 := RunSharedShapeScan(context.Background(), db, keyCount, limCount, func(_ context.Context, _ func(int, int64) bool) error {
		t.Fatal("should hit cache")
		return nil
	})
	if err2 != nil || !hit2 || !resHit.Truncated || resHit.Complete || len(resHit.Items) != 5 {
		t.Fatalf("cached count cut-off: res=%+v hit=%v err=%v", resHit, hit2, err2)
	}

	// 2. Byte cut-off where the VERY FIRST item exceeds MaxBytes:
	//    NEVER caches oversized item, caches 0-byte Truncated=true Complete=false
	//    marker so 200 concurrent callers do NOT storm-retry and NEVER treat it
	//    as proving "never recorded".
	keyHuge := ShapeScanKey{Kind: models.HTTP, SubKind: 1, Shape: "POST /huge-first"}
	limByte := ShapeScanLimits{MaxItems: 10, MaxBytes: 1024}
	var hugeCalls atomic.Int32
	resHuge, hitHuge, errHuge := RunSharedShapeScan(context.Background(), db, keyHuge, limByte, func(_ context.Context, emit func(string, int64) bool) error {
		hugeCalls.Add(1)
		emit("5MiB-blob", 5<<20)
		return nil
	})
	if errHuge != nil || hitHuge || !resHuge.Truncated || resHuge.Complete || len(resHuge.Items) != 0 || resHuge.TotalBytes != 0 {
		t.Fatalf("huge first item: res=%+v hit=%v err=%v", resHuge, hitHuge, errHuge)
	}
	resHuge2, hitHuge2, errHuge2 := RunSharedShapeScan(context.Background(), db, keyHuge, limByte, func(_ context.Context, _ func(string, int64) bool) error {
		hugeCalls.Add(1)
		return nil
	})
	if errHuge2 != nil || !hitHuge2 || !resHuge2.Truncated || resHuge2.Complete || hugeCalls.Load() != 1 {
		t.Fatalf("cached huge marker: res=%+v hit=%v err=%v calls=%d", resHuge2, hitHuge2, errHuge2, hugeCalls.Load())
	}
}

func TestRunSharedShapeScan_InvalidationMidBuildHeldScopeAndEviction(t *testing.T) {
	db := newFakeShapeScanStore(20)
	key := ShapeScanKey{Kind: models.HTTP, SubKind: 1, Shape: "POST /inv"}
	lim := ShapeScanLimits{MaxItems: 16, MaxBytes: 1024, MaxBuckets: 2, MaxTotalBytes: 1024}

	var builds atomic.Int32
	run := func(target MockMemDb, k ShapeScanKey, val string) (ShapeScanResult[string], bool) {
		r, hit, err := RunSharedShapeScan(context.Background(), target, k, lim, func(_ context.Context, emit func(string, int64) bool) error {
			builds.Add(1)
			emit(val, 256)
			return nil
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		return r, hit
	}

	// Populate gen 20, stageGen 0, outsideRev 0.
	r, hit := run(db, key, "v1")
	if hit || r.Items[0] != "v1" {
		t.Fatalf("initial build failed: r=%+v hit=%v", r, hit)
	}

	// Advance stageGen -> invalidates cache.
	db.mu.Lock()
	db.stageGen = 2
	db.mu.Unlock()
	r, hit = run(db, key, "v2")
	if hit || r.Items[0] != "v2" {
		t.Fatalf("stageGen bump must invalidate: r=%+v hit=%v", r, hit)
	}

	// Straggling heldScope pinned to older stageGen=1 MUST NOT wipe stageGen=2 cache.
	oldHeld := &fakeHeldView{root: db, recGen: 20, stageGen: 1, outsideRev: 1, curPause: 0, hasPause: true}
	rOld, hitOld := run(oldHeld, key, "old-held")
	if hitOld || rOld.Items[0] != "old-held" {
		t.Fatalf("old heldScope must bypass cache: r=%+v hit=%v", rOld, hitOld)
	}
	rWarm, hitWarm := run(db, key, "should-not-rebuild")
	if !hitWarm || rWarm.Items[0] != "v2" {
		t.Fatalf("old heldScope must NOT wipe newer warm cache: r=%+v hit=%v", rWarm, hitWarm)
	}

	// Non-kept generation (>= ElsewhereGeneration) or zero outsideRev on heldScope
	// MUST bypass cache without wiping newer warm cache.
	elsewhereHeld := &fakeHeldView{root: db, recGen: 20, stageGen: ElsewhereGeneration + 7, outsideRev: ElsewhereGeneration + 7, curPause: 0, hasPause: true}
	if _, hitElse := run(elsewhereHeld, key, "elsewhere"); hitElse {
		t.Fatal("non-kept heldScope must bypass cache")
	}
	zeroRevHeld := &fakeHeldView{root: db, recGen: 20, stageGen: 2, outsideRev: 0, curPause: 0, hasPause: true}
	if _, hitZero := run(zeroRevHeld, key, "zero-rev"); hitZero {
		t.Fatal("zero outsideRev must bypass cache")
	}
	if rStillWarm, hitStillWarm := run(db, key, "should-not-rebuild-2"); !hitStillWarm || rStillWarm.Items[0] != "v2" {
		t.Fatalf("non-kept / zero-rev heldScope must NOT wipe warm cache: r=%+v hit=%v", rStillWarm, hitStillWarm)
	}

	// Advance pause index (0 -> 1) -> invalidates cache cleanly.
	db.mu.Lock()
	db.curPause = 1
	db.mu.Unlock()
	r, hit = run(db, key, "v-pause1")
	if hit || r.Items[0] != "v-pause1" {
		t.Fatalf("pause advance must invalidate: r=%+v hit=%v", r, hit)
	}

	// Advance outsideRev -> invalidates cache.
	db.mu.Lock()
	db.outsideRev = 2
	db.mu.Unlock()
	r, hit = run(db, key, "v3")
	if hit || r.Items[0] != "v3" {
		t.Fatalf("outsideRev bump must invalidate: r=%+v hit=%v", r, hit)
	}

	// Advance recGen while curPause resets 2->0 (new test set): MUST reset, not treat as older.
	db.mu.Lock()
	db.recGen = 21
	db.stageGen = 0
	db.outsideRev = 1
	db.curPause = 0
	db.mu.Unlock()
	r, hit = run(db, key, "set2")
	if hit || r.Items[0] != "set2" {
		t.Fatalf("new recGen must reset even when stageGen/curPause reset: r=%+v hit=%v", r, hit)
	}
	if _, hitCheck := run(db, key, "unused"); !hitCheck {
		t.Fatal("new recGen bucket must be cached")
	}

	// Mid-build mutation guard: if outsideRev advances during build, result MUST NOT be cached
	// and MUST report Complete=false.
	keyMid := ShapeScanKey{Kind: models.HTTP, SubKind: 1, Shape: "POST /mid-mutate"}
	rMid, hitMid, errMid := RunSharedShapeScan(context.Background(), db, keyMid, lim, func(_ context.Context, emit func(string, int64) bool) error {
		emit("stale-mid", 128)
		db.mu.Lock()
		db.outsideRev = 99
		db.mu.Unlock()
		return nil
	})
	if errMid != nil || hitMid || rMid.Complete || len(rMid.Items) != 1 {
		t.Fatalf("mid-mutate call failed (want Complete=false): r=%+v hit=%v err=%v", rMid, hitMid, errMid)
	}
	rAfterMid, hitAfterMid := run(db, keyMid, "fresh-post")
	if hitAfterMid || rAfterMid.Items[0] != "fresh-post" {
		t.Fatalf("mid-scan mutated result must NOT be cached: r=%+v hit=%v", rAfterMid, hitAfterMid)
	}

	// WhenRestaged drops all cached entries and re-arms cleanly on next use.
	db.fireRestage()
	rRestaged, hitRestaged := run(db, keyMid, "post-restage")
	if hitRestaged || rRestaged.Items[0] != "post-restage" {
		t.Fatalf("WhenRestaged must clear cache: r=%+v hit=%v", rRestaged, hitRestaged)
	}
	if _, hitAgain := run(db, keyMid, "unused"); !hitAgain {
		t.Fatal("cache must work again after WhenRestaged")
	}
	// Fire restage a second time to verify re-arming worked.
	db.fireRestage()
	if _, hitAfter2 := run(db, keyMid, "post-restage-2"); hitAfter2 {
		t.Fatal("re-armed WhenRestaged must clear cache again")
	}

	// MaxBuckets=2 FIFO eviction: inserting 3 distinct shapes evicts the 1st.
	kA := ShapeScanKey{Kind: models.HTTP, SubKind: 1, Shape: "A"}
	kB := ShapeScanKey{Kind: models.HTTP, SubKind: 1, Shape: "B"}
	kC := ShapeScanKey{Kind: models.HTTP, SubKind: 1, Shape: "C"}
	run(db, kA, "A")
	run(db, kB, "B")
	run(db, kC, "C")
	if _, hitB := run(db, kB, "B2"); !hitB {
		t.Fatal("kB should still be cached")
	}
	if _, hitC := run(db, kC, "C2"); !hitC {
		t.Fatal("kC should still be cached")
	}
	if _, hitA := run(db, kA, "A2"); hitA {
		t.Fatal("kA should have been evicted by MaxBuckets=2")
	}

	// Distinct Go types T share the same store with zero slot collision.
	rInt, hitInt, errInt := RunSharedShapeScan(context.Background(), db, kC, lim, func(_ context.Context, emit func(int, int64) bool) error {
		emit(42, 8)
		return nil
	})
	if errInt != nil || hitInt || len(rInt.Items) != 1 || rInt.Items[0] != 42 {
		t.Fatalf("distinct type T failed: r=%+v hit=%v err=%v", rInt, hitInt, errInt)
	}
}

func TestAcquireShapeScanStreamSlot_CapsConcurrencyAndRespectsCancel(t *testing.T) {
	db := newFakeShapeScanStore(30)
	const maxSlots = 4
	var active atomic.Int32
	var maxSeen atomic.Int32

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rel, ok := AcquireShapeScanStreamSlot(context.Background(), db, models.HTTP, maxSlots)
			if !ok {
				t.Errorf("failed to acquire slot")
				return
			}
			defer rel()
			cur := active.Add(1)
			for {
				prev := maxSeen.Load()
				if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			active.Add(-1)
		}()
	}
	wg.Wait()
	if got := maxSeen.Load(); got > maxSlots || got == 0 {
		t.Fatalf("max concurrent slots = %d, want in [1, %d]", got, maxSlots)
	}

	// Saturate all slots and verify ctx cancellation returns ok=false promptly.
	rels := make([]func(), 0, maxSlots)
	for i := 0; i < maxSlots; i++ {
		rel, ok := AcquireShapeScanStreamSlot(context.Background(), db, models.HTTP, maxSlots)
		if !ok {
			t.Fatalf("slot %d acquire failed", i)
		}
		rels = append(rels, rel)
	}
	cctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, ok := AcquireShapeScanStreamSlot(cctx, db, models.HTTP, maxSlots)
	if ok {
		t.Fatal("saturated slot must fail on ctx timeout")
	}
	for _, rel := range rels {
		rel()
	}
}

func TestApproxMockBytes(t *testing.T) {
	if got := ApproxMockBytes(nil); got != 0 {
		t.Fatalf("nil mock bytes = %d, want 0", got)
	}
	m := &models.Mock{
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{URL: "/orders", Body: `{"a":1}`},
			HTTPResp: &models.HTTPResp{Body: `{"ok":true}`},
		},
	}
	if got := ApproxMockBytes(m); got < approxMockMinHeapBytes {
		t.Fatalf("http mock bytes = %d, want >= %d", got, approxMockMinHeapBytes)
	}
	m.SetStoredSize(100)
	if got := ApproxMockBytes(m); got != approxMockMinHeapBytes {
		t.Fatalf("small storedSize mock bytes = %d, want %d (3 KiB floor)", got, approxMockMinHeapBytes)
	}
	m.SetStoredSize(12345)
	if want := int64((12345 * 9) / 2); ApproxMockBytes(m) != want {
		t.Fatalf("storedSize mock bytes = %d, want %d (4.5x)", ApproxMockBytes(m), want)
	}
	h2 := &models.Mock{
		Kind: models.HTTP2,
		Spec: models.MockSpec{
			HTTP2Req:  &models.HTTP2Req{URL: "/rpc", Authority: "api.local", Body: string(make([]byte, 2000))},
			HTTP2Resp: &models.HTTP2Resp{Body: string(make([]byte, 2000))},
		},
	}
	if got := ApproxMockBytes(h2); got <= approxMockMinHeapBytes {
		t.Fatalf("http2 mock bytes = %d, want > %d", got, approxMockMinHeapBytes)
	}
}

func TestRunSharedPreparedShapeScan_PrepareFoldLoadErrorAndByteCap(t *testing.T) {
	db := newFakeShapeScanStore(40)

	type prepItem struct {
		name string
		echo string
	}
	type prepSum struct {
		count     int
		echoCount int
	}

	// 1. 6,000 compact prepared items (128 B each = 768 KB < 4 MiB default cap)
	//    fit completely with Complete=true, Truncated=false, and folded Summary.
	key6k := ShapeScanKey{Kind: models.HTTP2, SubKind: 1, Shape: "POST /h2/orders"}
	var loadCalls atomic.Int32
	var prepCalls atomic.Int32
	res, hit, err := RunSharedPreparedShapeScan(
		context.Background(),
		db,
		key6k,
		ShapeScanLimits{},
		func(_ context.Context, visit func(string, func() (*models.Mock, error)) bool) error {
			for i := 0; i < 6000; i++ {
				name := fmt.Sprintf("h2-%05d", i)
				if !visit(name, func() (*models.Mock, error) {
					loadCalls.Add(1)
					return &models.Mock{Name: name, Kind: models.HTTP2}, nil
				}) {
					return nil
				}
			}
			return nil
		},
		func(m *models.Mock) (prepItem, int64, bool) {
			prepCalls.Add(1)
			echo := ""
			if m.Name == "h2-00042" {
				echo = "val-42"
			}
			return prepItem{name: m.Name, echo: echo}, 128, true
		},
		func(s *prepSum, item prepItem, _ int64) {
			s.count++
			if item.echo != "" {
				s.echoCount++
			}
		},
	)
	if err != nil || hit || !res.Complete || res.Truncated || len(res.Items) != 6000 || res.Summary.count != 6000 || res.Summary.echoCount != 1 {
		t.Fatalf("prepared 6k: res=(complete=%v truncated=%v len=%d sum=%+v) hit=%v err=%v", res.Complete, res.Truncated, len(res.Items), res.Summary, hit, err)
	}
	if loadCalls.Load() != 6000 || prepCalls.Load() != 6000 {
		t.Fatalf("loads=%d preps=%d, want 6000/6000", loadCalls.Load(), prepCalls.Load())
	}

	// Second call hits cache with zero loads and zero prepare calls.
	res2, hit2, err2 := RunSharedPreparedShapeScan[prepItem, prepSum](
		context.Background(),
		db,
		key6k,
		ShapeScanLimits{},
		func(_ context.Context, _ func(string, func() (*models.Mock, error)) bool) error {
			t.Fatal("cached prepared hit must not re-stream")
			return nil
		},
		func(_ *models.Mock) (prepItem, int64, bool) {
			t.Fatal("cached prepared hit must not re-prepare")
			return prepItem{}, 0, false
		},
		nil,
	)
	if err2 != nil || !hit2 || !res2.Complete || len(res2.Items) != 6000 || res2.Summary.echoCount != 1 {
		t.Fatalf("cached prepared 6k: complete=%v len=%d sum=%+v hit=%v err=%v", res2.Complete, len(res2.Items), res2.Summary, hit2, err2)
	}

	// 2. Load error aborts stream and is NEVER cached.
	keyErr := ShapeScanKey{Kind: models.GRPC_EXPORT, SubKind: 1, Shape: "/svc/Err"}
	wantErr := errors.New("corrupt gob")
	_, _, errLoad := RunSharedPreparedShapeScan[prepItem, prepSum](
		context.Background(),
		db,
		keyErr,
		ShapeScanLimits{},
		func(_ context.Context, visit func(string, func() (*models.Mock, error)) bool) error {
			visit("bad-1", func() (*models.Mock, error) { return nil, wantErr })
			return nil
		},
		func(m *models.Mock) (prepItem, int64, bool) {
			return prepItem{name: m.Name}, 64, true
		},
		nil,
	)
	if !errors.Is(errLoad, wantErr) {
		t.Fatalf("load err = %v, want %v", errLoad, wantErr)
	}

	// 3. All filtered out (keep=false) -> nothing found, NEVER cached.
	keyNone := ShapeScanKey{Kind: models.GRPC_EXPORT, SubKind: 1, Shape: "/svc/None"}
	var noneRuns atomic.Int32
	for attempt := 0; attempt < 2; attempt++ {
		rN, hitN, errN := RunSharedPreparedShapeScan[prepItem, prepSum](
			context.Background(),
			db,
			keyNone,
			ShapeScanLimits{},
			func(_ context.Context, visit func(string, func() (*models.Mock, error)) bool) error {
				noneRuns.Add(1)
				visit("skip-1", func() (*models.Mock, error) { return &models.Mock{Name: "skip-1"}, nil })
				return nil
			},
			func(_ *models.Mock) (prepItem, int64, bool) { return prepItem{}, 0, false },
			nil,
		)
		if errN != nil || hitN || len(rN.Items) != 0 {
			t.Fatalf("attempt %d: r=%+v hit=%v err=%v", attempt, rN, hitN, errN)
		}
	}
	if noneRuns.Load() != 2 {
		t.Fatalf("all-filtered-out runs = %d, want 2 (never cached)", noneRuns.Load())
	}
}

func TestRunSharedShapeScan_HardGlobalByteLimitAcross200DifferentShapesAndKinds(t *testing.T) {
	db := newFakeShapeScanStore(50)

	// 1. Verify hard ceiling clamping: callers cannot request above
	//    DefaultShapeScanMaxTotalBytes (16 MiB) or MaxShapeScanBuckets, and
	//    MaxBytes is clamped to MaxTotalBytes (never raising MaxTotalBytes).
	clamped := (ShapeScanLimits{
		MaxBytes:      64 << 20,
		MaxTotalBytes: 256 << 20,
		MaxBuckets:    9999,
	}).normalized()
	if clamped.MaxTotalBytes != DefaultShapeScanMaxTotalBytes ||
		clamped.MaxBytes != DefaultShapeScanMaxTotalBytes ||
		clamped.MaxBuckets != MaxShapeScanBuckets {
		t.Fatalf("hard limit clamping failed: got %+v", clamped)
	}
	tight := (ShapeScanLimits{
		MaxBytes:      4 << 20,
		MaxTotalBytes: 256 << 10,
	}).normalized()
	if tight.MaxTotalBytes != 256<<10 || tight.MaxBytes != 256<<10 {
		t.Fatalf("tight MaxTotalBytes must clamp MaxBytes down, got %+v", tight)
	}

	// 2. 200 DIFFERENT shapes arriving concurrently across 4 Kinds (HTTP,
	//    HTTP2, GRPC_EXPORT, Mongo) AND 3 distinct Go type pairs [T, S].
	//    Each shape emits 32 KiB (200 * 32 KiB = 6.4 MiB attempted), while the
	//    store-wide cap over ALL keys together is 256 KiB.
	const (
		totalShapes = 200
		perShapeB   = int64(32 << 10)
		globalCapB  = int64(256 << 10)
	)
	lim := ShapeScanLimits{
		MaxItems:      256,
		MaxBytes:      64 << 10,
		MaxBuckets:    64,
		MaxTotalBytes: globalCapB,
	}
	kinds := []models.Kind{models.HTTP, models.HTTP2, models.GRPC_EXPORT, models.Mongo}

	type prepEntry struct {
		id int
	}
	type prepSummary struct {
		count int
	}

	var wg sync.WaitGroup
	errs := make(chan error, totalShapes)
	for i := 0; i < totalShapes; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			k := ShapeScanKey{
				Kind:    kinds[i%len(kinds)],
				SubKind: uint8(i % 3),
				Shape:   fmt.Sprintf("distinct-shape-%03d", i),
			}
			switch i % 3 {
			case 0:
				res, _, err := RunSharedShapeScan(context.Background(), db, k, lim, func(_ context.Context, emit func(string, int64) bool) error {
					for j := 0; j < 32; j++ {
						if !emit(fmt.Sprintf("s-%d-%d", i, j), 1024) {
							return nil
						}
					}
					return nil
				})
				if err != nil || !res.Complete || res.TotalBytes != perShapeB {
					errs <- fmt.Errorf("shape %d (string): err=%v complete=%v bytes=%d", i, err, res.Complete, res.TotalBytes)
				}
			case 1:
				res, _, err := RunSharedShapeScan(context.Background(), db, k, lim, func(_ context.Context, emit func(int, int64) bool) error {
					for j := 0; j < 32; j++ {
						if !emit(i*100+j, 1024) {
							return nil
						}
					}
					return nil
				})
				if err != nil || !res.Complete || res.TotalBytes != perShapeB {
					errs <- fmt.Errorf("shape %d (int): err=%v complete=%v bytes=%d", i, err, res.Complete, res.TotalBytes)
				}
			default:
				res, _, err := RunSharedPreparedShapeScan(
					context.Background(),
					db,
					k,
					lim,
					func(_ context.Context, visit func(string, func() (*models.Mock, error)) bool) error {
						for j := 0; j < 32; j++ {
							if !visit("m", func() (*models.Mock, error) { return &models.Mock{Name: "m"}, nil }) {
								return nil
							}
						}
						return nil
					},
					func(_ *models.Mock) (prepEntry, int64, bool) {
						return prepEntry{id: i}, 1024, true
					},
					func(sum *prepSummary, _ prepEntry, _ int64) {
						sum.count++
					},
				)
				if err != nil || !res.Complete || res.TotalBytes != perShapeB || res.Summary.count != 32 {
					errs <- fmt.Errorf("shape %d (prepared): err=%v complete=%v bytes=%d sum=%+v", i, err, res.Complete, res.TotalBytes, res.Summary)
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	stats := InspectShapeScanStoreStats(db)
	if stats.TotalBytes <= 0 || stats.TotalBytes > globalCapB {
		t.Fatalf("final global TotalBytes = %d, want in (0, %d]", stats.TotalBytes, globalCapB)
	}
	if stats.PeakTotalBytes > globalCapB {
		t.Fatalf("PeakTotalBytes across 200 distinct shapes/4 kinds/3 types = %d, exceeded hard cap %d", stats.PeakTotalBytes, globalCapB)
	}
	if stats.Buckets == 0 || stats.Buckets > int(globalCapB/perShapeB) {
		t.Fatalf("final Buckets = %d, want in [1, %d]", stats.Buckets, globalCapB/perShapeB)
	}
	if stats.PeakActiveBuilds == 0 || stats.PeakActiveBuilds > DefaultShapeScanMaxConcurrentBuilds {
		t.Fatalf("PeakActiveBuilds = %d, want in [1, %d]", stats.PeakActiveBuilds, DefaultShapeScanMaxConcurrentBuilds)
	}
	if stats.ActiveBuilds != 0 {
		t.Fatalf("ActiveBuilds after completion = %d, want 0", stats.ActiveBuilds)
	}

	// 3. Cross-Kind snapshot isolation: advancing HTTP's outsideRev prunes ONLY
	//    HTTP buckets and decrements global totalBytes while keeping HTTP2 warm.
	db2 := newFakeShapeScanStore(51)
	db2.revByKind = map[models.Kind]uint64{models.HTTP: 1, models.HTTP2: 1}
	kH1 := ShapeScanKey{Kind: models.HTTP, SubKind: 1, Shape: "GET /h1"}
	kH2 := ShapeScanKey{Kind: models.HTTP2, SubKind: 1, Shape: "POST /h2"}
	if _, _, err := RunSharedShapeScan(context.Background(), db2, kH1, lim, func(_ context.Context, emit func(string, int64) bool) error {
		emit("h1-v1", 4096)
		return nil
	}); err != nil {
		t.Fatalf("seed h1: %v", err)
	}
	if _, _, err := RunSharedShapeScan(context.Background(), db2, kH2, lim, func(_ context.Context, emit func(string, int64) bool) error {
		emit("h2-v1", 4096)
		return nil
	}); err != nil {
		t.Fatalf("seed h2: %v", err)
	}
	if st := InspectShapeScanStoreStats(db2); st.TotalBytes != 8192 || st.Buckets != 2 {
		t.Fatalf("seeded stats = %+v, want 8192 B / 2 buckets", st)
	}
	// Advance HTTP outsideRev only.
	db2.mu.Lock()
	db2.revByKind[models.HTTP] = 2
	db2.mu.Unlock()
	rH1, hitH1, errH1 := RunSharedShapeScan(context.Background(), db2, kH1, lim, func(_ context.Context, emit func(string, int64) bool) error {
		emit("h1-v2", 2048)
		return nil
	})
	if errH1 != nil || hitH1 || len(rH1.Items) != 1 || rH1.Items[0] != "h1-v2" {
		t.Fatalf("HTTP after HTTP outsideRev bump: r=%+v hit=%v err=%v", rH1, hitH1, errH1)
	}
	// HTTP2 MUST still hit warm cache without rebuilding!
	rH2, hitH2, errH2 := RunSharedShapeScan(context.Background(), db2, kH2, lim, func(_ context.Context, _ func(string, int64) bool) error {
		t.Fatal("HTTP2 bucket must NOT be wiped by HTTP outsideRev advance")
		return nil
	})
	if errH2 != nil || !hitH2 || len(rH2.Items) != 1 || rH2.Items[0] != "h2-v1" {
		t.Fatalf("HTTP2 warm check: r=%+v hit=%v err=%v", rH2, hitH2, errH2)
	}
	if st := InspectShapeScanStoreStats(db2); st.TotalBytes != 6144 || st.Buckets != 2 {
		t.Fatalf("post-HTTP-prune stats = %+v, want 6144 B / 2 buckets", st)
	}
}

func TestRunSharedShapeScan_DirectScanMidMoveReportsCompleteFalse(t *testing.T) {
	t.Run("direct_scan_recgen_move_mid_scan", func(t *testing.T) {
		db := newFakeShapeScanStore(60)
		// Force direct path via non-kept stageGen.
		db.stageGen = ElsewhereGeneration + 3
		key := ShapeScanKey{Kind: models.HTTP, SubKind: 1, Shape: "GET /direct-recgen"}
		res, hit, err := RunSharedShapeScan(
			context.Background(),
			db,
			key,
			ShapeScanLimits{},
			func(_ context.Context, _ func(string, int64) bool) error {
				db.mu.Lock()
				db.recGen++
				db.mu.Unlock()
				return nil
			},
		)
		if err != nil || hit {
			t.Fatalf("direct recGen move: hit=%v err=%v", hit, err)
		}
		if res.Complete {
			t.Fatal("direct scan saw recGen move mid-scan and returned Complete=true, want false")
		}
	})

	t.Run("direct_scan_stagegen_move_mid_scan", func(t *testing.T) {
		db := newFakeShapeScanStore(61)
		// Force direct path via zero outsideRev.
		db.outsideRev = 0
		key := ShapeScanKey{Kind: models.HTTP, SubKind: 2, Shape: "GET /direct-stagegen"}
		res, hit, err := RunSharedShapeScan(
			context.Background(),
			db,
			key,
			ShapeScanLimits{},
			func(_ context.Context, _ func(string, int64) bool) error {
				db.mu.Lock()
				db.stageGen++
				db.mu.Unlock()
				return nil
			},
		)
		if err != nil || hit {
			t.Fatalf("direct stageGen move: hit=%v err=%v", hit, err)
		}
		if res.Complete {
			t.Fatal("direct scan saw stageGen move mid-scan and returned Complete=true, want false")
		}
	})

	t.Run("direct_scan_already_restaged_view", func(t *testing.T) {
		db := newFakeShapeScanStore(62)
		restaged := &fakeHeldView{
			root:       db,
			recGen:     62,
			stageGen:   RestagedGeneration,
			outsideRev: RestagedGeneration,
			curPause:   0,
			hasPause:   true,
		}
		key := ShapeScanKey{Kind: models.HTTP, SubKind: 3, Shape: "GET /direct-restaged"}
		res, hit, err := RunSharedShapeScan(
			context.Background(),
			restaged,
			key,
			ShapeScanLimits{},
			func(_ context.Context, _ func(string, int64) bool) error {
				return nil
			},
		)
		if err != nil || hit {
			t.Fatalf("restaged direct scan: hit=%v err=%v", hit, err)
		}
		if res.Complete {
			t.Fatal("already-restaged held view direct scan returned Complete=true, want false")
		}
	})
}
