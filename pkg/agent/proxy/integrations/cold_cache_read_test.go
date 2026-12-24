package integrations

import (
	"slices"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

type stubColdCacheStore struct {
	MockMemDb
	poolCalls     int
	recordCalls   int
	lastKind      models.Kind
	lastKeys      []string
	lastCallShape string
	lastOwnerTest string
	lastMockName  string
}

var (
	_ ColdCacheReadPoolReader = (*stubColdCacheStore)(nil)
	_ ColdCacheReadRecorder   = (*stubColdCacheStore)(nil)
)

func (s *stubColdCacheStore) ColdCacheReadPool(kind models.Kind, keys []string) (ColdCacheSet, bool) {
	s.poolCalls++
	s.lastKind = kind
	s.lastKeys = append([]string(nil), keys...)
	return ColdCacheSet{Rev: 1}, true
}

func (s *stubColdCacheStore) RecordColdCacheRead(kind models.Kind, callShape, ownerTest, mockName string) bool {
	s.recordCalls++
	s.lastKind = kind
	s.lastCallShape = callShape
	s.lastOwnerTest = ownerTest
	s.lastMockName = mockName
	return true
}

func TestColdCacheReadPool_ForwardsAndGuards(t *testing.T) {
	store := &stubColdCacheStore{}

	if set, ok := ColdCacheReadPool(nil, models.HTTP, []string{"GET /items"}); ok || set.Rev != 0 {
		t.Fatalf("ColdCacheReadPool(nil) = (%+v, %v), want (zero, false)", set, ok)
	}
	if set, ok := ColdCacheReadPool(store, models.HTTP, nil); ok || set.Rev != 0 {
		t.Fatalf("ColdCacheReadPool(empty keys) = (%+v, %v), want (zero, false)", set, ok)
	}
	for _, disallowed := range []models.Kind{models.GRPC_EXPORT, models.KAFKA, models.Kind("pulsar")} {
		if set, ok := ColdCacheReadPool(store, disallowed, []string{"k"}); ok || set.Rev != 0 {
			t.Fatalf("ColdCacheReadPool(%q) = (%+v, %v), want (zero, false)", disallowed, set, ok)
		}
	}
	if store.poolCalls != 0 {
		t.Fatalf("guarded calls invoked store %d times, want 0", store.poolCalls)
	}

	set, ok := ColdCacheReadPool(store, models.HTTP, []string{"GET /items"})
	if !ok || set.Rev != 1 {
		t.Fatalf("ColdCacheReadPool = (%+v, %v), want (Rev=1, true)", set, ok)
	}
	if store.poolCalls != 1 || store.lastKind != models.HTTP || !slices.Equal(store.lastKeys, []string{"GET /items"}) {
		t.Fatalf("forwarded pool args = (calls=%d kind=%q keys=%v)", store.poolCalls, store.lastKind, store.lastKeys)
	}

	if first := RecordColdCacheRead(nil, models.HTTP, "GET /items", "test-1", "mock-1"); first {
		t.Fatalf("RecordColdCacheRead(nil) = true, want false")
	}
	if first := RecordColdCacheRead(store, models.HTTP, "", "", ""); first {
		t.Fatalf("RecordColdCacheRead(empty) = true, want false")
	}
	if first := RecordColdCacheRead(store, models.HTTP, "GET /items", "test-1", "mock-1"); !first {
		t.Fatalf("RecordColdCacheRead = false, want true")
	}
	if store.recordCalls != 1 || store.lastCallShape != "GET /items" || store.lastOwnerTest != "test-1" || store.lastMockName != "mock-1" {
		t.Fatalf("forwarded record args = (calls=%d shape=%q owner=%q mock=%q)",
			store.recordCalls, store.lastCallShape, store.lastOwnerTest, store.lastMockName)
	}
}

func TestIsColdCacheDisallowedKind(t *testing.T) {
	for _, kind := range []models.Kind{
		models.GRPC_EXPORT,
		models.KAFKA,
		models.Kind("Pulsar"),
		models.Kind("pulsar"),
		models.Kind("PULSAR"),
		models.Kind("grpc"),
		models.Kind("kafka"),
	} {
		if !IsColdCacheDisallowedKind(kind) {
			t.Fatalf("IsColdCacheDisallowedKind(%q) = false, want true", kind)
		}
	}
	for _, kind := range []models.Kind{
		models.HTTP,
		models.HTTP2,
		models.Mongo,
		models.MySQL,
		models.Postgres,
		models.PostgresV2,
		models.PostgresV3,
		models.REDIS,
		models.GENERIC,
	} {
		if IsColdCacheDisallowedKind(kind) {
			t.Fatalf("IsColdCacheDisallowedKind(%q) = true, want false", kind)
		}
	}
}

func TestFormatColdCacheReadMessage(t *testing.T) {
	if got, want := FormatColdCacheReadMessage(""), "answered from a start-up recording"; got != want {
		t.Fatalf("FormatColdCacheReadMessage(\"\") = %q, want %q", got, want)
	}
	if got, want := FormatColdCacheReadMessage(ColdCacheBetweenTests), "answered from a recording recorded between tests"; got != want {
		t.Fatalf("FormatColdCacheReadMessage(between) = %q, want %q", got, want)
	}
	if got, want := FormatColdCacheReadMessage("test-7"), "answered from the recording of test test-7"; got != want {
		t.Fatalf("FormatColdCacheReadMessage(test-7) = %q, want %q", got, want)
	}
}

func TestColdCacheSet_PickWinnerAndForEachOrdered(t *testing.T) {
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	loadCounts := map[string]int{}
	mkCand := func(idx int, name, owner string, sec int) ColdCacheCandidate {
		return ColdCacheCandidate{
			Name:       name,
			OwnerTest:  owner,
			RecordedAt: base.Add(time.Duration(sec) * time.Second),
			Key:        "GET /cfg",
			Index:      idx,
			Load: func() (*models.Mock, error) {
				loadCounts[name]++
				return &models.Mock{Name: name, Kind: models.HTTP}, nil
			},
		}
	}

	cands := []ColdCacheCandidate{
		mkCand(0, "boot-0", "", 0),
		mkCand(1, "t1-1", "test-1", 10),
		mkCand(2, "gap-2", ColdCacheBetweenTests, 20),
		mkCand(3, "t2-own-3", "test-2", 30),
		mkCand(4, "t3-4", "test-3", 40),
		mkCand(5, "t4-5", "test-4", 50),
	}
	// Candidate with nil Load is always skipped.
	cands = append(cands, ColdCacheCandidate{Name: "nil-load-6", OwnerTest: "test-5", Index: 6})

	t.Run("keploy_test_pivot_nearest_before_then_after", func(t *testing.T) {
		set := ColdCacheSet{
			Candidates: cands,
			Rev:        3,
			OpenTest:   "test-2",
			Pivot:      3,
			SkipNames:  map[string]struct{}{"t1-1": {}},
		}

		// Nearest before Pivot=3 is gap-2 (idx 2); t1-1 is skipped by SkipNames, t2-own-3 by OpenTest.
		if got := set.PickWinner([]int{0, 1, 2, 3, 4, 5, 6}); got != 2 {
			t.Fatalf("PickWinner = %d, want 2 (gap-2)", got)
		}
		// Only candidates at/after Pivot=3: t2-own-3 skipped -> t3-4 (idx 4) wins.
		if got := set.PickWinner([]int{3, 4, 5, 6}); got != 4 {
			t.Fatalf("PickWinner(after only) = %d, want 4 (t3-4)", got)
		}
		// Only skipped candidates -> -1.
		if got := set.PickWinner([]int{1, 3, 6}); got != -1 {
			t.Fatalf("PickWinner(all skipped) = %d, want -1", got)
		}

		var order []string
		set.ForEachOrdered(func(c ColdCacheCandidate) bool {
			order = append(order, c.Name)
			return true
		})
		wantOrder := []string{"gap-2", "boot-0", "t3-4", "t4-5"}
		if !slices.Equal(order, wantOrder) {
			t.Fatalf("ForEachOrdered = %v, want %v", order, wantOrder)
		}
		// Lazy Load is never called automatically by PickWinner or ForEachOrdered.
		if len(loadCounts) != 0 {
			t.Fatalf("Load was invoked eagerly: %v", loadCounts)
		}
		// Stop early after first match loads only the winning candidate.
		set.ForEachOrdered(func(c ColdCacheCandidate) bool {
			if _, err := c.Load(); err != nil {
				t.Fatalf("Load(%s): %v", c.Name, err)
			}
			return false
		})
		if len(loadCounts) != 1 || loadCounts["gap-2"] != 1 {
			t.Fatalf("lazy Load counts = %v, want only gap-2=1", loadCounts)
		}
	})

	t.Run("mock_replay_first_recorded_first", func(t *testing.T) {
		set := ColdCacheSet{
			Candidates:         cands,
			Rev:                3,
			OpenTest:           "test-2",
			Pivot:              3,
			SkipNames:          map[string]struct{}{"boot-0": {}},
			FirstRecordedFirst: true,
		}
		// First recorded (not skipped) is t1-1 (idx 1), NOT gap-2 (idx 2) or t4-5 (idx 5).
		if got := set.PickWinner([]int{0, 1, 2, 3, 4, 5, 6}); got != 1 {
			t.Fatalf("PickWinner(FirstRecordedFirst) = %d, want 1 (t1-1)", got)
		}
		var order []string
		set.ForEachOrdered(func(c ColdCacheCandidate) bool {
			order = append(order, c.Name)
			return true
		})
		wantOrder := []string{"t1-1", "gap-2", "t3-4", "t4-5"}
		if !slices.Equal(order, wantOrder) {
			t.Fatalf("ForEachOrdered(FirstRecordedFirst) = %v, want %v", order, wantOrder)
		}
	})
}
