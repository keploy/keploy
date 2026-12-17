package matcher

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
)

func leafSets(elems ...[]string) []map[string]struct{} {
	out := make([]map[string]struct{}, len(elems))
	for i, e := range elems {
		out[i] = map[string]struct{}{}
		for _, l := range e {
			out[i][l] = struct{}{}
		}
	}
	return out
}

// The pairing comparer pairs each recorded element with the live element it
// shares the most with, and keeps positions: pairing[i] is a live index.
func TestPairLeaves(t *testing.T) {
	for _, c := range []struct {
		name     string
		rec, act [][]string
		want     []int
		ok       bool
	}{
		{"same order pairs by position", [][]string{{"a", "x"}, {"b", "y"}}, [][]string{{"a", "x2"}, {"b", "y2"}}, []int{0, 1}, true},
		{"reordered with a drift in each", [][]string{{"a", "s1"}, {"b", "s2"}}, [][]string{{"b", "s3"}, {"a", "s4"}}, []int{1, 0}, true},
		{"a pure reorder of three", [][]string{{"a"}, {"b"}, {"c"}}, [][]string{{"c"}, {"a"}, {"b"}}, []int{1, 2, 0}, true},
		{"identical elements are interchangeable", [][]string{{"a"}, {"a"}, {"b"}}, [][]string{{"b"}, {"a"}, {"a"}}, []int{1, 2, 0}, true},
		// One element moved and one replaced by an element with nothing in
		// common: which element became which is unknowable for the other.
		{"an element replaced while another moved", [][]string{{"n1", "1"}, {"n2", "2"}}, [][]string{{"n3", "3"}, {"n1", "1"}}, nil, false},
		// Each live element shares as much with another index's element as
		// with its own: positions are no evidence, so which became which is
		// unknowable (keploy/enterprise#4091 review: an identity tie is no
		// pairing).
		{"a tie in position is refused", [][]string{{"a", "x"}, {"b", "y"}}, [][]string{{"a", "y"}, {"b", "x", "z"}}, nil, false},
		// Every element replaced in place by one with nothing in common:
		// nothing pairs, though no element moved.
		{"every element replaced in place", [][]string{{"r1", "1"}, {"r2", "2"}}, [][]string{{"r3", "3"}, {"r4", "4"}}, nil, false},
		{"one element replaced in place", [][]string{{"r1", "1"}, {"r2", "2"}}, [][]string{{"r1", "1"}, {"r4", "4"}}, nil, false},
		// A leaf every element holds (a constant field) tells none apart.
		{"only a constant field shared", [][]string{{"t", "s1"}, {"t", "s2"}}, [][]string{{"t", "s3"}, {"t", "s4"}}, nil, false},
		{"a constant field beside an id", [][]string{{"t", "a", "s1"}, {"t", "b", "s2"}}, [][]string{{"t", "b", "s3"}, {"t", "a", "s4"}}, []int{1, 0}, true},
		// All equal on each side: every pairing is the same one.
		{"all equal", [][]string{{"t", "s1"}, {"t", "s1"}}, [][]string{{"t", "s2"}, {"t", "s2"}}, []int{0, 1}, true},
		{"different lengths", [][]string{{"a"}, {"b"}}, [][]string{{"a"}}, nil, false},
	} {
		got, ok := PairLeaves(leafSets(c.rec...), leafSets(c.act...))
		if ok != c.ok || !slices.Equal(got, c.want) {
			t.Errorf("%s: pairing %v ok %v; want %v ok %v", c.name, got, ok, c.want, c.ok)
		}
	}
}

// A reorder whose pairing ties between different elements is refused, not
// guessed.
func TestPairLeaves_RefusesATie(t *testing.T) {
	// Live 0 shares one leaf with each of recorded 1 and 2 and none with its
	// own index's: reordered. Recorded 0 pairs with live 1; live 0 then ties
	// between recorded 1 and 2.
	rec := leafSets([]string{"a"}, []string{"b"}, []string{"c"})
	act := leafSets([]string{"b", "c"}, []string{"a"}, []string{"x"})
	if got, ok := PairLeaves(rec, act); ok {
		t.Fatalf("pairing %v; want a refusal: live 0 ties", got)
	}
}

// Past its budget the pairing gives up rather than run on.
func TestPairLeaves_Budget(t *testing.T) {
	rec := leafSets([]string{"k", "a"}, []string{"k", "b"}, []string{"k", "c"})
	act := leafSets([]string{"k", "c"}, []string{"k", "a"}, []string{"k", "b"})
	if _, ok := pairLeaves(rec, act, 3); ok {
		t.Fatal("paired past the budget")
	}
	// Past it while counting shared leaves (ten), though looking for the
	// pairs (four candidates looked at) would fit: fourteen in all.
	rec = leafSets([]string{"a1", "a2", "a3", "a4", "a5"}, []string{"b1", "b2", "b3", "b4", "b5"})
	act = leafSets([]string{"b1", "b2", "b3", "b4", "b5"}, []string{"a1", "a2", "a3", "a4", "a5"})
	if _, ok := pairLeaves(rec, act, 14); !ok {
		t.Fatal("refused within the budget")
	}
	if _, ok := pairLeaves(rec, act, 9); ok {
		t.Fatal("paired past the budget while counting")
	}
}

// A long list of elements that, beside an id, hold fifty fields whose
// values each a dozen elements share (a city, a category), grouped
// differently in each field, pairs within the budget: those fields are
// counted, and cost elements times a dozen each (keploy/enterprise#4091
// review: refused with a budget of 1<<22).
func TestPairLeaves_LongListWithSharedValues(t *testing.T) {
	const n, fields, share = 3000, 50, 12
	rnd := rand.New(rand.NewPCG(1, 2))
	groups := make([][]int, fields)
	for f := range groups {
		groups[f] = rnd.Perm(n)
	}
	rec := make([]map[string]struct{}, n)
	act := make([]map[string]struct{}, n)
	for i := 0; i < n; i++ {
		r := map[string]struct{}{fmt.Sprintf("id=%d", i): {}}
		for f := 0; f < fields; f++ {
			r[fmt.Sprintf("f%d=%d", f, groups[f][i]/share)] = struct{}{}
		}
		a := map[string]struct{}{}
		for l := range r {
			a[l] = struct{}{}
		}
		rec[i], act[(i+n/2)%n] = r, a
	}
	got, ok := PairLeaves(rec, act)
	if !ok {
		t.Fatal("a rotated list of 3000 elements with an id each did not pair")
	}
	for i, j := range got {
		if j != (i+n/2)%n {
			t.Fatalf("recorded %d paired with live %d, want %d", i, j, (i+n/2)%n)
		}
	}
}

// A long list whose elements hold constant fields and a two-valued flag
// beside an id pairs, and cheaply: neither is counted (keploy/enterprise#4091
// review: 1000 such elements were refused, at 147 MB; 2000 with a flag at
// 285 MB).
func TestPairLeaves_LongListWithConstantFields(t *testing.T) {
	const n = 3000
	rec := make([]map[string]struct{}, n)
	act := make([]map[string]struct{}, n)
	for i := 0; i < n; i++ {
		// A flag that half the elements hold, and the other half not.
		flag := fmt.Sprintf("b=%v", i%2 == 0)
		rec[i] = map[string]struct{}{"k=x": {}, "c=USD": {}, "t=room": {}, flag: {}, fmt.Sprintf("id=%d", i): {}, fmt.Sprintf("s=a%d", i): {}}
		act[n-1-i] = map[string]struct{}{"k=x": {}, "c=USD": {}, "t=room": {}, flag: {}, fmt.Sprintf("id=%d", i): {}, fmt.Sprintf("s=b%d", i): {}}
	}
	got, ok := PairLeaves(rec, act)
	if !ok {
		t.Fatal("a reversed list of 3000 elements with an id each did not pair")
	}
	for i, j := range got {
		if j != n-1-i {
			t.Fatalf("recorded %d paired with live %d, want %d", i, j, n-1-i)
		}
	}
}

// PairsStand: a pairing whose pairs share only what is about to be excused,
// or what every element holds, no longer stands.
func TestPairsStand(t *testing.T) {
	pairing := []int{1, 0}
	if !PairsStand(leafSets([]string{"t", "a"}, []string{"t", "b"}), leafSets([]string{"t", "b"}, []string{"t", "a"}), pairing) {
		t.Fatal("pairs sharing their ids do not stand")
	}
	if PairsStand(leafSets([]string{"t", "a"}, []string{"t", "b"}), leafSets([]string{"t", "c"}, []string{"t", "d"}), pairing) {
		t.Fatal("pairs sharing only a constant field stand")
	}
	// In a long list, a leaf more than pairCommonHolders elements hold is
	// no evidence either: PairLeaves does not count it.
	const n = 2*pairCommonHolders + 2
	rec := make([]map[string]struct{}, n)
	act := make([]map[string]struct{}, n)
	long := make([]int, n)
	for i := range rec {
		status := "s=ok"
		if i == 0 {
			status = "s=new"
		}
		rec[i] = map[string]struct{}{status: {}, fmt.Sprintf("a=%d", i): {}}
		act[i] = map[string]struct{}{status: {}, fmt.Sprintf("b=%d", i): {}}
		long[i] = i
	}
	if PairsStand(rec, act, long) {
		t.Fatal("pairs sharing only a status most elements hold stand")
	}
}
