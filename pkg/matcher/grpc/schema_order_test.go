package grpc

import (
	"slices"
	"testing"

	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// booking is a Booking as protoscope writes it: rooms (2: name 1, number 2,
// stamp 3), stamp 4, tags (5, a map: key 1, value 2), in the order given.
func booking(rooms [][3]string, stamp string, tags [][2]string) string {
	out := "1: {\"bk-1\"}\n"
	for _, r := range rooms {
		out += "2: {\n  1: {\"" + r[0] + "\"}\n  2: " + r[1] + "\n  3: {\"" + r[2] + "\"}\n}\n"
	}
	out += "4: {\"" + stamp + "\"}\n"
	for _, t := range tags {
		out += "5: {\n  1: {\"" + t[0] + "\"}\n  2: {\"" + t[1] + "\"}\n}\n"
	}
	return out
}

var (
	bookedRooms   = [][3]string{{"room 1", "1", "r1-a"}, {"room 2", "2", "r2-a"}}
	bookedTags    = [][2]string{{"a", "1"}, {"b", "2"}}
	reversedTags  = [][2]string{{"b", "2"}, {"a", "1"}}
	reorderedRoom = [][3]string{{"room 2", "2", "r2-a"}, {"room 1", "1", "r1-a"}}
)

// keploy/enterprise#4091: a repeated field is compared as test.ignoreOrdering
// says, the recorded schema read or not (the user's ordering contract holds
// with protos as without): in any order when it is on (keploy's default), in
// order when it is off. A map's entries (WithUnorderedFields, which the
// schema tells) compare in any order either way.
func TestMatch_RepeatedOrderFollowsIgnoreOrdering(t *testing.T) {
	rec := booking(bookedRooms, "t1", bookedTags)
	schema := []MatchOption{WithUnorderedFields([]string{"5"})}
	for _, c := range []struct {
		name           string
		act            string
		ignoreOrdering bool
		opts           []MatchOption
		pass           bool
	}{
		{"schema: a map's entries in another order, order kept", booking(bookedRooms, "t1", reversedTags), false, schema, true},
		{"schema: a list in another order, order ignored", booking(reorderedRoom, "t1", bookedTags), true, schema, true},
		{"schema: a list in another order, order kept", booking(reorderedRoom, "t1", bookedTags), false, schema, false},
		{"no schema: a list in another order, order ignored", booking(reorderedRoom, "t1", bookedTags), true, nil, true},
		{"no schema: a list in another order, order kept", booking(reorderedRoom, "t1", bookedTags), false, nil, false},
		{"no schema: a map in another order, order ignored", booking(bookedRooms, "t1", reversedTags), true, nil, true},
	} {
		pass, _ := Match(grpcTestCase(rec, nil), grpcActual(c.act), map[string]map[string][]string{}, c.ignoreOrdering, zap.NewNop(), false, c.opts...)
		if pass != c.pass {
			t.Errorf("%s: pass %v, want %v", c.name, pass, c.pass)
		}
	}
}

// Read with the recorded schema (WithPackedFieldSet), a repeated scalar
// compares as its elements however it was packed: packed on one side and
// written one element per line on the other (both the same list to a
// parser) passes; its elements in another order pass with order ignored,
// as a JSON array's, and fail with order kept, packed or not.
func TestMatch_PackedListOrder(t *testing.T) {
	opts := []MatchOption{WithPackedFieldSet(map[string]models.GrpcFieldShape{"3": {Kind: models.GrpcFieldScalar, Repeated: true}})}
	rec := "1: 7\n3: {`010203`}"
	for _, c := range []struct {
		name, act     string
		ignored, kept bool
	}{
		{"packed as recorded", "1: 7\n3: {`010203`}", true, true},
		{"one element per line", "1: 7\n3: 1\n3: 2\n3: 3", true, true},
		{"split into two records", "1: 7\n3: {`01`}\n3: {`0203`}", true, true},
		{"reordered, packed", "1: 7\n3: {`030201`}", true, false},
		{"reordered, one element per line", "1: 7\n3: 3\n3: 2\n3: 1", true, false},
		{"a value changed", "1: 7\n3: {`010209`}", false, false},
	} {
		for _, ignoreOrdering := range []bool{true, false} {
			want := c.kept
			if ignoreOrdering {
				want = c.ignored
			}
			pass, _ := Match(grpcTestCase(rec, nil), grpcActual(c.act), map[string]map[string][]string{}, ignoreOrdering, zap.NewNop(), false, opts...)
			if pass != want {
				t.Errorf("%s (ignoreOrdering %v): pass %v, want %v", c.name, ignoreOrdering, pass, want)
			}
		}
	}
}

// The G9 shape: rooms reordered, each room's stamp drifted, the body's stamp
// drifted, the map's entries reversed, read with the recorded schema.
//   - Order ignored (keploy's default): the rooms pair whatever their order,
//     and the learner learns each room's stamp for every room (2.3) and the
//     stamp (4), refusing nothing; nothing on the map. Learned, the noise
//     passes the rooms in any order.
//   - Order kept: the learner learns the same and says the rooms' order
//     changed (2 UNSTABLE_ORDER); learned, the noise passes the rooms in
//     order, and the order alone still fails.
func TestNoiseFieldPaths_ListItemsPairByIgnoreOrdering(t *testing.T) {
	rec := booking(bookedRooms, "t1", bookedTags)
	act := booking([][3]string{{"room 2", "2", "r2-b"}, {"room 1", "1", "r1-b"}}, "t2", reversedTags)
	inOrder := booking([][3]string{{"room 1", "1", "r1-c"}, {"room 2", "2", "r2-c"}}, "t3", reversedTags)
	opts := []MatchOption{WithUnorderedFields([]string{"5"})}
	shapes := &models.GrpcDecodeInfo{FieldShapes: map[string]models.GrpcFieldShape{}, OpaqueFieldNumbers: []string{"5"}, OpaqueFieldsComplete: true}
	for _, c := range []struct {
		ignoreOrdering bool
		skipped        []matcher.NoiseSkip
		reorderedPass  bool
	}{
		{true, nil, true},
		{false, []matcher.NoiseSkip{{Path: "2", Reason: matcher.NoiseSkipUnstableOrder}}, false},
	} {
		pass, res := Match(grpcTestCase(rec, nil), grpcActual(act), map[string]map[string][]string{}, c.ignoreOrdering, zap.NewNop(), false, opts...)
		if pass {
			t.Fatalf("ignoreOrdering %v: the drifted stamps passed", c.ignoreOrdering)
		}
		res.GrpcDecode = shapes
		paths, skipped, why, _ := NoiseFieldPaths(*res, c.ignoreOrdering)
		if why != "" || !slices.Equal(paths, []string{"2.3", "4"}) || !slices.Equal(skipped, c.skipped) {
			t.Fatalf("ignoreOrdering %v: paths %v skipped %v why %q; want [2.3 4], %v", c.ignoreOrdering, paths, skipped, why, c.skipped)
		}
		tc := grpcTestCase(rec, map[string][]string{"body.2.3": {}, "body.4": {}})
		if pass, res := Match(tc, grpcActual(act), map[string]map[string][]string{}, c.ignoreOrdering, zap.NewNop(), false, opts...); pass != c.reorderedPass {
			t.Fatalf("ignoreOrdering %v: with the learned noise the reordered rooms pass %v, want %v: %+v", c.ignoreOrdering, pass, c.reorderedPass, res.BodyResult)
		}
		if pass, res := Match(tc, grpcActual(inOrder), map[string]map[string][]string{}, c.ignoreOrdering, zap.NewNop(), false, opts...); !pass {
			t.Fatalf("ignoreOrdering %v: the learned noise does not excuse the stamps of rooms in order: %+v", c.ignoreOrdering, res.BodyResult)
		}
	}
}

// A pure reorder of a repeated field is no difference with order ignored,
// and the field's order changing alone with order kept; a pure reorder of a
// map is nothing either way.
func TestNoiseFieldPaths_PureReorder(t *testing.T) {
	rec := booking(bookedRooms, "t1", bookedTags)
	act := booking(reorderedRoom, "t1", reversedTags)
	opts := []MatchOption{WithUnorderedFields([]string{"5"})}
	if pass, res := Match(grpcTestCase(rec, nil), grpcActual(act), map[string]map[string][]string{}, true, zap.NewNop(), false, opts...); !pass {
		t.Fatalf("order ignored, a pure reorder failed: %+v", res.BodyResult)
	}
	_, res := Match(grpcTestCase(rec, nil), grpcActual(act), map[string]map[string][]string{}, false, zap.NewNop(), false, opts...)
	res.GrpcDecode = &models.GrpcDecodeInfo{FieldShapes: map[string]models.GrpcFieldShape{}, OpaqueFieldNumbers: []string{"5"}, OpaqueFieldsComplete: true}
	paths, skipped, why, _ := NoiseFieldPaths(*res, false)
	if why != "" || len(paths) != 0 || !slices.Equal(skipped, []matcher.NoiseSkip{{Path: "2", Reason: matcher.NoiseSkipUnstableOrder}}) {
		t.Fatalf("order kept: paths %v skipped %v why %q; want 2 UNSTABLE_ORDER alone", paths, skipped, why)
	}
}

// Elements replaced in place share nothing with what they replaced: order
// ignored (positions no evidence, the matcher having compared a sorted
// copy) no pairing tells which became which, and nothing inside is learned.
// Weak pairs, each on one value the learned noise would excuse, are never
// learned: pairsStandOnWhatStaysCompared takes back any path that would
// leave a pairing standing on nothing compared, and refuses the list
// (ORDER_AMBIGUOUS).
func TestProtoscopeNoisePaths_PairsMustStand(t *testing.T) {
	room := func(name, number string) string { return "2: {\n  1: {\"" + name + "\"}\n  2: " + number + "\n}\n" }
	rec := room("r1", "1") + room("r2", "2")
	for _, c := range []struct {
		name           string
		act            string
		ignoreOrdering bool
		skipped        []matcher.NoiseSkip
	}{
		{"every room replaced in place, order ignored", room("r3", "3") + room("r4", "4"), true,
			[]matcher.NoiseSkip{{Path: "2", Reason: matcher.NoiseSkipOrderAmbiguous}}},
		// Weak pairs: each field drifted in one pair and held in the
		// other. Learned, 2.1 and 2.2 would excuse the very values that
		// paired the rooms (r1's name, r2's number), so a room replaced
		// would pass: taken back, the list refused.
		{"weak pairs, order kept", room("r9", "2") + room("r1", "8"), false,
			[]matcher.NoiseSkip{{Path: "2", Reason: matcher.NoiseSkipOrderAmbiguous}, {Path: "2", Reason: matcher.NoiseSkipUnstableOrder}}},
		{"weak pairs, order ignored", room("r9", "2") + room("r1", "8"), true,
			[]matcher.NoiseSkip{{Path: "2", Reason: matcher.NoiseSkipOrderAmbiguous}}},
	} {
		paths, skipped := ProtoscopeNoisePaths(rec, c.act, c.ignoreOrdering)
		if len(paths) != 0 || !slices.Equal(skipped, c.skipped) {
			t.Errorf("%s: paths %v skipped %v; want none, %v", c.name, paths, skipped, c.skipped)
		}
	}
	// Order kept, rooms replaced in place are compared by position, as the
	// matcher compared them: their fields drifted there.
	if paths, skipped := ProtoscopeNoisePaths(rec, room("r3", "3")+room("r4", "4"), false); !slices.Equal(paths, []string{"2.1", "2.2"}) || len(skipped) != 0 {
		t.Errorf("every room replaced in place, order kept: paths %v skipped %v; want [2.1 2.2]", paths, skipped)
	}
}

// pairsStandOnWhatStaysCompared takes back the paths inside a paired list
// whose pairs would share nothing compared with them excused, refusing the
// list.
func TestPairsStandOnWhatStaysCompared(t *testing.T) {
	exp, act, ok := protoscopeFieldsOfBoth("2: {\n  1: {\"r1\"}\n  2: 1\n}\n2: {\n  1: {\"r2\"}\n  2: 2\n}", "2: {\n  1: {\"r1\"}\n  2: 8\n}\n2: {\n  1: {\"r9\"}\n  2: 2\n}", nil)
	if !ok {
		t.Fatal("bodies not read")
	}
	lists := map[string]string{"2": "2"}
	paths, skipped := pairsStandOnWhatStaysCompared(exp, act, act, nil, nil, lists, nil, []string{"2.1", "2.2", "4"}, nil)
	if !slices.Equal(paths, []string{"4"}) || !slices.Equal(skipped, []matcher.NoiseSkip{{Path: "2", Reason: matcher.NoiseSkipOrderAmbiguous}}) {
		t.Fatalf("paths %v skipped %v; want [4], 2 ORDER_AMBIGUOUS", paths, skipped)
	}
	// Pairs that still share a name with the numbers excused: kept.
	exp, act, _ = protoscopeFieldsOfBoth("2: {\n  1: {\"r1\"}\n  2: 1\n}\n2: {\n  1: {\"r2\"}\n  2: 2\n}", "2: {\n  1: {\"r1\"}\n  2: 8\n}\n2: {\n  1: {\"r2\"}\n  2: 9\n}", nil)
	if paths, skipped := pairsStandOnWhatStaysCompared(exp, act, act, nil, nil, lists, nil, []string{"2.2"}, nil); !slices.Equal(paths, []string{"2.2"}) || len(skipped) != 0 {
		t.Fatalf("paths %v skipped %v; want [2.2] kept", paths, skipped)
	}
	// Compared in order, a list that came back reordered only in the
	// values the path excuses (the numbers of two rooms of one name) is no
	// longer reordered with them excused: the path would pass the reorder,
	// so it is taken back, as the JSON learner takes it back. Not reordered,
	// the same path stands.
	rooms := "2: {\n  1: {\"a\"}\n  2: 1\n}\n2: {\n  1: {\"a\"}\n  2: 2\n}\n2: {\n  1: {\"b\"}\n  2: 3\n}"
	swapped := "2: {\n  1: {\"a\"}\n  2: 2\n}\n2: {\n  1: {\"a\"}\n  2: 1\n}\n2: {\n  1: {\"b\"}\n  2: 3\n}"
	exp, paired, _ := protoscopeFieldsOfBoth(rooms, rooms, nil)
	_, live, _ := protoscopeFieldsOfBoth(rooms, swapped, nil)
	if paths, skipped := pairsStandOnWhatStaysCompared(exp, paired, live, nil, nil, lists, lists, []string{"2.2"}, nil); len(paths) != 0 || !slices.Equal(skipped, []matcher.NoiseSkip{{Path: "2", Reason: matcher.NoiseSkipOrderAmbiguous}}) {
		t.Fatalf("a reorder the path excuses: paths %v skipped %v; want none, 2 ORDER_AMBIGUOUS", paths, skipped)
	}
	if paths, skipped := pairsStandOnWhatStaysCompared(exp, paired, live, nil, nil, lists, nil, []string{"2.2"}, nil); !slices.Equal(paths, []string{"2.2"}) || len(skipped) != 0 {
		t.Fatalf("not reordered: paths %v skipped %v; want [2.2] kept", paths, skipped)
	}
}

// Read with the schema, order kept (ignoreOrdering false), a list of scalars whose values slid is
// no reorder, as a JSON array of scalars: learned by its path, packed or
// not; the same values in another order are UNSTABLE_ORDER.
func TestProtoscopeNoisePaths_ScalarListSlidWithSchema(t *testing.T) {
	shapes := map[string]models.GrpcFieldShape{"5": {Kind: models.GrpcFieldScalar, Repeated: true}}
	for _, c := range []struct {
		name, rec, act string
		paths          []string
		skipped        []matcher.NoiseSkip
	}{
		{"unpacked, slid", "5: 1\n5: 2\n5: 3", "5: 2\n5: 3\n5: 4", []string{"5"}, nil},
		{"packed, slid", "5: {`010203`}", "5: {`020304`}", []string{"5"}, nil},
		{"unpacked, reordered", "5: 1\n5: 2\n5: 3", "5: 3\n5: 1\n5: 2", nil, []matcher.NoiseSkip{{Path: "5", Reason: matcher.NoiseSkipUnstableOrder}}},
		{"packed, reordered", "5: {`010203`}", "5: {`030102`}", nil, []matcher.NoiseSkip{{Path: "5", Reason: matcher.NoiseSkipUnstableOrder}}},
		// Swapped beside a changed value: the shared values (2, 3) came in
		// another order.
		{"unpacked, swapped and changed", "5: 1\n5: 2\n5: 3", "5: 3\n5: 2\n5: 9", nil, []matcher.NoiseSkip{{Path: "5", Reason: matcher.NoiseSkipUnstableOrder}}},
		{"packed, swapped and changed", "5: {`010203`}", "5: {`030209`}", nil, []matcher.NoiseSkip{{Path: "5", Reason: matcher.NoiseSkipUnstableOrder}}},
		{"unpacked, slid by two", "5: 1\n5: 2\n5: 3", "5: 3\n5: 4\n5: 5", []string{"5"}, nil},
	} {
		paths, skipped := protoscopeNoisePathsWith(c.rec, c.act, shapes, nil, false)
		if !slices.Equal(paths, c.paths) || !slices.Equal(skipped, c.skipped) {
			t.Errorf("%s: paths %v skipped %v; want %v %v", c.name, paths, skipped, c.paths, c.skipped)
		}
	}
}

// The learner reads a difference with the ignoreOrdering the matcher
// compared with. Order ignored, the matcher compares a sorted copy of each
// side; when the drift itself reorders that copy (each room's stamp, field
// 1, sorts before its name), the learner must still pair the rooms by what
// they hold and say no order: told order kept instead, it would refuse the
// drift as the list's order changing.
func TestNoiseFieldPaths_DriftThatResortsTheList(t *testing.T) {
	room := func(stamp, name string) string { return "2: {\n  1: {\"" + stamp + "\"}\n  2: {\"" + name + "\"}\n}\n" }
	rec := room("t5", "a") + room("t9", "b")
	act := room("t8", "a") + room("t2", "b")
	pass, res := Match(grpcTestCase(rec, nil), grpcActual(act), map[string]map[string][]string{}, true, zap.NewNop(), false)
	if pass {
		t.Fatal("the drifted stamps passed")
	}
	paths, skipped, why, _ := NoiseFieldPaths(*res, true)
	if why != "" || !slices.Equal(paths, []string{"2.1"}) || len(skipped) != 0 {
		t.Fatalf("order ignored: paths %v skipped %v why %q; want [2.1], nothing refused", paths, skipped, why)
	}
}
