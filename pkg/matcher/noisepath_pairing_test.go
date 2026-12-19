package matcher

import (
	"slices"
	"testing"
)

// keploy/enterprise#4091: list items are paired, not sorted or taken by
// position, and a field drifting inside them is learned by the list's
// index-free key, which names it in every item whatever their order.
func TestBodyNoiseFromJSONDiff_ListItemPairing(t *testing.T) {
	rec := `{"rooms":[{"name":"r1","no":1,"stamp":"t1"},{"name":"r2","no":2,"stamp":"t2"}]}`
	for _, c := range []struct {
		name           string
		act            string
		ignoreOrdering bool
		paths          []string
		skipped        []NoiseSkip
	}{
		// Order is always enforced even when ignoreOrdering=true: reordered
		// arrays report UNSTABLE_ORDER while drifting fields inside paired
		// rooms are still learned.
		{"order ignored, reordered with drifting stamps",
			`{"rooms":[{"name":"r2","no":2,"stamp":"t4"},{"name":"r1","no":1,"stamp":"t3"}]}`, true,
			[]string{"rooms.stamp"}, []NoiseSkip{{Path: "rooms", Reason: NoiseSkipUnstableOrder}}},
		{"order ignored, in order with drifting stamps",
			`{"rooms":[{"name":"r1","no":1,"stamp":"t3"},{"name":"r2","no":2,"stamp":"t4"}]}`, true,
			[]string{"rooms.stamp"}, nil},
		// A room replaced while the other moved: UNSTABLE_ORDER under enforced order.
		{"order ignored, an item replaced",
			`{"rooms":[{"name":"r3","no":3,"stamp":"t5"},{"name":"r1","no":1,"stamp":"t1"}]}`, true,
			nil, []NoiseSkip{{Path: "rooms", Reason: NoiseSkipUnstableOrder}}},
		// Order kept: the reorder is said at the list, and the stamps that
		// drifted inside the paired rooms are learned too.
		{"order kept, reordered with drifting stamps",
			`{"rooms":[{"name":"r2","no":2,"stamp":"t4"},{"name":"r1","no":1,"stamp":"t3"}]}`, false,
			[]string{"rooms.stamp"}, []NoiseSkip{{Path: "rooms", Reason: NoiseSkipUnstableOrder}}},
		// Order kept: a pure reorder is UNSTABLE_ORDER, nothing learned.
		// Before, outside the proven switch, every field of both rooms
		// was learned as noise at their positions.
		{"order kept, a pure reorder",
			`{"rooms":[{"name":"r2","no":2,"stamp":"t2"},{"name":"r1","no":1,"stamp":"t1"}]}`, false,
			nil, []NoiseSkip{{Path: "rooms", Reason: NoiseSkipUnstableOrder}}},
		{"order kept, in order with drifting stamps",
			`{"rooms":[{"name":"r1","no":1,"stamp":"t3"},{"name":"r2","no":2,"stamp":"t4"}]}`, false,
			[]string{"rooms.stamp"}, nil},
		// With order always enforced, items replaced in place walk by position.
		{"order ignored, every item replaced in place",
			`{"rooms":[{"name":"r3","no":3,"stamp":"t5"},{"name":"r4","no":4,"stamp":"t6"}]}`, true,
			[]string{"rooms.name", "rooms.no", "rooms.stamp"}, nil},
		{"order ignored, one item replaced in place",
			`{"rooms":[{"name":"r1","no":1,"stamp":"t1"},{"name":"r4","no":4,"stamp":"t6"}]}`, true,
			[]string{"rooms.name", "rooms.no", "rooms.stamp"}, nil},
	} {
		paths, skipped := BodyNoiseFromJSONDiff(rec, c.act, nil, c.ignoreOrdering)
		if !slices.Equal(paths, c.paths) || !slices.Equal(skipped, c.skipped) {
			t.Errorf("%s: paths %v skipped %v; want %v %v", c.name, paths, skipped, c.paths, c.skipped)
		}
	}
}

// The learned wildcard makes the matcher accept the reordered answer with
// order ignored, and any later count or order of rooms; with order kept it
// still fails on the order alone.
func TestBodyNoiseFromJSONDiff_LearnedListNoiseHolds(t *testing.T) {
	rec := `{"rooms":[{"name":"r1","stamp":"t1"},{"name":"r2","stamp":"t2"}]}`
	act := `{"rooms":[{"name":"r2","stamp":"t4"},{"name":"r1","stamp":"t3"}]}`
	paths, skipped := BodyNoiseFromJSONDiff(rec, act, nil, true)
	if !slices.Equal(paths, []string{"rooms.stamp"}) || !slices.Equal(skipped, []NoiseSkip{{Path: "rooms", Reason: NoiseSkipUnstableOrder}}) {
		t.Fatalf("paths %v skipped %v", paths, skipped)
	}
	noise := map[string][]string{"rooms.stamp": {}}
	diff := func(exp, act string, ignoreOrdering bool) bool {
		e, _ := UnmarshallJSON(exp, nil)
		a, _ := UnmarshallJSON(act, nil)
		res, err := JSONDiffWithNoiseControl(ValidatedJSON{expected: e, actual: a}, noise, ignoreOrdering, nil)
		return err == nil && res.IsExact()
	}
	if !diff(rec, act, true) {
		t.Fatal("order ignored: the learned noise does not excuse the reordered stamps")
	}
	if diff(rec, act, false) {
		t.Fatal("order kept: the reorder passed")
	}
	if !diff(rec, `{"rooms":[{"name":"r1","stamp":"t8"},{"name":"r2","stamp":"t9"}]}`, false) {
		t.Fatal("order kept: the learned noise does not excuse the stamps in order")
	}
}

// With order kept an array of scalars is reordered only when it holds the
// same values: one whose values changed (a window that slid) is learned by
// its key, as it is with order ignored; a pure reorder is UNSTABLE_ORDER.
func TestBodyNoiseFromJSONDiff_ScalarListOrderKept(t *testing.T) {
	for _, c := range []struct {
		name, rec, act string
		paths          []string
		skipped        []NoiseSkip
	}{
		{"a window that slid", `{"ids":[1,2,3]}`, `{"ids":[2,3,4]}`, []string{"ids"}, nil},
		{"a pure reorder", `{"ids":[1,2,3]}`, `{"ids":[3,1,2]}`, nil, []NoiseSkip{{Path: "ids", Reason: NoiseSkipUnstableOrder}}},
		// The values both hold (2, 3) came in another order: a reorder
		// beside a change, refused rather than learned for the whole list.
		{"swapped and changed", `{"ids":[1,2,3]}`, `{"ids":[3,2,9]}`, nil, []NoiseSkip{{Path: "ids", Reason: NoiseSkipUnstableOrder}}},
		{"changed in place", `{"ids":[1,2,3]}`, `{"ids":[1,7,3]}`, []string{"ids"}, nil},
		{"one value shared, moved", `{"ids":["p","x"]}`, `{"ids":["x","q"]}`, []string{"ids"}, nil},
		{"a repeated value swapped", `{"ids":[1,1,2]}`, `{"ids":[2,1,1]}`, nil, []NoiseSkip{{Path: "ids", Reason: NoiseSkipUnstableOrder}}},
	} {
		paths, skipped := BodyNoiseFromJSONDiff(c.rec, c.act, nil, false)
		if !slices.Equal(paths, c.paths) || !slices.Equal(skipped, c.skipped) {
			t.Errorf("%s: paths %v skipped %v; want %v %v", c.name, paths, skipped, c.paths, c.skipped)
		}
	}
}

// Weak pairs, each on one value (r1's name, r2's number), whose other values
// all changed: learning them would excuse the very values that paired the
// rooms, so the next replay would pass a room replaced, and the order
// changed: taken back, the list refused (ORDER_AMBIGUOUS), as the gRPC
// learner refuses it. The same rooms with a steady id each, every name and
// number changed, stand on the ids, and are learned.
func TestBodyNoiseFromJSONDiff_PairsMustStandOnWhatStaysCompared(t *testing.T) {
	rec := `{"rooms":[{"name":"r1","no":1},{"name":"r2","no":2}]}`
	act := `{"rooms":[{"name":"r9","no":2},{"name":"r1","no":8}]}`
	ambiguous := NoiseSkip{Path: "rooms", Reason: NoiseSkipOrderAmbiguous}
	for _, c := range []struct {
		ignoreOrdering bool
		skipped        []NoiseSkip
	}{
		{false, []NoiseSkip{ambiguous, {Path: "rooms", Reason: NoiseSkipUnstableOrder}}},
		{true, []NoiseSkip{ambiguous, {Path: "rooms", Reason: NoiseSkipUnstableOrder}}},
	} {
		paths, skipped := BodyNoiseFromJSONDiff(rec, act, nil, c.ignoreOrdering)
		if len(paths) != 0 || !slices.Equal(skipped, c.skipped) {
			t.Errorf("ignoreOrdering %v: paths %v skipped %v; want none, %v", c.ignoreOrdering, paths, skipped, c.skipped)
		}
	}
	rec = `{"rooms":[{"id":"a","name":"r1","no":1},{"id":"b","name":"r2","no":2}]}`
	act = `{"rooms":[{"id":"b","name":"r9","no":7},{"id":"a","name":"r5","no":8}]}`
	if paths, _ := BodyNoiseFromJSONDiff(rec, act, nil, true); !slices.Equal(paths, []string{"rooms.name", "rooms.no"}) {
		t.Errorf("rooms with steady ids: paths %v; want [rooms.name rooms.no]", paths)
	}
}

// A field of a list's items that changed in some paired items and held in
// others is learned, in order or not, as a top-level field that changed is,
// and as the gRPC learner learns it: in a replay whose every call was
// answered (the recorded build), a value that differs is the app's own
// non-determinism, in one item or in all of them (keploy/enterprise#4091).
func TestBodyNoiseFromJSONDiff_ListFieldChangedInSomeItems(t *testing.T) {
	rec := `{"items":[{"id":1,"name":"a","at":"t1"},{"id":2,"name":"b","at":"t2"},{"id":3,"name":"c","at":"t3"}]}`
	for _, c := range []struct {
		name, act      string
		ignoreOrdering bool
		paths          []string
		skipped        []NoiseSkip
	}{
		{"one item renamed, order ignored", `{"items":[{"id":1,"name":"a","at":"t1"},{"id":2,"name":"B","at":"t2"},{"id":3,"name":"c","at":"t3"}]}`, true,
			[]string{"items.name"}, nil},
		{"one item renamed, order kept", `{"items":[{"id":1,"name":"a","at":"t1"},{"id":2,"name":"B","at":"t2"},{"id":3,"name":"c","at":"t3"}]}`, false,
			[]string{"items.name"}, nil},
		{"one item renamed, reordered, stamps drifted", `{"items":[{"id":3,"name":"c","at":"t6"},{"id":2,"name":"B","at":"t5"},{"id":1,"name":"a","at":"t4"}]}`, true,
			[]string{"items.at", "items.name"}, []NoiseSkip{{Path: "items", Reason: NoiseSkipUnstableOrder}}},
		{"one item renamed, reordered, order kept", `{"items":[{"id":3,"name":"c","at":"t3"},{"id":2,"name":"B","at":"t2"},{"id":1,"name":"a","at":"t1"}]}`, false,
			[]string{"items.name"}, []NoiseSkip{{Path: "items", Reason: NoiseSkipUnstableOrder}}},
		{"every stamp drifted, order kept", `{"items":[{"id":1,"name":"a","at":"t4"},{"id":2,"name":"b","at":"t5"},{"id":3,"name":"c","at":"t6"}]}`, false,
			[]string{"items.at"}, nil},
	} {
		paths, skipped := BodyNoiseFromJSONDiff(rec, c.act, nil, c.ignoreOrdering)
		if !slices.Equal(paths, c.paths) || !slices.Equal(skipped, c.skipped) {
			t.Errorf("%s: paths %v skipped %v; want %v %v", c.name, paths, skipped, c.paths, c.skipped)
		}
	}
}

// A field of a list's items an existing entry holds to a pattern, outside
// it in one item and, in the other, the same value or one the pattern
// allows: the path comes back, for the caller holding the entry to refuse
// as the pattern being too narrow (enterprise's PATTERN_TOO_NARROW), never
// refused as OVER_BROAD (whose remedy no one holds), in order or not (the
// items pair by their ids).
func TestBodyNoiseFromJSONDiff_ListFieldOutsideItsPatternInSomeItems(t *testing.T) {
	rec := `{"items":[{"id":1,"product":{"stock":95}},{"id":2,"product":{"stock":99}}]}`
	for _, c := range []struct{ name, act string }{
		{"held in the other item", `{"items":[{"id":1,"product":{"stock":95}},{"id":2,"product":{"stock":100}}]}`},
		{"inside the pattern in the other item", `{"items":[{"id":1,"product":{"stock":96}},{"id":2,"product":{"stock":100}}]}`},
	} {
		for _, ignoreOrdering := range []bool{false, true} {
			paths, skipped := BodyNoiseFromJSONDiff(rec, c.act, map[string][]string{"product.stock": {"^9[0-9]$"}}, ignoreOrdering)
			if !slices.Equal(paths, []string{"items.product.stock"}) || len(skipped) != 0 {
				t.Errorf("%s, ignoreOrdering %v: paths %v skipped %v; want [items.product.stock]", c.name, ignoreOrdering, paths, skipped)
			}
		}
	}
	// With the pattern allowing the drift where it is, nothing is left.
	if paths, skipped := BodyNoiseFromJSONDiff(rec, `{"items":[{"id":1,"product":{"stock":96}},{"id":2,"product":{"stock":99}}]}`, map[string][]string{"product.stock": {"^9[0-9]$"}}, false); len(paths) != 0 || len(skipped) != 0 {
		t.Errorf("a drift the pattern allows: paths %v skipped %v; want nothing", paths, skipped)
	}
}

// Hotel A's rooms pair by their ids and their stamps all changed; hotel B's
// rooms were all replaced, and pair only on their stamps, which held there.
// A path for the stamps, learned from A, would excuse the only values B's
// rooms paired on, so B's replaced rooms would pass: taken back, and the
// rooms refused (keploy/enterprise#4091 review: a path learned from A
// excused the values B's rooms paired on).
func TestBodyNoiseFromJSONDiff_PairingsStandOnEveryPath(t *testing.T) {
	rec := `{"hotels":[{"h":"A","rooms":[{"id":"a","stamp":"s1"},{"id":"b","stamp":"s2"}]},{"h":"B","rooms":[{"name":"r1","no":1,"stamp":"S1"},{"name":"r2","no":2,"stamp":"S2"}]}]}`
	act := `{"hotels":[{"h":"A","rooms":[{"id":"b","stamp":"s4"},{"id":"a","stamp":"s3"}]},{"h":"B","rooms":[{"name":"r9","no":5,"stamp":"S2"},{"name":"r8","no":6,"stamp":"S1"}]}]}`
	paths, skipped := BodyNoiseFromJSONDiff(rec, act, nil, true)
	if len(paths) != 0 || !slices.Equal(skipped, []NoiseSkip{{Path: "hotels.rooms", Reason: NoiseSkipOrderAmbiguous}, {Path: "hotels.rooms", Reason: NoiseSkipUnstableOrder}}) {
		t.Fatalf("paths %v skipped %v; want none, hotels.rooms ORDER_AMBIGUOUS+UNSTABLE_ORDER", paths, skipped)
	}
}

// pairingsStand takes back the paths inside a paired array whose pairs
// would share nothing compared with them excused, and refuses the array;
// a reorder the paths would hide is taken back too.
func TestPairingsStand(t *testing.T) {
	var e, a interface{}
	parse := func(rec, act string) ([]interface{}, []interface{}) {
		e, _ = UnmarshallJSON(rec, nil)
		a, _ = UnmarshallJSON(act, nil)
		return e.([]interface{}), a.([]interface{})
	}
	walk := func(pa pairedArray) *noiseCandidateWalk {
		return &noiseCandidateWalk{seen: map[string]bool{}, skipSeen: map[NoiseSkip]bool{}, drifted: map[string]bool{}, paired: []pairedArray{pa}}
	}
	// Paired on their stamps alone.
	re, ae := parse(`[{"n":"r1","s":"S1"},{"n":"r2","s":"S2"}]`, `[{"n":"r9","s":"S2"},{"n":"r8","s":"S1"}]`)
	w := walk(pairedArray{key: "rooms", e: re, a: ae, pairing: []int{1, 0}})
	if got := w.pairingsStand([]string{"rooms.s", "x"}); !slices.Equal(got, []string{"x"}) || !slices.Contains(w.skipped, NoiseSkip{Path: "rooms", Reason: NoiseSkipOrderAmbiguous}) {
		t.Errorf("pairs on what the path excuses: kept %v skipped %v; want [x], rooms ORDER_AMBIGUOUS", got, w.skipped)
	}
	w = walk(pairedArray{key: "rooms", e: re, a: ae, pairing: []int{1, 0}})
	if got := w.pairingsStand([]string{"rooms.n"}); !slices.Equal(got, []string{"rooms.n"}) {
		t.Errorf("pairs on what stays compared: kept %v; want [rooms.n]", got)
	}
	// Reordered only in the values the path excuses (two rooms of one
	// name): no longer reordered with it excused.
	re, ae = parse(`[{"n":"a","s":1},{"n":"a","s":2},{"n":"b","s":3}]`, `[{"n":"a","s":2},{"n":"a","s":1},{"n":"b","s":3}]`)
	w = walk(pairedArray{key: "rooms", e: re, a: ae, pairing: []int{1, 0, 2}, reordered: true})
	if got := w.pairingsStand([]string{"rooms.s"}); len(got) != 0 {
		t.Errorf("a reorder the path hides: kept %v; want none", got)
	}
}

// The same rule holds for a field under id keys inside a list's items:
// changed in one item or in every item, it is learned, once, by the
// collapsed spelling.
func TestBodyNoiseFromJSONDiff_IDKeyFieldChangedInSomeItems(t *testing.T) {
	rec := `{"l":[{"n":1,"m":{"0b7e2c1a-4f3d-4a5e-9c2b-1d2e3f4a5b6c":{"s":"a"},"7f1e2d3c-4b5a-4c6d-8e7f-9a0b1c2d3e4f":{"s":"c"}}},{"n":2,"m":{"0b7e2c1a-4f3d-4a5e-9c2b-1d2e3f4a5b6c":{"s":"b"},"7f1e2d3c-4b5a-4c6d-8e7f-9a0b1c2d3e4f":{"s":"d"}}}]}`
	for _, c := range []struct{ name, act string }{
		{"one item changed", `{"l":[{"n":1,"m":{"0b7e2c1a-4f3d-4a5e-9c2b-1d2e3f4a5b6c":{"s":"x"},"7f1e2d3c-4b5a-4c6d-8e7f-9a0b1c2d3e4f":{"s":"y"}}},{"n":2,"m":{"0b7e2c1a-4f3d-4a5e-9c2b-1d2e3f4a5b6c":{"s":"b"},"7f1e2d3c-4b5a-4c6d-8e7f-9a0b1c2d3e4f":{"s":"d"}}}]}`},
		{"every item changed", `{"l":[{"n":1,"m":{"0b7e2c1a-4f3d-4a5e-9c2b-1d2e3f4a5b6c":{"s":"x"},"7f1e2d3c-4b5a-4c6d-8e7f-9a0b1c2d3e4f":{"s":"y"}}},{"n":2,"m":{"0b7e2c1a-4f3d-4a5e-9c2b-1d2e3f4a5b6c":{"s":"z"},"7f1e2d3c-4b5a-4c6d-8e7f-9a0b1c2d3e4f":{"s":"w"}}}]}`},
	} {
		if paths, skipped := BodyNoiseFromJSONDiff(rec, c.act, nil, false); !slices.Equal(paths, []string{"l.m.{id}.s"}) || len(skipped) != 0 {
			t.Errorf("%s: paths %v skipped %v; want [l.m.{id}.s]", c.name, paths, skipped)
		}
	}
}

// Inside a list's items, an inner array the walk leaves unwalked: one that
// held as it stands (order kept), or in another order (order ignored),
// bounds no path learned from another item, while one whose elements no
// pairing tells apart, and whose fields differ there, leaves them
// unknowable there (ORDER_AMBIGUOUS). A scalar array that only moved,
// order ignored, is no difference. The gRPC learner reads each shape alike
// (pkg/matcher/grpc TestScalarListNoiseMatchesJSON).
func TestBodyNoiseFromJSONDiff_UnwalkedInnerArrays(t *testing.T) {
	learned := []string{"r.in.s"}
	for _, c := range []struct {
		name, rec, act string
		ignoreOrdering bool
		paths          []string
		skipped        []NoiseSkip
	}{
		{"held as it stands, order kept",
			`{"r":[{"id":1,"in":[{"s":1},{"s":2}]},{"id":2,"in":[{"s":3},{"s":4}]}]}`,
			`{"r":[{"id":1,"in":[{"s":1},{"s":2}]},{"id":2,"in":[{"s":5},{"s":6}]}]}`, false, learned, nil},
		{"held in another order, order ignored",
			`{"r":[{"id":1,"in":[{"k":1,"s":1},{"k":2,"s":2}]},{"id":2,"in":[{"k":3,"s":3},{"k":4,"s":4}]}]}`,
			`{"r":[{"id":1,"in":[{"k":2,"s":2},{"k":1,"s":1}]},{"id":2,"in":[{"k":3,"s":5},{"k":4,"s":6}]}]}`, true, learned, []NoiseSkip{{Path: "r.in", Reason: NoiseSkipUnstableOrder}}},
		{"a scalar list held whole, order kept",
			`{"r":[{"id":1,"l":[1,2]},{"id":2,"l":[4,5]}]}`,
			`{"r":[{"id":1,"l":[1,3]},{"id":2,"l":[4,5]}]}`, false, []string{"r.l"}, nil},
		{"unpairable beside a list that paired, order ignored",
			`{"r":[{"id":1,"in":[{"s":1},{"s":2}]},{"id":2,"in":[{"k":3,"s":3},{"k":4,"s":4}]}]}`,
			`{"r":[{"id":1,"in":[{"s":7},{"s":8}]},{"id":2,"in":[{"k":3,"s":5},{"k":4,"s":6}]}]}`, true, learned, nil},
		{"unpairable beside a list that paired, order kept",
			`{"r":[{"id":1,"in":[{"k":1,"s":1},{"k":2,"s":2}]},{"id":2,"in":[{"k":3,"s":3},{"k":4,"s":4}]}]}`,
			`{"r":[{"id":1,"in":[{"k":9,"s":9},{"k":1,"s":1}]},{"id":2,"in":[{"k":3,"s":5},{"k":4,"s":6}]}]}`, false, nil,
			[]NoiseSkip{{Path: "r.in", Reason: NoiseSkipUnstableOrder}, {Path: "r.in.s", Reason: NoiseSkipOrderAmbiguous}}},
		// The same number spelled otherwise held there; with order enforced,
		// both items walk positionally.
		{"unpairable, a number spelled otherwise held, order ignored",
			`{"r":[{"id":1,"in":[{"s":1.0,"t":"a"},{"s":1,"t":"b"}]},{"id":2,"in":[{"k":3,"s":3},{"k":4,"s":4}]}]}`,
			`{"r":[{"id":1,"in":[{"s":1,"t":"c"},{"s":1,"t":"d"}]},{"id":2,"in":[{"k":3,"s":5},{"k":4,"s":6}]}]}`, true, []string{"r.in.s", "r.in.t"}, nil},
		{"a scalar list that only moved, order ignored", `{"f":[1,2,3]}`, `{"f":[3,2,1]}`, true, nil, []NoiseSkip{{Path: "f", Reason: NoiseSkipUnstableOrder}}},
	} {
		paths, skipped := BodyNoiseFromJSONDiff(c.rec, c.act, nil, c.ignoreOrdering)
		if !slices.Equal(paths, c.paths) || !slices.Equal(skipped, c.skipped) {
			t.Errorf("%s: learned %v refused %v; want %v %v", c.name, paths, skipped, c.paths, c.skipped)
		}
	}
}
