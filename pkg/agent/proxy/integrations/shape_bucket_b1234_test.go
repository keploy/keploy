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

// inlineCloseBucketTestDB models a closed MockManager whose WhenRestaged runs
// the callback synchronously on the caller's goroutine (exact_shared.go:388).
type inlineCloseBucketTestDB struct {
	stagingBucketTestDB
	inlineClose atomic.Bool
	hookCalls   atomic.Int64
}

func newInlineCloseBucketTestDB() *inlineCloseBucketTestDB {
	return &inlineCloseBucketTestDB{
		stagingBucketTestDB: *newStagingBucketTestDB(),
	}
}

func (d *inlineCloseBucketTestDB) WhenRestaged(_ any, fn func()) {
	d.hookCalls.Add(1)
	if d.inlineClose.Load() {
		fn()
		return
	}
	d.mu.Lock()
	d.onRestage = append(d.onRestage, fn)
	d.mu.Unlock()
}

func (d *inlineCloseBucketTestDB) triggerOneShotRestage() {
	d.mu.Lock()
	d.recGen++
	cbs := d.onRestage
	d.onRestage = nil // letDerivedGo consumes registered hooks once!
	d.mu.Unlock()
	for _, fn := range cbs {
		fn()
	}
}

// heldMovedBucketTestDB models a heldScope whose staging moved
// (RecordedSetGen returns RestagedGeneration) while its base store moved to a
// newer generation.
type heldMovedBucketTestDB struct {
	*stagingEpochBucketTestDB
	moved      atomic.Bool
	stageMoved atomic.Bool
}

func (h *heldMovedBucketTestDB) BaseMockDb() MockMemDb { return h.stagingEpochBucketTestDB }
func (h *heldMovedBucketTestDB) RecordedSetGen() uint64 {
	if h.moved.Load() {
		return RestagedGeneration
	}
	return h.stagingEpochBucketTestDB.RecordedSetGen()
}
func (h *heldMovedBucketTestDB) StagingEpoch() uint64 {
	if h.stageMoved.Load() {
		return RestagedGeneration
	}
	return h.stagingEpochBucketTestDB.StagingEpoch()
}

type stagingEpochBucketTestDB struct {
	stagingBucketTestDB
	stageEpoch atomic.Uint64
}

func newStagingEpochBucketTestDB() *stagingEpochBucketTestDB {
	d := &stagingEpochBucketTestDB{
		stagingBucketTestDB: *newStagingBucketTestDB(),
	}
	d.stageEpoch.Store(1)
	return d
}

func (d *stagingEpochBucketTestDB) StagingEpoch() uint64 {
	return d.stageEpoch.Load()
}

func TestShapeBucketBuild_B1_ClosedStoreWhenRestagedInlineNoDeadlock(t *testing.T) {
	t.Run("closed_store_inline_callback_does_not_deadlock", func(t *testing.T) {
		db := newInlineCloseBucketTestDB()
		db.inlineClose.Store(true)
		t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		mocks := []*models.Mock{
			{Name: "m-1", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: t0, Metadata: map[string]string{"id": "101"}}},
			{Name: "m-2", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: t0.Add(time.Second), Metadata: map[string]string{"id": "102"}}},
		}
		done := make(chan error, 1)
		go func() {
			_, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, ShapeBucketConfig{
				Kind:  models.HTTP,
				Shape: "b1-closed-inline",
				Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
					for _, m := range mocks {
						if !visit(m) {
							break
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
			})
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("B1 deadlock: GetOrBuildShapeBucketIndex hung when WhenRestaged ran clearAll inline on a closed store")
		}
	})

	t.Run("restage_hook_reregisters_after_clearAll", func(t *testing.T) {
		db := newInlineCloseBucketTestDB()
		t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		mocks := []*models.Mock{
			{Name: "m-1", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: t0, Metadata: map[string]string{"id": "101"}}},
			{Name: "m-2", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: t0.Add(time.Second), Metadata: map[string]string{"id": "102"}}},
		}
		cfg := ShapeBucketConfig{
			Kind:  models.HTTP,
			Shape: "b1-reregister",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						break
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
		idx1, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
		if err != nil || !idx1.Complete {
			t.Fatalf("build 1 failed: err=%v", err)
		}
		if got := db.hookCalls.Load(); got != 1 {
			t.Fatalf("expected 1 hook registration, got %d", got)
		}
		// First restage consumes the one-shot hook and calls clearAll().
		db.triggerOneShotRestage()
		idx2, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
		if err != nil || !idx2.Complete {
			t.Fatalf("build 2 failed: err=%v", err)
		}
		if got := db.hookCalls.Load(); got != 2 {
			t.Fatalf("B1/B2: clearAll must reset hooked=false so WhenRestaged re-registers after restage 1 (got %d calls, want 2)", got)
		}
		// Second restage MUST also clear the store immediately via the re-registered hook.
		db.triggerOneShotRestage()
		st := getShapeBucketStore(db)
		st.mu.Lock()
		nEntries := len(st.entries)
		st.mu.Unlock()
		if nEntries != 0 {
			t.Fatalf("second restage did not clear store entries (len=%d)", nEntries)
		}
	})
}

func TestShapeBucketBuild_B2_MovedHeldStoreAndStagingEpochNotCached(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	t.Run("held_store_moved_returns_incomplete_and_does_not_poison_new_set", func(t *testing.T) {
		base := newStagingEpochBucketTestDB()
		base.mu.Lock()
		base.recGen = 2
		base.mu.Unlock()
		base.stageEpoch.Store(2)

		held := &heldMovedBucketTestDB{stagingEpochBucketTestDB: base}
		held.moved.Store(true)

		// Held store's Stream yields 0 mocks (OutsideTestPool returns nil,nil,ok=true after move).
		idxMoved, fromCache, err := GetOrBuildShapeBucketIndex(context.Background(), held, ShapeBucketConfig{
			Kind:  models.PostgresV3,
			Shape: "b2-held-moved",
			Stream: func(_ context.Context, _ func(*models.Mock) bool) error {
				return nil
			},
			Extract: func(_ *models.Mock) ShapeBucketExtracted {
				return ShapeBucketExtracted{}
			},
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if idxMoved.Complete || fromCache {
			t.Fatalf("B2: moved held store must return Complete=false fromCache=false, got Complete=%v fromCache=%v NumRecs=%d",
				idxMoved.Complete, fromCache, idxMoved.NumRecs)
		}

		// Subsequent real call on base (set 2) must NOT get a poisoned empty index!
		set2Mocks := []*models.Mock{
			{Name: "s2-1", Kind: models.PostgresV3, Spec: models.MockSpec{ReqTimestampMock: t0, Metadata: map[string]string{"id": "201"}}},
			{Name: "s2-2", Kind: models.PostgresV3, Spec: models.MockSpec{ReqTimestampMock: t0.Add(time.Second), Metadata: map[string]string{"id": "202"}}},
		}
		idx2, fromCache2, err := GetOrBuildShapeBucketIndex(context.Background(), base, ShapeBucketConfig{
			Kind:  models.PostgresV3,
			Shape: "b2-held-moved",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range set2Mocks {
					if !visit(m) {
						break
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
		})
		if err != nil || !idx2.Complete || fromCache2 || idx2.NumRecs != 2 {
			t.Fatalf("set 2 call must build cleanly with 2 recs, got err=%v complete=%v fromCache=%v numRecs=%d",
				err, idx2 != nil && idx2.Complete, fromCache2, idx2.NumRecs)
		}
	})

	t.Run("staging_epoch_change_mid_build_returns_incomplete_and_stores_nothing", func(t *testing.T) {
		base := newStagingEpochBucketTestDB()
		mocks := []*models.Mock{
			{Name: "s1-1", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: t0, Metadata: map[string]string{"id": "101"}}},
			{Name: "s1-2", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: t0.Add(time.Second), Metadata: map[string]string{"id": "102"}}},
		}
		var bumped atomic.Bool
		idx, fromCache, err := GetOrBuildShapeBucketIndex(context.Background(), base, ShapeBucketConfig{
			Kind:  models.HTTP,
			Shape: "b2-epoch-mid-build",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for i, m := range mocks {
					if i == 1 && bumped.CompareAndSwap(false, true) {
						// Scope close / restage moves StagingEpoch without bumping recGen.
						base.stageEpoch.Add(1)
					}
					if !visit(m) {
						break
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
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if idx.Complete || fromCache {
			t.Fatalf("B2: mid-build StagingEpoch move must return Complete=false fromCache=false, got Complete=%v fromCache=%v",
				idx.Complete, fromCache)
		}
		st := getShapeBucketStore(base)
		st.mu.Lock()
		nEntries := len(st.entries)
		st.mu.Unlock()
		if nEntries != 0 {
			t.Fatalf("B2: mid-build StagingEpoch move must store nothing (entries=%d)", nEntries)
		}
	})
}

func TestShapeBucketBuild_B3_BeforeFirstStartMarkSeparatesStartKey(t *testing.T) {
	db := newStagingBucketTestDB()
	db.mu.Lock()
	db.beforeFirst = true
	db.mu.Unlock()

	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	pause0Mocks := []*models.Mock{
		{Name: "p0-1", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: t0, Metadata: map[string]string{"id": "101"}}},
		{Name: "p0-2", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: t0.Add(time.Second), Metadata: map[string]string{"id": "102"}}},
	}
	allMocks := append(append([]*models.Mock(nil), pause0Mocks...),
		&models.Mock{Name: "p2-1", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: t0.Add(2 * time.Second), Metadata: map[string]string{"id": "201"}}},
	)

	var mu sync.Mutex
	curMocks := pause0Mocks
	var stats ShapeBucketStats
	cfg := ShapeBucketConfig{
		Kind:  models.HTTP,
		Shape: "b3-start-mark",
		Stats: &stats,
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			mu.Lock()
			list := append([]*models.Mock(nil), curMocks...)
			mu.Unlock()
			for _, m := range list {
				if !visit(m) {
					break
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

	// 1. Build at app start (BeforeFirstTest == true).
	idxStart, fromCache1, err := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
	if err != nil || !idxStart.Complete || fromCache1 || idxStart.NumRecs != 2 {
		t.Fatalf("start build failed: err=%v complete=%v fromCache=%v numRecs=%d",
			err, idxStart != nil && idxStart.Complete, fromCache1, idxStart.NumRecs)
	}

	// 2. Move into pause 2 (BeforeFirstTest == false) without restaging.
	//    Builder start mark in key MUST prevent reusing the app-start index.
	mu.Lock()
	curMocks = allMocks
	mu.Unlock()
	db.mu.Lock()
	db.beforeFirst = false
	db.curPause = 2
	db.mu.Unlock()

	idxPause2, fromCache2, err := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
	if err != nil || !idxPause2.Complete || fromCache2 || idxPause2.NumRecs != 3 {
		t.Fatalf("B3: post-start call must not reuse app-start index: err=%v complete=%v fromCache=%v numRecs=%d",
			err, idxPause2 != nil && idxPause2.Complete, fromCache2, idxPause2.NumRecs)
	}
	q201 := idxPause2.Query([]ShapeBucketSlot{{FieldName: "id", Value: "201"}}, ShapeBucketQueryOpts{Now: t0})
	if q201.NeverRecorded || len(q201.Candidates) != 1 || idxPause2.RecName(q201.Candidates[0]) != "p2-1" {
		t.Fatalf("B3: pause-2 value 201 must match p2-1, got %+v", q201)
	}

	// 3. Subsequent test open / pause 3 (BeforeFirstTest remains false) MUST hit cache.
	db.mu.Lock()
	db.openTest = "test-2"
	db.curPause = 3
	db.mu.Unlock()
	idxPause3, fromCache3, err := GetOrBuildShapeBucketIndex(context.Background(), db, cfg)
	if err != nil || !fromCache3 || idxPause3 != idxPause2 {
		t.Fatalf("post-start pause/test transition must hit cache: err=%v fromCache=%v same=%v",
			err, fromCache3, idxPause3 == idxPause2)
	}
}

func TestShapeBucketBuild_B4_SizeDropShedsUUIDLastAndSignalsSlowPath(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	t.Run("uuid_position_dropped_last_even_at_highest_slot_index", func(t *testing.T) {
		const n = 400
		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			mocks[i] = makeTestRecMock(fmt.Sprintf("sz-%04d", i), t0.Add(time.Duration(i)*time.Millisecond), map[string]string{
				"word_hi": fmt.Sprintf("alpha%c%c%c%c", 'a'+(i%26), 'a'+((i/26)%26), 'a'+((i/676)%26), 'a'+(i%7)),
				"word_lo": fmt.Sprintf("tier%c", 'a'+(i%4)),
				"uuid_id": fmt.Sprintf("550e8400-e29b-41d4-a716-%012x", i+1),
			})
		}
		// Base bytes: 400 * (7 + 24) = 12,400 B. Each slot adds 400 * 12 = 4,800 B.
		// Budget 18,500 B fits base + ONLY ONE slot (17,200 B <= 18,500 B < 22,000 B).
		// UUID is at slot 2 (highest index, so naive distinct-cap tie drops slot 2 first!).
		db := newShapeBucketTestDB(mocks)
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
			Kind:    models.PostgresV3,
			IsWrite: true,
			Shape:   "b4-uuid-shed-last",
			Limits:  ShapeScanLimits{MaxBytes: 18500},
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeBucketExtracted {
				return ShapeBucketExtracted{
					AnswerHasData: true,
					Slots: []ShapeBucketSlot{
						{FieldName: "word_hi", Value: m.Spec.Metadata["word_hi"]},
						{FieldName: "word_lo", Value: m.Spec.Metadata["word_lo"]},
						{FieldName: "uuid_id", Value: m.Spec.Metadata["uuid_id"]},
					},
				}
			},
		})
		if err != nil || !idx.Complete {
			t.Fatalf("build err=%v complete=%v", err, idx != nil && idx.Complete)
		}
		if idx.PosDroppedForSize(2) || !idx.PosPreferUUID(2) {
			t.Fatalf("B4: UUID slot 2 must be dropped LAST (after non-UUID slots 0 and 1): dropped=[%v,%v,%v] prefer2=%v",
				idx.PosDroppedForSize(0), idx.PosDroppedForSize(1), idx.PosDroppedForSize(2), idx.PosPreferUUID(2))
		}
		if !idx.PosDroppedForSize(0) || !idx.PosDroppedForSize(1) {
			t.Fatalf("expected non-UUID slots 0 and 1 to be dropped first, got dropped=[%v,%v,%v]",
				idx.PosDroppedForSize(0), idx.PosDroppedForSize(1), idx.PosDroppedForSize(2))
		}
	})

	t.Run("forced_uuid_size_drop_reports_slow_path_in_query_result", func(t *testing.T) {
		const n = 400
		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			mocks[i] = makeTestRecMock(fmt.Sprintf("szu-%04d", i), t0.Add(time.Duration(i)*time.Millisecond), map[string]string{
				"uuid_id": fmt.Sprintf("550e8400-e29b-41d4-a716-%012x", i+1),
			})
		}
		// Base bytes: 400 * (8 + 24) = 12,800 B. Slot 0 adds 4,800 B -> 17,600 B.
		// Budget 14,500 B fits base (12,800 B) ONLY by dropping UUID slot 0!
		db := newShapeBucketTestDB(mocks)
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
			Kind:    models.PostgresV3,
			IsWrite: true,
			Shape:   "b4-forced-uuid-drop",
			Limits:  ShapeScanLimits{MaxBytes: 14500},
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeBucketExtracted {
				return ShapeBucketExtracted{
					AnswerHasData: true,
					Slots: []ShapeBucketSlot{
						{FieldName: "uuid_id", Value: m.Spec.Metadata["uuid_id"]},
					},
				}
			},
		})
		if err != nil || !idx.Complete {
			t.Fatalf("build err=%v complete=%v", err, idx != nil && idx.Complete)
		}
		if !idx.PosDroppedForSize(0) || !idx.UUIDPositionDroppedForSize {
			t.Fatalf("B4: forced UUID size drop must set PosDroppedForSize(0) && UUIDPositionDroppedForSize, got dropped=%v flag=%v",
				idx.PosDroppedForSize(0), idx.UUIDPositionDroppedForSize)
		}
		q := idx.Query([]ShapeBucketSlot{
			{FieldName: "uuid_id", Value: "550e8400-e29b-41d4-a716-000000000028"},
		}, ShapeBucketQueryOpts{Now: t0})
		if q.Status != ShapeBucketQueryUseSlowPath || !q.UseSlowPath || !q.UUIDPositionDroppedForSize {
			t.Fatalf("B4: Query after forced UUID size drop must return UseSlowPath+UUIDPositionDroppedForSize (never GiantBucket offering another ID's row), got %+v", q)
		}
	})
}
