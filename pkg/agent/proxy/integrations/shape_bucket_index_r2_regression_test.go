package integrations

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

type memtwoBucketTestDB struct {
	MockMemDb
	mu           sync.Mutex
	kept         map[any]any
	restageHooks map[any]func()
	recGen       uint64
	stageGen     uint64
	outRev       uint64
	outsideView  bool
}

func newMemtwoBucketTestDB() *memtwoBucketTestDB {
	return &memtwoBucketTestDB{
		kept:         make(map[any]any),
		restageHooks: make(map[any]func()),
		recGen:       1,
		stageGen:     1,
		outRev:       1,
		outsideView:  true,
	}
}

func (d *memtwoBucketTestDB) Keep(slot any, init func() any) (any, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if v, ok := d.kept[slot]; ok {
		return v, true
	}
	v := init()
	d.kept[slot] = v
	return v, true
}

func (d *memtwoBucketTestDB) WhenRestaged(slot any, fn func()) {
	d.mu.Lock()
	d.restageHooks[slot] = fn
	d.mu.Unlock()
}

func (d *memtwoBucketTestDB) triggerRestage() {
	d.mu.Lock()
	d.recGen++
	d.stageGen++
	d.outRev++
	hooks := make([]func(), 0, len(d.restageHooks))
	for _, fn := range d.restageHooks {
		hooks = append(hooks, fn)
	}
	d.mu.Unlock()
	for _, fn := range hooks {
		fn()
	}
}

func (d *memtwoBucketTestDB) RecordedSetGen() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.recGen
}

func (d *memtwoBucketTestDB) StagingEpoch() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.recGen
}

func (d *memtwoBucketTestDB) StructuralStagingGeneration() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stageGen
}

func (d *memtwoBucketTestDB) StagingGeneration(_ models.Kind) (uint64, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stageGen, true
}

func (d *memtwoBucketTestDB) OutsidePoolStructuralRevision(_ models.Kind) (uint64, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.outRev, true
}

func (d *memtwoBucketTestDB) OutsidePoolRevision(_ models.Kind) (uint64, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.outRev, true
}

func (d *memtwoBucketTestDB) OutsideTestView() (bool, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.outsideView, true
}

func (d *memtwoBucketTestDB) CurrentTestWindow() (time.Time, time.Time) {
	return time.Time{}, time.Time{}
}
func (d *memtwoBucketTestDB) HasFirstTestFired() bool { return true }

func TestShapeBucketIndex_ConcurrencyImmutabilityCaseAndSize(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	t.Run("case_insensitive_parity_and_mixed_downgrade", func(t *testing.T) {
		mocks := []*models.Mock{
			{Name: "m-1", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: baseTime}},
			{Name: "m-2", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: baseTime.Add(time.Second)}},
		}
		vals := map[string]string{"m-1": "Alice@Example.COM", "m-2": "Bob@Example.COM"}
		db := newMemtwoBucketTestDB()
		cfg := ShapeBucketConfig{
			Kind:  models.HTTP,
			Shape: "ci-uniform",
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
					Slots: []ShapeBucketSlot{{
						FieldName:       "email",
						Value:           vals[m.Name],
						Class:           ShapeBucketSlotPlain,
						CaseInsensitive: true,
					}},
				}
			},
		}
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, cfg)
		if err != nil || !idx.Complete {
			t.Fatalf("build uniform CI: err=%v complete=%v", err, idx.Complete)
		}
		res := idx.Query([]ShapeBucketSlot{{FieldName: "email", Value: "alice@example.com", Class: ShapeBucketSlotPlain}}, ShapeBucketQueryOpts{})
		if res.NeverRecorded || len(res.Candidates) != 1 || idx.RecName(res.Candidates[0]) != "m-1" {
			t.Fatalf("uniform CI query without live flag: got %+v", res)
		}

		dbMix := newMemtwoBucketTestDB()
		cfgMix := cfg
		cfgMix.Shape = "ci-mixed"
		cfgMix.Extract = func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				AnswerHasData: true,
				Slots: []ShapeBucketSlot{{
					FieldName:       "email",
					Value:           vals[m.Name],
					Class:           ShapeBucketSlotPlain,
					CaseInsensitive: m.Name == "m-2",
				}},
			}
		}
		idxMix, _, err := GetOrBuildShapeBucketIndex(ctx, dbMix, cfgMix)
		if err != nil || !idxMix.Complete {
			t.Fatalf("build mixed CI: err=%v complete=%v", err, idxMix.Complete)
		}
		if !idxMix.PosUnsafe(0) {
			t.Fatalf("mixed CaseInsensitive slot must downgrade to posUnsafe")
		}
		resMix := idxMix.Query([]ShapeBucketSlot{{FieldName: "email", Value: "alice@example.com", Class: ShapeBucketSlotPlain, CaseInsensitive: true}}, ShapeBucketQueryOpts{})
		if resMix.NeverRecorded {
			t.Fatalf("mixed CI slot must never falsely refuse")
		}

		dbCS := newMemtwoBucketTestDB()
		cfgCS := cfg
		cfgCS.Shape = "cs-build-ci-live"
		cfgCS.Extract = func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				AnswerHasData: true,
				Slots: []ShapeBucketSlot{{
					FieldName:       "email",
					Value:           vals[m.Name],
					Class:           ShapeBucketSlotPlain,
					CaseInsensitive: false,
				}},
			}
		}
		idxCS, _, err := GetOrBuildShapeBucketIndex(ctx, dbCS, cfgCS)
		if err != nil || !idxCS.Complete {
			t.Fatalf("build CS: err=%v complete=%v", err, idxCS.Complete)
		}
		resCS := idxCS.Query([]ShapeBucketSlot{{FieldName: "email", Value: "alice@example.com", Class: ShapeBucketSlotPlain, CaseInsensitive: true}}, ShapeBucketQueryOpts{})
		if resCS.NeverRecorded {
			t.Fatalf("case-sensitive index with CI live query must not falsely refuse")
		}
	})

	t.Run("truncated_build_immutable_no_race_and_zero_retained_bytes", func(t *testing.T) {
		const n = 2000
		mocks := make([]*models.Mock, n)
		for i := range mocks {
			mocks[i] = &models.Mock{Name: fmt.Sprintf("tr-%05d", i), Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: baseTime}}
		}
		db := newMemtwoBucketTestDB()
		cfg := ShapeBucketConfig{
			Kind:   models.HTTP,
			Shape:  "trunc-race",
			Limits: ShapeScanLimits{MaxBytes: 16 << 10},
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
						{FieldName: "k1", Value: m.Name, Class: ShapeBucketSlotPlain},
						{FieldName: "k2", Value: "v-" + m.Name, Class: ShapeBucketSlotPlain},
					},
				}
			},
		}
		var wg sync.WaitGroup
		for g := 0; g < 64; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, cfg)
				if err != nil {
					t.Errorf("unexpected err: %v", err)
					return
				}
				if idx.Complete || !idx.Truncated {
					t.Errorf("want Complete=false Truncated=true, got Complete=%v Truncated=%v", idx.Complete, idx.Truncated)
				}
				if idx.EstimatedBytes() != 0 {
					t.Errorf("truncated index retained %d bytes, want 0", idx.EstimatedBytes())
				}
				q := idx.Query([]ShapeBucketSlot{{FieldName: "k1", Value: "never"}, {FieldName: "k2", Value: "never"}}, ShapeBucketQueryOpts{})
				if !q.UseSlowPath || q.NeverRecorded {
					t.Errorf("truncated query must return UseSlowPath=true NeverRecorded=false, got %+v", q)
				}
			}()
		}
		wg.Wait()
	})

	t.Run("shared_fallback_generic_type_isolation_snapshot_key_and_restage", func(t *testing.T) {
		db := newMemtwoBucketTestDB()
		slots := []ShapeBucketSlot{{FieldName: "email", Value: "user@example.com", Class: ShapeBucketSlotPlain}}
		now := baseTime.Add(24 * time.Hour)

		started := make(chan struct{})
		release := make(chan struct{})
		var strRes string
		var strErr error
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			strRes, _, strErr = RunShapeBucketSharedFallback[string](ctx, db, models.HTTP, "same-shape", slots, now, time.UTC, nil, func(context.Context) (string, error) {
				close(started)
				<-release
				return "ok-string", nil
			})
		}()
		<-started

		intRes, coalesced, intErr := RunShapeBucketSharedFallback[int](ctx, db, models.HTTP, "same-shape", slots, now, time.UTC, nil, func(context.Context) (int, error) {
			return 42, nil
		})
		if intErr != nil || intRes != 42 || coalesced {
			t.Fatalf("int fallback collided with string fallback: res=%d coalesced=%v err=%v", intRes, coalesced, intErr)
		}

		db.triggerRestage()
		var postRuns atomic.Int32
		postRes, postCoalesced, postErr := RunShapeBucketSharedFallback[string](ctx, db, models.HTTP, "same-shape", slots, now, time.UTC, nil, func(context.Context) (string, error) {
			postRuns.Add(1)
			return "fresh-after-restage", nil
		})
		close(release)
		wg.Wait()

		if strErr != nil || strRes != "ok-string" {
			t.Fatalf("pre-restage leader: res=%q err=%v", strRes, strErr)
		}
		if postErr != nil || postCoalesced || postRuns.Load() != 1 || postRes != "fresh-after-restage" {
			t.Fatalf("post-restage caller coalesced onto stale leader: res=%q coalesced=%v runs=%d err=%v", postRes, postCoalesced, postRuns.Load(), postErr)
		}
	})

	t.Run("cond_d_and_e_12k_and_30k_200char_emails_memory_and_restage_free", func(t *testing.T) {
		longPrefix := strings.Repeat("a", 180)
		alphaTag := func(n int) string {
			var b [5]byte
			for i := 4; i >= 0; i-- {
				b[i] = byte('a' + (n % 26))
				n /= 26
			}
			return string(b[:])
		}
		for _, count := range []int{12000, 30000} {
			t.Run(fmt.Sprintf("n=%d", count), func(t *testing.T) {
				mocks := make([]*models.Mock, count)
				emails := make([]string, count)
				for i := 0; i < count; i++ {
					mocks[i] = &models.Mock{
						Name: fmt.Sprintf("rec-%05d", i),
						Kind: models.PostgresV3,
						Spec: models.MockSpec{ReqTimestampMock: baseTime.Add(time.Duration(i) * time.Millisecond)},
					}
					emails[i] = longPrefix + alphaTag(i) + "@example.com"
				}
				db := newMemtwoBucketTestDB()
				stats := &ShapeBucketStats{}
				cfg := ShapeBucketConfig{
					Kind:  models.PostgresV3,
					Shape: fmt.Sprintf("emails-%d", count),
					Stats: stats,
					Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
						for _, m := range mocks {
							if !visit(m) {
								return nil
							}
						}
						return nil
					},
					Extract: func(m *models.Mock) ShapeBucketExtracted {
						var idxNum int
						_, _ = fmt.Sscanf(m.Name, "rec-%d", &idxNum)
						return ShapeBucketExtracted{
							AnswerHasData: true,
							Slots: []ShapeBucketSlot{
								{FieldName: "email", Value: emails[idxNum], Class: ShapeBucketSlotPlain},
								{FieldName: "day", Value: "2026-12-25", Class: ShapeBucketSlotDate},
							},
						}
					},
				}

				runtime.GC()
				runtime.GC()
				var before, after, afterRestage runtime.MemStats
				runtime.ReadMemStats(&before)

				var wg sync.WaitGroup
				var builtRef atomic.Pointer[ShapeBucketIndex]
				for g := 0; g < 200; g++ {
					wg.Add(1)
					go func(id int) {
						defer wg.Done()
						idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, cfg)
						if err != nil {
							t.Errorf("caller %d err=%v", id, err)
							return
						}
						builtRef.Store(idx)
						q := idx.Query([]ShapeBucketSlot{
							{FieldName: "email", Value: longPrefix + "miss" + alphaTag(id) + "@example.com", Class: ShapeBucketSlotPlain},
							{FieldName: "day", Value: "2026-12-26", Class: ShapeBucketSlotDate},
						}, ShapeBucketQueryOpts{
							Now:           baseTime.Add(24 * time.Hour),
							AppZone:       time.UTC,
							RefuseUnclear: ShapeBucketRefuseUnclearOnlyWithChangedDate,
						})
						if !q.NeverRecorded {
							t.Errorf("caller %d expected NeverRecorded=true, got %+v", id, q)
						}
					}(g)
				}
				wg.Wait()

				idx := builtRef.Load()
				if idx == nil || !idx.Complete || idx.Truncated {
					t.Fatalf("n=%d: want Complete=true Truncated=false, got idx=%v", count, idx)
				}
				if stats.Builds.Load() != 1 {
					t.Fatalf("n=%d: builds=%d, want 1", count, stats.Builds.Load())
				}

				runtime.GC()
				runtime.GC()
				runtime.ReadMemStats(&after)
				liveMB := float64(int64(after.HeapAlloc)-int64(before.HeapAlloc)) / (1024 * 1024)
				estMB := float64(idx.EstimatedBytes()) / (1024 * 1024)

				builtRef.Store(nil)
				idx = nil
				db.triggerRestage()
				runtime.GC()
				runtime.GC()
				runtime.ReadMemStats(&afterRestage)
				afterRestageMB := float64(int64(afterRestage.HeapAlloc)-int64(before.HeapAlloc)) / (1024 * 1024)

				t.Logf("COND_E n=%d (200-char emails + date): est=%.2f MB liveHeapDelta=%.2f MB afterRestageDelta=%.2f MB builds=%d hits=%d",
					count, estMB, liveMB, afterRestageMB, stats.Builds.Load(), stats.CacheHits.Load())
				if estMB > 4.0 {
					t.Fatalf("n=%d est=%.2f MB exceeds 4.0 MB", count, estMB)
				}
			})
		}
	})
}

func TestShapeBucketIndex_RejectDateMismatchKeepUnspentAndFA(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	t.Run("giant_dated_bucket_rejects_impossible_date_with_zero_loads", func(t *testing.T) {
		const n = 6000
		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			mocks[i] = &models.Mock{
				Name: fmt.Sprintf("gd-%05d", i),
				Kind: models.HTTP,
				Spec: models.MockSpec{ReqTimestampMock: recAt.Add(time.Duration(i) * time.Millisecond)},
			}
		}
		db := newMemtwoBucketTestDB()
		stats := &ShapeBucketStats{}
		cfg := ShapeBucketConfig{
			Kind:  models.HTTP,
			Shape: "giant-dated-reject",
			Stats: stats,
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(_ *models.Mock) ShapeBucketExtracted {
				return ShapeBucketExtracted{
					AnswerHasData: true,
					Slots: []ShapeBucketSlot{
						{FieldName: "day", Value: "2026-12-25", Class: ShapeBucketSlotDate},
					},
				}
			},
		}

		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, cfg)
		if err != nil || !idx.Complete {
			t.Fatalf("build giant dated: err=%v complete=%v", err, idx.Complete)
		}
		liveSlots := []ShapeBucketSlot{{FieldName: "day", Value: "2020-01-01", Class: ShapeBucketSlotDate}}
		opts := ShapeBucketQueryOpts{
			Now:     now,
			AppZone: time.UTC,
			Stats:   stats,
		}
		q := idx.Query(liveSlots, opts)
		if !q.GiantBucket {
			t.Fatalf("expected GiantBucket=true, got %+v", q)
		}

		// With IsKnownValue proving 2020-01-01 is a known static date, the shared
		// judge returns VerdictDifferent (asked once per distinct date) -> 0 loads!
		optsKnown := opts
		optsKnown.BaseDynamicOpts = dynamicval.Options{
			IsKnownValue: func(v string) bool { return v == "2020-01-01" },
		}

		var loads atomic.Int64
		var wg sync.WaitGroup
		for g := 0; g < 200; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				won, _, cErr := idx.ClaimNextOrdered(ctx, q.BucketSig, liveSlots, optsKnown, nil,
					func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
						loads.Add(1)
						return ShapeBucketClaimWon, nil
					})
				if cErr != nil || won {
					t.Errorf("known-different date must not match: won=%v err=%v", won, cErr)
				}
			}()
		}
		wg.Wait()

		if loads.Load() != 0 {
			t.Fatalf("shared-judge known-different giant bucket did %d disk loads, want 0", loads.Load())
		}
		if stats.Builds.Load() != 1 || stats.RankPasses.Load() != 1 {
			t.Fatalf("want builds=1 rankPasses=1, got builds=%d rankPasses=%d",
				stats.Builds.Load(), stats.RankPasses.Load())
		}
	})

	t.Run("repeatable_read_keep_unspent_reuses_winner", func(t *testing.T) {
		const n = 64
		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			mocks[i] = &models.Mock{
				Name: fmt.Sprintf("rep-%03d", i),
				Kind: models.HTTP,
				Spec: models.MockSpec{ReqTimestampMock: recAt.Add(time.Duration(i) * time.Millisecond)},
			}
		}
		db := newMemtwoBucketTestDB()
		cfg := ShapeBucketConfig{
			Kind:  models.HTTP,
			Shape: "repeat-keep-unspent",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(_ *models.Mock) ShapeBucketExtracted {
				return ShapeBucketExtracted{
					AnswerHasData: true,
					Slots: []ShapeBucketSlot{
						{FieldName: "day", Value: "2026-12-25", Class: ShapeBucketSlotDate},
					},
				}
			},
		}
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, cfg)
		if err != nil || !idx.Complete {
			t.Fatalf("build: err=%v complete=%v", err, idx.Complete)
		}
		liveSlots := []ShapeBucketSlot{{FieldName: "day", Value: "2026-12-26", Class: ShapeBucketSlotDate}}
		opts := ShapeBucketQueryOpts{Now: now, AppZone: time.UTC}
		q := idx.Query(liveSlots, opts)
		if !q.GiantBucket {
			t.Fatalf("expected GiantBucket=true, got %+v", q)
		}
		for call := 0; call < 5; call++ {
			won, recIdx, cErr := idx.ClaimNextOrdered(ctx, q.BucketSig, liveSlots, opts, nil,
				func(_ uint32, _ string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					return ShapeBucketClaimWonKeepUnspent, nil
				})
			if cErr != nil || !won || recIdx != 0 {
				t.Fatalf("call %d: want won=true recIdx=0, got won=%v recIdx=%d err=%v", call, won, recIdx, cErr)
			}
		}
	})

	t.Run("var_arity_outlier_tolerance_and_ulid_read_safety", func(t *testing.T) {
		mocks := make([]*models.Mock, 20)
		for i := range mocks {
			mocks[i] = &models.Mock{
				Name: fmt.Sprintf("va-%02d", i),
				Kind: models.HTTP,
				Spec: models.MockSpec{ReqTimestampMock: recAt.Add(time.Duration(i) * time.Millisecond)},
			}
		}
		db := newMemtwoBucketTestDB()
		cfg := ShapeBucketConfig{
			Kind:           models.HTTP,
			Shape:          "var-arity-tol",
			UUIDSafeInView: true,
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeBucketExtracted {
				if m.Name == "va-03" {
					return ShapeBucketExtracted{
						AnswerHasData: true,
						Slots: []ShapeBucketSlot{
							{FieldName: "ulid", Value: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Class: ShapeBucketSlotPlain},
						},
					}
				}
				return ShapeBucketExtracted{
					AnswerHasData: true,
					Slots: []ShapeBucketSlot{
						{FieldName: "ulid", Value: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Class: ShapeBucketSlotPlain},
						{FieldName: "k", Value: m.Name, Class: ShapeBucketSlotPlain},
					},
				}
			},
		}
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, cfg)
		if err != nil || !idx.Complete {
			t.Fatalf("build: err=%v complete=%v", err, idx.Complete)
		}
		if idx.HasVariableArity {
			t.Fatalf("single outlier should stay in undecidedRecs without disabling Query")
		}
		if idx.PosUnsafe(0) {
			t.Fatalf("ULID on opt-in UUIDSafeInView read view must stay safe")
		}
		q := idx.Query([]ShapeBucketSlot{
			{FieldName: "ulid", Value: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Class: ShapeBucketSlotPlain},
			{FieldName: "k", Value: "va-05", Class: ShapeBucketSlotPlain},
		}, ShapeBucketQueryOpts{})
		if q.UseSlowPath || q.NeverRecorded || len(q.Candidates) < 1 {
			t.Fatalf("unexpected query result with 1 var-arity outlier: %+v", q)
		}
		// Default (UUIDSafeInView=false) must NOT refuse a new ULID on read.
		cfgDef := cfg
		cfgDef.UUIDSafeInView = false
		idxDef, _, err := GetOrBuildShapeBucketIndex(ctx, db, cfgDef)
		if err != nil || !idxDef.Complete {
			t.Fatalf("default build: err=%v complete=%v", err, idxDef != nil && idxDef.Complete)
		}
		qDef := idxDef.Query([]ShapeBucketSlot{
			{FieldName: "ulid", Value: "01BX5ZZKBKACTAV9WEVGEMMVRY", Class: ShapeBucketSlotPlain},
			{FieldName: "k", Value: "va-05", Class: ShapeBucketSlotPlain},
		}, ShapeBucketQueryOpts{})
		if qDef.NeverRecorded {
			t.Fatalf("default UUIDSafeInView=false must not refuse new ULID on read: %+v", qDef)
		}
	})
}

// TestShapeBucketIndex_ReadUUIDUnsafeNeverChangesAnswer proves F1: with default
// ShapeBucketConfig (UUIDSafeInView=false), UUID positions stay unsafe so Query
// narrows on all other safe positions without ever returning NeverRecorded on a
// UUID-only change (including app start, between tests, and open test). Opt-in
// UUIDSafeInView=true builds a distinct cached index that refuses new-UUID reads
// between tests / in open tests, and STILL ignores UUIDSafeInView at app start.
func TestShapeBucketIndex_ReadUUIDUnsafeNeverChangesAnswer(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	recUUID := "11111111-1111-4111-8111-111111111111"
	newUUID := "99999999-9999-4999-8999-999999999999"

	mocks := []*models.Mock{
		{Name: "http-r1", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: recTS, Metadata: map[string]string{"order_id": recUUID, "tenant": "acme", "amount": "100"}}},
		{Name: "http-r2", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: recTS.Add(time.Second), Metadata: map[string]string{"order_id": "22222222-2222-4222-8222-222222222222", "tenant": "beta", "amount": "200"}}},
	}

	for _, state := range []struct {
		name        string
		outsideView bool
		beforeFirst bool
	}{
		{"app_start", true, true},
		{"between_tests", true, false},
		{"open_test", false, false},
	} {
		t.Run("http_read_"+state.name, func(t *testing.T) {
			db := newMemtwoBucketTestDB()
			db.outsideView = state.outsideView
			cfg := ShapeBucketConfig{
				Kind:    models.HTTP,
				Shape:   "GET /v1/orders",
				IsWrite: false,
				// Default UUIDSafeInView=false: NEVER refuses new UUIDs.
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
							{FieldName: "order_id", Value: m.Spec.Metadata["order_id"], Class: ShapeBucketSlotUUID},
							{FieldName: "tenant", Value: m.Spec.Metadata["tenant"], Class: ShapeBucketSlotPlain},
							{FieldName: "amount", Value: m.Spec.Metadata["amount"], Class: ShapeBucketSlotPlain},
						},
					}
				},
			}
			idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, cfg)
			if err != nil || !idx.Complete {
				t.Fatalf("build default-UUID read: err=%v complete=%v", err, idx.Complete)
			}
			if idx.UUIDSafeInView || !idx.PosUnsafe(0) {
				t.Fatalf("default config must have UUIDSafeInView=false and slot 0 posUnsafe=true, got UUIDSafeInView=%v posUnsafe0=%v",
					idx.UUIDSafeInView, idx.PosUnsafe(0))
			}

			qOpts := ShapeBucketQueryOpts{BeforeFirstTest: state.beforeFirst}

			// 1) Default config + new UUID ONLY -> narrowed by tenant+amount to http-r1, NEVER refused.
			qNewUUID := idx.Query([]ShapeBucketSlot{
				{FieldName: "order_id", Value: newUUID, Class: ShapeBucketSlotUUID},
				{FieldName: "tenant", Value: "acme", Class: ShapeBucketSlotPlain},
				{FieldName: "amount", Value: "100", Class: ShapeBucketSlotPlain},
			}, qOpts)
			if qNewUUID.NeverRecorded || qNewUUID.UseSlowPath || len(qNewUUID.Candidates) != 1 || idx.RecName(qNewUUID.Candidates[0]) != "http-r1" {
				t.Fatalf("%s default new-UUID-only read: want narrowed [http-r1] NeverRecorded=false, got %+v", state.name, qNewUUID)
			}

			// 2) New UUID + second changed safe value -> NeverRecorded=true (0 loads).
			qSecondChanged := idx.Query([]ShapeBucketSlot{
				{FieldName: "order_id", Value: newUUID, Class: ShapeBucketSlotUUID},
				{FieldName: "tenant", Value: "acme", Class: ShapeBucketSlotPlain},
				{FieldName: "amount", Value: "999", Class: ShapeBucketSlotPlain},
			}, qOpts)
			if !qSecondChanged.NeverRecorded {
				t.Fatalf("%s new-UUID + changed safe amount: want NeverRecorded=true, got %+v", state.name, qSecondChanged)
			}

			// 3) Opt-in UUIDSafeInView=true (e.g. PG/MySQL/Mongo/gRPC read) must build
			// a distinct cached index: refuses between tests / open test, and STILL
			// never refuses at app start (BeforeFirstTest=true).
			cfgSafe := cfg
			cfgSafe.UUIDSafeInView = true
			idxSafe, fromCache, err := GetOrBuildShapeBucketIndex(ctx, db, cfgSafe)
			if err != nil || !idxSafe.Complete || fromCache {
				t.Fatalf("opt-in UUIDSafeInView read must build distinct index: err=%v complete=%v fromCache=%v", err, idxSafe.Complete, fromCache)
			}
			qSafe := idxSafe.Query([]ShapeBucketSlot{
				{FieldName: "order_id", Value: newUUID, Class: ShapeBucketSlotUUID},
				{FieldName: "tenant", Value: "acme", Class: ShapeBucketSlotPlain},
				{FieldName: "amount", Value: "100", Class: ShapeBucketSlotPlain},
			}, qOpts)
			if state.beforeFirst {
				if qSafe.NeverRecorded || len(qSafe.Candidates) != 1 || idxSafe.RecName(qSafe.Candidates[0]) != "http-r1" {
					t.Fatalf("app start must ignore opt-in UUIDSafeInView and return [http-r1], got %+v", qSafe)
				}
			} else if !qSafe.NeverRecorded {
				t.Fatalf("%s opt-in UUIDSafeInView read must return NeverRecorded=true, got %+v", state.name, qSafe)
			}
		})
	}
}
