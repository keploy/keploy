package grpc

import (
	"slices"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/matcher/protobuf"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// A learned path whose first field the recorded message does not carry, that
// reaches an unknown field, or that steps past a map, Struct or Any (a key,
// not a field) cannot be translated by the replay. The opaque field itself
// can.
func TestTranslatablePaths(t *testing.T) {
	kept, dropped := TranslatablePaths(
		[]string{"servedAt", "order.total", "added", "order.#7", "labels", "labels.region", "order.Meta.k", "order.metadata"},
		`{"servedAt":1,"order":{"total":2,"meta":{"k":1},"metadata":"x"},"labels":{"region":"eu"}}`,
		[]string{"labels", "order.meta"}, true)
	if strings.Join(kept, ",") != "servedAt,order.total,labels,order.metadata" || strings.Join(dropped, ",") != "added,order.#7,labels.region,order.Meta.k" {
		t.Fatalf("kept %v dropped %v", kept, dropped)
	}
	// An incomplete list (a recursive schema): only top-level fields, which
	// can step past nothing.
	kept, dropped = TranslatablePaths([]string{"servedAt", "order.total"}, `{"servedAt":1,"order":{"total":2}}`, nil, false)
	if strings.Join(kept, ",") != "servedAt" || strings.Join(dropped, ",") != "order.total" {
		t.Fatalf("incomplete: kept %v dropped %v", kept, dropped)
	}
}

func TestNoiseBodies(t *testing.T) {
	decoded := &models.GrpcDecodeInfo{Expected: "release:a:1", Actual: "release:a:1", ExpectedJSON: `{"ts":1}`, ActualJSON: `{"ts":2}`}
	// A message's own length row differs with nearly every body change: it
	// is no message count.
	one := []models.BodyResult{{Type: models.GrpcLength, Expected: "3", Actual: "4"}, {Type: models.GrpcData}}
	for _, c := range []struct {
		name   string
		r      models.Result
		reason models.NoiseFailureReason
	}{
		{"decoded with one schema", models.Result{BodyResult: one, GrpcDecode: decoded}, ""},
		{"a stream", models.Result{BodyResult: []models.BodyResult{{Type: models.GrpcData}, {Type: models.GrpcData}}, GrpcDecode: decoded}, models.NoiseFailureUnresolved},
		{"not decoded", models.Result{BodyResult: one}, models.NoiseFailureNonJSONBody},
		{"two schemas", models.Result{BodyResult: one, GrpcDecode: &models.GrpcDecodeInfo{Expected: "release:a:1", Actual: "release:a:2", ExpectedJSON: "{}", ActualJSON: "{}"}}, models.NoiseFailureUnresolved},
		{"no schema named on either side", models.Result{BodyResult: one, GrpcDecode: &models.GrpcDecodeInfo{ExpectedJSON: "{}", ActualJSON: "{}"}}, models.NoiseFailureUnresolved},
		{"only the recorded side decoded", models.Result{BodyResult: one, GrpcDecode: &models.GrpcDecodeInfo{Expected: "release:a:1", Actual: "release:a:1", ExpectedJSON: "{}"}}, models.NoiseFailureNonJSONBody},
		{"only the replayed side decoded", models.Result{BodyResult: one, GrpcDecode: &models.GrpcDecodeInfo{Expected: "release:a:1", Actual: "release:a:1", ActualJSON: "{}"}}, models.NoiseFailureNonJSONBody},
		{"a decode that failed", models.Result{BodyResult: one, GrpcDecode: &models.GrpcDecodeInfo{Expected: "release:a:1", Actual: "release:a:1", Note: "could not decode"}}, models.NoiseFailureNonJSONBody},
		{"a count that differs", models.Result{BodyResult: []models.BodyResult{{Type: models.GrpcLength, Expected: "2 message(s)", Actual: "1 message(s)"}, {Type: models.GrpcData}}, GrpcDecode: decoded}, models.NoiseFailureUnresolved},
		{"a count noise excused", models.Result{BodyResult: []models.BodyResult{{Normal: true, Type: models.GrpcLength, Expected: "2 message(s)", Actual: "1 message(s)"}, {Type: models.GrpcData}}, GrpcDecode: decoded}, ""},
		{"assertions replaced the comparison", models.Result{BodyResult: []models.BodyResult{{Type: models.GrpcData, NotCompared: true}}, GrpcDecode: decoded}, models.NoiseFailureUnresolved},
		{"assertions replaced the comparison, no schema", models.Result{BodyResult: []models.BodyResult{{Type: models.GrpcData, NotCompared: true}}}, models.NoiseFailureUnresolved},
	} {
		t.Run(c.name, func(t *testing.T) {
			exp, act, why, reason := NoiseBodies(c.r)
			if reason != c.reason {
				t.Fatalf("reason = %q (%s), want %q", reason, why, c.reason)
			}
			if c.reason == "" && (exp != `{"ts":1}` || act != `{"ts":2}`) {
				t.Fatalf("bodies %q %q", exp, act)
			}
			if c.reason != "" && why == "" {
				t.Fatal("a refusal says no why")
			}
		})
	}
}

// A failed result's body difference is learned by field number, decoded or
// not: the drifting nested id of a one-message response is "5.9".
func TestNoiseFieldPaths(t *testing.T) {
	rec, live := createdBody("3f6c1d2e-8b4a-4c7e-9d15-a2b3c4d5e6f7"), createdBody("b7e2f9a1-5c3d-4e8f-a6b0-1d2c3e4f5a6b")
	_, res := Match(grpcTestCase(rec, nil), grpcActual(live), map[string]map[string][]string{}, false, zap.NewNop(), false)
	for _, decode := range []*models.GrpcDecodeInfo{nil, {Expected: "local", Actual: "local", ExpectedJSON: `{"id":"a"}`, ActualJSON: `{"id":"b"}`}} {
		res.GrpcDecode = decode
		paths, skipped, why, _ := NoiseFieldPaths(*res, false)
		if !slices.Equal(paths, []string{"5.9"}) || len(skipped) != 0 || why != "" {
			t.Fatalf("decoded %v: paths %v skipped %v why %q; want [5.9]", decode != nil, paths, skipped, why)
		}
	}
	// A schema that says field 5 is a map (or a Struct, an Any): 5.9 steps
	// past it into its entries, which a path does not name.
	res.GrpcDecode = &models.GrpcDecodeInfo{OpaqueFieldNumbers: []string{"5"}}
	if paths, skipped, _, _ := NoiseFieldPaths(*res, false); len(paths) != 0 || len(skipped) != 1 || skipped[0] != (matcher.NoiseSkip{Path: "5.9", Reason: matcher.NoiseSkipUnrepresentable}) {
		t.Fatalf("past a map: paths %v skipped %v", paths, skipped)
	}
	// A map's entries (sorted by the matcher even with order kept) have no
	// order to have changed: refused as what drifted in them, never as a
	// reorder.
	_, mapRes := Match(grpcTestCase("4: {\n  1: {\"a\"}\n  2: 2\n}\n4: {\n  1: {\"b\"}\n  2: 1\n}", nil),
		grpcActual("4: {\n  1: {\"a\"}\n  2: 1\n}\n4: {\n  1: {\"c\"}\n  2: 2\n}"), map[string]map[string][]string{}, false, zap.NewNop(), false)
	mapRes.GrpcDecode = &models.GrpcDecodeInfo{OpaqueFieldNumbers: []string{"4"}}
	if _, skipped, _, _ := NoiseFieldPaths(*mapRes, false); len(skipped) == 0 || slices.ContainsFunc(skipped, func(s matcher.NoiseSkip) bool { return s.Reason == matcher.NoiseSkipUnstableOrder }) {
		t.Fatalf("a map's entries: skipped %v; want no UNSTABLE_ORDER", skipped)
	}
	res.GrpcDecode = &models.GrpcDecodeInfo{OpaqueFieldNumbers: []string{"5.9", "59"}}
	if paths, _, _, _ := NoiseFieldPaths(*res, false); !slices.Equal(paths, []string{"5.9"}) {
		t.Fatalf("the opaque field itself, or another: paths %v, want [5.9]", paths)
	}
	// A schema walk cut short may not have reached a map 5.9 steps past: a
	// path past the top level is refused; a whole walk, or none, learns it.
	res.GrpcDecode = &models.GrpcDecodeInfo{FieldShapes: map[string]models.GrpcFieldShape{}}
	if paths, skipped, _, _ := NoiseFieldPaths(*res, false); len(paths) != 0 || len(skipped) != 1 || skipped[0] != (matcher.NoiseSkip{Path: "5.9", Reason: matcher.NoiseSkipUnrepresentable}) {
		t.Fatalf("a walk cut short: paths %v skipped %v", paths, skipped)
	}
	res.GrpcDecode.OpaqueFieldsComplete = true
	if paths, _, _, _ := NoiseFieldPaths(*res, false); !slices.Equal(paths, []string{"5.9"}) {
		t.Fatalf("a whole walk: paths %v, want [5.9]", paths)
	}
}

// What no body noise answers is refused whole, with its reason.
func TestNoiseFieldPathsRefuses(t *testing.T) {
	row := func(exp, act string) models.BodyResult {
		return models.BodyResult{Type: models.GrpcData, Expected: exp, Actual: act}
	}
	for _, tc := range []struct {
		name string
		rows []models.BodyResult
		why  string
	}{
		{"a stream", []models.BodyResult{row("1: 7", "1: 8"), row("1: 7", "1: 7")}, "stream of 2 messages"},
		{"a message count", []models.BodyResult{row("1: 7", "1: 8"), {Type: models.GrpcLength, Expected: "1" + messageCountUnit, Actual: "2" + messageCountUnit}}, "a count no body noise excuses"},
		{"assertions", []models.BodyResult{{Type: models.GrpcData, NotCompared: true}}, "assertions replaced the comparison"},
	} {
		paths, _, why, reason := NoiseFieldPaths(models.Result{BodyResult: tc.rows}, false)
		if len(paths) != 0 || !strings.Contains(why, tc.why) || reason != models.NoiseFailureUnresolved {
			t.Fatalf("%s: paths %v why %q reason %q", tc.name, paths, why, reason)
		}
	}
	// A structural change is a skipped difference, not a path.
	paths, skipped, why, _ := NoiseFieldPaths(models.Result{BodyResult: []models.BodyResult{row("1: 7", "1: 7\n2: 3")}}, false)
	if len(paths) != 0 || why != "" || len(skipped) != 1 || skipped[0].Reason != matcher.NoiseSkipStructural {
		t.Fatalf("added field: paths %v skipped %v why %q", paths, skipped, why)
	}
	// Nothing differs: nothing to learn, nothing refused.
	if paths, skipped, why, _ := NoiseFieldPaths(models.Result{BodyResult: []models.BodyResult{{Type: models.GrpcData, Normal: true}}}, false); paths != nil || skipped != nil || why != "" {
		t.Fatalf("equal: %v %v %q", paths, skipped, why)
	}
}

// Rule 4: with the recorded schema, the same rules hold, the schema settling
// what protoscope alone cannot: a proto3 default left out is a changed value,
// a string or bytes field is one whatever its bytes read as. What it cannot
// settle (a count, a message's shape) stays refused.
func TestNoiseFieldPathsWithTheRecordedSchema(t *testing.T) {
	result := func(exp, act string, shapes map[string]models.GrpcFieldShape) models.Result {
		return models.Result{
			BodyResult: []models.BodyResult{{Type: models.GrpcData, Expected: exp, Actual: act}},
			GrpcDecode: &models.GrpcDecodeInfo{FieldShapes: shapes},
		}
	}
	implicit := map[string]models.GrpcFieldShape{"2": {Kind: models.GrpcFieldScalar, ImplicitPresence: true}}
	str := map[string]models.GrpcFieldShape{"2": {Kind: models.GrpcFieldString, ImplicitPresence: true}}
	byt := map[string]models.GrpcFieldShape{"2": {Kind: models.GrpcFieldBytes, ImplicitPresence: true}}
	msg := map[string]models.GrpcFieldShape{"2": {Kind: models.GrpcFieldMessage}}
	repeated := map[string]models.GrpcFieldShape{"2": {Kind: models.GrpcFieldScalar}}
	for _, r := range []struct {
		name     string
		exp, act string
		shapes   map[string]models.GrpcFieldShape
		paths    []string
		skipped  []matcher.NoiseSkip
		noSchema bool // learned with no schema too (rule B)
	}{
		{"a default left out, now set", "1: 7", "1: 7\n2: 5", implicit, []string{"2"}, nil, false},
		{"set, now the default", "1: 7\n2: 5", "1: 7", implicit, []string{"2"}, nil, false},
		{"a field with presence added", "1: 7", "1: 7\n2: 5", repeated, nil, []matcher.NoiseSkip{{Path: "2", Reason: matcher.NoiseSkipStructural}}, false},
		// Both sides parse as messages: only the schema says it is a string.
		{"a string read as two messages", "2: {1: 5}", "2: {1: 6\n3: 1}", str, []string{"2"}, nil, false},
		{"a string read as a message", "2: {1: 5}", "2: {\"hi\"}", str, []string{"2"}, nil, true},
		{"bytes, text then hex", "2: {\"abc\"}", "2: {`ff00`}", byt, []string{"2"}, nil, true},
		// The schema says message: one side being no message is a changed
		// schema, whatever protoscope alone would read.
		{"a message, now a string", "2: {1: 5}", "2: {\"hi\"}", msg, nil, []matcher.NoiseSkip{{Path: "2", Reason: matcher.NoiseSkipStructural}}, true},
		{"a repeated field longer", "2: 1", "2: 1\n2: 2", repeated, nil, []matcher.NoiseSkip{{Path: "2", Reason: matcher.NoiseSkipArrayLength}}, false},
	} {
		paths, skipped, why, _ := NoiseFieldPaths(result(r.exp, r.act, r.shapes), false)
		if !slices.Equal(paths, r.paths) || !slices.Equal(skipped, r.skipped) || why != "" {
			t.Errorf("%s: paths %v skipped %v why %q; want %v %v", r.name, paths, skipped, why, r.paths, r.skipped)
		}
		// Without the schema, only what rule B settles is learned.
		// (Learned: a path and nothing refused, so the case can pass.)
		if paths, skipped, _, _ := NoiseFieldPaths(result(r.exp, r.act, nil), false); (len(paths) != 0 && len(skipped) == 0) != r.noSchema {
			t.Errorf("%s with no schema: learned %v, refused %v; want learned %v", r.name, paths, skipped, r.noSchema)
		}
	}
}

// With the recorded schema saying a field is a repeated scalar, its packed
// list holding more or fewer elements is a count no noise excuses; the same
// count with other values is a value that drifted.
func TestNoiseFieldPathsPackedList(t *testing.T) {
	result := func(exp, act string, shape models.GrpcFieldShape) models.Result {
		return models.Result{
			BodyResult: []models.BodyResult{{Type: models.GrpcData, Expected: exp, Actual: act}},
			GrpcDecode: &models.GrpcDecodeInfo{FieldShapes: map[string]models.GrpcFieldShape{"2": shape}, OpaqueFieldsComplete: true},
		}
	}
	varints := models.GrpcFieldShape{Kind: models.GrpcFieldScalar, Repeated: true}
	fixed := models.GrpcFieldShape{Kind: models.GrpcFieldScalar, Repeated: true, Width: 4}
	for _, r := range []struct {
		name     string
		exp, act string
		shape    models.GrpcFieldShape
		learned  bool
	}{
		{"varints, one more", "1: 7\n2: {`0102`}", "1: 7\n2: {`010203`}", varints, false},
		{"varints, one fewer (a two-byte varint and one, now one)", "1: 7\n2: {`810102`}", "1: 7\n2: {`8102`}", varints, false},
		{"varints, a two-byte one now one byte", "1: 7\n2: {`8101`}", "1: 7\n2: {`01`}", varints, true},
		{"varints, other values", "1: 7\n2: {`0102`}", "1: 7\n2: {`0103`}", varints, true},
		{"fixed32s, one more", "1: 7\n2: {`01000000`}", "1: 7\n2: {`0100000002000000`}", fixed, false},
		{"fixed32s, other values", "1: 7\n2: {`01000000`}", "1: 7\n2: {`02000000`}", fixed, true},
		{"varints, none then two", "1: 7\n2: {}", "1: 7\n2: {`0102`}", varints, false},
		{"varints read as a message, one more", "1: 7\n2: {\n  1: 1\n}", "1: 7\n2: {\n  1: 1\n  1: 2\n}", varints, false},
		{"varints read as a message, other values", "1: 7\n2: {\n  1: 1\n}", "1: 7\n2: {\n  1: 2\n}", varints, true},
		{"bytes, longer", "1: 7\n2: {`0102`}", "1: 7\n2: {`010203`}", models.GrpcFieldShape{Kind: models.GrpcFieldBytes}, true},
	} {
		paths, skipped, _, _ := NoiseFieldPaths(result(r.exp, r.act, r.shape), false)
		if got := slices.Equal(paths, []string{"2"}) && len(skipped) == 0; got != r.learned {
			t.Errorf("%s: paths %v skipped %v; learned %v, want %v", r.name, paths, skipped, got, r.learned)
		}
		if !r.learned && (len(skipped) != 1 || skipped[0] != (matcher.NoiseSkip{Path: "2", Reason: matcher.NoiseSkipArrayLength})) {
			t.Errorf("%s: skipped %v; want 2 ARRAY_LENGTH", r.name, skipped)
		}
	}
}

// With the recorded schema saying a field is a bool, another varint of the
// same truth (1, then 2: true both) is no changed value, so no noise.
func TestNoiseFieldPathsBoolOfTheSameTruth(t *testing.T) {
	result := func(exp, act string) models.Result {
		return models.Result{
			BodyResult: []models.BodyResult{{Type: models.GrpcData, Expected: exp, Actual: act}},
			GrpcDecode: &models.GrpcDecodeInfo{FieldShapes: map[string]models.GrpcFieldShape{"1": {Kind: models.GrpcFieldScalar, ImplicitPresence: true, Bool: true}}, OpaqueFieldsComplete: true},
		}
	}
	if paths, skipped, _, _ := NoiseFieldPaths(result("1: 1\n2: 5", "1: 2\n2: 5"), false); len(paths) != 0 || len(skipped) != 0 {
		t.Fatalf("true written as 2: paths %v skipped %v; want none", paths, skipped)
	}
	if paths, _, _, _ := NoiseFieldPaths(result("1: 1\n2: 5", "1: 0\n2: 5"), false); !slices.Equal(paths, []string{"1"}) {
		t.Fatalf("true, then false: paths %v; want [1]", paths)
	}
	if paths, _, _, _ := NoiseFieldPaths(result("1: 1\n2: 5", "1: long-form:1 0\n2: 5"), false); !slices.Equal(paths, []string{"1"}) {
		t.Fatalf("true, then false written long: paths %v; want [1]", paths)
	}
	if paths, skipped, _, _ := NoiseFieldPaths(result("1: 1\n2: 5", "1: long-form:1 1\n2: 5"), false); len(paths) != 0 || len(skipped) != 0 {
		t.Fatalf("true written long: paths %v skipped %v; want none", paths, skipped)
	}
	// Bodies that decode to the same values are refused whole.
	r := result("1: 1\n2: 5", "1: 2\n2: 5")
	r.GrpcDecode.ExpectedJSON, r.GrpcDecode.ActualJSON = `{"ok":true,"n":5}`, `{"n":5, "ok":true}`
	if _, _, why, _ := NoiseFieldPaths(r, false); why == "" {
		t.Fatal("bodies that decode to the same values were not refused")
	}
	// Numbers a float64 cannot tell apart are still different values.
	r.GrpcDecode.ExpectedJSON, r.GrpcDecode.ActualJSON = `{"n":9007199254740993}`, `{"n":9007199254740992}`
	if _, _, why, _ := NoiseFieldPaths(r, false); why != "" {
		t.Fatalf("bodies of different numbers were refused as equal: %s", why)
	}
}

// What differs alongside a value that drifted (field 9) but is no value
// itself is never learned: a varint written in more bytes than it needs, a
// proto3 default written out, a packed list of bools of the same truths.
func TestNoiseFieldPathsLearnsNoEncoding(t *testing.T) {
	shapes := map[string]models.GrpcFieldShape{
		"1":  {Kind: models.GrpcFieldScalar, ImplicitPresence: true},
		"2":  {Kind: models.GrpcFieldScalar, ImplicitPresence: true},
		"3":  {Kind: models.GrpcFieldScalar, Repeated: true, Bool: true},
		"4":  {Kind: models.GrpcFieldString, ImplicitPresence: true},
		"5":  {Kind: models.GrpcFieldScalar, ImplicitPresence: true, Width: 8},
		"6":  {Kind: models.GrpcFieldScalar, ImplicitPresence: true, Varint32: true},
		"7":  {Kind: models.GrpcFieldScalar, ImplicitPresence: true},
		"8":  {Kind: models.GrpcFieldScalar, Repeated: true, Varint32: true},
		"10": {Kind: models.GrpcFieldScalar, Repeated: true},
		"9":  {Kind: models.GrpcFieldString, ImplicitPresence: true},
	}
	for _, c := range []struct{ name, exp, act, want string }{
		{"a varint written long", "1: 7\n9: {\"a\"}", "1: long-form:1 7\n9: {\"b\"}", "9"},
		{"a varint changed, written long", "1: 7\n9: {\"a\"}", "1: long-form:1 8\n9: {\"b\"}", "1,9"},
		{"a default varint written out", "9: {\"a\"}", "2: 0\n9: {\"b\"}", "9"},
		{"a default varint written long", "9: {\"a\"}", "2: long-form:2 0\n9: {\"b\"}", "9"},
		{"a varint set where it was left out", "9: {\"a\"}", "2: 3\n9: {\"b\"}", "2,9"},
		{"an empty string written out", "9: {\"a\"}", "4: {}\n9: {\"b\"}", "9"},
		{"a string set where it was left out", "9: {\"a\"}", "4: {\"x\"}\n9: {\"b\"}", "4,9"},
		{"a zero double written out", "9: {\"a\"}", "5: 0.0\n9: {\"b\"}", "9"},
		{"a negative zero double", "9: {\"a\"}", "5: -0.0\n9: {\"b\"}", "5,9"},
		{"packed bools of the same truths", "3: {1 1}\n9: {\"a\"}", "3: {1 2}\n9: {\"b\"}", "9"},
		{"an int32 -1 written in ten bytes, then five", "6: 18446744073709551615\n9: {\"a\"}", "6: 4294967295\n9: {\"b\"}", "9"},
		{"an int32 changed in its low bits", "6: 4294967295\n9: {\"a\"}", "6: 4294967294\n9: {\"b\"}", "6,9"},
		{"an int64 differing above 32 bits", "7: 18446744073709551615\n9: {\"a\"}", "7: 4294967295\n9: {\"b\"}", "7,9"},
		{"packed int32s, one written in ten bytes", "8: {`01ffffffffffffffffff01`}\n9: {\"a\"}", "8: {`01ffffffff0f`}\n9: {\"b\"}", "9"},
		{"packed int32s, one changed", "8: {1 2}\n9: {\"a\"}", "8: {1 3}\n9: {\"b\"}", "8,9"},
		{"packed int64s, one written long", "10: {1 2}\n9: {\"a\"}", "10: {`018200`}\n9: {\"b\"}", "9"},
		{"packed int64s differing above 32 bits", "10: {`01ffffffffffffffffff01`}\n9: {\"a\"}", "10: {`01ffffffff0f`}\n9: {\"b\"}", "10,9"},
		{"packed bools, one turned false", "3: {1 1}\n9: {\"a\"}", "3: {1 0}\n9: {\"b\"}", "3,9"},
	} {
		r := models.Result{
			BodyResult: []models.BodyResult{{Type: models.GrpcData, Expected: c.exp, Actual: c.act}},
			GrpcDecode: &models.GrpcDecodeInfo{FieldShapes: shapes, OpaqueFieldsComplete: true},
		}
		paths, skipped, why, _ := NoiseFieldPaths(r, false)
		if got := strings.Join(paths, ","); got != c.want || len(skipped) != 0 || why != "" {
			t.Errorf("%s: learned %q skipped %v why %q; want %q", c.name, got, skipped, why, c.want)
		}
	}
}

// A field a noise pattern holds to the values its author allowed (the
// entry written by number, or translated from a field name onto the test
// case the matcher compared) is never answered with an entry of its own:
// learned at the field, inside it or around it, that entry would excuse any
// value and overrule the pattern. The refusal names the entry and the
// replayed value. An entry on another field holds nothing here.
func TestNoiseFieldPathsLeavesAPatternItsAuthorWrote(t *testing.T) {
	rec, live := createdBody("3f6c1d2e-8b4a-4c7e-9d15-a2b3c4d5e6f7"), createdBody("b7e2f9a1-5c3d-4e8f-a6b0-1d2c3e4f5a6b")
	for _, c := range []struct {
		name, key, entry string
	}{
		{"the field", "body.5.9", "body.5.9"},
		{"the field, as decoded data", "body.decoded_data.5.9", "body.decoded_data.5.9"},
		{"the field, as its author cased it", "Body.Decoded_Data.5.9", "Body.Decoded_Data.5.9"},
		{"the message it lies in", "body.5", "body.5"},
		{"a field inside it", "body.5.9.1", "body.5.9.1"},
		{"another field", "body.5.10", ""},
		{"another field whose number starts the same", "body.5.99", ""},
		{"a pattern that does not compile", "body.5.9", "body.5.9"},
	} {
		t.Run(c.name, func(t *testing.T) {
			pattern := "^zzz" // allows neither value
			if strings.Contains(c.name, "compile") {
				pattern = "(["
			}
			_, res := Match(grpcTestCase(rec, map[string][]string{c.key: {pattern}}), grpcActual(live), map[string]map[string][]string{}, false, zap.NewNop(), false)
			paths, skipped, why, _ := NoiseFieldPaths(*res, false)
			if why != "" {
				t.Fatalf("refused whole: %s", why)
			}
			if c.entry == "" {
				if !slices.Equal(paths, []string{"5.9"}) || len(skipped) != 0 {
					t.Fatalf("paths %v skipped %v; want [5.9]", paths, skipped)
				}
				return
			}
			want := matcher.NoiseSkip{Path: "5.9", Reason: matcher.NoiseSkipPatternTooNarrow, Entry: c.entry,
				Recorded: "3f6c1d2e-8b4a-4c7e-9d15-a2b3c4d5e6f7", Replayed: "b7e2f9a1-5c3d-4e8f-a6b0-1d2c3e4f5a6b"}
			if len(paths) != 0 || len(skipped) != 1 || skipped[0] != want {
				t.Fatalf("paths %v skipped %+v; want the skip %+v", paths, skipped, want)
			}
		})
	}
	// An entry with no pattern is no guard: it ignores its field outright.
	_, res := Match(grpcTestCase(rec, map[string][]string{"body.5.9.1": {}}), grpcActual(live), map[string]map[string][]string{}, false, zap.NewNop(), false)
	if paths, _, _, _ := NoiseFieldPaths(*res, false); !slices.Equal(paths, []string{"5.9"}) {
		t.Fatalf("a pattern-less entry inside the field: paths %v, want [5.9]", paths)
	}
	// Field 59 is not inside field 5.
	_, res = Match(grpcTestCase("59: 1", map[string][]string{"body.5": {"^x"}}), grpcActual("59: 2"), map[string]map[string][]string{}, false, zap.NewNop(), false)
	if paths, skipped, _, _ := NoiseFieldPaths(*res, false); !slices.Equal(paths, []string{"59"}) || len(skipped) != 0 {
		t.Fatalf("field 59 under an entry on field 5: paths %v skipped %+v, want [59]", paths, skipped)
	}
	// A field the replay read noise written by field name onto (with the
	// schema) is named as that entry was written.
	_, res = Match(grpcTestCase(rec, nil), grpcActual(live), map[string]map[string][]string{}, false, zap.NewNop(), false,
		WithNoiseGuards(map[string]models.NoiseGuard{"5": {Entry: "body.created"}}))
	if paths, skipped, _, _ := NoiseFieldPaths(*res, false); len(paths) != 0 || len(skipped) != 1 || skipped[0].Entry != "body.created" || skipped[0].Unapplied {
		t.Fatalf("a field held by name: paths %v skipped %+v", paths, skipped)
	}
	// One whose pattern the replay could not apply says so.
	_, res = Match(grpcTestCase(rec, nil), grpcActual(live), map[string]map[string][]string{}, false, zap.NewNop(), false,
		WithNoiseGuards(map[string]models.NoiseGuard{"5": {Entry: "body.created", Unapplied: true}}))
	if _, skipped, _, _ := NoiseFieldPaths(*res, false); len(skipped) != 1 || !skipped[0].Unapplied {
		t.Fatalf("a pattern not applied: skipped %+v", skipped)
	}
	// The recorded value outside the pattern, the replayed one inside it:
	// refused all the same, showing the recorded one only.
	_, res = Match(grpcTestCase(rec, map[string][]string{"body.5.9": {"^b7e2"}}), grpcActual(live), map[string]map[string][]string{}, false, zap.NewNop(), false)
	if _, skipped, _, _ := NoiseFieldPaths(*res, false); len(skipped) != 1 || skipped[0].Recorded != "3f6c1d2e-8b4a-4c7e-9d15-a2b3c4d5e6f7" || skipped[0].Replayed != "" {
		t.Fatalf("the recorded value outside the pattern: skipped %+v", skipped)
	}
	// A pattern-less entry spelling the field the other way ignores it
	// outright: nothing differs, nothing is refused.
	_, res = Match(grpcTestCase(rec, map[string][]string{"body.5.9": {"^x"}, "body.decoded_data.5.9": {}}), grpcActual(live), map[string]map[string][]string{}, false, zap.NewNop(), false)
	if paths, skipped, _, _ := NoiseFieldPaths(*res, false); len(paths) != 0 || len(skipped) != 0 || res.BodyResult[len(res.BodyResult)-1].NoiseGuards != nil {
		t.Fatalf("ignored by another spelling: paths %v skipped %+v guards %v", paths, skipped, res.BodyResult[len(res.BodyResult)-1].NoiseGuards)
	}
	// With no schema, an entry naming a field by name with a pattern holds
	// a field no one can place: nothing of the message is learned by number.
	// Read with a schema (WithNoiseGuards), or with no pattern, it is no
	// refusal.
	// Only the test case's own: the run's noise is written for every test
	// of the run, HTTP ones too. The whole decoded body ("decoded_data") is
	// no field name.
	for _, c := range []struct {
		name   string
		noise  map[string][]string
		run    map[string][]string
		opts   []MatchOption
		refuse bool
	}{
		{"no schema", map[string][]string{"body.createdAt": {"^x"}}, nil, nil, true},
		{"a schema", map[string][]string{"body.createdAt": {"^x"}}, nil, []MatchOption{WithNoiseGuards(nil)}, false},
		{"no pattern", map[string][]string{"body.createdAt": {}}, nil, nil, false},
		{"the run's", nil, map[string][]string{"createdAt": {"^x"}}, nil, false},
		{"the whole decoded body", map[string][]string{"body.decoded_data": {"^zzz"}}, nil, nil, false},
	} {
		_, res = Match(grpcTestCase(rec, c.noise), grpcActual(live), map[string]map[string][]string{"body": c.run}, false, zap.NewNop(), false, c.opts...)
		paths, _, why, reason := NoiseFieldPaths(*res, false)
		if c.refuse != (why != "") || (c.refuse && (reason != models.NoiseFailurePatternTooNarrow || !strings.Contains(why, "body.createdAt") || len(paths) != 0)) || (!c.refuse && !slices.Equal(paths, []string{"5.9"})) {
			t.Fatalf("%s: paths %v why %q reason %q", c.name, paths, why, reason)
		}
	}
	// The run's noise is read as the test case's is.
	_, res = Match(grpcTestCase(rec, nil), grpcActual(live), map[string]map[string][]string{"body": {"5": {"^x"}}}, false, zap.NewNop(), false)
	if paths, skipped, _, _ := NoiseFieldPaths(*res, false); len(paths) != 0 || len(skipped) != 1 || skipped[0].Entry != "body.5" {
		t.Fatalf("the run's noise: paths %v skipped %+v", paths, skipped)
	}
	// A field of a repeated field's messages its pattern allowed in one
	// message and not in the other: the pattern is too narrow, said with
	// its entry (not OVER_BROAD, which no one could act on), in order or
	// not (the messages pair by field 2).
	for _, ignoreOrdering := range []bool{false, true} {
		_, res = Match(grpcTestCase("4: {\n1: {\"a1\"}\n2: 1\n}\n4: {\n1: {\"a2\"}\n2: 2\n}", map[string][]string{"body.4.1": {"^a"}}), grpcActual("4: {\n1: {\"a1\"}\n2: 1\n}\n4: {\n1: {\"zz\"}\n2: 2\n}"),
			map[string]map[string][]string{}, ignoreOrdering, zap.NewNop(), false)
		paths, skipped, why, _ := NoiseFieldPaths(*res, ignoreOrdering)
		if len(paths) != 0 || why != "" || len(skipped) != 1 || skipped[0].Path != "4.1" || skipped[0].Reason != matcher.NoiseSkipPatternTooNarrow || skipped[0].Entry != "body.4.1" {
			t.Fatalf("ignoreOrdering=%v, a pattern too narrow in one message of a list: paths %v skipped %+v why %q; want 4.1 PATTERN_TOO_NARROW by body.4.1", ignoreOrdering, paths, skipped, why)
		}
	}
}

// What a refusal shows of a field: every element of a repeated one once, a
// message on one line, bytes that are no UTF-8 as hex, text with a control
// character quoted, a long value cut, a value a pattern allowed (a mark)
// left out, at most five and "…" for more.
func TestFieldValuesAt(t *testing.T) {
	long := strings.Repeat("x", 130)
	body := strings.Join([]string{
		`5: {9: {"a"}}`, `5: {9: {"b"}}`, `5: {9: {"a"}}`,
		`6: {1: 7` + "\n" + `  2: {"z"}}`,
		`7: {"\x00\xff"}`,
		`9: {"a\nb"}`,
		`12: {}`,
		`8: {"` + long + `"}`,
		`10: ` + protobuf.NoiseMark + `: varint`,
		`11: 1`, `11: 2`, `11: 3`, `11: 4`, `11: 5`, `11: 6`,
	}, "\n")
	for path, want := range map[string][]string{
		"5.9": {"a", "b"},
		"6":   {`1: 7 2: {"z"}`},
		"7":   {"0x00ff"},
		"9":   {`"a\nb"`},
		"12":  {`""`},
		"8":   {strings.Repeat("x", 120) + "…"},
		"10":  nil,
		"11":  {"1", "2", "3", "4", "5", "…"},
	} {
		if got := FieldValuesAt(body, path); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
	if got := FieldValuesAt("not fields", "1"); got != nil {
		t.Errorf("text that is not fields: %q", got)
	}
}

// Order ignored, a repeated scalar the matcher read as one list (its
// elements one per line) is learned as a list is: a list of another length
// is refused, not excused whole, with or without the schema's shapes; and
// a field left as written for a noise mark is not excused whole: the path
// would cover the value its pattern allowed too, so the pattern is said to
// be too narrow, by its entry.
func TestNoiseFieldPathsOfAListComparedIgnoringOrder(t *testing.T) {
	packed := WithPackedFieldSet(map[string]models.GrpcFieldShape{"3": {Kind: models.GrpcFieldScalar, Repeated: true}})
	for _, withShapes := range []bool{false, true} {
		for _, rec := range []string{"1: {\"o-1\"}\n3: {`0102`}", "1: {\"o-1\"}\n3: 1\n3: 2"} {
			_, res := Match(grpcTestCase(rec, nil), grpcActual("1: {\"o-1\"}\n3: {`020103`}"), map[string]map[string][]string{}, true, zap.NewNop(), false, packed)
			if withShapes {
				res.GrpcDecode = &models.GrpcDecodeInfo{FieldShapes: map[string]models.GrpcFieldShape{"1": {Kind: models.GrpcFieldString}, "3": {Kind: models.GrpcFieldScalar, Repeated: true}}, OpaqueFieldsComplete: true}
			}
			paths, skipped, why, _ := NoiseFieldPaths(*res, true)
			if len(paths) != 0 || why != "" || !slices.Contains(skipped, matcher.NoiseSkip{Path: "3", Reason: matcher.NoiseSkipArrayLength}) {
				t.Errorf("shapes %v, %q: a list gaining an element: paths %v skipped %v why %q; want 3 ARRAY_LENGTH", withShapes, rec, paths, skipped, why)
			}
		}
	}
	_, res := Match(grpcTestCase("1: {\"o-1\"}\n3: 7\n3: {`0102`}", map[string][]string{"body.3": {"^7$"}}), grpcActual("1: {\"o-1\"}\n3: 7\n3: {`0201`}"), map[string]map[string][]string{}, true, zap.NewNop(), false, packed)
	paths, skipped, _, _ := NoiseFieldPaths(*res, true)
	if len(paths) != 0 || !slices.ContainsFunc(skipped, func(s matcher.NoiseSkip) bool {
		return s.Path == "3" && s.Reason == matcher.NoiseSkipPatternTooNarrow && s.Entry == "body.3"
	}) {
		t.Errorf("a field left as written for its noise mark: paths %v skipped %+v; want 3 PATTERN_TOO_NARROW by body.3", paths, skipped)
	}
}

func TestDecodeJSON_TrailingData(t *testing.T) {
	if _, ok := decodeJSON("{\"a\":1} \t\n"); !ok {
		t.Fatal("decodeJSON rejected valid JSON with trailing whitespace")
	}
	for _, s := range []string{`{} }`, `[1]]`, `{} {}`, `{} garbage`, `true}`} {
		if _, ok := decodeJSON(s); ok {
			t.Errorf("decodeJSON(%q) accepted trailing data", s)
		}
	}
}
