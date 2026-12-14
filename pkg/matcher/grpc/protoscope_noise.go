package grpc

import (
	"slices"
	"sort"
	"strings"

	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
)

// ProtoscopeNoisePaths are the body noise paths, by field number ("5.9"),
// that excuse the difference between two protoscope messages as the matcher
// compared them (a failed GrpcData row's Expected and Actual: noise already
// taken out, canonicalized). It is how a learner of noise (k8s-proxy's
// auto-replay) learns noise for a gRPC body no schema decoded: the matcher
// honours such a path with no schema (body: ["8.2.1"]).
//
// A field a noise entry with patterns names stands, where its value matched,
// as a mark (stripNoisyBlocks) that differs from any value: a value outside
// the patterns comes back as that field's path, which the caller, holding
// the entry, refuses as the user's pattern being too narrow; the field
// missing from one side is a field removed or added.
//
// As matcher.BodyNoiseFromJSONDiff, only a value that drifted under an
// unchanged schema becomes a path; everything else is skipped with its
// reason, and the caller leaves the case failed:
//   - a body with no field-by-field reading (protoscopeFields), or a field
//     added, removed or of another wire shape: NoiseSkipStructural;
//   - a repeated field holding more or fewer occurrences (a field one side
//     holds once and the other more often too):
//     NoiseSkipArrayLength (a count is no drifting value);
//   - a repeated field whose values came back in another order:
//     NoiseSkipUnstableOrder (an order is no drifting value);
//   - a path that names a field occurrence that did not drift as well (a
//     path covers every element of a repeated field): NoiseSkipOverBroad;
//   - with ignoreOrdering (the replay's, as matcher.BodyNoiseFromJSONDiff
//     takes it), a path inside a repeated field of messages: the matcher
//     sorted the elements before pairing them, so which element drifted is
//     unknowable: NoiseSkipOrderAmbiguous. A repeated field of scalars,
//     strings or bytes is named by one path however its elements pair, and
//     is learned as such, as a JSON array of scalars is.
//
// Both results are sorted.
func ProtoscopeNoisePaths(expected, actual string, ignoreOrdering bool) (paths []string, skipped []matcher.NoiseSkip) {
	return protoscopeNoisePathsWith(expected, actual, nil, matcher.ResponseIgnoreOrdering(ignoreOrdering))
}

// protoscopeNoisePathsWith is ProtoscopeNoisePaths read with the recorded
// schema's field shapes (diffProtoscope), nil for none, and ignoreOrdering
// as the matcher used it.
func protoscopeNoisePathsWith(expected, actual string, shapes map[string]models.GrpcFieldShape, ignoreOrdering bool) (paths []string, skipped []matcher.NoiseSkip) {
	d, ok := diffProtoscope(expected, actual, shapes)
	if !ok {
		return nil, []matcher.NoiseSkip{{Reason: matcher.NoiseSkipStructural}}
	}
	structural := map[string]bool{}
	for _, set := range []map[string]bool{d.added, d.removed, d.typeChanges} {
		for np := range set {
			structural[np] = true
			skipped = append(skipped, matcher.NoiseSkip{Path: np, Reason: matcher.NoiseSkipStructural})
		}
	}
	for np := range d.countChanges {
		structural[np] = true
		skipped = append(skipped, matcher.NoiseSkip{Path: np, Reason: matcher.NoiseSkipArrayLength})
	}
	for np := range d.valueChanges {
		switch {
		case structural[np]:
		case ignoreOrdering && insideRepeatedMessage(np, d.repeatedMessages):
			skipped = append(skipped, matcher.NoiseSkip{Path: np, Reason: matcher.NoiseSkipOrderAmbiguous})
		case d.steady[np]:
			skipped = append(skipped, matcher.NoiseSkip{Path: np, Reason: matcher.NoiseSkipOverBroad})
		case reordered(d.expVals[np], d.actVals[np]):
			skipped = append(skipped, matcher.NoiseSkip{Path: np, Reason: matcher.NoiseSkipUnstableOrder})
		default:
			paths = append(paths, np)
		}
	}
	sort.Strings(paths)
	sort.Slice(skipped, func(i, j int) bool {
		if skipped[i].Path != skipped[j].Path {
			return skipped[i].Path < skipped[j].Path
		}
		return skipped[i].Reason < skipped[j].Reason
	})
	return paths, skipped
}

// insideRepeatedMessage reports whether noise path np lies inside one of
// repeated (a repeated field of messages, by noise path).
func insideRepeatedMessage(np string, repeated map[string]bool) bool {
	for i := strings.IndexByte(np, '.'); i >= 0; i = nextDot(np, i) {
		if repeated[np[:i]] {
			return true
		}
	}
	return false
}

// nextDot is the index of the first "." in s after index i, -1 for none.
func nextDot(s string, i int) int {
	if j := strings.IndexByte(s[i+1:], '.'); j >= 0 {
		return i + 1 + j
	}
	return -1
}

// reordered reports whether a repeated field's drifted occurrences hold the
// same values on both sides, in another order.
func reordered(exp, act []string) bool {
	if len(exp) < 2 || len(exp) != len(act) {
		return false
	}
	e, a := slices.Clone(exp), slices.Clone(act)
	slices.Sort(e)
	slices.Sort(a)
	return slices.Equal(e, a)
}
