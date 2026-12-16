package grpc

import (
	"maps"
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
//   - the elements of a repeated field are paired by the values they hold
//     (the pairing comparer, matcher.PairLeaves: by position unless the
//     order rule JSON arrays are judged by, matcher.LeavesReordered, calls
//     the occurrence reordered: some element shares more values with
//     another index's than its own's, drifted or not) and compared pair by
//     pair, so a value that drifted inside them is learned by its noise
//     path, which names the field in every element ("2.3": field 3 of each
//     element of field 2), whatever their count or order. With order kept
//     (a gRPC body's whenever order is kept: ignoreOrdering off, or the
//     proven switch), an occurrence whose elements
//     pair out of position, a list in an opaque field (a map, a Struct, a
//     ListValue, an Any: the caller refuses any path in one as
//     UNREPRESENTABLE) aside: NoiseSkipUnstableOrder (an order is no
//     drifting value), at the field, beside what its pairs learned. With
//     order ignored only lists of messages are paired, and no order is
//     said. Either way an occurrence whose elements pair with none (one
//     replaced by an element with nothing in common, or a tie) is taken
//     out, and the fields inside it compared as the sets of values they
//     hold, by path: one only a side holds (proto3's implicit presence
//     aside: absent is its default) or of another wire shape is
//     NoiseSkipStructural, one its messages hold more or fewer times
//     NoiseSkipArrayLength, one holding the same values on both sides
//     held there (and bounds no path learned from another occurrence);
//     one that differs there otherwise (which element became which being
//     unknowable, so whether it drifted, or gained or lost elements, too)
//     NoiseSkipOrderAmbiguous; with order kept the occurrence is
//     NoiseSkipUnstableOrder at its field too.
//     A packed list (the schema's shape: a repeated scalar, one field
//     holding every element) is judged by the same rule, its elements
//     in another order NoiseSkipUnstableOrder at its field. A replay
//     that read the recorded schema has the matcher write a packed
//     list's elements one per line (WithPackedFieldSet), in order with
//     order kept, read then as any list of scalars, and sorted with
//     order ignored, so the same elements in another order are no
//     difference; a list it left as written (mergePacked: a
//     block holding a noise mark, a group, a scalar of another wire
//     class, bytes after a record, or a list past its element budget)
//     holding the same elements in another order is
//     NoiseSkipOrderAmbiguous;
//   - a field that drifted in any occurrence is learned by its path,
//     though it held in others (a path covers every element of a repeated
//     field): a replay whose every call was answered runs the recorded
//     build, so a value that differs is the app's own non-determinism, in
//     one element or in all of them, as matcher.BodyNoiseFromJSONDiff
//     learns a field of a JSON list's items. A path that names a message
//     occurrence too (a field read as a message in one occurrence and a
//     value in another) would silence its fields wholesale:
//     NoiseSkipOverBroad. A path a value pattern holds in some occurrence
//     comes back as any other, for the caller to refuse as the pattern
//     being too narrow;
//   - a field whose drifted occurrences hold the same values on both sides,
//     each at another occurrence (names swapped between elements that kept
//     their ids, values moved between lists): NoiseSkipUnstableOrder, at
//     the field, as the protoscope learner has always refused it: a moved
//     value is no drifting one;
//   - with ignoreOrdering (the replay's, as matcher.BodyNoiseFromJSONDiff
//     takes it), a path inside a repeated field of messages one of whose
//     occurrences holds more or fewer elements: the matcher compared a
//     sorted copy of each side, so no element pairs by position and which
//     one drifted is unknowable: NoiseSkipOrderAmbiguous. A repeated field
//     of scalars, strings or bytes is named by one path however its
//     elements pair, and is learned as such, as a JSON array of scalars is.
//
// Both results are sorted.
func ProtoscopeNoisePaths(expected, actual string, ignoreOrdering bool) (paths []string, skipped []matcher.NoiseSkip) {
	return protoscopeNoisePathsWith(expected, actual, nil, nil, matcher.ResponseIgnoreOrdering(ignoreOrdering))
}

// protoscopeNoisePathsWith is ProtoscopeNoisePaths read with the recorded
// schema's field shapes (diffProtoscope), nil for none, its opaque fields by
// field-number path (GrpcDecodeInfo.OpaqueFieldNumbers: maps, a Struct; the
// matcher may compare their entries in any order, and the caller refuses a
// path in one as UNREPRESENTABLE), and ignoreOrdering as the matcher used
// it.
func protoscopeNoisePathsWith(expected, actual string, shapes map[string]models.GrpcFieldShape, opaque []string, ignoreOrdering bool) (paths []string, skipped []matcher.NoiseSkip) {
	exp, act, ok := protoscopeFieldsOfBoth(expected, actual, shapes)
	if !ok {
		return nil, []matcher.NoiseSkip{{Reason: matcher.NoiseSkipStructural}}
	}
	d := diffFields(exp, act, shapes)
	// unpaired: the noise paths of fields that differ inside an occurrence
	// whose elements no pairing tells apart (one that held there bounds
	// nothing).
	var unpaired map[string]bool
	// An opaque field (a map, a Struct, a ListValue, an Any) the matcher
	// may have compared in any order, and the caller refuses any path in
	// one as UNREPRESENTABLE: no order is judged there.
	opaqueSet := make(map[string]bool, len(opaque))
	for _, p := range opaque {
		opaqueSet[p] = true
	}
	// insideOpaque: strictly inside one, where the caller refuses a path;
	// inOpaque: at one too.
	insideOpaque := func(np string) bool {
		for i := strings.IndexByte(np, '.'); i >= 0; i = nextDot(np, i) {
			if opaqueSet[np[:i]] {
				return true
			}
		}
		return false
	}
	inOpaque := func(np string) bool { return opaqueSet[np] || insideOpaque(np) }
	// The elements of a repeated field are paired, not taken by position
	// (pairOccurrences, the pairing comparer: by the values they hold), and
	// compared pair by pair, so a field that drifted inside them is learned
	// by its noise path, which names it in every element whatever their
	// count or order, and is attributed to the element it drifted in.
	//
	// With order kept, an occurrence whose elements pair out of position is
	// that field's order changing, said once at the field, as a JSON array
	// reordered is (an order is no drifting value). With order ignored no
	// order is said: the matcher compared the elements in any order (a copy
	// of each side sorted), and a repeated field of scalars, strings or
	// bytes is named by one path however its elements pair, so only lists of
	// messages are paired there.
	//
	// Either way, an occurrence whose elements pair with none (one replaced
	// by an element with nothing in common, or a tie) leaves which element
	// became which unknowable: it is taken out of both sides, and the fields
	// inside it are compared as the sets of values they hold
	// (insideReorderedTally).
	//
	// Only a list something under which differs can have moved; a map or a
	// Struct's entries (opaque) have no order the matcher kept.
	changed := map[string]bool{}
	for _, set := range []map[string]bool{d.added, d.removed, d.typeChanges, d.countChanges, d.valueChanges} {
		for np := range set {
			for i := strings.IndexByte(np, '.'); i >= 0; i = nextDot(np, i) {
				changed[np[:i]] = true
			}
			changed[np] = true
		}
	}
	paired, moved, unpairable, pairedLists := pairOccurrences(exp, act, shapes, opaqueSet, !ignoreOrdering, func(np string) bool {
		return changed[np] && !inOpaque(np) && (!ignoreOrdering || d.repeatedMessages[np])
	})
	live := act
	if len(moved) > 0 || len(unpairable) > 0 {
		act = paired
		if len(unpairable) > 0 {
			keep := func(fields map[string]protoscopeField) map[string]protoscopeField {
				out := make(map[string]protoscopeField, len(fields))
				for p, f := range fields {
					if !insideOccurrence(p, unpairable) {
						out[p] = f
					}
				}
				return out
			}
			d = diffFields(keep(exp), keep(act), shapes)
			// What the unpaired occurrences hold still bounds what a path
			// may excuse there: a path names every occurrence of its field,
			// these too. Their elements' values are compared as the sets
			// they are, by the field's path, each occurrence on its own
			// (values moved between two of them differ): a field one side
			// holds there and the other does not is a field added or
			// removed, one holding the same values on both sides held
			// there.
			unpaired = insideReorderedTally(exp, act, shapes, unpairable, &d)
			// Order ignored, no order is said for it: the list whose
			// elements no pairing tells apart is refused at its field
			// (NoiseSkipOrderAmbiguous), as the JSON learner refuses an
			// array it cannot pair, so what differs there is never left
			// unsaid, even where the same field held in another
			// occurrence. (With order kept the occurrence's
			// UNSTABLE_ORDER says it.)
			if ignoreOrdering {
				said := map[string]bool{}
				for _, np := range unpairable {
					if !said[np] {
						said[np] = true
						skipped = append(skipped, matcher.NoiseSkip{Path: np, Reason: matcher.NoiseSkipOrderAmbiguous})
					}
				}
			}
		} else {
			d = diffFields(exp, act, shapes)
		}
		if !ignoreOrdering {
			said := map[string]bool{}
			for _, occurrences := range []map[string]string{moved, unpairable} {
				for _, np := range occurrences {
					if !said[np] {
						said[np] = true
						skipped = append(skipped, matcher.NoiseSkip{Path: np, Reason: matcher.NoiseSkipUnstableOrder})
					}
				}
			}
		}
	}
	// Order ignored, a repeated field of messages holding more or fewer
	// elements pairs none of them by position (the matcher compared a sorted
	// copy): which element a value inside them drifted in is unknowable.
	countChangedLists := map[string]bool{}
	if ignoreOrdering {
		for np := range d.countChanges {
			if d.repeatedMessages[np] {
				countChangedLists[np] = true
			}
		}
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
		case insideRepeatedMessage(np, countChangedLists):
			skipped = append(skipped, matcher.NoiseSkip{Path: np, Reason: matcher.NoiseSkipOrderAmbiguous})
		case d.namesMessage[np]:
			skipped = append(skipped, matcher.NoiseSkip{Path: np, Reason: matcher.NoiseSkipOverBroad})
		case unpaired[np]:
			// The path names the field in an unpaired occurrence too,
			// where it differs: which of its elements became which, and
			// so whether it drifted, gained or lost elements there, is
			// unknowable.
			skipped = append(skipped, matcher.NoiseSkip{Path: np, Reason: matcher.NoiseSkipOrderAmbiguous})
		case !insideOpaque(np) && sameValuesMoved(d.expVals[np], d.actVals[np]):
			skipped = append(skipped, matcher.NoiseSkip{Path: np, Reason: matcher.NoiseSkipUnstableOrder})
		case !ignoreOrdering && !inOpaque(np) && packedReordered(d.packedExp[np], d.packedAct[np], shapes[np]):
			skipped = append(skipped, matcher.NoiseSkip{Path: np, Reason: matcher.NoiseSkipUnstableOrder})
		case ignoreOrdering && !insideOpaque(np) && packedSameElements(d.packedExp[np], d.packedAct[np], shapes[np]):
			// Order ignored, a packed list the matcher left as written
			// (mergePacked: a block it could not read as elements, or
			// past its element budget) holding the same elements in
			// another order: no value of it drifted, and a path would
			// excuse any.
			skipped = append(skipped, matcher.NoiseSkip{Path: np, Reason: matcher.NoiseSkipOrderAmbiguous})
		default:
			paths = append(paths, np)
		}
	}
	reordered := map[string]string{}
	if !ignoreOrdering {
		reordered = moved
	}
	paths, skipped = pairsStandOnWhatStaysCompared(exp, act, live, shapes, opaqueSet, pairedLists, reordered, paths, skipped)
	sort.Strings(paths)
	sort.Slice(skipped, func(i, j int) bool {
		if skipped[i].Path != skipped[j].Path {
			return skipped[i].Path < skipped[j].Path
		}
		return skipped[i].Reason < skipped[j].Reason
	})
	// A field removed from one paired element and added to another is one
	// refusal.
	return paths, slices.Compact(skipped)
}

// pairsStandOnWhatStaysCompared takes back the paths learned inside a list
// whose elements were paired (pairedLists: by pairOccurrences, act holding
// each pair at the recorded element's index) when the pairing no longer
// stands with them excused (matcher.PairsStand: each pair sharing a value
// that not every element holds), or, for a list compared in order that
// came back reordered (reordered; live: the body as it came back), when it
// is no longer reordered with them excused (matcher.LeavesReordered): the
// paths would excuse the very values that told the elements apart, so that
// the matcher could no longer see an element replaced, or the order
// changed. They are left out, and the list refused at its field
// (NoiseSkipOrderAmbiguous), as the JSON learner refuses the array.
func pairsStandOnWhatStaysCompared(exp, act, live map[string]protoscopeField, shapes map[string]models.GrpcFieldShape, opaque map[string]bool, pairedLists, reordered map[string]string, paths []string, skipped []matcher.NoiseSkip) ([]string, []matcher.NoiseSkip) {
	if len(pairedLists) == 0 || len(paths) == 0 {
		return paths, skipped
	}
	learned := map[string]bool{}
	for _, p := range paths {
		learned[p] = true
	}
	e, a, l := listOccurrences(exp), listOccurrences(act), listOccurrences(live)
	expChildren, actChildren, liveChildren := childIndex(exp), childIndex(act), childIndex(live)
	takenBack := map[string]bool{}
	refused := map[string]bool{}
	for _, list := range slices.Sorted(maps.Keys(pairedLists)) {
		np := pairedLists[list]
		ev, av := e[list], a[list]
		if len(ev) != len(av) {
			continue
		}
		inside := false
		for _, p := range paths {
			if strings.HasPrefix(p, np+".") {
				inside = true
				break
			}
		}
		if !inside {
			continue
		}
		rec := make([]map[string]struct{}, len(ev))
		got := make([]map[string]struct{}, len(av))
		identity := make([]int, len(ev))
		for i := range ev {
			rec[i] = elementLeavesExcept(exp, expChildren, shapes, opaque, ev[i], learned)
			got[i] = elementLeavesExcept(act, actChildren, shapes, opaque, av[i], learned)
			identity[i] = i
		}
		stands := matcher.PairsStand(rec, got, identity)
		if _, moved := reordered[list]; stands && moved {
			if lv := l[list]; len(lv) == len(ev) {
				stands = matcher.LeavesReordered(rec, len(lv), func(i int) map[string]struct{} {
					return elementLeavesExcept(live, liveChildren, shapes, opaque, lv[i], learned)
				})
			}
		}
		if stands {
			continue
		}
		for _, p := range paths {
			if strings.HasPrefix(p, np+".") {
				takenBack[p] = true
			}
		}
		if !refused[np] && !slices.Contains(skipped, matcher.NoiseSkip{Path: np, Reason: matcher.NoiseSkipOrderAmbiguous}) {
			refused[np] = true
			skipped = append(skipped, matcher.NoiseSkip{Path: np, Reason: matcher.NoiseSkipOrderAmbiguous})
		}
	}
	if len(takenBack) == 0 {
		return paths, skipped
	}
	kept := paths[:0]
	for _, p := range paths {
		if !takenBack[p] {
			kept = append(kept, p)
		}
	}
	return kept, skipped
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

// insideReorderedTally adds to d what the reordered occurrences' elements
// hold, by noise path, compared as sets (a list reordered pairs nothing by
// position): a field only one side holds there is added or removed, at the
// outermost such field (one with implicit presence holds its default where
// it is absent: a value that differs); one of another wire shape on one
// side is a type change; one holding the same values on both sides held
// there, and bounds no path learned from another occurrence (a message
// aside: namesMessage). It returns the noise paths of the fields that
// differ there: one differing otherwise is refused by the caller as order
// ambiguous. Each occurrence is judged on its own, as the JSON learner
// judges each array it cannot pair: values that moved from one unpairable
// occurrence to another differ in both. A value its pattern allowed is the
// field held, with no value to compare; a proto3 default written out is the
// same value as none.
func insideReorderedTally(exp, act map[string]protoscopeField, shapes map[string]models.GrpcFieldShape, reordered map[string]string, d *protoscopeDiff) (unpaired map[string]bool) {
	type held struct {
		values  map[string]int
		classes map[string]bool
		// defaults: a proto3 default written out was held.
		defaults bool
		// counts: how many elements each message holding it held (a
		// packed list's its elements), by message.
		counts map[string]int
		// byOccurrence: values, by the unpairable occurrence holding them.
		byOccurrence map[string]map[string]int
	}
	tally := func(fields map[string]protoscopeField) map[string]*held {
		out := map[string]*held{}
		for p, f := range fields {
			if !insideOccurrence(p, reordered) {
				continue
			}
			np := fieldNoisePath(p)
			h := out[np]
			if h == nil {
				h = &held{values: map[string]int{}, classes: map[string]bool{}, counts: map[string]int{}, byOccurrence: map[string]map[string]int{}}
				out[np] = h
			}
			holder := p[:strings.LastIndex(p, "#")]
			if c := packedCount(f.value, shapes[np]); c > 0 && lenBytes(f) {
				h.counts[holder] += c
			} else {
				h.counts[holder]++
			}
			switch f.kind {
			case kindNoise:
				// A mark that names no class could be any field.
				class := f.value
				if class == "" {
					class = "any"
				}
				h.classes[class] = true
				continue
			case kindEmpty:
				// Empty bytes or an empty message: either shape.
				h.classes["empty"] = true
			default:
				h.classes[f.kind] = true
			}
			if f.kind == kindMessage || f.kind == kindGroup {
				continue
			}
			if kind, v, ok := leafValue(f, shapes[np], false); ok {
				h.values[kind+"\x00"+v]++
				occ := occurrenceOf(p, reordered)
				if h.byOccurrence[occ] == nil {
					h.byOccurrence[occ] = map[string]int{}
				}
				h.byOccurrence[occ][kind+"\x00"+v]++
			} else {
				h.defaults = true
			}
		}
		return out
	}
	e, a := tally(exp), tally(act)
	// oneSided: a field only own holds, said at the outermost such field
	// (a message removed is that field removed). One with implicit
	// presence, absent, holds its default: held when own holds only
	// defaults too (leafValue leaves them out), else a value that differs.
	heldThere := map[string]bool{}
	oneSided := func(np string, own, other map[string]*held) bool {
		if _, ok := other[np]; ok {
			return false
		}
		if shapes[np].ImplicitPresence {
			if len(own[np].values) == 0 && own[np].defaults {
				heldThere[np] = true
			}
			return false
		}
		if i := strings.LastIndexByte(np, '.'); i >= 0 {
			if _, parentOwn := own[np[:i]]; parentOwn {
				if _, parentOther := other[np[:i]]; !parentOther {
					return false
				}
			}
		}
		return true
	}
	// A field that is a message (or a group) there, on either side: a path
	// naming it would silence that message whole, whatever else it holds.
	isMessage := func(h *held) bool { return h != nil && (h.classes[kindMessage] || h.classes[kindGroup]) }
	for np, ah := range a {
		if isMessage(ah) {
			d.namesMessage[np] = true
		}
	}
	for np, eh := range e {
		if isMessage(eh) {
			d.namesMessage[np] = true
		}
		ah, ok := a[np]
		switch {
		case !ok:
			if oneSided(np, e, a) {
				d.removed[np] = true
			}
		case !sameClasses(eh.classes, ah.classes):
			d.typeChanges[np] = true
		case !shapes[np].ImplicitPresence && !sameCounts(eh.counts, ah.counts):
			// A repeated field holding more or fewer elements there.
			d.countChanges[np] = true
		case maps.Equal(eh.values, ah.values) && sameByOccurrence(eh.byOccurrence, ah.byOccurrence):
			heldThere[np] = true
		}
	}
	for np := range a {
		if oneSided(np, a, e) {
			d.added[np] = true
		}
	}
	unpaired = make(map[string]bool, len(e)+len(a))
	for _, side := range []map[string]*held{e, a} {
		for np := range side {
			if !heldThere[np] {
				unpaired[np] = true
			}
		}
	}
	return unpaired
}

// sameCounts reports whether two sides' messages held a field as many
// times, message for message in any order (the messages moved).
func sameCounts(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	ca, cb := slices.Sorted(maps.Values(a)), slices.Sorted(maps.Values(b))
	return slices.Equal(ca, cb)
}

// sameClasses reports whether two sides held a field in the same wire
// shapes, as sameWireShape reads two occurrences: each shape one side held
// it in, the other held it in too, a noise mark's class ("len": a message or
// bytes) standing for each shape of it, a mark that names none ("any") and
// an empty field ("empty") for any (any length-delimited) shape.
func sameClasses(a, b map[string]bool) bool {
	compatible := func(x, y string) bool {
		switch {
		case x == y, x == "any", y == "any":
			return true
		case x == "empty" || x == "len":
			return wireClass(y) == "len" || y == "empty"
		case y == "empty" || y == "len":
			return wireClass(x) == "len"
		}
		return false
	}
	covered := func(own, other map[string]bool) bool {
		for x := range own {
			found := false
			for y := range other {
				if compatible(x, y) {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
		return true
	}
	return covered(a, b) && covered(b, a)
}

// sameValuesMoved reports whether a field's drifted occurrences hold the
// same values on both sides, each at another occurrence: values moved
// between elements that kept their place (names swapped between ids), or
// between lists, are no drift of the values, which a path would excuse
// whatever they became.
func sameValuesMoved(exp, act []string) bool {
	if len(exp) < 2 || len(exp) != len(act) {
		return false
	}
	e, a := slices.Clone(exp), slices.Clone(act)
	slices.Sort(e)
	slices.Sort(a)
	return slices.Equal(e, a)
}

// packedReordered reports whether, by the order rule for a list of scalars
// (matcher.ValuesReordered), a packed list (the schema's shape says a
// repeated scalar) came back in another order in one of a field's drifted
// occurrences: one length-delimited field holding every element, which no
// occurrence-by-occurrence reading splits. As a JSON array of scalars, a
// list whose shared values kept their order (a window that slid) is named
// by its path however its elements pair, and is learned so.
func packedReordered(exp, act []string, shape models.GrpcFieldShape) bool {
	for i := range exp {
		e, okE := packedElements(exp[i], shape)
		a, okA := packedElements(act[i], shape)
		if okE && okA && matcher.ValuesReordered(e, a) {
			return true
		}
	}
	return false
}

// packedSameElements reports whether one of a field's drifted packed lists
// (packedElements) holds the same elements on both sides, in another order.
func packedSameElements(exp, act []string, shape models.GrpcFieldShape) bool {
	for i := range exp {
		e, okE := packedElements(exp[i], shape)
		a, okA := packedElements(act[i], shape)
		if okE && okA && sameValuesMoved(e, a) {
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

// sameByOccurrence reports whether each occurrence holds the same values on
// both sides.
func sameByOccurrence(a, b map[string]map[string]int) bool {
	for occ, va := range a {
		if !maps.Equal(va, b[occ]) {
			return false
		}
	}
	for occ, vb := range b {
		if _, ok := a[occ]; !ok && len(vb) > 0 {
			return false
		}
	}
	return true
}
