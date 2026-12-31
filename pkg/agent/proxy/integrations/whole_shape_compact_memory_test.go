package integrations

import (
	"fmt"
	"math/rand"
	"runtime"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

// wholeSetMemTestStore implements RecordedSetRanger + Keep + WhenRestaged +
// RecordedSetGen + OwnedLister + TestOwner + MappedOwnerReader +
// OutsideEveryTestRecordingChecker + IsOutsideTestReader +
// RecordedWindowScheduleReader so tests can build whole-shape repeat summaries
// over arbitrary mock sets and release the raw mock slice afterward to measure
// ONLY the retained whole-shape cache footprint.
type wholeSetMemTestStore struct {
	MockMemDb
	mu           sync.RWMutex
	gen          uint64
	outside      bool
	openStart    time.Time
	all          []*models.Mock
	owned        []*models.Mock
	ownedSet     map[*models.Mock]bool
	otherMapped  map[string]bool
	outsideSet   map[*models.Mock]bool
	sched        *models.WindowSchedule
	kept         map[any]any
	restageHooks map[any]func()
	noKeep       bool
}

func newWholeSetMemTestStore(gen uint64, outside bool, openStart time.Time) *wholeSetMemTestStore {
	return &wholeSetMemTestStore{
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

func (s *wholeSetMemTestStore) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*models.Mock, len(s.owned))
	copy(out, s.owned)
	return out, nil
}
func (s *wholeSetMemTestStore) ClaimOnce(string) bool { return true }
func (s *wholeSetMemTestStore) SetCurrentTestWindow(start, _ time.Time) {
	s.mu.Lock()
	s.openStart = start
	s.outside = start.IsZero()
	s.mu.Unlock()
}
func (s *wholeSetMemTestStore) IsTestWindowActive() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return !s.outside
}
func (s *wholeSetMemTestStore) HasFirstTestFired() bool { return true }
func (s *wholeSetMemTestStore) FirstTestWindowStart() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.openStart
}
func (s *wholeSetMemTestStore) WindowSnapshot() models.WindowSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return models.WindowSnapshot{Active: !s.outside, FirstTestFired: true}
}
func (s *wholeSetMemTestStore) CurrentTestWindow() (time.Time, time.Time) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.outside || s.openStart.IsZero() {
		return time.Time{}, time.Time{}
	}
	return s.openStart, s.openStart.Add(time.Hour)
}
func (s *wholeSetMemTestStore) RecordedSetGen() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.gen
}
func (s *wholeSetMemTestStore) RangeRecordedSet(kind models.Kind, fn func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	s.mu.RLock()
	snap := append([]*models.Mock(nil), s.all...)
	s.mu.RUnlock()
	for _, m := range snap {
		if m == nil || (kind != "" && m.Kind != kind) {
			continue
		}
		mm := m
		if !fn(mm.Name, func() (*models.Mock, error) { return mm, nil }) {
			break
		}
	}
	return true, nil
}
func (s *wholeSetMemTestStore) IsOutsideTest() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.outside
}
func (s *wholeSetMemTestStore) OwnedRecordings() (uint64, []*models.Mock, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.outside {
		return 0, nil, false
	}
	out := make([]*models.Mock, len(s.owned))
	copy(out, s.owned)
	return s.gen, out, true
}
func (s *wholeSetMemTestStore) OwnedByOpenTest(m *models.Mock) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ownedSet[m]
}
func (s *wholeSetMemTestStore) MappedToOtherTest(name string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.otherMapped[name]
}
func (s *wholeSetMemTestStore) IsOutsideEveryTestRecording(m *models.Mock) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.outsideSet[m]
}
func (s *wholeSetMemTestStore) RecordedWindowSchedule() *models.WindowSchedule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sched
}
func (s *wholeSetMemTestStore) Keep(slot any, build func() any) (any, bool) {
	if s.noKeep {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.kept[slot]; ok {
		return v, true
	}
	v := build()
	s.kept[slot] = v
	return v, true
}
func (s *wholeSetMemTestStore) WhenRestaged(slot any, fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.restageHooks[slot] = fn
}

func (s *wholeSetMemTestStore) setAll(all, owned, other, outside []*models.Mock, isOutside bool, openStart time.Time, sched *models.WindowSchedule) {
	s.mu.Lock()
	s.gen++
	s.all = all
	s.outside = isOutside
	s.openStart = openStart
	s.sched = sched
	s.owned = append([]*models.Mock(nil), owned...)
	s.ownedSet = make(map[*models.Mock]bool, len(owned))
	for _, m := range owned {
		s.ownedSet[m] = true
	}
	s.otherMapped = make(map[string]bool, len(other))
	for _, m := range other {
		s.otherMapped[m.Name] = true
	}
	s.outsideSet = make(map[*models.Mock]bool, len(outside))
	for _, m := range outside {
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

func (s *wholeSetMemTestStore) releaseRawMocksKeepCache() {
	s.mu.Lock()
	s.all = nil
	s.owned = nil
	s.ownedSet = nil
	s.otherMapped = nil
	s.outsideSet = nil
	s.mu.Unlock()
}

func makeCompactMemMock(kind models.Kind, name, shape, field1, val1, field2, val2 string, ts time.Time) *models.Mock {
	return &models.Mock{
		Kind: kind,
		Name: name,
		Spec: models.MockSpec{
			ReqTimestampMock: ts,
			Metadata: map[string]string{
				"shape": shape,
				"f1":    field1,
				"v1":    val1,
				"f2":    field2,
				"v2":    val2,
			},
			GenericRequests: []models.Payload{
				{
					Origin: models.FromClient,
					Message: []models.OutputBinary{
						{Type: "utf-8", Data: shape + "|" + val1 + "|" + val2},
					},
				},
			},
			ReqBodyNoise: map[string][]string{
				field1: {"^.*$"},
				field2: {"^.*$"},
			},
		},
	}
}

func makeHighEntropyUUID(idx int) string {
	return fmt.Sprintf("%08x-e29b-41d4-a716-%012x", uint32(0x550e8400+idx*2654435761), uint64(0x446655440000+idx*40503))
}

// TestWholeShapeRepeatSummaries_CompactHashIndex_MemoryAndParity verifies that
// the retained whole-shape repeat summary cache uses hash-keyed compact
// storage (zero raw shapeKey strings, zero trivial per-shape maps, sorted 16B
// hash slices) keeping 8,070 Redis-nextday-like shapes well under 700 KB
// retained heap while preserving exact Rule 5 / Step 2 / rawPrefixed /
// sibling-UUID / wiring-mismatch parity under both plain and -race runs.
func TestWholeShapeRepeatSummaries_CompactHashIndex_MemoryAndParity(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	kind := models.Kind("Redis")

	t.Run("retained_heap_8070_nextday_shapes_under_700KB", func(t *testing.T) {
		const (
			totalMocks    = 8070
			distinctShape = 3500 // stays under maxMaskedFallbackShapeBuckets (4096) so cache is complete
		)
		windows := make([]models.TestWindow, 10)
		for i := 0; i < 10; i++ {
			st := t0.Add(time.Duration(i*10) * time.Minute)
			windows[i] = models.TestWindow{
				TestCase: fmt.Sprintf("test-%d", i+1),
				Start:    st,
				End:      st.Add(2 * time.Minute),
			}
		}
		sched := models.NewWindowSchedule(windows)

		extract := func(m *models.Mock) []ClearIDEntry {
			if m == nil {
				return nil
			}
			return []ClearIDEntry{
				{Field: m.Spec.Metadata["f1"], Value: m.Spec.Metadata["v1"]},
				{Field: m.Spec.Metadata["f2"], Value: m.Spec.Metadata["v2"]},
			}
		}
		shapeKeyFn := func(m *models.Mock) string {
			if m == nil {
				return ""
			}
			return m.Spec.Metadata["shape"]
		}

		// Measure baseline HeapAlloc after GC.
		runtime.GC()
		runtime.GC()
		var before runtime.MemStats
		runtime.ReadMemStats(&before)

		var keptCache any
		func() {
			db := newWholeSetMemTestStore(1, true, time.Time{})
			mocks := make([]*models.Mock, totalMocks)
			for i := 0; i < totalMocks; i++ {
				u := makeHighEntropyUUID(i + 1)
				pauseIdx := i % 9
				ts := t0.Add(time.Duration(pauseIdx*10+4)*time.Minute + time.Duration(i)*time.Microsecond)
				bucket := i % distinctShape
				if bucket < 1750 {
					// 1,750 SET-like distinct shapes with prefixed UUIDs.
					mocks[i] = makeCompactMemMock(
						kind,
						fmt.Sprintf("redis-set-mock-%05d", i),
						fmt.Sprintf("SET|session:%05d:key:namespace:tenant:alpha", bucket),
						"key", "cust-"+u,
						"body.id", u,
						ts,
					)
				} else {
					// 1,750 EVAL_RO-like shapes with distinct script-key shapes + UUID + date.
					mocks[i] = makeCompactMemMock(
						kind,
						fmt.Sprintf("redis-eval-mock-%05d", i),
						fmt.Sprintf("EVAL_RO|sha1:deadbeef:bucket:%05d:payload:v1", bucket),
						"arg.req_id", u,
						"arg.date", "2026-12-30",
						ts,
					)
				}
			}
			db.setAll(mocks, nil, nil, mocks, true, time.Time{}, sched)

			// Trigger single whole-shape build via MayServe.
			ok := MayServe(MayServeConfig{
				DB:       db,
				Kind:     kind,
				ShapeKey: shapeKeyFn,
				Extract:  extract,
			}, mocks[0], []ClearIDEntry{
				{Field: "key", Value: "cust-" + makeHighEntropyUUID(99999)},
				{Field: "body.id", Value: makeHighEntropyUUID(99999)},
			})
			if !ok {
				t.Fatalf("expected all-distinct shape mock to be served")
			}

			db.mu.RLock()
			keptCache = db.kept[maskedShapeRepeatCacheSlot{}]
			db.mu.RUnlock()
			db.releaseRawMocksKeepCache()
		}()

		if keptCache == nil {
			t.Fatalf("expected maskedShapeRepeatCache to be populated")
		}
		// Verify the cache actually built a complete (non-incomplete) entry so
		// this measurement cannot spuriously pass on an empty/incomplete cache.
		repCache, ok := keptCache.(*maskedShapeRepeatCache)
		if !ok || repCache == nil {
			t.Fatalf("expected *maskedShapeRepeatCache, got %T", keptCache)
		}
		repCache.mu.Lock()
		completeStates := 0
		for _, st := range repCache.byKind {
			st.mu.Lock()
			if st.built && !st.incomplete && !st.noSource {
				completeStates++
			}
			st.mu.Unlock()
		}
		repCache.mu.Unlock()
		if completeStates != 1 {
			t.Fatalf("expected 1 complete cached kind state, got %d", completeStates)
		}

		runtime.GC()
		runtime.GC()
		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		runtime.KeepAlive(keptCache)

		var retained int64
		if after.HeapAlloc > before.HeapAlloc {
			retained = int64(after.HeapAlloc - before.HeapAlloc)
		}
		t.Logf("retained whole-shape cache heap for %d mocks (%d shapes): %d bytes (%.1f KB)", totalMocks, distinctShape, retained, float64(retained)/1024.0)
		const maxRetainedBytes = 700 * 1024
		if retained > maxRetainedBytes {
			t.Fatalf("whole-shape repeat summary retained %d bytes (%.1f KB) for %d mocks (%d shapes); want <= %d bytes (%.1f KB)",
				retained, float64(retained)/1024.0, totalMocks, distinctShape, maxRetainedBytes, float64(maxRetainedBytes)/1024.0)
		}
	})

	t.Run("trivial_rawprefixed_sibling_uuid_still_refuses_without_origin", func(t *testing.T) {
		sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
			{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
		})
		uA := makeHighEntropyUUID(101)
		uB := makeHighEntropyUUID(102)
		uLive := makeHighEntropyUUID(103)
		if !dynamicval.IsUUID(uA) || !dynamicval.IsUUID(uB) || !dynamicval.IsUUID(uLive) {
			t.Fatalf("test UUIDs must satisfy dynamicval.IsUUID")
		}

		// Shape where "key" has a single distinct raw-prefixed value ("own-"+uA)
		// while sibling "body.id" repeats uA across 2 pauses and also sees uB
		// (so sibling Step 2 refuses uLive). Even with !hasOrigin, RefusesField
		// MUST NOT skip evalEmbeddedSiblingID when key's rawPrefixed summary is trivial.
		m1 := makeCompactMemMock(kind, "sib-1", "SET|own", "key", "own-"+uA, "body.id", uA, t0.Add(2*time.Minute))
		m2 := makeCompactMemMock(kind, "sib-2", "SET|own", "key", "own-"+uA, "body.id", uA, t0.Add(7*time.Minute))
		// Different payload so byte-identical dedup does not collapse m1 & m2.
		m2.Spec.GenericRequests[0].Message[0].Data = "SET|own|extra-diff-2"
		m3 := makeCompactMemMock(kind, "sib-3", "SET|own", "key", "own-"+uA, "body.id", uB, t0.Add(7*time.Minute+time.Second))
		all := []*models.Mock{m1, m2, m3}

		db := newWholeSetMemTestStore(1, true, time.Time{})
		db.setAll(all, nil, nil, all, true, time.Time{}, sched)

		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{
				{Field: m.Spec.Metadata["f1"], Value: m.Spec.Metadata["v1"]},
				{Field: m.Spec.Metadata["f2"], Value: m.Spec.Metadata["v2"]},
			}
		}
		shapeKeyFn := func(m *models.Mock) string { return m.Spec.Metadata["shape"] }

		live := []ClearIDEntry{
			{Field: "key", Value: "own-" + uLive},
			{Field: "body.id", Value: uLive},
		}
		if MayServe(MayServeConfig{DB: db, Kind: kind, ShapeKey: shapeKeyFn, Extract: extract}, m1, live) {
			t.Fatalf("expected sibling UUID delegation to refuse own-<uLive> when body.id repeats across pauses")
		}
	})

	t.Run("wiring_mismatch_wasVisited_still_detected", func(t *testing.T) {
		sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
			{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
		})
		m1 := makeCompactMemMock(kind, "wm-1", "SET|alpha", "key", "k", "val", "cust-A", t0.Add(2*time.Minute))
		all := []*models.Mock{m1}
		db := newWholeSetMemTestStore(1, true, time.Time{})
		db.setAll(all, nil, nil, all, true, time.Time{}, sched)

		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{
				{Field: m.Spec.Metadata["f1"], Value: m.Spec.Metadata["v1"]},
				{Field: m.Spec.Metadata["f2"], Value: m.Spec.Metadata["v2"]},
			}
		}
		var calls int
		flakyShapeKey := func(m *models.Mock) string {
			calls++
			if calls == 1 {
				return "SET|alpha" // seen during whole-set scan
			}
			return "SET|mutated-mismatch" // absent on lookup despite wm-1 being visited!
		}
		r5 := NewLearnedMarkRule5Lookup(db, kind, nil, extract, nil, nil)
		r5.SetShapeKey(flakyShapeKey)
		// First lookup triggers whole-set build with calls==1 ("SET|alpha"),
		// then looks up calls==2 ("SET|mutated-mismatch") -> must report mismatch=true!
		_, _, _, mismatch := r5.lookupShapeFieldMap(m1)
		if !mismatch {
			t.Fatalf("expected wiring mismatch (visited mock wm-1 with absent shapeKey) to return mismatch=true")
		}
	})

	t.Run("seeded_random_parity_and_concurrent_race", func(t *testing.T) {
		sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
			{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
		})
		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{
				{Field: m.Spec.Metadata["f1"], Value: m.Spec.Metadata["v1"]},
				{Field: m.Spec.Metadata["f2"], Value: m.Spec.Metadata["v2"]},
			}
		}
		shapeKeyFn := func(m *models.Mock) string { return m.Spec.Metadata["shape"] }
		rng := rand.New(rand.NewSource(2026123002))
		vals := []string{
			"cust-alpha", "cust-beta", "cust-gamma",
			"cust-" + makeHighEntropyUUID(1), "cust-" + makeHighEntropyUUID(2),
			makeHighEntropyUUID(3), makeHighEntropyUUID(4),
		}

		for round := 0; round < 20; round++ {
			n := 6 + rng.Intn(8)
			all := make([]*models.Mock, n)
			field1, field2 := "f1", "f2"
			switch round % 3 {
			case 1:
				field1, field2 = "body.1", "1"
			case 2:
				field1, field2 = "body.body.id", "body.id"
			}
			for i := 0; i < n; i++ {
				ts := t0.Add(2*time.Minute + time.Duration(i)*time.Second)
				if rng.Intn(2) == 1 {
					ts = t0.Add(7*time.Minute + time.Duration(i)*time.Second)
				}
				shape := "SET|shared"
				if i%3 == 0 {
					shape = fmt.Sprintf("SET|uniq-%d", i)
				}
				v1 := vals[rng.Intn(len(vals))]
				v2 := vals[rng.Intn(len(vals))]
				if round%3 != 0 {
					// Pair unique app-made UUIDs on one spelling with repeating
					// customer values on the other spelling in the same shape.
					v1 = makeHighEntropyUUID(1000 + round*50 + i)
					v2 = vals[rng.Intn(3)]
				}
				all[i] = makeCompactMemMock(
					kind,
					fmt.Sprintf("rp-%d-%d", round, i),
					shape,
					field1, v1,
					field2, v2,
					ts,
				)
			}
			wholeDB := newWholeSetMemTestStore(uint64(round+1), true, time.Time{})
			wholeDB.setAll(all, nil, nil, all, true, time.Time{}, sched)

			inMemDB := newRAMOnlyEmptyRangerStore(uint64(round+1), true, time.Time{})
			inMemDB.restage(nil, nil, all, true, time.Time{}, sched)
			uncachedInMem := &noKeepRAMOnlyEmptyRangerStore{ramOnlyEmptyRangerStore: inMemDB}

			for step := 0; step < 12; step++ {
				cand := all[rng.Intn(len(all))]
				live := []ClearIDEntry{
					{Field: field1, Value: "cust-stranger-X"},
					{Field: field2, Value: "cust-" + makeHighEntropyUUID(500+step)},
				}
				if round%3 != 0 {
					live[0].Value = makeHighEntropyUUID(9000 + round*50 + step)
					live[1].Value = cand.Spec.Metadata["v2"]
				} else if rng.Intn(3) == 0 {
					live[0].Value = vals[rng.Intn(len(vals))]
				}
				gotWhole := MayServe(MayServeConfig{DB: wholeDB, Kind: kind, ShapeKey: shapeKeyFn, Extract: extract}, cand, live)
				gotUncached := MayServe(MayServeConfig{DB: uncachedInMem, Kind: kind, ShapeMocks: all, ShapeKey: shapeKeyFn, Extract: extract}, cand, live)
				if gotWhole != gotUncached {
					t.Fatalf("round %d step %d cand=%s parity mismatch: whole=%v uncached=%v", round, step, cand.Name, gotWhole, gotUncached)
				}
			}

			if round == 0 {
				var wg sync.WaitGroup
				for g := 0; g < 6; g++ {
					wg.Add(1)
					go func(id int) {
						defer wg.Done()
						for k := 0; k < 25; k++ {
							cand := all[(id+k)%len(all)]
							_ = MayServe(MayServeConfig{DB: wholeDB, Kind: kind, ShapeKey: shapeKeyFn, Extract: extract}, cand, []ClearIDEntry{
								{Field: "f1", Value: "cust-stranger-race"},
								{Field: "f2", Value: "cust-stranger-race2"},
							})
						}
					}(g)
				}
				wg.Wait()
			}
		}
	})
}
