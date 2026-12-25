package matcher

import (
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils/textcut"
)

// pathReport holds extra metadata collected during JSONFieldDiffsWithTypeStrict
// and left nil on matching/count paths so hot-path allocations and struct size
// stay identical to main.
type pathReport struct {
	// strictValues holds the scalar stringified value for type-strict
	// (learned-dynamic) primitives so missing and type-changed diffs keep
	// their recorded/live values without affecting diffMaps value suppression.
	strictValues map[string]string
	// containers holds the JSON container kind ("object" or "array") for
	// container paths (both empty and non-empty) so scalar<->container and
	// object<->array shape changes are reported as one type_changed diff
	// rather than removed + added leaves.
	containers map[string]string
}

type pathMaps struct {
	types  map[string]string // path -> type ("string","number","boolean","null")
	values map[string]string // path -> scalar stringified value (only for non-typeStrict primitives)
	// observed holds, in traversal order, every scalar an array folded into
	// the same path (an array's elements share one "[]" path). It is set only
	// when a second scalar reaches a path, so non-array comparisons allocate
	// nothing extra; types and values keep the last occurrence as before.
	observed map[string][]scalarObs
	// report is non-nil only when collecting for JSONFieldDiffsWithTypeStrict.
	report *pathReport
	// coveredTypes and coveredValues hold, as types and values do, the
	// scalars a pattern-guarded noise entry matched. They are set aside, not
	// dropped: a pattern excuses a field only when the recorded and the live
	// side each match it (bothSides), which one side cannot tell alone. Nil
	// until a pattern matches.
	coveredTypes  map[string]string
	coveredValues map[string]string
}

func newPathMaps() pathMaps {
	return pathMaps{types: map[string]string{}, values: map[string]string{}}
}

// scalarObs is one scalar leaf an array folded into a path.
type scalarObs struct {
	typ, val string
}

// recordScalar stores a scalar leaf at path, keeping the last occurrence in
// types/values as the path maps always have and remembering the sequence
// when an array folds more than one scalar into the path.
func recordScalar(out *pathMaps, path, typ, val string, typeStrict bool) {
	if prevType, ok := out.types[path]; ok {
		seq := out.observed[path]
		if seq == nil {
			if out.observed == nil {
				out.observed = map[string][]scalarObs{}
			}
			seq = []scalarObs{{typ: prevType, val: out.values[path]}}
		}
		out.observed[path] = append(seq, scalarObs{typ: typ, val: val})
	}
	out.types[path] = typ
	if !typeStrict {
		out.values[path] = val
	} else if out.report != nil {
		if out.report.strictValues == nil {
			out.report.strictValues = map[string]string{}
		}
		out.report.strictValues[path] = val
	}
}

// scalarObsAt is the sequence of scalars a path holds: the collected
// observations when an array folded several into it, else its single last one.
func scalarObsAt(m pathMaps, path string) []scalarObs {
	if seq := m.observed[path]; len(seq) > 0 {
		return seq
	}
	typ, ok := m.types[path]
	if !ok {
		return nil
	}
	return []scalarObs{{typ: typ, val: m.values[path]}}
}

// obsEqual reports whether two scalar observations are the same under the
// comparison diffMaps applies: same type and value, numbers by mathematical
// value. withValues is false for a type-strict path, whose value is ignored.
func obsEqual(a, b scalarObs, withValues bool) bool {
	if a.typ != b.typ {
		return false
	}
	if !withValues || a.val == b.val {
		return true
	}
	if a.typ == "number" {
		return equalJSONNumbers(json.Number(a.val), json.Number(b.val))
	}
	return false
}

// foldedScalars compares every scalar an array folded into path, not only the
// last one. equal is false when the two sequences differ; sameTypes is false
// when they differ in type anywhere (not just in value or count). With
// ignoreOrdering the sequences are compared as multisets, as the matcher pairs
// reordered array elements: a reorder is not a change.
func foldedScalars(exp, act pathMaps, path string, ignoreOrdering bool) (equal, sameTypes bool) {
	if _, ok := exp.observed[path]; !ok {
		if _, ok := act.observed[path]; !ok {
			// One scalar per side, already compared by type and last value.
			return true, true
		}
	}
	eo, ao := scalarObsAt(exp, path), scalarObsAt(act, path)
	_, eHasValues := exp.values[path]
	_, aHasValues := act.values[path]
	withValues := eHasValues || aHasValues
	if ignoreOrdering {
		// The matcher pairs reordered elements by content, so compare the
		// folded scalars as multisets: sorting both sequences by type and
		// value pairs them up in any order.
		eo, ao = sortedObs(eo), sortedObs(ao)
	}
	n := len(eo)
	if len(ao) > n {
		n = len(ao)
	}
	sameTypes = true
	for i := 0; i < n; i++ {
		if i >= len(eo) || i >= len(ao) {
			return false, sameTypes
		}
		if eo[i].typ != ao[i].typ {
			sameTypes = false
			return false, false
		}
		if !obsEqual(eo[i], ao[i], withValues) {
			return false, sameTypes
		}
	}
	return true, true
}

// sortedObs is a copy of s ordered by type, then by canonical value, so two
// sequences holding the same observations in any order compare equal index by
// index under obsEqual.
func sortedObs(s []scalarObs) []scalarObs {
	out := append([]scalarObs(nil), s...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].typ != out[j].typ {
			return out[i].typ < out[j].typ
		}
		return canonicalFieldValue(out[i].typ, out[i].val) < canonicalFieldValue(out[j].typ, out[j].val)
	})
	return out
}

// coveredOnly reports whether every scalar m holds at path is one a
// pattern-guarded noise entry matched.
func (m *pathMaps) coveredOnly(path string) bool {
	if _, plain := m.types[path]; plain {
		return false
	}
	_, covered := m.coveredTypes[path]
	return covered
}

// collectBoth collects the recorded (exp) and the live (act) document under
// one noise index and applies bothSides to them.
func collectBoth(exp, act interface{}, ni noiseIndex) (expMaps, actMaps pathMaps) {
	return collectBothWithDetails(exp, act, ni, false)
}

func collectBothWithDetails(exp, act interface{}, ni noiseIndex, reportDetails bool) (expMaps, actMaps pathMaps) {
	expMaps, actMaps = newPathMaps(), newPathMaps()
	if reportDetails {
		expMaps.report, actMaps.report = &pathReport{}, &pathReport{}
	}
	collectJSON(exp, "", ni, &expMaps, nil)
	collectJSON(act, "", ni, &actMaps, ni.recordedPaths(exp))
	bothSides(&expMaps, &actMaps)
	return expMaps, actMaps
}

// recordedPaths is the path of every node of the recorded document exp, as
// collectJSON names paths, which collectJSON needs to read the live document
// as the matcher does: an entry naming id keys excuses a node only where the
// recording has it (noiseIndex.matchAdded). nil when ni holds no such entry.
func (ni noiseIndex) recordedPaths(exp interface{}) map[string]bool {
	if !ni.idKeys {
		return nil
	}
	out := map[string]bool{}
	eachNodePath(exp, "", func(p string) { out[p] = true })
	return out
}

// eachNodePath calls fn with the path of every node of v below its root, as
// collectJSON names it: an object's member by key, an array's elements under
// "[]".
func eachNodePath(v interface{}, path string, fn func(path string)) {
	switch t := v.(type) {
	case map[string]interface{}:
		for k, child := range t {
			p := k
			if path != "" {
				p = path + "." + k
			}
			fn(p)
			eachNodePath(child, p, fn)
		}
	case []interface{}:
		p := path + "[]"
		if len(t) > 0 {
			fn(p)
		}
		for _, e := range t {
			eachNodePath(e, p, fn)
		}
	}
}

// bothSides decides the scalars a pattern-guarded noise entry matched on
// either side. A pattern says the field may vary within it, so it excuses a
// path only when every scalar both sides hold there matches it. Anywhere else
// the matched scalars are compared like any other: the recorded id 1 under
// {"id": ["^1$"]} against a live id 2 is a changed value, not a recorded id
// hidden and a live one added, and a matched field the other side lacks is
// missing from it. A scalar that did not match keeps its place before one
// that did, as before.
func bothSides(exp, act *pathMaps) {
	// A path is restored on a side that holds only matched scalars there when
	// the other side does not, so restoring exp first cannot change what act
	// decides: act was not matched-only at any path exp restores.
	restore := func(m, other *pathMaps) {
		for p, typ := range m.coveredTypes {
			if _, plain := m.types[p]; plain || other.coveredOnly(p) {
				continue
			}
			m.types[p] = typ
			if v, ok := m.coveredValues[p]; ok {
				m.values[p] = v
			}
		}
	}
	restore(exp, act)
	restore(act, exp)
}

func ComputeFailureAssessmentJSON(expJSON, actJSON string, bodyNoise map[string][]string, ignoreOrdering bool) (*models.FailureAssessment, error) {
	// Quick exit if either side isn't JSON
	if !json.Valid([]byte(expJSON)) || !json.Valid([]byte(actJSON)) {
		return nil, nil
	}

	exp, err := UnmarshallJSON(expJSON, nil)
	if err != nil {
		return nil, err
	}
	act, err := UnmarshallJSON(actJSON, nil)
	if err != nil {
		return nil, err
	}

	idx := buildNoiseIndex(bodyNoise, nil) // already in matcher/utils.go

	// collectBoth, reading first where the live side holds only values a
	// pattern matched: the reasons below name the other side there.
	expMaps, actMaps := newPathMaps(), newPathMaps()
	collectJSON(exp, "", idx, &expMaps, nil)
	collectJSON(act, "", idx, &actMaps, idx.recordedPaths(exp))
	liveIn := map[string]bool{}
	for p := range actMaps.coveredTypes {
		liveIn[p] = actMaps.coveredOnly(p)
	}
	bothSides(&expMaps, &actMaps)

	added, removed, typeChanges, valueChanges := diffMaps(expMaps, actMaps, ignoreOrdering)

	assess := &models.FailureAssessment{
		AddedFields:   added,
		RemovedFields: removed,
		TypeChanges:   typeChanges,
		ValueChanges:  valueChanges,
	}

	hasAdded := len(added) > 0
	hasRemoved := len(removed) > 0
	hasType := len(typeChanges) > 0
	hasValue := len(valueChanges) > 0

	// The path maps above keep one value per path, an array's elements
	// folded into one "[]" path (and foldedScalars compares every element
	// folded there); they cannot pair reordered elements, so they read a
	// reordered array as changed values. "Only new fields were added" is
	// decided by containment instead (JSONContainsWithNoiseControl, with the
	// noise and the ordering the comparison applied): every recorded value
	// is still where it was, element for element, and the answer differs
	// only by members it added. keploy test's additive-schema auto-pass
	// trusts this grade (Low), so it passes nothing else.
	contains, decided, _ := JSONContainsWithNoiseControl(NewValidatedJSON(exp, act), bodyNoise, ignoreOrdering, nil)
	samePaths := !hasAdded && !hasRemoved && !hasType && !hasValue
	if decided && contains && !hasRemoved && !hasType {
		// The values the path maps call changed are how they fold arrays
		// (a reordered array): every recorded value is still there. A field
		// they read as removed or retyped keeps its HIGH grade below, as on
		// main, so neither the auto-pass nor an auto-replay's noise learning
		// (which skips HIGH) treats it as new fields only.
		assess.ValueChanges = nil
		if hasAdded || hasValue {
			// A folded value that is not merely reordered (an element gained
			// a field, say) is still a difference: grading it identical would
			// pass a test the matcher failed. Keep main's additive grade.
			assess.Reasons = []string{"Backward-compatible: only new fields added."}
			assess.Category = []models.FailureCategory{models.SchemaAdded}
			assess.Risk = models.Low
		} else {
			assess.Reasons = []string{"Schema and values are identical."}
			assess.Category = []models.FailureCategory{models.SchemaUnchanged}
			assess.Risk = models.None
		}
		return assess, nil
	}
	notContained := ""
	switch {
	case !decided:
		notContained = "Not graded as only new fields: the response's arrays hold too many elements to pair one by one, so it was not verified that nothing but new fields changed."
	case !contains:
		notContained = "An array no longer holds what it held, element for element: a value, a field or an element of it changed."
	}

	// Build reasons (human friendly)
	if hasRemoved {
		assess.Reasons = append(assess.Reasons, "Removed fields: "+strings.Join(removed, ", "))
	}
	if hasType {
		assess.Reasons = append(assess.Reasons, "Type changes at: "+strings.Join(typeChanges, ", "))
	}
	if hasAdded && !hasRemoved && !hasType && hasValue {
		assess.Reasons = append(assess.Reasons, "Backward-compatible (with value differences): new fields plus value changes on existing fields.")
	}
	if !hasAdded && !hasRemoved && !hasType && hasValue {
		assess.Reasons = append(assess.Reasons, "Schema identical; only values changed.")
	}
	if samePaths && notContained == "" {
		assess.Reasons = append(assess.Reasons, "Schema and values are identical.")
	}
	if notContained != "" && (!decided || (!hasRemoved && !hasType)) {
		// That the arrays no longer hold the recording, element for element
		// (even when a folded value path is already named below), or went
		// unpaired.
		assess.Reasons = append(assess.Reasons, notContained)
	}

	// Categorize per spec:
	// - Schema Changes (removed/type change) -> High
	// - Schema Same (value-only)             -> Medium
	// - Schema Addition:
	//     * only new fields                  -> Low (contained, above)
	//     * new + some value changes        -> Medium
	// - No differences at all               -> SchemaUnchanged / None
	switch {
	case hasRemoved || hasType:
		assess.Category = []models.FailureCategory{models.SchemaBroken}
		assess.Risk = models.High

	case samePaths && notContained == "":
		assess.Category = []models.FailureCategory{models.SchemaUnchanged}
		assess.Risk = models.None

	case !hasAdded:
		// Values changed: by the path maps, or inside an array they fold.
		assess.Category = []models.FailureCategory{models.SchemaUnchanged}
		assess.Risk = models.Medium

	default:
		// New fields, and values changed besides: by the path maps, or
		// inside an array they fold.
		assess.Category = []models.FailureCategory{models.SchemaAdded}
		assess.Risk = models.Medium
	}

	// A field the noise applied to this test lets vary only within patterns is compared
	// when a side's value is outside them: name the field, the patterns and
	// that side, as mock matching does.
	changed := slices.Concat(removed, typeChanges, valueChanges, added)
	assess.Reasons = append(assess.Reasons, bodyPatternWhys(idx, bodyNoise, expMaps, actMaps, liveIn, changed)...)

	return assess, nil
}

// ChangedJSONFieldPaths returns the set of dot-delimited field paths that
// differ between two JSON bodies — value changes, type changes, and removed
// fields (pure additions are NOT returned, since a brand-new field is not
// "noise" the way a drifting value is). Array elements normalize to a "[]"
// suffix (collectJSON's convention), so per-index churn collapses to a single
// path. `known` is the already-flagged noise (path -> regex list): any path
// matched by it is excluded from the diff so re-runs don't re-report it.
// Returns nil if either side isn't valid JSON. Paths are root-relative (no
// "body." prefix) — callers add the prefix to match the testcase convention.
// `typeStrict` names learned-dynamic paths: their VALUE is ignored but their
// TYPE must still match, so a value change on them is tolerated while a type
// change (or removal) is reported. A path is resolved under the same
// most-specific-first ordering as `known`, so a more-specific `known` entry wins
// over a less-specific type-strict one.
// excludeRecordedValue, when non-nil, is consulted with the recorded
// (expected) scalar value of each changed path — returning true drops that
// path. This lets the proxy exclude fields the enterprise obfuscator already
// redacted (recorded value matches a Mock.Noise regex) so secret fields are
// not re-flagged as schema noise. (Note: for a type-strict path the recorded
// value is not captured, so excludeRecordedValue cannot apply to it.)
// valueChangesOnly, when true, returns only fields whose VALUE drifted (same
// type) — not type changes or removed fields. The auto-noising LEARN pass uses
// it so a field that changed type (or vanished) is a real difference, never
// learned as ignorable noise; enforcement passes false to see every drift.
func ChangedJSONFieldPaths(expJSON, actJSON string, known map[string][]string, typeStrict map[string]struct{}, valueChangesOnly bool, excludeRecordedValue func(string) bool) []string {
	if !json.Valid([]byte(expJSON)) || !json.Valid([]byte(actJSON)) {
		return nil
	}

	exp, err := UnmarshallJSON(expJSON, nil)
	if err != nil {
		return nil
	}
	act, err := UnmarshallJSON(actJSON, nil)
	if err != nil {
		return nil
	}
	return ChangedDecodedJSONFieldPaths(exp, act, known, typeStrict, valueChangesOnly, excludeRecordedValue)
}

// ChangedDecodedJSONFieldPaths is ChangedJSONFieldPaths over two bodies
// already decoded, each by json.Unmarshal into an interface{}: a body
// compared with many others is decoded once. It only reads exp and act.
func ChangedDecodedJSONFieldPaths(exp, act interface{}, known map[string][]string, typeStrict map[string]struct{}, valueChangesOnly bool, excludeRecordedValue func(string) bool) []string {
	idx := buildNoiseIndex(known, nil)
	// typeStrict paths are LEARNED-dynamic: their VALUE is ignored but their TYPE
	// must match. Marked on the index so they resolve under the same
	// most-specific-first ordering as user/regex noise — a more-specific user entry
	// still wins and keeps its own semantics. Empty => behaviour is unchanged.
	idx.markTypeStrict(typeStrict)

	expMaps, actMaps := collectBoth(exp, act, idx)

	_, removed, typeChanges, valueChanges := diffMaps(expMaps, actMaps, false)

	// live is the live document read alone, each scalar a pattern-guarded
	// entry matched set aside: whether the live value at a path is inside
	// its patterns, which bothSides no longer tells. Read on first need.
	live := sync.OnceValue(func() pathMaps {
		m := newPathMaps()
		collectJSON(act, "", idx, &m, idx.recordedPaths(exp))
		return m
	})
	// heldRecorded is the paths where the recorded document, read alone,
	// holds a scalar outside a pattern-guarded entry's patterns that the
	// obfuscator did not redact: wherever it stands in an array, which the
	// path maps, holding one value per path, do not tell. Read on first
	// need.
	heldRecorded := sync.OnceValue(func() map[string]bool {
		out := map[string]bool{}
		eachJSONScalar(exp, "", func(path string, v interface{}) {
			regs, _, _ := idx.matchKind(strings.ToLower(path))
			str, _ := jsonScalarToString(v)
			if _, val := scalarTypeValue(v); !anyRegexpMatchStr(str, regs) && !excludeRecordedValue(val) {
				out[path] = true
			}
		})
		return out
	})
	// recordedAt is the recorded scalars a path's change comes from: for a
	// path an array folded several scalars into, every observation that
	// differs from the live side's, in order; elsewhere its single value.
	// Collecting all of them (not only the last) keeps a non-redacted change
	// in an earlier element from being hidden by a redacted later one.
	recordedAt := func(path string) ([]string, bool) {
		v, ok := expMaps.values[path]
		if !ok {
			return nil, false
		}
		if _, folded := expMaps.observed[path]; !folded {
			if _, foldedLive := actMaps.observed[path]; !foldedLive {
				return []string{v}, true
			}
		}
		seqE, seqA := scalarObsAt(expMaps, path), scalarObsAt(actMaps, path)
		n := len(seqE)
		if len(seqA) > n {
			n = len(seqA)
		}
		var out []string
		for i := 0; i < n; i++ {
			if i >= len(seqE) {
				continue
			}
			if i >= len(seqA) || !obsEqual(seqE[i], seqA[i], true) {
				out = append(out, seqE[i].val)
			}
		}
		if len(out) == 0 {
			out = []string{v}
		}
		return out, true
	}
	keep := func(path string) bool {
		if excludeRecordedValue == nil {
			return true
		}
		vals, ok := recordedAt(path)
		if !ok {
			return true
		}
		// Keep the path as soon as one differing recorded value is not
		// excluded: a redacted element excuses only itself.
		for _, v := range vals {
			if !excludeRecordedValue(v) {
				return true
			}
		}
		// Every differing recorded value was redacted, so none is
		// compared. Where an entry with patterns guards the path, the live
		// value alone is held to them, and so is every recorded value
		// there it did not redact: one outside them, or none, is a change.
		if regs, _, _ := idx.matchKind(strings.ToLower(path)); len(regs) == 0 {
			return false
		}
		if heldRecorded()[path] {
			return true
		}
		m := live()
		return !m.coveredOnly(path)
	}

	groups := [][]string{valueChanges, typeChanges, removed}
	if valueChangesOnly {
		groups = [][]string{valueChanges}
	}
	out := make([]string, 0, len(valueChanges)+len(typeChanges)+len(removed))
	for _, group := range groups {
		for _, p := range group {
			if keep(p) {
				out = append(out, p)
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

const redactedDiffValue = "(redacted)"

// JSONFieldDiffs returns field-level diffs between two JSON documents with
// recorded/live values attached, for mock-mismatch reporting. It walks both
// documents with the same traversal as ComputeFailureAssessmentJSON (arrays
// normalize to a "[]" path suffix) and skips paths covered by `known` noise
// (path -> regex list, root-relative). `pathPrefix` (e.g. "body.") is
// prepended to every returned path so the result lines up with the noise
// config vocabulary. Values are truncated to at most maxVal bytes (cut at a
// rune boundary) to keep reports and yaml output bounded. Returns nil when
// either side isn't valid JSON.
func JSONFieldDiffs(expJSON, actJSON string, known map[string][]string, pathPrefix string, maxVal int) []models.MockFieldDiff {
	return jsonFieldDiffs(expJSON, actJSON, known, nil, pathPrefix, maxVal, false, nil)
}

// JSONFieldDiffsWithTypeStrict is JSONFieldDiffs where paths in `typeStrict`
// (learned-dynamic paths, also carried in `known`) ignore same-type value
// drift while still reporting missing fields and JSON type changes, including
// scalar-to-container, container-to-scalar, and object-to-array/array-to-object
// shape changes.
func JSONFieldDiffsWithTypeStrict(expJSON, actJSON string, known map[string][]string, typeStrict map[string]struct{}, pathPrefix string, maxVal int) []models.MockFieldDiff {
	return jsonFieldDiffs(expJSON, actJSON, known, typeStrict, pathPrefix, maxVal, true, nil)
}

// JSONFieldDiffsWithTypeStrictRedacted is JSONFieldDiffsWithTypeStrict where
// `redactValue`, when non-nil, is consulted with each uncut scalar value BEFORE
// maxVal truncation. Returning true replaces that scalar with "(redacted)" (or
// "<type>: (redacted)" on type_changed diffs), so maxVal truncation only ever
// applies to values already judged printable.
func JSONFieldDiffsWithTypeStrictRedacted(expJSON, actJSON string, known map[string][]string, typeStrict map[string]struct{}, pathPrefix string, maxVal int, redactValue func(string) bool) []models.MockFieldDiff {
	return jsonFieldDiffs(expJSON, actJSON, known, typeStrict, pathPrefix, maxVal, true, redactValue)
}

// foldedDiffObs finds the folded scalar observations to report at path when
// the last one on both sides agrees (so the old last-value maps saw no
// difference) while an earlier element in the array did. found is false when
// the last observations differ too: those keep the last-value maps' report.
func foldedDiffObs(exp, act pathMaps, path string) (eo, ao scalarObs, found bool) {
	seqE, seqA := scalarObsAt(exp, path), scalarObsAt(act, path)
	if len(seqE) == 0 || len(seqA) == 0 {
		return eo, ao, false
	}
	_, eHasValues := exp.values[path]
	_, aHasValues := act.values[path]
	withValues := eHasValues || aHasValues
	if !obsEqual(seqE[len(seqE)-1], seqA[len(seqA)-1], withValues) {
		return eo, ao, false
	}
	n := len(seqE)
	if len(seqA) > n {
		n = len(seqA)
	}
	for i := 0; i < n; i++ {
		switch {
		case i >= len(seqE):
			return scalarObs{val: missingElement}, seqA[i], true
		case i >= len(seqA):
			return seqE[i], scalarObs{val: missingElement}, true
		case !obsEqual(seqE[i], seqA[i], withValues):
			return seqE[i], seqA[i], true
		}
	}
	return eo, ao, false
}

// missingElement is reported for the side an array's folded path has no
// element on, so it does not read like an empty-string value.
const missingElement = "<missing element>"

func jsonFieldDiffs(expJSON, actJSON string, known map[string][]string, typeStrict map[string]struct{}, pathPrefix string, maxVal int, reportDetails bool, redactValue func(string) bool) []models.MockFieldDiff {
	if !json.Valid([]byte(expJSON)) || !json.Valid([]byte(actJSON)) {
		return nil
	}

	exp, err := UnmarshallJSON(expJSON, nil)
	if err != nil {
		return nil
	}
	act, err := UnmarshallJSON(actJSON, nil)
	if err != nil {
		return nil
	}

	idx := buildNoiseIndex(known, nil)
	idx.markTypeStrict(typeStrict)

	expMaps, actMaps := collectBothWithDetails(exp, act, idx, reportDetails)

	added, removed, typeChanges, valueChanges := diffMaps(expMaps, actMaps, false)

	trunc := func(s string) string {
		if maxVal <= 0 || len(s) <= maxVal {
			return s
		}
		// Never split a multi-byte UTF-8 character: invalid UTF-8 here
		// would garble the report yaml/json encoders downstream.
		return textcut.Prefix(s, maxVal) + "…"
	}
	formatScalar := func(raw string) string {
		if redactValue != nil && redactValue(raw) {
			return redactedDiffValue
		}
		return trunc(raw)
	}
	formatTyped := func(typ, raw string) string {
		if typ == "" {
			return trunc(raw)
		}
		if redactValue != nil && redactValue(raw) {
			return typ + ": " + redactedDiffValue
		}
		return trunc(typ + ": " + raw)
	}
	valueOf := func(m pathMaps, p string) string {
		if v, ok := m.values[p]; ok {
			return v
		}
		if m.report == nil {
			return ""
		}
		return m.report.strictValues[p]
	}

	var out []models.MockFieldDiff
	for _, p := range valueChanges {
		expected, actual := expMaps.values[p], actMaps.values[p]
		if eo, ao, ok := foldedDiffObs(expMaps, actMaps, p); ok {
			expected, actual = eo.val, ao.val
		}
		out = append(out, models.MockFieldDiff{
			Path:     pathPrefix + p,
			Kind:     models.DiffKindValueChanged,
			Expected: formatScalar(expected),
			Actual:   formatScalar(actual),
		})
	}

	typeDiffs := make([]models.MockFieldDiff, 0, len(typeChanges))
	for _, p := range typeChanges {
		eTyp, eVal := expMaps.types[p], valueOf(expMaps, p)
		aTyp, aVal := actMaps.types[p], valueOf(actMaps, p)
		if eo, ao, ok := foldedDiffObs(expMaps, actMaps, p); ok {
			eTyp, eVal = eo.typ, eo.val
			aTyp, aVal = ao.typ, ao.val
		}
		typeDiffs = append(typeDiffs, models.MockFieldDiff{
			Path:     pathPrefix + p,
			Kind:     models.DiffKindTypeChanged,
			Expected: formatTyped(eTyp, eVal),
			Actual:   formatTyped(aTyp, aVal),
		})
	}

	if reportDetails {
		var retypedContainers, retypedToContainer, retypedFromContainer []string
		for p, expKind := range expMaps.report.containers {
			if actKind, ok := actMaps.report.containers[p]; ok && expKind != actKind {
				retypedContainers = append(retypedContainers, p)
			}
		}
		if len(retypedContainers) > 0 {
			sort.Strings(retypedContainers)
			for _, p := range retypedContainers {
				typeDiffs = append(typeDiffs, models.MockFieldDiff{
					Path:     pathPrefix + p,
					Kind:     models.DiffKindTypeChanged,
					Expected: expMaps.report.containers[p],
					Actual:   actMaps.report.containers[p],
				})
			}
		}
		var keptRemoved, keptAdded []string
		for _, p := range removed {
			if HasAncestorPath(p, retypedContainers) {
				continue
			}
			if actKind, ok := actMaps.report.containers[p]; ok {
				if expKind, both := expMaps.report.containers[p]; both && expKind != actKind {
					continue
				}
				retypedToContainer = append(retypedToContainer, p)
				typeDiffs = append(typeDiffs, models.MockFieldDiff{
					Path:     pathPrefix + p,
					Kind:     models.DiffKindTypeChanged,
					Expected: formatTyped(expMaps.types[p], valueOf(expMaps, p)),
					Actual:   actKind,
				})
				continue
			}
			keptRemoved = append(keptRemoved, p)
		}
		for _, p := range added {
			if HasAncestorPath(p, retypedToContainer) || HasAncestorPath(p, retypedContainers) {
				continue
			}
			if expKind, ok := expMaps.report.containers[p]; ok {
				if actKind, both := actMaps.report.containers[p]; both && expKind != actKind {
					continue
				}
				retypedFromContainer = append(retypedFromContainer, p)
				typeDiffs = append(typeDiffs, models.MockFieldDiff{
					Path:     pathPrefix + p,
					Kind:     models.DiffKindTypeChanged,
					Expected: expKind,
					Actual:   formatTyped(actMaps.types[p], valueOf(actMaps, p)),
				})
				continue
			}
			keptAdded = append(keptAdded, p)
		}
		if len(retypedFromContainer) > 0 {
			filtered := keptRemoved[:0]
			for _, p := range keptRemoved {
				if !HasAncestorPath(p, retypedFromContainer) {
					filtered = append(filtered, p)
				}
			}
			keptRemoved = filtered
		}
		removed, added = keptRemoved, keptAdded
		if len(retypedToContainer) > 0 || len(retypedFromContainer) > 0 || len(retypedContainers) > 0 {
			sort.Slice(typeDiffs, func(i, j int) bool { return typeDiffs[i].Path < typeDiffs[j].Path })
		}
	}

	out = append(out, typeDiffs...)
	for _, p := range removed {
		out = append(out, models.MockFieldDiff{
			Path:     pathPrefix + p,
			Kind:     models.DiffKindMissingInLive,
			Expected: formatScalar(valueOf(expMaps, p)),
		})
	}
	for _, p := range added {
		out = append(out, models.MockFieldDiff{
			Path:   pathPrefix + p,
			Kind:   models.DiffKindMissingInMock,
			Actual: formatScalar(valueOf(actMaps, p)),
		})
	}
	return out
}

// HasAncestorPath reports whether path is a strict descendant of any path in
// ancestors under collectJSON's "." / "[]" path segment boundaries. A sibling
// sharing only a string prefix (e.g. "meta.ts2" vs "meta.ts") returns false.
func HasAncestorPath(path string, ancestors []string) bool {
	for _, parent := range ancestors {
		if len(path) <= len(parent) || !strings.HasPrefix(path, parent) {
			continue
		}
		rest := path[len(parent):]
		if rest[0] == '.' || strings.HasPrefix(rest, "[]") {
			return true
		}
	}
	return false
}

// collectJSON collects v's leaves at path into out, as the matcher reads them
// under ni. recorded is nil for the recorded document; for the live one it is
// the recorded document's node paths (recordedPaths): a node the recording
// lacks was added, and an entry naming id keys does not excuse it
// (noiseIndex.matchAdded), so the added field is reported.
func collectJSON(v interface{}, path string, ni noiseIndex, out *pathMaps, recorded map[string]bool) {
	keyLower := strings.ToLower(path)
	// lookup resolves the winning (most-specific-first) entry. A type-strict
	// entry records the field's TYPE but not its VALUE — so a type change is
	// reported while a value change is tolerated — but ONLY when it is itself the
	// most specific match; a more-specific user/regex entry still wins and keeps
	// its full-ignore / value-regex semantics. (The learned path is also carried in
	// the known-noise set, so non-JSON parsers, which don't consult the flag, keep
	// fully excluding it.)
	regs, noisy, typeStrict := ni.lookup(keyLower, recorded == nil || path == "" || recorded[path])
	if noisy && !typeStrict {
		// An entry with no patterns ignores the whole subtree. A pattern-guarded
		// entry ignores only the values it describes, so it must be evaluated
		// against this value — otherwise a field the matcher just reported as a
		// difference would be missing from the report explaining it.
		// An unconditional entry hides the whole subtree. A pattern-guarded one
		// hides only a scalar it actually matches — the matcher keeps walking a
		// guarded container, so dropping it here would report "nothing changed"
		// for a test the matcher just failed.
		// A matched scalar is set aside rather than dropped: whether the
		// pattern excuses it depends on the other side too (bothSides).
		if len(regs) == 0 {
			return
		}
		if str, isScalar := jsonScalarToString(v); isScalar && anyRegexpMatchStr(str, regs) {
			if out.coveredTypes == nil {
				out.coveredTypes, out.coveredValues = map[string]string{}, map[string]string{}
			}
			typ, val := scalarTypeValue(v)
			out.coveredTypes[path], out.coveredValues[path] = typ, val
			return
		}
	}

	switch t := v.(type) {
	case map[string]interface{}:
		if out.report != nil && path != "" {
			if out.report.containers == nil {
				out.report.containers = map[string]string{}
			}
			out.report.containers[path] = "object"
		}
		for k, child := range t {
			p := k
			if path != "" {
				p = path + "." + k
			}
			collectJSON(child, p, ni, out, recorded)
		}
	case []interface{}:
		if out.report != nil && path != "" {
			if out.report.containers == nil {
				out.report.containers = map[string]string{}
			}
			out.report.containers[path] = "array"
		}
		// normalize array paths using [] suffix so we don't depend on indices
		p := path
		if p != "" {
			p += "[]"
		} else {
			p = "[]"
		}
		for _, e := range t {
			collectJSON(e, p, ni, out, recorded)
		}
	case string, float64, json.Number, bool, nil:
		typ, val := scalarTypeValue(t)
		recordScalar(out, path, typ, val, typeStrict)
	default:
		// other JSON forms won't appear here
	}
}

// eachJSONScalar calls fn with every scalar of v and its path, as collectJSON
// names it (object keys dot-joined, an array's elements under "[]").
func eachJSONScalar(v interface{}, path string, fn func(path string, v interface{})) {
	switch t := v.(type) {
	case map[string]interface{}:
		for k, child := range t {
			p := k
			if path != "" {
				p = path + "." + k
			}
			eachJSONScalar(child, p, fn)
		}
	case []interface{}:
		for _, e := range t {
			eachJSONScalar(e, path+"[]", fn)
		}
	case string, float64, json.Number, bool, nil:
		fn(path, t)
	}
}

// scalarTypeValue is a JSON scalar's type and human-readable value as the path
// maps hold them (preserving exact JSON decimal text for reports, shape
// diagnostics, and recorded-value exclusion).
func scalarTypeValue(v interface{}) (typ, val string) {
	switch t := v.(type) {
	case string:
		return "string", t
	case json.Number:
		return "number", t.String()
	case float64:
		return "number", formatJSONNumber(t)
	case bool:
		return "boolean", strconv.FormatBool(t)
	}
	return "null", "null"
}

// diffMaps returns the paths added, removed, retyped and changed in value
// between two path maps, each list sorted. It walks Go maps, whose order is
// random on every run, so it sorts what it found: the same two documents give
// the same lists, and the failure assessment's reasons, the reports, the yaml
// output and the capped diff subset built from them read the same on every
// run.
func diffMaps(exp, act pathMaps, ignoreOrdering bool) (added, removed, typeChanges, valueChanges []string) {
	seen := map[string]struct{}{}

	// look at expected keys
	for k, expType := range exp.types {
		seen[k] = struct{}{}
		actType, ok := act.types[k]
		if !ok {
			removed = append(removed, k)
			continue
		}
		if expType != actType {
			typeChanges = append(typeChanges, k)
			continue
		}
		_, expFolded := exp.observed[k]
		_, actFolded := act.observed[k]
		if expFolded || actFolded {
			// Arrays fold their elements into one "[]" path; the last value
			// can match while an earlier element changed. Compare every
			// folded scalar, as a multiset when ordering is ignored.
			if equal, sameTypes := foldedScalars(exp, act, k, ignoreOrdering); !equal {
				if !sameTypes {
					typeChanges = append(typeChanges, k)
				} else {
					valueChanges = append(valueChanges, k)
				}
			}
			continue
		}
		// same type and it's a primitive leaf we tracked
		ev, eok := exp.values[k]
		av, aok := act.values[k]
		// If both present and differ -> value change
		if eok && aok && ev != av && !(expType == "number" && equalJSONNumbers(json.Number(ev), json.Number(av))) {
			valueChanges = append(valueChanges, k)
		}
	}

	// anything new in actual?
	for k := range act.types {
		if _, ok := seen[k]; !ok {
			added = append(added, k)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	sort.Strings(typeChanges)
	sort.Strings(valueChanges)
	return
}

func MaxRisk(a, b models.RiskLevel) models.RiskLevel {
	rank := map[models.RiskLevel]int{
		models.None:   0,
		models.Low:    1,
		models.Medium: 2,
		models.High:   3,
	}
	if rank[b] > rank[a] {
		return b
	}
	return a
}
