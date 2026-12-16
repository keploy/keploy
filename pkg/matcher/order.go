package matcher

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"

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
