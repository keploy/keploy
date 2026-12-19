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
		// A field that drifted in one element and held in the other is
		// learned, as a field of a JSON list's items is: in a replay whose
		// every call was answered, a value that differs is noise in one
		// element as in all of them.
		{"one element of a repeated field drifted", "4: {1: 1}\n4: {1: 2}", "4: {1: 1}\n4: {1: 9}", []string{"4.1"}, nil},
		{"a field bytes in one element, a message in another", "3: {\"a\"}\n3: {1: 5}", "3: {\"b\"}\n3: {1: 5}", nil,
			[]matcher.NoiseSkip{{Path: "3", Reason: matcher.NoiseSkipOverBroad}}},
		{"every element of a repeated field drifted", "4: {1: 1}\n4: {1: 2}", "4: {1: 8}\n4: {1: 9}", []string{"4.1"}, nil},
		// A message on either side names the field as one: empty recorded,
		// a message live, beside bytes that drifted.
		{"a message on the live side only", "3: {}\n3: {\"a\"}", "3: {1: 5}\n3: {\"b\"}", nil,
			[]matcher.NoiseSkip{{Path: "3", Reason: matcher.NoiseSkipOverBroad}, {Path: "3.1", Reason: matcher.NoiseSkipStructural}}},
		{"a message on the recorded side only", "3: {1: 5}\n3: {\"a\"}", "3: {}\n3: {\"b\"}", nil,
			[]matcher.NoiseSkip{{Path: "3", Reason: matcher.NoiseSkipOverBroad}, {Path: "3.1", Reason: matcher.NoiseSkipStructural}}},
		{"a body that is no message", "`ff00ff`", "`ff00fe`", nil,
			[]matcher.NoiseSkip{{Reason: matcher.NoiseSkipStructural}}},
		{"a repeated field reordered, order kept", "4: {\"a\"}\n4: {\"b\"}", "4: {\"b\"}\n4: {\"a\"}", nil,
			[]matcher.NoiseSkip{{Path: "4", Reason: matcher.NoiseSkipUnstableOrder}}},
		// A repeated field of messages whose elements only came back in
		// another order is its order changing, said once at the list, not
		// as each inner field paired by position with another element's.
		{"three messages, the first two swapped", "1: {\n  1: {\"a\"}\n  2: 1\n}\n1: {\n  1: {\"b\"}\n  2: 2\n}\n1: {\n  1: {\"c\"}\n  2: 3\n}",
			"1: {\n  1: {\"b\"}\n  2: 2\n}\n1: {\n  1: {\"a\"}\n  2: 1\n}\n1: {\n  1: {\"c\"}\n  2: 3\n}", nil,
			[]matcher.NoiseSkip{{Path: "1", Reason: matcher.NoiseSkipUnstableOrder}}},
		{"two messages of other fields, swapped", "1: {\n  1: {\"a\"}\n  3: {\"x\"}\n}\n1: {\n  1: {\"b\"}\n  2: 7\n}",
			"1: {\n  1: {\"b\"}\n  2: 7\n}\n1: {\n  1: {\"a\"}\n  3: {\"x\"}\n}", nil,
			[]matcher.NoiseSkip{{Path: "1", Reason: matcher.NoiseSkipUnstableOrder}}},
		{"two messages with lists of other lengths, swapped", "1: {\n  1: {\"a\"}\n  8: {\"p\"}\n  8: {\"q\"}\n}\n1: {\n  1: {\"b\"}\n  8: {\"r\"}\n}",
			"1: {\n  1: {\"b\"}\n  8: {\"r\"}\n}\n1: {\n  1: {\"a\"}\n  8: {\"p\"}\n  8: {\"q\"}\n}", nil,
			[]matcher.NoiseSkip{{Path: "1", Reason: matcher.NoiseSkipUnstableOrder}}},
		{"a nested list reordered", "2: {\n  1: {1: 1}\n  1: {1: 2}\n  5: 9\n}", "2: {\n  1: {1: 2}\n  1: {1: 1}\n  5: 9\n}", nil,
			[]matcher.NoiseSkip{{Path: "2.1", Reason: matcher.NoiseSkipUnstableOrder}}},
		{"every occurrence of a nested list reordered", "2: {\n  1: {1: 1}\n  1: {1: 2}\n}\n2: {\n  1: {1: 3}\n  1: {1: 4}\n}",
			"2: {\n  1: {1: 2}\n  1: {1: 1}\n}\n2: {\n  1: {1: 4}\n  1: {1: 3}\n}", nil,
			[]matcher.NoiseSkip{{Path: "2.1", Reason: matcher.NoiseSkipUnstableOrder}}},
		// Swapped, and an element drifted too (in a string's spaces, a
		// value its noise pattern allowed against one it did not, a field):
		// still the list's order changing, as matcher.ArrayReordered judges
		// a JSON array. Paired by position, the drifted fields would be
		// learned at every position and the reorder go green.
		{"strings differing in spaces, swapped", "5: {\n  1: {\"a  b\"}\n}\n5: {\n  1: {\"c\"}\n}", "5: {\n  1: {\"c\"}\n}\n5: {\n  1: {\"a b\"}\n}", nil,
			[]matcher.NoiseSkip{{Path: "5", Reason: matcher.NoiseSkipUnstableOrder}}},
		{"a value its pattern allowed against a zero, swapped", "6: {\n  1: " + noiseMark + ": varint\n}\n6: {\n  1: 4\n}", "6: {\n  1: 4\n}\n6: {\n  1: 0\n}", nil,
			[]matcher.NoiseSkip{{Path: "6", Reason: matcher.NoiseSkipUnstableOrder}}},
		{"two messages swapped, one drifted too", "4: {1: 1}\n4: {1: 2}", "4: {1: 3}\n4: {1: 1}", nil,
			[]matcher.NoiseSkip{{Path: "4", Reason: matcher.NoiseSkipUnstableOrder}}},
		// A value its noise pattern allowed casts no vote: what the
		// comparison does not compare cannot say which element is which.
		{"a value its pattern allowed beside a value moved", "8: {\n  1: " + noiseMark + ": varint\n  2: 5\n}\n8: {\n  2: 6\n}",
			"8: {\n  1: " + noiseMark + ": varint\n  2: 6\n}\n8: {\n  2: 9\n}", nil,
			[]matcher.NoiseSkip{{Path: "8", Reason: matcher.NoiseSkipUnstableOrder}}},
		// An element that is no message (bytes) is the one leaf of its
		// value; a list of groups is one of messages. A list with an
		// element that is no message is read as bytes, each element one
		// value: one value shared ({1: 5}), and the others changed, is a
		// window that slid ([p, x] to [x, q]), no reorder (as a JSON array
		// of scalars), and every element changed there, so its path is
		// learned.
		{"bytes drifted in a list of messages, swapped", "3: {\"p\"}\n3: {1: 5}", "3: {1: 5}\n3: {\"q\"}", []string{"3"}, nil},
		{"bytes kept beside messages swapped", "3: {\"p\"}\n3: {1: 5}\n3: {1: 6}", "3: {\"p\"}\n3: {1: 6}\n3: {1: 5}", nil,
			[]matcher.NoiseSkip{{Path: "3", Reason: matcher.NoiseSkipUnstableOrder}}},
		{"groups swapped", "7: !{1: 1}\n7: !{1: 2}", "7: !{1: 2}\n7: !{1: 1}", nil,
			[]matcher.NoiseSkip{{Path: "7", Reason: matcher.NoiseSkipUnstableOrder}}},
		// A list reordered in one occurrence (one message holding it), its
		// field drifted in another: a path for the drift (2.1.1) would
		// excuse the only value the reordered occurrence's elements pair
		// on, hiding the reorder: taken back, the list refused.
		{"a list reordered in one occurrence, drifted in another", "2: {\n  1: {1: 1}\n  1: {1: 2}\n}\n2: {\n  1: {1: 5}\n  1: {1: 6}\n}",
			"2: {\n  1: {1: 2}\n  1: {1: 1}\n}\n2: {\n  1: {1: 5}\n  1: {1: 7}\n}", nil,
			[]matcher.NoiseSkip{{Path: "2.1", Reason: matcher.NoiseSkipOrderAmbiguous}, {Path: "2.1", Reason: matcher.NoiseSkipUnstableOrder}}},
		// A value that held in a reordered occurrence and drifted in
		// another is learned, the reorder still said.
		{"a value held in a reordered occurrence, drifted in another", "2: {\n  1: {\n    1: 1\n    2: 9\n  }\n  1: {\n    1: 2\n    2: 9\n  }\n}\n2: {\n  1: {2: 5}\n  1: {2: 6}\n}",
			"2: {\n  1: {\n    1: 2\n    2: 9\n  }\n  1: {\n    1: 1\n    2: 9\n  }\n}\n2: {\n  1: {2: 7}\n  1: {2: 8}\n}", []string{"2.1.2"},
			[]matcher.NoiseSkip{{Path: "2.1", Reason: matcher.NoiseSkipUnstableOrder}}},
		{"a field added in a reordered occurrence, drifted in another", "2: {\n  1: {1: 1}\n  1: {1: 2}\n}\n2: {\n  1: {2: 5}\n  1: {2: 6}\n}",
			"2: {\n  1: {\n    1: 2\n    2: 3\n  }\n  1: {1: 1}\n}\n2: {\n  1: {2: 7}\n  1: {2: 8}\n}", nil,
			[]matcher.NoiseSkip{{Path: "2.1", Reason: matcher.NoiseSkipUnstableOrder}, {Path: "2.1.2", Reason: matcher.NoiseSkipStructural}}},
		{"a field of another wire shape in a reordered occurrence, drifted in another", "2: {\n  1: {\n    1: 1\n    5: 3\n  }\n  1: {\n    1: 2\n    5: 4\n  }\n}\n2: {\n  1: {5: 5}\n  1: {5: 6}\n}",
			"2: {\n  1: {\n    1: 2\n    5: 4\n  }\n  1: {\n    1: 1\n    5: {\"x\"}\n  }\n}\n2: {\n  1: {5: 7}\n  1: {5: 8}\n}", nil,
			[]matcher.NoiseSkip{{Path: "2.1", Reason: matcher.NoiseSkipUnstableOrder}, {Path: "2.1.5", Reason: matcher.NoiseSkipStructural}}},
		// Values that drifted in the reordered occurrence too: its
		// elements pair by their ids (keploy/enterprise#4091), so the drift
		// is learned in every element of both, and the reorder said.
		{"a value drifted in a reordered occurrence and in another", "2: {\n  1: {\n    1: 1\n    2: 9\n  }\n  1: {\n    1: 2\n    2: 9\n  }\n}\n2: {\n  1: {2: 5}\n  1: {2: 6}\n}",
			"2: {\n  1: {\n    1: 2\n    2: 4\n  }\n  1: {\n    1: 1\n    2: 3\n  }\n}\n2: {\n  1: {2: 7}\n  1: {2: 8}\n}", []string{"2.1.2"},
			[]matcher.NoiseSkip{{Path: "2.1", Reason: matcher.NoiseSkipUnstableOrder}}},
		{"lengths swapped between a reordered occurrence's elements, a value drifted", "2: {\n  1: {\n    1: 1\n    3: 5\n    3: 6\n  }\n  1: {\n    1: 2\n    3: 7\n    3: 8\n    3: 9\n  }\n}\n2: {\n  1: {3: 10}\n  1: {3: 11}\n}",
			"2: {\n  1: {\n    1: 2\n    3: 7\n    3: 8\n  }\n  1: {\n    1: 1\n    3: 5\n    3: 6\n    3: 12\n  }\n}\n2: {\n  1: {3: 20}\n  1: {3: 21}\n}", nil,
			[]matcher.NoiseSkip{{Path: "2.1", Reason: matcher.NoiseSkipUnstableOrder}, {Path: "2.1.3", Reason: matcher.NoiseSkipArrayLength}}},
		{"a field moved between a reordered occurrence's elements", "2: {\n  1: {\n    1: 1\n    3: 5\n  }\n  1: {1: 2}\n}\n2: {\n  1: {3: 7}\n  1: {3: 8}\n}",
			"2: {\n  1: {\n    1: 2\n    3: 9\n  }\n  1: {1: 1}\n}\n2: {\n  1: {3: 17}\n  1: {3: 18}\n}", nil,
			[]matcher.NoiseSkip{{Path: "2.1", Reason: matcher.NoiseSkipUnstableOrder}, {Path: "2.1.3", Reason: matcher.NoiseSkipStructural}}},
		{"a list reordered in one occurrence, a field added in another's element", "2: {\n  1: {1: 1}\n  1: {1: 2}\n}\n2: {\n  1: {1: 5}\n  1: {1: 6}\n}",
			"2: {\n  1: {1: 2}\n  1: {1: 1}\n}\n2: {\n  1: {1: 5}\n  1: {\n    1: 6\n    9: 1\n  }\n}", nil,
			[]matcher.NoiseSkip{{Path: "2.1", Reason: matcher.NoiseSkipUnstableOrder}, {Path: "2.1.9", Reason: matcher.NoiseSkipStructural}}},
		{"a list reordered in one occurrence, added in another", "2: {\n  1: {1: 1}\n  1: {1: 2}\n}\n2: {\n  5: 1\n}",
			"2: {\n  1: {1: 2}\n  1: {1: 1}\n}\n2: {\n  1: {1: 3}\n  5: 1\n}", nil,
			[]matcher.NoiseSkip{{Path: "2.1", Reason: matcher.NoiseSkipStructural}, {Path: "2.1", Reason: matcher.NoiseSkipUnstableOrder}}},
		// A list reordered inside a list reordered: the outer elements pair
		// (by field 3), and each pair's inner list is reordered too.
		{"a list reordered inside a list reordered", "2: {\n  1: {1: 1}\n  1: {1: 2}\n  3: 1\n}\n2: {\n  1: {1: 1}\n  1: {1: 2}\n  3: 2\n}",
			"2: {\n  1: {1: 2}\n  1: {1: 1}\n  3: 2\n}\n2: {\n  1: {1: 2}\n  1: {1: 1}\n  3: 1\n}", nil,
			[]matcher.NoiseSkip{{Path: "2", Reason: matcher.NoiseSkipUnstableOrder}, {Path: "2.1", Reason: matcher.NoiseSkipUnstableOrder}}},
		// Long values, kept as their digests, still tell elements apart.
		{"two messages of long ids swapped", "9: {\n  1: {\"0123456789-0123456789-0123456789-aaaa\"}\n}\n9: {\n  1: {\"0123456789-0123456789-0123456789-bbbb\"}\n}",
			"9: {\n  1: {\"0123456789-0123456789-0123456789-bbbb\"}\n}\n9: {\n  1: {\"0123456789-0123456789-0123456789-aaaa\"}\n}", nil,
			[]matcher.NoiseSkip{{Path: "9", Reason: matcher.NoiseSkipUnstableOrder}}},
		// Scalars by the same rule, each list by its own positions: a value
		// that moved to another list is no reorder; a value at another
		// index is, though another drifted too.
		{"a value moved to another occurrence's list", "2: {\n  3: 1\n  3: 2\n}\n2: {\n  3: 7\n  3: 8\n}", "2: {\n  3: 3\n  3: 7\n}\n2: {\n  3: 9\n  3: 10\n}", []string{"2.3"}, nil},
		// Values that each moved to another occurrence, no list preferring
		// another index: the same values, moved, are no drift.
		{"values moved between the lists of messages swapped", "2: {\n  3: 1\n  3: 2\n}\n2: {\n  3: 3\n  3: 4\n}", "2: {\n  3: 4\n  3: 3\n}\n2: {\n  3: 2\n  3: 1\n}", nil,
			[]matcher.NoiseSkip{{Path: "2.3", Reason: matcher.NoiseSkipUnstableOrder}}},
		{"names swapped between elements that kept their ids", "4: {\n  1: 1\n  2: {\"a\"}\n}\n4: {\n  1: 2\n  2: {\"b\"}\n}", "4: {\n  1: 1\n  2: {\"b\"}\n}\n4: {\n  1: 2\n  2: {\"a\"}\n}", nil,
			[]matcher.NoiseSkip{{Path: "4.2", Reason: matcher.NoiseSkipUnstableOrder}}},
		// A list of scalars that does not hold the same values is no
		// reorder (as a JSON array of scalars): compared by position, one
		// element drifted and the other held, by chance, its elements
		// having nothing to pair them by but their values. It is named by
		// one path, learned as a JSON array of scalars is
		// (TestScalarListNoiseMatchesJSON).
		{"a value at another index, the other drifted", "4: {\"a\"}\n4: {\"b\"}", "4: {\"b\"}\n4: {\"b\"}", []string{"4"}, nil},
		// No element holds another's values: each drifted in place.
		{"two messages, each drifted in place", "4: {\n  1: 1\n  2: 5\n}\n4: {\n  1: 2\n  2: 6\n}", "4: {\n  1: 1\n  2: 7\n}\n4: {\n  1: 2\n  2: 8\n}", []string{"4.2"}, nil},
		{"bytes after a message", "1: {2: 3}", "1: {2: 4}\n`ffff`", nil,
			[]matcher.NoiseSkip{{Reason: matcher.NoiseSkipStructural}}},
		// The user's pattern allowed the recorded value (its mark) and not the
		// live one: field 1's path is returned for the caller, which holds
		// the entry, to refuse as a pattern too narrow, never as a field
		// added. The marked field missing from the other side is removed.
		{"a value outside the user's pattern", "1: " + noiseMark + "\n2: 3", "1: 9\n2: 3", []string{"1"}, nil},
		// A field one occurrence of which its pattern allowed on both sides,
		// and another drifted outside it: the path is returned, as for a
		// value outside the pattern above, for the caller to refuse as the
		// pattern being too narrow (NoiseFieldPaths: PATTERN_TOO_NARROW).
		{"a repeated field, one occurrence its pattern allowed", "3: " + noiseMark + ": varint\n3: 5", "3: " + noiseMark + ": varint\n3: 6", []string{"3"}, nil},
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

// Compared ignoring order, the matcher compared a sorted copy of each side:
// the learner pairs a repeated field's elements by what they hold
// (keploy/enterprise#4091), so a drift inside them is attributed to its
// element, as with order kept, and no order is said. A repeated field of
// strings is one path however its elements pair, and a field of a message
// that is not repeated is learned as with order kept.
func TestProtoscopeNoisePaths_IgnoringOrder(t *testing.T) {
	rec := "3: {\n  1: {\"m-1\"}\n  2: {\"Alpha\"}\n}\n3: {\n  1: {\"p-2\"}\n  2: {\"Beta\"}\n}"
	live := "3: {\n  1: {\"z-9\"}\n  2: {\"Alpha\"}\n}\n3: {\n  1: {\"p-2\"}\n  2: {\"Beta\"}\n}"
	learned := []string{"3.1"}
	for _, ignoreOrdering := range []bool{true, false} {
		// One element's id drifted, the other's did not: learned, the
		// elements pairing on their names.
		if paths, skipped := ProtoscopeNoisePaths(rec, live, ignoreOrdering); !slices.Equal(paths, learned) || len(skipped) != 0 {
			t.Fatalf("ignoreOrdering=%v, a list of messages: paths %v skipped %v; want [3.1]", ignoreOrdering, paths, skipped)
		}
	}
	// Order is always enforced (ResponseIgnoreOrdering is false), so even with
	// ignoreOrdering=true a reordered list reports UNSTABLE_ORDER while still
	// learning the drifting fields inside paired elements.
	sorted := "3: {\n  1: {\"p-2\"}\n  2: {\"Beta\"}\n}\n3: {\n  1: {\"z-9\"}\n  2: {\"Alpha\"}\n}"
	if paths, skipped := ProtoscopeNoisePaths(rec, sorted, true); !slices.Equal(paths, learned) || !slices.Equal(skipped, []matcher.NoiseSkip{{Path: "3", Reason: matcher.NoiseSkipUnstableOrder}}) {
		t.Fatalf("ignoring order, a list of messages in another order: paths %v skipped %v; want [3.1], 3 UNSTABLE_ORDER", paths, skipped)
	}
	if paths, skipped := ProtoscopeNoisePaths(rec, sorted, false); !slices.Equal(paths, learned) || !slices.Equal(skipped, []matcher.NoiseSkip{{Path: "3", Reason: matcher.NoiseSkipUnstableOrder}}) {
		t.Fatalf("order kept, a list of messages in another order: paths %v skipped %v; want [3.1], 3 UNSTABLE_ORDER", paths, skipped)
	}
	stamped := "3: {\n  1: {\"m-1\"}\n  4: {\"t1\"}\n}\n3: {\n  1: {\"p-2\"}\n  4: {\"t2\"}\n}"
	stampedLive := "3: {\n  1: {\"p-2\"}\n  4: {\"t4\"}\n}\n3: {\n  1: {\"m-1\"}\n  4: {\"t3\"}\n}"
	if paths, skipped := ProtoscopeNoisePaths(stamped, stampedLive, true); !slices.Equal(paths, []string{"3.4"}) || !slices.Equal(skipped, []matcher.NoiseSkip{{Path: "3", Reason: matcher.NoiseSkipUnstableOrder}}) {
		t.Fatalf("ignoring order, every element's stamp drifted: paths %v skipped %v; want [3.4], 3 UNSTABLE_ORDER", paths, skipped)
	}
	if paths, skipped := ProtoscopeNoisePaths(stamped, stampedLive, false); !slices.Equal(paths, []string{"3.4"}) || !slices.Equal(skipped, []matcher.NoiseSkip{{Path: "3", Reason: matcher.NoiseSkipUnstableOrder}}) {
		t.Fatalf("order kept, every element's stamp drifted and reordered: paths %v skipped %v; want [3.4], 3 UNSTABLE_ORDER", paths, skipped)
	}
	// An element replaced while another moved: refused as UNSTABLE_ORDER under enforced order.
	replaced := "3: {\n  1: {\"q-7\"}\n  4: {\"t5\"}\n}\n3: {\n  1: {\"m-1\"}\n  4: {\"t1\"}\n}"
	if paths, skipped := ProtoscopeNoisePaths(stamped, replaced, true); len(paths) != 0 || !slices.Equal(skipped, []matcher.NoiseSkip{{Path: "3", Reason: matcher.NoiseSkipUnstableOrder}}) {
		t.Fatalf("ignoring order, an element replaced: paths %v skipped %v; want 3 UNSTABLE_ORDER", paths, skipped)
	}
	// A list of messages that grew and reordered: under enforced order, reports
	// ARRAY_LENGTH on the list and UNSTABLE_ORDER on the reordered key while
	// learning the drifting stamp field.
	if paths, skipped := ProtoscopeNoisePaths(stamped, stampedLive+"\n3: {\n  1: {\"r-3\"}\n}", true); !slices.Equal(paths, []string{"3.4"}) || !slices.Equal(skipped, []matcher.NoiseSkip{
		{Path: "3", Reason: matcher.NoiseSkipArrayLength},
		{Path: "3.1", Reason: matcher.NoiseSkipUnstableOrder},
	}) {
		t.Fatalf("ignoring order, a longer list of messages: paths %v skipped %v; want [3.4], 3 ARRAY_LENGTH + 3.1 UNSTABLE_ORDER", paths, skipped)
	}
	// A leaf is a value as the diff reads it: a bool by its truth (the
	// schema's), so an element's bool written as 2 shares its truth with
	// another's 1, and no element prefers another index.
	boolShapes := map[string]models.GrpcFieldShape{"4.1": {Kind: models.GrpcFieldScalar, Bool: true}}
	if paths, skipped := protoscopeNoisePathsWith("4: {\n  1: 1\n  2: 5\n}\n4: {\n  1: 2\n  2: 6\n}", "4: {\n  1: 1\n  2: 7\n}\n4: {\n  1: 1\n  2: 8\n}", boolShapes, nil, false); !slices.Equal(paths, []string{"4.2"}) || len(skipped) != 0 {
		t.Fatalf("a bool of the same truth: paths %v skipped %v; want [4.2]", paths, skipped)
	}
	// And a 32-bit field by the low 32 bits it is read from.
	low32Shapes := map[string]models.GrpcFieldShape{"4.1": {Kind: models.GrpcFieldScalar, Varint32: true}}
	if paths, skipped := protoscopeNoisePathsWith("4: {\n  1: 1\n  2: 5\n}\n4: {\n  1: 4294967297\n  2: 6\n}", "4: {\n  1: 1\n  2: 7\n}\n4: {\n  1: 1\n  2: 8\n}", low32Shapes, nil, false); !slices.Equal(paths, []string{"4.2"}) || len(skipped) != 0 {
		t.Fatalf("a 32-bit field of the same low bits: paths %v skipped %v; want [4.2]", paths, skipped)
	}
	// An empty field is empty bytes, as the diff reads it: an element's
	// empty string shares it with the other side's, and does not leave the
	// element preferring the one it shares a field added with.
	strShapes := map[string]models.GrpcFieldShape{"4.1": {Kind: models.GrpcFieldString}}
	if paths, skipped := protoscopeNoisePathsWith("4: {\n  1: {}\n  2: 5\n}\n4: {\n  1: {\"x\"}\n  2: 6\n  3: 1\n}", "4: {\n  1: {\"\"}\n  2: 7\n  3: 1\n}\n4: {\n  1: {\"x\"}\n  2: 8\n}", strShapes, nil, false); !slices.Equal(paths, []string{"4.2"}) || len(skipped) == 0 || slices.ContainsFunc(skipped, func(s matcher.NoiseSkip) bool { return s.Reason != matcher.NoiseSkipStructural || s.Path != "4.3" }) {
		t.Fatalf("an empty field: paths %v skipped %v; want [4.2], 4.3 STRUCTURAL", paths, skipped)
	}
	// And a packed list by its values.
	packedShapes := map[string]models.GrpcFieldShape{"4.1": {Kind: models.GrpcFieldScalar, Repeated: true, Bool: true}}
	if paths, skipped := protoscopeNoisePathsWith("4: {\n  1: {`0100`}\n  2: 5\n}\n4: {\n  1: {`0001`}\n  2: 6\n  3: 1\n}", "4: {\n  1: {`0200`}\n  2: 7\n  3: 1\n}\n4: {\n  1: {`0001`}\n  2: 8\n}", packedShapes, nil, false); !slices.Equal(paths, []string{"4.2"}) || len(skipped) == 0 || slices.ContainsFunc(skipped, func(s matcher.NoiseSkip) bool { return s.Reason != matcher.NoiseSkipStructural || s.Path != "4.3" }) {
		t.Fatalf("a packed list: paths %v skipped %v; want [4.2], 4.3 STRUCTURAL", paths, skipped)
	}
	// A proto3 default written out is the same as none: elements sharing
	// only defaults share nothing.
	defaultShapes := map[string]models.GrpcFieldShape{"4.3": {Kind: models.GrpcFieldScalar, ImplicitPresence: true}, "4.4": {Kind: models.GrpcFieldScalar, ImplicitPresence: true}}
	if paths, skipped := protoscopeNoisePathsWith("4: {\n  1: 1\n  2: 5\n  3: 0\n  4: 0\n}\n4: {\n  1: 2\n  2: 6\n}", "4: {\n  1: 1\n  2: 7\n}\n4: {\n  1: 2\n  2: 8\n  3: 0\n  4: 0\n}", defaultShapes, nil, false); !slices.Equal(paths, []string{"4.2"}) || len(skipped) != 0 {
		t.Fatalf("defaults written out: paths %v skipped %v; want [4.2]", paths, skipped)
	}
	// A proto3 field left out in a reordered occurrence is its default, a
	// value: paired by their ids, the element holding it drifted there, as
	// every element of the other occurrence did.
	implicitShapes := map[string]models.GrpcFieldShape{"2.1.5": {Kind: models.GrpcFieldScalar, ImplicitPresence: true}}
	implicitRec, implicitLive := "2: {\n  1: {\n    1: 1\n    5: 3\n  }\n  1: {1: 2}\n}\n2: {\n  1: {5: 5}\n  1: {5: 6}\n}", "2: {\n  1: {1: 2}\n  1: {1: 1}\n}\n2: {\n  1: {5: 7}\n  1: {5: 8}\n}"
	if paths, skipped := protoscopeNoisePathsWith(implicitRec, implicitLive, implicitShapes, nil, false); !slices.Equal(paths, []string{"2.1.5"}) || !slices.Equal(skipped, []matcher.NoiseSkip{{Path: "2.1", Reason: matcher.NoiseSkipUnstableOrder}}) {
		t.Fatalf("a default left out in a reordered occurrence: paths %v skipped %v; want [2.1.5], 2.1 UNSTABLE_ORDER", paths, skipped)
	}
	if paths, skipped := protoscopeNoisePathsWith(implicitLive, implicitRec, implicitShapes, nil, false); !slices.Equal(paths, []string{"2.1.5"}) || !slices.Equal(skipped, []matcher.NoiseSkip{{Path: "2.1", Reason: matcher.NoiseSkipUnstableOrder}}) {
		t.Fatalf("a default written as a value in a reordered occurrence: paths %v skipped %v; want [2.1.5], 2.1 UNSTABLE_ORDER", paths, skipped)
	}
	if paths, skipped := protoscopeNoisePathsWith(implicitRec, implicitLive, nil, nil, false); len(paths) != 0 || !slices.Contains(skipped, matcher.NoiseSkip{Path: "2.1.5", Reason: matcher.NoiseSkipStructural}) {
		t.Fatalf("a field left out in a reordered occurrence, no schema: paths %v skipped %v; want 2.1.5 STRUCTURAL", paths, skipped)
	}
	// Held only in the reordered occurrence: absent on one side is its
	// default there, a value that differs in the element holding it, paired
	// by its id, which is learned as it is in a list in order; written out,
	// the default is the field absent, and nothing differs.
	for _, c := range []struct {
		rec   string
		paths []string
	}{
		{"2: {\n  1: {\n    1: 1\n    5: 3\n  }\n  1: {1: 2}\n}", []string{"2.1.5"}},
		{"2: {\n  1: {\n    1: 1\n    5: 0\n  }\n  1: {1: 2}\n}", nil},
	} {
		live := "2: {\n  1: {1: 2}\n  1: {1: 1}\n}"
		if paths, skipped := protoscopeNoisePathsWith(c.rec, live, implicitShapes, nil, false); !slices.Equal(paths, c.paths) || !slices.Equal(skipped, []matcher.NoiseSkip{{Path: "2.1", Reason: matcher.NoiseSkipUnstableOrder}}) {
			t.Fatalf("%q -> %q: paths %v skipped %v; want %v, 2.1 UNSTABLE_ORDER", c.rec, live, paths, skipped, c.paths)
		}
		if paths, skipped := protoscopeNoisePathsWith(live, c.rec, implicitShapes, nil, false); !slices.Equal(paths, c.paths) || !slices.Equal(skipped, []matcher.NoiseSkip{{Path: "2.1", Reason: matcher.NoiseSkipUnstableOrder}}) {
			t.Fatalf("%q -> %q: paths %v skipped %v; want %v, 2.1 UNSTABLE_ORDER", live, c.rec, paths, skipped, c.paths)
		}
	}
	// A default written out there, on one side or both, is the field held
	// there: it bounds no path learned from another occurrence.
	for _, rec := range []string{"2: {\n  1: {\n    1: 1\n    5: 0\n  }\n  1: {1: 2}\n}\n2: {\n  1: {5: 5}\n  1: {5: 6}\n}", "2: {\n  1: {1: 1}\n  1: {1: 2}\n}\n2: {\n  1: {5: 5}\n  1: {5: 6}\n}"} {
		live := "2: {\n  1: {1: 2}\n  1: {\n    1: 1\n    5: 0\n  }\n}\n2: {\n  1: {5: 7}\n  1: {5: 8}\n}"
		if paths, skipped := protoscopeNoisePathsWith(rec, live, implicitShapes, nil, false); !slices.Equal(paths, []string{"2.1.5"}) || !slices.Equal(skipped, []matcher.NoiseSkip{{Path: "2.1", Reason: matcher.NoiseSkipUnstableOrder}}) {
			t.Fatalf("%q -> %q: paths %v skipped %v; want [2.1.5], 2.1 UNSTABLE_ORDER", rec, live, paths, skipped)
		}
	}
	// A message only one side holds there is that field removed, not each
	// field inside it too.
	if paths, skipped := protoscopeNoisePathsWith("2: {\n  1: {\n    1: 1\n    6: {\n      1: 5\n      2: 6\n    }\n  }\n  1: {1: 2}\n}", "2: {\n  1: {1: 2}\n  1: {1: 1}\n}", nil, nil, false); len(paths) != 0 ||
		!slices.Equal(skipped, []matcher.NoiseSkip{{Path: "2.1", Reason: matcher.NoiseSkipUnstableOrder}, {Path: "2.1.6", Reason: matcher.NoiseSkipStructural}}) {
		t.Fatalf("a message removed in a reordered occurrence: paths %v skipped %v; want 2.1 UNSTABLE_ORDER, 2.1.6 STRUCTURAL", paths, skipped)
	}
	// A packed list (the schema's shape: a repeated scalar) is one field
	// holding every element: its elements in another order are its order
	// changing too, drifted or not; drifted in place, it is learned.
	packed := map[string]models.GrpcFieldShape{"2": {Kind: models.GrpcFieldScalar, Repeated: true}}
	fixed := map[string]models.GrpcFieldShape{"2": {Kind: models.GrpcFieldScalar, Repeated: true, Width: 4}}
	for _, tc := range []struct {
		name, rec, live string
		shapes          map[string]models.GrpcFieldShape
		order           bool
	}{
		{"varints swapped", "2: {`010203`}", "2: {`030102`}", packed, true},
		// The values both sides hold (1, 3) came in another order: a
		// reorder beside a drift, as a JSON array of scalars.
		{"varints swapped, one drifted", "2: {`010203`}", "2: {`030104`}", packed, true},
		{"varints slid", "2: {`010203`}", "2: {`020304`}", packed, false},
		{"varints drifted in place", "2: {`010203`}", "2: {`010204`}", packed, false},
		{"fixed32s swapped", "2: {`0100000002000000`}", "2: {`0200000001000000`}", fixed, true},
		{"fixed32s drifted in place", "2: {`0100000002000000`}", "2: {`0100000003000000`}", fixed, false},
	} {
		paths, skipped := protoscopeNoisePathsWith(tc.rec, tc.live, tc.shapes, nil, false)
		if tc.order && (len(paths) != 0 || !slices.Equal(skipped, []matcher.NoiseSkip{{Path: "2", Reason: matcher.NoiseSkipUnstableOrder}})) {
			t.Errorf("%s: paths %v skipped %v; want 2 UNSTABLE_ORDER", tc.name, paths, skipped)
		}
		if !tc.order && (!slices.Equal(paths, []string{"2"}) || len(skipped) != 0) {
			t.Errorf("%s: paths %v skipped %v; want [2]", tc.name, paths, skipped)
		}
	}
	// A list of another length in a reordered occurrence's elements is
	// refused as such, though it drifted in place elsewhere: written
	// unpacked, or packed.
	for _, tc := range []struct {
		name, rec, live string
		shapes          map[string]models.GrpcFieldShape
	}{
		{"unpacked", "2: {\n  1: {\n    1: 1\n    3: 5\n    3: 6\n  }\n  1: {\n    1: 2\n    3: 9\n  }\n}\n2: {\n  1: {3: 7}\n  1: {3: 8}\n}",
			"2: {\n  1: {\n    1: 2\n    3: 9\n  }\n  1: {\n    1: 1\n    3: 5\n    3: 6\n    3: 7\n  }\n}\n2: {\n  1: {3: 17}\n  1: {3: 18}\n}", nil},
		{"packed", "2: {\n  1: {\n    1: 1\n    3: {`0506`}\n  }\n  1: {\n    1: 2\n    3: {`09`}\n  }\n}\n2: {\n  1: {3: {`07`}}\n  1: {3: {`08`}}\n}",
			"2: {\n  1: {\n    1: 2\n    3: {`09`}\n  }\n  1: {\n    1: 1\n    3: {`050607`}\n  }\n}\n2: {\n  1: {3: {`11`}}\n  1: {3: {`12`}}\n}", map[string]models.GrpcFieldShape{"2.1.3": {Kind: models.GrpcFieldScalar, Repeated: true}}},
	} {
		if paths, skipped := protoscopeNoisePathsWith(tc.rec, tc.live, tc.shapes, nil, false); len(paths) != 0 || !slices.Contains(skipped, matcher.NoiseSkip{Path: "2.1.3", Reason: matcher.NoiseSkipArrayLength}) {
			t.Errorf("a list of another length in a reordered occurrence, %s: paths %v skipped %v; want 2.1.3 ARRAY_LENGTH", tc.name, paths, skipped)
		}
	}
	// A packed list in a list's elements is its elements, each at its
	// index, as written unpacked, for the order rule: each element holds
	// most of the other's list, but its id pairs it in place, so neither
	// encoding is reordered. Their values are then compared as the diff
	// reads each encoding: a packed list is one value, which drifted in
	// both elements, so it is learned; written unpacked, the elements that
	// held in place (4, 5 in the second) held beside one that drifted in
	// the same list: a list of scalars is named by one path and learned
	// whatever its elements held, so both encodings are learned.
	elemPacked := map[string]models.GrpcFieldShape{"4.3": {Kind: models.GrpcFieldScalar, Repeated: true}}
	for _, tc := range []struct {
		name, rec, live string
		paths           []string
		skipped         []matcher.NoiseSkip
	}{
		{"packed", "4: {\n  1: 1\n  3: {`010203`}\n}\n4: {\n  1: 2\n  3: {`040506`}\n}", "4: {\n  1: 1\n  3: {`040507`}\n}\n4: {\n  1: 2\n  3: {`040508`}\n}", []string{"4.3"}, nil},
		{"unpacked", "4: {\n  1: 1\n  3: 1\n  3: 2\n  3: 3\n}\n4: {\n  1: 2\n  3: 4\n  3: 5\n  3: 6\n}", "4: {\n  1: 1\n  3: 4\n  3: 5\n  3: 7\n}\n4: {\n  1: 2\n  3: 4\n  3: 5\n  3: 8\n}", []string{"4.3"}, nil},
	} {
		if paths, skipped := protoscopeNoisePathsWith(tc.rec, tc.live, elemPacked, nil, false); !slices.Equal(paths, tc.paths) || !slices.Equal(skipped, tc.skipped) {
			t.Errorf("elements holding most of another's list, %s: paths %v skipped %v; want %v %v", tc.name, paths, skipped, tc.paths, tc.skipped)
		}
	}
	// Order ignored, a packed list the matcher left as written (mergePacked)
	// holding its elements in another order is no drift: refused, not
	// learned, as a path would excuse any later value.
	if paths, skipped := protoscopeNoisePathsWith("2: {`010203`}", "2: {`030102`}", packed, nil, true); len(paths) != 0 || !slices.Equal(skipped, []matcher.NoiseSkip{{Path: "2", Reason: matcher.NoiseSkipOrderAmbiguous}}) {
		t.Errorf("ignoring order, a packed list left as written, permuted: paths %v skipped %v; want 2 ORDER_AMBIGUOUS", paths, skipped)
	}
	// A value its pattern allowed is no packed list: its mark's class is
	// not read as elements.
	if paths, skipped := protoscopeNoisePathsWith("2: "+noiseMark+": len", "2: {`6e6c65`}", packed, nil, false); !slices.Equal(paths, []string{"2"}) || len(skipped) != 0 {
		t.Errorf("a mark against a packed list: paths %v skipped %v; want [2]", paths, skipped)
	}
	// In a reordered occurrence an empty field is any length-delimited
	// field, and a value whose pattern names no wire class any field: no
	// field of another shape. Paired by its id, the element's field changed
	// value (the mark's path is the caller's to refuse as its pattern too
	// narrow), as in a list in order.
	for _, rec := range []string{"2: {\n  1: {\n    1: 1\n    6: {}\n  }\n  1: {1: 2}\n}", "2: {\n  1: {\n    1: 1\n    6: " + noiseMark + "\n  }\n  1: {1: 2}\n}"} {
		live := "2: {\n  1: {1: 2}\n  1: {\n    1: 1\n    6: {\"x\"}\n  }\n}"
		if paths, skipped := protoscopeNoisePathsWith(rec, live, nil, nil, false); !slices.Equal(paths, []string{"2.1.6"}) || !slices.Equal(skipped, []matcher.NoiseSkip{{Path: "2.1", Reason: matcher.NoiseSkipUnstableOrder}}) {
			t.Errorf("%q -> %q: paths %v skipped %v; want [2.1.6], 2.1 UNSTABLE_ORDER", rec, live, paths, skipped)
		}
	}
	// A map in a list's elements is its entries, in any order: entries in
	// another order are no element preferring another index.
	mapInList := "2: {\n  1: {\n    1: 1\n    4: {\n      1: {\"a\"}\n      2: 1\n    }\n    4: {\n      1: {\"b\"}\n      2: 2\n    }\n  }\n  1: {\n    1: 2\n    4: {\n      1: {\"b\"}\n      2: 2\n    }\n  }\n}"
	mapInListLive := "2: {\n  1: {\n    1: 7\n    4: {\n      1: {\"b\"}\n      2: 2\n    }\n    4: {\n      1: {\"a\"}\n      2: 1\n    }\n  }\n  1: {\n    1: 2\n    4: {\n      1: {\"b\"}\n      2: 2\n    }\n  }\n}"
	if _, skipped := protoscopeNoisePathsWith(mapInList, mapInListLive, nil, []string{"2.1.4"}, false); slices.Contains(skipped, matcher.NoiseSkip{Path: "2.1", Reason: matcher.NoiseSkipUnstableOrder}) {
		t.Errorf("a map's entries in another order in a list's element: skipped %v; want no 2.1 UNSTABLE_ORDER", skipped)
	}
	if _, skipped := protoscopeNoisePathsWith(mapInList, mapInListLive, nil, nil, false); !slices.Contains(skipped, matcher.NoiseSkip{Path: "2.1", Reason: matcher.NoiseSkipUnstableOrder}) {
		t.Errorf("the same entries, no map: skipped %v; want 2.1 UNSTABLE_ORDER", skipped)
	}
	// A map's entries (an opaque field), which the matcher may have sorted
	// even with order kept, have no order to have changed; nor has a list
	// inside an opaque field.
	mapRec, mapLive := "4: {\n  1: {\"a\"}\n  2: 2\n}\n4: {\n  1: {\"b\"}\n  2: 1\n}", "4: {\n  1: {\"a\"}\n  2: 1\n}\n4: {\n  1: {\"c\"}\n  2: 2\n}"
	if _, skipped := protoscopeNoisePathsWith(mapRec, mapLive, nil, []string{"4"}, false); slices.ContainsFunc(skipped, func(s matcher.NoiseSkip) bool { return s.Reason == matcher.NoiseSkipUnstableOrder }) {
		t.Fatalf("a map's entries: skipped %v; want no UNSTABLE_ORDER", skipped)
	}
	if _, skipped := protoscopeNoisePathsWith("9: {\n"+mapRec+"\n}", "9: {\n"+mapLive+"\n}", nil, []string{"9"}, false); slices.ContainsFunc(skipped, func(s matcher.NoiseSkip) bool { return s.Reason == matcher.NoiseSkipUnstableOrder }) {
		t.Fatalf("a list inside an opaque field: skipped %v; want no UNSTABLE_ORDER", skipped)
	}
	if _, skipped := protoscopeNoisePathsWith(mapRec, mapLive, nil, nil, false); !slices.Contains(skipped, matcher.NoiseSkip{Path: "4", Reason: matcher.NoiseSkipUnstableOrder}) {
		t.Fatalf("the same entries, no map: skipped %v; want 4 UNSTABLE_ORDER", skipped)
	}
	if paths, skipped := ProtoscopeNoisePaths("5: {\"b-old\"}\n5: {\"c\"}", "5: {\"c\"}\n5: {\"d-new\"}", true); !slices.Equal(paths, []string{"5"}) || len(skipped) != 0 {
		t.Fatalf("ignoring order, a list of strings: paths %v skipped %v; want [5]", paths, skipped)
	}
	// Any occurrence a message, the field occurring more than once: a list
	// of messages, whichever element is the message: its only field
	// drifted, so it shares nothing with the recorded one, and which
	// element became which is unknowable: the list is refused at its field
	// when ignoreOrdering is explicitly enabled in protoscopeNoisePathsWith.
	if paths, skipped := protoscopeNoisePathsWith("3: {\n  1: 5\n}\n3: {\"abc\"}", "3: {\n  1: 6\n}\n3: {\"abc\"}", nil, nil, true); len(paths) != 0 || len(skipped) != 1 || skipped[0] != (matcher.NoiseSkip{Path: "3", Reason: matcher.NoiseSkipOrderAmbiguous}) {
		t.Fatalf("ignoring order, a list of a message and a string: paths %v skipped %v; want 3 ORDER_AMBIGUOUS", paths, skipped)
	}
	if paths, skipped := ProtoscopeNoisePaths("1: 1\n8: {\n  1: 100\n}", "1: 1\n8: {\n  1: 200\n}", true); !slices.Equal(paths, []string{"8.1"}) || len(skipped) != 0 {
		t.Fatalf("ignoring order, a single message: paths %v skipped %v; want [8.1]", paths, skipped)
	}
	// Inside an occurrence whose elements no pairing tells apart (2.1 of
	// the first room, sharing nothing but a constant field), beside one
	// that pairs by field 4: a field that held there (the same values, or
	// absent where its default was written, implicit presence) bounds
	// nothing, and its drift in the paired occurrence is learned; one that
	// is a message there would have its path silence that message whole
	// (OVER_BROAD). The unpairable list is refused either way.
	unpairable := func(inner string, fields ...string) string {
		return "2: {\n  5: 1\n  1: {\n" + inner + "    6: {\"" + fields[0] + "\"}\n  }\n  1: {\n" + inner + "    6: {\"" + fields[1] + "\"}\n  }\n}\n"
	}
	paired := func(f, v1, v2 string) string {
		return "2: {\n  5: 2\n  1: {\n    4: 1\n    " + f + ": " + v1 + "\n  }\n  1: {\n    4: 2\n    " + f + ": " + v2 + "\n  }\n}"
	}
	ambiguous := matcher.NoiseSkip{Path: "2.1", Reason: matcher.NoiseSkipOrderAmbiguous}
	if paths, skipped := protoscopeNoisePathsWith(unpairable("    3: {9: 1}\n", "x", "y")+paired("3", "{\"s1\"}", "{\"s2\"}"), unpairable("    3: {9: 1}\n", "p", "q")+paired("3", "{\"t1\"}", "{\"s2\"}"), nil, nil, true); len(paths) != 0 ||
		!slices.Equal(skipped, []matcher.NoiseSkip{ambiguous, {Path: "2.1.3", Reason: matcher.NoiseSkipOverBroad}}) {
		t.Fatalf("a message in an unpairable occurrence, drifted as a value in a paired one: paths %v skipped %v; want 2.1 ORDER_AMBIGUOUS, 2.1.3 OVER_BROAD", paths, skipped)
	}
	if paths, skipped := protoscopeNoisePathsWith(unpairable("    3: {\"z\"}\n", "x", "y")+paired("3", "{\"s1\"}", "{\"s2\"}"), unpairable("    3: {\"z\"}\n", "p", "q")+paired("3", "{\"t1\"}", "{\"s2\"}"), nil, nil, true); !slices.Equal(paths, []string{"2.1.3"}) ||
		!slices.Equal(skipped, []matcher.NoiseSkip{ambiguous}) {
		t.Fatalf("a value held in an unpairable occurrence, drifted in a paired one: paths %v skipped %v; want [2.1.3], 2.1 ORDER_AMBIGUOUS", paths, skipped)
	}
	// A message in one element of an unpairable occurrence, bytes that
	// differ in the other: a path would still silence the message whole.
	mixedRec := "2: {\n  5: 1\n  1: {\n    3: {9: 1}\n    6: {\"x\"}\n  }\n  1: {\n    3: {\"a\"}\n    6: {\"y\"}\n  }\n}\n"
	mixedLive := "2: {\n  5: 1\n  1: {\n    3: {9: 1}\n    6: {\"p\"}\n  }\n  1: {\n    3: {\"b\"}\n    6: {\"q\"}\n  }\n}\n"
	if paths, skipped := protoscopeNoisePathsWith(mixedRec+paired("3", "{\"s1\"}", "{\"s2\"}"), mixedLive+paired("3", "{\"t1\"}", "{\"s2\"}"), nil, nil, true); len(paths) != 0 ||
		!slices.Equal(skipped, []matcher.NoiseSkip{ambiguous, {Path: "2.1.3", Reason: matcher.NoiseSkipOverBroad}}) {
		t.Fatalf("a message beside bytes that differ in an unpairable occurrence: paths %v skipped %v; want 2.1 ORDER_AMBIGUOUS, 2.1.3 OVER_BROAD", paths, skipped)
	}
	// The message only on the live side there: the same.
	liveRec := "2: {\n  5: 1\n  1: {\n    3: {}\n    6: {\"x\"}\n  }\n  1: {\n    3: {}\n    6: {\"y\"}\n  }\n}\n"
	liveLive := "2: {\n  5: 1\n  1: {\n    3: {9: 1}\n    6: {\"p\"}\n  }\n  1: {\n    3: {}\n    6: {\"q\"}\n  }\n}\n"
	if paths, skipped := protoscopeNoisePathsWith(liveRec+paired("3", "{\"s1\"}", "{\"s2\"}"), liveLive+paired("3", "{\"t1\"}", "{\"s2\"}"), nil, nil, true); len(paths) != 0 ||
		!slices.Contains(skipped, matcher.NoiseSkip{Path: "2.1.3", Reason: matcher.NoiseSkipOverBroad}) || !slices.Contains(skipped, ambiguous) {
		t.Fatalf("a message on the live side of an unpairable occurrence: paths %v skipped %v; want 2.1 ORDER_AMBIGUOUS, 2.1.3 OVER_BROAD", paths, skipped)
	}
	implicit := map[string]models.GrpcFieldShape{"2.1.7": {Kind: models.GrpcFieldScalar, ImplicitPresence: true}}
	if paths, skipped := protoscopeNoisePathsWith(unpairable("    7: 0\n", "x", "y")+paired("7", "3", "4"), unpairable("", "p", "q")+paired("7", "8", "4"), implicit, nil, true); !slices.Equal(paths, []string{"2.1.7"}) ||
		!slices.Equal(skipped, []matcher.NoiseSkip{ambiguous}) {
		t.Fatalf("a default written out in an unpairable occurrence, drifted in a paired one: paths %v skipped %v; want [2.1.7], 2.1 ORDER_AMBIGUOUS", paths, skipped)
	}
}
