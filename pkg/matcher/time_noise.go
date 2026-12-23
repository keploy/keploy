package matcher

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg"
)

// BodyNoiseCoverage reports whether an existing body noise map already covers a
// given JSON field path using the same rules as JSONDiffWithNoiseControl
// (case-insensitive global keys, exact keys, substring path keys, ancestor
// keys, and NoiseIDKey collapsed keys).
type BodyNoiseCoverage struct {
	idx        noiseIndex
	globalKeys map[string]struct{}
	raw        map[string][]string
}

// NewBodyNoiseCoverage compiles bodyNoise for repeated path coverage checks.
func NewBodyNoiseCoverage(bodyNoise map[string][]string) BodyNoiseCoverage {
	idx, gks := splitJSONNoise(bodyNoise, nil)
	globals := make(map[string]struct{}, len(gks))
	for k := range gks {
		globals[k] = struct{}{}
	}
	return BodyNoiseCoverage{
		idx:        idx,
		globalKeys: globals,
		raw:        bodyNoise,
	}
}

// Covers reports whether any entry in the compiled body noise map covers path.
func (c BodyNoiseCoverage) Covers(path string) bool {
	p := ExactPath(path)
	if p == "" {
		return false
	}
	segs := strings.Split(p, ".")
	for _, seg := range segs {
		if _, ok := c.globalKeys[seg]; ok {
			return true
		}
	}
	for i := range segs {
		prefix := strings.Join(segs[:i+1], ".")
		if _, noisy := c.idx.match(prefix); noisy {
			return true
		}
		if _, noisy := c.idx.match("body." + prefix); noisy {
			return true
		}
	}
	if strings.Contains(p, NoiseIDKey) {
		for k := range c.raw {
			norm := k
			if cut, ok := strings.CutPrefix(norm, ExactKeyPrefix); ok {
				norm = cut
			}
			norm = ExactPath(strings.TrimPrefix(strings.ToLower(norm), "body."))
			if norm == "" {
				continue
			}
			collapsed := CollapseIDKeys(norm)
			if collapsed == p || strings.HasPrefix(p, collapsed+".") || strings.HasPrefix(collapsed, p+".") {
				return true
			}
		}
	}
	return false
}

// WriteTimeBodyKeySafe reports whether persisting a non-exact write-time noise
// key "body." + rel is safe against global-key and substring-key leakage on
// reload:
//   - A dot-free rel (becomes a global key on reload) is unsafe if any existing
//     entry in existingBody or any non-time path in the same document contains
//     rel as a segment (e.g. top-level "createdAt" would globally override
//     "body.order.createdAt": [regex] or silence "order.value": "ok").
//   - A dotted rel (substring-matched on reload) is unsafe if any existing
//     entry in existingBody or any non-time path in the same document contains
//     rel as a substring (e.g. "meta.date" would silence "meta.date_status" or
//     override an exact rule on "sub.meta.date").
//
// When unsafe, write-time omits the key and replay-time AddUnlearnedJSONTimeNoise
// handles the field safely using ExactKey(path) with zero leakage.
func WriteTimeBodyKeySafe(rel string, existingBody map[string][]string, nonTimePaths []string) bool {
	p := ExactPath(rel)
	if p == "" {
		return false
	}
	isGlobal := !strings.Contains(p, ".")
	hasIDKey := strings.Contains(p, NoiseIDKey)
	hitsPath := func(other string) bool {
		other = ExactPath(other)
		if other == "" {
			return false
		}
		if hasIDKey {
			other = CollapseIDKeys(other)
		}
		if other == p {
			return true
		}
		if isGlobal {
			for _, seg := range strings.Split(other, ".") {
				if seg == p {
					return true
				}
			}
			return false
		}
		return strings.Contains(other, p)
	}
	for k := range existingBody {
		norm := k
		if cut, ok := strings.CutPrefix(norm, ExactKeyPrefix); ok {
			norm = cut
		}
		norm = strings.TrimPrefix(strings.ToLower(norm), "body.")
		if hitsPath(norm) {
			return false
		}
	}
	for _, ntp := range nonTimePaths {
		if hitsPath(ntp) {
			return false
		}
	}
	return true
}

// HeaderNoiseCovers reports whether headerNoise already carries an entry
// covering header name (whole-section "header", exact key, or substring key).
func HeaderNoiseCovers(headerNoise map[string][]string, name string) bool {
	if len(headerNoise) == 0 {
		return false
	}
	if _, all := headerNoise["header"]; all {
		return true
	}
	_, _, covered := HeaderNoiseEntry(name, headerNoise)
	return covered
}

// HeaderNoiseHasPattern reports whether ANY entry in headerNoise covering name
// carries regex patterns (checked across all matching keys regardless of case
// tie-breaking).
func HeaderNoiseHasPattern(headerNoise map[string][]string, name string) bool {
	nameLower := strings.ToLower(name)
	for k, pats := range headerNoise {
		if len(pats) > 0 && headerKeyCovers(nameLower, k) {
			return true
		}
	}
	return false
}

const (
	jsonKindString uint8 = 1
	jsonKindNumber uint8 = 2
)

// AddUnlearnedJSONTimeNoise returns a noise map (cloning bodyNoise lazily only
// when adding entries) augmented with ExactKey entries for JSON response body
// leaves whose recorded and live values ALL read as times (pkg.IsTimeAt /
// pkg.IsTime) of the same JSON scalar kind and exact key casing, and differ,
// ONLY when no existing/learned entry in bodyNoise covers that path (Case 37n).
//
// Invariants:
//   - Uses ExactKey(path) so top-level keys never leak globally and dotted
//     keys never substring-match lookalike paths.
//   - Requires EVERY occurrence of a path across both expected and actual
//     documents to be a time scalar of the SAME scalar kind (string vs number)
//     and SAME exact key casing with equal occurrence counts, so key renames,
//     type retypes, partial array corruption, or missing keys never pass.
//   - Preserves 64-bit / 19-digit epoch-nanosecond integer precision via
//     json.Decoder.UseNumber().
//   - Never mutates bodyNoise in place.
func AddUnlearnedJSONTimeNoise(expBody, actBody string, expRef time.Time, bodyNoise map[string][]string, ignoreOrdering bool) map[string][]string {
	if expBody == actBody {
		return bodyNoise
	}
	expDoc, ok := decodeJSONUseNumber(expBody)
	if !ok {
		return bodyNoise
	}
	actDoc, ok := decodeJSONUseNumber(actBody)
	if !ok {
		return bodyNoise
	}

	expStats := map[string]*jsonPathStat{}
	actStats := map[string]*jsonPathStat{}
	unsafe := map[string]bool{}

	collectJSONPathStats(expDoc, "", "", expRef, true, ignoreOrdering, expStats, unsafe)
	collectJSONPathStats(actDoc, "", "", time.Now(), false, ignoreOrdering, actStats, unsafe)
	if !ignoreOrdering {
		markOrderedPresenceMismatch(expDoc, actDoc, "", unsafe)
	}

	cov := NewBodyNoiseCoverage(bodyNoise)
	out := bodyNoise
	cloned := false

	for p, es := range expStats {
		if p == "" || ExactPath(p) != p || es.nonScalar || es.nonTime || es.mixedKind || es.count == 0 || unsafe[p] {
			continue
		}
		as := actStats[p]
		if as == nil || as.nonScalar || as.nonTime || as.mixedKind || as.count != es.count || as.kind != es.kind {
			continue
		}
		if len(es.exactPaths) != 1 || !maps.Equal(es.exactPaths, as.exactPaths) {
			continue
		}
		if slices.Equal(es.vals, as.vals) {
			continue
		}
		if cov.Covers(p) {
			continue
		}
		if !cloned {
			out = CloneNoiseMap(bodyNoise)
			cloned = true
		}
		out[ExactKey(p)] = []string{}
	}
	return out
}

func decodeJSONUseNumber(raw string) (any, bool) {
	dec := json.NewDecoder(bytes.NewBufferString(raw))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, false
	}
	return doc, true
}

type jsonPathStat struct {
	count      int
	vals       []string
	kind       uint8
	mixedKind  bool
	nonScalar  bool
	nonTime    bool
	exactPaths map[string]struct{}
}

func getPathStat(stats map[string]*jsonPathStat, p string) *jsonPathStat {
	st := stats[p]
	if st == nil {
		st = &jsonPathStat{}
		stats[p] = st
	}
	return st
}

func collectJSONPathStats(v any, prefix, exactPrefix string, ref time.Time, useRef, ignoreOrdering bool, stats map[string]*jsonPathStat, unsafe map[string]bool) map[string]struct{} {
	var seen map[string]struct{}
	if ignoreOrdering {
		seen = map[string]struct{}{}
	}
	switch t := v.(type) {
	case map[string]any:
		if prefix != "" {
			getPathStat(stats, prefix).nonScalar = true
			if ignoreOrdering {
				seen[prefix] = struct{}{}
			}
		}
		for k, child := range t {
			p := strings.ToLower(k)
			ep := k
			if prefix != "" {
				p = prefix + "." + p
				ep = exactPrefix + "." + k
			}
			childSeen := collectJSONPathStats(child, p, ep, ref, useRef, ignoreOrdering, stats, unsafe)
			if ignoreOrdering {
				for sp := range childSeen {
					seen[sp] = struct{}{}
				}
			}
		}
	case []any:
		if prefix != "" {
			getPathStat(stats, prefix).nonScalar = true
			if ignoreOrdering {
				seen[prefix] = struct{}{}
			}
		}
		if !ignoreOrdering {
			for _, el := range t {
				collectJSONPathStats(el, prefix, exactPrefix, ref, useRef, false, stats, unsafe)
			}
			return nil
		}
		elemFreq := map[string]int{}
		for _, el := range t {
			elSeen := collectJSONPathStats(el, prefix, exactPrefix, ref, useRef, true, stats, unsafe)
			for sp := range elSeen {
				seen[sp] = struct{}{}
				elemFreq[sp]++
			}
		}
		if len(t) > 1 {
			for sp, freq := range elemFreq {
				if freq < len(t) {
					unsafe[sp] = true
				}
			}
		}
	default:
		if prefix == "" {
			return seen
		}
		if ignoreOrdering {
			seen[prefix] = struct{}{}
		}
		st := getPathStat(stats, prefix)
		if st.exactPaths == nil {
			st.exactPaths = map[string]struct{}{}
		}
		st.exactPaths[exactPrefix] = struct{}{}
		s, kind, ok := jsonTimeScalarString(v)
		if !ok {
			st.nonScalar = true
			return seen
		}
		if st.kind == 0 {
			st.kind = kind
		} else if st.kind != kind {
			st.mixedKind = true
		}
		st.count++
		st.vals = append(st.vals, s)
		isTime := pkg.IsTime(s)
		if useRef {
			isTime = pkg.IsTimeAt(s, ref)
		}
		if !isTime {
			st.nonTime = true
		}
	}
	return seen
}

func markSubtreeUnsafe(v any, prefix string, unsafe map[string]bool) {
	if prefix != "" {
		unsafe[prefix] = true
	}
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			p := strings.ToLower(k)
			if prefix != "" {
				p = prefix + "." + p
			}
			markSubtreeUnsafe(child, p, unsafe)
		}
	case []any:
		for _, el := range t {
			markSubtreeUnsafe(el, prefix, unsafe)
		}
	}
}

func markOrderedPresenceMismatch(expVal, actVal any, prefix string, unsafe map[string]bool) {
	switch e := expVal.(type) {
	case map[string]any:
		a, ok := actVal.(map[string]any)
		if !ok {
			markSubtreeUnsafe(expVal, prefix, unsafe)
			markSubtreeUnsafe(actVal, prefix, unsafe)
			return
		}
		for k, ev := range e {
			p := strings.ToLower(k)
			if prefix != "" {
				p = prefix + "." + p
			}
			av, exists := a[k]
			if !exists {
				markSubtreeUnsafe(ev, p, unsafe)
				continue
			}
			markOrderedPresenceMismatch(ev, av, p, unsafe)
		}
		for k, av := range a {
			if _, exists := e[k]; !exists {
				p := strings.ToLower(k)
				if prefix != "" {
					p = prefix + "." + p
				}
				markSubtreeUnsafe(av, p, unsafe)
			}
		}
	case []any:
		a, ok := actVal.([]any)
		if !ok || len(e) != len(a) {
			markSubtreeUnsafe(expVal, prefix, unsafe)
			markSubtreeUnsafe(actVal, prefix, unsafe)
			return
		}
		for i := range e {
			markOrderedPresenceMismatch(e[i], a[i], prefix, unsafe)
		}
	}
}

func jsonTimeScalarString(v any) (string, uint8, bool) {
	switch t := v.(type) {
	case string:
		return t, jsonKindString, true
	case json.Number:
		return t.String(), jsonKindNumber, true
	default:
		return "", 0, false
	}
}
