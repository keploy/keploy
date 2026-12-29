// Package matcher for matching utilities
package matcher

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"mime"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/7sDream/geko"
	"github.com/fatih/color"
	jsonDiff "github.com/keploy/jsonDiff"
	"github.com/olekukonko/tablewriter"
	"github.com/olekukonko/tablewriter/renderer"
	"github.com/olekukonko/tablewriter/tw"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
	"go.keploy.io/server/v3/utils/textcut"
	"go.uber.org/zap"
)

var (
	regexCacheMu sync.RWMutex
	regexCache   = make(map[string]*regexp.Regexp)
	// neverMatches matches no input at all, not even the empty string.
	neverMatches = regexp.MustCompile(`[^\s\S]`)
)

// getCompiled returns a cached compiled regexp for pattern.
// It never panics and never returns nil: on invalid patterns it returns a
// "never matches" regex and caches it. Use getCompiledE when the caller can
// report the mistake to the user.
func getCompiled(pattern string) *regexp.Regexp {
	re, _ := getCompiledE(pattern)
	return re
}

// getCompiledE is getCompiled plus the compile error, so a caller holding a
// logger can tell the user their pattern is broken instead of silently turning
// it into a never-match — which reads as "my noise entry stopped working" with
// no explanation.
func getCompiledE(pattern string) (*regexp.Regexp, error) {
	regexCacheMu.RLock()
	re := regexCache[pattern]
	regexCacheMu.RUnlock()
	if re != nil {
		if bad, ok := badPatterns.Load(pattern); ok {
			// Report the error on every call, not just the first: the cache is
			// process-wide, so a later caller holding a logger must still be
			// able to tell the user their pattern is broken.
			err, _ := bad.(error)
			return re, err
		}
		return re, nil
	}

	// Compile outside the read lock.
	compiled, compileErr := regexp.Compile(pattern)
	if compileErr != nil {
		// Fall back to a regex that never matches, to avoid repeated compiles of
		// a pattern that will never work. It must be a pattern RE2 accepts:
		// `(?!)` is a negative lookahead, which Go's regexp rejects, so the
		// fallback used to leave `compiled` nil and every user of it dereferenced
		// nil. `[^\s\S]` asks for a character that is neither whitespace nor
		// non-whitespace, so it matches nothing at all — not even the empty string.
		compiled = neverMatches
		badPatterns.Store(pattern, compileErr)
	}

	regexCacheMu.Lock()
	// Double-check to avoid races.
	if old := regexCache[pattern]; old == nil {
		regexCache[pattern] = compiled
	} else {
		compiled = old
	}
	regexCacheMu.Unlock()
	return compiled, compileErr
}

// badPatterns remembers which patterns failed to compile, so the error survives
// the regex cache.
var badPatterns sync.Map

// warnedBadPattern dedupes the invalid-pattern warning. Noise is compiled once
// per test case, so warning every time would emit one line per case.
var warnedBadPattern sync.Map

// warnInvalidPattern reports a pattern that could not be compiled. Such a
// pattern silently matches nothing, so without this the user sees a field they
// thought was noise start failing, with nothing pointing at the cause.
func warnInvalidPattern(logger *zap.Logger, pattern string, err error) {
	if logger == nil {
		return
	}
	if _, seen := warnedBadPattern.LoadOrStore(pattern, struct{}{}); seen {
		return
	}
	logger.Warn("ignoring an invalid noise pattern; it matches nothing, so the field it names is still compared",
		zap.String("pattern", pattern),
		zap.Error(err))
}

func MatchesAnyRegex(str string, regexArray []string) (bool, string) {
	for _, pattern := range regexArray {
		if getCompiled(pattern).MatchString(str) {
			return true, pattern
		}
	}
	return false, ""
}

// allMatchAnyRegex reports whether there is at least one value and each
// matches one of the patterns.
func allMatchAnyRegex(values []string, patterns []string) bool {
	if len(values) == 0 {
		return false
	}
	for _, v := range values {
		if ok, _ := MatchesAnyRegex(v, patterns); !ok {
			return false
		}
	}
	return true
}

type noiseEntry struct {
	keyLower string
	key      string           // as configured; orders entries whose keyLower is the same
	regexps  []*regexp.Regexp // empty => ignore subtree
	// typeStrict marks a LEARNED-dynamic entry: its VALUE is ignored but its TYPE
	// must still match (vs an ordinary entry, which ignores value and type). The
	// flag rides on the entry so it is resolved by the SAME most-specific-first
	// ordering as everything else — a more-specific user/regex entry still wins.
	typeStrict bool
	// idKeys marks an entry that names id keys (NoiseIDKey): keyLower is then
	// held with its id keys collapsed and is matched against the traversal
	// key's collapsed form (noise_idkey.go).
	idKeys bool
	exact  bool
}
type noiseIndex struct {
	entries []noiseEntry
	// idKeys is set when any entry names id keys, so a lookup collapses the
	// traversal key only for an index that can use it.
	idKeys bool
}

func buildNoiseIndex(mp map[string][]string, logger *zap.Logger) noiseIndex {
	if mp == nil {
		return noiseIndex{}
	}
	out := noiseIndex{entries: make([]noiseEntry, 0, len(mp))}
	for k, arr := range mp {
		name, exact := exactPath(k)
		if !exact {
			name = k
		} else if name == "" {
			continue
		}
		keyLower, idKeys := NoiseEntryKey(name)
		out.entries = append(out.entries, noiseEntry{
			keyLower: keyLower,
			key:      k,
			regexps:  compilePatterns(arr, logger),
			idKeys:   idKeys,
			exact:    exact,
		})
		out.idKeys = out.idKeys || idKeys
	}

	// match() returns the FIRST entry that matches, and entries arrive here in
	// Go map order, which is randomized per process. That was invisible while
	// every entry meant the same thing (ignore unconditionally); now that an
	// entry's patterns decide the verdict, two overlapping entries would make a
	// test pass or fail depending on the run. Order most-specific first so the
	// winner is both deterministic and the one a user writing "user.id" and
	// "order.user.id" would expect.
	// Two keys that differ only in case ("createdAt", "CreatedAt") lower to the
	// same entry key; the smaller configured key wins that tie, as it does for
	// global keys (globalNoiseKeys), or the entry that wins, and with it the
	// verdict, would change from call to call.
	sort.Slice(out.entries, func(i, j int) bool {
		if len(out.entries[i].keyLower) != len(out.entries[j].keyLower) {
			return len(out.entries[i].keyLower) > len(out.entries[j].keyLower)
		}
		if out.entries[i].keyLower != out.entries[j].keyLower {
			return out.entries[i].keyLower < out.entries[j].keyLower
		}
		return out.entries[i].key < out.entries[j].key
	})
	return out
}

func (ni noiseIndex) match(keyLower string) (regs []*regexp.Regexp, isNoisy bool) {
	regs, isNoisy, _ = ni.matchKind(keyLower)
	return regs, isNoisy
}

// matchAdded is match for a key the recorded document lacks, one the replay
// added: an entry naming id keys (NoiseIDKey) does not excuse it, every other
// entry does as match reads it. Such an entry is written for the fields under
// the ids of the recording; it excuses a value that moved there, or a key the
// replay dropped there, as one entry per id would. A key the recording does
// not have, a new id or a field an id did not carry, is a change no producer
// saw, and stays one.
func (ni noiseIndex) matchAdded(keyLower string) (regs []*regexp.Regexp, isNoisy bool) {
	regs, isNoisy, _ = ni.lookup(keyLower, false)
	return regs, isNoisy
}

// matchKind is match() plus the winning entry's typeStrict flag. The first
// (most-specific-first) entry whose keyLower is a substring of keyLower wins, so a
// learned type-strict entry never overrides a more-specific user/regex entry — it
// only applies when it is itself the most specific match. collectJSON uses this;
// every other caller uses match() and ignores the flag.
//
// An entry naming id keys (NoiseIDKey) is tested against keyLower with its id
// keys collapsed, by the same rule; every other entry against keyLower as it
// is, so an entry naming one id still names that id only.
func (ni noiseIndex) matchKind(keyLower string) (regs []*regexp.Regexp, isNoisy, typeStrict bool) {
	return ni.lookup(keyLower, true)
}

// lookup is matchKind, with the entries naming id keys consulted only when
// idKeys is set (matchAdded).
func (ni noiseIndex) lookup(keyLower string, idKeys bool) (regs []*regexp.Regexp, isNoisy, typeStrict bool) {
	collapsed := keyLower
	if idKeys && ni.idKeys {
		collapsed = CollapseIDKeys(keyLower)
	}
	var rule *noiseEntry
	for i, e := range ni.entries {
		key := keyLower
		if e.idKeys {
			if !idKeys {
				continue
			}
			key = collapsed
		}
		if e.exact {
			if rule == nil && exactCovers(key, e.keyLower) {
				rule = &ni.entries[i]
			}
			continue
		}
		if e.typeStrict && provenswitch.On() {
			// Under the proven switch a learned entry names exactly the field
			// that drifted and its subtree (the learn step writes it so,
			// package matcher/learn). As a substring it would also excuse a
			// field whose name it happens to contain: "items[].id" in
			// "items[].identifier".
			if key == e.keyLower || strings.HasPrefix(key, e.keyLower+".") || strings.HasPrefix(key, e.keyLower+"[]") {
				e = eitherEntry(rule, e)
				return e.regexps, true, e.typeStrict
			}
			continue
		}
		if strings.Contains(key, e.keyLower) {
			e = eitherEntry(rule, e)
			return e.regexps, true, e.typeStrict
		}
	}
	if rule != nil {
		return rule.regexps, true, rule.typeStrict
	}
	return nil, false, false
}

// markTypeStrict flags the entries whose key is in typeStrict as learned-dynamic
// (value ignored, type enforced). The entry must already exist — in practice the
// learned path is also in the known-noise set the index was built from, so
// non-JSON parsers (which don't consult the flag) still fully exclude it. Marking
// after the build does not change ordering, so most-specific-first still holds.
func (ni *noiseIndex) markTypeStrict(typeStrict map[string]struct{}) {
	if len(typeStrict) == 0 {
		return
	}
	ts := make(map[string]struct{}, len(typeStrict))
	for k := range typeStrict {
		// Spelled as the index spells its entries, so a learned key naming id
		// keys finds its entry.
		keyLower, _ := NoiseEntryKey(k)
		ts[keyLower] = struct{}{}
	}
	for i := range ni.entries {
		if _, ok := ts[ni.entries[i].keyLower]; ok {
			ni.entries[i].typeStrict = true
		}
	}
}

// CloneNoiseMap returns a copy of a noise map, so that merging a test case's
// own noise into the shared global config cannot leak across test cases. The
// callers hold long-lived config maps (Replayer/runner globals) that would
// otherwise accumulate every test case's noise as the run progresses.
func CloneNoiseMap(input map[string][]string) map[string][]string {
	out := make(map[string][]string, len(input))
	for key, values := range input {
		out[key] = append([]string(nil), values...)
	}
	return out
}

// SplitNoise separates a test case's flat noise map into body-scoped and
// header-scoped entries, and reports whether the body section should be
// ignored wholesale.
//
// A noise key comes in one of two shapes:
//
//	dotted     "body.user.id": [regex...]      -> a single field path
//	sectioned  "body": ["user.id", "total"]    -> a list of field paths
//
// Only a bare section key with an EMPTY list means "ignore this whole
// section" — that is the sentinel a global `body: {"*": ["*"]}` config expands
// to. A bare section key with a NON-empty list names the fields to ignore.
//
// Reading a non-empty sectioned list as the whole-section sentinel silently
// disables the assertion for the entire body or header set, so any test case
// carrying such an entry can never fail on its body (or on any header).
//
// Note this makes the sectioned values paths, not regexes. A regex there was
// never evaluated — it only ever tripped the whole-section skip — so nothing
// that worked stops working, but a suite that was passing because of that skip
// will start reporting the differences it was hiding. A sectioned value that
// looks like a regex is warned about, since the equivalent is the dotted form
// `body.<path>: [regex]`.
//
// A dot-delimited path is matched against the JSON walker's own key syntax,
// which does NOT carry array positions: every element of `items` is walked
// under the key "items". So `items.stock` works and `items.0.stock` matches
// nothing. Normalizing the latter is deliberately NOT done here — see
// TestJSONDiffWithNoiseControl_IndexedPathIsNotSupported for why.
//
// OSS noise auto-detection emits the dotted, index-free shape; the sectioned
// shape reaches us from hand-written YAML and from other producers of
// test-case files.
//
// Header scope has no separate skip flag: CompareHeaders already treats the
// presence of a "header" key as "all headers are noisy", so the sentinel is
// passed through as that key.
func SplitNoise(noise map[string][]string, logger *zap.Logger) (bodyNoise map[string][]string, headerNoise map[string][]string, skipBody bool) {
	bodyNoise = map[string][]string{}
	headerNoise = map[string][]string{}

	// Sectioned keys are applied first so that a dotted key naming the same
	// path always wins. Doing both in one pass would let map iteration order
	// decide, which makes a run flaky rather than merely wrong.
	for field, values := range noise {
		switch strings.ToLower(field) {
		case "body":
			if len(values) == 0 || containsWildcard(values) {
				// A bare "*" is the documented "ignore everything" wildcard, not
				// a field literally named "*".
				skipBody = true
				continue
			}
			for _, path := range values {
				warnIfRegexShaped(logger, "body", path)
				// An empty regex list means "ignore unconditionally", which is
				// what a listed path is asking for.
				bodyNoise[strings.ToLower(path)] = []string{}
			}
		case "header":
			if len(values) == 0 || containsWildcard(values) {
				headerNoise["header"] = []string{}
				continue
			}
			for _, name := range values {
				if strings.TrimSpace(name) == "" || strings.Contains(name, "\x00") {
					warnInvalidHeaderKey(logger, name)
					continue
				}
				warnIfRegexShaped(logger, "header", name)
				headerNoise[strings.ToLower(name)] = []string{}
			}
		}
	}

	// Dotted keys whose paths differ only in case ("body.createdAt",
	// "body.CreatedAt") name one entry once lowered. The smallest configured key
	// wins, as it does in the matcher (globalNoiseKeys, buildNoiseIndex); in map
	// order the entry kept, and with it the verdict, changed from call to call.
	bodyFrom, headerFrom := map[string]string{}, map[string]string{}
	for field, regexArr := range noise {
		var dst string
		var from map[string]string
		var out map[string][]string
		if name, ok := ParseExactHeaderNoiseKey(field); ok {
			dst, from, out = ExactKey(name), headerFrom, headerNoise
		} else {
			parts := strings.Split(field, ".")
			if len(parts) < 2 {
				continue
			}
			switch strings.ToLower(parts[0]) {
			case "body":
				dst, from, out = strings.ToLower(strings.Join(parts[1:], ".")), bodyFrom, bodyNoise
			case "header":
				if strings.Contains(field, "\x00") {
					warnInvalidHeaderKey(logger, field)
					continue
				}
				dst = strings.ToLower(parts[len(parts)-1])
				if strings.TrimSpace(dst) == "" {
					warnInvalidHeaderKey(logger, field)
					continue
				}
				from, out = headerFrom, headerNoise
			default:
				continue
			}
		}
		if won, ok := from[dst]; ok && won < field {
			continue
		}
		from[dst] = field
		// Copy the value slice: the destination map is a clone the caller is
		// free to mutate, so it must not alias the test case's own noise.
		out[dst] = append([]string(nil), regexArr...)
	}

	return bodyNoise, headerNoise, skipBody
}

// regexShapedTokens are substrings that cannot occur in a JSON field path but
// are unmistakable in a regex. Single metacharacters are deliberately excluded:
// `$` alone would flag every OpenAPI/JSON-Schema document key (`$ref`,
// `$schema`, `$id`), and telling that user to move `$ref` into a regex position
// is worse than saying nothing — as a regex it anchors to end-of-string and
// matches nothing at all.
var regexShapedTokens = []string{".*", ".+", `\d`, `\w`, `\s`, "[0-9", "[a-z", "[A-Z", "(?", "|"}

// warnedRegexShaped dedupes the warning below. SplitNoise runs per test case —
// and twice per case on the failure-assessment path — so warning unconditionally
// would emit one line per case and bury the actual failures.
var warnedRegexShaped sync.Map

// warnedInvalidHeaderKey dedupes the warning below for the reason
// warnedRegexShaped dedupes its own.
var warnedInvalidHeaderKey sync.Map

// warnInvalidHeaderKey says, once for each key, that a header noise entry names
// no header (its name is blank, ends in a dot, or holds a NUL byte) and excuses
// nothing.
func warnInvalidHeaderKey(logger *zap.Logger, key string) {
	if logger == nil {
		return
	}
	if _, seen := warnedInvalidHeaderKey.LoadOrStore(key, struct{}{}); seen {
		return
	}
	logger.Warn("ignoring invalid header noise key", zap.String("key", key))
}

// containsWildcard reports whether a sectioned noise list is the documented
// "ignore everything" wildcard.
func containsWildcard(values []string) bool {
	for _, v := range values {
		if strings.TrimSpace(v) == "*" {
			return true
		}
	}
	return false
}

// warnIfRegexShaped flags a sectioned noise value that looks like a regex
// rather than a field path. Such a value used to be inert — it only tripped the
// whole-section skip — so silently reinterpreting it as a path would turn a
// green suite red with no explanation.
func warnIfRegexShaped(logger *zap.Logger, section, value string) {
	if logger == nil || !looksLikeRegex(value) {
		return
	}
	if _, seen := warnedRegexShaped.LoadOrStore(section+"\x00"+value, struct{}{}); seen {
		return
	}
	logger.Warn("noise value looks like a regex but is read as a field path; use the dotted form to apply a regex",
		zap.String("section", section),
		zap.String("value", value),
		zap.String("dotted_equivalent", section+".<path>: ["+value+"]"))
}

func looksLikeRegex(value string) bool {
	if strings.HasPrefix(value, "^") || strings.HasSuffix(value, "$") {
		return true
	}
	for _, tok := range regexShapedTokens {
		if strings.Contains(value, tok) {
			return true
		}
	}
	return false
}

// JSONDiffWithNoiseControl compares JSON with support for both Path-based noise (e.g. "body.user.id")
// and Global noise (e.g. "timestamp") to be ignored everywhere.
func JSONDiffWithNoiseControl(validatedJSON ValidatedJSON, noise map[string][]string, ignoreOrdering bool, logger *zap.Logger) (JSONComparisonResult, error) {
	idx, globalKeys := splitJSONNoise(noise, logger)
	res, err := matchJSONWithNoiseHandlingIndexed("", validatedJSON.expected, validatedJSON.actual, idx, globalKeys, ignoreOrdering, false, nil)
	if len(res.jwtResignedFields) > 1 {
		sort.Strings(res.jwtResignedFields)
		res.jwtResignedFields = slices.Compact(res.jwtResignedFields)
	}
	return res, err
}

// containmentBudget is how many element pairs JSONContainsWithNoiseControl
// may compare across the unordered arrays of one document. Pairing the
// elements of an array in the same order costs one comparison per element;
// only a reordered array needs more. A variable so a test can spend it.
var containmentBudget = 1 << 20

// JSONContainsWithNoiseControl reports whether actual holds everything
// expected holds, compared exactly as JSONDiffWithNoiseControl compares the
// two, except that an object of actual may have members expected's does not:
// every member expected has is present and contains its expected value, and
// every array has as many elements as expected's, each expected element
// paired with a distinct element that contains it, by index, or, with
// ignoreOrdering, by a matching of the elements (an element no other pairing
// can take is never given away). This is "only new fields were added": a
// value, a type or a field that changed in any element, and an element added
// or removed, are not contained.
//
// decided is false when the unordered arrays held more element pairs than
// containmentBudget lets it compare; contains is then false too, so a caller
// never takes an undecided answer for containment.
func JSONContainsWithNoiseControl(validatedJSON ValidatedJSON, noise map[string][]string, ignoreOrdering bool, logger *zap.Logger) (contains, decided bool, err error) {
	idx, globalKeys := splitJSONNoise(noise, logger)
	c := &containment{budget: containmentBudget}
	res, err := matchJSONWithNoiseHandlingIndexed("", validatedJSON.expected, validatedJSON.actual, idx, globalKeys, ignoreOrdering, false, c)
	if c.budget < 0 {
		return false, false, nil
	}
	if err != nil {
		// A type that differs at the root is no containment.
		return false, true, nil
	}
	return res.matches, true, nil
}

// splitJSONNoise splits body noise as JSONDiffWithNoiseControl applies it.
func splitJSONNoise(noise map[string][]string, logger *zap.Logger) (noiseIndex, map[string][]*regexp.Regexp) {
	// Split noise into Path-based (contains dots) and Global (no dots)
	pathNoise := make(map[string][]string)
	globalKeys := make(map[string][]*regexp.Regexp)

	// A key with no dots is a Global Key, ignored everywhere. Its patterns are
	// carried through: a global key is by far the most common shape
	// (http.Match strips the "body." prefix, so "body.status" arrives here as
	// the dot-free "status"), and dropping them here would leave every such
	// entry an unconditional skip no matter what the caller wrote.
	for lk, k := range globalNoiseKeys(noise) {
		globalKeys[lk] = compilePatterns(noise[k], logger)
	}
	// A key with a dot is path-specific noise (e.g. "body.data.timestamp").
	for k, v := range noise {
		if strings.Contains(k, ".") {
			pathNoise[k] = v
		}
	}

	return buildNoiseIndex(pathNoise, logger), globalKeys
}

// containment asks matchJSONWithNoiseHandlingIndexed whether actual CONTAINS
// expected (JSONContainsWithNoiseControl) instead of whether it is equal to
// it. budget is the element pairs unordered arrays may still compare; below
// zero the walk gave up.
type containment struct {
	budget int
}

// pairAll reports whether each of n expected elements pairs with a distinct
// one of n actual elements that fits it, by augmenting paths (Kuhn): an
// element is moved to another fit when that frees one for an element that
// has no other, so a pairing is found whenever one exists, whatever the
// order. fits is asked each pair at most once, first the pair at the same
// index, so elements in the same order cost one comparison each. It gives up
// (false) once the budget is spent.
func (c *containment) pairAll(n int, fits func(i, j int) bool) ([]int, bool) {
	const unknown, yes, no = 0, 1, 2
	known := make(map[int]uint8)
	fit := func(i, j int) bool {
		switch known[i*n+j] {
		case yes:
			return true
		case no:
			return false
		}
		if c.budget--; c.budget < 0 {
			return false
		}
		ok := fits(i, j)
		known[i*n+j] = no
		if ok {
			known[i*n+j] = yes
		}
		return ok
	}
	owner := make([]int, n) // owner[j] is the expected element paired with j, or -1
	for j := range owner {
		owner[j] = -1
	}
	seen := make([]int, n) // seen[j] == round: j was tried in this round
	var try func(i, round int) bool
	try = func(i, round int) bool {
		for k := 0; k < n; k++ {
			j := (i + k) % n
			if seen[j] == round || !fit(i, j) {
				if c.budget < 0 {
					return false
				}
				continue
			}
			seen[j] = round
			if owner[j] < 0 || try(owner[j], round) {
				owner[j] = i
				return true
			}
			if c.budget < 0 {
				return false
			}
		}
		return false
	}
	for i := 0; i < n; i++ {
		if !try(i, i+1) {
			return nil, false
		}
	}
	return owner, true
}

// globalNoiseKeys maps each global (dot-free) noise key, lowercased, to the
// configured key whose entry applies to it. Keys that differ only in case
// ("CreatedAt", "createdAt") lower to one entry; the smallest configured key
// wins, as buildNoiseIndex orders path keys. Taking whichever came last in Go's
// map order made the same pair pass in one call and fail in the next when the
// two carried different patterns.
func globalNoiseKeys(noise map[string][]string) map[string]string {
	var out map[string]string
	for k := range noise {
		if strings.Contains(k, ".") {
			continue
		}
		lk := strings.ToLower(k)
		if won, ok := out[lk]; ok && won < k {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(noise))
		}
		out[lk] = k
	}
	return out
}

// matchJSONWithNoiseHandlingIndexed now accepts globalKeys to skip specific keys at any depth.
// contain, when non-nil, asks whether actual contains expected instead
// (JSONContainsWithNoiseControl): members only actual has are allowed, and
// unordered elements pair by a matching rather than first come.
func matchJSONWithNoiseHandlingIndexed(key string, expected, actual interface{}, ni noiseIndex, globalKeys map[string][]*regexp.Regexp, ignoreOrdering bool, ancestorNoisy bool, contain *containment) (JSONComparisonResult, error) {
	var out JSONComparisonResult
	// Type check fast-path (JSON unmarshal produces these concrete types).
	switch e := expected.(type) {
	case nil:
		if actual == nil {
			out.matches, out.isExact = true, true
			return out, nil
		}
		// A field recorded as null and replayed as something else. Nullable
		// volatile fields are exactly what a pattern is for, so consult the
		// noise entry against both values: the recorded one is "null".
		if av, ok := jsonScalarToString(actual); ok {
			if ancestorNoisy || noisyForValues(ni, key, "null", av) {
				out.matches, out.isExact = true, true
			}
			return out, nil
		}
		// null replaced by a container: no single value for a pattern to match,
		// and a retype is a schema change, so only an unconditional entry covers
		// it. Same rule as a scalar replaced by a container.
		if regs, noisy := ni.match(strings.ToLower(key)); ancestorNoisy || (noisy && len(regs) == 0) {
			out.matches, out.isExact = true, true
		}
		return out, nil

	case string:
		a, ok := actual.(string)
		if !ok {
			return out, errors.New("type not matched")
		}
		// SamePresignedSigV4: a presigned URL is compared but for its
		// signature and session token, which a replay's stand-in AWS
		// secret changes (presigned.go).
		if e == a || ancestorNoisy || noisyForValues(ni, key, e, a) || SamePresignedSigV4(e, a) {
			out.matches, out.isExact = true, true
		} else if SameSignedJWTExceptTimeAndSig(e, a) {
			out.matches, out.isExact = true, true
			out.jwtResignedFields = append(out.jwtResignedFields, jwtBodyFieldPath(key))
		}
		return out, nil

	case bool:
		a, ok := actual.(bool)
		if !ok {
			return out, errors.New("type not matched")
		}
		if e == a || ancestorNoisy || noisyForValues(ni, key, strconv.FormatBool(e), strconv.FormatBool(a)) {
			out.matches, out.isExact = true, true
		}
		return out, nil

	case float64, json.Number:
		if !isJSONNumber(actual) {
			return out, errors.New("type not matched")
		}
		if equalJSONNumbers(e, actual) || ancestorNoisy || noisyForValues(ni, key, jsonNumberToString(expected), jsonNumberToString(actual)) {
			out.matches, out.isExact = true, true
		}
		return out, nil

	case map[string]interface{}:
		a, ok := actual.(map[string]interface{})
		if !ok {
			return out, errors.New("type not matched")
		}

		// An entry with no patterns ignores the whole subtree, structure included.
		regs, noisy := ni.match(strings.ToLower(key))
		if noisy && len(regs) == 0 {
			out.matches, out.isExact = true, true
			return out, nil
		}
		// A pattern describes one scalar, so there is nothing here for it to
		// match. Keep walking the structure — a key added, removed or retyped
		// inside is still a real change — and let the descendant leaf VALUES be
		// accepted, which is the most the pattern could have been asking for.
		ancestorNoisy = ancestorNoisy || noisy

		// Quick length check — allows early exit if extra/missing keys (ignoring noisy children).
		// We still need to walk to account for noisy exclusions; so we won't return solely on len.
		isExact := true

		// Lowercased prefix once.
		prefix := ""
		if key != "" {
			prefix = key + "."
		}
		prefixLower := strings.ToLower(prefix)

		// The fields of a presigned POST on both sides: its signature and
		// session token are not compared, its policy is compared decoded
		// (presigned.go).
		presignedPost := presignedPostFields(e) != nil && presignedPostFields(a) != nil

		// 1) All expected keys must be present & match.
		for k, v := range e {
			val, ok := a[k]
			if !ok {
				// The replay dropped a key the recording had. Only an entry that
				// ignores the field unconditionally excuses that: a pattern has
				// no value to match against, and a field disappearing is a schema
				// change rather than a volatile value. Path noise and global noise
				// agree on this — previously the global form excused it even when
				// pattern-guarded, and the path form never excused it at all.
				if regs, isGlobal := globalKeys[strings.ToLower(k)]; isGlobal && len(regs) == 0 {
					continue
				}
				if regs, noisy := ni.match(prefixLower + strings.ToLower(k)); noisy && len(regs) == 0 {
					continue
				}
				return out, nil
			}

			// A pattern-guarded entry excuses the field only when the recorded
			// and the replayed value each match it (globalCoversPair).
			if regs, isGlobal := globalKeys[strings.ToLower(k)]; isGlobal && globalCoversPair(regs, v, val) {
				continue
			}

			childKeyLower := prefixLower + strings.ToLower(k)

			// If the child subtree is entirely noisy via path, skip deep compare.
			// A pattern-guarded child is NOT skipped here: it is walked so the
			// pattern reaches the scalars, and so that a scalar replaced by an
			// object or array is still reported.
			if regs, noisy := ni.match(childKeyLower); noisy && len(regs) == 0 {
				continue
			}

			if presignedPost && samePresignedPostField(k, v, val) {
				continue
			}

			res, err := matchJSONWithNoiseHandlingIndexed(prefix+k, v, val, ni, globalKeys, ignoreOrdering, ancestorNoisy, contain)
			if err != nil || !res.matches {
				return out, nil
			}
			if len(res.jwtResignedFields) > 0 {
				out.jwtResignedFields = append(out.jwtResignedFields, res.jwtResignedFields...)
			}
			if !res.isExact {
				isExact = false
				out.differences = append(out.differences, k)
				out.differences = append(out.differences, res.differences...)
			}
		}

		// 2) No unexpected non-noisy keys in actual. Containment allows them:
		// a member only actual has is a field added.
		for k := range a {
			if contain != nil {
				break
			}
			if _, ok := e[k]; ok {
				continue
			}
			// A key the recording lacks has no recorded value for a pattern to
			// match, so only an unconditional entry excuses it: the rule for a
			// key the replay dropped (above), the other way round. Not one
			// naming id keys (matchAdded): it speaks for the ids the recording
			// has, and this key is none of them.
			if regs, isGlobal := globalKeys[strings.ToLower(k)]; isGlobal && len(regs) == 0 {
				continue
			}
			childKeyLower := prefixLower + strings.ToLower(k)
			if regs, noisy := ni.matchAdded(childKeyLower); noisy && len(regs) == 0 {
				continue // ignore unexpected but noisy subtree
			}
			return out, nil
		}

		out.matches, out.isExact = true, isExact
		return out, nil

	case []interface{}:
		a, ok := actual.([]interface{})
		if !ok {
			return out, errors.New("type not matched")
		}
		if len(e) != len(a) {
			return out, nil
		}

		// No patterns ignores the whole slice, structure included.
		regs, noisy := ni.match(strings.ToLower(key))
		if noisy && len(regs) == 0 {
			out.matches, out.isExact = true, true
			return out, nil
		}
		// A pattern on an array of scalars is unambiguous — `ids: ["^ord-\d+$"]`
		// says every id looks like that — so it is applied per element and the
		// elements keep being compared. Only a heterogeneous or nested array
		// falls back to relaxing its values wholesale, for the same reason a map
		// does: there is no single value the pattern could be describing.
		if noisy && !allJSONScalars(e) {
			ancestorNoisy = true
		}

		// Fast path: if ordering matters, avoid O(n²).
		if !ignoreOrdering {
			isExact := true
			for i := 0; i < len(e); i++ {
				res, err := matchJSONWithNoiseHandlingIndexed(key, e[i], a[i], ni, globalKeys, ignoreOrdering, ancestorNoisy, contain)
				if err != nil || !res.matches {
					return out, nil
				}
				if len(res.jwtResignedFields) > 0 {
					out.jwtResignedFields = append(out.jwtResignedFields, res.jwtResignedFields...)
				}
				if !res.isExact {
					isExact = false
				}
			}
			out.matches, out.isExact = true, isExact
			return out, nil
		}

		// Containment pairs the elements by a matching: an element may contain
		// more than one expected element, so the first that fits is not
		// always the one to take.
		if contain != nil {
			n := len(e)
			var pairJWTFields map[int][]string
			owner, ok := contain.pairAll(n, func(i, j int) bool {
				res, err := matchJSONWithNoiseHandlingIndexed(key, e[i], a[j], ni, globalKeys, ignoreOrdering, ancestorNoisy, contain)
				if err != nil || !res.matches {
					return false
				}
				if len(res.jwtResignedFields) > 0 {
					if pairJWTFields == nil {
						pairJWTFields = make(map[int][]string)
					}
					pairJWTFields[i*n+j] = res.jwtResignedFields
				}
				return true
			})
			if !ok {
				return out, nil
			}
			if len(pairJWTFields) > 0 {
				for j, i := range owner {
					if fields := pairJWTFields[i*n+j]; len(fields) > 0 {
						out.jwtResignedFields = append(out.jwtResignedFields, fields...)
					}
				}
			}
			out.matches, out.isExact = true, true
			return out, nil
		}

		// ignoreOrdering == true: greedy matching with "used" flags to avoid reusing elements.
		used := make([]bool, len(a))
		isExact := true

		for i := 0; i < len(e); i++ {
			matched := false
			// Try primitive fast match first to reduce recursion.
			if j, ok := findAndClaimPrimitiveEqual(e[i], a, used); ok {
				used[j] = true
				matched = true
			} else {
				// Fallback to structural match.
				for j := 0; j < len(a); j++ {
					if used[j] {
						continue
					}
					childKey := key
					res, err := matchJSONWithNoiseHandlingIndexed(childKey, e[i], a[j], ni, globalKeys, ignoreOrdering, ancestorNoisy, contain)
					if err == nil && res.matches {
						if len(res.jwtResignedFields) > 0 {
							out.jwtResignedFields = append(out.jwtResignedFields, res.jwtResignedFields...)
						}
						if !res.isExact {
							isExact = false
							for _, v := range res.differences {
								if childKey != "" {
									v = childKey + "." + v
								}
								out.differences = append(out.differences, v)
							}
						}
						used[j] = true
						matched = true
						break
					}
				}
			}
			if !matched {
				out.matches, out.isExact = false, false
				return out, nil
			}
		}

		out.matches, out.isExact = true, isExact
		return out, nil
	}

	return out, errors.New("type not registered for json")
}

func anyRegexpMatchStr(s string, regs []*regexp.Regexp) bool {
	for _, re := range regs {
		if re != nil && re.MatchString(s) {
			return true
		}
	}
	return false
}

// noisyForValues reports whether the leaf at key should be ignored given its
// recorded and its replayed value.
//
// A noise entry with no patterns ignores the field unconditionally — that is
// what auto-detected noise emits and it is unchanged. An entry WITH patterns
// says the field may vary within them, so it ignores the field only when the
// recorded value and the replayed value are each one of them. Treating a
// pattern-guarded entry as an unconditional skip makes the pattern decorative,
// and checking one side only lets the other hold anything: a pattern written
// for the recorded value would pass whatever the replay returned.
func noisyForValues(ni noiseIndex, key, recorded, actual string) bool {
	regs, noisy := ni.match(strings.ToLower(key))
	switch {
	case !noisy:
		return false
	case len(regs) == 0:
		return true
	default:
		return anyRegexpMatchStr(recorded, regs) && anyRegexpMatchStr(actual, regs)
	}
}

// compilePatterns compiles a noise entry's patterns. A nil result means the
// entry has none, i.e. it ignores its field unconditionally.
func compilePatterns(patterns []string, logger *zap.Logger) []*regexp.Regexp {
	if len(patterns) == 0 {
		return nil
	}
	out := make([]*regexp.Regexp, 0, len(patterns))
	for _, p := range patterns {
		if p == "" || p == "*" {
			// "*" is the documented ignore-everything wildcard and "" says
			// nothing; neither is a regex, so compiling them would only produce
			// a spurious "invalid pattern" warning for a valid config.
			continue
		}
		re, err := getCompiledE(p)
		if err != nil {
			warnInvalidPattern(logger, p, err)
		}
		out = append(out, re)
	}
	if len(out) == 0 {
		// Every pattern was a sentinel, so the entry is unconditional.
		return nil
	}
	return out
}

// noisyForRegexps reports whether a noise entry covers this value. With no
// patterns it covers the field unconditionally; with patterns it covers only
// the values they describe.
//
// containersCovered decides the case where the value is a container and there
// is therefore no single value for a pattern to match. Say true only where the
// entry already covered the field before patterns were enforced, so that
// behaviour is preserved; say false where the field is newly appearing in the
// replay, because "a pattern that cannot match this" must not be read as
// "ignore it" — that would let an injected object through unchecked.
func noisyForRegexps(regs []*regexp.Regexp, value interface{}, containersCovered bool) bool {
	if len(regs) == 0 {
		return true
	}
	s, ok := jsonScalarToString(value)
	if !ok {
		return containersCovered
	}
	return anyRegexpMatchStr(s, regs)
}

// globalCoversPair reports whether a global entry's patterns regs excuse a
// field present on both sides with the recorded value rec and the live value
// live: an entry with no patterns whatever they are; one with patterns two
// scalars that each match one, or two containers of one kind (two objects,
// two arrays), which hold no single value for a pattern to match (the entry
// named the field). A scalar on one side and a container on the other, or an
// object on one and an array on the other, is a retype, a schema change no
// pattern excuses: the live value is outside the pattern, or the recorded
// one is.
func globalCoversPair(regs []*regexp.Regexp, rec, live interface{}) bool {
	if len(regs) == 0 {
		return true
	}
	rs, recScalar := jsonScalarToString(rec)
	ls, liveScalar := jsonScalarToString(live)
	if recScalar != liveScalar {
		return false
	}
	if !recScalar {
		_, recObject := rec.(map[string]interface{})
		_, liveObject := live.(map[string]interface{})
		return recObject == liveObject
	}
	return anyRegexpMatchStr(rs, regs) && anyRegexpMatchStr(ls, regs)
}

// allJSONScalars reports whether every element is a JSON scalar, i.e. the array
// is homogeneous enough for a single pattern to describe each element.
func allJSONScalars(vals []interface{}) bool {
	for _, v := range vals {
		if _, ok := jsonScalarToString(v); !ok {
			return false
		}
	}
	return true
}

// jsonScalarToString renders a JSON scalar for pattern matching. The second
// result is false for containers, which have no single value to match.
func jsonScalarToString(v interface{}) (string, bool) {
	switch t := v.(type) {
	case nil:
		return "null", true
	case string:
		return t, true
	case bool:
		return strconv.FormatBool(t), true
	case float64:
		return formatJSONNumber(t), true
	case json.Number:
		return t.String(), true
	}
	return "", false
}

func isJSONNumber(v interface{}) bool {
	switch v.(type) {
	case float64, json.Number:
		return true
	default:
		return false
	}
}

// normalizeDecimalNumber validates an RFC 8259 JSON number string and returns
// a unique canonical decimal representation in O(len(raw)) time and memory,
// without expanding scientific-notation exponents into huge big.Rat values.
// All mathematical zeros ("0", "-0", "-0.0", "0e99999999") normalize to "0".
// Non-zero values normalize to "<opt-minus><sigDigits>e<exp>" where sigDigits
// has no leading or trailing zeros and exp is the base-10 exponent of its
// leading digit.
func normalizeDecimalNumber(raw string) (string, bool) {
	n := len(raw)
	if n == 0 {
		return "", false
	}
	i := 0
	neg := false
	if raw[i] == '-' {
		neg = true
		i++
		if i == n {
			return "", false
		}
	}

	// Integer part: "0" or ([1-9][0-9]*).
	intStart := i
	if raw[i] == '0' {
		i++
	} else if raw[i] >= '1' && raw[i] <= '9' {
		i++
		for i < n && raw[i] >= '0' && raw[i] <= '9' {
			i++
		}
	} else {
		return "", false
	}
	intPart := raw[intStart:i]

	// Optional fractional part: "." [0-9]+
	var fracPart string
	if i < n && raw[i] == '.' {
		i++
		fracStart := i
		for i < n && raw[i] >= '0' && raw[i] <= '9' {
			i++
		}
		if i == fracStart {
			return "", false
		}
		fracPart = raw[fracStart:i]
	}

	// Optional exponent part: [eE] [+-]? [0-9]+
	expNeg := false
	var expDigits string
	if i < n && (raw[i] == 'e' || raw[i] == 'E') {
		i++
		if i < n && (raw[i] == '+' || raw[i] == '-') {
			expNeg = raw[i] == '-'
			i++
		}
		expStart := i
		for i < n && raw[i] >= '0' && raw[i] <= '9' {
			i++
		}
		if i == expStart {
			return "", false
		}
		expDigits = raw[expStart:i]
	}

	if i != n {
		return "", false
	}

	// Locate first and last non-zero digit across intPart + fracPart without allocating
	// if we only need a slice when all digits live in one part.
	totalDigits := len(intPart) + len(fracPart)
	digitAt := func(idx int) byte {
		if idx < len(intPart) {
			return intPart[idx]
		}
		return fracPart[idx-len(intPart)]
	}

	first := -1
	for idx := 0; idx < totalDigits; idx++ {
		if digitAt(idx) != '0' {
			first = idx
			break
		}
	}
	if first == -1 {
		return "0", true
	}
	last := totalDigits - 1
	for last > first && digitAt(last) == '0' {
		last--
	}

	var sig string
	if last < len(intPart) {
		sig = intPart[first : last+1]
	} else if first >= len(intPart) {
		sig = fracPart[first-len(intPart) : last-len(intPart)+1]
	} else {
		var sb strings.Builder
		sb.Grow(last - first + 1)
		sb.WriteString(intPart[first:])
		sb.WriteString(fracPart[:last-len(intPart)+1])
		sig = sb.String()
	}

	shift := int64(len(intPart) - 1 - first)
	// Strip leading zeros from exponent digits for compact parsing.
	expTrim := strings.TrimLeft(expDigits, "0")
	var expStr string
	if expTrim == "" {
		expStr = strconv.FormatInt(shift, 10)
	} else if len(expTrim) <= 18 {
		ev, err := strconv.ParseInt(expTrim, 10, 64)
		if err != nil {
			return "", false
		}
		if expNeg {
			ev = -ev
		}
		expStr = strconv.FormatInt(ev+shift, 10)
	} else {
		e := new(big.Int)
		if _, ok := e.SetString(expTrim, 10); !ok {
			return "", false
		}
		if expNeg {
			e.Neg(e)
		}
		e.Add(e, big.NewInt(shift))
		expStr = e.String()
	}

	var out strings.Builder
	out.Grow(len(sig) + len(expStr) + 2)
	if neg {
		out.WriteByte('-')
	}
	out.WriteString(sig)
	out.WriteByte('e')
	out.WriteString(expStr)
	return out.String(), true
}

// canonicalJSONNumber converts a JSON numeric value (json.Number, float64, or
// Go integer values used in programmatic json_contains expectations) to a
// canonical decimal form in linear time.
func canonicalJSONNumber(v interface{}) (string, bool) {
	switch x := v.(type) {
	case json.Number:
		return normalizeDecimalNumber(string(x))
	case float64:
		if math.IsNaN(x) {
			return "", false
		}
		if math.IsInf(x, 1) {
			return "+Inf", true
		}
		if math.IsInf(x, -1) {
			return "-Inf", true
		}
		return normalizeDecimalNumber(strconv.FormatFloat(x, 'g', -1, 64))
	case int:
		return normalizeDecimalNumber(strconv.FormatInt(int64(x), 10))
	case int64:
		return normalizeDecimalNumber(strconv.FormatInt(x, 10))
	case uint64:
		return normalizeDecimalNumber(strconv.FormatUint(x, 10))
	}
	return "", false
}

// EqualJSONNumbers reports whether two JSON numbers represent the exact same
// decimal value without float64 precision loss.
func EqualJSONNumbers(e, a interface{}) bool {
	return equalJSONNumbers(e, a)
}

func equalJSONNumbers(e, a interface{}) bool {
	if en, ok1 := e.(json.Number); ok1 {
		if an, ok2 := a.(json.Number); ok2 && en == an {
			_, valid := normalizeDecimalNumber(string(en))
			return valid
		}
	}
	c1, ok1 := canonicalJSONNumber(e)
	if !ok1 {
		return false
	}
	c2, ok2 := canonicalJSONNumber(a)
	if !ok2 {
		return false
	}
	return c1 == c2
}

func jsonNumberToString(v interface{}) string {
	switch t := v.(type) {
	case json.Number:
		return t.String()
	case float64:
		return formatJSONNumber(t)
	default:
		return fmt.Sprintf("%v", v)
	}
}

func areJSONTypesEqual(e, a interface{}) bool {
	if e == nil && a == nil {
		return true
	}
	if e == nil || a == nil {
		return false
	}
	if reflect.TypeOf(e) == reflect.TypeOf(a) {
		return true
	}
	if isJSONNumber(e) && isJSONNumber(a) {
		return true
	}
	return false
}

// formatJSONNumber renders a JSON number exactly as encoding/json would, so a
// pattern written against the value Keploy prints in its diff matches at
// replay. JSON numbers unmarshal to float64; reaching for plain 'f' formatting
// diverges from the printed form at both extremes (1e21 would render as
// "1000000000000000000000" and 1e-7 as "0.0000001").
func formatJSONNumber(f float64) string {
	abs := math.Abs(f)
	format := byte('f')
	if abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		format = 'e'
	}
	b := strconv.AppendFloat(nil, f, format, -1, 64)
	if format == 'e' {
		// Trim the exponent's leading zero, as encoding/json does: 1e-07 -> 1e-7.
		if n := len(b); n >= 4 && b[n-4] == 'e' && b[n-3] == '-' && b[n-2] == '0' {
			b[n-2] = b[n-1]
			b = b[:n-1]
		}
	}
	return string(b)
}

func findAndClaimPrimitiveEqual(x interface{}, arr []interface{}, used []bool) (int, bool) {
	switch v := x.(type) {
	case string:
		for i, y := range arr {
			if used[i] {
				continue
			}
			if ys, ok := y.(string); ok && ys == v {
				return i, true
			}
		}
	case float64, json.Number:
		for i, y := range arr {
			if used[i] {
				continue
			}
			if isJSONNumber(y) && equalJSONNumbers(v, y) {
				return i, true
			}
		}
	case bool:
		for i, y := range arr {
			if used[i] {
				continue
			}
			if yb, ok := y.(bool); ok && yb == v {
				return i, true
			}
		}
	}
	return -1, false
}

type ValidatedJSON struct {
	expected    interface{} // The expected JSON
	actual      interface{} // The actual JSON
	isIdentical bool
}

func (v *ValidatedJSON) IsIdentical() bool {
	return v.isIdentical
}
func (v *ValidatedJSON) Expected() interface{} {
	return v.expected
}
func (v *ValidatedJSON) Actual() interface{} {
	return v.actual
}

type JSONComparisonResult struct {
	matches           bool     // Indicates if the JSON strings match according to the criteria
	isExact           bool     // Indicates if the match is exact, considering ordering and noise
	differences       []string // Lists the keys or indices of values that are not the same
	jwtResignedFields []string // Body paths that matched only because a signed JWT was re-signed
}

func (v *JSONComparisonResult) IsExact() bool {
	return v.isExact
}
func (v *JSONComparisonResult) Matches() bool {
	return v.matches
}
func (v *JSONComparisonResult) Differences() []string {
	return v.differences
}
func (v *JSONComparisonResult) JWTResignedFields() []string {
	if len(v.jwtResignedFields) == 0 {
		return nil
	}
	return append([]string(nil), v.jwtResignedFields...)
}

// normalizeSchemaProperties returns a copy of props with every "integer" type
// rewritten to "number", recursively through nested properties and items.
//
// Contracts generated by different keploy versions disagree on this: until
// integer inference was added, every JSON number was typed "number". `keploy
// contract download` copies another service's already-generated schema verbatim
// rather than regenerating it, so a provider on an older keploy and a consumer
// on a newer one legitimately hold both spellings of the same field. These
// schemas are compared as raw marshalled JSON, so without normalising first the
// two spellings read as a difference: the request-body comparison rejects the
// candidate outright, and the response comparison renders a false diff.
//
// Normalising toward "number" is the safe direction: integer is a subset of
// number, so this cannot make a numeric type match a non-numeric one. The only
// distinction it discards is integer-vs-number, which no contract generated
// before this change carried at all.
// The copy is deep: the caller's loaded contract must not be mutated.
func normalizeSchemaProperties(props map[string]map[string]interface{}) map[string]map[string]interface{} {
	// Array-root and scalar-root schemas have no properties at all. Returning
	// an empty map instead of nil would marshal as {} where it used to be null.
	if props == nil {
		return nil
	}
	out, _ := normalizeSchemaTypes(props).(map[string]map[string]interface{})
	return out
}

func normalizeSchemaTypes(v interface{}) interface{} {
	switch t := v.(type) {
	case map[string]map[string]interface{}:
		out := make(map[string]map[string]interface{}, len(t))
		for k, val := range t {
			inner, _ := normalizeSchemaTypes(val).(map[string]interface{})
			out[k] = inner
		}
		return out
	case map[string]interface{}:
		out := make(map[string]interface{}, len(t))
		for k, val := range t {
			if k == "type" && val == "integer" {
				out[k] = "number"
				continue
			}
			out[k] = normalizeSchemaTypes(val)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(t))
		for i, val := range t {
			out[i] = normalizeSchemaTypes(val)
		}
		return out
	}
	return v
}

func MarshalRequestBodies(mockOperation, testOperation *models.Operation) (string, string, error) {
	var mockRequestBody []byte
	var testRequestBody []byte
	var err error
	if mockOperation.RequestBody != nil {
		mockRequestBody, err = json.Marshal(normalizeSchemaProperties(mockOperation.RequestBody.Content["application/json"].Schema.Properties))
		if err != nil {
			return "", "", fmt.Errorf("error marshalling mock RequestBody: %v", err)
		}
	}
	if testOperation.RequestBody != nil {
		testRequestBody, err = json.Marshal(normalizeSchemaProperties(testOperation.RequestBody.Content["application/json"].Schema.Properties))
		if err != nil {
			return "", "", fmt.Errorf("error marshalling test RequestBody: %v", err)
		}
	}
	return string(mockRequestBody), string(testRequestBody), nil
}

func MarshalResponseBodies(status string, mockOperation, testOperation *models.Operation) (string, string, error) {
	var mockResponseBody []byte
	var testResponseBody []byte
	var err error
	if mockOperation.Responses[status].Content != nil {
		mockResponseBody, err = json.Marshal(normalizeSchemaProperties(mockOperation.Responses[status].Content["application/json"].Schema.Properties))
		if err != nil {
			return "", "", fmt.Errorf("error marshalling mock ResponseBody: %v", err)
		}
	}
	if testOperation.Responses[status].Content != nil {
		testResponseBody, err = json.Marshal(normalizeSchemaProperties(testOperation.Responses[status].Content["application/json"].Schema.Properties))
		if err != nil {
			return "", "", fmt.Errorf("error marshalling test ResponseBody: %v", err)
		}
	}
	return string(mockResponseBody), string(testResponseBody), nil
}
func FindOperation(item models.PathItem) (*models.Operation, string) {
	operations := map[string]*models.Operation{
		"GET":    item.Get,
		"POST":   item.Post,
		"PUT":    item.Put,
		"DELETE": item.Delete,
		"PATCH":  item.Patch,
	}

	for method, operation := range operations {
		if operation != nil {
			return operation, method
		}
	}
	return nil, ""
}

// ParseIntoJSON Parse the json string into a geko type variable, it will maintain the order of the keys in the json.
func ParseIntoJSON(response string) (interface{}, error) {
	// Parse the response into a json object.
	if response == "" {
		return nil, nil
	}
	result, err := geko.JSONUnmarshal([]byte(response))
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal the response: %v", err)
	}
	return result, nil
}

func ValidateAndMarshalJSON(log *zap.Logger, exp, act *string) (ValidatedJSON, error) {
	var validatedJSON ValidatedJSON
	var expected interface{}
	var actual interface{}
	var err error
	if *exp != "" {
		expected, err = UnmarshallJSON(*exp, log)
		if err != nil {
			return validatedJSON, err
		}
	}
	if *act != "" {
		actual, err = UnmarshallJSON(*act, log)
		if err != nil {
			return validatedJSON, err
		}
	}

	validatedJSON.expected = expected
	validatedJSON.actual = actual
	if !areJSONTypesEqual(expected, actual) {
		validatedJSON.isIdentical = false
		return validatedJSON, nil
	}
	cleanExp, err := json.Marshal(expected)
	if err != nil {
		return validatedJSON, err
	}
	cleanAct, err := json.Marshal(actual)
	if err != nil {
		return validatedJSON, err
	}
	*exp = string(cleanExp)
	*act = string(cleanAct)
	validatedJSON.isIdentical = true
	return validatedJSON, nil
}

// UnmarshallJSON returns unmarshalled JSON object.
func UnmarshallJSON(s string, log *zap.Logger) (interface{}, error) {
	var result interface{}
	if s == "" {
		return nil, nil
	}
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	if err := d.Decode(&result); err != nil {
		if log != nil {
			utils.LogError(log, err, "cannot convert json string into json object", zap.Int("json_bytes", len(s)))
		}
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		if err == nil {
			err = errors.New("invalid character after top-level value")
		}
		if log != nil {
			utils.LogError(log, err, "cannot convert json string into json object", zap.Int("json_bytes", len(s)))
		}
		return nil, err
	}
	return result, nil
}

// maxLineLength is chars PER expected/actual string. Can be changed no problem
const maxLineLength = 50

// ansiRegex is compiled at init-time; if compilation fails, falls back to a never-matches regex.
var ansiRegex *regexp.Regexp

func init() {
	re, err := regexp.Compile(`\x1b\[[0-9;]*[a-zA-Z]`)
	if err != nil {
		// Same trap as getCompiled had: `(?!)` is not valid RE2, so this
		// fallback used to leave ansiRegex nil and every use of it would panic.
		// Unreachable while the pattern above is valid; kept correct so that
		// editing that pattern cannot reintroduce the crash.
		re = neverMatches
	}
	ansiRegex = re
}

var ansiResetCode = "\x1b[0m"

type DiffsPrinter struct {
	out                   io.Writer
	testCase              string
	statusExp             string
	statusAct             string
	headerExp             map[string]string
	headerAct             map[string]string
	bodyExp               string
	bodyAct               string
	bodyNoise             map[string][]string
	headNoise             map[string][]string
	hasarrayIndexMismatch bool
	text                  string
	typeExp               string
	typeAct               string
}

func (d *DiffsPrinter) SetHasarrayIndexMismatch(has bool) {
	d.hasarrayIndexMismatch = has
}

// NewDiffsPrinter is NewDiffsPrinterOut on os.Stdout: for a keploy command's
// own output (keploy contract), never a run's console an embedder chose.
func NewDiffsPrinter(testCase string) DiffsPrinter {
	return NewDiffsPrinterOut(os.Stdout, testCase)
}

// NewDiffsPrinterOut is a printer of testCase's diff on out, which it names
// whole (header values, bodies). A nil out prints nothing: the console of a
// run whose embedder set none (a k8s proxy's replayer, whose stdout is its
// pod's log), never os.Stdout.
func NewDiffsPrinterOut(out io.Writer, testCase string) DiffsPrinter {
	if out == nil {
		out = io.Discard
	}
	return DiffsPrinter{
		out:       out,
		testCase:  testCase,
		headerExp: map[string]string{},
		headerAct: map[string]string{},
		bodyNoise: map[string][]string{},
		headNoise: map[string][]string{},
	}
}

func newDiffTableRenderer() *renderer.Colorized {
	return renderer.NewColorized(renderer.ColorizedConfig{
		Header:    renderer.Tint{FG: renderer.Colors{color.FgHiRed}},
		Column:    renderer.Tint{Columns: []renderer.Tint{}},
		Footer:    renderer.Tint{FG: renderer.Colors{color.FgYellow}},
		Border:    renderer.Tint{FG: renderer.Colors{color.FgWhite}},
		Separator: renderer.Tint{FG: renderer.Colors{color.FgWhite}},
	})
}

func (d *DiffsPrinter) PushTypeDiff(exp, act string) {
	d.typeExp, d.typeAct = exp, act
}
func (d *DiffsPrinter) PushStatusDiff(exp, act string) {
	d.statusExp, d.statusAct = exp, act
}

func (d *DiffsPrinter) PushFooterDiff(key string) {
	d.hasarrayIndexMismatch = true
	d.text = key
}

func (d *DiffsPrinter) PushHeaderDiff(exp, act, key string, noise map[string][]string) {
	d.headerExp[key], d.headerAct[key], d.headNoise = exp, act, noise
}

func (d *DiffsPrinter) PushBodyDiff(exp, act string, noise map[string][]string) {
	d.bodyExp, d.bodyAct, d.bodyNoise = exp, act, noise
}
func (d *DiffsPrinter) Render() error {
	diffs := []string{}

	// Status (only when actually different)
	if d.statusExp != d.statusAct {
		s := sprintDiff(d.statusExp, d.statusAct, "status")
		if s != "" {
			diffs = append(diffs, s)
		}
	}

	// Headers (skip when empty/identical)
	s := sprintDiffHeader(d.headerExp, d.headerAct)
	if s != "" {
		diffs = append(diffs, s)
	}

	// Body (skip when empty/identical)
	if len(d.bodyExp) != 0 || len(d.bodyAct) != 0 {
		bE, bA := []byte(d.bodyExp), []byte(d.bodyAct)
		if json.Valid(bE) && json.Valid(bA) {
			difference, err := sprintJSONDiff(bE, bA, "body", d.bodyNoise)
			if err != nil {
				difference = sprintDiff(d.bodyExp, d.bodyAct, "body")
			}
			if difference != "" {
				diffs = append(diffs, difference)
			}
		} else {
			// Non-JSON; only show when something exists to show
			if !isBlankPair(d.bodyExp, d.bodyAct) {
				difference := expectActualTableWithColors(d.bodyExp, d.bodyAct, "body", false)
				diffs = append(diffs, difference)
			}
		}
	}

	// If nothing to show and no array-index warning, render nothing.
	if len(diffs) == 0 && !d.hasarrayIndexMismatch {
		return nil
	}

	var opts []tablewriter.Option
	opts = append(opts, tablewriter.WithHeaderAutoWrap(tw.WrapNone))
	opts = append(opts, tablewriter.WithRowAutoWrap(tw.WrapNone))
	opts = append(opts, tablewriter.WithTrimSpace(tw.Off))
	if !models.IsAnsiDisabled {
		opts = append(opts, tablewriter.WithRenderer(newDiffTableRenderer()))
	}
	opts = append(opts, tablewriter.WithRowAlignment(tw.AlignCenter))
	table := tablewriter.NewTable(d.out, opts...)
	table.Header([]string{d.testCase})

	for _, e := range diffs {
		if strings.TrimSpace(e) != "" {
			table.Append([]string{e})
		}
	}

	if d.hasarrayIndexMismatch {
		startPart := " Expected and actual value"
		var midPartpaint string

		if len(d.text) > 0 {
			if !models.IsAnsiDisabled {
				midPartpaint = color.New(color.FgRed).SprintFunc()(d.text)
			} else {
				midPartpaint = d.text
			}
			startPart += " of "
		}

		initalPart := utils.WarningSign + startPart
		endPaint := " are in different order but have the same objects"

		if !models.IsAnsiDisabled {
			yellowPaint := color.New(color.FgYellow).SprintFunc()
			initalPart = yellowPaint(initalPart)
			endPaint = yellowPaint(endPaint)
		}

		table.Append([]string{initalPart + midPartpaint + endPaint})
	}

	table.Render()
	return nil
}
func (d *DiffsPrinter) TableWriter(diffs []string) error {

	var opts []tablewriter.Option
	opts = append(opts, tablewriter.WithHeaderAutoWrap(tw.WrapNone))
	opts = append(opts, tablewriter.WithRowAutoWrap(tw.WrapNone))
	opts = append(opts, tablewriter.WithTrimSpace(tw.Off))
	if !models.IsAnsiDisabled {
		opts = append(opts, tablewriter.WithRenderer(newDiffTableRenderer()))
	}
	opts = append(opts, tablewriter.WithRowAlignment(tw.AlignCenter))
	table := tablewriter.NewTable(d.out, opts...)
	table.Header([]string{d.testCase})

	for _, e := range diffs {
		table.Append([]string{e})
	}
	if d.hasarrayIndexMismatch {
		startPart := " Expected and actual value"
		var midPartpaint string

		if len(d.text) > 0 {
			if !models.IsAnsiDisabled {
				midPartpaint = color.New(color.FgRed).SprintFunc()(d.text)
			} else {
				midPartpaint = d.text
			}
			startPart += " of "
		}

		initalPart := utils.WarningSign + startPart
		endPaint := " are in different order but have the same objects"

		if !models.IsAnsiDisabled {
			yellowPaint := color.New(color.FgYellow).SprintFunc()
			initalPart = yellowPaint(initalPart)
			endPaint = yellowPaint(endPaint)
		}

		table.Append([]string{initalPart + midPartpaint + endPaint})
	}
	table.Render()
	return nil
}

func (d *DiffsPrinter) RenderAppender() error {
	//Only show difference for the response body
	diffs := []string{}
	pass := true

	if d.typeExp != d.typeAct {
		diffs = append(diffs, sprintDiff(d.typeExp, d.typeAct, "request body type"))
		pass = false
	}
	if !pass {
		err := d.TableWriter(diffs)
		if err != nil {
			return err
		}
		return nil
	}

	if len(d.bodyExp) != 0 || len(d.bodyAct) != 0 {
		pass = false
		bE, bA := []byte(d.bodyExp), []byte(d.bodyAct)
		if json.Valid(bE) && json.Valid(bA) {
			difference, err := sprintJSONDiff(bE, bA, "response", d.bodyNoise)
			if err != nil {
				difference = sprintDiff(d.bodyExp, d.bodyAct, "response")
			}
			diffs = append(diffs, difference)
		} else {
			// If either body is not valid JSON, show expected as red and actual as green
			difference := expectActualTableWithColors(d.bodyExp, d.bodyAct, "response", false)
			diffs = append(diffs, difference)
		}
	}
	if !pass {
		err := d.TableWriter(diffs)
		if err != nil {
			return err
		}

	}

	return nil
}

// SchemaError represents a single schema mismatch
type SchemaError struct {
	Reason   string
	Expected string
	Actual   string
}

// SchemaDiffPrinter for printing schema mismatch errors
type SchemaDiffPrinter struct {
	out      io.Writer
	testCase string
	errors   []SchemaError
}

func NewSchemaDiffPrinter(testCase string) SchemaDiffPrinter {
	return NewSchemaDiffPrinterOut(os.Stdout, testCase)
}

// NewSchemaDiffPrinterOut is a printer of testCase's schema diff on out. A
// nil out prints nothing, as NewDiffsPrinterOut's does.
func NewSchemaDiffPrinterOut(out io.Writer, testCase string) SchemaDiffPrinter {
	if out == nil {
		out = io.Discard
	}
	return SchemaDiffPrinter{
		out:      out,
		testCase: testCase,
		errors:   []SchemaError{},
	}
}

func (s *SchemaDiffPrinter) PushError(reason, expected, actual string) {
	s.errors = append(s.errors, SchemaError{
		Reason:   reason,
		Expected: expected,
		Actual:   actual,
	})
}

func (s *SchemaDiffPrinter) Render() error {
	if len(s.errors) == 0 {
		return nil
	}

	var opts []tablewriter.Option
	opts = append(opts, tablewriter.WithHeaderAutoWrap(tw.WrapNone))
	opts = append(opts, tablewriter.WithHeaderAlignment(tw.AlignLeft))
	opts = append(opts, tablewriter.WithRowAutoWrap(tw.WrapNone))
	opts = append(opts, tablewriter.WithTrimSpace(tw.Off))
	if !models.IsAnsiDisabled {
		opts = append(opts, tablewriter.WithRenderer(newDiffTableRenderer()))
	}
	opts = append(opts, tablewriter.WithRowAlignment(tw.AlignLeft))
	table := tablewriter.NewTable(s.out, opts...)
	table.Header([]string{"Schema Check Failed", "Expected", "Actual"})

	for _, e := range s.errors {
		exp := e.Expected
		act := e.Actual
		reason := e.Reason

		table.Append([]string{reason, exp, act})
	}

	fmt.Fprintf(s.out, "\nTestrun failed for testcase with id: %s\n", s.testCase)
	table.Render()
	fmt.Fprintln(s.out) // Add a newline after
	return nil
}

// stripANSI removes ANSI escape sequences for accurate emptiness checks.
func stripANSI(s string) string {
	if s == "" {
		return s
	}
	return ansiRegex.ReplaceAllString(s, "")
}

// isBlankPair returns true when both strings are effectively empty (ignoring ANSI and whitespace).
func isBlankPair(a, b string) bool {
	ta := strings.TrimSpace(stripANSI(a))
	tb := strings.TrimSpace(stripANSI(b))
	return ta == "" && tb == ""
}

/*
 * Returns a nice diff table where the left is the expect and the right
 * is the actual. each entry in expect and actual will contain the key
 * and the corresponding value.
 */
func sprintDiffHeader(expect, actual map[string]string) string {
	diff := jsonDiff.CompareHeaders(expect, actual)

	// If both sides render to nothing, skip the row entirely.
	if isBlankPair(diff.Expected, diff.Actual) {
		return ""
	}

	if len(diff.Expected) > maxLineLength || len(diff.Actual) > maxLineLength {
		return expectActualTable(diff.Expected, diff.Actual, "header", false) // Don't centerize
	}
	return expectActualTable(diff.Expected, diff.Actual, "header", true)
}

/*
 * Returns a nice diff table where the left is the expect and the right
 * is the actual. For JSON-based diffs use SprintJSONDiff
 * field: body, status...
 */
func sprintDiff(expect, actual, field string) string {
	// Fast skip if identical (including ANSI/whitespace-insensitive no-op)
	if expect == actual || isBlankPair(expect, actual) {
		return ""
	}

	diff := jsonDiff.Compare(expect, actual)

	// If the computed diff is blank, also skip.
	if isBlankPair(diff.Expected, diff.Actual) {
		return ""
	}

	if len(expect) > maxLineLength || len(actual) > maxLineLength {
		return expectActualTable(diff.Expected, diff.Actual, field, false)
	}
	return expectActualTable(diff.Expected, diff.Actual, field, true)
}

/* This will return the json diffs in a beautifull way. It will in fact
 * create a colorized table-based expect-response string and return it.
 * on the left-side there'll be the expect and on the right the actual
 * response. Its important to mention the inputs must to be a json. If
 * the body isnt in the rest-api formats (what means it is not json-based)
 * its better to use a generic diff output as the SprintDiff.
 */
func sprintJSONDiff(json1 []byte, json2 []byte, field string, noise map[string][]string) (string, error) {
	diff, err := jsonDiff.CompareJSON(json1, json2, noise, false)
	if err != nil {
		return "", err
	}
	// Skip if both sides render blank
	if isBlankPair(diff.Expected, diff.Actual) {
		return "", nil
	}
	result := expectActualTable(diff.Expected, diff.Actual, field, false)
	return result, nil
}

func wrapTextWithAnsi(input string) string {
	scanner := bufio.NewScanner(strings.NewReader(input)) // Create a scanner to read the input string line by line.
	var wrappedBuilder strings.Builder                    // Builder for the resulting wrapped text.
	currentAnsiCode := ""                                 // Variable to hold the current ANSI escape sequence.
	lastAnsiCode := ""                                    // Variable to hold the last ANSI escape sequence.

	// Iterate over each line in the input string.
	for scanner.Scan() {
		line := scanner.Text() // Get the current line.

		// If there is a current ANSI code, append it to the builder.
		if currentAnsiCode != "" {
			wrappedBuilder.WriteString(currentAnsiCode)
		}

		// Find all ANSI escape sequences in the current line.
		startAnsiCodes := ansiRegex.FindAllString(line, -1)
		if len(startAnsiCodes) > 0 {
			// Update the last ANSI escape sequence to the last one found in the line.
			lastAnsiCode = startAnsiCodes[len(startAnsiCodes)-1]
		}

		// Append the current line to the builder.
		wrappedBuilder.WriteString(line)

		// Check if the current ANSI code needs to be reset or updated.
		if (currentAnsiCode != "" && !strings.HasSuffix(line, ansiResetCode)) || len(startAnsiCodes) > 0 {
			// If the current line does not end with a reset code or if there are ANSI codes, append a reset code.
			wrappedBuilder.WriteString(ansiResetCode)
			// Update the current ANSI code to the last one found in the line.
			currentAnsiCode = lastAnsiCode
		} else {
			// If no ANSI codes need to be maintained, reset the current ANSI code.
			currentAnsiCode = ""
		}

		// Append a newline character to the builder.
		wrappedBuilder.WriteString("\n")
	}

	// Return the processed string with properly wrapped ANSI escape sequences.
	return wrappedBuilder.String()
}

// truncateStrings applies truncation logic to expected and actual strings
// If both exceed 10000 bytes, truncate both to 10000 bytes
// If difference between them is more than 1000 bytes, limit the larger one
func truncateStrings(exp, act string) (string, string) {
	const maxBytes = 10000
	const maxDiff = 1000

	expLen := len(exp)
	actLen := len(act)
	expTruncated := false
	actTruncated := false

	// If both exceed max bytes, truncate both to max bytes
	if expLen > maxBytes && actLen > maxBytes {
		exp = textcut.Prefix(exp, maxBytes)
		act = textcut.Prefix(act, maxBytes)
		expTruncated = true
		actTruncated = true
	} else {
		// Calculate the difference
		diff := expLen - actLen
		if diff < 0 {
			diff = -diff // Get absolute difference
		}

		// If difference is more than maxDiff, adjust the larger one
		if diff > maxDiff {
			if expLen > actLen {
				// Expected is larger, truncate it
				newExpLen := min(actLen+maxDiff, maxBytes)
				if newExpLen < expLen {
					exp = textcut.Prefix(exp, newExpLen)
					expTruncated = true
				}
			} else {
				// Actual is larger, truncate it
				newActLen := min(expLen+maxDiff, maxBytes)
				if newActLen < actLen {
					act = textcut.Prefix(act, newActLen)
					actTruncated = true
				}
			}
		} else {
			// If either exceeds maxBytes individually, truncate it
			if expLen > maxBytes {
				exp = textcut.Prefix(exp, maxBytes)
				expTruncated = true
			}
			if actLen > maxBytes {
				act = textcut.Prefix(act, maxBytes)
				actTruncated = true
			}
		}
	}

	// Add truncation indicators
	if expTruncated {
		exp += "\n...(truncated, original length " + strconv.Itoa(expLen) + " bytes)"
	}
	if actTruncated {
		act += "\n...(truncated, original length " + strconv.Itoa(actLen) + " bytes)"
	}

	return exp, act
}
func expectActualTable(exp string, act string, field string, centerize bool) string {
	buf := &bytes.Buffer{}
	rowAlign := tw.AlignLeft
	if centerize {
		rowAlign = tw.AlignCenter
	}

	// Apply truncation logic
	exp, act = truncateStrings(exp, act)

	if models.IsAnsiDisabled {
		exp = stripANSI(exp)
		act = stripANSI(act)
	}

	colWidths := tw.NewMapper[int, int]().Set(0, maxLineLength).Set(1, maxLineLength)
	table := tablewriter.NewTable(buf,
		tablewriter.WithHeaderAutoWrap(tw.WrapNone),
		tablewriter.WithHeaderAlignment(tw.AlignCenter),
		tablewriter.WithRowAutoWrap(tw.WrapNone),
		tablewriter.WithRowAlignment(rowAlign),
		tablewriter.WithRendition(tw.Rendition{Borders: tw.BorderNone}),
		tablewriter.WithColumnWidths(colWidths),
	)
	table.Header([]string{fmt.Sprintf("Expect %v", field), fmt.Sprintf("Actual %v", field)})
	table.Append([]string{exp, act})
	table.Render()
	return buf.String()
}

// expectActualTableWithColors creates a table with colored expected (red) and actual (green) values
func expectActualTableWithColors(exp string, act string, field string, centerize bool) string {
	buf := &bytes.Buffer{}
	rowAlign := tw.AlignLeft
	if centerize {
		rowAlign = tw.AlignCenter
	}

	// Apply truncation logic before processing
	exp, act = truncateStrings(exp, act)

	if models.IsAnsiDisabled {
		exp = stripANSI(exp)
		act = stripANSI(act)
	} else {
		greenPaint := color.New(color.FgGreen)
		greenPaint.EnableColor()
		redPaint := color.New(color.FgRed)
		redPaint.EnableColor()

		exp = redPaint.SprintFunc()(exp)
		act = greenPaint.SprintFunc()(act)
	}

	exp = wrapTextWithAnsi(exp)
	act = wrapTextWithAnsi(act)

	colWidths := tw.NewMapper[int, int]().Set(0, maxLineLength).Set(1, maxLineLength)
	table := tablewriter.NewTable(buf,
		tablewriter.WithHeaderAutoWrap(tw.WrapNone),
		tablewriter.WithHeaderAlignment(tw.AlignCenter),
		tablewriter.WithRowAutoWrap(tw.WrapNone),
		tablewriter.WithRowAlignment(rowAlign),
		tablewriter.WithRendition(tw.Rendition{Borders: tw.BorderNone}),
		tablewriter.WithColumnWidths(colWidths),
	)
	table.Header([]string{fmt.Sprintf("Expect %v", field), fmt.Sprintf("Actual %v", field)})
	table.Append([]string{exp, act})
	table.Render()
	return buf.String()
}
func Contains(elems []string, v string) bool {
	for _, s := range elems {
		if v == s {
			return true
		}
	}
	return false
}

func checkKey(res *[]models.HeaderResult, key string) bool {
	for _, v := range *res {
		if key == v.Expected.Key {
			return false
		}
	}
	return true
}

func CompareHeaders(h1 http.Header, h2 http.Header, res *[]models.HeaderResult, noise map[string][]string) bool {
	if res == nil {
		return false
	}
	match := true
	// loweredNoise is built once per CompareHeaders call. Its primary benefit is
	// CORRECTNESS, not perf: it (1) merges regex slices on case-only noise-key
	// collisions without dropping either entry — the set of regexes is preserved
	// even though the merged slice order depends on Go map iteration
	// (e.g. X-Correlation-Id + x-correlation-id),
	// and (2) lets isHeaderNoisy look up the sentinel "header" key regardless
	// of the user's casing. Perf-wise it pays one map build + defensive slice
	// copies per call; strings.ToLower inside SubstringKeyMatch still scans each
	// map key per call (no allocation on already-lowercase input, but an O(L)
	// scan per key). We accept that cost to keep the helper idempotent rather
	// than require a silent precondition on exported callers. A true O(N+M)
	// fast path would require a skip-ToLower-if-pre-normalized invariant on
	// the exported helper — we kept the helper idempotent instead to avoid a
	// silent-failure API.
	loweredNoise := lowerHeaderNoise(noise)
	// Look up the "header"-scope sentinel via the normalized map so user-supplied
	// casing (e.g. "Header" / "HEADER") is still recognized as the whole-section
	// noise marker. The sentinel key is canonically lowercase "header".
	_, isHeaderNoisy := loweredNoise["header"]
	for k, v := range h1 {
		regexArr, isNoisy := SubstringKeyMatch(k, loweredNoise)
		val, ok := h2[k]
		if isNoisy && len(regexArr) != 0 {
			// A pattern says the header may vary within it, so it excuses the
			// header only when every recorded value and every replayed value
			// matches it, as body noise does: testing one side only would let
			// the other hold anything. A header the replay dropped has no value
			// to match, so a pattern-guarded entry does not excuse it — only an
			// unconditional entry does.
			isNoisy = ok && allMatchAnyRegex(v, regexArr) && allMatchAnyRegex(val, regexArr)
		}
		isNoisy = isNoisy || isHeaderNoisy
		if !isNoisy {
			if !ok {
				if checkKey(res, k) {
					*res = append(*res, models.HeaderResult{
						Normal: false,
						Expected: models.Header{
							Key:   k,
							Value: v,
						},
						Actual: models.Header{
							Key:   k,
							Value: nil,
						},
					})
				}

				match = false
				continue
			}
			if len(v) != len(val) {
				if checkKey(res, k) {
					*res = append(*res, models.HeaderResult{
						Normal: false,
						Expected: models.Header{
							Key:   k,
							Value: v,
						},
						Actual: models.Header{
							Key:   k,
							Value: val,
						},
					})
				}
				match = false
				continue
			}
			for i, e := range v {
				if val[i] != e && !SamePresignedSigV4(e, val[i]) && !SameSignedJWTExceptTimeAndSig(e, val[i]) {
					if checkKey(res, k) {
						*res = append(*res, models.HeaderResult{
							Normal: false,
							Expected: models.Header{
								Key:   k,
								Value: v,
							},
							Actual: models.Header{
								Key:   k,
								Value: val,
							},
						})
					}
					match = false
					continue
				}
			}
		}
		if checkKey(res, k) {
			*res = append(*res, models.HeaderResult{
				Normal: true,
				Expected: models.Header{
					Key:   k,
					Value: v,
				},
				Actual: models.Header{
					Key:   k,
					Value: val,
				},
			})
		}
	}
	for k, v := range h2 {
		regexArr, isNoisy := SubstringKeyMatch(k, loweredNoise)
		val, ok := h1[k]
		if isNoisy && len(regexArr) != 0 {
			// A header the recording lacks has no recorded value for a pattern
			// to match, so only an unconditional entry excuses it. One both
			// sides hold was judged, and recorded in res, by the loop above.
			isNoisy = false
		}
		isNoisy = isNoisy || isHeaderNoisy
		if isNoisy && checkKey(res, k) {
			*res = append(*res, models.HeaderResult{
				Normal: true,
				Expected: models.Header{
					Key:   k,
					Value: val,
				},
				Actual: models.Header{
					Key:   k,
					Value: v,
				},
			})
			continue
		}
		if !ok {
			if checkKey(res, k) {
				*res = append(*res, models.HeaderResult{
					Normal: false,
					Expected: models.Header{
						Key:   k,
						Value: nil,
					},
					Actual: models.Header{
						Key:   k,
						Value: v,
					},
				})
			}

			match = false
		}
	}
	return match
}

func MapToArray(mp map[string][]string) []string {
	var result []string
	for k := range mp {
		result = append(result, k)
	}
	return result
}

// lowerHeaderNoise is noise keyed by lowercased header name, the regex lists
// of keys that differ only by case merged (CompareHeaders says why).
func lowerHeaderNoise(noise map[string][]string) map[string][]string {
	loweredNoise := make(map[string][]string, len(noise))
	for k, v := range noise {
		lk := strings.ToLower(k)
		if existing, ok := loweredNoise[lk]; ok {
			// Case-collision. slices.Concat never writes into either operand:
			// it builds the result in a freshly grown slice (nil when the
			// total length is zero), so the result cannot alias `existing`
			// or `v` — unlike `append(existing, v...)`, which would write
			// into `existing`'s spare capacity. `existing` may share that
			// array with a caller-owned slice (we clone on first insert
			// below, but be defensive — a future change could reintroduce
			// sharing), and an in-place append could otherwise corrupt that
			// caller slice across repeated CompareHeaders calls.
			//
			// This replaced a hand-rolled make+append+append that was
			// equally non-aliasing; CodeQL flagged its
			// `len(existing)+len(v)` capacity as an allocation-size
			// overflow, which it is not — both operands are lengths of
			// in-memory slices parsed from keploy.yml, so the sum cannot
			// approach MaxInt, and a wrapped (negative) capacity would
			// panic in makeslice rather than under-allocate. Concat is the
			// clearer spelling of the same guarantee, not a fix for a real
			// hazard.
			loweredNoise[lk] = slices.Concat(existing, v)
		} else {
			// Clone `v` so later case-collision merges (or any downstream
			// mutation of loweredNoise) can never grow/duplicate the caller's
			// original noise-map slice. The caller's `noise` is treated as
			// read-only config. slices.Clone maps nil to nil rather than to an
			// empty non-nil slice; that is safe because nothing downstream
			// distinguishes the two — the "header" sentinel lookup and the
			// collision branch above both key off map-entry presence, and every
			// consumer of the regex list only tests len(...) != 0.
			loweredNoise[lk] = slices.Clone(v)
		}
	}
	return loweredNoise
}

// SubstringKeyMatch returns the regex list associated with a matching noise
// key that occurs as a substring of s. The comparison is case-insensitive on
// BOTH sides: s is folded to lower case internally, and each key in mp is
// folded to lower case on the fly. This keeps HTTP header key matching
// case-insensitive regardless of how the user cased the noise pattern in
// keploy.yml (e.g. "x-correlation-id" vs "X-Correlation-Id").
//
// The helper is idempotent to pre-lowering: callers MAY pre-lowercase the
// map keys to avoid redundant ToLower allocations in hot paths (see
// CompareHeaders, which hoists the normalization out of a per-header loop),
// but it is NOT a precondition — correctness is preserved either way. Passing
// an already-lowercase key makes the inner ToLower a cheap no-op.
//
// Go map iteration order is unspecified, so when multiple keys in mp could
// match s, any one of them may be returned — callers MUST NOT rely on a
// specific match precedence. Callers cannot impose precedence on this
// function: it iterates mp internally, so sorting keys before the call has
// no effect. For call sites that need deterministic match precedence, pass
// the keys as an ordered slice via a different helper — SubstringKeyMatch
// does not accept one today.
func SubstringKeyMatch(s string, mp map[string][]string) ([]string, bool) {
	_, patterns, ok := HeaderNoiseEntry(s, mp)
	if !ok {
		return []string{}, false
	}
	return patterns, true
}

// func CheckStringExist(s string, mp map[string][]string) ([]string, bool) {
// 	if val, ok := mp[s]; ok {
// 		return val, ok
// 	}
// 	return []string{}, false
// }

func AddHTTPBodyToMap(body string, m map[string][]string) error {
	// add body
	if json.Valid([]byte(body)) {
		var result interface{}

		err := json.Unmarshal([]byte(body), &result)
		if err != nil {
			return err
		}
		j := Flatten(result)
		for k, v := range j {
			nk := "body"
			if k != "" {
				nk = nk + "." + k
			}
			m[nk] = v
		}
	} else {
		// add it as raw text
		m["body"] = []string{body}
	}
	return nil
}

// Flatten takes a map and returns a new one where nested maps are replaced
// by dot-delimited keys.
// examples of valid jsons - https://developer.mozilla.org/en-US/docs/Web/JavaScript/Reference/Global_Objects/JSON/parse#examples
func Flatten(j interface{}) map[string][]string {
	if j == nil {
		return map[string][]string{"": {""}}
	}
	o := make(map[string][]string)
	x := reflect.ValueOf(j)
	switch x.Kind() {
	case reflect.Map:
		m, ok := j.(map[string]interface{})
		if !ok {
			return map[string][]string{}
		}
		for k, v := range m {
			nm := Flatten(v)
			for nk, nv := range nm {
				fk := k
				if nk != "" {
					fk = fk + "." + nk
				}
				o[fk] = nv
			}
		}
	case reflect.Bool:
		o[""] = []string{strconv.FormatBool(x.Bool())}
	case reflect.Float64:
		o[""] = []string{strconv.FormatFloat(x.Float(), 'E', -1, 64)}
	case reflect.String:
		o[""] = []string{x.String()}
	case reflect.Slice:
		child, ok := j.([]interface{})
		if !ok {
			return map[string][]string{}
		}
		for _, av := range child {
			nm := Flatten(av)
			for nk, nv := range nm {
				if ov, exists := o[nk]; exists {
					o[nk] = append(ov, nv...)
				} else {
					o[nk] = nv
				}
			}
		}
	}
	return o
}

func ArrayToMap(arr []string) map[string]bool {
	res := map[string]bool{}
	for i := range arr {
		res[arr[i]] = true
	}
	return res
}

func InterfaceToString(val interface{}) string {
	switch v := val.(type) {
	case int:
		return fmt.Sprintf("%d", v)
	case json.Number:
		return v.String()
	case float64:
		return fmt.Sprintf("%f", v)
	case bool:
		return fmt.Sprintf("%t", v)
	case string:
		return v
	default:
		return fmt.Sprintf("%v", v)
	}
}

func JsonContains(actualJSON string, expectedJSON map[string]interface{}) (bool, error) {
	if strings.TrimSpace(actualJSON) == "" {
		return false, fmt.Errorf("failed to unmarshal actual JSON: unexpected end of JSON input")
	}
	actual, err := UnmarshallJSON(actualJSON, nil)
	if err != nil {
		return false, fmt.Errorf("failed to unmarshal actual JSON: %v", err)
	}

	return containsRecursive(actual, expectedJSON), nil
}

// JSONValueEqual compares two decoded JSON values with mathematical equality
// for numbers regardless of whether they are json.Number, float64, or Go ints.
func JSONValueEqual(actual, expected interface{}) bool {
	return jsonValueEqual(actual, expected)
}

// jsonValueEqual compares two decoded JSON values with mathematical equality
// for numbers regardless of whether they are json.Number, float64, or Go ints.
func jsonValueEqual(actual, expected interface{}) bool {
	if equalJSONNumbers(actual, expected) {
		return true
	}
	switch ev := expected.(type) {
	case map[string]interface{}:
		av, ok := actual.(map[string]interface{})
		if !ok || len(av) != len(ev) {
			return false
		}
		for k, eChild := range ev {
			aChild, exists := av[k]
			if !exists || !jsonValueEqual(aChild, eChild) {
				return false
			}
		}
		return true
	case []interface{}:
		av, ok := actual.([]interface{})
		if !ok || len(av) != len(ev) {
			return false
		}
		for i := range ev {
			if !jsonValueEqual(av[i], ev[i]) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(actual, expected)
	}
}

// containsRecursive recursively checks if the expected data is in the actual data.
func containsRecursive(actual interface{}, expected map[string]interface{}) bool {
	actualMap, ok := actual.(map[string]interface{})
	if !ok {
		return false
	}
	for key, expectedValue := range expected {
		actualValue, exists := actualMap[key]
		if !exists {
			return false
		}

		switch v := expectedValue.(type) {
		case map[string]interface{}:
			if actualMapVal, ok := actualValue.(map[string]interface{}); ok {
				if !containsRecursive(actualMapVal, v) {
					return false
				}
			} else {
				return false
			}
		default:
			if !jsonValueEqual(actualValue, expectedValue) {
				return false
			}
		}
	}
	return true
}

// lowerMap returns a lower-cased copy of parameter keys.
func lowerMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[strings.ToLower(k)] = v
	}
	return out
}

// parseContentType tries strict parsing, then a tolerant fallback.
// okStrict indicates whether strict parsing succeeded.
func ParseContentType(raw string) (typ string, params map[string]string, okStrict bool, err error) {
	if raw == "" {
		return "", nil, false, nil
	}
	t, p, e := mime.ParseMediaType(raw)
	if e == nil {
		return strings.ToLower(t), lowerMap(p), true, nil
	}
	// tolerant fallback: take token before ';', trim, lowercase
	token := strings.ToLower(strings.TrimSpace(strings.Split(raw, ";")[0]))
	if token == "" || !strings.Contains(token, "/") {
		// no usable fallback
		return "", nil, false, e
	}
	return token, map[string]string{}, false, e
}

// compareSlicesIgnoreOrder checks if two string slices contain the same elements,
// regardless of their order. It returns true if they do, and false otherwise.
func CompareSlicesIgnoreOrder(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	// Create a frequency map of elements in the first slice.
	freq := make(map[string]int, len(a))
	for _, item := range a {
		freq[item]++
	}

	// Decrement the frequency for each element in the second slice.
	for _, item := range b {
		if freq[item] == 0 {
			// If an element is not in the map or its count is already zero,
			// the slices are not identical.
			return false
		}
		freq[item]--
	}

	// If the loop completes, the slices have the same elements.
	return true
}

// NormalizeNestedJSONForNoise rewrites a JSON string so that any string fields
// which themselves contain JSON are parsed into real JSON objects/arrays.
// It only does this for fields that are hinted by the noise configuration,
// i.e. when noise keys contain dotted paths like "json_response.timestamp".
//
// This lets noise entries such as "json_response.timestamp" work even when
// the original payload encodes that inner JSON as a string.
//
// If raw is not JSON, noise is empty, or any error occurs, it returns raw
// unchanged so it is safe to call in all conditions.
func NormalizeNestedJSONForNoise(raw string, noise map[string][]string, log *zap.Logger) string {
	if raw == "" || len(noise) == 0 {
		return raw
	}
	// Fast rejection: not JSON at all → nothing to normalize
	if !json.Valid([]byte(raw)) {
		return raw
	}

	// Collect "root" keys from noise that indicate nested paths.
	// Example: "json_response.timestamp" → root "json_response".
	rootKeys := make(map[string]bool)
	for k := range noise {
		parts := strings.SplitN(k, ".", 2)
		if len(parts) > 1 {
			root := strings.ToLower(parts[0])
			rootKeys[root] = true
		}
	}
	if len(rootKeys) == 0 {
		// No dotted paths → no need to rewrite nested JSON
		return raw
	}

	v, err := UnmarshallJSON(raw, nil)
	if err != nil {
		utils.LogError(log, err, "failed to unmarshal decoded gRPC data for normalization")
		return raw
	}

	normalizeNestedJSONValue(v, rootKeys)

	buf, err := json.Marshal(v)
	if err != nil {
		utils.LogError(log, err, "failed to re-marshal decoded gRPC data after normalization")
		return raw
	}
	return string(buf)
}

// normalizeNestedJSONValue walks the parsed JSON value and replaces any
// string fields whose key is in rootKeys and whose value is itself valid
// JSON with the parsed inner JSON.
func normalizeNestedJSONValue(v interface{}, rootKeys map[string]bool) {
	switch t := v.(type) {
	case map[string]interface{}:
		for k, val := range t {
			lowerKey := strings.ToLower(k)

			// If this key is in rootKeys and the value is a JSON string, unwrap it.
			if rootKeys[lowerKey] {
				if s, ok := val.(string); ok && pkg.LooksLikeJSON(s) && json.Valid([]byte(s)) {
					if inner, err := UnmarshallJSON(s, nil); err == nil {
						t[k] = inner
						val = inner
					}
				}
			}

			// Recurse into children to handle deeper nested wrappers.
			normalizeNestedJSONValue(val, rootKeys)
		}

	case []interface{}:
		for i := range t {
			normalizeNestedJSONValue(t[i], rootKeys)
		}
	}
}
