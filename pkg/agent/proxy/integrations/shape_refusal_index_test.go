package integrations

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

type shapeRefusalTestDB struct {
	MockMemDb
	mu       sync.Mutex
	kept     map[any]any
	restage  map[any]func()
	recGen   uint64
	epoch    uint64
	rulesGen uint64
}

func newShapeRefusalTestDB() *shapeRefusalTestDB {
	return &shapeRefusalTestDB{
		kept:    make(map[any]any),
		restage: make(map[any]func()),
		recGen:  1,
		epoch:   1,
	}
}

func (d *shapeRefusalTestDB) GetFilteredMocks() ([]*models.Mock, error)   { return nil, nil }
func (d *shapeRefusalTestDB) GetUnFilteredMocks() ([]*models.Mock, error) { return nil, nil }
func (d *shapeRefusalTestDB) UpdateUnFilteredMock(_, _ *models.Mock) bool { return false }
func (d *shapeRefusalTestDB) DeleteFilteredMock(_ models.Mock) bool       { return false }
func (d *shapeRefusalTestDB) DeleteUnFilteredMock(_ models.Mock) bool     { return false }
func (d *shapeRefusalTestDB) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	return nil, nil
}
func (d *shapeRefusalTestDB) GetSessionMocks() ([]*models.Mock, error)       { return nil, nil }
func (d *shapeRefusalTestDB) GetStartupMocks() ([]*models.Mock, error)       { return nil, nil }
func (d *shapeRefusalTestDB) GetSessionScopedMocks() ([]*models.Mock, error) { return nil, nil }
func (d *shapeRefusalTestDB) ConsumePerTestMock(_ models.Mock) bool          { return false }
func (d *shapeRefusalTestDB) UpdateSessionMock(_, _ *models.Mock) bool       { return false }
func (d *shapeRefusalTestDB) DeleteSessionMock(_ models.Mock) bool           { return false }
func (d *shapeRefusalTestDB) CurrentTestWindow() (time.Time, time.Time) {
	return time.Time{}, time.Time{}
}
func (d *shapeRefusalTestDB) ClaimOnce(_ string) bool { return true }

var _ ParserKeep = (*shapeRefusalTestDB)(nil)

func (d *shapeRefusalTestDB) Keep(slot any, init func() any) (any, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if v, ok := d.kept[slot]; ok {
		return v, true
	}
	v := init()
	d.kept[slot] = v
	return v, true
}

func (d *shapeRefusalTestDB) WhenRestaged(slot any, fn func()) {
	d.mu.Lock()
	d.restage[slot] = fn
	d.mu.Unlock()
}

func (d *shapeRefusalTestDB) triggerRestage() {
	d.mu.Lock()
	d.recGen++
	d.epoch++
	cbs := make([]func(), 0, len(d.restage))
	for _, fn := range d.restage {
		cbs = append(cbs, fn)
	}
	d.mu.Unlock()
	for _, fn := range cbs {
		fn()
	}
}

func (d *shapeRefusalTestDB) RecordedSetGen() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.recGen
}

func (d *shapeRefusalTestDB) StagingEpoch() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.epoch
}

func (d *shapeRefusalTestDB) MockRulesGeneration() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.rulesGen
}

func makeShapeRefusalMock(name, id string) *models.Mock {
	return &models.Mock{
		Name: name,
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"id": id},
		},
	}
}

func TestShapeRefusalIndex_200Callers30k_LoadsAndChecksBound(t *testing.T) {
	ResetShapeRefusalStatsForTest()
	db := newShapeRefusalTestDB()

	const (
		totalRecs = 30000
		callers   = 200
	)
	mocks := make([]*models.Mock, totalRecs)
	for i := 0; i < totalRecs; i++ {
		mocks[i] = makeShapeRefusalMock(fmt.Sprintf("rec-%05d", i), fmt.Sprintf("uuid-rec-%05d", i))
	}

	var streamCalls, loads, extractCalls atomic.Int64
	cfg := ShapeRefusalConfig{
		Kind:  models.HTTP,
		Shape: "POST:/own",
		Stream: func(ctx context.Context, visit func(m *models.Mock) bool) error {
			streamCalls.Add(1)
			for _, m := range mocks {
				loads.Add(1)
				if !visit(m) {
					return nil
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
			extractCalls.Add(1)
			return ShapeRefusalRecordingFacts{
				Name: m.Name,
				Keys: []ShapeRefusalKey{{Field: "body.id", Value: m.Spec.Metadata["id"]}},
			}
		},
	}

	runBurst := func(prefix string) {
		var wg sync.WaitGroup
		start := make(chan struct{})
		errs := make(chan string, callers)
		for i := 0; i < callers; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				res := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
				if res.Err != nil || res.Status != ShapeRefusalBuildComplete || res.Index == nil {
					errs <- fmt.Sprintf("caller %d build failed: status=%v err=%v", i, res.Status, res.Err)
					return
				}
				q := res.Index.Query([]ShapeRefusalKey{{Field: "body.id", Value: fmt.Sprintf("%s-%05d", prefix, i)}}, true, nil)
				if q.Outcome != ShapeRefusalDefinitelyNone {
					errs <- fmt.Sprintf("caller %d outcome=%v want DefinitelyNone", i, q.Outcome)
					return
				}
				if q.Checks != 1 {
					errs <- fmt.Sprintf("caller %d checks=%d want 1", i, q.Checks)
				}
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for e := range errs {
			t.Fatal(e)
		}
	}

	// Wave 1: 200 concurrent callers -> single stream pass, 30,000 loads, 30,000 extracts.
	runBurst("never-wave1")
	if got := streamCalls.Load(); got != 1 {
		t.Fatalf("Wave1 streamCalls=%d want 1", got)
	}
	if got := loads.Load(); got != totalRecs {
		t.Fatalf("Wave1 loads=%d want %d", got, totalRecs)
	}
	if got := extractCalls.Load(); got != totalRecs {
		t.Fatalf("Wave1 extractCalls=%d want %d", got, totalRecs)
	}

	// Wave 2: 200 MORE concurrent refused callers -> 0 stream calls, 0 loads, 0 extracts!
	streamCalls.Store(0)
	loads.Store(0)
	extractCalls.Store(0)
	runBurst("never-wave2")
	if streamCalls.Load() != 0 || loads.Load() != 0 || extractCalls.Load() != 0 {
		t.Fatalf("Wave2 expected 0/0/0, got streamCalls=%d loads=%d extractCalls=%d",
			streamCalls.Load(), loads.Load(), extractCalls.Load())
	}
}

func TestShapeRefusalIndex_ChecksDoNotGrowWithN(t *testing.T) {
	for _, n := range []int{1000, 30000} {
		t.Run(fmt.Sprintf("N=%d", n), func(t *testing.T) {
			db := newShapeRefusalTestDB()
			mocks := make([]*models.Mock, n)
			for i := 0; i < n; i++ {
				mocks[i] = makeShapeRefusalMock(fmt.Sprintf("m-%05d", i), fmt.Sprintf("id-%05d", i))
			}
			var loads atomic.Int64
			cfg := ShapeRefusalConfig{
				Kind:  models.HTTP,
				Shape: fmt.Sprintf("POST:/scale-%d", n),
				Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
					for _, m := range mocks {
						loads.Add(1)
						if !visit(m) {
							return nil
						}
					}
					return nil
				},
				Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
					return ShapeRefusalRecordingFacts{
						Name: m.Name,
						Keys: []ShapeRefusalKey{{Field: "body.id", Value: m.Spec.Metadata["id"]}},
					}
				},
			}
			res := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
			if res.Status != ShapeRefusalBuildComplete || res.Err != nil {
				t.Fatalf("build failed: status=%v err=%v", res.Status, res.Err)
			}
			loads.Store(0)
			for i := 0; i < 100; i++ {
				q := res.Index.Query([]ShapeRefusalKey{{Field: "body.id", Value: fmt.Sprintf("miss-%d", i)}}, true, nil)
				if q.Outcome != ShapeRefusalDefinitelyNone || q.Checks != 1 {
					t.Fatalf("N=%d call %d got outcome=%v checks=%d want DefinitelyNone/1", n, i, q.Outcome, q.Checks)
				}
			}
			if loads.Load() != 0 {
				t.Fatalf("N=%d post-build loads=%d want 0", n, loads.Load())
			}
		})
	}
}

func TestShapeRefusalIndex_InvariantsAndFailClosed(t *testing.T) {
	t.Run("too_many_is_explicit_status_never_context_canceled_and_cached", func(t *testing.T) {
		db := newShapeRefusalTestDB()
		var builds atomic.Int64
		cfg := ShapeRefusalConfig{
			Kind:          models.HTTP,
			Shape:         "POST:/cap",
			MaxRecordings: 5,
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				builds.Add(1)
				for i := 0; i < 20; i++ {
					if !visit(makeShapeRefusalMock(fmt.Sprintf("c-%d", i), fmt.Sprintf("id-%d", i))) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				return ShapeRefusalRecordingFacts{
					Name: m.Name,
					Keys: []ShapeRefusalKey{{Field: "body.id", Value: m.Spec.Metadata["id"]}},
				}
			},
		}
		r1 := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
		if r1.Status != ShapeRefusalBuildTooMany || r1.Err != nil || r1.Index == nil || r1.Index.Status() != ShapeRefusalBuildTooMany {
			t.Fatalf("want TooMany with nil Err, got status=%v err=%v", r1.Status, r1.Err)
		}
		if q := r1.Index.Query([]ShapeRefusalKey{{Field: "body.id", Value: "missing"}}, true, nil); q.Outcome != ShapeRefusalUndecided {
			t.Fatalf("TooMany index must fail closed to Undecided, got %v", q.Outcome)
		}
		r2 := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
		if r2.Status != ShapeRefusalBuildTooMany || r2.Err != nil {
			t.Fatalf("second call status=%v err=%v", r2.Status, r2.Err)
		}
		if builds.Load() != 1 {
			t.Fatalf("TooMany result must be cached (builds=%d want 1)", builds.Load())
		}
	})

	t.Run("empty_shape_never_creates_shared_cache_entry", func(t *testing.T) {
		db := newShapeRefusalTestDB()
		var builds atomic.Int64
		cfg := ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "",
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				builds.Add(1)
				visit(makeShapeRefusalMock("m-1", "id-1"))
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				return ShapeRefusalRecordingFacts{
					Name: m.Name,
					Keys: []ShapeRefusalKey{{Field: "body.id", Value: m.Spec.Metadata["id"]}},
				}
			},
		}
		_ = LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
		_ = LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
		if builds.Load() != 2 {
			t.Fatalf("empty shape must not cache: builds=%d want 2", builds.Load())
		}
	})

	t.Run("leader_cancel_does_not_poison_waiting_callers", func(t *testing.T) {
		db := newShapeRefusalTestDB()
		entered := make(chan struct{})
		release := make(chan struct{})
		var enteredOnce sync.Once
		cfg := ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/cancel",
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				enteredOnce.Do(func() { close(entered) })
				<-release
				visit(makeShapeRefusalMock("m-1", "id-1"))
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				return ShapeRefusalRecordingFacts{
					Name: m.Name,
					Keys: []ShapeRefusalKey{{Field: "body.id", Value: m.Spec.Metadata["id"]}},
				}
			},
		}
		lCtx, lCancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		var leaderRes, waiterRes ShapeRefusalResult
		wg.Add(1)
		go func() {
			defer wg.Done()
			leaderRes = LoadOrBuildShapeRefusalIndex(lCtx, db, cfg)
		}()
		<-entered
		wg.Add(1)
		go func() {
			defer wg.Done()
			waiterRes = LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
		}()
		time.Sleep(15 * time.Millisecond)
		lCancel()
		close(release)
		wg.Wait()
		if !errors.Is(leaderRes.Err, context.Canceled) {
			t.Fatalf("leader expected context.Canceled, got %v", leaderRes.Err)
		}
		if waiterRes.Err != nil || waiterRes.Status != ShapeRefusalBuildComplete || waiterRes.Index == nil {
			t.Fatalf("waiter should receive finished Complete result, got status=%v err=%v", waiterRes.Status, waiterRes.Err)
		}
		if !waiterRes.Index.HasKey(ShapeRefusalKey{Field: "body.id", Value: "id-1"}) {
			t.Fatalf("waiter index missing id-1")
		}
	})

	t.Run("restage_invalidates_and_rebuilds", func(t *testing.T) {
		db := newShapeRefusalTestDB()
		var gen atomic.Int32
		gen.Store(1)
		cfg := ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/restage",
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				visit(makeShapeRefusalMock("m-1", fmt.Sprintf("gen-%d", gen.Load())))
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				return ShapeRefusalRecordingFacts{
					Name:  m.Name,
					Keys:  []ShapeRefusalKey{{Field: "body.id", Value: m.Spec.Metadata["id"]}},
					Flags: 7,
				}
			},
		}
		r1 := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
		if !r1.Index.HasKey(ShapeRefusalKey{Field: "body.id", Value: "gen-1"}) {
			t.Fatalf("missing gen-1")
		}
		if f, ok := r1.Index.RecordingFlags("m-1"); !ok || f != 7 {
			t.Fatalf("RecordingFlags=(%d,%v) want (7,true)", f, ok)
		}
		gen.Store(2)
		db.triggerRestage()
		r2 := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
		if !r2.Index.HasKey(ShapeRefusalKey{Field: "body.id", Value: "gen-2"}) || r2.Index.HasKey(ShapeRefusalKey{Field: "body.id", Value: "gen-1"}) {
			t.Fatalf("restage did not rebuild index cleanly")
		}
	})

	t.Run("marked_prefix_wildcard_bare_receipt_and_unnamed_undecided_fail_closed", func(t *testing.T) {
		db := newShapeRefusalTestDB()
		// Dotted prefix mark "body.items" covers "body.items.id".
		res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/marked",
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				visit(makeShapeRefusalMock("m-1", "id-1"))
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				return ShapeRefusalRecordingFacts{
					Name:         m.Name,
					Keys:         []ShapeRefusalKey{{Field: "body.id", Value: "id-1"}},
					MarkedFields: []string{"body.items"},
				}
			},
		})
		if !res.Index.IsFieldMarked("body.items.id") || res.Index.IsFieldMarked("body.id") {
			t.Fatalf("unexpected IsFieldMarked behavior")
		}
		if q := res.Index.Query([]ShapeRefusalKey{{Field: "body.items.id", Value: "new-item"}}, true, nil); q.Outcome != ShapeRefusalUndecided {
			t.Fatalf("marked prefix field must return Undecided, got %v", q.Outcome)
		}
		if q := res.Index.Query([]ShapeRefusalKey{{Field: "body.id", Value: "new-id"}}, true, nil); q.Outcome != ShapeRefusalDefinitelyNone {
			t.Fatalf("unmarked id field must return DefinitelyNone, got %v", q.Outcome)
		}

		// Unnamed undecided mock must still fail closed.
		resUnd := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/unnamed-undecided",
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				visit(&models.Mock{Kind: models.HTTP})
				return nil
			},
			Extract: func(_ *models.Mock) ShapeRefusalRecordingFacts {
				return ShapeRefusalRecordingFacts{Undecided: true}
			},
		})
		if q := resUnd.Index.Query([]ShapeRefusalKey{{Field: "body.id", Value: "missing"}}, true, nil); q.Outcome != ShapeRefusalUndecided {
			t.Fatalf("unnamed undecided must fail closed to Undecided, got %v", q.Outcome)
		}

		// BareReceipt must fail closed.
		resBare := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/bare",
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				visit(makeShapeRefusalMock("b-1", "id-1"))
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				return ShapeRefusalRecordingFacts{
					Name:        m.Name,
					BareReceipt: true,
					Keys:        []ShapeRefusalKey{{Field: "body.id", Value: "id-1"}},
				}
			},
		})
		if q := resBare.Index.Query([]ShapeRefusalKey{{Field: "body.id", Value: "missing"}}, true, nil); q.Outcome != ShapeRefusalUndecided || !q.HitBareReceipt {
			t.Fatalf("bare receipt must fail closed, got outcome=%v bare=%v", q.Outcome, q.HitBareReceipt)
		}
	})

	t.Run("bucket_overflow_never_truncates_and_extract_panic_safe", func(t *testing.T) {
		db := newShapeRefusalTestDB()
		res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:         models.HTTP,
			Shape:        "POST:/bucket-overflow",
			CandidateCap: 4,
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				for i := 0; i < 10; i++ {
					visit(makeShapeRefusalMock(fmt.Sprintf("same-%d", i), "shared-key"))
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				return ShapeRefusalRecordingFacts{
					Name: m.Name,
					Keys: []ShapeRefusalKey{{Field: "body.tenant", Value: "shared-key"}},
				}
			},
		})
		// Existing overflowing key must return Undecided (never truncated list).
		if q := res.Index.Query([]ShapeRefusalKey{{Field: "body.tenant", Value: "shared-key"}}, true, nil); q.Outcome != ShapeRefusalUndecided {
			t.Fatalf("overflowing bucket must return Undecided, got %v", q.Outcome)
		}
		// Never-recorded key is still proven DefinitelyNone!
		if q := res.Index.Query([]ShapeRefusalKey{{Field: "body.tenant", Value: "never-seen"}}, true, nil); q.Outcome != ShapeRefusalDefinitelyNone {
			t.Fatalf("absent key on overflowing-other-bucket index must return DefinitelyNone, got %v", q.Outcome)
		}

		// Panic in Extract must be recovered and not poison the cache.
		resPanic := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/panic",
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				visit(makeShapeRefusalMock("p-1", "id-1"))
				return nil
			},
			Extract: func(_ *models.Mock) ShapeRefusalRecordingFacts {
				panic("boom")
			},
		})
		if !errors.Is(resPanic.Err, errShapeRefusalExtractPanicked) {
			t.Fatalf("expected extract panic error, got %v", resPanic.Err)
		}
	})
}

func TestShapeRefusalIndex_Randomized500SeedParity(t *testing.T) {
	rng := rand.New(rand.NewSource(181801))
	for seed := 0; seed < 500; seed++ {
		db := newShapeRefusalTestDB()
		nRecs := 1 + rng.Intn(40)
		type rec struct {
			name string
			a, b string
		}
		recs := make([]rec, nRecs)
		for i := 0; i < nRecs; i++ {
			recs[i] = rec{
				name: fmt.Sprintf("r-%d", i),
				a:    fmt.Sprintf("a-%d", rng.Intn(12)),
				b:    fmt.Sprintf("b-%d", rng.Intn(12)),
			}
		}
		res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:         models.HTTP,
			Shape:        fmt.Sprintf("seed-%d", seed),
			CandidateCap: 64,
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				for _, r := range recs {
					m := &models.Mock{Name: r.name, Spec: models.MockSpec{Metadata: map[string]string{"a": r.a, "b": r.b}}}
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
						{Field: "a", Value: m.Spec.Metadata["a"]},
						{Field: "b", Value: m.Spec.Metadata["b"]},
					},
				}
			},
		})
		if res.Status != ShapeRefusalBuildComplete {
			t.Fatalf("seed %d status=%v", seed, res.Status)
		}
		qa := fmt.Sprintf("a-%d", rng.Intn(18))
		qb := fmt.Sprintf("b-%d", rng.Intn(18))
		var oracle []string
		for _, r := range recs {
			if r.a == qa && r.b == qb {
				oracle = append(oracle, r.name)
			}
		}
		got := res.Index.Query([]ShapeRefusalKey{{Field: "a", Value: qa}, {Field: "b", Value: qb}}, true, nil)
		if len(oracle) == 0 {
			if got.Outcome != ShapeRefusalDefinitelyNone {
				t.Fatalf("seed %d want DefinitelyNone, got %v", seed, got.Outcome)
			}
		} else {
			if got.Outcome != ShapeRefusalHasCandidates || len(got.CandidateNames) != len(oracle) {
				t.Fatalf("seed %d oracle=%v got=(%v,%v)", seed, oracle, got.Outcome, got.CandidateNames)
			}
		}
	}
}

func TestRunShapeBucketBatchedFallbackWithFacts_200WaitersOncePerRecording(t *testing.T) {
	db := newShapeRefusalTestDB()
	const (
		totalRecs = 2000
		waiters   = 200
	)
	mocks := make([]*models.Mock, totalRecs)
	for i := 0; i < totalRecs; i++ {
		mocks[i] = makeShapeRefusalMock(fmt.Sprintf("w-%04d", i), fmt.Sprintf("tok-%04d", i))
	}

	type parsedFacts struct {
		token string
	}

	var extractCalls atomic.Int64
	var streamPasses atomic.Int64
	wave1Gate := make(chan struct{})
	var wave1Signaled atomic.Bool

	streamFn := func(_ context.Context, visit func(m *models.Mock) bool) error {
		pass := streamPasses.Add(1)
		if pass == 1 && wave1Signaled.CompareAndSwap(false, true) {
			// Brief pause so the other 199 waiters coalesce into Wave 2.
			<-wave1Gate
		}
		for _, m := range mocks {
			if !visit(m) {
				return nil
			}
		}
		return nil
	}

	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan string, waiters)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	for i := 0; i < waiters; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			wantTok := fmt.Sprintf("tok-%04d", i)
			var lk [32]byte
			lk[0] = byte(i + 1)
			lk[1] = byte((i + 1) >> 8)
			res, err := RunShapeBucketBatchedFallbackWithFacts(
				context.Background(), db, models.HTTP, "POST:/wf", "v1", lk, now, time.UTC, nil,
				streamFn,
				func(m *models.Mock) parsedFacts {
					extractCalls.Add(1)
					return parsedFacts{token: m.Spec.Metadata["id"]}
				},
				func(_ *models.Mock, f parsedFacts) bool {
					return f.token == wantTok
				},
			)
			if err != nil {
				errs <- fmt.Sprintf("waiter %d err=%v", i, err)
				return
			}
			if len(res.CandidateNames) != 1 || res.CandidateNames[0] != fmt.Sprintf("w-%04d", i) {
				errs <- fmt.Sprintf("waiter %d got=%v want=[w-%04d]", i, res.CandidateNames, i)
			}
		}()
	}
	close(start)
	time.Sleep(30 * time.Millisecond)
	close(wave1Gate)
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}

	passes := streamPasses.Load()
	gotExtracts := extractCalls.Load()
	// extractFacts MUST run ONCE per recording per wave (passes * totalRecs),
	// NEVER waiters * totalRecs (200 * 2000 = 400,000)!
	if gotExtracts != passes*totalRecs {
		t.Fatalf("extractCalls=%d want passes(%d)*totalRecs(%d)=%d (must run once per recording per wave)",
			gotExtracts, passes, totalRecs, passes*totalRecs)
	}
	if passes > 4 {
		t.Fatalf("expected coalesced waves (<=4 passes), got %d passes", passes)
	}
}

func TestShapeRefusalIndex_WhoValueRefusesEvenWithBareReceiptAndAppMadeIDs(t *testing.T) {
	const totalRecs = 30000
	recs := make([]*models.Mock, totalRecs)
	for i := 0; i < totalRecs; i++ {
		recs[i] = &models.Mock{
			Name: fmt.Sprintf("who-bare-%05d", i),
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"email":      fmt.Sprintf("enc:masked-cust-%05d", i),
					"request_id": fmt.Sprintf("req-%05d", i),
					"line_id":    fmt.Sprintf("line-%05d", i),
				},
			},
		}
	}

	db := newShapeRefusalTestDB()
	var streamLoads atomic.Int64
	cfg := ShapeRefusalConfig{
		Kind:  models.HTTP,
		Shape: "POST:/bare-with-who",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range recs {
				streamLoads.Add(1)
				if !visit(m) {
					return nil
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
			return ShapeRefusalRecordingFacts{
				Name:        m.Name,
				BareReceipt: true,
				Keys: []ShapeRefusalKey{
					{Field: "body.email", Value: m.Spec.Metadata["email"], Who: true},
					{Field: "body.request_id", Value: m.Spec.Metadata["request_id"]},
					{Field: "body.line_id", Value: m.Spec.Metadata["line_id"]},
				},
			}
		},
	}

	res := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg)
	if res.Err != nil || res.Status != ShapeRefusalBuildComplete || res.Index == nil {
		t.Fatalf("build failed: status=%v err=%v", res.Status, res.Err)
	}
	if !res.Index.HasBareReceipt() {
		t.Fatalf("expected HasBareReceipt=true")
	}

	// 1. Never-recorded WHO value beside new app-made request_id and line_id
	//    (even with app-made IDs listed BEFORE the WHO key, and even on a
	//    bare-receipt shape) MUST return ShapeRefusalDefinitelyNone (REFUSE)
	//    at once with 0 recording loads!
	streamLoads.Store(0)
	for _, reqAll := range []bool{true, false} {
		q := res.Index.Query([]ShapeRefusalKey{
			{Field: "body.request_id", Value: "brand-new-req-99999"},
			{Field: "body.email", Value: "enc:never-recorded-cust", Who: true},
			{Field: "body.line_id", Value: "brand-new-line-99999"},
		}, reqAll, nil)
		if q.Outcome != ShapeRefusalDefinitelyNone {
			t.Fatalf("reqAll=%v never-recorded WHO on bare receipt must REFUSE at once, got %+v", reqAll, q)
		}
		if q.Checks != 1 {
			t.Fatalf("reqAll=%v expected 1 O(1) WHO lookup, got %d", reqAll, q.Checks)
		}
	}
	if got := streamLoads.Load(); got != 0 {
		t.Fatalf("expected 0 recording loads on warm WHO refusal, got %d", got)
	}

	// 2. Recorded WHO value beside new app-made request_id and line_id on a
	//    bare-receipt shape MUST NOT refuse (returns ShapeRefusalUndecided with
	//    HitBareReceipt=true so caller can confirm).
	qRec := res.Index.Query([]ShapeRefusalKey{
		{Field: "body.request_id", Value: "brand-new-req-88888"},
		{Field: "body.email", Value: "enc:masked-cust-00042", Who: true},
		{Field: "body.line_id", Value: "brand-new-line-88888"},
	}, true, nil)
	if qRec.Outcome != ShapeRefusalUndecided || !qRec.HitBareReceipt {
		t.Fatalf("recorded WHO + new app-made IDs on bare receipt must NOT refuse, got %+v", qRec)
	}

	// 3. Incomplete / marked / undecided / TooMany list for that WHO field MUST
	//    NEVER falsely refuse ("not loaded" is never "never recorded").
	qMarked := res.Index.Query([]ShapeRefusalKey{
		{Field: "body.email", Value: "enc:never-recorded-cust", Who: true},
	}, true, map[string]struct{}{"body.email": {}})
	if qMarked.Outcome != ShapeRefusalUndecided {
		t.Fatalf("marked/incomplete WHO field must fail closed (Undecided), got %+v", qMarked)
	}

	dbUnd := newShapeRefusalTestDB()
	resUnd := LoadOrBuildShapeRefusalIndex(context.Background(), dbUnd, ShapeRefusalConfig{
		Kind:  models.HTTP,
		Shape: "POST:/bare-with-who-undecided",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			visit(recs[0])
			visit(&models.Mock{Name: "und-1", Kind: models.HTTP})
			return nil
		},
		Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
			if m.Name == "und-1" {
				return ShapeRefusalRecordingFacts{Name: m.Name, Undecided: true}
			}
			return cfg.Extract(m)
		},
	})
	if q := resUnd.Index.Query([]ShapeRefusalKey{
		{Field: "body.email", Value: "enc:never-recorded-cust", Who: true},
	}, true, nil); q.Outcome != ShapeRefusalUndecided {
		t.Fatalf("shape with undecided recording must fail closed for WHO, got %+v", q)
	}

	dbCap := newShapeRefusalTestDB()
	resCap := LoadOrBuildShapeRefusalIndex(context.Background(), dbCap, ShapeRefusalConfig{
		Kind:          models.HTTP,
		Shape:         "POST:/bare-with-who-capped",
		MaxRecordings: 5,
		Stream:        cfg.Stream,
		Extract:       cfg.Extract,
	})
	if resCap.Status != ShapeRefusalBuildTooMany {
		t.Fatalf("expected TooMany, got %v", resCap.Status)
	}
	if q := resCap.Index.Query([]ShapeRefusalKey{
		{Field: "body.email", Value: "enc:never-recorded-cust", Who: true},
	}, true, nil); q.Outcome != ShapeRefusalUndecided {
		t.Fatalf("capped (not loaded) shape must NEVER refuse WHO, got %+v", q)
	}
}
