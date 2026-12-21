package matcher

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"go.keploy.io/server/v3/pkg/provenswitch"
)

// ResponseIgnoreOrdering is the ignoreOrdering a response comparison uses: the
// configured value (test.ignoreOrdering, on by default), except under the
// proven switch, where response arrays are compared in order whatever the
// configuration says. A reorder is then a difference, and judging tells an
// unstable order apart from a drifting value with ArrayReordered instead of
// forgiving it. Every response matcher calls this at its entry, so no caller
// can compare as a multiset under the switch.
func ResponseIgnoreOrdering(configured bool) bool {
	return configured && !provenswitch.On()
}

// ArrayReordered is the order rule: the ONE definition of "this array came back
// in another order". It is meant for every reader that has to tell a reordered
// array from a drifting one — the response noise walker (BodyNoiseFromJSONDiff),
// the request learner, the reason text and judging — so they cannot disagree
// about the same pair of arrays.
//
// For a recorded and a live array of the same length, it counts, for each live
// element, the leaves it shares with each recorded element: a leaf is a scalar
// (or an empty object or array) at a path inside the element, and two leaves
// are shared when both the path and the value are equal. If some live element
// shares more leaves with a recorded element at ANOTHER index than with the one
// at its own index, the array is reordered. Otherwise the elements pair by
// index, and whatever differs between a pair is a drift of that element.
//
// A scalar element is a single leaf, so for an array of scalars the rule reads:
// some live value equals a recorded value at another index and not the one at
// its own. Nested arrays are leaves by position inside their element, and get
// the rule themselves when the caller walks into the paired elements.
//
// Why "prefers another index" and not "is a permutation": the second misses the
// shape that matters, a reorder in which every element also drifts one leaf (a
// map-ordered list whose `expires_in` moved between record and replay). No
// element then equals any other, so a permutation test sees no reorder, the
// drifting leaves are learned as noise at every position, and the reorder
// itself goes green. Any pairing that beats the index pairing makes at least
// one element prefer another index, so the rule catches every reorder such a
// pairing would expose. It can also refuse an array the index pairing would
// explain (a drifted value that happens to equal a recorded neighbour); that
// keeps a test red with a reason, never green.
//
// Arrays of different lengths, and arrays of fewer than two elements, are never
// reordered: there is no other index to prefer.
func ArrayReordered(recorded, live []interface{}) bool {
	return arrayReordered("", recorded, live, nil)
}

// ArrayReorderedUnderNoise is ArrayReordered for an array at key (the noise
// walker's key: index-free, dot-joined) whose leaves noise may already excuse.
// An excused node (excused(key, field, value): field is its object key, ""
// for an array element) and its subtree cast no vote: a leaf the comparison
// does not compare cannot say which element is which. Otherwise a noise-tied
// leaf (a timestamp at each index) votes for the index pairing, ties a pure
// reorder of the compared leaves, and the walker learns those as noise: a
// reorder goes green.
func ArrayReorderedUnderNoise(key string, recorded, live []interface{}, excused func(key, field string, value interface{}) bool) bool {
	return arrayReordered(key, recorded, live, excused)
}

func arrayReordered(key string, recorded, live []interface{}, excused func(key, field string, value interface{}) bool) bool {
	n := len(recorded)
	if n != len(live) || n < 2 {
		return false
	}
	// The recorded leaf sets are kept while the list is judged (the rule
	// looks leaves up in them), beside the rule's index of them.
	rec := make([]map[string]struct{}, n)
	for i := range recorded {
		rec[i] = elementLeaves(key, recorded[i], excused)
	}
	return LeavesReordered(rec, n, func(i int) map[string]struct{} { return elementLeaves(key, live[i], excused) })
}

// LeavesReordered is the order rule (ArrayReordered) for a recorded list
// given as its elements' leaf sets and a live list of n elements, element i's
// leaf set live(i), asked for in order until one prefers another index: a
// leaf names a value at a path inside its element, and two are shared when
// equal. A reader whose elements are no JSON (a gRPC body's repeated field,
// read by field number) builds the sets and asks the same rule, so it cannot
// disagree with the JSON readers about what a reorder is.
func LeavesReordered(recorded []map[string]struct{}, n int, live func(i int) map[string]struct{}) bool {
	return leavesReordered(recorded, n, live, nil)
}

// leavesReordered is LeavesReordered, calling visit (nil: none) for each
// recorded index it takes as a candidate against a live element, and each
// leaf it looks up in a candidate's element: what it costs.
func leavesReordered(recorded []map[string]struct{}, n int, live func(i int) map[string]struct{}, visit func()) bool {
	if n != len(recorded) || n < 2 {
		return false
	}
	// Element i prefers index j when it shares more leaves with recorded
	// element j than with its own. Split its leaves L into A, those its own
	// recorded element holds too, and B, the rest that some recorded
	// element holds (no other leaf is shared with any): j shares |A∩R_j| +
	// |B∩R_j| leaves and i's own index |A|, so j is preferred exactly when
	// |B∩R_j| > |A\R_j|. So j holds a leaf of B; and, as |B∩R_j| <= |B|,
	// it lacks fewer than |B| leaves of A, so it holds one of any |B| of
	// them. The candidates are the holders of B's leaves, or of A's |B|
	// rarest, whichever are fewer (holders: leaf -> the recorded indices
	// whose element holds it), each then counted exactly: an element as it
	// was recorded costs its own leaves, and one with a leaf of its own (an
	// id) and one leaf moved a few others, however many elements share its
	// other leaves.
	holders := make(map[string][]int)
	for j, leaves := range recorded {
		for leaf := range leaves {
			holders[leaf] = append(holders[leaf], j)
		}
	}
	inB := make([]int, n)  // |B∩R_j|, counted through B's holders
	seen := make([]int, n) // i+1 once j was counted for element i
	var a, b []string
	var touched []int
	// prefers reports whether j, holding inB of B's leaves, is preferred:
	// whether it lacks fewer of A's.
	prefers := func(j, inB int) bool {
		missing := 0
		for _, l := range a {
			if visit != nil {
				visit()
			}
			if _, ok := recorded[j][l]; !ok {
				if missing++; missing >= inB {
					return false
				}
			}
		}
		return inB > missing
	}
	for i := 0; i < n; i++ {
		a, b = a[:0], b[:0]
		for leaf := range live(i) {
			if _, ok := recorded[i][leaf]; ok {
				a = append(a, leaf)
			} else if len(holders[leaf]) > 0 {
				b = append(b, leaf)
			}
		}
		if len(b) == 0 {
			continue
		}
		bCost := 0
		for _, leaf := range b {
			bCost += len(holders[leaf])
		}
		var rarest []string
		if len(b) <= len(a) {
			slices.SortFunc(a, func(x, y string) int { return len(holders[x]) - len(holders[y]) })
			cost := 0
			for _, leaf := range a[:len(b)] {
				cost += len(holders[leaf])
			}
			if cost < bCost {
				rarest = a[:len(b)]
			}
		}
		if rarest == nil {
			// Through B's holders, counting |B∩R_j| on the way.
			for _, j := range touched {
				inB[j] = 0
			}
			touched = touched[:0]
			for _, leaf := range b {
				for _, j := range holders[leaf] {
					if visit != nil {
						visit()
					}
					if inB[j] == 0 {
						touched = append(touched, j)
					}
					inB[j]++
				}
			}
			for _, j := range touched {
				if prefers(j, inB[j]) {
					return true
				}
			}
			continue
		}
		// Through A's rarest leaves' holders, each counted exactly.
		for _, leaf := range rarest {
			for _, j := range holders[leaf] {
				if visit != nil {
					visit()
				}
				if j == i || seen[j] == i+1 {
					continue
				}
				seen[j] = i + 1
				shared := 0
				for _, l := range b {
					if _, ok := recorded[j][l]; ok {
						shared++
					}
				}
				if shared > 0 && prefers(j, shared) {
					return true
				}
			}
		}
	}
	return false
}

// elementLeaves is the set of leaves of one array element, each a path inside
// the element joined with its value, in a form where two leaves are equal
// exactly when their paths and values are. key is the array's walker key, and
// excused (nil: none) leaves out the nodes noise already excuses.
func elementLeaves(key string, v interface{}, excused func(key, field string, value interface{}) bool) map[string]struct{} {
	out := make(map[string]struct{})
	collectLeaves(out, "", key, "", v, excused)
	return out
}

// collectLeaves adds v's leaves under path. An object key is quoted and an
// array position bracketed, so no key can pose as a position or as a deeper
// path; the value carries its JSON type, so "1" and 1 are different leaves, as
// they are different values to the matcher. key is v's walker key (an array
// element's is its array's) and field its object key, for excused.
func collectLeaves(out map[string]struct{}, path, key, field string, v interface{}, excused func(key, field string, value interface{}) bool) {
	if excused != nil && excused(key, field, v) {
		return
	}
	switch t := v.(type) {
	case map[string]interface{}:
		if len(t) == 0 {
			out[path+"\x02{}"] = struct{}{}
			return
		}
		for k, child := range t {
			collectLeaves(out, path+"\x00"+strconv.Quote(k), childNoisePath(key, k), k, child, excused)
		}
	case []interface{}:
		if len(t) == 0 {
			out[path+"\x02[]"] = struct{}{}
			return
		}
		for i, child := range t {
			collectLeaves(out, path+"\x00["+strconv.Itoa(i)+"]", key, "", child, excused)
		}
	default:
		out[path+"\x01"+leafValue(t)] = struct{}{}
	}
}

// leafValue renders a decoded JSON scalar with its type.
func leafValue(v interface{}) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case string:
		return "s" + t
	case bool:
		return "b" + strconv.FormatBool(t)
	case json.Number:
		if c, ok := canonicalJSONNumber(t); ok {
			return "n" + c
		}
		return "n" + t.String()
	case float64:
		if c, ok := canonicalJSONNumber(t); ok {
			return "n" + c
		}
		return "n" + strconv.FormatFloat(t, 'g', -1, 64)
	default:
		return fmt.Sprintf("%T:%v", t, t)
	}
}

// pairCommonHolders: in a list longer than twice it, a leaf more elements
// than it hold on either side (a status, a flag, a currency, a category)
// tells few of them apart, and is not counted by PairLeaves: counting it
// costs elements times holders. Elements told apart only by such leaves do
// not pair.
const pairCommonHolders = 16

// pairBudget bounds the work PairLeaves may do: the shared leaves it counts
// (checked before anything is allocated for them) and the candidates it
// looks at while pairing. Past it the pairing gives up, and the caller
// treats the list as one whose elements cannot be paired: it stays asserted
// with a reason, never learned. With pairCommonHolders it fits a list of
// thousands of elements, each with tens of leaves.
const pairBudget = 1 << 23

// PairLeaves is the pairing comparer: it pairs each recorded element of a
// list with a live element, by the leaves they share (the leaf sets the order
// rule reads, LeavesReordered), and keeps both sides' original positions:
// pairing[i] is the live index paired with recorded index i. Nothing is
// sorted or moved; a caller that wants the pairs side by side permutes a
// copy. Positions are no evidence here: a caller comparing in order that
// finds the list not reordered (LeavesReordered) pairs by position itself.
//
// Elements pair by mutual best match, repeated until none is left or none
// pairs: a recorded and a live element are paired when each shares more
// leaves with the other than with any element still unpaired on the other
// side, and at least one. A leaf every element on both sides holds (a
// constant field) is no evidence of which element is which, and is not
// counted. A tie between candidates whose leaf sets are equal (two
// identical elements) is no ambiguity, and the lowest index wins; any other
// tie is. In a list longer than twice pairCommonHolders, a leaf held by more
// than that many elements on either side is not counted either. ok is false
// when some element pairs with none: an element replaced
// by one with nothing in common, or a list whose elements are told apart by
// nothing, where which element became which is unknowable. A caller must
// then refuse what lies inside the list (ORDER_AMBIGUOUS) rather than learn
// it from a guessed pairing. A list whose recorded elements are all equal,
// and live ones too, pairs by position: every pairing is the same.
//
// Lists of different lengths are never paired (ok false), and a list of
// fewer than two elements pairs by position. The work is bounded
// (pairBudget): past it ok is false.
func PairLeaves(recorded, live []map[string]struct{}) (pairing []int, ok bool) {
	return pairLeaves(recorded, live, pairBudget)
}

// pairCandidate is a live (or recorded) element and how many counted leaves
// it shares with the element whose candidate it is.
type pairCandidate struct{ at, shared int32 }

// countedLeaves is the rule PairLeaves and PairsStand share for which
// leaves are evidence of which element is which.
func countedLeaves(recorded, live []map[string]struct{}) func(leaf string) bool {
	n := len(recorded)
	heldBy := func(side []map[string]struct{}) map[string]int {
		out := make(map[string]int)
		for _, leaves := range side {
			for leaf := range leaves {
				out[leaf]++
			}
		}
		return out
	}
	recHeld, liveHeld := heldBy(recorded), heldBy(live)
	return func(leaf string) bool {
		r, l := recHeld[leaf], liveHeld[leaf]
		if r+l >= 2*n { // a constant field
			return false
		}
		return n <= 2*pairCommonHolders || (r <= pairCommonHolders && l <= pairCommonHolders)
	}
}

func pairLeaves(recorded, live []map[string]struct{}, budget int) (pairing []int, ok bool) {
	n := len(recorded)
	if n != len(live) {
		return nil, false
	}
	identity := func() []int {
		out := make([]int, n)
		for i := range out {
			out[i] = i
		}
		return out
	}
	if n < 2 {
		return identity(), true
	}
	recKey, liveKey := leafSetKeys(recorded), leafSetKeys(live)
	if allEqual(recKey) && allEqual(liveKey) {
		return identity(), true
	}
	counted := countedLeaves(recorded, live)
	// holders: the live elements holding each counted leaf.
	holders := make(map[string][]int32)
	for j, leaves := range live {
		for leaf := range leaves {
			if counted(leaf) {
				holders[leaf] = append(holders[leaf], int32(j))
			}
		}
	}
	// The shared leaves to count, charged before anything is allocated for
	// them.
	for _, leaves := range recorded {
		for leaf := range leaves {
			if budget -= len(holders[leaf]); budget < 0 {
				return nil, false
			}
		}
	}
	// sim[i]: the live elements recorded i shares a counted leaf with, and
	// how many; back[j]: the same seen from live j. Counted per row in a
	// dense scratch reused across rows.
	sim := make([][]pairCandidate, n)
	back := make([][]pairCandidate, n)
	scratch := make([]int32, n)
	var touched []int32
	for i, leaves := range recorded {
		touched = touched[:0]
		for leaf := range leaves {
			for _, j := range holders[leaf] {
				if scratch[j] == 0 {
					touched = append(touched, j)
				}
				scratch[j]++
			}
		}
		row := make([]pairCandidate, 0, len(touched))
		for _, j := range touched {
			row = append(row, pairCandidate{j, scratch[j]})
			back[j] = append(back[j], pairCandidate{int32(i), scratch[j]})
			scratch[j] = 0
		}
		sim[i] = row
	}
	pairing = make([]int, n)
	owner := make([]int, n)
	for i := range pairing {
		pairing[i], owner[i] = -1, -1
	}
	// best is the unpaired candidate (taken: whether one is paired) a side's
	// element shares the most leaves with: the lowest index among the
	// candidates sharing that many when their leaf sets are all equal (keys),
	// -1 when none shares a leaf or the tie is between different elements.
	// Each candidate it looks at is charged to the budget.
	best := func(cands []pairCandidate, taken []int, keys []string) int {
		budget -= len(cands)
		top, at, tied := int32(0), -1, false
		for _, c := range cands {
			if taken[c.at] >= 0 {
				continue
			}
			switch {
			case c.shared > top:
				top, at, tied = c.shared, int(c.at), false
			case c.shared == top:
				if keys[c.at] != keys[at] {
					tied = true
				}
				if int(c.at) < at {
					at = int(c.at)
				}
			}
		}
		if tied {
			return -1
		}
		return at
	}
	left := n
	for progress := true; progress && left > 0; {
		progress = false
		for i := 0; i < n; i++ {
			if pairing[i] >= 0 {
				continue
			}
			j := best(sim[i], owner, liveKey)
			if budget < 0 {
				return nil, false
			}
			if j < 0 {
				continue
			}
			// Mutual: i is j's best too, or an element equal to i is,
			// which i may stand for (it is the lowest such unpaired).
			if b := best(back[j], pairing, recKey); budget < 0 {
				return nil, false
			} else if b < 0 || recKey[b] != recKey[i] {
				continue
			}
			pairing[i], owner[j] = j, i
			left--
			progress = true
		}
	}
	if left > 0 {
		return nil, false
	}
	return pairing, true
}

// ValuesReordered is the order rule for a list of scalars, each element
// given as its value: whether the values both lists hold (each as many times
// as the side holding it fewer times) come in another order. A list holding
// the same values in another order is reordered; a window that slid
// ([1,2,3] to [2,3,4]) or values that changed in place are not, and are
// named by the list's path however its elements pair; a list that swapped
// values and changed others too ([1,2,3] to [3,2,9]) is.
func ValuesReordered(recorded, live []string) bool {
	count := func(vals []string) map[string]int {
		out := make(map[string]int, len(vals))
		for _, v := range vals {
			out[v]++
		}
		return out
	}
	rc, lc := count(recorded), count(live)
	both := func(vals []string, other map[string]int) []string {
		left := make(map[string]int, len(other))
		var out []string
		for _, v := range vals {
			if left[v] < other[v] {
				left[v]++
				out = append(out, v)
			}
		}
		return out
	}
	return !slices.Equal(both(recorded, lc), both(live, rc))
}

// allEqual reports whether every key is the first.
func allEqual(keys []string) bool {
	for _, k := range keys {
		if k != keys[0] {
			return false
		}
	}
	return true
}

// PairsStand reports whether a pairing (PairLeaves) of a list's elements,
// given by their leaf sets, still stands on them: whether each pair shares a
// leaf PairLeaves would count (countedLeaves: not one every element on both
// sides holds, nor, in a long list, one many elements hold). A caller that
// excused more of the elements' leaves (noise it is about to learn) asks it
// with those left out: a pairing no longer standing rested on the very
// values the noise would excuse.
func PairsStand(recorded, live []map[string]struct{}, pairing []int) bool {
	if len(recorded) < 2 {
		return true
	}
	counted := countedLeaves(recorded, live)
	for i, j := range pairing {
		shared := false
		for leaf := range recorded[i] {
			if _, ok := live[j][leaf]; ok && counted(leaf) {
				shared = true
				break
			}
		}
		if !shared {
			return false
		}
	}
	return true
}

// leafSetKeys is each leaf set as one string, equal exactly when the sets
// are: two elements with equal keys are interchangeable in a pairing.
func leafSetKeys(sets []map[string]struct{}) []string {
	out := make([]string, len(sets))
	for i, s := range sets {
		leaves := make([]string, 0, len(s))
		for l := range s {
			leaves = append(leaves, strconv.Quote(l))
		}
		slices.Sort(leaves)
		out[i] = strings.Join(leaves, ",")
	}
	return out
}

// PairElements is PairLeaves for two JSON arrays at key (the noise walker's
// key), leaves noise already excuses left out (excused, as
// ArrayReorderedUnderNoise takes it; nil: none).
func PairElements(key string, recorded, live []interface{}, excused func(key, field string, value interface{}) bool) ([]int, bool) {
	if len(recorded) != len(live) {
		return nil, false
	}
	rec := make([]map[string]struct{}, len(recorded))
	act := make([]map[string]struct{}, len(live))
	for i := range recorded {
		rec[i] = elementLeaves(key, recorded[i], excused)
		act[i] = elementLeaves(key, live[i], excused)
	}
	return PairLeaves(rec, act)
}
