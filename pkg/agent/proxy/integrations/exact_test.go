package integrations

import (
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
)

// exactStore is a MockMemDb that says whether it serves exactly.
type exactStore struct {
	MockMemDb
	exact bool
}

func (s exactStore) ExactServing() bool { return s.exact }

// unheldView is a view over a store HoldToRound returned that forwards why
// it reads nothing (UnheldTeller) and no exact serving.
type unheldView struct{ MockMemDb }

func (v unheldView) Unheld() string { return UnheldWhy(v.MockMemDb) }

// MarkMockAsUsed's false is a refusal from a store that serves exactly now,
// for a named mock; and, for any mock, from a store HoldToRound returned that
// could not hold its call to its round (UnheldWhy), or a view over one,
// though neither offers exact serving: read as bookkeeping, it would have the
// parser answer with a recording the hold never let it read.
func TestConsumeRefusedOnlyUnderExactServingForANamedMock(t *testing.T) {
	// A store that marks a call's round and cannot hold the call to it.
	unheld, _ := HoldToRound(exactStore{exact: true}, NewCallRound(1, nil))
	if UnheldWhy(unheld) == "" {
		t.Fatal("HoldToRound held a call to its round in a store that cannot hold one")
	}
	for _, tc := range []struct {
		name    string
		db      MockMemDb
		mock    string
		exact   bool
		refused bool
	}{
		{"a store that cannot serve exactly", struct{ MockMemDb }{}, "m", false, false},
		{"exact serving off", exactStore{exact: false}, "m", false, false},
		{"exact serving on", exactStore{exact: true}, "m", true, true},
		{"exact serving on, a mock with no name", exactStore{exact: true}, "", true, false},
		{"no store", nil, "m", false, false},
		{"a store held to no round", unheld, "m", false, true},
		{"a store held to no round, a mock with no name", unheld, "", false, true},
		{"a view over a store held to no round", unheldView{unheld}, "m", false, true},
		{"a view that tells nothing held", unheldView{exactStore{exact: false}}, "m", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExactServing(tc.db); got != tc.exact {
				t.Fatalf("ExactServing = %v, want %v", got, tc.exact)
			}
			if got := ConsumeRefused(tc.db, tc.mock); got != tc.refused {
				t.Fatalf("ConsumeRefused = %v, want %v", got, tc.refused)
			}
		})
	}
}

type mappedOwnerStore struct {
	MockMemDb
	other map[string]bool
}

func (s mappedOwnerStore) MappedToOtherTest(name string) bool { return s.other[name] }

func TestMappedToOtherTestHelper(t *testing.T) {
	store := mappedOwnerStore{other: map[string]bool{"mock-t2": true}}
	for _, tc := range []struct {
		name string
		db   MockMemDb
		mock string
		want bool
	}{
		{"nil db", nil, "mock-t2", false},
		{"empty name", store, "", false},
		{"non-implementing db", struct{ MockMemDb }{}, "mock-t2", false},
		{"owned by open test or worker", store, "mock-t1", false},
		{"mapped to other test", store, "mock-t2", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := MappedToOtherTest(tc.db, tc.mock); got != tc.want {
				t.Fatalf("MappedToOtherTest(%q) = %v, want %v", tc.mock, got, tc.want)
			}
		})
	}
}

type countingMappedOwnerStore struct {
	MockMemDb
	other map[string]bool
	calls int
}

func (s *countingMappedOwnerStore) MappedToOtherTest(name string) bool {
	s.calls++
	return s.other[name]
}

func TestBorrowedByChangedCallHelper(t *testing.T) {
	t.Run("app_minted_never_asks_store", func(t *testing.T) {
		store := &countingMappedOwnerStore{other: map[string]bool{"r2": true}}
		if got := BorrowedByChangedCall(store, "r2", dynamicval.VerdictAppMinted); got {
			t.Fatalf("BorrowedByChangedCall(VerdictAppMinted) = true, want false")
		}
		if store.calls != 0 {
			t.Fatalf("VerdictAppMinted called store %d times, want 0", store.calls)
		}
	})

	t.Run("different_and_unclear_ask_store", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			mock    string
			verdict dynamicval.Verdict
			want    bool
		}{
			{"different_other_test", "r2", dynamicval.VerdictDifferent, true},
			{"unclear_other_test", "r2", dynamicval.VerdictUnclear, true},
			{"different_own_test", "r1", dynamicval.VerdictDifferent, false},
			{"unclear_own_test", "r1", dynamicval.VerdictUnclear, false},
			{"unknown_verdict_safe_false", "r2", dynamicval.Verdict(99), false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				store := &countingMappedOwnerStore{other: map[string]bool{"r2": true}}
				if got := BorrowedByChangedCall(store, tc.mock, tc.verdict); got != tc.want {
					t.Fatalf("BorrowedByChangedCall(%q, %v) = %v, want %v", tc.mock, tc.verdict, got, tc.want)
				}
			})
		}
	})

	t.Run("nil_db_and_empty_name", func(t *testing.T) {
		store := &countingMappedOwnerStore{other: map[string]bool{"r2": true}}
		if BorrowedByChangedCall(nil, "r2", dynamicval.VerdictDifferent) {
			t.Fatalf("nil db must return false")
		}
		if BorrowedByChangedCall(store, "", dynamicval.VerdictDifferent) {
			t.Fatalf("empty mock name must return false")
		}
	})
}
