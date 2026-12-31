package integrations

import (
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// ramOnlyEmptyRangerStore models a RAM-only MockManager that implements
// RecordedSetRanger (so hasKindRecordedSetRanger returns true), returns
// noSource (ran=false, err=nil) from RangeRecordedOfKind, supports Keep +
// WhenRestaged + RecordedSetGen + OwnedLister + RecordedWindowScheduleReader,
// and therefore exercises the LMP:561 (noSource -> useWholeSet=false) ->
// LMP:852 -> LMP:1615 (ensureInMemShapes) fallback path.
type ramOnlyEmptyRangerStore struct {
	MockMemDb
	mu           sync.RWMutex
	gen          uint64
	outside      bool
	openStart    time.Time
	owned        []*models.Mock
	ownedSet     map[*models.Mock]bool
	otherMapped  map[string]bool
	outsideSet   map[*models.Mock]bool
	sched        *models.WindowSchedule
	kept         map[any]any
	restageHooks map[any]func()
}

func newRAMOnlyEmptyRangerStore(gen uint64, outside bool, openStart time.Time) *ramOnlyEmptyRangerStore {
	return &ramOnlyEmptyRangerStore{
		gen:          gen,
		outside:      outside,
		openStart:    openStart,
		ownedSet:     make(map[*models.Mock]bool),
		otherMapped:  make(map[string]bool),
		outsideSet:   make(map[*models.Mock]bool),
		kept:         make(map[any]any),
		restageHooks: make(map[any]func()),
	}
}

func (s *ramOnlyEmptyRangerStore) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*models.Mock, len(s.owned))
	copy(out, s.owned)
	return out, nil
}
func (s *ramOnlyEmptyRangerStore) ClaimOnce(string) bool { return true }
func (s *ramOnlyEmptyRangerStore) SetCurrentTestWindow(start, _ time.Time) {
	s.mu.Lock()
	s.openStart = start
	s.outside = start.IsZero()
	s.mu.Unlock()
}
func (s *ramOnlyEmptyRangerStore) IsTestWindowActive() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return !s.outside
}
func (s *ramOnlyEmptyRangerStore) HasFirstTestFired() bool { return true }
func (s *ramOnlyEmptyRangerStore) FirstTestWindowStart() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.openStart
}
func (s *ramOnlyEmptyRangerStore) WindowSnapshot() models.WindowSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return models.WindowSnapshot{Active: !s.outside, FirstTestFired: true}
}
func (s *ramOnlyEmptyRangerStore) CurrentTestWindow() (time.Time, time.Time) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.outside || s.openStart.IsZero() {
		return time.Time{}, time.Time{}
	}
	return s.openStart, s.openStart.Add(time.Hour)
}

func (s *ramOnlyEmptyRangerStore) RecordedSetGen() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.gen
}

func (s *ramOnlyEmptyRangerStore) RangeRecordedSet(_ models.Kind, _ func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	// Return (false, nil) to exercise noSource fallback to inMemMocks.
	return false, nil
}

func (s *ramOnlyEmptyRangerStore) IsOutsideTest() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.outside
}

func (s *ramOnlyEmptyRangerStore) OwnedRecordings() (uint64, []*models.Mock, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.outside {
		return 0, nil, false
	}
	out := make([]*models.Mock, len(s.owned))
	copy(out, s.owned)
	return s.gen, out, true
}

func (s *ramOnlyEmptyRangerStore) OwnedByOpenTest(m *models.Mock) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ownedSet[m]
}

func (s *ramOnlyEmptyRangerStore) MappedToOtherTest(name string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.otherMapped[name]
}

func (s *ramOnlyEmptyRangerStore) IsOutsideEveryTestRecording(m *models.Mock) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.outsideSet[m]
}

func (s *ramOnlyEmptyRangerStore) RecordedWindowSchedule() *models.WindowSchedule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sched
}

func (s *ramOnlyEmptyRangerStore) Keep(slot any, build func() any) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.kept[slot]; ok {
		return v, true
	}
	v := build()
	s.kept[slot] = v
	return v, true
}

var (
	_ MockMemDb                        = (*ramOnlyEmptyRangerStore)(nil)
	_ ParserKeep                       = (*ramOnlyEmptyRangerStore)(nil)
	_ Restaged                         = (*ramOnlyEmptyRangerStore)(nil)
	_ RecordedSetGenReader             = (*ramOnlyEmptyRangerStore)(nil)
	_ RecordedSetRanger                = (*ramOnlyEmptyRangerStore)(nil)
	_ OwnedLister                      = (*ramOnlyEmptyRangerStore)(nil)
	_ TestOwner                        = (*ramOnlyEmptyRangerStore)(nil)
	_ MappedOwnerReader                = (*ramOnlyEmptyRangerStore)(nil)
	_ OutsideEveryTestRecordingChecker = (*ramOnlyEmptyRangerStore)(nil)
	_ IsOutsideTestReader              = (*ramOnlyEmptyRangerStore)(nil)
	_ RecordedWindowScheduleReader     = (*ramOnlyEmptyRangerStore)(nil)
)

func (s *ramOnlyEmptyRangerStore) WhenRestaged(slot any, fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.restageHooks[slot] = fn
}

func (s *ramOnlyEmptyRangerStore) restage(newOwned []*models.Mock, newOther []*models.Mock, newOutside []*models.Mock, outside bool, openStart time.Time, sched *models.WindowSchedule) {
	s.mu.Lock()
	s.gen++
	s.outside = outside
	s.openStart = openStart
	s.sched = sched
	s.owned = append([]*models.Mock(nil), newOwned...)
	s.ownedSet = make(map[*models.Mock]bool, len(newOwned))
	for _, m := range newOwned {
		s.ownedSet[m] = true
	}
	s.otherMapped = make(map[string]bool, len(newOther))
	for _, m := range newOther {
		s.otherMapped[m.Name] = true
	}
	s.outsideSet = make(map[*models.Mock]bool, len(newOutside))
	for _, m := range newOutside {
		s.outsideSet[m] = true
	}
	hooks := make([]func(), 0, len(s.restageHooks))
	for _, fn := range s.restageHooks {
		hooks = append(hooks, fn)
	}
	s.mu.Unlock()
	for _, fn := range hooks {
		fn()
	}
}

func makeMemcachedLikeWriteMock(name, key, val string, ts time.Time) *models.Mock {
	return &models.Mock{
		Kind: models.Kind("Memcached"),
		Name: name,
		Spec: models.MockSpec{
			ReqTimestampMock: ts,
			Metadata: map[string]string{
				"key": key,
				"val": val,
			},
			ReqBodyNoise: map[string][]string{
				"val": {"^.*$"},
			},
		},
	}
}

// TestMayServe_InMemShapeFallback_ConstantReadsPerCall_200Vs2000 verifies that
// when a RAM-only store falls back from RecordedSetRanger (noSource) to
// in-memory shapeMocks, the number of extract reads per MayServe call stays
// O(1) (constant) from N=200 to N=2000 in both open-test (all-distinct AND
// repeating) and pause modes, while preserving Rule 5 refusals and restage
// invalidation.
func TestMayServe_InMemShapeFallback_ConstantReadsPerCall_200Vs2000(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	openStart := t0.Add(10 * time.Minute)
	kind := models.Kind("Memcached")
	shapeKeyFn := func(m *models.Mock) string {
		if m == nil {
			return ""
		}
		return "set:" + m.Spec.Metadata["key"]
	}

	t.Run("open_test_all_distinct_writes_constant_reads_200_vs_2000", func(t *testing.T) {
		measure := func(n int) float64 {
			db := newRAMOnlyEmptyRangerStore(1, false, openStart)
			mocks := make([]*models.Mock, n)
			for i := 0; i < n; i++ {
				mocks[i] = makeMemcachedLikeWriteMock(
					fmt.Sprintf("mc-distinct-%d", i),
					"shared-key",
					fmt.Sprintf("distinct-val-%05d", i),
					openStart.Add(time.Duration(i+1)*time.Millisecond),
				)
			}
			db.restage(mocks, nil, nil, false, openStart, nil)

			var extractCalls atomic.Int64
			extract := func(m *models.Mock) []ClearIDEntry {
				extractCalls.Add(1)
				if m == nil {
					return nil
				}
				return []ClearIDEntry{
					{Field: "key", Value: m.Spec.Metadata["key"]},
					{Field: "val", Value: m.Spec.Metadata["val"]},
				}
			}

			for i := 0; i < n; i++ {
				ok := MayServe(MayServeConfig{
					DB:         db,
					Kind:       kind,
					ShapeMocks: mocks,
					ShapeKey:   shapeKeyFn,
					Extract:    extract,
				}, mocks[i], []ClearIDEntry{
					{Field: "key", Value: "shared-key"},
					{Field: "val", Value: fmt.Sprintf("live-fresh-%05d", i)},
				})
				if !ok {
					t.Fatalf("N=%d call %d: MayServe returned false for all-distinct open-test writes; want true", n, i)
				}
			}
			return float64(extractCalls.Load()) / float64(n)
		}

		reads200 := measure(200)
		reads2000 := measure(2000)
		t.Logf("open_test_all_distinct: reads/call N=200 -> %.2f, N=2000 -> %.2f", reads200, reads2000)
		if reads200 > 6.0 {
			t.Fatalf("N=200 reads/call = %.2f; want <= 6.0 (constant O(1) after warm-up)", reads200)
		}
		if reads2000 > 6.0 {
			t.Fatalf("N=2000 reads/call = %.2f; want <= 6.0 (constant O(1) after warm-up)", reads2000)
		}
		if reads2000 > reads200*1.5 {
			t.Fatalf("reads/call grew super-constantly: N=200 %.2f -> N=2000 %.2f", reads200, reads2000)
		}
	})

	t.Run("open_test_repeating_writes_refuses_stranger_and_constant_reads_200_vs_2000", func(t *testing.T) {
		measure := func(n int) float64 {
			db := newRAMOnlyEmptyRangerStore(1, false, openStart)
			earlier := makeMemcachedLikeWriteMock("mc-earlier-0", "shared-key", "cust-repeat", t0.Add(time.Second))
			owned := make([]*models.Mock, n)
			for i := 0; i < n; i++ {
				val := fmt.Sprintf("cust-uniq-%05d", i)
				if i < 2 {
					val = "cust-repeat"
				}
				owned[i] = makeMemcachedLikeWriteMock(
					fmt.Sprintf("mc-open-%d", i),
					"shared-key",
					val,
					openStart.Add(time.Duration(i+1)*time.Millisecond),
				)
			}
			allMocks := make([]*models.Mock, 0, n+1)
			allMocks = append(allMocks, earlier)
			allMocks = append(allMocks, owned...)
			db.restage(owned, []*models.Mock{earlier}, nil, false, openStart, nil)

			var extractCalls atomic.Int64
			extract := func(m *models.Mock) []ClearIDEntry {
				extractCalls.Add(1)
				if m == nil {
					return nil
				}
				return []ClearIDEntry{
					{Field: "key", Value: m.Spec.Metadata["key"]},
					{Field: "val", Value: m.Spec.Metadata["val"]},
				}
			}

			for i := 0; i < n; i++ {
				ok := MayServe(MayServeConfig{
					DB:         db,
					Kind:       kind,
					ShapeMocks: allMocks,
					ShapeKey:   shapeKeyFn,
					Extract:    extract,
				}, owned[i], []ClearIDEntry{
					{Field: "key", Value: "shared-key"},
					{Field: "val", Value: "cust-stranger-C"},
				})
				if ok {
					t.Fatalf("N=%d call %d: MayServe returned true for stranger C against repeating+earlier open-test field; want false", n, i)
				}
			}
			return float64(extractCalls.Load()) / float64(n)
		}

		reads200 := measure(200)
		reads2000 := measure(2000)
		t.Logf("open_test_repeating: reads/call N=200 -> %.2f, N=2000 -> %.2f", reads200, reads2000)
		if reads200 > 6.0 {
			t.Fatalf("N=200 reads/call = %.2f; want <= 6.0", reads200)
		}
		if reads2000 > 6.0 {
			t.Fatalf("N=2000 reads/call = %.2f; want <= 6.0", reads2000)
		}
		if reads2000 > reads200*1.5 {
			t.Fatalf("reads/call grew super-constantly: N=200 %.2f -> N=2000 %.2f", reads200, reads2000)
		}
	})

	t.Run("pause_repeating_writes_refuses_stranger_and_constant_reads_200_vs_2000", func(t *testing.T) {
		sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
			{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
		})
		measure := func(n int) float64 {
			db := newRAMOnlyEmptyRangerStore(1, true, time.Time{})
			mocks := make([]*models.Mock, n)
			for i := 0; i < n; i++ {
				var ts time.Time
				val := fmt.Sprintf("cust-pause-%05d", i)
				if i%2 == 0 {
					ts = t0.Add(2*time.Minute + time.Duration(i)*time.Microsecond)
				} else {
					ts = t0.Add(7*time.Minute + time.Duration(i)*time.Microsecond)
				}
				if i < 2 {
					val = "cust-shared-pause"
				}
				mocks[i] = makeMemcachedLikeWriteMock(
					fmt.Sprintf("mc-pause-%d", i),
					"shared-key",
					val,
					ts,
				)
			}
			db.restage(nil, nil, mocks, true, time.Time{}, sched)

			var extractCalls atomic.Int64
			extract := func(m *models.Mock) []ClearIDEntry {
				extractCalls.Add(1)
				if m == nil {
					return nil
				}
				return []ClearIDEntry{
					{Field: "key", Value: m.Spec.Metadata["key"]},
					{Field: "val", Value: m.Spec.Metadata["val"]},
				}
			}

			for i := 0; i < n; i++ {
				ok := MayServe(MayServeConfig{
					DB:         db,
					Kind:       kind,
					ShapeMocks: mocks,
					ShapeKey:   shapeKeyFn,
					Extract:    extract,
				}, mocks[i], []ClearIDEntry{
					{Field: "key", Value: "shared-key"},
					{Field: "val", Value: "cust-stranger-pause"},
				})
				if ok {
					t.Fatalf("N=%d call %d: MayServe returned true for stranger in multi-pause repeating set; want false", n, i)
				}
			}
			return float64(extractCalls.Load()) / float64(n)
		}

		reads200 := measure(200)
		reads2000 := measure(2000)
		t.Logf("pause_repeating: reads/call N=200 -> %.2f, N=2000 -> %.2f", reads200, reads2000)
		if reads200 > 6.0 {
			t.Fatalf("N=200 reads/call = %.2f; want <= 6.0", reads200)
		}
		if reads2000 > 6.0 {
			t.Fatalf("N=2000 reads/call = %.2f; want <= 6.0", reads2000)
		}
		if reads2000 > reads200*1.5 {
			t.Fatalf("reads/call grew super-constantly: N=200 %.2f -> N=2000 %.2f", reads200, reads2000)
		}
	})

	t.Run("restage_invalidates_inmem_cache_and_concurrent_race_safe", func(t *testing.T) {
		sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
			{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
		})
		db := newRAMOnlyEmptyRangerStore(1, true, time.Time{})
		// Stage 1: repeating across 2 pauses -> stranger MUST be refused.
		p1a := makeMemcachedLikeWriteMock("mc-r-1", "shared-key", "cust-A", t0.Add(2*time.Minute))
		p2a := makeMemcachedLikeWriteMock("mc-r-2", "shared-key", "cust-A", t0.Add(7*time.Minute))
		p2b := makeMemcachedLikeWriteMock("mc-r-3", "shared-key", "cust-B", t0.Add(7*time.Minute+time.Second))
		stage1 := []*models.Mock{p1a, p2a, p2b}
		db.restage(nil, nil, stage1, true, time.Time{}, sched)

		extract := func(m *models.Mock) []ClearIDEntry {
			if m == nil {
				return nil
			}
			return []ClearIDEntry{
				{Field: "key", Value: m.Spec.Metadata["key"]},
				{Field: "val", Value: m.Spec.Metadata["val"]},
			}
		}

		if MayServe(MayServeConfig{
			DB:         db,
			Kind:       kind,
			ShapeMocks: stage1,
			ShapeKey:   shapeKeyFn,
			Extract:    extract,
		}, p1a, []ClearIDEntry{{Field: "key", Value: "shared-key"}, {Field: "val", Value: "cust-C"}}) {
			t.Fatalf("stage 1: expected stranger C to be refused")
		}

		// Stage 2: restage same slice length with single-pause distinct values -> stranger MUST be allowed.
		s2a := makeMemcachedLikeWriteMock("mc-s2-1", "shared-key", "cust-X", t0.Add(2*time.Minute))
		s2b := makeMemcachedLikeWriteMock("mc-s2-2", "shared-key", "cust-Y", t0.Add(2*time.Minute+time.Second))
		s2c := makeMemcachedLikeWriteMock("mc-s2-3", "shared-key", "cust-Z", t0.Add(2*time.Minute+2*time.Second))
		stage2 := []*models.Mock{s2a, s2b, s2c}
		db.restage(nil, nil, stage2, true, time.Time{}, sched)

		if !MayServe(MayServeConfig{
			DB:         db,
			Kind:       kind,
			ShapeMocks: stage2,
			ShapeKey:   shapeKeyFn,
			Extract:    extract,
		}, s2a, []ClearIDEntry{{Field: "key", Value: "shared-key"}, {Field: "val", Value: "cust-C"}}) {
			t.Fatalf("stage 2 after restage: expected stranger C to be served (no cross-pause repeat); stale inMem cache?")
		}

		// Concurrent readers + restager under -race.
		var wg sync.WaitGroup
		for g := 0; g < 6; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for iter := 0; iter < 40; iter++ {
					set := stage1
					cand := p1a
					if (id+iter)%2 == 1 {
						set = stage2
						cand = s2a
					}
					_ = MayServe(MayServeConfig{
						DB:         db,
						Kind:       kind,
						ShapeMocks: set,
						ShapeKey:   shapeKeyFn,
						Extract:    extract,
					}, cand, []ClearIDEntry{{Field: "key", Value: "shared-key"}, {Field: "val", Value: "cust-C"}})
				}
			}(g)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for iter := 0; iter < 20; iter++ {
				if iter%2 == 0 {
					db.restage(nil, nil, stage1, true, time.Time{}, sched)
				} else {
					db.restage(nil, nil, stage2, true, time.Time{}, sched)
				}
			}
		}()
		wg.Wait()
	})
}

type noKeepRAMOnlyEmptyRangerStore struct {
	*ramOnlyEmptyRangerStore
}

func (s *noKeepRAMOnlyEmptyRangerStore) Keep(slot any, build func() any) (any, bool) {
	if _, isOpenOwn := slot.(openOwnShapesCacheSlot); isOpenOwn {
		return nil, false
	}
	return s.ramOnlyEmptyRangerStore.Keep(slot, build)
}

// TestInMemShapesCache_RandomParity_NoDiskSource_MiddleDiff verifies exact
// parity (recording name, refusal, and used marks) between cached and uncached
// ensureInMemShapes on a RAM-only store WITHOUT a disk source (RangeRecordedSet
// returns whole=false, err=nil) with ShapeMocks set, including equal-length
// pools in the same generation that differ only at a non-first/mid/last index.
func TestInMemShapesCache_RandomParity_NoDiskSource_MiddleDiff(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	kind := models.Kind("Memcached")
	shapeKeyFn := func(m *models.Mock) string {
		if m == nil {
			return ""
		}
		return "set:" + m.Spec.Metadata["key"]
	}
	extract := func(m *models.Mock) []ClearIDEntry {
		if m == nil {
			return nil
		}
		return []ClearIDEntry{
			{Field: "key", Value: m.Spec.Metadata["key"]},
			{Field: "val", Value: m.Spec.Metadata["val"]},
		}
	}
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
		{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
	})

	// Explicit B1 regression: two equal-length pools [s1,s2,s3,own1,p1] vs
	// [s1,s2,s3,own2,p1] at the SAME gen differing ONLY at index 3 (neither
	// first=0, mid=2, nor last=4). Pool 1 repeats cust-A across 2 pauses
	// (stranger MUST be refused); Pool 2 has all-distinct values across pauses
	// (stranger MUST be served).
	t.Run("equal_length_pools_differing_in_middle_index", func(t *testing.T) {
		s1 := makeMemcachedLikeWriteMock("mc-s1", "k1", "cust-A", t0.Add(2*time.Minute))
		s2 := makeMemcachedLikeWriteMock("mc-s2", "k1", "cust-B", t0.Add(2*time.Minute+time.Second))
		s3 := makeMemcachedLikeWriteMock("mc-s3", "k1", "cust-D", t0.Add(2*time.Minute+2*time.Second))
		own1 := makeMemcachedLikeWriteMock("mc-own1", "k1", "cust-A", t0.Add(7*time.Minute)) // repeats cust-A in pause 2!
		own2 := makeMemcachedLikeWriteMock("mc-own2", "k1", "cust-E", t0.Add(7*time.Minute)) // distinct in pause 2!
		p1 := makeMemcachedLikeWriteMock("mc-p1", "k1", "cust-F", t0.Add(7*time.Minute+time.Second))

		pool1 := []*models.Mock{s1, s2, s3, own1, p1}
		pool2 := []*models.Mock{s1, s2, s3, own2, p1}
		live := []ClearIDEntry{{Field: "key", Value: "k1"}, {Field: "val", Value: "cust-stranger"}}

		cachedDB := newRAMOnlyEmptyRangerStore(1, true, time.Time{})
		cachedDB.restage(nil, nil, pool1, true, time.Time{}, sched)
		uncachedDB := &noKeepRAMOnlyEmptyRangerStore{ramOnlyEmptyRangerStore: newRAMOnlyEmptyRangerStore(1, true, time.Time{})}
		uncachedDB.restage(nil, nil, pool1, true, time.Time{}, sched)

		got1C := MayServe(MayServeConfig{DB: cachedDB, Kind: kind, ShapeMocks: pool1, ShapeKey: shapeKeyFn, Extract: extract}, s1, live)
		got1U := MayServe(MayServeConfig{DB: uncachedDB, Kind: kind, ShapeMocks: pool1, ShapeKey: shapeKeyFn, Extract: extract}, s1, live)
		if got1C || got1U {
			t.Fatalf("pool1 (repeating cust-A across 2 pauses): cached=%v uncached=%v; want both false", got1C, got1U)
		}

		// Same gen, equal length, same first/mid/last, differing ONLY at index 3 (own2 vs own1).
		got2C := MayServe(MayServeConfig{DB: cachedDB, Kind: kind, ShapeMocks: pool2, ShapeKey: shapeKeyFn, Extract: extract}, s1, live)
		got2U := MayServe(MayServeConfig{DB: uncachedDB, Kind: kind, ShapeMocks: pool2, ShapeKey: shapeKeyFn, Extract: extract}, s1, live)
		if !got2U {
			t.Fatalf("pool2 uncached expected true (no cross-pause repeat); got false")
		}
		if got2C != got2U {
			t.Fatalf("pool2 middle-diff cache collision! cached=%v != uncached=%v", got2C, got2U)
		}
	})

	t.Run("random_no_disk_source_cached_vs_uncached_parity", func(t *testing.T) {
		rng := rand.New(rand.NewSource(20261230))
		vals := []string{"cust-alpha", "cust-beta", "cust-gamma", "cust-delta", "cust-eps", "cust-zeta"}

		for round := 0; round < 24; round++ {
			cachedDB := newRAMOnlyEmptyRangerStore(uint64(round+1), true, time.Time{})
			uncachedDB := &noKeepRAMOnlyEmptyRangerStore{ramOnlyEmptyRangerStore: newRAMOnlyEmptyRangerStore(uint64(round+1), true, time.Time{})}

			// Build 2 equal-length pools (len 5..9) sharing first/mid/last and
			// differing at a random non-endpoint middle index.
			poolLen := 5 + rng.Intn(5)
			base := make([]*models.Mock, poolLen)
			for i := 0; i < poolLen; i++ {
				ts := t0.Add(2*time.Minute + time.Duration(i)*time.Second)
				if rng.Intn(2) == 1 {
					ts = t0.Add(7*time.Minute + time.Duration(i)*time.Second)
				}
				base[i] = makeMemcachedLikeWriteMock(
					fmt.Sprintf("r%d-m%d", round, i),
					"k-shared",
					vals[rng.Intn(len(vals))],
					ts,
				)
			}
			alt := make([]*models.Mock, poolLen)
			copy(alt, base)
			diffIdx := 1
			if diffIdx == poolLen/2 {
				diffIdx = poolLen - 2
			}
			alt[diffIdx] = makeMemcachedLikeWriteMock(
				fmt.Sprintf("r%d-alt-%d", round, diffIdx),
				"k-shared",
				vals[rng.Intn(len(vals))],
				t0.Add(7*time.Minute+30*time.Second),
			)

			cachedDB.restage(nil, nil, base, true, time.Time{}, sched)
			uncachedDB.restage(nil, nil, base, true, time.Time{}, sched)

			usedC := make(map[string]bool)
			usedU := make(map[string]bool)
			pools := [][]*models.Mock{base, alt}
			for step := 0; step < 10; step++ {
				pool := pools[rng.Intn(len(pools))]
				liveVal := "cust-stranger-new"
				if rng.Intn(3) == 0 {
					liveVal = vals[rng.Intn(len(vals))]
				}
				live := []ClearIDEntry{{Field: "key", Value: "k-shared"}, {Field: "val", Value: liveVal}}

				unusedC := make([]*models.Mock, 0, len(pool))
				for _, m := range pool {
					if !usedC[m.Name] {
						unusedC = append(unusedC, m)
					}
				}
				unusedU := make([]*models.Mock, 0, len(pool))
				for _, m := range pool {
					if !usedU[m.Name] {
						unusedU = append(unusedU, m)
					}
				}

				gotC, okC := SelectByLearnedMarkPrecedenceWithRule5(cachedDB, live, unusedC, pool, nil, extract, nil, nil, nil)
				gotU, okU := SelectByLearnedMarkPrecedenceWithRule5(uncachedDB, live, unusedU, pool, nil, extract, nil, nil, nil)
				nameC, nameU := "", ""
				if gotC != nil {
					nameC = gotC.Name
				}
				if gotU != nil {
					nameU = gotU.Name
				}
				if okC != okU || nameC != nameU {
					t.Fatalf("round %d step %d Select parity mismatch: cached=(%q,%v) uncached=(%q,%v)", round, step, nameC, okC, nameU, okU)
				}
				if okC && gotC != nil {
					usedC[gotC.Name] = true
				}
				if okU && gotU != nil {
					usedU[gotU.Name] = true
				}

				cand := pool[rng.Intn(len(pool))]
				msC := MayServe(MayServeConfig{DB: cachedDB, Kind: kind, ShapeMocks: pool, ShapeKey: shapeKeyFn, Extract: extract}, cand, live)
				msU := MayServe(MayServeConfig{DB: uncachedDB, Kind: kind, ShapeMocks: pool, ShapeKey: shapeKeyFn, Extract: extract}, cand, live)
				if msC != msU {
					t.Fatalf("round %d step %d MayServe parity mismatch on %s: cached=%v uncached=%v", round, step, cand.Name, msC, msU)
				}
			}
			if len(usedC) != len(usedU) {
				t.Fatalf("round %d used-mark count mismatch: cached=%d uncached=%d", round, len(usedC), len(usedU))
			}
			for k := range usedC {
				if !usedU[k] {
					t.Fatalf("round %d used-mark mismatch: %s in cached only", round, k)
				}
			}
		}
	})
}

// stagingGenOnlyEmptyRangerStore models SetMocksWithWindow without
// SetRecordedAll: RecordedSetGen() == 0, StagingEpoch() == 0, while
// StagingGenerations (StagingGeneration / StagingGenerationByKind) reports a
// non-zero generation.
type stagingGenOnlyEmptyRangerStore struct {
	*ramOnlyEmptyRangerStore
	sMu        sync.RWMutex
	stageAll   uint64
	stageKind  map[models.Kind]uint64
	rangeCalls atomic.Int64
}

func newStagingGenOnlyEmptyRangerStore(stageAll, stageKind uint64, kind models.Kind, outside bool, openStart time.Time) *stagingGenOnlyEmptyRangerStore {
	base := newRAMOnlyEmptyRangerStore(0, outside, openStart)
	sk := make(map[models.Kind]uint64)
	if kind != "" && stageKind != 0 {
		sk[kind] = stageKind
	}
	return &stagingGenOnlyEmptyRangerStore{
		ramOnlyEmptyRangerStore: base,
		stageAll:                stageAll,
		stageKind:               sk,
	}
}

func (s *stagingGenOnlyEmptyRangerStore) RecordedSetGen() uint64 { return 0 }

func (s *stagingGenOnlyEmptyRangerStore) StagingGeneration() uint64 {
	s.sMu.RLock()
	defer s.sMu.RUnlock()
	return s.stageAll
}

func (s *stagingGenOnlyEmptyRangerStore) StagingGenerationByKind(kind models.Kind) uint64 {
	s.sMu.RLock()
	defer s.sMu.RUnlock()
	return s.stageKind[kind]
}

func (s *stagingGenOnlyEmptyRangerStore) MockSpent(string) bool { return false }

func (s *stagingGenOnlyEmptyRangerStore) RangeRecordedSet(kind models.Kind, fn func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	s.rangeCalls.Add(1)
	return s.ramOnlyEmptyRangerStore.RangeRecordedSet(kind, fn)
}

func (s *stagingGenOnlyEmptyRangerStore) setStagingGens(stageAll uint64, kind models.Kind, stageKind uint64) {
	s.sMu.Lock()
	s.stageAll = stageAll
	if kind != "" {
		s.stageKind[kind] = stageKind
	}
	s.sMu.Unlock()
}

func (s *stagingGenOnlyEmptyRangerStore) stageWithoutRestageHook(newOwned, newOther, newOutside []*models.Mock, outside bool, openStart time.Time, sched *models.WindowSchedule) {
	s.mu.Lock()
	s.outside = outside
	s.openStart = openStart
	s.sched = sched
	s.owned = append([]*models.Mock(nil), newOwned...)
	s.ownedSet = make(map[*models.Mock]bool, len(newOwned))
	for _, m := range newOwned {
		s.ownedSet[m] = true
	}
	s.otherMapped = make(map[string]bool, len(newOther))
	for _, m := range newOther {
		s.otherMapped[m.Name] = true
	}
	s.outsideSet = make(map[*models.Mock]bool, len(newOutside))
	for _, m := range newOutside {
		s.outsideSet[m] = true
	}
	s.mu.Unlock()
}

var _ StagingGenerations = (*stagingGenOnlyEmptyRangerStore)(nil)

// TestMayServe_InMemShapeFallback_StagingGenFallbackWhenSetGenZero_200Vs2000
// verifies that when SetMocksWithWindow runs without SetRecordedAll
// (RecordedSetGen()==0, StagingEpoch()==0), ensureOpenOwnShapes and
// ensureInMemShapes fall back to StagingGenerationOf(db, kind) / ("") with
// KeptGeneration guards so reads/call stay O(1) from N=200 to N=2000, while
// whole-shape summary still treats RecordedSetGen()==0 as noSource=true.
func TestMayServe_InMemShapeFallback_StagingGenFallbackWhenSetGenZero_200Vs2000(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	openStart := t0.Add(10 * time.Minute)
	kind := models.Kind("Memcached")
	shapeKeyFn := func(m *models.Mock) string {
		if m == nil {
			return ""
		}
		return "set:" + m.Spec.Metadata["key"]
	}

	t.Run("open_test_setgen_zero_uses_staging_kind_gen_200_vs_2000", func(t *testing.T) {
		measure := func(n int) float64 {
			db := newStagingGenOnlyEmptyRangerStore(1, 1, kind, false, openStart)
			mocks := make([]*models.Mock, n)
			for i := 0; i < n; i++ {
				mocks[i] = makeMemcachedLikeWriteMock(
					fmt.Sprintf("mc-sg-open-%d", i),
					"shared-key",
					fmt.Sprintf("distinct-val-%05d", i),
					openStart.Add(time.Duration(i+1)*time.Millisecond),
				)
			}
			db.stageWithoutRestageHook(mocks, nil, nil, false, openStart, nil)

			var extractCalls atomic.Int64
			extract := func(m *models.Mock) []ClearIDEntry {
				extractCalls.Add(1)
				if m == nil {
					return nil
				}
				return []ClearIDEntry{
					{Field: "key", Value: m.Spec.Metadata["key"]},
					{Field: "val", Value: m.Spec.Metadata["val"]},
				}
			}

			for i := 0; i < n; i++ {
				ok := MayServe(MayServeConfig{
					DB:         db,
					Kind:       kind,
					ShapeMocks: mocks,
					ShapeKey:   shapeKeyFn,
					Extract:    extract,
				}, mocks[i], []ClearIDEntry{
					{Field: "key", Value: "shared-key"},
					{Field: "val", Value: fmt.Sprintf("live-fresh-%05d", i)},
				})
				if !ok {
					t.Fatalf("N=%d call %d: MayServe returned false; want true", n, i)
				}
			}
			if got := db.rangeCalls.Load(); got != 0 {
				t.Fatalf("N=%d: RangeRecordedSet called %d times when RecordedSetGen==0; want 0 (noSource)", n, got)
			}
			return float64(extractCalls.Load()) / float64(n)
		}

		reads200 := measure(200)
		reads2000 := measure(2000)
		t.Logf("setgen=0 staging_kind_gen open_test: reads/call N=200 -> %.2f, N=2000 -> %.2f", reads200, reads2000)
		if reads200 > 6.0 || reads2000 > 6.0 {
			t.Fatalf("reads/call not O(1): N=200=%.2f N=2000=%.2f (want <= 6.0)", reads200, reads2000)
		}
		if reads2000 > reads200*1.5 {
			t.Fatalf("reads/call grew super-constantly: N=200=%.2f -> N=2000=%.2f", reads200, reads2000)
		}
	})

	t.Run("pause_repeating_setgen_zero_uses_staging_all_gen_fallback_200_vs_2000", func(t *testing.T) {
		sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
			{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
		})
		measure := func(n int) float64 {
			// StagingGenerationByKind(kind)==0, StagingGeneration()==3 -> falls back to all-kind gen.
			db := newStagingGenOnlyEmptyRangerStore(3, 0, kind, true, time.Time{})
			mocks := make([]*models.Mock, n)
			for i := 0; i < n; i++ {
				ts := t0.Add(2*time.Minute + time.Duration(i)*time.Microsecond)
				if i%2 == 1 {
					ts = t0.Add(7*time.Minute + time.Duration(i)*time.Microsecond)
				}
				val := fmt.Sprintf("cust-pause-%05d", i)
				if i < 2 {
					val = "cust-shared-pause"
				}
				mocks[i] = makeMemcachedLikeWriteMock(fmt.Sprintf("mc-sg-pause-%d", i), "shared-key", val, ts)
			}
			db.stageWithoutRestageHook(nil, nil, mocks, true, time.Time{}, sched)

			var extractCalls atomic.Int64
			extract := func(m *models.Mock) []ClearIDEntry {
				extractCalls.Add(1)
				if m == nil {
					return nil
				}
				return []ClearIDEntry{
					{Field: "key", Value: m.Spec.Metadata["key"]},
					{Field: "val", Value: m.Spec.Metadata["val"]},
				}
			}

			for i := 0; i < n; i++ {
				ok := MayServe(MayServeConfig{
					DB:         db,
					Kind:       kind,
					ShapeMocks: mocks,
					ShapeKey:   shapeKeyFn,
					Extract:    extract,
				}, mocks[i], []ClearIDEntry{
					{Field: "key", Value: "shared-key"},
					{Field: "val", Value: "cust-stranger-pause"},
				})
				if ok {
					t.Fatalf("N=%d call %d: MayServe returned true for stranger in multi-pause repeating set; want false", n, i)
				}
			}
			if got := db.rangeCalls.Load(); got != 0 {
				t.Fatalf("N=%d: RangeRecordedSet called %d times when RecordedSetGen==0; want 0", n, got)
			}
			return float64(extractCalls.Load()) / float64(n)
		}

		reads200 := measure(200)
		reads2000 := measure(2000)
		t.Logf("setgen=0 staging_all_gen pause_repeating: reads/call N=200 -> %.2f, N=2000 -> %.2f", reads200, reads2000)
		if reads200 > 6.0 || reads2000 > 6.0 {
			t.Fatalf("reads/call not O(1): N=200=%.2f N=2000=%.2f (want <= 6.0)", reads200, reads2000)
		}
		if reads2000 > reads200*1.5 {
			t.Fatalf("reads/call grew super-constantly: N=200=%.2f -> N=2000=%.2f", reads200, reads2000)
		}
	})

	t.Run("staging_gen_bump_and_source_switch_invalidate_without_restage_hook", func(t *testing.T) {
		sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
			{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
		})
		db := newStagingGenOnlyEmptyRangerStore(1, 0, kind, true, time.Time{})
		m1 := makeMemcachedLikeWriteMock("mc-inv-1", "k1", "cust-A", t0.Add(2*time.Minute))
		m2 := makeMemcachedLikeWriteMock("mc-inv-2", "k1", "cust-A", t0.Add(7*time.Minute))
		m3 := makeMemcachedLikeWriteMock("mc-inv-3", "k1", "cust-B", t0.Add(7*time.Minute+time.Second))
		pool := []*models.Mock{m1, m2, m3}
		db.stageWithoutRestageHook(nil, nil, pool, true, time.Time{}, sched)

		extract := func(m *models.Mock) []ClearIDEntry {
			if m == nil {
				return nil
			}
			return []ClearIDEntry{{Field: "key", Value: m.Spec.Metadata["key"]}, {Field: "val", Value: m.Spec.Metadata["val"]}}
		}
		live := []ClearIDEntry{{Field: "key", Value: "k1"}, {Field: "val", Value: "cust-C"}}

		// Stage 1 (genSource=all, gen=1): repeating cust-A across 2 pauses -> refuses stranger C.
		if MayServe(MayServeConfig{DB: db, Kind: kind, ShapeMocks: pool, ShapeKey: shapeKeyFn, Extract: extract}, m1, live) {
			t.Fatalf("stage 1: expected stranger C refused")
		}

		// Mutate m2 in place (same pointer slice, same probeMock m1!) so no repeat across pauses,
		// and switch from (all=1, kind=0) to (all=2, kind=1) WITHOUT firing WhenRestaged.
		// Because genSource changes (all -> kind), even numeric gen=1 MUST miss cache!
		m2.Spec.Metadata["val"] = "cust-D"
		db.setStagingGens(2, kind, 1)
		if !MayServe(MayServeConfig{DB: db, Kind: kind, ShapeMocks: pool, ShapeKey: shapeKeyFn, Extract: extract}, m1, live) {
			t.Fatalf("stage 2 (source switch all:1 -> kind:1): expected stranger C served; stale cache collision?")
		}

		// Now mutate m2 back to repeating cust-A and bump kind gen 1 -> 2 without firing WhenRestaged.
		m2.Spec.Metadata["val"] = "cust-A"
		db.setStagingGens(3, kind, 2)
		if MayServe(MayServeConfig{DB: db, Kind: kind, ShapeMocks: pool, ShapeKey: shapeKeyFn, Extract: extract}, m1, live) {
			t.Fatalf("stage 3 (kind gen 1 -> 2): expected stranger C refused; stale cache?")
		}
	})

	t.Run("elsewhere_and_restaged_generation_never_cached", func(t *testing.T) {
		sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
			{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
		})
		for _, nonKept := range []uint64{ElsewhereGeneration, ElsewhereGeneration + 7, RestagedGeneration} {
			db := newStagingGenOnlyEmptyRangerStore(nonKept, nonKept, kind, true, time.Time{})
			m1 := makeMemcachedLikeWriteMock("mc-nk-1", "k1", "cust-A", t0.Add(2*time.Minute))
			m2 := makeMemcachedLikeWriteMock("mc-nk-2", "k1", "cust-A", t0.Add(7*time.Minute))
			m3 := makeMemcachedLikeWriteMock("mc-nk-3", "k1", "cust-B", t0.Add(7*time.Minute+time.Second))
			pool := []*models.Mock{m1, m2, m3}
			db.stageWithoutRestageHook(nil, nil, pool, true, time.Time{}, sched)

			var extractCalls atomic.Int64
			extract := func(m *models.Mock) []ClearIDEntry {
				extractCalls.Add(1)
				if m == nil {
					return nil
				}
				return []ClearIDEntry{{Field: "key", Value: m.Spec.Metadata["key"]}, {Field: "val", Value: m.Spec.Metadata["val"]}}
			}
			live := []ClearIDEntry{{Field: "key", Value: "k1"}, {Field: "val", Value: "cust-C"}}

			if MayServe(MayServeConfig{DB: db, Kind: kind, ShapeMocks: pool, ShapeKey: shapeKeyFn, Extract: extract}, m1, live) {
				t.Fatalf("nonKept=%d call 1: expected stranger C refused", nonKept)
			}
			// Mutate m2 in place with SAME nonKept generation and SAME slice pointers:
			// must NOT hit cache because KeptGeneration(nonKept) == false!
			m2.Spec.Metadata["val"] = "cust-D"
			if !MayServe(MayServeConfig{DB: db, Kind: kind, ShapeMocks: pool, ShapeKey: shapeKeyFn, Extract: extract}, m1, live) {
				t.Fatalf("nonKept=%d call 2: expected stranger C served (must never cache non-kept generation)", nonKept)
			}
			if extractCalls.Load() < 6 {
				t.Fatalf("nonKept=%d: expected full re-extract on both calls, got %d", nonKept, extractCalls.Load())
			}
		}
	})
}
