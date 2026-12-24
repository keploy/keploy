package grpc

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/matcher"

	"go.keploy.io/server/v3/pkg/matcher/protobuf"
	"go.keploy.io/server/v3/pkg/models"
)

// Learning noise from a gRPC body difference. Shared by every learner of
// noise (enterprise's auto-noise, k8s-proxy's auto-replay), so each reads the
// same bodies and keeps the same paths.
//
// gRPC body noise is learned and stored by field number ("body.5.9"), the
// paths the comparison itself reads, with a schema or without one: a name
// is display only. Noise stored by name needed the recorded release's schema
// at every later replay to be translated back, and could not be learned at
// all for a service whose protos keploy never saw.

// NoiseFieldPaths are the body noise paths, by field number ("5.9"), that a
// failed gRPC result's body difference is learned as (NoisePaths,
// on the protoscope the comparison read), whether or not a schema decoded the
// bodies.
//
// why, with its refusal reason, says why the body can teach no noise at all:
//   - a stream of several messages, or one whose message count differs: no
//     body noise answers a count, and a path learned from one message would
//     apply to every message;
//   - bodies the test case's assertions did not compare (they replaced the
//     comparison): no body noise answers an assertion's failure.
//
// Otherwise skipped are the differences no path may excuse, each with its
// reason, as matcher.BodyNoiseFromJSONDiff gives them; the caller leaves the
// case failed when any is skipped. When the recorded side's schema read the
// bodies (Result.GrpcDecode), a path that steps past a field the schema says
// is a map, a Struct, a Value, a ListValue or an Any (OpaqueFieldNumbers)
// names an entry, not a field, and is skipped as unrepresentable; the field
// itself may be named whole. So is every path past the top level when that
// schema's walk was cut short (OpaqueFieldsComplete false), as it may not
// have reached such a field.
//
// ignoreOrdering is the replay's (test.ignoreOrdering), as
// matcher.BodyNoiseFromJSONDiff takes it, and as the comparison used it
// (Match): a list's elements in any order when it is on, in order when it is
// off, the recorded schema read or not.
func NoiseFieldPaths(r models.Result, ignoreOrdering bool) (paths []string, skipped []matcher.NoiseSkip, why string, reason models.NoiseFailureReason) {
	var row *models.BodyResult
	messages := 0
	for i, b := range r.BodyResult {
		if b.NotCompared {
			return nil, nil, "the test case's assertions replaced the comparison, so its bodies were not compared and no body noise answers its failure", models.NoiseFailureUnresolved
		}
		if !b.Normal && IsMessageCountRow(b) {
			return nil, nil, fmt.Sprintf("the stream carries %s, recorded %s: a count no body noise excuses", b.Actual, b.Expected), models.NoiseFailureUnresolved
		}
		if b.Type == models.GrpcData {
			messages++
			if !b.Normal {
				row = &r.BodyResult[i]
			}
		}
	}
	if messages > 1 {
		return nil, nil, fmt.Sprintf("the response is a stream of %d messages, and a path learned from one would apply to every message", messages), models.NoiseFailureUnresolved
	}
	if row == nil {
		return nil, nil, "", ""
	}
	if d := r.GrpcDecode; d != nil && d.ExpectedJSON != "" && jsonEqual(d.ExpectedJSON, d.ActualJSON) {
		// Read with their schemas, the bodies read the same: what differs
		// is no value the schema shows (an encoding, a bool written as 2,
		// a default written out), which no noise on a value answers.
		return nil, nil, "the bodies read the same with their schemas; what differs is no value body noise could name", models.NoiseFailureUnresolved
	}
	var opaque []string
	var shapes map[string]models.GrpcFieldShape
	cutShort := false
	if d := r.GrpcDecode; d != nil {
		// FieldShapes is set (non-nil) exactly when the recorded schema was
		// walked.
		opaque, shapes = d.OpaqueFieldNumbers, d.FieldShapes
		cutShort = d.FieldShapes != nil && !d.OpaqueFieldsComplete
	}
	learned, skipped := protobuf.NoisePathsWith(row.Expected, row.Actual, shapes, opaque, matcher.ResponseIgnoreOrdering(ignoreOrdering))
	if len(learned) > 0 && len(row.UnplacedNoise) > 0 {
		return nil, nil, fmt.Sprintf("the noise holds body fields by field name to value patterns (%s), which a replay with no schema cannot place: a field learned by number may be one of them, and its entry would overrule that pattern", strings.Join(row.UnplacedNoise, ", ")), models.NoiseFailurePatternTooNarrow
	}
	guarded := map[string]string{} // learned path -> the guarded field
	for _, p := range learned {
		if g := guardingEntry(p, row.NoiseGuards); g != "" {
			guarded[p] = g
		}
	}
	var exp, act shownFieldValues // walked once, for the refusals that show them
	if len(guarded) > 0 {
		exp, act = shownFieldValuesOf(row.Expected, guarded), shownFieldValuesOf(row.Actual, guarded)
	}
	for _, p := range learned {
		// A schema walk cut short (OpaqueFieldsComplete false) may not have
		// reached a map the path steps past: only a top-level field is sure
		// to be a field.
		if o := steppedPast(p, opaque); o != "" || (cutShort && strings.Contains(p, ".")) {
			skipped = append(skipped, matcher.NoiseSkip{Path: p, Reason: matcher.NoiseSkipUnrepresentable})
			continue
		}
		if g, ok := guarded[p]; ok {
			guard := row.NoiseGuards[g]
			skipped = append(skipped, matcher.NoiseSkip{Path: p, Reason: matcher.NoiseSkipPatternTooNarrow, Entry: guard.Entry, Unapplied: guard.Unapplied,
				Recorded: strings.Join(exp[p], ", "), Replayed: strings.Join(act[p], ", ")})
			continue
		}
		paths = append(paths, p)
	}
	sort.Slice(skipped, func(i, j int) bool {
		if skipped[i].Path != skipped[j].Path {
			return skipped[i].Path < skipped[j].Path
		}
		return skipped[i].Reason < skipped[j].Reason
	})
	return paths, skipped, "", ""
}

// jsonEqual reports whether two JSON documents hold the same values; a
// number is compared as written (json.Number), never rounded to a float64.
func jsonEqual(a, b string) bool {
	x, okX := decodeJSON(a)
	y, okY := decodeJSON(b)
	return okX && okY && reflect.DeepEqual(x, y)
}

func decodeJSON(s string) (any, bool) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil || dec.More() {
		return nil, false
	}
	return v, true
}

// guardingEntry is the field-number path of the field a pattern noise entry
// holds (BodyResult.NoiseGuards) that guards the field at path: the field
// itself, one it lies in, or one inside it. "" if none. An entry learned at
// path would excuse any value there, so it would overrule the pattern
// whichever way round the two nest.
func guardingEntry(path string, held map[string]models.NoiseGuard) string {
	guards := make([]string, 0, len(held))
	for g := range held {
		if g == path || strings.HasPrefix(path, g+".") || strings.HasPrefix(g, path+".") {
			guards = append(guards, g)
		}
	}
	if len(guards) == 0 {
		return ""
	}
	sort.Strings(guards)
	return guards[0]
}

// FieldValuesAt are the values of the field at a field-number path ("5.9")
// in protoscope text (a BodyResult row of a gRPC message), once each, at
// most maxShownValues of them ("…" after the last when there are more),
// each on one line and at most maxShownRunes long: what a refusal shows. A
// message is shown as its fields, text as itself (quoted when it holds a
// control character), bytes that are no UTF-8 as hex. A value a noise
// pattern allowed (the comparison kept a mark of it) is left out. None for
// text that is not wholly fields.
func FieldValuesAt(text, path string) []string {
	return shownFieldValuesOf(text, map[string]string{path: ""})[path]
}

const (
	maxShownValues = 5
	maxShownRunes  = 120
)

// shownFieldValues are a message's shown field values (FieldValuesAt) by
// field-number path.
type shownFieldValues map[string][]string

// shownFieldValuesOf shows the values of the fields at the paths want names
// (its keys) only: a value is cut short only once built, and a message's
// is all of its fields.
func shownFieldValuesOf(text string, want map[string]string) shownFieldValues {
	fields, ok := protobuf.Fields(text)
	if !ok {
		return shownFieldValues{}
	}
	keys := make([]string, 0, len(want))
	for k := range fields {
		if _, ok := want[protobuf.FieldNoisePath(k)]; ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := shownFieldValues{}
	more := map[string]bool{}
	for _, k := range keys {
		f := fields[k]
		if f.Kind == protobuf.KindNoise {
			continue
		}
		np, v := protobuf.FieldNoisePath(k), shownValue(f)
		switch {
		case slices.Contains(out[np], v):
		case len(out[np]) < maxShownValues:
			out[np] = append(out[np], v)
		default:
			more[np] = true
		}
	}
	for np := range more {
		out[np] = append(out[np], "…")
	}
	return out
}

func shownValue(f protobuf.Field) string {
	v := f.Value
	switch f.Kind {
	case protobuf.KindMessage:
		v = strings.Join(strings.Fields(protobuf.StripComments(f.Inner)), " ")
	case protobuf.KindGroup:
		v = "a group"
	case protobuf.KindEmpty:
		v = `""`
	case protobuf.KindBytes:
		switch {
		case !utf8.ValidString(v):
			v = "0x" + hex.EncodeToString([]byte(v))
		case strings.IndexFunc(v, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0:
			v = strconv.Quote(v)
		}
	}
	if r := []rune(v); len(r) > maxShownRunes {
		v = string(r[:maxShownRunes]) + "…"
	}
	return v
}

// steppedPast is the opaque field path ("4") path steps past ("4.2"), "" if
// none.
func steppedPast(path string, opaque []string) string {
	for _, o := range opaque {
		if strings.HasPrefix(path, o+".") {
			return o
		}
	}
	return ""
}

// Deprecated: gRPC body noise is learned by field number: NoiseFieldPaths.
// NoiseBodies, with TranslatablePaths, learned it by field name, which a
// replay with no schema cannot translate back.
//
// NoiseBodies are the bodies a gRPC body difference is learned from: the
// decoded JSON the replay showed them as (Result.GrpcDecode). why, with its
// refusal reason, says why none can be:
//   - a stream of several messages, or one whose message count differs:
//     GrpcDecode holds one message, so the others' differences cannot be
//     read, and no body noise answers a count;
//   - bodies the test case's assertions did not compare (they replaced the
//     comparison): no body noise answers an assertion's failure;
//   - bodies not decoded (no schema): the recorded protoscope is no JSON;
//   - each side decoded with another schema: a field renamed, or defined on
//     one side only, yields a name the replay cannot translate (it
//     translates through the recorded side's schema), which the matcher
//     would still accept here, a false "resolved".
func NoiseBodies(r models.Result) (expected, actual, why string, reason models.NoiseFailureReason) {
	messages := 0
	for _, b := range r.BodyResult {
		if b.NotCompared {
			return "", "", "the test case's assertions replaced the comparison, so its bodies were not compared and no body noise answers its failure", models.NoiseFailureUnresolved
		}
		if b.Type == models.GrpcData {
			messages++
		}
		// The stream's message count differs (the matcher's count row, beside
		// the rows of the messages both sides have): no body noise answers it.
		if !b.Normal && IsMessageCountRow(b) {
			return "", "", fmt.Sprintf("the stream carries %s, recorded %s: a count no body noise excuses", b.Actual, b.Expected), models.NoiseFailureUnresolved
		}
	}
	if messages > 1 {
		return "", "", fmt.Sprintf("the response is a stream of %d messages, and only one of its messages is decoded", messages), models.NoiseFailureUnresolved
	}
	d := r.GrpcDecode
	if d == nil || d.ExpectedJSON == "" || d.ActualJSON == "" {
		return "", "", "the bodies were not decoded with a schema, so they have no field names (give the run --proto-dir, or upload the release's protos with keploy proto upload)", models.NoiseFailureNonJSONBody
	}
	if d.Expected == "" || d.Expected != d.Actual {
		return "", "", fmt.Sprintf("the two sides were decoded with different schemas (%q and %q), so a field name may not translate to the recorded field", d.Expected, d.Actual), models.NoiseFailureUnresolved
	}
	return d.ExpectedJSON, d.ActualJSON, "", ""
}

// Deprecated: gRPC body noise is learned by field number: NoiseFieldPaths.
//
// TranslatablePaths keeps the learned paths the replay can translate to
// field numbers: none reaching a field the schema does not define (shown as
// "#<number>"), and none whose first field is absent from the recorded
// message (expected), which its schema may not name. The others are returned
// apart.
//
// opaque are the fields a path may name whole but not step past (a map, a
// Struct, an Any: GrpcDecodeInfo.OpaqueFields). When the replay could not
// list them all (opaqueComplete false: a recursive or very large schema), a
// path of more than one field might step past one it did not list, so only
// top-level fields are kept.
func TranslatablePaths(paths []string, expected string, opaque []string, opaqueComplete bool) (kept, dropped []string) {
	var top map[string]any
	_ = json.Unmarshal([]byte(expected), &top)
	present := make(map[string]bool, len(top))
	for k := range top {
		present[strings.ToLower(k)] = true
	}
	for _, p := range paths {
		segs := strings.Split(p, ".")
		ok := present[strings.ToLower(segs[0])]
		for _, seg := range segs {
			if strings.HasPrefix(seg, "#") {
				ok = false
				break
			}
		}
		// A step past a map, Struct or Any names a key, not a field: the
		// replay translates the field whole and refuses the step.
		for _, o := range opaque {
			if ok && strings.HasPrefix(strings.ToLower(p), strings.ToLower(o)+".") {
				ok = false
			}
		}
		if !opaqueComplete && len(segs) > 1 {
			ok = false
		}
		if ok {
			kept = append(kept, p)
		} else {
			dropped = append(dropped, p)
		}
	}
	return kept, dropped
}
