package matcher

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"testing"

	"go.keploy.io/server/v3/pkg/provenswitch"
)

func decodeArray(t *testing.T, s string) []interface{} {
	t.Helper()
	var v []interface{}
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("decode %s: %v", s, err)
	}
	return v
}

func TestArrayReordered(t *testing.T) {
	for _, tc := range []struct {
		name           string
		recorded, live string
		want           bool
	}{
		{"same order", `[1,2,3]`, `[1,2,3]`, false},
		{"scalars swapped", `[1,2,3]`, `[2,1,3]`, true},
		{"one scalar drifted in place", `[1,2,3]`, `[1,2,4]`, false},
		{"objects in the recorded order, one leaf drifted", `[{"id":1,"n":"a"},{"id":2,"n":"b"}]`, `[{"id":1,"n":"x"},{"id":2,"n":"b"}]`, false},
		{"objects swapped", `[{"id":1,"n":"a"},{"id":2,"n":"b"}]`, `[{"id":2,"n":"b"},{"id":1,"n":"a"}]`, true},
		// The golden: no element equals any recorded element, so a permutation
		// test sees nothing, yet every element prefers the other index by its id.
		{"reorder plus one drifting leaf per element", `[{"id":1,"expires_in":100},{"id":2,"expires_in":200}]`, `[{"id":2,"expires_in":161},{"id":1,"expires_in":61}]`, true},
		{"duplicates in the same order", `[{"a":1},{"a":1}]`, `[{"a":1},{"a":1}]`, false},
		{"a tie is not a preference", `[{"a":1,"b":1},{"a":1,"b":2}]`, `[{"a":1,"b":3},{"a":1,"b":4}]`, false},
		{"nested arrays move with their element", `[{"k":"x","v":[1,2]},{"k":"y","v":[3]}]`, `[{"k":"y","v":[3]},{"k":"x","v":[1,2]}]`, true},
		{"empty containers are leaves too", `[[],[1]]`, `[[1],[]]`, true},
		{"types differ: \"1\" is not 1", `[1,"1"]`, `["1",1]`, true},
		{"a single element has no other index", `[1]`, `[2]`, false},
		{"lengths differ", `[1,2]`, `[2,1,3]`, false},
		{"empty", `[]`, `[]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ArrayReordered(decodeArray(t, tc.recorded), decodeArray(t, tc.live)); got != tc.want {
				t.Fatalf("ArrayReordered(%s, %s) = %v, want %v", tc.recorded, tc.live, got, tc.want)
			}
		})
	}
}

// LeavesReordered is the rule as written: some live element shares strictly
// more leaves with another recorded index than with its own. Checked against
// that, pair by pair, on small random lists.
func TestLeavesReorderedIsTheRuleAsWritten(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	brute := func(rec, live []map[string]struct{}) bool {
		shared := func(x, y map[string]struct{}) int {
			c := 0
			for l := range x {
				if _, ok := y[l]; ok {
					c++
				}
			}
			return c
		}
		for i := range live {
			own := shared(live[i], rec[i])
			for j := range rec {
				if j != i && shared(live[i], rec[j]) > own {
					return true
				}
			}
		}
		return false
	}
	set := func() map[string]struct{} {
		m := map[string]struct{}{}
		for k := rng.Intn(5); k > 0; k-- {
			m[fmt.Sprint(rng.Intn(4), "=", rng.Intn(3))] = struct{}{}
		}
		return m
	}
	for round := 0; round < 20000; round++ {
		n := 2 + rng.Intn(5)
		rec, live := make([]map[string]struct{}, n), make([]map[string]struct{}, n)
		for i := range rec {
			rec[i], live[i] = set(), set()
		}
		if got, want := LeavesReordered(rec, n, func(i int) map[string]struct{} { return live[i] }), brute(rec, live); got != want {
			t.Fatalf("recorded %v live %v: LeavesReordered = %v, the rule says %v", rec, live, got, want)
		}
	}
}

// A leaf many elements hold (a constant status, an enum, a default) does
// not make each element read every element holding it: one as it was
// recorded reads none, and one with a leaf of its own (an id), drifted to a
// value many others hold, a few.
func TestLeavesReorderedCostsEachElementItsOwnLeaves(t *testing.T) {
	const n = 20000
	for _, tc := range []struct {
		name         string
		shared, live func(i int) string
		reordered    bool
	}{
		{"every element holds it", func(int) string { return "status=1" }, nil, false},
		{"all but one hold it", func(i int) string {
			if i == n/2 {
				return "status=2"
			}
			return "status=1"
		}, nil, false},
		{"half hold each value", func(i int) string { return fmt.Sprint("flag=", i%2) }, nil, false},
		{"each drifted to a value half hold", func(i int) string { return fmt.Sprint("flag=", i%2) }, func(i int) string { return fmt.Sprint("flag=", 1-i%2) }, false},
		{"reversed", func(int) string { return "status=1" }, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorded := make([]map[string]struct{}, n)
			for i := range recorded {
				recorded[i] = map[string]struct{}{tc.shared(i): {}, fmt.Sprint("id=", i): {}}
			}
			live := func(i int) map[string]struct{} { return recorded[i] }
			switch {
			case tc.live != nil:
				live = func(i int) map[string]struct{} { return map[string]struct{}{tc.live(i): {}, fmt.Sprint("id=", i): {}} }
			case tc.reordered:
				live = func(i int) map[string]struct{} { return recorded[n-1-i] }
			}
			visits := 0
			if got := leavesReordered(recorded, n, live, func() { visits++ }); got != tc.reordered {
				t.Fatalf("leavesReordered = %v, want %v", got, tc.reordered)
			}
			if visits > 4*n {
				t.Fatalf("%d elements read %d recorded elements: each reads every element holding its leaves", n, visits)
			}
		})
	}
}

// The documented false refusal: a drifted value that happens to equal a
// recorded neighbour reads as a reorder. It keeps the test red with a reason;
// it can never make one green.
func TestArrayReorderedRefusesAnExplainableDriftRatherThanGreening(t *testing.T) {
	if !ArrayReordered(decodeArray(t, `[1,2,3]`), decodeArray(t, `[1,2,1]`)) {
		t.Fatal("the last element now equals recorded[0] and nothing at its own index: the rule prefers another index, by design")
	}
}

func TestResponseIgnoreOrdering(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	if !ResponseIgnoreOrdering(true) || ResponseIgnoreOrdering(false) {
		t.Fatal("switch off: the configured ignoreOrdering must pass through unchanged")
	}
	t.Setenv(provenswitch.Env, "1")
	if ResponseIgnoreOrdering(true) {
		t.Fatal("KEPLOY_PROVEN=1: response arrays must be compared in order even with test.ignoreOrdering on")
	}
}
