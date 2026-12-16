package matcher

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"go.uber.org/zap"
)

// A noise path is dot-joined object keys, index-free at every depth, matched
// against a traversal key by strings.Contains.
//
// That vocabulary is defined by the JSON walker and nowhere else: the
// map[string]interface{} branch of matchJSONWithNoiseHandlingIndexed extends the
// key (prefix = key + "."), while BOTH []interface{} branches recurse with the
// key unchanged. So every element of `items` is walked under the key "items",
// and an array position is a segment the walker never emits.
//
// Being implicit, that vocabulary was re-derived by every producer, and the one
// that fed it back into a test case got it wrong: the cloud auto-noise
// write-back serialised an RFC-6901 JSON Pointer (which keeps array positions
// and ~0/~1 escapes). A path in the wrong dialect does not fail — it silently
// matches nothing, so the field it names goes on being compared while the
// recording reads as though it were suppressed.
//
// Two more dialects exist and are deliberately left alone, because they feed
// display rather than matching: risk.go's field diffs use a "[]" suffix and
// report rendering uses "$.a[0].b". Reconciling those is a separate change; the
// hazard is only that someone copies one of them into a noise path.
//
// One segment is the vocabulary's own rather than a key's: NoiseIDKey ("{id}")
// stands for any id key at its level, so a field under a map keyed by ids has
// one path however many ids there are (noise_idkey.go). An entry naming one id
// keeps naming that id only.
//
// This file makes the vocabulary an API. BodyNoiseFromJSONDiff is the supported
// way to turn a response-body difference into noise paths, and
// UnmatchableBodyNoise is the supported way to ask whether an existing path can
// ever match.
//
// Deriving a path is only half the job. Because entries are matched by substring
// — and because a single-segment entry is a GLOBAL key matched against a field
// name at every depth — the shortest path naming a drifting field routinely
// covers fields that did not drift. `items.id` is a substring of
// `items.idempotency_key`; a root-level `requestId` also silences
// `user.requestId`. Emitting those would delete assertions, which is the same
// class of harm as the bug this file fixes, pointing the other way. So every
// candidate is checked against the document for exactly that, and one that
// cannot be expressed without collateral is refused rather than emitted.
//
// That check is only as good as the document it reads. Fields the walker cannot
// address separately — array elements, and keys differing only in case or
// containing a literal dot — are treated as one, so a candidate covering any of
// them is refused unless every one of them drifted. Erring toward refusal is
// deliberate: a refused case stays red with a reason, an over-broad entry goes
// green while quietly asserting less.

// NoiseSkipReason explains why a difference must not be turned into a noise
// path. Auto-noise that silences anything other than the volatile value it was
// derived from is a correctness bug — it deletes an assertion rather than
// tolerating nondeterminism — so these are deliberate refusals, not failures.
// Callers are expected to surface the reason and leave the case failing.
type NoiseSkipReason string

const (
	// NoiseSkipStructural — a field appeared or disappeared, or a value changed
	// between a scalar and a container. Suppressing that hides a schema change.
	NoiseSkipStructural NoiseSkipReason = "STRUCTURAL"
	// NoiseSkipArrayLength — the array changed length. The only entries that
	// excuse a length change are ones covering the array itself or an ancestor,
	// and either blindfolds every field beneath it as well.
	NoiseSkipArrayLength NoiseSkipReason = "ARRAY_LENGTH"
	// NoiseSkipRootValue — the whole document is a scalar that drifted. The only
	// expressible entry is the bare-section skip sentinel, which switches off
	// every body assertion on the test case.
	NoiseSkipRootValue NoiseSkipReason = "ROOT_VALUE"
	// NoiseSkipUnrepresentable — a JSON key contains ".", so once joined the path
	// cannot be told apart from nesting and would name a different field.
	NoiseSkipUnrepresentable NoiseSkipReason = "UNREPRESENTABLE"
	// NoiseSkipOverBroad — the path naming this field also covers a field that
	// did not drift, because entries match by substring and a single-segment
	// entry matches a field name at any depth. Emitting it would stop asserting
	// something that is still being asserted today.
	NoiseSkipOverBroad NoiseSkipReason = "OVER_BROAD"
	// NoiseSkipOrderAmbiguous — this array's elements cannot be paired
	// (PairLeaves: an element shares nothing but constant fields with any
	// element of the other side, or a tie), or the pairing would stand only
	// on values the derived paths excuse (PairsStand), so which element
	// drifted is unknowable and any path derived from a guessed pairing may
	// name a field that never moved, or hide an element replaced.
	NoiseSkipOrderAmbiguous NoiseSkipReason = "ORDER_AMBIGUOUS"
	// NoiseSkipUnstableOrder — the array came back in another order (the order
	// rule, ArrayReordered). An order difference is not a drifting value: noise
	// on its fields would only hide the reorder, so the case stays failed and is
	// judged as unstable order. Only produced where order is compared
	// (ignoreOrdering off, the proven switch, or a gRPC repeated field read
	// with its schema).
	NoiseSkipUnstableOrder NoiseSkipReason = "UNSTABLE_ORDER"
	// NoiseSkipUnresolved — the derived entries do not make the matcher accept the
	// response. Reported by asking the matcher itself rather than by reasoning
	// about it, so a difference can never be reported as handled when it is not.
	NoiseSkipUnresolved NoiseSkipReason = "UNRESOLVED"
	// NoiseSkipInvalidJSON — one of the bodies is not JSON.
	NoiseSkipInvalidJSON NoiseSkipReason = "INVALID_JSON"
	// NoiseSkipPatternTooNarrow — a noise entry with value patterns already
	// holds this field (or one it lies in or holds) to the values its author
	// allowed, and a value on one side or the other is not one of them. An
	// entry learned here would excuse any value and overrule that pattern:
	// only its author can say whether the value belongs in it. A consumer
	// shows Entry, Recorded and Replayed, so the author knows which entry.
	NoiseSkipPatternTooNarrow NoiseSkipReason = "PATTERN_TOO_NARROW"
)

// NoiseSkip is one difference that must not be auto-noised. Path is the best
// available identifier for it and is empty for a root-level difference.
// Entry, Unapplied, Recorded and Replayed are set for
// NoiseSkipPatternTooNarrow: the noise entry whose patterns hold the field,
// as its author wrote it ("body.created_at.seconds", "body.8.1"); whether
// its patterns could not be applied to the field at all (written by field
// name for a field whose recorded value no pattern reads), so no pattern can
// be widened and the field is to be listed without one; and the values at
// Path on each side (joined by ", "), leaving out a value the pattern
// allowed.
type NoiseSkip struct {
	Path      string
	Reason    NoiseSkipReason
	Entry     string
	Unapplied bool
	Recorded  string
	Replayed  string
}

// BodyNoiseFromJSONDiff returns the noise paths covering the differences between
// a recorded and a replayed response body, in the JSON walker's own key
// vocabulary. Paths are root-relative — the caller adds the "body." section
// prefix — and preserve the document's letter case for readability, since
// matching is case-insensitive everywhere downstream.
//
// A path is emitted only when it is a scalar VALUE drift AND the path covers
// nothing else in the document. Everything else is refused with a
// NoiseSkipReason explaining which assertion emitting it would have deleted.
//
// A field that drifted under an id key (IsIDKey) is emitted once, with every id
// key on its path spelled NoiseIDKey, when that one path covers nothing that did
// not drift: the field drifted under every id key that carries it. Otherwise it
// is emitted per id, for exactly the ids whose field drifted, as before. Such an
// entry never excuses a key the recording lacks (noiseIndex.matchAdded), so a
// later replay that adds an id, or the field under an id that lacked it, fails.
//
// known is the noise the test case already carries, root-relative and lowercased
// as SplitNoise returns it, including any regex patterns. Differences it already
// excuses are not re-emitted, so successive auto-noise rounds converge instead of
// appending forever; a pattern-guarded entry only excuses the values its pattern
// actually matches, exactly as the matcher treats it.
//
// ignoreOrdering must be the value the replay will use. With it set the matcher
// pairs array elements in any order, so a pure reordering is not a difference
// at all, and a difference inside the elements is attributed by pairing them
// (PairElements: by the leaves they share, their positions kept) rather than
// by position; elements no pairing tells apart are refused as
// NoiseSkipOrderAmbiguous.
//
// With it unset, or under the proven switch (provenswitch.On, where response
// arrays are compared in order whatever ignoreOrdering says), every array of
// structured elements that differs is first put to the order rule
// (ArrayReordered): a reordered array is refused as NoiseSkipUnstableOrder
// rather than learned as noise, and its elements are then paired as above,
// so a field that drifted inside them is still learned, by its index-free
// key. An array of scalars is reordered when the values both sides hold
// come in another order (ValuesReordered); one whose shared values kept
// their order (a window that slid, [1,2,3] to [2,3,4]) is learned by its
// key as it is with order ignored, a path that then excuses any order of it
// too.
//
// Either way, a field of a list's structured items that drifted in some
// items and held in others is refused as NoiseSkipOverBroad: its index-free
// path would excuse it in every item, the ones that held too, so an item
// renamed or replaced would pass from then on. An array of scalars in the
// items is such a field as a whole: one that held whole in an item bounds
// the path, while an element of it that held beside one that drifted does
// not (its elements pair by nothing but their values, so it matched by
// chance), as an array of scalars outside a list is learned whatever its
// elements held. Only a field that drifted in every item it holds is learned, as the gRPC learner learns a field only
// when no occurrence of it held. (Before keploy/enterprise#4091 the JSON
// learner learned such a field from a drift in any one item.)
//
// Either way, a pairing must still stand once the paths are known: a pair
// that would then share nothing compared (only values the paths excuse, or
// ones every element holds), or a reorder the paths would hide, has the
// paths inside its array taken back and the array refused
// (NoiseSkipOrderAmbiguous).
//
// Both return values are sorted and deduplicated: this output is persisted to a
// test case file, and Go map order would rewrite the file on every run.
func BodyNoiseFromJSONDiff(expJSON, actJSON string, known map[string][]string, ignoreOrdering bool) (paths []string, skipped []NoiseSkip) {
	// An absent body is not malformed JSON. UnmarshallJSON maps "" to nil for
	// the same reason: a 204 that starts returning a body is a structural
	// change, and reporting it as a parse error reads as a bug in the parser.
	expEmpty, actEmpty := strings.TrimSpace(expJSON) == "", strings.TrimSpace(actJSON) == ""
	switch {
	case expEmpty && actEmpty:
		return nil, nil
	case expEmpty || actEmpty:
		return nil, []NoiseSkip{{Reason: NoiseSkipStructural}}
	}

	exp, err := UnmarshallJSON(expJSON, nil)
	if err != nil {
		return nil, []NoiseSkip{{Reason: NoiseSkipInvalidJSON}}
	}
	act, err := UnmarshallJSON(actJSON, nil)
	if err != nil {
		return nil, []NoiseSkip{{Reason: NoiseSkipInvalidJSON}}
	}

	// A replay that compares arrays in order (ignoreOrdering off, or the
	// proven switch) judges every array that differs by the order rule: a
	// reorder is said as one (UNSTABLE_ORDER), never learned as drifts at
	// the positions it moved. One that ignores order pairs the elements.
	ignoreOrdering = ResponseIgnoreOrdering(ignoreOrdering)
	orderRule := !ignoreOrdering

	w := &noiseCandidateWalk{
		seen:            map[string]bool{},
		skipSeen:        map[NoiseSkip]bool{},
		drifted:         map[string]bool{},
		ignoreOrdering:  ignoreOrdering,
		orderRule:       orderRule,
		knownGlobalRegs: map[string][]*regexp.Regexp{},
	}
	// Mirror JSONDiffWithNoiseControl's split: a key with no dot is a GLOBAL key
	// matched exactly against a field name at any depth, and only a dotted key
	// goes into the substring-matched path index. Treating the two alike here
	// would misjudge what the test case already covers.
	dotted := map[string][]string{}
	for k, v := range known {
		if strings.Contains(k, ".") {
			dotted[k] = v
		}
	}
	// Keys that differ only in case resolve as the matcher resolves them.
	for lk, k := range globalNoiseKeys(known) {
		w.knownGlobalRegs[lk] = compilePatterns(known[k], nil)
		w.hasKnownGlobal = true
	}
	w.knownPath = buildNoiseIndex(dotted, nil)

	w.walk("", "", exp, act, false, false)

	// Nothing may be emitted until the document says it is safe. A candidate is
	// the SHORTEST path naming the field that drifted, and the shortest path is
	// exactly the one most likely to also cover a neighbour.
	//
	// Both documents are indexed: a field that exists only in the replay is still
	// something an entry can silence, so it counts as collateral.
	cov := newCoverageIndex(exp, act)
	for _, g := range groupByIDKeys(w.paths) {
		// The id-free spelling first: it is one entry for what would otherwise
		// be one per id, and it is safe exactly when it silences nothing more
		// than its members do, i.e. the field drifted under every id key that
		// carries it. Checked against every sibling in both documents, by the
		// same test as any other candidate.
		//
		// Not when an entry the case already carries addresses a member. Such
		// an entry has a pattern (one without would have excused the drift),
		// and a per-id one outranks the id-key spelling in the matcher, so the
		// collapsed entry would resolve nothing there; the per-id candidate is
		// what lets the caller name the pattern that is too narrow.
		if g.collapsed != "" && !w.anyAddressed(g.members) && !slices.ContainsFunc(g.members, func(p string) bool { return w.steadyInList[p] || w.unpairedInList[p] }) {
			if _, ok := cov.coversOnly(g.collapsed, w.drifted, w.alreadySilenced); ok {
				paths = append(paths, g.collapsed)
				continue
			}
		}
		for _, p := range g.members {
			if w.steadyInList[p] {
				w.skip(p, NoiseSkipOverBroad)
				continue
			}
			if w.unpairedInList[p] {
				w.skip(p, NoiseSkipOrderAmbiguous)
				continue
			}
			if _, ok := cov.coversOnly(p, w.drifted, w.alreadySilenced); !ok {
				w.skip(p, NoiseSkipOverBroad)
				continue
			}
			paths = append(paths, p)
		}
	}

	sort.Strings(paths)
	// A pairing must still stand on what the paths leave compared.
	paths = w.pairingsStand(paths)

	// Ground truth. Everything above reasons ABOUT the matcher's noise semantics —
	// which entry excuses a removed key, when a pattern on a container relaxes its
	// descendants, when an array's pattern applies per element. Every one of those
	// rules is a place this walk can drift from the walker, and a drift that
	// under-reports is a false green: the caller writes the derived entries, sees
	// no refusal, and marks a case resolved that fails again on the next replay.
	//
	// So the last word belongs to the matcher itself. If it does not accept the
	// response with the derived entries in place, something is unresolved,
	// whatever this walk concluded. That cannot drift, because it is not a model
	// of the matcher — it is the matcher.
	// Only when nothing else already explains it: a specific reason is more
	// actionable than this one, and every refusal above is by definition still a
	// difference, so reporting both would just double every entry.
	if len(w.skipped) == 0 && !w.acceptedByMatcher(exp, act, known, paths, ignoreOrdering) {
		w.skip("", NoiseSkipUnresolved)
	}

	sort.Slice(w.skipped, func(i, j int) bool {
		if w.skipped[i].Path != w.skipped[j].Path {
			return w.skipped[i].Path < w.skipped[j].Path
		}
		return w.skipped[i].Reason < w.skipped[j].Reason
	})
	return paths, w.skipped
}

type noiseCandidateWalk struct {
	knownPath       noiseIndex
	knownGlobalRegs map[string][]*regexp.Regexp
	hasKnownGlobal  bool
	ignoreOrdering  bool
	// orderRule applies ArrayReordered to every array that differs (order
	// compared: ignoreOrdering off, or the proven switch); ignoreOrdering is
	// then false.
	orderRule bool

	seen     map[string]bool
	skipSeen map[NoiseSkip]bool
	paths    []string
	skipped  []NoiseSkip
	// paired: the arrays whose elements were paired, for pairingsStand.
	paired []pairedArray
	// drifted holds the NODE IDENTITY of every scalar difference found, including
	// ones already covered or later refused. Coverage is judged against all of
	// them: a path that also covers another field that genuinely drifted is not
	// collateral damage.
	//
	// The identity is the field names joined by NUL, not the traversal key, and it
	// keeps their original case. Two things would otherwise alias and let a drift
	// on one vouch for a sibling that never moved: keys differing only in case
	// ("K" and "k"), and a key containing a literal dot ({"a.b":{"c":…}} shares the
	// traversal key "a.b.c" with {"a":{"b":{"c":…}}}). Array elements DO alias, by
	// design — the walker cannot address them separately either.
	drifted map[string]bool
	// inList counts the arrays of structured elements the walk is inside;
	// steadyInList holds the keys of the leaves found equal inside one: a
	// field of a list's items that drifted in some items and held in others,
	// which a path would excuse in every item (NoiseSkipOverBroad), as the
	// gRPC learner refuses a field steady in one occurrence.
	inList       int
	steadyInList map[string]bool
	// unpairedInList holds the keys of the leaves inside an array whose
	// elements no pairing tells apart (tallyUnpaired) that differ there: a
	// path for one would excuse it where which element became which, and
	// so whether it drifted at all, is unknowable (NoiseSkipOrderAmbiguous),
	// as the gRPC learner refuses a field of an unpaired occurrence.
	unpairedInList map[string]bool
}

// alreadySilenced reports whether the test case's existing noise unconditionally
// ignores this key already. Such a field is not collateral: a new entry that also
// covers it takes away nothing that is still being asserted. added is set for a
// key only the replay has, which an entry naming id keys does not excuse
// (noiseIndex.matchAdded).
func (w *noiseCandidateWalk) alreadySilenced(lowerKey string, ancestryLower []string, added bool) bool {
	match := w.knownPath.match
	if added {
		match = w.knownPath.matchAdded
	}
	if regs, noisy := match(lowerKey); noisy && len(regs) == 0 {
		return true
	}
	for _, f := range ancestryLower {
		if regs, ok := w.knownGlobalRegs[f]; ok && len(regs) == 0 {
			return true
		}
	}
	return false
}

// knownCoversLeaf reports whether the test case's existing noise already excuses
// this value of a leaf, applying patterns the way noisyForValues does — an
// entry with patterns only excuses the values those patterns match, so treating
// it as an unconditional skip would make the producer return nothing for a live
// drift. knownCoversPair of one value.
func (w *noiseCandidateWalk) knownCoversLeaf(key string, actual interface{}) bool {
	return w.knownCoversPair(key, actual, actual)
}

// knownCoversPair reports whether one entry of the test case's existing noise
// excuses both values of a leaf, as the matcher reads them: the path entry
// that names it, or the global entry on its field (noisyForValues), each
// value matching one of that entry's patterns. Each side excused by another
// entry is not excused: the matcher holds one entry to both values.
func (w *noiseCandidateWalk) knownCoversPair(key string, exp, act interface{}) bool {
	if regs, noisy := w.knownPath.match(strings.ToLower(key)); noisy && leafCovered(regs, exp) && leafCovered(regs, act) {
		return true
	}
	if !w.hasKnownGlobal {
		return false
	}
	// A global entry is keyed on the field name, i.e. the last segment.
	field := key
	if i := strings.LastIndex(key, "."); i >= 0 {
		field = key[i+1:]
	}
	regs, isGlobal := w.knownGlobalRegs[strings.ToLower(field)]
	return isGlobal && leafCovered(regs, exp) && leafCovered(regs, act)
}

// leafCovered reports whether an entry's patterns regs excuse a leaf's value
// v: an entry with none any value, one with patterns a scalar one matches.
func leafCovered(regs []*regexp.Regexp, v interface{}) bool {
	if len(regs) == 0 {
		return true
	}
	s, ok := jsonScalarToString(v)
	return ok && anyRegexpMatchStr(s, regs)
}

// knownCoversSubtree mirrors the walker's container early-return: only an entry
// with NO patterns ignores a whole subtree, structure included. A pattern-guarded
// entry on a container does not stop the walk — it relaxes the descendant values
// instead, which is what ancestorNoisy carries.
func (w *noiseCandidateWalk) knownCoversSubtree(key string) bool {
	if key == "" {
		return false
	}
	regs, noisy := w.knownPath.match(strings.ToLower(key))
	return noisy && len(regs) == 0
}

// knownCoversAdded is knownCoversSubtree for a key the replay added: an entry
// naming id keys does not excuse it (noiseIndex.matchAdded).
func (w *noiseCandidateWalk) knownCoversAdded(key string) bool {
	regs, noisy := w.knownPath.matchAdded(strings.ToLower(key))
	return noisy && len(regs) == 0
}

// knownMatches reports whether any existing entry addresses this key at all,
// with or without patterns. On a container that is what sets the walker's
// ancestorNoisy, after which every descendant value is accepted unconditionally.
func (w *noiseCandidateWalk) knownMatches(key string) bool {
	if key == "" {
		return false
	}
	_, noisy := w.knownPath.match(strings.ToLower(key))
	return noisy
}

// walk mirrors matchJSONWithNoiseHandlingIndexed node for node, which is what
// makes the emitted paths keys the matcher actually produces.
//
// ambiguous is carried down once any ancestor key contained a ".": every path
// beneath it is unrepresentable, because the joined result can no longer be
// parsed back to the field it came from.
//
// ancestorNoisy mirrors the walker's own flag. Once an ancestor container matches
// a noise entry — WITH or without patterns — every descendant value is accepted
// unconditionally, because the leaf test short-circuits on it before the pattern
// is ever consulted. Re-evaluating the pattern at the leaf instead would have the
// producer append a permanent unconditional entry on top of every pattern-guarded
// container entry the user wrote, on every round.
func (w *noiseCandidateWalk) walk(key, id string, exp, act interface{}, ambiguous, ancestorNoisy bool) {
	if w.knownCoversSubtree(key) {
		return
	}

	switch e := exp.(type) {
	case map[string]interface{}:
		a, ok := act.(map[string]interface{})
		if !ok {
			w.skip(key, NoiseSkipStructural)
			return
		}
		// Only a CONTAINER raises the flag, exactly as the walker does. A leaf
		// evaluates its own entry through knownCoversLeaf, so that a
		// pattern-guarded entry there still only excuses the values it describes.
		ancestorNoisy = ancestorNoisy || w.knownMatches(key)
		for k, ev := range e {
			child := childNoisePath(key, k)
			av, present := a[k]
			if !present {
				// A key the replay dropped. The walker excuses that only for an
				// entry that ignores the field unconditionally — a pattern has no
				// value left to match against — and it does NOT consult
				// ancestorNoisy here, so neither may this.
				if w.knownCoversSubtree(child) || w.globalUnconditional(k) {
					continue
				}
				w.skip(child, NoiseSkipStructural)
				continue
			}
			// A global entry on a key that IS present skips the child subtree
			// wholesale, structure included, as the matcher does
			// (globalCoversPair): even a pattern-guarded one does when both
			// values are containers or both match it. Walking into it anyway
			// invented refusals for differences the matcher already excuses,
			// and derived redundant entries for values it had already stopped
			// comparing.
			if w.globalCoversPair(k, ev, av) {
				continue
			}
			w.walk(child, childNodeID(id, k), ev, av, ambiguous || strings.Contains(k, "."), ancestorNoisy)
		}
		for k := range a {
			if _, present := e[k]; present {
				continue
			}
			// A key the replay added. A pattern cannot excuse it: there is no
			// recorded value for it to match, so only an unconditional global or
			// path entry does, and not one naming id keys, as in utils.go's
			// added-key branch. That branch does not consult ancestorNoisy
			// either.
			child := childNoisePath(key, k)
			if w.globalUnconditional(k) || w.knownCoversAdded(child) {
				continue
			}
			w.skip(child, NoiseSkipStructural)
		}

	case []interface{}:
		a, ok := act.([]interface{})
		if !ok {
			w.skip(key, NoiseSkipStructural)
			return
		}
		if len(e) != len(a) {
			w.skip(key, NoiseSkipArrayLength)
			return
		}
		// An array of scalars inside a list's items that held whole (in any
		// order, order ignored) is a field of the items that held, before
		// anything below leaves an array that holds as it stands.
		if w.inList > 0 && allJSONScalars(e) && allJSONScalars(a) && (w.ignoreOrdering && sameElementMultiset(e, a) || scalarArraysEqual(e, a)) {
			w.markSteady(key)
		}
		// A pattern on an array of SCALARS is unambiguous — the matcher applies it
		// per element and keeps comparing them — so only a heterogeneous or nested
		// array relaxes its values wholesale. Raising the flag unconditionally
		// here would treat every element as already covered.
		if w.knownMatches(key) && !allJSONScalars(e) {
			ancestorNoisy = true
		}
		// Under ignoreOrdering the matcher pairs elements in any order, so a
		// positional walk would attribute a drift to whichever element sits at
		// that index. The elements are paired instead (PairElements: by the
		// leaves they share, positions kept), and each pair walked: a drift
		// inside an element is learned at the array's key, which names that
		// field in every element whatever their count or order. Elements no
		// pairing tells apart (one replaced by one with nothing in common, or
		// a tie) leave which element drifted unknowable: refused.
		//
		// That only matters when the elements have INTERNAL structure. Every
		// element of an array shares the array's own traversal key, so for an array
		// of scalars the derived path is that key however the elements pair —
		// refusing there would make enabling ignoreOrdering strictly worse and
		// leave an ordinary volatile list red forever.
		if w.ignoreOrdering && len(e) > 1 && !(allJSONScalars(e) && allJSONScalars(a)) {
			if sameElementMultiset(e, a) {
				// Every element held, in some place: what they hold held.
				w.markHeld(key, e, e)
				return
			}
			pairing, ok := PairElements(key, e, a, w.excusedInArray(ancestorNoisy))
			if !ok {
				w.skip(key, NoiseSkipOrderAmbiguous)
				w.tallyUnpaired(key, e, a)
				return
			}
			w.walkPairs(key, id, e, a, pairing, ambiguous, ancestorNoisy, false)
			return
		}
		// The order rule: with order compared, a list whose elements match
		// only in another order is an order difference, not values that
		// drifted at the positions it moved. An array the matcher already
		// accepts as it stands (its differences all excused by noise) has
		// nothing to refuse and nothing to learn, so it is left before the
		// rule can call it reordered.
		//
		// An array of scalars is reordered when the values both sides hold
		// come in another order (ValuesReordered): a pure reorder, or a swap
		// beside a changed value ([1,2,3] to [3,2,9]). One whose shared
		// values kept their order (a window that slid, [1,2,3] to [2,3,4],
		// or values changed in place) is named by its key however its
		// elements pair, and is learned so below, as order ignored learns
		// it. An array of structured elements the rule calls reordered is
		// refused at the array, and the elements are then paired
		// (PairElements) and each pair walked, so a field that drifted inside
		// them is still learned, by the array's key, as it would be had the
		// order held: the next replay then fails on the order alone. Elements
		// no pairing tells apart are left asserted under the order's refusal.
		if w.orderRule && len(e) > 1 {
			if w.arrayMatchesAsIs(key, e, a, ancestorNoisy) {
				w.markHeld(key, e, a)
				return
			}
			scalars := allJSONScalars(e) && allJSONScalars(a)
			if scalars && scalarValuesReordered(e, a) || !scalars && ArrayReorderedUnderNoise(key, e, a, w.excusedInArray(ancestorNoisy)) {
				w.skip(key, NoiseSkipUnstableOrder)
				if scalars {
					return
				}
				if pairing, ok := PairElements(key, e, a, w.excusedInArray(ancestorNoisy)); ok {
					w.walkPairs(key, id, e, a, pairing, ambiguous, ancestorNoisy, true)
				} else {
					w.tallyUnpaired(key, e, a)
				}
				return
			}
		}
		// The walker recurses into elements with the key UNCHANGED, so every
		// element contributes to the same path. This is precisely what makes an
		// index-free path the only spelling that can ever match.
		// The leaves of structured elements are fields of the list's items:
		// one held in an item counts against a path for it (steadyInList).
		// An array of scalars is named by its key however its elements
		// changed, and is no such field.
		//
		// So inside a list's items an array of scalars counts as one leaf:
		// held when all of it held (in any order, order ignored), and an
		// element of it that matches its recorded value beside one that
		// drifted is no field that held, its elements having nothing to
		// pair them by but their values (a bool, a sampled value matches by
		// chance), as at the top level and as the gRPC learner reads a
		// repeated scalar field.
		if allJSONScalars(e) && allJSONScalars(a) {
			// Order ignored, the same values in another order are no
			// difference (the matcher compares them in any order): nothing
			// drifted at the positions they moved to.
			if w.ignoreOrdering && sameElementMultiset(e, a) {
				return
			}
			outer := w.inList
			w.inList = 0
			for i := range e {
				w.walk(key, id, e[i], a[i], ambiguous, ancestorNoisy)
			}
			w.inList = outer
			return
		}
		w.inList++
		for i := range e {
			w.walk(key, id, e[i], a[i], ambiguous, ancestorNoisy)
		}
		w.inList--

	default:
		if equalJSONNumbers(exp, act) || reflect.DeepEqual(exp, act) {
			if w.inList > 0 {
				w.markSteady(key)
			}
			return
		}
		// What the walker can be told to ignore, and nothing more.
		//
		// A scalar turning into a container (or the reverse) only yields to an
		// unconditional entry on the key, which blindfolds the whole subtree.
		// A scalar changing TYPE — "5" becoming 5 — is rejected with
		// "type not matched" before noise is consulted at all, so no entry
		// suppresses it either.
		//
		// null turning into a value is the exception and must not be lumped in
		// with them: the walker's nil branch deliberately consults the noise
		// entry against the replayed value, because a nullable volatile field is
		// an ordinary thing to want suppressed.
		_, expScalar := jsonScalarToString(exp)
		_, actScalar := jsonScalarToString(act)
		if !expScalar || !actScalar {
			w.skip(key, NoiseSkipStructural)
			return
		}
		if exp != nil && !areJSONTypesEqual(exp, act) {
			w.skip(key, NoiseSkipStructural)
			return
		}
		// Record the drift before any decision: coverage is judged against every
		// field that genuinely moved, whether or not it ends up emitted.
		if key != "" {
			w.drifted[id] = true
		}
		if ancestorNoisy || w.knownCoversPair(key, exp, act) {
			return
		}
		switch {
		case key == "" && id == "":
			w.skip("", NoiseSkipRootValue)
		case key == "":
			// A JSON key that is literally "" — the joined path is the empty
			// string, which addresses nothing. Not a root-value drift: reporting
			// it as one would advise switching off the whole body assertion over
			// a single field.
			w.skip("", NoiseSkipUnrepresentable)
		case ambiguous:
			w.skip(key, NoiseSkipUnrepresentable)
		default:
			w.emit(key)
		}
	}
}

// pairedArray is an array whose elements were paired (PairElements) and
// walked pair by pair: what pairingsStand needs to judge the pairing again
// once the paths are known.
type pairedArray struct {
	key           string
	e, a          []interface{}
	pairing       []int
	ancestorNoisy bool
	// reordered: the order rule called it reordered (order kept).
	reordered bool
}

// markHeld records, inside a list's items (inList), the leaves of an array
// left unwalked because it holds as it stands (e, a: each side; a held array
// passes the same side twice): each leaf equal on both sides at its place is
// a field of the items that held (steadyInList), as the walk would have
// recorded it, and an array of scalars that held whole is one such leaf.
func (w *noiseCandidateWalk) markHeld(key string, e, a interface{}) {
	if w.inList == 0 {
		return
	}
	switch t := e.(type) {
	case map[string]interface{}:
		o, ok := a.(map[string]interface{})
		if !ok {
			return
		}
		for k, c := range t {
			if oc, there := o[k]; there {
				w.markHeld(childNoisePath(key, k), c, oc)
			}
		}
	case []interface{}:
		o, ok := a.([]interface{})
		if !ok || len(o) != len(t) {
			return
		}
		if allJSONScalars(t) && allJSONScalars(o) {
			if scalarArraysEqual(t, o) || w.ignoreOrdering && sameElementMultiset(t, o) {
				w.markSteady(key)
			}
			return
		}
		for i := range t {
			w.markHeld(key, t[i], o[i])
		}
	default:
		if equalJSONNumbers(e, a) || reflect.DeepEqual(e, a) {
			w.markSteady(key)
		}
	}
}

func (w *noiseCandidateWalk) markSteady(key string) {
	if w.steadyInList == nil {
		w.steadyInList = map[string]bool{}
	}
	w.steadyInList[key] = true
}

// tallyUnpaired judges the leaves of an array whose elements no pairing
// tells apart (refused at key), which the walk leaves unwalked, as the gRPC
// learner judges an unpaired occurrence (insideReorderedTally): each leaf's
// values on both sides, compared as the multisets they are. One holding the
// same values on both sides held there (steadyInList); one that differs
// there, or that only a side holds, is unpairedInList.
func (w *noiseCandidateWalk) tallyUnpaired(key string, e, a []interface{}) {
	exp, act := map[string][]string{}, map[string][]string{}
	for _, v := range e {
		collectLeafValues(exp, key, v)
	}
	for _, v := range a {
		collectLeafValues(act, key, v)
	}
	for k, ev := range exp {
		if av, ok := act[k]; ok && slices.Equal(sortedCopy(ev), sortedCopy(av)) {
			w.markSteady(k)
			continue
		}
		w.markUnpaired(k)
	}
	for k := range act {
		if _, ok := exp[k]; !ok {
			w.markUnpaired(k)
		}
	}
}

func (w *noiseCandidateWalk) markUnpaired(key string) {
	if w.unpairedInList == nil {
		w.unpairedInList = map[string]bool{}
	}
	w.unpairedInList[key] = true
}

// collectLeafValues adds to out, by walker key, every scalar value beneath v
// (an element of the array at key), spelled canonically.
func collectLeafValues(out map[string][]string, key string, v interface{}) {
	switch t := v.(type) {
	case map[string]interface{}:
		for k, c := range t {
			collectLeafValues(out, childNoisePath(key, k), c)
		}
	case []interface{}:
		for _, c := range t {
			collectLeafValues(out, key, c)
		}
	default:
		// Canonically, as the matcher reads them: 1.0 is 1, "1" is not.
		var sb strings.Builder
		if !writeCanonicalMultisetValue(&sb, v) {
			sb.WriteString(fmt.Sprintf("%T\x00%v", v, v))
		}
		out[key] = append(out[key], sb.String())
	}
}

func sortedCopy(v []string) []string {
	c := slices.Clone(v)
	slices.Sort(c)
	return c
}

// scalarArraysEqual reports whether two arrays of scalars hold the same
// values in the same order.
func scalarArraysEqual(e, a []interface{}) bool {
	for i := range e {
		if !equalJSONNumbers(e[i], a[i]) && !reflect.DeepEqual(e[i], a[i]) {
			return false
		}
	}
	return true
}

// walkPairs walks each pair of a paired array (pairing[i]: the live index
// paired with recorded i), and keeps the array for pairingsStand.
func (w *noiseCandidateWalk) walkPairs(key, id string, e, a []interface{}, pairing []int, ambiguous, ancestorNoisy, reordered bool) {
	w.inList++
	for i := range e {
		w.walk(key, id, e[i], a[pairing[i]], ambiguous, ancestorNoisy)
	}
	w.inList--
	w.paired = append(w.paired, pairedArray{key: key, e: e, a: a, pairing: pairing, ancestorNoisy: ancestorNoisy, reordered: reordered})
}

// pairingsStand takes back the paths that would leave a paired array's
// pairing standing on nothing compared: with every path to be emitted
// excused (paths, read as the matcher reads noise: a dotted path by its
// index, one with no dot as a field at any depth), each pair must still
// share a leaf that not every element holds (PairsStand), and a reorder
// still be one. Else the paths would excuse the very values that told the
// elements apart, so that the matcher could no longer see an element
// replaced, or the order changed: the paths naming a field inside that
// array are taken back, and the array refused (ORDER_AMBIGUOUS). Refusals
// found inside its pairs stand: each is a difference whatever the pairing.
// Every array is judged against all the paths, before any is taken back:
// a path another array gives up may still have refused this one, which
// errs toward refusing, never toward learning.
func (w *noiseCandidateWalk) pairingsStand(paths []string) []string {
	if len(w.paired) == 0 || len(paths) == 0 {
		return paths
	}
	dotted := map[string][]string{}
	global := map[string]bool{}
	for _, p := range paths {
		if strings.Contains(p, ".") {
			dotted[p] = nil
		} else {
			global[strings.ToLower(p)] = true
		}
	}
	idx := buildNoiseIndex(dotted, nil)
	learned := func(k, field string) bool {
		if regs, noisy := idx.match(strings.ToLower(k)); noisy && len(regs) == 0 {
			return true
		}
		return field != "" && global[strings.ToLower(field)]
	}
	takenBack := map[string]bool{}
	for _, pa := range w.paired {
		known := w.excusedInArray(pa.ancestorNoisy)
		excused := func(k, field string, value interface{}) bool {
			return known(k, field, value) || learned(k, field)
		}
		stands := !pa.reordered || ArrayReorderedUnderNoise(pa.key, pa.e, pa.a, excused)
		if stands {
			rec := make([]map[string]struct{}, len(pa.e))
			live := make([]map[string]struct{}, len(pa.a))
			for i := range pa.e {
				rec[i] = elementLeaves(pa.key, pa.e[i], excused)
				live[i] = elementLeaves(pa.key, pa.a[i], excused)
			}
			stands = PairsStand(rec, live, pa.pairing)
		}
		if !stands {
			w.takeBackInside(pa, paths, takenBack)
		}
	}
	if len(takenBack) == 0 {
		return paths
	}
	kept := paths[:0]
	for _, p := range paths {
		if !takenBack[p] {
			kept = append(kept, p)
		}
	}
	return kept
}

// takeBackInside marks, in takenBack, each of paths that names a field
// inside a paired array's elements (as the matcher reads it), and refuses
// the array.
func (w *noiseCandidateWalk) takeBackInside(pa pairedArray, paths []string, takenBack map[string]bool) {
	inside := map[string]string{} // lowered walker key -> field name
	for _, side := range [][]interface{}{pa.e, pa.a} {
		for _, v := range side {
			collectKeys(inside, pa.key, "", v)
		}
	}
	for _, p := range paths {
		var hit bool
		if strings.Contains(p, ".") {
			idx := buildNoiseIndex(map[string][]string{p: nil}, nil)
			for k := range inside {
				if _, noisy := idx.match(k); noisy {
					hit = true
					break
				}
			}
		} else {
			for _, f := range inside {
				if strings.EqualFold(f, p) {
					hit = true
					break
				}
			}
		}
		if hit {
			takenBack[p] = true
		}
	}
	w.skip(pa.key, NoiseSkipOrderAmbiguous)
}

// collectKeys adds to out the walker key (lowered) of every node beneath v,
// an element of the array at key, with its field name.
func collectKeys(out map[string]string, key, field string, v interface{}) {
	switch t := v.(type) {
	case map[string]interface{}:
		for k, child := range t {
			ck := childNoisePath(key, k)
			out[strings.ToLower(ck)] = k
			collectKeys(out, ck, k, child)
		}
	case []interface{}:
		for _, child := range t {
			collectKeys(out, key, field, child)
		}
	}
}

// arrayMatchesAsIs reports whether the matcher accepts the live array against
// the recorded one in order, with the test case's existing noise: the same
// positional comparison the replay makes, from this array down.
func (w *noiseCandidateWalk) arrayMatchesAsIs(key string, e, a []interface{}, ancestorNoisy bool) bool {
	res, err := matchJSONWithNoiseHandlingIndexed(key, e, a, w.knownPath, w.knownGlobalRegs, false, ancestorNoisy, nil)
	return err == nil && res.matches && res.isExact
}

// excusedInArray is the order rule's view of the test case's noise inside an
// array: a node the matcher does not compare, as the walk below would treat
// it, casts no vote. Under an ancestor the noise matched every descendant
// value is accepted; a container is skipped by an entry without patterns on
// its path, or by a global entry on its field; a leaf by the entry that
// excuses its value.
func (w *noiseCandidateWalk) excusedInArray(ancestorNoisy bool) func(key, field string, value interface{}) bool {
	return func(key, field string, value interface{}) bool {
		switch value.(type) {
		case map[string]interface{}, []interface{}:
			if w.knownCoversSubtree(key) {
				return true
			}
			if field != "" && w.globalCoversSubtree(field, value) {
				return true
			}
			// A pattern-guarded entry on a container relaxes every value
			// beneath it, as the walk's ancestorNoisy does.
			return w.knownMatches(key)
		default:
			return ancestorNoisy || w.knownCoversLeaf(key, value)
		}
	}
}

// anyAddressed reports whether an entry of the test case's existing noise, a
// dotted one or a global one on the field's name, addresses any of the paths,
// with or without patterns.
func (w *noiseCandidateWalk) anyAddressed(paths []string) bool {
	for _, p := range paths {
		if w.knownMatches(p) {
			return true
		}
		field := p
		if i := strings.LastIndex(p, "."); i >= 0 {
			field = p[i+1:]
		}
		if _, ok := w.knownGlobalRegs[strings.ToLower(field)]; ok {
			return true
		}
	}
	return false
}

// globalUnconditional reports whether a global entry ignores this field name
// outright — the only form that also excuses the field being absent.
func (w *noiseCandidateWalk) globalUnconditional(field string) bool {
	if !w.hasKnownGlobal {
		return false
	}
	regs, ok := w.knownGlobalRegs[strings.ToLower(field)]
	return ok && len(regs) == 0
}

// acceptedByMatcher runs the real body comparison with the test case's existing
// noise plus the paths just derived, and reports whether the matcher is satisfied.
//
// The derived paths are added unconditionally (no patterns), which is exactly how
// the caller will persist them, so this asks the same question the next replay
// will. An error from the comparison counts as not accepted: the next replay
// would fail on it too.
func (w *noiseCandidateWalk) acceptedByMatcher(exp, act interface{}, known map[string][]string, derived []string, ignoreOrdering bool) bool {
	effective := make(map[string][]string, len(known)+len(derived))
	for k, v := range known {
		effective[k] = v
	}
	for _, p := range derived {
		// Never displace an entry the test case already carries. The write path
		// dedupes against the existing key rather than replacing it — precisely so
		// auto-noise cannot widen a pattern its author narrowed on purpose — so
		// replacing one here would model a persist that never happens and vouch
		// for a difference that is still live. A nil value is the one exception,
		// and not an exception at all: SplitNoise yields nil for an unconditional
		// entry, which is what the derived one would say anyway.
		if lk := strings.ToLower(p); effective[lk] == nil {
			effective[lk] = []string{}
		}
	}
	res, err := JSONDiffWithNoiseControl(ValidatedJSON{expected: exp, actual: act}, effective, ignoreOrdering, nil)
	return err == nil && res.IsExact()
}

// globalCoversPair reports whether a global entry on field excuses the pair
// of values a key present in both documents holds, as the matcher's
// present-key branch reads it (globalCoversPair).
func (w *noiseCandidateWalk) globalCoversPair(field string, exp, act interface{}) bool {
	if !w.hasKnownGlobal {
		return false
	}
	regs, ok := w.knownGlobalRegs[strings.ToLower(field)]
	return ok && globalCoversPair(regs, exp, act)
}

// globalCoversSubtree reports whether a global entry covers a key that is present
// in both documents. Mirrors utils.go's present-key branch, which passes
// containersCovered=true: a pattern that cannot describe a container still covers
// it, because the entry named the field and there is no single value to test.
func (w *noiseCandidateWalk) globalCoversSubtree(field string, value interface{}) bool {
	if !w.hasKnownGlobal {
		return false
	}
	regs, ok := w.knownGlobalRegs[strings.ToLower(field)]
	if !ok {
		return false
	}
	return noisyForRegexps(regs, value, true)
}

func (w *noiseCandidateWalk) emit(path string) {
	if w.seen[path] {
		return
	}
	w.seen[path] = true
	w.paths = append(w.paths, path)
}

func (w *noiseCandidateWalk) skip(path string, reason NoiseSkipReason) {
	s := NoiseSkip{Path: path, Reason: reason}
	if w.skipSeen[s] {
		return
	}
	w.skipSeen[s] = true
	w.skipped = append(w.skipped, s)
}

// idKeyGroup is the candidates that are one field under different id keys:
// members are their per-id paths, collapsed their shared spelling with every id
// key as NoiseIDKey. collapsed is empty for a candidate naming no id key.
type idKeyGroup struct {
	collapsed string
	members   []string
}

// groupByIDKeys groups candidate paths by their id-collapsed spelling. A
// dot-free candidate is never collapsed: it is a GLOBAL entry, matched by field
// name at any depth, and a field name of NoiseIDKey would name nothing.
func groupByIDKeys(paths []string) []idKeyGroup {
	var out []idKeyGroup
	at := map[string]int{}
	for _, p := range paths {
		c := ""
		if strings.Contains(p, ".") {
			if cc := CollapseIDKeys(p); cc != p {
				c = cc
			}
		}
		if c == "" {
			out = append(out, idKeyGroup{members: []string{p}})
			continue
		}
		if i, ok := at[c]; ok {
			out[i].members = append(out[i].members, p)
			continue
		}
		at[c] = len(out)
		out = append(out, idKeyGroup{collapsed: c, members: []string{p}})
	}
	return out
}

func childNoisePath(key, field string) string {
	if key == "" {
		return field
	}
	return key + "." + field
}

// scalarValuesReordered is ValuesReordered for two JSON arrays of scalars,
// each element as its canonical value (sameElementMultiset's spelling). An
// element that cannot be spelled so counts as reordered: refused, not
// learned.
func scalarValuesReordered(e, a []interface{}) bool {
	canon := func(vals []interface{}) []string {
		out := make([]string, 0, len(vals))
		for _, v := range vals {
			var sb strings.Builder
			if !writeCanonicalMultisetValue(&sb, v) {
				return nil
			}
			out = append(out, sb.String())
		}
		return out
	}
	ce, ca := canon(e), canon(a)
	if ce == nil || ca == nil {
		return true
	}
	return ValuesReordered(ce, ca)
}

// sameElementMultiset reports whether two arrays hold the same elements in some
// order, which under ignoreOrdering means they do not differ at all. Object
// keys are sorted and JSON numbers are normalized canonically so mathematically
// equal spellings (1 vs 1.0, 1e3 vs 1000, -0 vs 0) match. An element that
// cannot be serialized reports false, which routes the array to a refusal
// rather than to a pairing that cannot be justified.
func sameElementMultiset(e, a []interface{}) bool {
	if len(e) != len(a) {
		return false
	}
	canon := func(vals []interface{}) []string {
		out := make([]string, 0, len(vals))
		for _, v := range vals {
			var sb strings.Builder
			if !writeCanonicalMultisetValue(&sb, v) {
				return nil
			}
			out = append(out, sb.String())
		}
		sort.Strings(out)
		return out
	}
	ce, ca := canon(e), canon(a)
	if ce == nil || ca == nil {
		return false
	}
	for i := range ce {
		if ce[i] != ca[i] {
			return false
		}
	}
	return true
}

func writeCanonicalMultisetValue(sb *strings.Builder, v interface{}) bool {
	switch t := v.(type) {
	case nil:
		sb.WriteString("null")
		return true
	case bool:
		if t {
			sb.WriteString("true")
		} else {
			sb.WriteString("false")
		}
		return true
	case string:
		b, err := json.Marshal(t)
		if err != nil {
			return false
		}
		sb.Write(b)
		return true
	case json.Number, float64:
		if c, ok := canonicalJSONNumber(t); ok {
			sb.WriteString("n:")
			sb.WriteString(c)
			return true
		}
		b, err := json.Marshal(t)
		if err != nil {
			return false
		}
		sb.Write(b)
		return true
	case []interface{}:
		sb.WriteByte('[')
		for i, elem := range t {
			if i > 0 {
				sb.WriteByte(',')
			}
			if !writeCanonicalMultisetValue(sb, elem) {
				return false
			}
		}
		sb.WriteByte(']')
		return true
	case map[string]interface{}:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		sb.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				sb.WriteByte(',')
			}
			kb, err := json.Marshal(k)
			if err != nil {
				return false
			}
			sb.Write(kb)
			sb.WriteByte(':')
			if !writeCanonicalMultisetValue(sb, t[k]) {
				return false
			}
		}
		sb.WriteByte('}')
		return true
	default:
		b, err := json.Marshal(t)
		if err != nil {
			return false
		}
		sb.Write(b)
		return true
	}
}

// coverageEntry is one addressable node of the document: the key the walker would
// use for it, plus the field names on the path that reaches it so a global entry
// can be evaluated too.
type coverageEntry struct {
	lowerKey      string
	ancestryLower []string
	// collapsedLower is lowerKey with its id keys collapsed, which is what an
	// entry naming id keys is matched against.
	collapsedLower string
	// added marks a node only a document after the first (the replay) has.
	added bool
}

// childNodeID extends a node identity. NUL cannot occur in a Go string literal
// read from JSON, so joining on it keeps {"a.b":{"c":…}} distinct from
// {"a":{"b":{"c":…}}} even though both are addressed as "a.b.c".
func childNodeID(id, field string) string {
	// Always joined, even at the root, so the empty identity means "the document
	// itself" and nothing else — that is what tells a drifting root scalar apart
	// from a drift under a key that is literally "".
	return id + "\x00" + field
}

// coverageIndex answers "what else would this entry silence?" against the real
// documents, which is the only place that question can be answered: whether a
// numeric segment is an array position or an object key, and whether a short path
// brushes a neighbour, are both facts about the document rather than the string.
type coverageIndex struct {
	// nodes is keyed by NODE IDENTITY (see noiseCandidateWalk.drifted), so two
	// distinct fields that share a traversal key stay distinct here. Containers
	// are included as well as leaves: an empty object or array contributes no
	// leaf, and a candidate that is a prefix of its key silences the whole
	// subtree — including the structural assertion that it stayed empty.
	nodes map[string]coverageEntry
}

// newCoverageIndex indexes the recorded document first, then the replayed
// ones: a node only a later one has is marked added.
func newCoverageIndex(docs ...interface{}) *coverageIndex {
	c := &coverageIndex{nodes: map[string]coverageEntry{}}
	for i, d := range docs {
		c.collect(d, "", "", nil, i > 0)
	}
	return c
}

func (c *coverageIndex) collect(node interface{}, key, id string, ancestry []string, added bool) {
	if key != "" {
		if _, ok := c.nodes[id]; !ok {
			lk := strings.ToLower(key)
			c.nodes[id] = coverageEntry{lowerKey: lk, ancestryLower: ancestry, collapsedLower: CollapseIDKeys(lk), added: added}
		}
	}
	switch v := node.(type) {
	case map[string]interface{}:
		for k, child := range v {
			c.collect(child, childNoisePath(key, k), childNodeID(id, k),
				append(append([]string(nil), ancestry...), strings.ToLower(k)), added)
		}
	case []interface{}:
		// Key AND identity unchanged, matching both slice branches of the walker:
		// elements are genuinely indistinguishable to it.
		for _, child := range v {
			c.collect(child, key, id, ancestry, added)
		}
	}
}

// coversOnly reports whether an entry for path silences nothing beyond fields
// that actually drifted or that the existing noise already ignores, and names the
// first offender when it does not.
//
// A path naming id keys (NoiseIDKey) is tested against every node's collapsed
// key, so it is judged against the field under EVERY id key, as the matcher
// will apply it.
func (c *coverageIndex) coversOnly(path string, drifted map[string]bool, silenced func(lowerKey string, ancestryLower []string, added bool) bool) (collateral string, ok bool) {
	lp, idKeys := NoiseEntryKey(path)
	global := !strings.Contains(lp, ".")
	for nodeID, e := range c.nodes {
		covered := false
		if global {
			// A global entry skips the whole subtree under any field with that
			// name, so every node beneath such a field is silenced.
			for _, f := range e.ancestryLower {
				if f == lp {
					covered = true
					break
				}
			}
		} else if idKeys {
			covered = strings.Contains(e.collapsedLower, lp)
		} else {
			covered = strings.Contains(e.lowerKey, lp)
		}
		if !covered || drifted[nodeID] {
			continue
		}
		if silenced != nil && silenced(e.lowerKey, e.ancestryLower, e.added) {
			continue
		}
		return e.lowerKey, false
	}
	return "", true
}

// UnmatchableBodyNoise returns the body-noise keys that cannot match anything in
// the given documents — the exact answer to "why did my noise entry do nothing".
//
// It reports dead entries whatever made them dead: an array position, an
// undecoded ~0/~1 escape, a typo, or a field that no longer exists. It does so
// by asking the document rather than the string, which is what lets it leave a
// genuinely numeric object key such as data.2026.count alone.
//
// bodyNoise is root-relative; keys are compared case-insensitively because the
// matcher lowercases both sides, and a caller that merged raw config noise into
// SplitNoise's output would otherwise have live entries reported as dead.
//
// Pass every body the entry could legitimately describe — the recorded one and
// the replayed one — since an entry may name a field only one of them carries.
// Returned keys are in the caller's original spelling, sorted.
//
// If ANY body passed is absent or will not parse, nothing is reported at all.
// Callers prune on this result, so a body that cannot be read must not be taken
// as evidence that the fields it would have carried are gone.
func UnmatchableBodyNoise(bodyNoise map[string][]string, bodies ...string) []string {
	if len(bodyNoise) == 0 {
		return nil
	}
	var (
		paths     = map[string]bool{} // full traversal keys, for dotted entries
		fields    = map[string]bool{} // bare field names, for dot-free global entries
		parsedAny bool
	)
	for _, b := range bodies {
		if strings.TrimSpace(b) == "" {
			// A body that is not there describes nothing, and an entry may name a
			// field only the missing one carried. Callers PRUNE on this result, so
			// the absence of evidence must not be read as evidence of absence.
			return nil
		}
		var doc interface{}
		if err := json.Unmarshal([]byte(b), &doc); err != nil {
			// Likewise for a body that will not parse: one malformed replay would
			// otherwise strip a whole suite's noise.
			return nil
		}
		parsedAny = true
		collectTraversalKeys(doc, "", paths, fields)
	}
	if !parsedAny {
		return nil
	}

	// An entry naming id keys is alive where the collapsed form of a key
	// carries it, as the matcher reads it. Collapsed once, and only if needed.
	var collapsed map[string]bool
	var dead []string
	for k := range bodyNoise {
		lk, idKeys := NoiseEntryKey(k)
		if lk == "" || lk == "*" {
			// "*" is the documented ignore-everything wildcard, not a field.
			continue
		}
		if !strings.Contains(lk, ".") {
			// A dot-free key is global: an exact field-name lookup at every
			// depth, not a substring test.
			if !fields[lk] {
				dead = append(dead, k)
			}
			continue
		}
		keys := paths
		if idKeys {
			if collapsed == nil {
				collapsed = make(map[string]bool, len(paths))
				for p := range paths {
					collapsed[CollapseIDKeys(p)] = true
				}
			}
			keys = collapsed
		}
		alive := false
		for p := range keys {
			// noiseIndex.match's test, verbatim: the noise key is the needle and
			// the traversal key is the haystack.
			if strings.Contains(p, lk) {
				alive = true
				break
			}
		}
		if !alive {
			dead = append(dead, k)
		}
	}
	sort.Strings(dead)
	return dead
}

// warnedUnmatchable dedupes the diagnostic below. It runs per failing test case,
// and again for a case that is retried, so warning unconditionally would emit a
// line per attempt per case and bury the actual failures. The
// key is scoped per test case, because "which case did this come from" is the
// first thing the reader needs and a global key answers it for only one of them.
//
// Per-case keys mean the map grows with the suite, and this package is linked
// into a long-lived replay server that runs many suites, so it is bounded: past
// the cap the whole cache is dropped rather than grown. Re-warning about an
// entry seen long ago is the harmless direction; retaining every key a server
// ever saw is not.
//
// The counter is approximate under concurrency — a Clear racing an Add can drop
// a few counts — which only shifts when the cache is dropped, never whether a
// first warning is emitted.
var (
	warnedUnmatchable      sync.Map
	warnedUnmatchableCount atomic.Int64
)

// maxWarnedUnmatchable caps the dedup cache. Comfortably above any single
// suite's (case, entry) count, so within one run the dedup always holds.
const maxWarnedUnmatchable = 8192

// WarnUnmatchableBodyNoise reports body-noise entries that cannot match anything
// in the bodies involved in a failure. This is the diagnostic for the worst
// failure mode a noise config has: an entry that reads as an assertion being
// suppressed while suppressing nothing, so the case goes red naming a field the
// user believes they already excluded.
//
// Call it only on a JSON body failure. It is exact rather than heuristic — it
// asks the document, so it catches an array position, an undecoded ~0/~1 escape
// and a plain typo alike, and it stays quiet about a genuinely numeric object
// key.
func WarnUnmatchableBodyNoise(logger *zap.Logger, testCase string, bodyNoise map[string][]string, bodies ...string) {
	if logger == nil {
		return
	}
	for _, k := range UnmatchableBodyNoise(bodyNoise, bodies...) {
		if _, seen := warnedUnmatchable.LoadOrStore(testCase+"\x00"+k, struct{}{}); seen {
			continue
		}
		if warnedUnmatchableCount.Add(1) > maxWarnedUnmatchable {
			warnedUnmatchable.Clear()
			warnedUnmatchableCount.Store(0)
		}
		logger.Warn("body noise entry matches nothing in this response, so the field it names is still being compared",
			zap.String("testCase", testCase),
			zap.String("entry", k),
			zap.String("hint", "array positions are not part of a noise path: the walker keys every element of `items` under `items`, so write items.product.stock, not items.0.product.stock"))
	}
}

// collectTraversalKeys records every key the JSON walker would consult for this
// document, lowercased. Container keys are included because a noise entry naming
// a container legitimately silences its whole subtree.
func collectTraversalKeys(doc interface{}, key string, paths, fields map[string]bool) {
	if key != "" {
		paths[strings.ToLower(key)] = true
	}
	switch v := doc.(type) {
	case map[string]interface{}:
		for k, child := range v {
			fields[strings.ToLower(k)] = true
			collectTraversalKeys(child, childNoisePath(key, k), paths, fields)
		}
	case []interface{}:
		// Key unchanged, matching both slice branches of the walker.
		for _, child := range v {
			collectTraversalKeys(child, key, paths, fields)
		}
	}
}
