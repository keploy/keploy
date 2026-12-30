package integrations

import (
	"fmt"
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
