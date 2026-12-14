package grpc

import (
	"slices"
	"testing"

	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// A drifting value in a body no schema decoded is learned by its field-number
// path, and the matcher, given that path as noise, accepts the next answer:
// learning noise works end to end without a schema.
func TestProtoscopeNoisePaths_LearnsADriftingFieldTheMatcherHonours(t *testing.T) {
	tc := grpcTestCase(createdBody("3f6c1d2e-8b4a-4c7e-9d15-a2b3c4d5e6f7"), nil)
	act := grpcActual(createdBody("b7e2f9a1-5c3d-4e8f-a6b0-1d2c3e4f5a6b"))
	_, res := Match(tc, act, map[string]map[string][]string{}, true, zap.NewNop(), false)
	var row models.BodyResult
	for _, b := range res.BodyResult {
		if b.Type == models.GrpcData {
			row = b
		}
	}
	paths, skipped := ProtoscopeNoisePaths(row.Expected, row.Actual, false)
	if !slices.Equal(paths, []string{"5.9"}) || len(skipped) != 0 {
		t.Fatalf("paths %v, skipped %v; want [5.9] and nothing skipped", paths, skipped)
	}
	tc.Noise = map[string][]string{"body." + paths[0]: {}}
	next := grpcActual(createdBody("0c1d2e3f-4a5b-4c6d-8e7f-9a0b1c2d3e4f"))
	if pass, res := Match(tc, next, map[string]map[string][]string{}, true, zap.NewNop(), false); !pass {
		t.Fatalf("the learned noise did not excuse the next fresh id: %+v", res.BodyResult)
	}
}

// A string read as a message on one side (protoscope tries a message first)
// and as a string on the other is learned as the drifting string it is.
func TestProtoscopeNoisePaths_LearnsAStringReadAsAMessage(t *testing.T) {
	rec, live := createdBody("00000000-0000-4000-8000-000000000001"), createdBody("b7e2f9a1-5c3d-4e8f-a6b0-1d2c3e4f5a6b")
	for _, sides := range [][2]string{{rec, live}, {live, rec}} {
		_, res := Match(grpcTestCase(sides[0], nil), grpcActual(sides[1]), map[string]map[string][]string{}, true, zap.NewNop(), false)
		if paths, skipped := ProtoscopeNoisePaths(res.BodyResult[2].Expected, res.BodyResult[2].Actual, false); !slices.Equal(paths, []string{"5.9"}) || len(skipped) != 0 {
			t.Fatalf("noise paths %v, skipped %v; want [5.9]", paths, skipped)
		}
	}
}

// Rule 1: a value is learned only when both sides hold the field at the same
// path, of the same wire type and decoded shape, with another value.
func TestProtoscopeNoisePaths_LearnsOnlySameShapedDrift(t *testing.T) {
	for _, r := range []struct{ name, recorded, got, path string }{
		{"varints", "1: 5", "1: 6", "1"},
		{"printable strings", "2: {\"abc\"}", "2: {\"abd\"}", "2"},
		{"hex bytes", "2: {`ff00`}", "2: {`ff01`}", "2"},
		{"fixed32", "3: 7i32", "3: 8i32", "3"},
		{"a nested string", "5: {9: {\"a\"}}", "5: {9: {\"b\"}}", "5.9"},
		// Rule B: bytes that are no valid message on one side make the field
		// bytes on both: the side that parsed did so by chance.
		{"text, then hex", "2: {\"abc\"}", "2: {`ff00`}", "2"},
		{"empty, then text", "2: {}", "2: {\"abc\"}", "2"},
		{"packed bytes, then parsing as a message", "4: {`010203`}", "4: {1: 5}", "4"},
		{"a sub-message, then a string", "2: {1: {\"hello world\"}\n2: 5}", "2: {\"hello world\"}", "2"},
	} {
		if paths, skipped := ProtoscopeNoisePaths(r.recorded, r.got, false); !slices.Equal(paths, []string{r.path}) || len(skipped) != 0 {
			t.Errorf("%s: paths %v skipped %v; want [%s]", r.name, paths, skipped, r.path)
		}
	}
}

// Only a value that drifted under an unchanged schema is learned.
func TestProtoscopeNoisePaths_RefusesWhatNoPathMayExcuse(t *testing.T) {
	for _, r := range []struct {
		name          string
		recorded, got string
		paths         []string
		skipped       []matcher.NoiseSkip
	}{
		// Rule 2a: a field on one side only, a proto3 default left out (0
		// -> 5) included: without a schema it stays asserted.
		{"a field added", "1: 7", "1: 7\n2: 3", nil,
			[]matcher.NoiseSkip{{Path: "2", Reason: matcher.NoiseSkipStructural}}},
		{"a default left out, now set", "1: 7", "1: 7\n2: 5", nil,
			[]matcher.NoiseSkip{{Path: "2", Reason: matcher.NoiseSkipStructural}}},
		// Rule 2b: another occurrence count, singular to repeated included.
		{"a singular field now repeated", "3: 1", "3: 1\n3: 2", nil,
			[]matcher.NoiseSkip{{Path: "3", Reason: matcher.NoiseSkipArrayLength}}},
		// Rule 2c: both sides parse as messages of other fields.
		{"empty now a message", "2: {}", "2: {1: 5}", nil,
			[]matcher.NoiseSkip{{Path: "2.1", Reason: matcher.NoiseSkipStructural}}},
		// Rule 2d: another wire type.
		{"a varint now fixed32", "1: 7", "1: 7i32", nil,
			[]matcher.NoiseSkip{{Path: "1", Reason: matcher.NoiseSkipStructural}}},
		{"a field removed, another drifted", "1: 7\n2: 3", "1: 8", []string{"1"},
			[]matcher.NoiseSkip{{Path: "2", Reason: matcher.NoiseSkipStructural}}},
		{"a wire type changed", "1: 7", "1: {\"7\"}", nil,
			[]matcher.NoiseSkip{{Path: "1", Reason: matcher.NoiseSkipStructural}}},
		{"one element of a repeated field drifted", "4: {1: 1}\n4: {1: 2}", "4: {1: 1}\n4: {1: 9}", nil,
			[]matcher.NoiseSkip{{Path: "4.1", Reason: matcher.NoiseSkipOverBroad}}},
		{"a field bytes in one element, a message in another", "3: {\"a\"}\n3: {1: 5}", "3: {\"b\"}\n3: {1: 5}", nil,
			[]matcher.NoiseSkip{{Path: "3", Reason: matcher.NoiseSkipOverBroad}}},
		{"every element of a repeated field drifted", "4: {1: 1}\n4: {1: 2}", "4: {1: 8}\n4: {1: 9}", []string{"4.1"}, nil},
		{"a body that is no message", "`ff00ff`", "`ff00fe`", nil,
			[]matcher.NoiseSkip{{Reason: matcher.NoiseSkipStructural}}},
		{"a repeated field reordered, order kept", "4: {\"a\"}\n4: {\"b\"}", "4: {\"b\"}\n4: {\"a\"}", nil,
			[]matcher.NoiseSkip{{Path: "4", Reason: matcher.NoiseSkipUnstableOrder}}},
		{"bytes after a message", "1: {2: 3}", "1: {2: 4}\n`ffff`", nil,
			[]matcher.NoiseSkip{{Reason: matcher.NoiseSkipStructural}}},
		// The user's pattern allowed the recorded value (its mark) and not the
		// live one: field 1's path is returned for the caller, which holds
		// the entry, to refuse as a pattern too narrow, never as a field
		// added. The marked field missing from the other side is removed.
		{"a value outside the user's pattern", "1: " + noiseMark + "\n2: 3", "1: 9\n2: 3", []string{"1"}, nil},
		// A path naming a field that also holds a value its pattern allowed on
		// both sides would excuse that occurrence's value whatever it is.
		{"a repeated field, one occurrence its pattern allowed", "3: " + noiseMark + ": varint\n3: 5", "3: " + noiseMark + ": varint\n3: 6", nil,
			[]matcher.NoiseSkip{{Path: "3", Reason: matcher.NoiseSkipOverBroad}}},
		{"a field its pattern allowed, then removed", "1: " + noiseMark + "\n2: 3", "2: 3", nil,
			[]matcher.NoiseSkip{{Path: "1", Reason: matcher.NoiseSkipStructural}}},
		{"a repeated field shorter", "4: {\"a\"}\n4: {\"b\"}", "4: {\"a\"}", nil,
			[]matcher.NoiseSkip{{Path: "4", Reason: matcher.NoiseSkipArrayLength}}},
		// Rule A: a list longer by an element of another wire type is a
		// structural change; one whose element now parses (by chance) as a
		// message is bytes on both sides (rule B), and a changed value.
		{"a list element of another wire type", "4: {\"a\"}", "4: {\"a\"}\n4: 7", nil,
			[]matcher.NoiseSkip{{Path: "4", Reason: matcher.NoiseSkipStructural}}},
		// Rule A: inside a list's elements, a drifting field is learned at
		// its inner path (every element's), the elements' other fields
		// still asserted; the list's length is never learned.
		{"a list longer, its elements' ids drifting", "4: {1: {\"x\"}\n2: 1}", "4: {1: {\"y\"}\n2: 1}\n4: {1: {\"z\"}\n2: 1}", []string{"4.1"},
			[]matcher.NoiseSkip{{Path: "4", Reason: matcher.NoiseSkipArrayLength}}},
	} {
		t.Run(r.name, func(t *testing.T) {
			paths, skipped := ProtoscopeNoisePaths(r.recorded, r.got, false)
			if !slices.Equal(paths, r.paths) || !slices.Equal(skipped, r.skipped) {
				t.Fatalf("paths %v, skipped %v; want %v, %v", paths, skipped, r.paths, r.skipped)
			}
		})
	}
}

// Compared ignoring order, the matcher sorted a repeated field's elements
// before pairing them: a drift inside a repeated field of messages cannot be
// placed in one element, so it is refused as ORDER_AMBIGUOUS. A repeated
// field of strings is one path however its elements pair, and a field of
// a message that is not repeated is learned as with order kept.
func TestProtoscopeNoisePaths_IgnoringOrder(t *testing.T) {
	rec := "3: {\n  1: {\"m-1\"}\n  2: {\"Alpha\"}\n}\n3: {\n  1: {\"p-2\"}\n  2: {\"Beta\"}\n}"
	live := "3: {\n  1: {\"z-9\"}\n  2: {\"Alpha\"}\n}\n3: {\n  1: {\"p-2\"}\n  2: {\"Beta\"}\n}"
	paths, skipped := ProtoscopeNoisePaths(rec, live, true)
	if len(paths) != 0 || len(skipped) != 1 || skipped[0] != (matcher.NoiseSkip{Path: "3.1", Reason: matcher.NoiseSkipOrderAmbiguous}) {
		t.Fatalf("ignoring order, a list of messages: paths %v skipped %v; want 3.1 ORDER_AMBIGUOUS", paths, skipped)
	}
	if paths, skipped := ProtoscopeNoisePaths(rec, live, false); len(paths) != 0 || len(skipped) != 1 || skipped[0].Reason != matcher.NoiseSkipOverBroad {
		t.Fatalf("order kept, a list of messages: paths %v skipped %v; want 3.1 OVER_BROAD", paths, skipped)
	}
	if paths, skipped := ProtoscopeNoisePaths("5: {\"b-old\"}\n5: {\"c\"}", "5: {\"c\"}\n5: {\"d-new\"}", true); !slices.Equal(paths, []string{"5"}) || len(skipped) != 0 {
		t.Fatalf("ignoring order, a list of strings: paths %v skipped %v; want [5]", paths, skipped)
	}
	// Any occurrence a message, the field occurring more than once: a list
	// of messages, whichever element is the message.
	if paths, skipped := ProtoscopeNoisePaths("3: {\n  1: 5\n}\n3: {\"abc\"}", "3: {\n  1: 6\n}\n3: {\"abc\"}", true); len(paths) != 0 || len(skipped) != 1 || skipped[0] != (matcher.NoiseSkip{Path: "3.1", Reason: matcher.NoiseSkipOrderAmbiguous}) {
		t.Fatalf("ignoring order, a list of a message and a string: paths %v skipped %v; want 3.1 ORDER_AMBIGUOUS", paths, skipped)
	}
	if paths, skipped := ProtoscopeNoisePaths("1: 1\n8: {\n  1: 100\n}", "1: 1\n8: {\n  1: 200\n}", true); !slices.Equal(paths, []string{"8.1"}) || len(skipped) != 0 {
		t.Fatalf("ignoring order, a single message: paths %v skipped %v; want [8.1]", paths, skipped)
	}
}
