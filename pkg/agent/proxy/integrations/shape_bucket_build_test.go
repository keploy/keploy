package integrations

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// stagingBucketTestDB is a controllable MockMemDb test double for staging-scoped
// ShapeBucketIndex build, size, concurrency, and name-hydration invariants.
type stagingBucketTestDB struct {
	MockMemDb
	mu          sync.Mutex
	recGen      uint64
	rulesGen    uint64
	outsideRev  uint64
	stageGen    uint64
	curPause    int
	hasPause    bool
	sched       *models.WindowSchedule
	openTest    string
	beforeFirst bool
	outsideView bool
	ownRepeat   bool
	suppressed  bool
	optedOut    bool

	onRestage []func()
	kept      map[any]any

	byNameMocks map[string]*models.Mock
	byNameCalls atomic.Int64
}

func newStagingBucketTestDB() *stagingBucketTestDB {
	return &stagingBucketTestDB{
		recGen:      1,
		rulesGen:    1,
		outsideRev:  1,
		stageGen:    1,
		outsideView: true,
		kept:        make(map[any]any),
		byNameMocks: make(map[string]*models.Mock),
	}
}

func (d *stagingBucketTestDB) GetFilteredMocks() ([]*models.Mock, error)   { return nil, nil }
func (d *stagingBucketTestDB) GetUnFilteredMocks() ([]*models.Mock, error) { return nil, nil }
func (d *stagingBucketTestDB) UpdateUnFilteredMock(_, _ *models.Mock) bool { return false }
func (d *stagingBucketTestDB) DeleteFilteredMock(_ models.Mock) bool       { return false }
func (d *stagingBucketTestDB) DeleteUnFilteredMock(_ models.Mock) bool     { return false }
func (d *stagingBucketTestDB) GetMySQLCounts() (int, int, int)             { return 0, 0, 0 }
func (d *stagingBucketTestDB) CurrentTestWindow() (time.Time, time.Time) {
	return time.Time{}, time.Time{}
}
func (d *stagingBucketTestDB) IsTestWindowActive() bool                 { return false }
func (d *stagingBucketTestDB) GetSessionMocks() ([]*models.Mock, error) { return nil, nil }

func (d *stagingBucketTestDB) RecordedSetGen() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.recGen
}

func (d *stagingBucketTestDB) MockRulesGeneration() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.rulesGen
}

func (d *stagingBucketTestDB) OutsidePoolRevision(_ models.Kind) uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.outsideRev
}

func (d *stagingBucketTestDB) StagingGeneration(_ models.Kind) uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stageGen
}

func (d *stagingBucketTestDB) CurrentPauseIndex() (int, *models.WindowSchedule, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.curPause, d.sched, d.hasPause
}

func (d *stagingBucketTestDB) RunPlace() models.RunPlace {
	d.mu.Lock()
	defer d.mu.Unlock()
	return models.RunPlace{
		Windows: d.sched,
		Reached: d.curPause * 2,
	}
}

func (d *stagingBucketTestDB) RunPlaceChanged() <-chan struct{} { return nil }
func (d *stagingBucketTestDB) IdleUntilRunPlaceChanges(_ <-chan struct{}, _ func() func()) (func(), bool) {
	return nil, false
}
func (d *stagingBucketTestDB) OpenTestRecordings() []*models.Mock { return nil }
func (d *stagingBucketTestDB) ClaimHold(_ string) bool            { return false }

func (d *stagingBucketTestDB) WindowSchedule() *models.WindowSchedule {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sched
}

func (d *stagingBucketTestDB) OutsideTestView() (bool, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.outsideView, true
}

func (d *stagingBucketTestDB) OpenTestName() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.openTest
}

func (d *stagingBucketTestDB) BeforeFirstTest() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.beforeFirst
}

func (d *stagingBucketTestDB) HideBackgroundWhen(_ func() bool) MockMemDb { return d }
func (d *stagingBucketTestDB) HidesBackground() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.ownRepeat
}
func (d *stagingBucketTestDB) RefusesAnswer(_ *models.Mock) bool { return false }

func (d *stagingBucketTestDB) ExactMatchingSuppressed() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.suppressed
}

func (d *stagingBucketTestDB) StrictMockWindowOptedOut() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.optedOut
}

func (d *stagingBucketTestDB) Keep(slot any, makeNew func() any) (any, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if v, ok := d.kept[slot]; ok {
		return v, true
	}
	v := makeNew()
	d.kept[slot] = v
	return v, true
}

func (d *stagingBucketTestDB) WhenRestaged(_ any, fn func()) {
	d.mu.Lock()
	d.onRestage = append(d.onRestage, fn)
	d.mu.Unlock()
}

func (d *stagingBucketTestDB) triggerRestage() {
	d.mu.Lock()
	d.recGen++
	cbs := append([]func(){}, d.onRestage...)
	d.mu.Unlock()
	for _, fn := range cbs {
		fn()
	}
}

func (d *stagingBucketTestDB) LoadWindowMockByName(kind models.Kind, name string) (*models.Mock, error) {
	d.byNameCalls.Add(1)
	d.mu.Lock()
	mk := d.byNameMocks[name]
	d.mu.Unlock()
	if mk == nil || (kind != "" && mk.Kind != kind) {
		return nil, nil
	}
	return mk, nil
}

// stagingHeldViewWrap wraps a stagingBucketTestDB like *heldScope whose view
// moved into Elsewhere while sharing the same underlying staging base.
type stagingHeldViewWrap struct {
	*stagingBucketTestDB
	ownRepeat bool
}

func (w *stagingHeldViewWrap) BaseMockDb() MockMemDb { return w.stagingBucketTestDB }
func (w *stagingHeldViewWrap) HidesBackground() bool {
	if w.ownRepeat {
		return true
	}
	return w.stagingBucketTestDB.HidesBackground()
}

func TestShapeBucketBuild_StagingScopedAcrossViewChangesAndRevisions(t *testing.T) {
	db := newStagingBucketTestDB()
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	mocks := []*models.Mock{
		{Name: "m-1", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: t0, Metadata: map[string]string{"id": "101"}}},
		{Name: "m-2", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: t0.Add(time.Second), Metadata: map[string]string{"id": "102"}}},
	}

	var stats ShapeBucketStats
	cfg := ShapeBucketConfig{
		Kind:  models.HTTP,
		Shape: "GET /orders",
		Stats: &stats,
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range mocks {
				if !visit(m) {
					return nil
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				AnswerHasData: true,
				Slots: []ShapeBucketSlot{
					{FieldName: "id", Value: m.Spec.Metadata["id"], Class: ShapeBucketSlotPlain},
				},
			}
		},
	}

	// Build between tests (pause 0).
	idx1, fromCache1, err := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
	if err != nil || !idx1.Complete || fromCache1 || stats.Builds.Load() != 1 {
		t.Fatalf("initial build failed: err=%v complete=%v fromCache=%v builds=%d", err, idx1.Complete, fromCache1, stats.Builds.Load())
	}

	// Open test, change pause, bump stageGen/outsideRev, wrap in
	// heldScope-like BaseMockDb -> ALL MUST hit the exact same staging index!
	db.mu.Lock()
	db.openTest = "test-2"
	db.outsideView = false
	db.curPause = 3
	db.stageGen += 5
	db.outsideRev += 17
	db.mu.Unlock()

	held := &stagingHeldViewWrap{stagingBucketTestDB: db}
	idx2, fromCache2, err := GetOrBuildShapeBucketIndex(context.Background(), held, cfg)
	if err != nil || !idx2.Complete || !fromCache2 || idx2 != idx1 {
		t.Fatalf("expected staging cache hit across view/rev changes: err=%v fromCache=%v samePtr=%v", err, fromCache2, idx2 == idx1)
	}
	if stats.Builds.Load() != 1 {
		t.Fatalf("expected 1 total build across view/rev changes, got %d", stats.Builds.Load())
	}

	// Restage MUST drop and rebuild.
	db.triggerRestage()
	idx3, fromCache3, err := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
	if err != nil || !idx3.Complete || fromCache3 || idx3 == idx1 || stats.Builds.Load() != 2 {
		t.Fatalf("expected rebuild after restage: err=%v fromCache=%v samePtr=%v builds=%d", err, fromCache3, idx3 == idx1, stats.Builds.Load())
	}
}

func TestShapeBucketBuild_OwnRepeatAndBypassNeverPoisonStagingIndex(t *testing.T) {
	db := newStagingBucketTestDB()
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	var builds atomic.Int64

	cfg := ShapeBucketConfig{
		Kind:  models.HTTP,
		Shape: "GET /items",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			builds.Add(1)
			visit(&models.Mock{Name: "bg-1", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: t0, Metadata: map[string]string{"id": "42"}}})
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				AnswerHasData: true,
				Slots:         []ShapeBucketSlot{{FieldName: "id", Value: m.Spec.Metadata["id"]}},
			}
		},
	}

	// OwnRepeat caller MUST neither build nor poison cache.
	ownWrap := &stagingHeldViewWrap{stagingBucketTestDB: db, ownRepeat: true}
	idxOwn, fromCache, err := GetOrBuildShapeBucketIndex(context.Background(), ownWrap, cfg)
	if err != nil || idxOwn.Complete || fromCache || builds.Load() != 0 {
		t.Fatalf("OwnRepeat must bypass without building: err=%v complete=%v fromCache=%v builds=%d", err, idxOwn.Complete, fromCache, builds.Load())
	}

	// ExactMatchingSuppressed and StrictMockWindowOptedOut MUST bypass too.
	db.mu.Lock()
	db.suppressed = true
	db.mu.Unlock()
	if idx, _, _ := GetOrBuildShapeBucketIndex(context.Background(), db, cfg); idx.Complete || builds.Load() != 0 {
		t.Fatalf("ExactMatchingSuppressed must bypass")
	}
	db.mu.Lock()
	db.suppressed = false
	db.optedOut = true
	db.mu.Unlock()
	if idx, _, _ := GetOrBuildShapeBucketIndex(context.Background(), db, cfg); idx.Complete || builds.Load() != 0 {
		t.Fatalf("StrictMockWindowOptedOut must bypass")
	}
	db.mu.Lock()
	db.optedOut = false
	db.mu.Unlock()

	// Normal caller builds once, then OwnRepeat caller still bypasses.
	idxNorm, fromCache, err := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
	if err != nil || !idxNorm.Complete || fromCache || builds.Load() != 1 {
		t.Fatalf("normal build failed: err=%v complete=%v builds=%d", err, idxNorm.Complete, builds.Load())
	}
	if idxAgain, _, _ := GetOrBuildShapeBucketIndex(context.Background(), ownWrap, cfg); idxAgain.Complete {
		t.Fatalf("OwnRepeat must not read cached staging index")
	}
}

func TestShapeBucketBuild_MidBuildAdmitCaughtUpAndDeduped(t *testing.T) {
	db := newStagingBucketTestDB()
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	admitted := &models.Mock{Name: "m-moved", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: t0, Metadata: map[string]string{"id": "777"}}}
	baseMock := &models.Mock{Name: "m-base", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: t0, Metadata: map[string]string{"id": "100"}}}

	var residentCalls atomic.Int64
	cfg := ShapeBucketConfig{
		Kind:  models.HTTP,
		Shape: "GET /admit-race",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			visit(baseMock)
			// Simulate AdmitServedMock moving m-moved from disk to memory
			// mid-build so pass 1's disk stream skipped it.
			db.mu.Lock()
			db.outsideRev++
			db.mu.Unlock()
			return nil
		},
		StreamResident: func(_ context.Context, visit func(*models.Mock) bool) error {
			residentCalls.Add(1)
			// Yield both an already-seen mock (must dedup!) and the moved mock.
			visit(baseMock)
			visit(admitted)
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				AnswerHasData: true,
				Slots:         []ShapeBucketSlot{{FieldName: "id", Value: m.Spec.Metadata["id"]}},
			}
		},
	}

	idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
	if err != nil || !idx.Complete {
		t.Fatalf("build failed: err=%v complete=%v", err, idx.Complete)
	}
	if residentCalls.Load() != 1 {
		t.Fatalf("expected 1 resident catchup call, got %d", residentCalls.Load())
	}
	if idx.NumRecs != 2 {
		t.Fatalf("expected 2 deduplicated recordings (base+moved), got %d", idx.NumRecs)
	}
	q := idx.Query([]ShapeBucketSlot{{FieldName: "id", Value: "777"}}, ShapeBucketQueryOpts{})
	if q.NeverRecorded || len(q.Candidates) != 1 || idx.RecName(q.Candidates[0]) != "m-moved" {
		t.Fatalf("moved recording must be found after mid-build admit catchup: %+v", q)
	}
}

func TestShapeBucketBuild_200ConcurrentWaitersAcrossTestOpenShare1Build(t *testing.T) {
	db := newStagingBucketTestDB()
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	started := make(chan struct{})
	release := make(chan struct{})
	var builds atomic.Int64

	cfg := ShapeBucketConfig{
		Kind:  models.HTTP,
		Shape: "GET /200-test-open",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			if builds.Add(1) == 1 {
				close(started)
				<-release
			}
			for i := 0; i < 100; i++ {
				if !visit(&models.Mock{
					Name: fmt.Sprintf("rec-%d", i),
					Kind: models.HTTP,
					Spec: models.MockSpec{ReqTimestampMock: t0, Metadata: map[string]string{"id": fmt.Sprintf("%d", i)}},
				}) {
					return nil
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				AnswerHasData: true,
				Slots:         []ShapeBucketSlot{{FieldName: "id", Value: m.Spec.Metadata["id"]}},
			}
		},
	}

	const N = 200
	results := make([]*ShapeBucketIndex, N)
	errs := make([]error, N)
	var wg sync.WaitGroup
	wg.Add(N)
	for i := 0; i < N; i++ {
		i := i
		go func() {
			defer wg.Done()
			var callerDB MockMemDb = db
			if i%2 == 1 {
				callerDB = &stagingHeldViewWrap{stagingBucketTestDB: db}
			}
			idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), callerDB, cfg)
			results[i] = idx
			errs[i] = err
		}()
	}

	<-started
	// Open a test right in the middle of the leader's build!
	db.mu.Lock()
	db.openTest = "test-1"
	db.outsideView = false
	db.curPause = 1
	db.mu.Unlock()
	close(release)
	wg.Wait()

	if builds.Load() != 1 {
		t.Fatalf("expected exactly 1 shared build across 200 callers during test open, got %d", builds.Load())
	}
	first := results[0]
	for i := 0; i < N; i++ {
		if errs[i] != nil || results[i] == nil || !results[i].Complete || results[i] != first {
			t.Fatalf("caller %d got err=%v idx=%v (want shared %p)", i, errs[i], results[i], first)
		}
	}
}

func TestShapeBucketBuild_30k20ColsDropsLowCardinalityAndStaysCompleteUnder8MiB(t *testing.T) {
	db := newStagingBucketTestDB()
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	const numRecs = 30000
	// Build a 30k-recording shape with 20 safe columns + 1 date column:
	// Without position dropping: 30k * (24 + 10 + 20*12 + 20) = ~8.82 MB > 8 MiB!
	// Columns 0..7 are low-cardinality (2..8 distinct values: status, env, etc.).
	// Columns 8..19 are high-cardinality (30,000 distinct IDs/emails).
	// Builder must drop low-cardinality columns FIRST, keep high-cardinality columns,
	// and stay Complete=true within 8 MiB!
	alphaID := func(n int) string {
		var buf [6]byte
		for i := 5; i >= 0; i-- {
			buf[i] = byte('a' + (n % 26))
			n /= 26
		}
		return string(buf[:])
	}
	lowWords := []string{"alpha", "beta", "gamma", "delta", "epsilon", "zeta", "eta", "theta", "iota", "kappa"}
	cfg := ShapeBucketConfig{
		Kind:  models.HTTP,
		Shape: "POST /v1/orders-30k-20cols",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for i := 0; i < numRecs; i++ {
				if !visit(&models.Mock{
					Name: fmt.Sprintf("ord-%06d", i),
					Kind: models.HTTP,
					Spec: models.MockSpec{
						ReqTimestampMock: t0.Add(time.Duration(i) * time.Second),
						Metadata:         map[string]string{"idx": fmt.Sprintf("%d", i)},
					},
				}) {
					return nil
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			var idxNum int
			_, _ = fmt.Sscanf(m.Name, "ord-%06d", &idxNum)
			slots := make([]ShapeBucketSlot, 21)
			for c := 0; c < 8; c++ {
				slots[c] = ShapeBucketSlot{
					FieldName: fmt.Sprintf("low_%d", c),
					Value:     lowWords[idxNum%(c+2)],
					Class:     ShapeBucketSlotPlain,
				}
			}
			for c := 8; c < 20; c++ {
				slots[c] = ShapeBucketSlot{
					FieldName: fmt.Sprintf("high_%d", c),
					Value:     "u" + alphaID(idxNum*31+c) + "@example.com",
					Class:     ShapeBucketSlotPlain,
				}
			}
			slots[20] = ShapeBucketSlot{
				FieldName: "day",
				Value:     "2026-12-28",
				Class:     ShapeBucketSlotDate,
			}
			return ShapeBucketExtracted{
				AnswerHasData: true,
				Slots:         slots,
			}
		},
	}

	runtime.GC()
	idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
	if err != nil {
		t.Fatalf("build 30k failed: %v", err)
	}
	if !idx.Complete || idx.Truncated {
		t.Fatalf("expected Complete=true Truncated=false after dropping low-cardinality cols, got Complete=%v Truncated=%v estBytes=%d",
			idx.Complete, idx.Truncated, idx.EstimatedBytes())
	}
	if idx.EstimatedBytes() > DefaultShapeBucketMaxBytes {
		t.Fatalf("estBytes %d exceeds 8 MiB (%d)", idx.EstimatedBytes(), DefaultShapeBucketMaxBytes)
	}
	if idx.NumRecs != numRecs {
		t.Fatalf("expected %d recs, got %d", numRecs, idx.NumRecs)
	}
	// At least column 0 (2 distinct values) must have been dropped for size,
	// while high-cardinality columns 8..19 must stay SAFE and usable!
	if !idx.PosDroppedForSize(0) || !idx.PosUnsafe(0) {
		t.Fatalf("expected lowest-cardinality col 0 to be dropped for size")
	}
	for c := 8; c < 20; c++ {
		if idx.PosUnsafe(c) || idx.PosDroppedForSize(c) {
			t.Fatalf("expected high-cardinality col %d to remain safe and kept", c)
		}
	}

	// Never-recorded high-cardinality email must still return NeverRecorded=true in O(1)!
	live := make([]ShapeBucketSlot, 21)
	for c := 0; c < 8; c++ {
		live[c] = ShapeBucketSlot{FieldName: fmt.Sprintf("low_%d", c), Value: lowWords[0]}
	}
	for c := 8; c < 20; c++ {
		live[c] = ShapeBucketSlot{FieldName: fmt.Sprintf("high_%d", c), Value: "never" + alphaID(c+1000) + "@example.com"}
	}
	live[20] = ShapeBucketSlot{FieldName: "day", Value: "2026-12-29", Class: ShapeBucketSlotDate}
	q := idx.Query(live, ShapeBucketQueryOpts{Now: t0.Add(24 * time.Hour)})
	if !q.NeverRecorded {
		t.Fatalf("expected NeverRecorded=true on high-cardinality miss, got %+v", q)
	}
}

func TestShapeBucketBuild_EmptyNilPauseTimeMarkerAndPosPreferUUID(t *testing.T) {
	db := newStagingBucketTestDB()

	// 1) Empty complete scan MUST be cached and shared at minimal store cost.
	var emptyBuilds atomic.Int64
	emptyCfg := ShapeBucketConfig{
		Kind:  models.HTTP,
		Shape: "GET /empty",
		Stream: func(_ context.Context, _ func(*models.Mock) bool) error {
			emptyBuilds.Add(1)
			return nil
		},
		Extract: func(_ *models.Mock) ShapeBucketExtracted { return ShapeBucketExtracted{} },
	}
	e1, fc1, err := GetOrBuildShapeBucketIndex(context.Background(), db, emptyCfg)
	if err != nil || !e1.Complete || e1.NumRecs != 0 || fc1 || e1.EstimatedBytes() != 0 {
		t.Fatalf("empty build 1: err=%v complete=%v recs=%d fc=%v bytes=%d", err, e1.Complete, e1.NumRecs, fc1, e1.EstimatedBytes())
	}
	e2, fc2, err := GetOrBuildShapeBucketIndex(context.Background(), db, emptyCfg)
	if err != nil || !e2.Complete || !fc2 || emptyBuilds.Load() != 1 {
		t.Fatalf("empty build 2 should hit cache: err=%v fc=%v builds=%d", err, fc2, emptyBuilds.Load())
	}

	// 2) nil mock yielded to visit marks build incomplete and is NEVER cached.
	var nilBuilds atomic.Int64
	nilCfg := ShapeBucketConfig{
		Kind:  models.HTTP,
		Shape: "GET /nil-mock",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			nilBuilds.Add(1)
			visit(nil)
			return nil
		},
		Extract: func(_ *models.Mock) ShapeBucketExtracted { return ShapeBucketExtracted{} },
	}
	ni, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, nilCfg)
	if err != nil || ni.Complete {
		t.Fatalf("nil mock must produce Complete=false: err=%v complete=%v", err, ni.Complete)
	}
	_, _, _ = GetOrBuildShapeBucketIndex(context.Background(), db, nilCfg)
	if nilBuilds.Load() != 2 {
		t.Fatalf("incomplete nil-mock build must not be cached: builds=%d", nilBuilds.Load())
	}

	// 3) Inside-test PauseIdx=-1, zero ReqTimestampMock -> IsZero(),
	//    and >32,767 pauses preserved via RecPauseIdx.
	tBase := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	wins := make([]models.TestWindow, 33000)
	for i := range wins {
		s := tBase.Add(time.Duration(i*10) * time.Second)
		wins[i] = models.TestWindow{TestCase: fmt.Sprintf("tc-%d", i), Start: s, End: s.Add(4 * time.Second)}
	}
	db.mu.Lock()
	db.sched = models.NewWindowSchedule(wins)
	db.hasPause = true
	db.mu.Unlock()

	mInside := &models.Mock{
		Name: "m-inside",
		Kind: models.HTTP,
		Spec: models.MockSpec{ReqTimestampMock: tBase.Add(2 * time.Second)}, // inside tc-0 [0s..4s]
	}
	mPause1 := &models.Mock{
		Name: "m-pause1",
		Kind: models.HTTP,
		Spec: models.MockSpec{ReqTimestampMock: tBase.Add(6 * time.Second)}, // pause 1 (between tc-0 and tc-1)
	}
	mNoTime := &models.Mock{
		Name: "m-notime",
		Kind: models.HTTP,
		Spec: models.MockSpec{}, // zero timestamp!
	}
	mHighPause := &models.Mock{
		Name: "m-highpause",
		Kind: models.HTTP,
		Spec: models.MockSpec{ReqTimestampMock: tBase.Add(time.Duration(32999*10+6) * time.Second)}, // pause 33000 > MaxInt16!
	}
	metaCfg := ShapeBucketConfig{
		Kind:  models.HTTP,
		Shape: "GET /meta-edge",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			visit(mInside)
			visit(mPause1)
			visit(mNoTime)
			visit(mHighPause)
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				AnswerHasData: true,
				Slots:         []ShapeBucketSlot{{FieldName: "k", Value: m.Name}},
			}
		},
	}
	mi, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, metaCfg)
	if err != nil || !mi.Complete || mi.NumRecs != 4 {
		t.Fatalf("meta edge build failed: err=%v complete=%v recs=%d", err, mi.Complete, mi.NumRecs)
	}
	if p := mi.RecPauseIdx(0); p != -1 {
		t.Fatalf("inside-test mock must have PauseIdx=-1, got %d", p)
	}
	if p := mi.RecPauseIdx(1); p != 1 {
		t.Fatalf("normal pause-1 mock must have PauseIdx=1, got %d", p)
	}
	if !mi.RecRecordedAt(2).IsZero() {
		t.Fatalf("zero ReqTimestampMock must return zero RecRecordedAt, got %v", mi.RecRecordedAt(2))
	}
	if p := mi.RecPauseIdx(3); p != 33000 {
		t.Fatalf(">32767 pause must preserve exact index 33000, got %d", p)
	}

	// 4) Truncated marker accounted at 64 B (does not evict useful entries),
	//    and accountRankBytesDelta enforces store-wide 16 MiB cap.
	truncCfg := ShapeBucketConfig{
		Kind:   models.HTTP,
		Shape:  "GET /tiny-trunc",
		Limits: ShapeScanLimits{MaxBytes: 128},
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for i := 0; i < 50; i++ {
				if !visit(&models.Mock{Name: fmt.Sprintf("long-name-exceeds-128-%04d", i), Kind: models.HTTP}) {
					return nil
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{Slots: []ShapeBucketSlot{{FieldName: "id", Value: m.Name}}}
		},
	}
	ti, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, truncCfg)
	if err != nil || ti.Complete || !ti.Truncated || ti.EstimatedBytes() != 0 {
		t.Fatalf("expected 0B retained truncated marker, got complete=%v trunc=%v bytes=%d", ti.Complete, ti.Truncated, ti.EstimatedBytes())
	}
	st := getShapeBucketStore(db)
	st.mu.Lock()
	storeTotal := st.totalBytes
	st.mu.Unlock()
	if storeTotal >= 4096 {
		t.Fatalf("truncated + empty markers inflated store totalBytes=%d (want tiny accounting)", storeTotal)
	}
	if !mi.accountRankBytesDelta(1 << 20) {
		t.Fatalf("expected 1 MiB rank accounting to fit in 16 MiB store")
	}
	if mi.accountRankBytesDelta(DefaultShapeBucketMaxTotalBytes) {
		t.Fatalf("expected >16 MiB rank accounting to be rejected by store cap")
	}
	mi.accountRankBytesDelta(-(1 << 20))

	// 5) posPreferUUID kept on BOTH reads (UUIDUnsafeInView=true) and writes!
	for _, tc := range []struct {
		name       string
		isWrite    bool
		uuidUnsafe bool
	}{
		{"read_unsafe", false, true},
		{"write_receipt", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uCfg := ShapeBucketConfig{
				Kind:             models.HTTP,
				Shape:            "UUID-" + tc.name,
				IsWrite:          tc.isWrite,
				UUIDUnsafeInView: tc.uuidUnsafe,
				Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
					visit(&models.Mock{
						Name: "u-1",
						Kind: models.HTTP,
						Spec: models.MockSpec{Metadata: map[string]string{"uid": "550e8400-e29b-41d4-a716-446655440001"}},
					})
					return nil
				},
				Extract: func(m *models.Mock) ShapeBucketExtracted {
					return ShapeBucketExtracted{
						AnswerHasData: false,
						Slots: []ShapeBucketSlot{
							{FieldName: "customer_id", Value: m.Spec.Metadata["uid"], Class: ShapeBucketSlotUUID},
						},
					}
				},
			}
			ui, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, uCfg)
			if err != nil || !ui.Complete {
				t.Fatalf("build failed: %v", err)
			}
			if !ui.PosUnsafe(0) || !ui.PosPreferUUID(0) {
				t.Fatalf("want posUnsafe=true & posPreferUUID=true, got unsafe=%v prefer=%v", ui.PosUnsafe(0), ui.PosPreferUUID(0))
			}
			if len(ui.posIndexes[0].hashes) != 1 {
				t.Fatalf("expected UUID hashes retained in posIndexes[0], got %d", len(ui.posIndexes[0].hashes))
			}
		})
	}

	// 6) SubKind full uint8 without %55 collision.
	var subBuilds atomic.Int64
	makeSubCfg := func(sk uint8) ShapeBucketConfig {
		return ShapeBucketConfig{
			Kind:    models.HTTP,
			SubKind: sk,
			Shape:   "same-shape-subkind",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				subBuilds.Add(1)
				visit(&models.Mock{Name: fmt.Sprintf("sk-%d", sk), Kind: models.HTTP})
				return nil
			},
			Extract: func(m *models.Mock) ShapeBucketExtracted {
				return ShapeBucketExtracted{Slots: []ShapeBucketSlot{{FieldName: "k", Value: m.Name}}}
			},
		}
	}
	s0, _, _ := GetOrBuildShapeBucketIndex(context.Background(), db, makeSubCfg(0))
	s55, _, _ := GetOrBuildShapeBucketIndex(context.Background(), db, makeSubCfg(55))
	if s0 == s55 || subBuilds.Load() != 2 {
		t.Fatalf("SubKind 0 and 55 must not collide (builds=%d)", subBuilds.Load())
	}

	// 7) HydrateWindowMockByName uses WindowMockByNameLoader in O(1) even with empty keys.
	wantMock := &models.Mock{Name: "resident-target", Kind: models.HTTP}
	db.mu.Lock()
	db.byNameMocks["resident-target"] = wantMock
	db.mu.Unlock()
	got, err := HydrateWindowMockByName(db, models.HTTP, nil, "resident-target")
	if err != nil || got != wantMock || db.byNameCalls.Load() != 1 {
		t.Fatalf("HydrateWindowMockByName O(1) loader failed: got=%v err=%v calls=%d", got, err, db.byNameCalls.Load())
	}
}

func TestShapeBucketBuild_RestagedGenerationAndMultiAdmitSafetyAndNonRatchet(t *testing.T) {
	db := newStagingBucketTestDB()
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	// 1) RestagedGeneration on OutsidePoolRevision during swap MUST NOT cache Complete.
	db.mu.Lock()
	db.outsideRev = RestagedGeneration
	db.mu.Unlock()
	var swapBuilds atomic.Int64
	swapCfg := ShapeBucketConfig{
		Kind:  models.HTTP,
		Shape: "GET /swap-in-flight",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			swapBuilds.Add(1)
			visit(&models.Mock{Name: "m-swap", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: t0}})
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{AnswerHasData: true, Slots: []ShapeBucketSlot{{FieldName: "k", Value: m.Name}}}
		},
	}
	idxSwap, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, swapCfg)
	if err != nil || idxSwap.Complete {
		t.Fatalf("RestagedGeneration must return Complete=false: err=%v complete=%v", err, idxSwap.Complete)
	}

	// Restore normal revision; subsequent build must succeed and cache.
	db.mu.Lock()
	db.outsideRev = 10
	db.mu.Unlock()

	// 2) Second admit during catch-up runs bounded re-catchup (up to 2) and
	//    succeeds when revision stabilizes; continuous admit storm (>2) returns
	//    Complete=false instead of caching a partial index.
	mBase := &models.Mock{Name: "m-base", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: t0, Metadata: map[string]string{"id": "1"}}}
	mAdmit1 := &models.Mock{Name: "m-admit-1", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: t0, Metadata: map[string]string{"id": "2"}}}
	mAdmit2 := &models.Mock{Name: "m-admit-2", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: t0, Metadata: map[string]string{"id": "3"}}}
	var catchupCalls atomic.Int64
	twoAdmitCfg := ShapeBucketConfig{
		Kind:  models.HTTP,
		Shape: "GET /two-admits",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			visit(mBase)
			db.mu.Lock()
			db.outsideRev++
			db.mu.Unlock()
			return nil
		},
		StreamResident: func(_ context.Context, visit func(*models.Mock) bool) error {
			c := catchupCalls.Add(1)
			if c == 1 {
				visit(mAdmit1)
				// Simulate a 2nd concurrent admit during catch-up #1.
				db.mu.Lock()
				db.outsideRev++
				db.mu.Unlock()
			} else {
				visit(mAdmit1)
				visit(mAdmit2)
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{AnswerHasData: true, Slots: []ShapeBucketSlot{{FieldName: "id", Value: m.Spec.Metadata["id"]}}}
		},
	}
	idxTwo, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, twoAdmitCfg)
	if err != nil || !idxTwo.Complete || idxTwo.NumRecs != 3 || catchupCalls.Load() != 2 {
		t.Fatalf("two sequential admits must both be caught: err=%v complete=%v recs=%d catchups=%d",
			err, idxTwo.Complete, idxTwo.NumRecs, catchupCalls.Load())
	}

	// Continuous admit storm (>2 catchups): must fail closed (Complete=false, uncached).
	stormCfg := ShapeBucketConfig{
		Kind:  models.HTTP,
		Shape: "GET /admit-storm",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			visit(mBase)
			db.mu.Lock()
			db.outsideRev++
			db.mu.Unlock()
			return nil
		},
		StreamResident: func(_ context.Context, visit func(*models.Mock) bool) error {
			visit(mBase)
			db.mu.Lock()
			db.outsideRev++
			db.mu.Unlock()
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{AnswerHasData: true, Slots: []ShapeBucketSlot{{FieldName: "id", Value: m.Spec.Metadata["id"]}}}
		},
	}
	idxStorm, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, stormCfg)
	if err != nil || idxStorm.Complete {
		t.Fatalf("unbounded admit storm must return Complete=false: err=%v complete=%v", err, idxStorm.Complete)
	}

	// 3) Small Limits.MaxTotalBytes on one shape MUST NOT permanently ratchet
	//    down the shared store's maxTotalBytes for other shapes.
	smallCfg := ShapeBucketConfig{
		Kind:   models.HTTP,
		Shape:  "GET /small-total-limit",
		Limits: ShapeScanLimits{MaxTotalBytes: 256},
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			visit(&models.Mock{Name: "s-1", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: t0}})
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{AnswerHasData: true, Slots: []ShapeBucketSlot{{FieldName: "k", Value: m.Name}}}
		},
	}
	if idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, smallCfg); err != nil || !idx.Complete {
		t.Fatalf("small-limit build failed: err=%v complete=%v", err, idx.Complete)
	}
	st := getShapeBucketStore(db)
	st.mu.Lock()
	storeCap := st.maxTotalBytes
	st.mu.Unlock()
	if storeCap != DefaultShapeBucketMaxTotalBytes {
		t.Fatalf("small MaxTotalBytes ratcheted shared store cap to %d (want %d)", storeCap, DefaultShapeBucketMaxTotalBytes)
	}

	// 4) ShapeBucketRecOwnedByOpenTest MUST force UUIDSafeInView=false (unsafe)
	//    while retaining posPreferUUID hashes.
	ownedUUIDCfg := ShapeBucketConfig{
		Kind:  models.HTTP,
		Shape: "GET /owned-open-uuid",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			visit(&models.Mock{
				Name: "own-u1",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: t0,
					Metadata:         map[string]string{"uid": "550e8400-e29b-41d4-a716-446655440099"},
				},
			})
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				AnswerHasData: true,
				Flags:         ShapeBucketRecOwnedByOpenTest,
				Slots: []ShapeBucketSlot{
					{FieldName: "order_id", Value: m.Spec.Metadata["uid"], Class: ShapeBucketSlotUUID},
				},
			}
		},
	}
	idxOwned, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, ownedUUIDCfg)
	if err != nil || !idxOwned.Complete {
		t.Fatalf("owned UUID build failed: err=%v complete=%v", err, idxOwned.Complete)
	}
	if !idxOwned.HasOwnedByOpenTest || idxOwned.UUIDSafeInView || !idxOwned.PosUnsafe(0) || !idxOwned.PosPreferUUID(0) {
		t.Fatalf("ShapeBucketRecOwnedByOpenTest must force UUID unsafe + posPreferUUID: hasOwned=%v uuidSafe=%v unsafe0=%v prefer0=%v",
			idxOwned.HasOwnedByOpenTest, idxOwned.UUIDSafeInView, idxOwned.PosUnsafe(0), idxOwned.PosPreferUUID(0))
	}
}
