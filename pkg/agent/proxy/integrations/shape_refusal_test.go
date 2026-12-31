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

type shapeRefusalHeldScopeDB struct {
	*shapeRefusalTestDB
	ownRecGen uint64
	ownEpoch  uint64
}

func (h *shapeRefusalHeldScopeDB) RootMockMemDb() MockMemDb { return h.shapeRefusalTestDB }
func (h *shapeRefusalHeldScopeDB) RecordedSetGen() uint64   { return h.ownRecGen }
func (h *shapeRefusalHeldScopeDB) StagingEpoch() uint64     { return h.ownEpoch }

// TestShapeRefusalIndex_StaleHeldScopeNeverPoisonsNextSet proves S1:
// a stale/restaged/elsewhere heldScope whose RootMockMemDb is on Set 2 must
// never cache its Set-1/empty index under Set 2's key, and a zero-gen store
// must not cache stale entries across sets.
func TestShapeRefusalIndex_StaleHeldScopeNeverPoisonsNextSet(t *testing.T) {
	base := newShapeRefusalTestDB()
	base.recGen = 2
	base.epoch = 2

	// Case A: heldScope with RestagedGeneration returning Set 1's mock.
	stale := &shapeRefusalHeldScopeDB{
		shapeRefusalTestDB: base,
		ownRecGen:          RestagedGeneration,
		ownEpoch:           RestagedGeneration,
	}
	resStale := LoadOrBuildShapeRefusalIndex(context.Background(), stale, ShapeRefusalConfig{
		Kind:  models.HTTP,
		Shape: "POST:/s1-set-isolation",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			visit(makeShapeRefusalMock("set1-rec", "enc:alice-set1"))
			return nil
		},
		Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
			return ShapeRefusalRecordingFacts{
				Name: m.Name,
				Keys: []ShapeRefusalKey{{Field: "body.email", Value: m.Spec.Metadata["id"], Who: true}},
			}
		},
	})
	if resStale.Status == ShapeRefusalBuildComplete {
		t.Fatalf("restaged heldScope must not report Complete (got %+v)", resStale)
	}

	// Now Set 2 caller builds on base with bob-set2: MUST NOT get stale Set-1 cache hit!
	resSet2 := LoadOrBuildShapeRefusalIndex(context.Background(), base, ShapeRefusalConfig{
		Kind:  models.HTTP,
		Shape: "POST:/s1-set-isolation",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			visit(makeShapeRefusalMock("set2-rec", "enc:bob-set2"))
			return nil
		},
		Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
			return ShapeRefusalRecordingFacts{
				Name: m.Name,
				Keys: []ShapeRefusalKey{{Field: "body.email", Value: m.Spec.Metadata["id"], Who: true}},
			}
		},
	})
	if resSet2.Err != nil || resSet2.Status != ShapeRefusalBuildComplete || resSet2.Index == nil {
		t.Fatalf("Set 2 build failed: %+v", resSet2)
	}
	qBob := resSet2.Index.Query([]ShapeRefusalKey{{Field: "body.email", Value: "enc:bob-set2", Who: true}}, true, nil)
	if qBob.Outcome != ShapeRefusalHasCandidates {
		t.Fatalf("Set 2 recorded WHO bob-set2 must NOT be falsely refused by stale heldScope cache, got %+v", qBob)
	}

	// Case B: closed/unversioned store (recGen=0) must never serve stale cached entry.
	zeroDB := newShapeRefusalTestDB()
	zeroDB.recGen = 0
	zeroDB.epoch = 0
	curVal := "enc:v1"
	cfgZero := ShapeRefusalConfig{
		Kind:  models.HTTP,
		Shape: "POST:/s1-zero-gen",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			visit(makeShapeRefusalMock("z-1", curVal))
			return nil
		},
		Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
			return ShapeRefusalRecordingFacts{
				Name: m.Name,
				Keys: []ShapeRefusalKey{{Field: "body.email", Value: m.Spec.Metadata["id"], Who: true}},
			}
		},
	}
	_ = LoadOrBuildShapeRefusalIndex(context.Background(), zeroDB, cfgZero)
	curVal = "enc:v2"
	resZ2 := LoadOrBuildShapeRefusalIndex(context.Background(), zeroDB, cfgZero)
	if !resZ2.Index.HasKey(ShapeRefusalKey{Field: "body.email", Value: "enc:v2"}) {
		t.Fatalf("zero-gen store must not serve stale cached entry from prior set")
	}
}

// TestShapeRefusalIndex_ArrayListMarksAndScopedWildcard proves S2 +
// scoped wildcard L: marks on list parents/elements ("body.items",
// "body.items[].email", "body.items[0]") must prevent refusal of new values at
// "body.items[0].email" and "body.items[0]", while "body.item" does not
// over-match and "header.x-request-*" does not disable refusal on "body.email".
func TestShapeRefusalIndex_ArrayListMarksAndScopedWildcard(t *testing.T) {
	for _, tc := range []struct {
		name       string
		marked     []string
		liveField  string
		liveWho    bool
		wantRefuse bool
	}{
		{
			name:       "parent_list_mark_covers_indexed_element_email_who",
			marked:     []string{"body.items"},
			liveField:  "body.items[0].email",
			liveWho:    true,
			wantRefuse: false,
		},
		{
			name:       "parent_list_mark_covers_indexed_element_leaf",
			marked:     []string{"body.items"},
			liveField:  "body.items[0]",
			liveWho:    false,
			wantRefuse: false,
		},
		{
			name:       "bracket_wildcard_list_mark_covers_indexed_email_who",
			marked:     []string{"body.items[].email"},
			liveField:  "body.items[0].email",
			liveWho:    true,
			wantRefuse: false,
		},
		{
			name:       "bracket_wildcard_list_mark_covers_multi_digit_index",
			marked:     []string{"body.items[].email"},
			liveField:  "body.items[12].email",
			liveWho:    false,
			wantRefuse: false,
		},
		{
			name:       "concrete_index_mark_covers_its_child",
			marked:     []string{"body.items[0]"},
			liveField:  "body.items[0].email",
			liveWho:    true,
			wantRefuse: false,
		},
		{
			name:       "sibling_prefix_body_item_does_not_overmatch_body_items",
			marked:     []string{"body.item"},
			liveField:  "body.items[0].email",
			liveWho:    true,
			wantRefuse: true,
		},
		{
			name:       "scoped_header_wildcard_does_not_disable_body_email_refusal",
			marked:     []string{"header.x-request-*"},
			liveField:  "body.email",
			liveWho:    true,
			wantRefuse: true,
		},
		{
			name:       "scoped_header_wildcard_covers_matching_header",
			marked:     []string{"header.x-request-*"},
			liveField:  "header.x-request-id",
			liveWho:    false,
			wantRefuse: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newShapeRefusalTestDB()
			res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
				Kind:  models.HTTP,
				Shape: "POST:/s2-" + tc.name,
				Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
					visit(makeShapeRefusalMock("m-1", "rec-val-1"))
					return nil
				},
				Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
					return ShapeRefusalRecordingFacts{
						Name:         m.Name,
						MarkedFields: tc.marked,
						Keys:         []ShapeRefusalKey{{Field: tc.liveField, Value: "rec-val-1", Who: tc.liveWho}},
					}
				},
			})
			if res.Err != nil || res.Status != ShapeRefusalBuildComplete || res.Index == nil {
				t.Fatalf("build failed: %+v", res)
			}
			q := res.Index.Query([]ShapeRefusalKey{{Field: tc.liveField, Value: "brand-new-val", Who: tc.liveWho}}, true, nil)
			if tc.wantRefuse && q.Outcome != ShapeRefusalDefinitelyNone {
				t.Fatalf("%s expected DefinitelyNone (REFUSE), got %+v", tc.name, q)
			}
			if !tc.wantRefuse && q.Outcome != ShapeRefusalUndecided {
				t.Fatalf("%s expected Undecided (never refuse marked list field), got %+v", tc.name, q)
			}
		})
	}
}

// TestShapeRefusalIndex_BoundedKeysBytesAndUnifiedStore proves S3:
// (1) a wide shape exceeding key/byte bounds stops early with TooMany (UNKNOWN,
// never refuses), (2) >128 distinct shapes live in shapeScanStore under its
// bounded bucket/byte caps with singleflight still coalescing shape #150, and
// (3) concurrent distinct-shape builds stay bounded by leaderSem.
func TestShapeRefusalIndex_BoundedKeysBytesAndUnifiedStore(t *testing.T) {
	t.Run("wide_keys_hit_byte_or_key_cap_and_fail_closed", func(t *testing.T) {
		db := newShapeRefusalTestDB()
		var visited atomic.Int64
		res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/s3-wide-keys",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for i := 0; i < 3000; i++ {
					visited.Add(1)
					if !visit(&models.Mock{Name: fmt.Sprintf("wide-%04d", i), Kind: models.HTTP}) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				keys := make([]ShapeRefusalKey, 120)
				for k := 0; k < len(keys); k++ {
					keys[k] = ShapeRefusalKey{
						Field: fmt.Sprintf("body.f%03d", k),
						Value: fmt.Sprintf("%s-v%03d", m.Name, k),
					}
				}
				return ShapeRefusalRecordingFacts{Name: m.Name, Keys: keys}
			},
		})
		if res.Err != nil || res.Status != ShapeRefusalBuildTooMany {
			t.Fatalf("wide shape (3000x120=360k keys) must hit TooMany/nil, got status=%v err=%v visited=%d",
				res.Status, res.Err, visited.Load())
		}
		if visited.Load() >= 3000 {
			t.Fatalf("expected early stop before 3000 wide recordings, visited=%d", visited.Load())
		}
		if q := res.Index.Query([]ShapeRefusalKey{{Field: "body.f000", Value: "never", Who: true}}, true, nil); q.Outcome != ShapeRefusalUndecided {
			t.Fatalf("TooMany shape must return UNKNOWN, got %+v", q)
		}
	})

	t.Run("shape_150_uses_unified_shapeScanStore_and_keeps_singleflight", func(t *testing.T) {
		db := newShapeRefusalTestDB()
		for i := 0; i < 149; i++ {
			shape := fmt.Sprintf("POST:/s3-shape-%03d", i)
			res := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
				Kind:  models.HTTP,
				Shape: shape,
				Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
					visit(makeShapeRefusalMock("m-1", "v-1"))
					return nil
				},
				Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
					return ShapeRefusalRecordingFacts{
						Name: m.Name,
						Keys: []ShapeRefusalKey{{Field: "body.id", Value: "v-1"}},
					}
				},
			})
			if res.Err != nil || res.Status != ShapeRefusalBuildComplete {
				t.Fatalf("shape %d build failed: %+v", i, res)
			}
		}
		stats := InspectShapeScanStoreStats(db)
		if stats.Buckets == 0 || stats.Buckets > MaxShapeScanBuckets {
			t.Fatalf("expected unified shapeScanStore to hold bounded buckets (1..%d), got %+v", MaxShapeScanBuckets, stats)
		}

		// Shape #150 with 32 concurrent callers MUST still singleflight into 1 build!
		var s150Builds atomic.Int32
		gate := make(chan struct{})
		entered := make(chan struct{})
		var enteredOnce sync.Once
		cfg150 := ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: "POST:/s3-shape-150",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				s150Builds.Add(1)
				enteredOnce.Do(func() { close(entered) })
				<-gate
				visit(makeShapeRefusalMock("m-150", "v-150"))
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				return ShapeRefusalRecordingFacts{
					Name: m.Name,
					Keys: []ShapeRefusalKey{{Field: "body.id", Value: "v-150"}},
				}
			},
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < 32; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				r := LoadOrBuildShapeRefusalIndex(context.Background(), db, cfg150)
				if r.Err != nil || r.Status != ShapeRefusalBuildComplete {
					t.Errorf("shape 150 waiter failed: %+v", r)
				}
			}()
		}
		close(start)
		<-entered
		time.Sleep(15 * time.Millisecond)
		close(gate)
		wg.Wait()
		if got := s150Builds.Load(); got != 1 {
			t.Fatalf("shape #150 must singleflight into 1 build (not bypass cache past 128), got %d builds", got)
		}
	})
}

// TestRunShapeBucketBatchedFallbackWithFacts_ExtractorIsolationAndPanic
// proves S4: two waiters with different extractFacts closures on the same
// viewTag never share each other's facts, and a panic in one waiter's
// extractFacts returns UNKNOWN (error, NothingThere=false) only for its own
// extractor group without aborting unrelated waiters.
func TestRunShapeBucketBatchedFallbackWithFacts_ExtractorIsolationAndPanic(t *testing.T) {
	recs := []*models.Mock{
		{Name: "m-1", Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{"a": "alpha", "b": "beta"}}},
		{Name: "m-2", Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{"a": "gamma", "b": "delta"}}},
	}

	t.Run("distinct_extractors_on_same_viewTag_never_mix_facts", func(t *testing.T) {
		db := newShapeRefusalTestDB()
		now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
		gate := make(chan struct{})
		stream := func(_ context.Context, visit func(*models.Mock) bool) error {
			<-gate
			for _, m := range recs {
				if !visit(m) {
					return nil
				}
			}
			return nil
		}
		extractA := func(m *models.Mock) string { return m.Spec.Metadata["a"] }
		extractB := func(m *models.Mock) string { return m.Spec.Metadata["b"] }

		var resA, resB ShapeBucketBatchMatchResult
		var errA, errB error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			resA, errA = RunShapeBucketBatchedFallbackWithFacts(
				context.Background(), db, models.HTTP, "POST:/s4-mix", "v1", [32]byte{1},
				now, time.UTC, nil, stream, extractA,
				func(_ *models.Mock, f string) bool { return f == "alpha" },
			)
		}()
		go func() {
			defer wg.Done()
			resB, errB = RunShapeBucketBatchedFallbackWithFacts(
				context.Background(), db, models.HTTP, "POST:/s4-mix", "v1", [32]byte{2},
				now, time.UTC, nil, stream, extractB,
				func(_ *models.Mock, f string) bool { return f == "delta" },
			)
		}()
		time.Sleep(25 * time.Millisecond)
		close(gate)
		wg.Wait()
		if errA != nil || len(resA.CandidateNames) != 1 || resA.CandidateNames[0] != "m-1" {
			t.Fatalf("extractor A got res=%+v err=%v want [m-1]", resA, errA)
		}
		if errB != nil || len(resB.CandidateNames) != 1 || resB.CandidateNames[0] != "m-2" {
			t.Fatalf("extractor B got res=%+v err=%v want [m-2] (facts mixed across extractors!)", resB, errB)
		}
	})

	t.Run("one_extractor_panic_does_not_abort_or_refuse_other_waiters", func(t *testing.T) {
		db := newShapeRefusalTestDB()
		now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
		gate := make(chan struct{})
		stream := func(_ context.Context, visit func(*models.Mock) bool) error {
			<-gate
			for _, m := range recs {
				if !visit(m) {
					return nil
				}
			}
			return nil
		}
		panicExtract := func(_ *models.Mock) string { panic("boom") }
		healthyExtract := func(m *models.Mock) string { return m.Spec.Metadata["a"] }

		var resBad, resGood, resPlain ShapeBucketBatchMatchResult
		var errBad, errGood, errPlain error
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			resBad, errBad = RunShapeBucketBatchedFallbackWithFacts(
				context.Background(), db, models.HTTP, "POST:/s4-panic", "v1", [32]byte{11},
				now, time.UTC, nil, stream, panicExtract,
				func(_ *models.Mock, _ string) bool { return true },
			)
		}()
		go func() {
			defer wg.Done()
			resGood, errGood = RunShapeBucketBatchedFallbackWithFacts(
				context.Background(), db, models.HTTP, "POST:/s4-panic", "v1", [32]byte{12},
				now, time.UTC, nil, stream, healthyExtract,
				func(_ *models.Mock, f string) bool { return f == "gamma" },
			)
		}()
		go func() {
			defer wg.Done()
			resPlain, errPlain = RunShapeBucketBatchedFallback(
				context.Background(), db, models.HTTP, "POST:/s4-panic", "v1", [32]byte{13},
				now, time.UTC, nil, stream,
				func(m *models.Mock) bool { return m.Spec.Metadata["b"] == "beta" },
			)
		}()
		time.Sleep(25 * time.Millisecond)
		close(gate)
		wg.Wait()

		if !errors.Is(errBad, errShapeBucketFallbackPanicked) || resBad.NothingThere {
			t.Fatalf("panicking waiter must return UNKNOWN error (NothingThere=false), got res=%+v err=%v", resBad, errBad)
		}
		if errGood != nil || len(resGood.CandidateNames) != 1 || resGood.CandidateNames[0] != "m-2" {
			t.Fatalf("healthy WithFacts waiter must NOT be aborted by sibling extractor panic, got res=%+v err=%v", resGood, errGood)
		}
		if errPlain != nil || len(resPlain.CandidateNames) != 1 || resPlain.CandidateNames[0] != "m-1" {
			t.Fatalf("unrelated plain waiter must NOT be aborted by extractor panic, got res=%+v err=%v", resPlain, errPlain)
		}
	})
}
