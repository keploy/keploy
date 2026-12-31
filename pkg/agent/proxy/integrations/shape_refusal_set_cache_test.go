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

type shapeRefusalSetWideTestDB struct {
	*shapeRefusalStructuralTestDB
	viewMu    sync.Mutex
	openTest  string
	windows   *models.WindowSchedule
	reached   int
	setEnd    bool
	before1st bool
}

func newShapeRefusalSetWideTestDB(numTests int) *shapeRefusalSetWideTestDB {
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	wins := make([]models.TestWindow, numTests)
	for i := 0; i < numTests; i++ {
		st := base.Add(time.Duration(i*30) * time.Second)
		wins[i] = models.TestWindow{
			TestCase: fmt.Sprintf("test-%d", i+1),
			Start:    st,
			End:      st.Add(10 * time.Second),
		}
	}
	return &shapeRefusalSetWideTestDB{
		shapeRefusalStructuralTestDB: newShapeRefusalStructuralTestDB(),
		windows:                      models.NewWindowSchedule(wins),
		reached:                      0,
		before1st:                    true,
	}
}

func (d *shapeRefusalSetWideTestDB) SequenceView() (SequenceView, bool) {
	d.viewMu.Lock()
	tName := d.openTest
	d.viewMu.Unlock()
	return SequenceView{Test: tName}, true
}

func (d *shapeRefusalSetWideTestDB) RunPlace() models.RunPlace {
	d.viewMu.Lock()
	w := d.windows
	r := d.reached
	end := d.setEnd
	d.viewMu.Unlock()
	return models.RunPlace{
		Windows: w,
		Reached: r,
		SetEnd:  end,
		Staging: d.StagingEpoch(),
	}
}

func (d *shapeRefusalSetWideTestDB) RunPlaceChanged() <-chan struct{} { return nil }
func (d *shapeRefusalSetWideTestDB) IdleUntilRunPlaceChanges(<-chan struct{}, func() func()) (func(), bool) {
	return nil, false
}
func (d *shapeRefusalSetWideTestDB) OpenTestRecordings() []*models.Mock { return nil }
func (d *shapeRefusalSetWideTestDB) ClaimHold(string) bool              { return false }

func (d *shapeRefusalSetWideTestDB) startTest(idx int) {
	d.viewMu.Lock()
	d.openTest = fmt.Sprintf("test-%d", idx+1)
	d.reached = models.RunOpen(idx)
	d.before1st = false
	d.viewMu.Unlock()
	d.stageGen.Add(1)
	d.structGen.Add(1)
	d.outsideRev.Add(1)
	d.structOutRev.Add(1)
	// Simulate keploy mock replay SetScopeMocks epoch move within the same set.
	d.mu.Lock()
	d.epoch++
	d.mu.Unlock()
}

func (d *shapeRefusalSetWideTestDB) enterPauseAfter(idx int) {
	d.viewMu.Lock()
	d.openTest = ""
	d.reached = models.RunEnd(idx)
	d.before1st = false
	d.viewMu.Unlock()
	d.stageGen.Add(1)
	d.structGen.Add(1)
	d.outsideRev.Add(1)
	d.structOutRev.Add(1)
}

// fireMidSetWindowSlide simulates a mid-set SetMocksWithWindow that invokes
// WhenRestaged callbacks without advancing RecordedSetGen.
func (d *shapeRefusalSetWideTestDB) fireMidSetWindowSlide() {
	d.mu.Lock()
	cbs := make([]func(), 0, len(d.restage))
	for _, fn := range d.restage {
		cbs = append(cbs, fn)
	}
	d.restage = make(map[any]func())
	d.mu.Unlock()
	for _, fn := range cbs {
		fn()
	}
}

func (d *shapeRefusalSetWideTestDB) closeStore() {
	d.mu.Lock()
	d.recGen = 0
	d.epoch = 0
	cbs := make([]func(), 0, len(d.restage))
	for _, fn := range d.restage {
		cbs = append(cbs, fn)
	}
	d.restage = make(map[any]func())
	d.mu.Unlock()
	for _, fn := range cbs {
		fn()
	}
}

func TestShapeRefusalIndex_SetWide_100TestStartsOneBuild(t *testing.T) {
	const numTests = 100
	db := newShapeRefusalSetWideTestDB(numTests)
	mocks := []*models.Mock{
		makeShapeRefusalMock("rec-1", "cust-001"),
		makeShapeRefusalMock("rec-2", "cust-002"),
	}
	var streamCalls atomic.Int64
	cfg := ShapeRefusalConfig{
		Kind:  models.HTTP,
		Shape: "POST:/orders-100-starts",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			streamCalls.Add(1)
			for _, m := range mocks {
				if !visit(m) {
					return nil
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
			return ShapeRefusalRecordingFacts{
				Name: m.Name,
				Keys: []ShapeRefusalKey{
					{Field: "body.customer_id", Value: m.Spec.Metadata["id"], Who: true},
				},
			}
		},
	}

	ResetShapeRefusalStatsForTest()
	var firstIdx *ShapeRefusalIndex

	for i := 0; i < numTests; i++ {
		db.startTest(i)
		resOpen := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
		if resOpen.Err != nil || resOpen.Status != ShapeRefusalBuildComplete || resOpen.Index == nil {
			t.Fatalf("test-%d open build failed: %+v", i+1, resOpen)
		}
		if firstIdx == nil {
			firstIdx = resOpen.Index
		} else if resOpen.Index != firstIdx {
			t.Fatalf("test-%d open returned a rebuilt index pointer; want single immutable index across all 100 test starts", i+1)
		}
		if q := resOpen.Index.Query([]ShapeRefusalKey{{Field: "body.customer_id", Value: "cust-stranger", Who: true}}, true, nil); q.Outcome != ShapeRefusalDefinitelyNone {
			t.Fatalf("test-%d open stranger must refuse, got %+v", i+1, q)
		}

		db.enterPauseAfter(i)
		// Run a normal pause-scoped shared shape scan in the same unified
		// shapeScanStore so pause/kind resets exercise cross-entry isolation.
		_, _, err := RunSharedShapeScan[string](
			context.Background(),
			db,
			ShapeScanKey{Kind: models.HTTP, SubKind: 7, Shape: "pause-scoped-neighbor"},
			ShapeScanLimits{MaxItems: 8, MaxBytes: 1024},
			func(_ context.Context, emit func(string, int64) bool) error {
				emit("neighbor", 64)
				return nil
			},
		)
		if err != nil {
			t.Fatalf("pause-%d neighbor scan failed: %v", i+1, err)
		}
		if i%20 == 10 {
			db.fireMidSetWindowSlide()
		}
		resPause := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
		if resPause.Err != nil || resPause.Status != ShapeRefusalBuildComplete || resPause.Index != firstIdx {
			t.Fatalf("pause-%d expected cached immutable index, got %+v", i+1, resPause)
		}
	}

	builds, hits := ShapeRefusalStatsForTest()
	if builds != 1 {
		t.Fatalf("100 test starts + 100 pauses built ShapeRefusalIndex %d times, want 1 (streamCalls=%d hits=%d)",
			builds, streamCalls.Load(), hits)
	}
	if streamCalls.Load() != 1 {
		t.Fatalf("expected 1 stream pass across 100 test starts, got %d", streamCalls.Load())
	}
	if hits < 2*numTests-1 {
		t.Fatalf("expected >=%d cache hits across 100 test starts + pauses, got %d", 2*numTests-1, hits)
	}
}

func TestShapeRefusalIndex_SetWide_DropsOnNewSetRulesAndClose(t *testing.T) {
	db := newShapeRefusalSetWideTestDB(3)
	curCust := "cust-set-1"
	var streamCalls atomic.Int64
	cfg := ShapeRefusalConfig{
		Kind:  models.HTTP,
		Shape: "POST:/orders-lifecycle",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			streamCalls.Add(1)
			visit(makeShapeRefusalMock("rec-live", curCust))
			return nil
		},
		Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
			return ShapeRefusalRecordingFacts{
				Name: m.Name,
				Keys: []ShapeRefusalKey{
					{Field: "body.customer_id", Value: m.Spec.Metadata["id"], Who: true},
				},
			}
		},
	}

	ResetShapeRefusalStatsForTest()
	db.startTest(0)
	res1 := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
	if res1.Err != nil || res1.Status != ShapeRefusalBuildComplete || res1.Index == nil {
		t.Fatalf("set 1 build failed: %+v", res1)
	}
	st1 := InspectShapeScanStoreStats(db)
	if st1.Buckets != 1 || st1.TotalBytes == 0 {
		t.Fatalf("expected 1 cached bucket in set 1, got %+v", st1)
	}

	// New test set: old set index is dropped immediately and rebuilt once.
	curCust = "cust-set-2"
	db.triggerRestage()
	if stDrop := InspectShapeScanStoreStats(db); stDrop.Buckets != 0 || stDrop.TotalBytes != 0 {
		t.Fatalf("new set restage must drop previous set index immediately, got %+v", stDrop)
	}
	res2 := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
	if res2.Err != nil || res2.Status != ShapeRefusalBuildComplete || res2.Index == nil {
		t.Fatalf("set 2 build failed: %+v", res2)
	}
	if q := res2.Index.Query([]ShapeRefusalKey{{Field: "body.customer_id", Value: "cust-set-1", Who: true}}, true, nil); q.Outcome != ShapeRefusalDefinitelyNone {
		t.Fatalf("set 1 key must not linger in set 2 index, got %+v", q)
	}
	if q := res2.Index.Query([]ShapeRefusalKey{{Field: "body.customer_id", Value: "cust-set-2", Who: true}}, true, nil); q.Outcome != ShapeRefusalHasCandidates {
		t.Fatalf("set 2 key must match in set 2 index, got %+v", q)
	}
	if st2 := InspectShapeScanStoreStats(db); st2.Buckets != 1 {
		t.Fatalf("expected 1 bucket (old set dropped, not accumulated), got %+v", st2)
	}

	// Rules change: old rules index is dropped and rebuilt once.
	curCust = "cust-rules-2"
	unreg := models.RegisterConsumerLoop(models.Kind("shape-refusal-set-cache-rules-test"), func(*models.Mock) models.ConsumerLoopInfo {
		return models.ConsumerLoopInfo{}
	})
	defer unreg()
	res3 := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
	if res3.Err != nil || res3.Status != ShapeRefusalBuildComplete || res3.Index == nil {
		t.Fatalf("rules-changed build failed: %+v", res3)
	}
	if q := res3.Index.Query([]ShapeRefusalKey{{Field: "body.customer_id", Value: "cust-rules-2", Who: true}}, true, nil); q.Outcome != ShapeRefusalHasCandidates {
		t.Fatalf("rules-changed index must reflect new build, got %+v", q)
	}
	if st3 := InspectShapeScanStoreStats(db); st3.Buckets != 1 {
		t.Fatalf("expected 1 bucket after rules move, got %+v", st3)
	}

	// Close store: memory dropped immediately.
	db.fireMidSetWindowSlide()
	db.closeStore()
	if stClosed := InspectShapeScanStoreStats(db); stClosed.Buckets != 0 || stClosed.TotalBytes != 0 {
		t.Fatalf("closing store must drop set-wide index memory immediately, got %+v", stClosed)
	}

	builds, _ := ShapeRefusalStatsForTest()
	if builds != 3 || streamCalls.Load() != 3 {
		t.Fatalf("expected exactly 3 builds (set1, set2, rules2), got builds=%d streamCalls=%d", builds, streamCalls.Load())
	}
}

func TestShapeRefusalIndex_SetWide_Concurrent200CallersAndStaleHeldScope(t *testing.T) {
	const numTests = 100
	db := newShapeRefusalSetWideTestDB(numTests)
	mocks := []*models.Mock{
		makeShapeRefusalMock("rec-a", "cust-alpha"),
		makeShapeRefusalMock("rec-b", "cust-beta"),
	}
	var streamCalls atomic.Int64
	cfg := ShapeRefusalConfig{
		Kind:  models.HTTP,
		Shape: "POST:/orders-200c-race",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			streamCalls.Add(1)
			time.Sleep(5 * time.Millisecond)
			for _, m := range mocks {
				if !visit(m) {
					return nil
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
			return ShapeRefusalRecordingFacts{
				Name: m.Name,
				Keys: []ShapeRefusalKey{
					{Field: "body.customer_id", Value: m.Spec.Metadata["id"], Who: true},
				},
			}
		},
	}

	ResetShapeRefusalStatsForTest()
	const nCallers = 200
	var wg sync.WaitGroup
	start := make(chan struct{})
	for c := 0; c < nCallers; c++ {
		wg.Add(1)
		go func(ci int) {
			defer wg.Done()
			<-start
			if ci%2 == 0 {
				db.startTest(ci % numTests)
			} else {
				db.enterPauseAfter(ci % numTests)
			}
			res := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
			if res.Err != nil || res.Status != ShapeRefusalBuildComplete || res.Index == nil {
				t.Errorf("caller %d failed: %+v", ci, res)
				return
			}
			if q := res.Index.Query([]ShapeRefusalKey{{Field: "body.customer_id", Value: "cust-alpha", Who: true}}, true, nil); q.Outcome != ShapeRefusalHasCandidates {
				t.Errorf("caller %d expected cust-alpha candidate, got %+v", ci, q)
			}
		}(c)
	}
	close(start)
	wg.Wait()

	builds, _ := ShapeRefusalStatsForTest()
	if builds != 1 || streamCalls.Load() != 1 {
		t.Fatalf("200 concurrent callers across test starts/pauses must build once, got builds=%d streamCalls=%d",
			builds, streamCalls.Load())
	}

	// Advance to Set 2 and verify a straggling Set-1 heldScope neither wipes
	// nor poisons Set 2's warm cache.
	db.triggerRestage()
	set2Cfg := cfg
	set2Cfg.Stream = func(_ context.Context, visit func(*models.Mock) bool) error {
		streamCalls.Add(1)
		visit(makeShapeRefusalMock("rec-s2", "cust-set2"))
		return nil
	}
	resSet2 := LoadOrBuildShapeRefusalIndex(context.Background(), db, set2Cfg)
	if resSet2.Err != nil || resSet2.Status != ShapeRefusalBuildComplete {
		t.Fatalf("set 2 build failed: %+v", resSet2)
	}
	olderHeld := &shapeRefusalHeldScopeDB{
		shapeRefusalTestDB: db.shapeRefusalTestDB,
		ownRecGen:          1,
		ownEpoch:           1,
	}
	_ = LoadOrBuildShapeRefusalIndex(context.Background(), olderHeld, cfg)
	buildsBefore := streamCalls.Load()
	resAfter := LoadOrBuildShapeRefusalIndex(context.Background(), db, set2Cfg)
	if resAfter.Err != nil || resAfter.Index != resSet2.Index {
		t.Fatalf("older-set heldScope wiped or replaced Set 2 warm index")
	}
	if streamCalls.Load() != buildsBefore {
		t.Fatalf("older-set heldScope forced Set 2 rebuild")
	}
}

func TestShapeRefusalIndex_SetWide_MidBuildWindowSlideStillDropsOnClose(t *testing.T) {
	db := newShapeRefusalSetWideTestDB(3)
	db.startTest(0)

	entered := make(chan struct{})
	release := make(chan struct{})
	cfg := ShapeRefusalConfig{
		Kind:  models.HTTP,
		Shape: "POST:/orders-mid-build-slide",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			close(entered)
			<-release
			visit(makeShapeRefusalMock("rec-1", "cust-mid-1"))
			return nil
		},
		Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
			return ShapeRefusalRecordingFacts{
				Name: m.Name,
				Keys: []ShapeRefusalKey{
					{Field: "body.customer_id", Value: m.Spec.Metadata["id"], Who: true},
				},
			}
		},
	}

	done := make(chan ShapeRefusalResult, 1)
	go func() {
		done <- LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
	}()

	// Wait until the cold SetWide build is in-flight (len(buckets)==0, len(inFlight)==1),
	// then fire a mid-set WhenRestaged window slide before the leader publishes.
	<-entered
	db.fireMidSetWindowSlide()
	close(release)

	res := <-done
	if res.Err != nil || res.Status != ShapeRefusalBuildComplete || res.Index == nil {
		t.Fatalf("mid-build slide build failed: %+v", res)
	}
	if st := InspectShapeScanStoreStats(db); st.Buckets != 1 || st.TotalBytes == 0 {
		t.Fatalf("expected published SetWide bucket after mid-build slide, got %+v", st)
	}

	// Without any further lookup, closing the store MUST still fire the
	// WhenRestaged callback and release the cached SetWide index immediately.
	db.closeStore()
	if st := InspectShapeScanStoreStats(db); st.Buckets != 0 || st.TotalBytes != 0 {
		t.Fatalf("SetWide bucket leaked across closeStore after mid-build WhenRestaged: %+v", st)
	}
}

type hookableSetWideTestDB struct {
	*shapeRefusalSetWideTestDB
	hookMu       sync.Mutex
	onWhenRestag func(slot any, release func(), register func())
}

func (d *hookableSetWideTestDB) WhenRestaged(slot any, release func()) {
	d.hookMu.Lock()
	hook := d.onWhenRestag
	d.hookMu.Unlock()
	register := func() {
		d.shapeRefusalSetWideTestDB.WhenRestaged(slot, release)
	}
	if hook != nil {
		hook(slot, release, register)
		return
	}
	register()
}

func (d *hookableSetWideTestDB) setWhenRestagedHook(fn func(slot any, release func(), register func())) {
	d.hookMu.Lock()
	d.onWhenRestag = fn
	d.hookMu.Unlock()
}

func makeSingleMockSetWideCfg(shape, cust string) ShapeRefusalConfig {
	return ShapeRefusalConfig{
		Kind:  models.HTTP,
		Shape: shape,
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			visit(makeShapeRefusalMock("rec-1", cust))
			return nil
		},
		Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
			return ShapeRefusalRecordingFacts{
				Name: m.Name,
				Keys: []ShapeRefusalKey{
					{Field: "body.customer_id", Value: m.Spec.Metadata["id"], Who: true},
				},
			}
		},
	}
}

func TestShapeRefusalIndex_SetWide_AsyncMidSetSlideDuringRegisterStillDropsOnClose(t *testing.T) {
	base := newShapeRefusalSetWideTestDB(3)
	db := &hookableSetWideTestDB{shapeRefusalSetWideTestDB: base}
	db.startTest(0)

	cfg := makeSingleMockSetWideCfg("POST:/orders-async-rearm-race", "cust-async-1")
	res := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
	if res.Err != nil || res.Status != ShapeRefusalBuildComplete || res.Index == nil {
		t.Fatalf("initial build failed: %+v", res)
	}
	if st := InspectShapeScanStoreStats(db); st.Buckets != 1 || st.TotalBytes == 0 {
		t.Fatalf("expected 1 cached SetWide bucket, got %+v", st)
	}

	// Simulate the real MockManager preemption window: M1 registers cb2 into
	// restaged and unlocks restagedMu, then M2 runs a second mid-set window
	// slide invoking cb2 BEFORE M1 returns from WhenRestaged.
	var firedOnce atomic.Bool
	db.setWhenRestagedHook(func(_ any, _ func(), register func()) {
		register()
		if firedOnce.CompareAndSwap(false, true) {
			done := make(chan struct{})
			go func() {
				defer close(done)
				db.fireMidSetWindowSlide()
			}()
			<-done
		}
	})

	// Slide 1 fires cb1 -> calls armWhenRestaged -> triggers concurrent Slide 2
	// before WhenRestaged returns on Slide 1's goroutine.
	db.fireMidSetWindowSlide()
	db.setWhenRestagedHook(nil)

	// Without any further lookup, closing the store MUST drop the cached bucket.
	db.closeStore()
	if st := InspectShapeScanStoreStats(db); st.Buckets != 0 || st.TotalBytes != 0 {
		t.Fatalf("SetWide bucket leaked across closeStore after async mid-set slide during WhenRestaged: %+v", st)
	}
}

func TestShapeRefusalIndex_SetWide_SyncSameSetWhenRestagedFailsClosedOnClose(t *testing.T) {
	base := newShapeRefusalSetWideTestDB(3)
	db := &hookableSetWideTestDB{shapeRefusalSetWideTestDB: base}
	db.startTest(0)

	cfg := makeSingleMockSetWideCfg("POST:/orders-sync-rearm", "cust-sync-1")
	res := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
	if res.Err != nil || res.Status != ShapeRefusalBuildComplete || res.Index == nil {
		t.Fatalf("initial build failed: %+v", res)
	}

	// Pathological Restaged implementation invoking release synchronously while
	// sameSet remains true must never stack-overflow and must never leave
	// unhooked buckets alive across closeStore.
	var syncCalls atomic.Int32
	db.setWhenRestagedHook(func(_ any, release func(), _ func()) {
		if syncCalls.Add(1) <= 10 {
			release()
		}
	})

	db.fireMidSetWindowSlide()
	db.setWhenRestagedHook(nil)

	db.closeStore()
	if st := InspectShapeScanStoreStats(db); st.Buckets != 0 || st.TotalBytes != 0 {
		t.Fatalf("SetWide bucket leaked across closeStore after sync sameSet WhenRestaged: %+v", st)
	}
}

func TestShapeRefusalIndex_SetWide_PostRegistrationSetAndRulesMoveDropStale(t *testing.T) {
	t.Run("set_advances_before_WhenRestaged_returns", func(t *testing.T) {
		base := newShapeRefusalSetWideTestDB(3)
		db := &hookableSetWideTestDB{shapeRefusalSetWideTestDB: base}
		db.startTest(0)

		cfg := makeSingleMockSetWideCfg("POST:/orders-postreg-set", "cust-set1")
		if res := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg); res.Err != nil || res.Index == nil {
			t.Fatalf("initial build failed: %+v", res)
		}

		// During re-arm, Set 2 stages (recGen advances) without firing the new cb.
		var bumped atomic.Bool
		db.setWhenRestagedHook(func(_ any, _ func(), register func()) {
			register()
			if bumped.CompareAndSwap(false, true) {
				db.mu.Lock()
				db.recGen++
				db.epoch++
				db.mu.Unlock()
			}
		})

		db.fireMidSetWindowSlide()
		db.setWhenRestagedHook(nil)

		if st := InspectShapeScanStoreStats(db); st.Buckets != 0 || st.TotalBytes != 0 {
			t.Fatalf("Set 1 bucket survived into Set 2 after post-registration recGen move: %+v", st)
		}
	})

	t.Run("rules_advance_before_WhenRestaged_returns", func(t *testing.T) {
		base := newShapeRefusalSetWideTestDB(3)
		db := &hookableSetWideTestDB{shapeRefusalSetWideTestDB: base}
		db.startTest(0)

		cfg := makeSingleMockSetWideCfg("POST:/orders-postreg-rules", "cust-rules1")
		if res := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg); res.Err != nil || res.Index == nil {
			t.Fatalf("initial build failed: %+v", res)
		}

		var bumped atomic.Bool
		db.setWhenRestagedHook(func(_ any, _ func(), register func()) {
			register()
			if bumped.CompareAndSwap(false, true) {
				models.MockRulesChanged()
			}
		})

		db.fireMidSetWindowSlide()
		db.setWhenRestagedHook(nil)

		if st := InspectShapeScanStoreStats(db); st.Buckets != 0 || st.TotalBytes != 0 {
			t.Fatalf("Set 1 bucket survived after post-registration rulesGen move: %+v", st)
		}
	})
}

func TestShapeRefusalIndex_SetWide_LeaderNeedRearmRunsBeforeWakingWaiter(t *testing.T) {
	base := newShapeRefusalSetWideTestDB(3)
	db := &hookableSetWideTestDB{shapeRefusalSetWideTestDB: base}
	db.startTest(0)

	entered := make(chan struct{})
	release := make(chan struct{})
	cfg := ShapeRefusalConfig{
		Kind:  models.HTTP,
		Shape: "POST:/orders-leader-need-rearm",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			close(entered)
			<-release
			visit(makeShapeRefusalMock("rec-1", "cust-needrearm"))
			return nil
		},
		Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
			return ShapeRefusalRecordingFacts{
				Name: m.Name,
				Keys: []ShapeRefusalKey{
					{Field: "body.customer_id", Value: m.Spec.Metadata["id"], Who: true},
				},
			}
		},
	}

	leaderDone := make(chan ShapeRefusalResult, 1)
	go func() {
		leaderDone <- LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
	}()
	<-entered

	// Launch a waiter coalescing onto the leader's inFlight call. Both leader
	// and waiter have already passed line 1005's initial armWhenRestaged.
	waiterDone := make(chan ShapeRefusalResult, 1)
	var rearmCount atomic.Int32
	var rearmDone atomic.Bool
	var waiterSawRearmed atomic.Bool
	go func() {
		res := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
		waiterSawRearmed.Store(rearmDone.Load())
		waiterDone <- res
	}()

	// Wait briefly for the waiter to block on <-inFlight.done.
	time.Sleep(20 * time.Millisecond)

	// Simulate the exact race window where a mid-build WhenRestaged callback
	// cleared store.hooked=false and paused before calling armWhenRestaged:
	// leader publishes with needRearm=!store.hooked == true.
	raw, kept := Keep(unwrapShapeScanBase(db), shapeScanStoreSlot{}, func() any { return newShapeScanStore() })
	if !kept {
		t.Fatalf("expected kept shapeScanStore")
	}
	store := raw.(*shapeScanStore)
	store.mu.Lock()
	store.hooked = false
	store.mu.Unlock()

	db.setWhenRestagedHook(func(_ any, _ func(), register func()) {
		// Sleep briefly so if close(call.done) ran before needRearm, the waiter
		// wakes and observes rearmDone == false.
		time.Sleep(30 * time.Millisecond)
		register()
		rearmCount.Add(1)
		rearmDone.Store(true)
	})

	close(release)

	wRes := <-waiterDone
	lRes := <-leaderDone
	if wRes.Err != nil || lRes.Err != nil || wRes.Index == nil || lRes.Index != wRes.Index {
		t.Fatalf("coalesced leader/waiter failed: leader=%+v waiter=%+v", lRes, wRes)
	}
	if rearmCount.Load() == 0 {
		t.Fatalf("expected leader needRearm to execute WhenRestaged, got rearmCount=0")
	}
	if !waiterSawRearmed.Load() {
		t.Fatalf("waiter woke up before leader finished needRearm WhenRestaged")
	}

	db.setWhenRestagedHook(nil)
	db.closeStore()
	if st := InspectShapeScanStoreStats(db); st.Buckets != 0 || st.TotalBytes != 0 {
		t.Fatalf("SetWide bucket leaked across closeStore after leader needRearm: %+v", st)
	}
}
