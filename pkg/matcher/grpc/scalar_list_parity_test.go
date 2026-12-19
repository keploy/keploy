package grpc

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
)

// The gRPC learner and the JSON learner (matcher.BodyNoiseFromJSONDiff) read
// one data shape alike: each case is the same body in both encodings, and
// both learners must learn and refuse the same paths, order kept and order
// ignored.
//
// A list of scalars is named by one path, its elements having nothing to
// pair them by but their values: an element that matches its recorded value
// beside one that drifted does so by chance (a bool, a sampled value), so the
// list is learned, packed or not, at the top level or inside a list's items.
// A list of messages pairs its items by what they hold, and a field that
// drifted in any paired item is learned, though it held in others: in a
// replay whose every call was answered, a value that differs is noise in
// one item as in all of them; a list of scalars in the items is one such
// field, learned though it held whole in another item.
//
// Field numbers: 1 is f, a repeated int; 2 is r, a repeated message of id
// (1), v (2, an int), l (3, a repeated int) and in (4, a repeated message of
// s, 1, k, 2, and t, 3).
func TestScalarListNoiseMatchesJSON(t *testing.T) {
	names := map[string]string{"1": "f", "2": "r", "2.1": "r.id", "2.2": "r.v", "2.3": "r.l", "2.4": "r.in", "2.4.1": "r.in.s", "2.4.2": "r.in.k", "2.4.3": "r.in.t"}
	unpacked := func(field int, vals ...int) string {
		var b strings.Builder
		for _, v := range vals {
			fmt.Fprintf(&b, "%d: %d\n", field, v)
		}
		return b.String()
	}
	packed := func(field int, vals ...int) string {
		var b strings.Builder
		for _, v := range vals {
			fmt.Fprintf(&b, "%02x", v)
		}
		return fmt.Sprintf("%d: {`%s`}\n", field, b.String())
	}
	room := func(list func(int, ...int) string, id int, l ...int) string {
		return fmt.Sprintf("2: {\n1: %d\n%s}\n", id, list(3, l...))
	}
	shapes := map[string]models.GrpcFieldShape{
		"1":   {Kind: models.GrpcFieldScalar, Repeated: true},
		"2.3": {Kind: models.GrpcFieldScalar, Repeated: true},
	}
	// inner: a room (2) of id (1) and a list of inner messages (4), each
	// holding s (1).
	inner := func(id int, ss ...int) string {
		var b strings.Builder
		fmt.Fprintf(&b, "2: {\n1: %d\n", id)
		for _, v := range ss {
			fmt.Fprintf(&b, "4: {\n1: %d\n}\n", v)
		}
		b.WriteString("}\n")
		return b.String()
	}
	// keyed: a room of inner messages holding k (2) and s (1).
	keyed := func(id int, ks ...[2]int) string {
		var b strings.Builder
		fmt.Fprintf(&b, "2: {\n1: %d\n", id)
		for _, v := range ks {
			fmt.Fprintf(&b, "4: {\n1: %d\n2: %d\n}\n", v[1], v[0])
		}
		b.WriteString("}\n")
		return b.String()
	}
	type enc func(list func(int, ...int) string) (rec, live string)
	for _, tc := range []struct {
		name, recJSON, liveJSON string
		grpc                    enc
		paths                   []string
		skip                    []matcher.NoiseSkip
		// orderKept: only with order kept.
		orderKept bool
		// orderIgnored: only with order ignored; order kept, the items
		// pair by position and nothing below is asked of a pairing.
		orderIgnored bool
	}{
		{"a flag of two turned false", `{"f":[1,1]}`, `{"f":[1,0]}`,
			func(l func(int, ...int) string) (string, string) { return l(1, 1, 1), l(1, 1, 0) },
			[]string{"f"}, nil, false, false},
		{"one value of three drifted", `{"f":[1,2,3]}`, `{"f":[1,2,9]}`,
			func(l func(int, ...int) string) (string, string) { return l(1, 1, 2, 3), l(1, 1, 2, 9) },
			[]string{"f"}, nil, false, false},
		{"every value drifted", `{"f":[1,2]}`, `{"f":[3,4]}`,
			func(l func(int, ...int) string) (string, string) { return l(1, 1, 2), l(1, 3, 4) },
			[]string{"f"}, nil, false, false},
		{"a list in each item, a value of each drifted", `{"r":[{"id":1,"l":[1,2]},{"id":2,"l":[4,5]}]}`, `{"r":[{"id":1,"l":[1,3]},{"id":2,"l":[4,6]}]}`,
			func(l func(int, ...int) string) (string, string) {
				return room(l, 1, 1, 2) + room(l, 2, 4, 5), room(l, 1, 1, 3) + room(l, 2, 4, 6)
			},
			[]string{"r.l"}, nil, false, false},
		{"a list in each item, one held whole", `{"r":[{"id":1,"l":[1,2]},{"id":2,"l":[4,5]}]}`, `{"r":[{"id":1,"l":[1,3]},{"id":2,"l":[4,5]}]}`,
			func(l func(int, ...int) string) (string, string) {
				return room(l, 1, 1, 2) + room(l, 2, 4, 5), room(l, 1, 1, 3) + room(l, 2, 4, 5)
			},
			[]string{"r.l"}, nil, false, false},
		{"a field of the items, held in one", `{"r":[{"id":1,"v":5},{"id":2,"v":6}]}`, `{"r":[{"id":1,"v":7},{"id":2,"v":6}]}`,
			func(func(int, ...int) string) (string, string) {
				return "2: {\n1: 1\n2: 5\n}\n2: {\n1: 2\n2: 6\n}\n", "2: {\n1: 1\n2: 7\n}\n2: {\n1: 2\n2: 6\n}\n"
			},
			[]string{"r.v"}, nil, false, false},
		// An inner list that held whole in one item, its field drifted in
		// the other's: learned. Order ignored, the other item's inner list,
		// replaced whole, pairs with nothing: refused at it.
		{"a list of messages in each item, one held whole", `{"r":[{"id":1,"in":[{"s":1},{"s":2}]},{"id":2,"in":[{"s":3},{"s":4}]}]}`, `{"r":[{"id":1,"in":[{"s":1},{"s":2}]},{"id":2,"in":[{"s":5},{"s":6}]}]}`,
			func(func(int, ...int) string) (string, string) {
				return inner(1, 1, 2) + inner(2, 3, 4), inner(1, 1, 2) + inner(2, 5, 6)
			},
			[]string{"r.in.s"}, nil, true, false},
		{"a list of messages in each item, one held whole, the other replaced", `{"r":[{"id":1,"in":[{"s":1},{"s":2}]},{"id":2,"in":[{"s":3},{"s":4}]}]}`, `{"r":[{"id":1,"in":[{"s":1},{"s":2}]},{"id":2,"in":[{"s":5},{"s":6}]}]}`,
			func(func(int, ...int) string) (string, string) {
				return inner(1, 1, 2) + inner(2, 3, 4), inner(1, 1, 2) + inner(2, 5, 6)
			},
			nil, []matcher.NoiseSkip{{Path: "r.in", Reason: matcher.NoiseSkipOrderAmbiguous}}, false, true},
		// Order ignored, an inner list that held in another order, beside
		// one whose elements pair (by k) and drifted: learned.
		{"a list of messages in each item, one held reordered", `{"r":[{"id":1,"in":[{"k":1,"s":1},{"k":2,"s":2}]},{"id":2,"in":[{"k":3,"s":3},{"k":4,"s":4}]}]}`, `{"r":[{"id":1,"in":[{"k":2,"s":2},{"k":1,"s":1}]},{"id":2,"in":[{"k":3,"s":5},{"k":4,"s":6}]}]}`,
			func(func(int, ...int) string) (string, string) {
				return keyed(1, [2]int{1, 1}, [2]int{2, 2}) + keyed(2, [2]int{3, 3}, [2]int{4, 4}), keyed(1, [2]int{2, 2}, [2]int{1, 1}) + keyed(2, [2]int{3, 5}, [2]int{4, 6})
			},
			[]string{"r.in.s"}, nil, false, true},
		// An inner list no pairing tells apart (its elements share nothing
		// with what came back) beside one that paired (by k) and drifted:
		// whether the field drifted in the first is unknowable, so a path
		// for it is refused, as is the list.
		{"a list of messages in each item, one unpairable", `{"r":[{"id":1,"in":[{"s":1},{"s":2}]},{"id":2,"in":[{"k":3,"s":3},{"k":4,"s":4}]}]}`, `{"r":[{"id":1,"in":[{"s":7},{"s":8}]},{"id":2,"in":[{"k":3,"s":5},{"k":4,"s":6}]}]}`,
			func(func(int, ...int) string) (string, string) {
				return inner(1, 1, 2) + keyed(2, [2]int{3, 3}, [2]int{4, 4}), inner(1, 7, 8) + keyed(2, [2]int{3, 5}, [2]int{4, 6})
			},
			nil, []matcher.NoiseSkip{{Path: "r.in", Reason: matcher.NoiseSkipOrderAmbiguous}, {Path: "r.in.s", Reason: matcher.NoiseSkipOrderAmbiguous}}, false, true},
		// An inner list no pairing tells apart (its elements share only a
		// constant s) in which s held, beside one that paired (by k) and
		// whose s drifted: learned, the unpairable list still refused.
		{"a list of messages in each item, one unpairable, the field held there", `{"r":[{"id":1,"in":[{"s":9,"t":1},{"s":9,"t":2}]},{"id":2,"in":[{"k":3,"s":3},{"k":4,"s":4}]}]}`, `{"r":[{"id":1,"in":[{"s":9,"t":5},{"s":9,"t":6}]},{"id":2,"in":[{"k":3,"s":5},{"k":4,"s":4}]}]}`,
			func(func(int, ...int) string) (string, string) {
				held := func(t1, t2 int) string {
					return fmt.Sprintf("2: {\n1: 1\n4: {\n1: 9\n3: %d\n}\n4: {\n1: 9\n3: %d\n}\n}\n", t1, t2)
				}
				return held(1, 2) + keyed(2, [2]int{3, 3}, [2]int{4, 4}), held(5, 6) + keyed(2, [2]int{3, 5}, [2]int{4, 4})
			},
			[]string{"r.in.s"}, []matcher.NoiseSkip{{Path: "r.in", Reason: matcher.NoiseSkipOrderAmbiguous}}, false, true},
		// Values that moved between two inner lists no pairing tells apart
		// differ in each (each list is judged on its own), beside one that
		// paired (by k) and drifted: refused there, not learned. The items
		// pair by id, v and l, which outnumber the values that moved.
		{"values moved between two unpairable lists", `{"r":[{"id":1,"v":11,"l":[21],"in":[{"s":1},{"s":2}]},{"id":2,"v":12,"l":[22],"in":[{"s":3},{"s":4}]},{"id":3,"v":13,"l":[23],"in":[{"k":5,"s":5},{"k":6,"s":6}]}]}`, `{"r":[{"id":1,"v":11,"l":[21],"in":[{"s":3},{"s":4}]},{"id":2,"v":12,"l":[22],"in":[{"s":1},{"s":2}]},{"id":3,"v":13,"l":[23],"in":[{"k":5,"s":7},{"k":6,"s":6}]}]}`,
			func(func(int, ...int) string) (string, string) {
				item := func(id int, in string) string {
					return fmt.Sprintf("2: {\n1: %d\n2: %d\n3: %d\n%s}\n", id, 10+id, 20+id, in)
				}
				ss := func(vs ...int) string {
					var b strings.Builder
					for _, v := range vs {
						fmt.Fprintf(&b, "4: {\n1: %d\n}\n", v)
					}
					return b.String()
				}
				ks := func(pairs ...[2]int) string {
					var b strings.Builder
					for _, v := range pairs {
						fmt.Fprintf(&b, "4: {\n1: %d\n2: %d\n}\n", v[1], v[0])
					}
					return b.String()
				}
				return item(1, ss(1, 2)) + item(2, ss(3, 4)) + item(3, ks([2]int{5, 5}, [2]int{6, 6})),
					item(1, ss(3, 4)) + item(2, ss(1, 2)) + item(3, ks([2]int{5, 7}, [2]int{6, 6}))
			},
			nil, []matcher.NoiseSkip{{Path: "r.in", Reason: matcher.NoiseSkipOrderAmbiguous}, {Path: "r.in.s", Reason: matcher.NoiseSkipOrderAmbiguous}}, false, true},
		{"a list of messages in each item, one reordered and replaced", `{"r":[{"id":1,"in":[{"k":1,"s":1},{"k":2,"s":2}]},{"id":2,"in":[{"k":3,"s":3},{"k":4,"s":4}]}]}`, `{"r":[{"id":1,"in":[{"k":9,"s":9},{"k":1,"s":1}]},{"id":2,"in":[{"k":3,"s":5},{"k":4,"s":6}]}]}`,
			func(func(int, ...int) string) (string, string) {
				return keyed(1, [2]int{1, 1}, [2]int{2, 2}) + keyed(2, [2]int{3, 3}, [2]int{4, 4}), keyed(1, [2]int{9, 9}, [2]int{1, 1}) + keyed(2, [2]int{3, 5}, [2]int{4, 6})
			},
			nil, []matcher.NoiseSkip{{Path: "r.in", Reason: matcher.NoiseSkipUnstableOrder}, {Path: "r.in.s", Reason: matcher.NoiseSkipOrderAmbiguous}}, true, false},
		// Paths that would excuse every value that tells the items apart
		// leave no pairing standing: refused at the list.
		{"a list in each item, all it held excused", `{"r":[{"l":[1,2]},{"l":[3,4]}]}`, `{"r":[{"l":[1,9]},{"l":[3,8]}]}`,
			func(l func(int, ...int) string) (string, string) {
				return "2: {\n" + l(3, 1, 2) + "}\n2: {\n" + l(3, 3, 4) + "}\n", "2: {\n" + l(3, 1, 9) + "}\n2: {\n" + l(3, 3, 8) + "}\n"
			},
			nil, []matcher.NoiseSkip{{Path: "r", Reason: matcher.NoiseSkipOrderAmbiguous}}, false, true},
		// Order ignored, the same values in another order are no
		// difference to the matcher, so neither learner is asked about them
		// in a replay; the JSON learner says nothing (asserted below), the
		// gRPC learner refuses the move.
		{"the same values in another order", `{"f":[1,2,3]}`, `{"f":[3,2,1]}`,
			func(l func(int, ...int) string) (string, string) { return l(1, 1, 2, 3), l(1, 3, 2, 1) },
			nil, []matcher.NoiseSkip{{Path: "f", Reason: matcher.NoiseSkipUnstableOrder}}, true, false},
	} {
		// Response arrays are always compared in order (ResponseIgnoreOrdering
		// is false), so only order-kept rows apply to both learners.
		if tc.orderIgnored {
			continue
		}
		const ignoreOrdering = false
		paths, skipped := matcher.BodyNoiseFromJSONDiff(tc.recJSON, tc.liveJSON, nil, ignoreOrdering)
		if !slices.Equal(paths, tc.paths) || !slices.Equal(skipped, tc.skip) {
			t.Errorf("%s, ignoreOrdering=%v, JSON: learned %v refused %v; want %v %v", tc.name, ignoreOrdering, paths, skipped, tc.paths, tc.skip)
		}
		for _, e := range []struct {
			name string
			list func(int, ...int) string
		}{{"unpacked", unpacked}, {"packed", packed}} {
			rec, live := tc.grpc(e.list)
			gp, gs := protoscopeNoisePathsWith(rec, live, shapes, nil, ignoreOrdering)
			named := make([]string, len(gp))
			for i, p := range gp {
				named[i] = names[p]
			}
			for i := range gs {
				gs[i].Path = names[gs[i].Path]
			}
			if !slices.Equal(named, paths) || !slices.Equal(gs, skipped) {
				t.Errorf("%s, ignoreOrdering=%v, gRPC %s: learned %v refused %v; JSON learned %v refused %v", tc.name, ignoreOrdering, e.name, named, gs, paths, skipped)
			}
		}
	}
	if paths, skipped := matcher.BodyNoiseFromJSONDiff(`{"f":[1,2,3]}`, `{"f":[3,2,1]}`, nil, true); len(paths) != 0 || !slices.Equal(skipped, []matcher.NoiseSkip{{Path: "f", Reason: matcher.NoiseSkipUnstableOrder}}) {
		t.Errorf("the same values in another order, order ignored, JSON: learned %v refused %v; want f UNSTABLE_ORDER", paths, skipped)
	}
}
