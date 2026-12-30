package util

import (
	"encoding/json"
	"log"
	"regexp"
	"regexp/syntax"
	"strings"
	"sync"
	"sync/atomic"
)

// NoiseChecker holds compiled regex patterns and anchored literal strings from
// Mock.Noise for efficient repeated checking during mock matching. Safe for
// concurrent use.
type NoiseChecker struct {
	anchoredLiterals []string
	patterns         []*regexp.Regexp
}

// parseAnchoredLiteral reports whether pattern is an anchored literal ^...$
// whose body contains only plain text and backslash-escaped regex
// metacharacters (as emitted by "^" + regexp.QuoteMeta(v) + "$"). Empty
// anchored patterns (^$) return false so they keep exact regex semantics.
func parseAnchoredLiteral(pattern string) (string, bool) {
	if len(pattern) < 3 || pattern[0] != '^' || pattern[len(pattern)-1] != '$' {
		return "", false
	}
	inner := pattern[1 : len(pattern)-1]
	hasEscape := false
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if c == '\\' {
			if i+1 >= len(inner) {
				return "", false
			}
			next := inner[i+1]
			switch next {
			case '\\', '.', '+', '*', '?', '(', ')', '|', '[', ']', '{', '}', '^', '$':
				hasEscape = true
				i++
			default:
				return "", false
			}
			continue
		}
		switch c {
		case '.', '+', '*', '?', '(', ')', '|', '[', ']', '{', '}', '^', '$':
			return "", false
		}
	}
	if !hasEscape {
		return inner, true
	}
	var b strings.Builder
	b.Grow(len(inner))
	for i := 0; i < len(inner); i++ {
		if inner[i] == '\\' && i+1 < len(inner) {
			i++
		}
		b.WriteByte(inner[i])
	}
	return b.String(), true
}

// Global cache for compiled regexes to avoid recompiling the same patterns
// across multiple mock comparisons. Bounded to maxNoiseCacheSize entries;
// when the limit is reached the cache is cleared to reclaim memory.
const maxNoiseCacheSize = 1024

var (
	noiseCacheMu  sync.RWMutex
	noiseCache    = make(map[string]*regexp.Regexp)
	noiseCompiles atomic.Int64
)

// NoiseCompiles returns the number of regexp.Compile calls performed by
// getCachedRegexp in this process. Anchored literals (^QuoteMeta(v)$) bypass
// regexp compilation entirely and do not increment this counter.
func NoiseCompiles() int64 {
	return noiseCompiles.Load()
}

// getCachedRegexp returns a compiled regex for pattern, using a bounded cache.
// Invalid patterns are cached as nil entries to avoid repeated compile attempts.
func getCachedRegexp(pattern string) *regexp.Regexp {
	noiseCacheMu.RLock()
	re, found := noiseCache[pattern]
	noiseCacheMu.RUnlock()
	if found {
		return re // may be nil for previously-invalid patterns
	}
	noiseCompiles.Add(1)
	compiled, err := regexp.Compile(pattern)
	if err != nil {
		compiled = nil // will be cached as negative result
	}
	noiseCacheMu.Lock()
	// Evict all entries when cache is full to bound memory usage.
	if len(noiseCache) >= maxNoiseCacheSize {
		noiseCache = make(map[string]*regexp.Regexp)
	}
	if old, exists := noiseCache[pattern]; exists {
		compiled = old
	} else {
		noiseCache[pattern] = compiled
	}
	noiseCacheMu.Unlock()
	return compiled
}

// NewNoiseChecker compiles the regex patterns from Mock.Noise into a checker.
// Returns nil if patterns is nil or empty — callers should nil-check before use,
// or use the methods directly which handle nil receivers.
func NewNoiseChecker(patterns []string) *NoiseChecker {
	if len(patterns) == 0 {
		return nil
	}
	var literals []string
	var compiled []*regexp.Regexp
	for _, p := range patterns {
		if lit, ok := parseAnchoredLiteral(p); ok {
			literals = append(literals, lit)
			continue
		}
		if re := getCachedRegexp(p); re != nil {
			compiled = append(compiled, re)
		} else {
			log.Printf("keploy: ignoring invalid noise regex pattern %q in Mock.Noise — check the pattern syntax", p)
		}
	}
	if len(literals) == 0 && len(compiled) == 0 {
		return nil
	}
	return &NoiseChecker{anchoredLiterals: literals, patterns: compiled}
}

// IsNoisy reports whether value matches any of the obfuscation noise patterns,
// indicating it was redacted and should be skipped during match scoring.
func (nc *NoiseChecker) IsNoisy(value string) bool {
	if nc == nil {
		return false
	}
	for _, lit := range nc.anchoredLiterals {
		if value == lit {
			return true
		}
	}
	for _, re := range nc.patterns {
		if re.MatchString(value) {
			return true
		}
	}
	return false
}

// IsNoisyWithin reports whether a part of value matches one of the
// patterns as IsNoisy matches a whole value: each pattern is read with the
// anchors at its start and end dropped. A text the obfuscator redacted a
// value in (a SQL statement, a header's "Bearer " value) holds the
// redacted value among other text, and the pattern it wrote, anchored on
// the redacted value alone, matches it only so.
func (nc *NoiseChecker) IsNoisyWithin(value string) bool {
	if nc == nil {
		return false
	}
	for _, lit := range nc.anchoredLiterals {
		if strings.Contains(value, lit) {
			return true
		}
	}
	for _, re := range nc.patterns {
		if unanchored(re).MatchString(value) {
			return true
		}
	}
	return false
}

var (
	unanchoredMu    sync.RWMutex
	unanchoredCache = make(map[string]*regexp.Regexp)
	// unanchoredCompiles counts the patterns compiled without their anchors
	// (unanchored): one a pattern, however many values and checkers read it.
	unanchoredCompiles atomic.Int64
)

// UnanchoredCompiles is the count of patterns compiled without their
// anchors (IsNoisyWithin) in this process: one a pattern while the cache
// holds it, however many values and checkers read it. Rows that bound a miss
// report's cost read it.
func UnanchoredCompiles() int64 {
	return unanchoredCompiles.Load()
}

// unanchored is re with the anchors at its start and end dropped (of each
// alternative of it), bounded in a cache as getCachedRegexp's; re itself
// when it holds none, or when it cannot be read again.
func unanchored(re *regexp.Regexp) *regexp.Regexp {
	pattern := re.String()
	unanchoredMu.RLock()
	u, found := unanchoredCache[pattern]
	unanchoredMu.RUnlock()
	if found {
		return u
	}
	u = re
	if parsed, err := syntax.Parse(pattern, syntax.Perl); err == nil {
		// A pattern of anchors alone matches an empty value only: read
		// without them it would match every text.
		if dropped := dropEndAnchors(parsed); dropped.Op != syntax.OpEmptyMatch {
			unanchoredCompiles.Add(1)
			if c, err := regexp.Compile(dropped.String()); err == nil {
				u = c
			}
		}
	}
	unanchoredMu.Lock()
	if len(unanchoredCache) >= maxNoiseCacheSize {
		unanchoredCache = make(map[string]*regexp.Regexp)
	}
	unanchoredCache[pattern] = u
	unanchoredMu.Unlock()
	return u
}

// dropEndAnchors drops the begin anchor that opens r and the end anchor
// that closes it, in each alternative of an alternation and in a group.
func dropEndAnchors(r *syntax.Regexp) *syntax.Regexp {
	isBegin := func(op syntax.Op) bool { return op == syntax.OpBeginText || op == syntax.OpBeginLine }
	isEnd := func(op syntax.Op) bool { return op == syntax.OpEndText || op == syntax.OpEndLine }
	switch r.Op {
	case syntax.OpAlternate:
		for i, sub := range r.Sub {
			r.Sub[i] = dropEndAnchors(sub)
		}
	case syntax.OpCapture:
		r.Sub[0] = dropEndAnchors(r.Sub[0])
	case syntax.OpConcat:
		subs := r.Sub
		if len(subs) > 0 && isBegin(subs[0].Op) {
			subs = subs[1:]
		}
		if len(subs) > 0 && isEnd(subs[len(subs)-1].Op) {
			subs = subs[:len(subs)-1]
		}
		if len(subs) == 1 {
			return dropEndAnchors(subs[0])
		}
		r.Sub = subs
		if len(subs) == 0 {
			return &syntax.Regexp{Op: syntax.OpEmptyMatch}
		}
	}
	return r
}

// IsNoisyValue reports whether value (as interface{}) matches any noise pattern.
// Returns false for non-string values or if nc is nil.
func (nc *NoiseChecker) IsNoisyValue(value interface{}) bool {
	s, ok := value.(string)
	if !ok || nc == nil {
		return false
	}
	return nc.IsNoisy(s)
}

// StripNoisyJSON removes values matching noise patterns from a JSON body string.
// Returns the body as-is if it's not JSON or nc is nil.
func StripNoisyJSON(body string, nc *NoiseChecker) string {
	if nc == nil {
		return body
	}
	var data interface{}
	if err := json.Unmarshal([]byte(body), &data); err != nil {
		return body
	}
	stripped := StripNoisyFields(data, nc)
	b, err := json.Marshal(stripped)
	if err != nil {
		return body
	}
	return string(b)
}

// StripNoisyFields recursively removes noisy values from parsed JSON.
func StripNoisyFields(data interface{}, nc *NoiseChecker) interface{} {
	if nc == nil {
		return data
	}
	switch v := data.(type) {
	case map[string]interface{}:
		result := make(map[string]interface{})
		for key, val := range v {
			if nc.IsNoisyValue(val) {
				continue
			}
			result[key] = StripNoisyFields(val, nc)
		}
		return result
	case []interface{}:
		result := make([]interface{}, 0, len(v))
		for _, item := range v {
			if nc.IsNoisyValue(item) {
				continue
			}
			result = append(result, StripNoisyFields(item, nc))
		}
		return result
	default:
		return data
	}
}

// HasExtraNonNoisyKeys checks whether reqVal contains keys not present in
// mockVal. All mock keys are treated as present regardless of whether their
// values are noisy — only value comparison/recursion is skipped for noisy
// fields. Returns true if the request has extra keys at any non-noisy
// nesting level, or extra array elements beyond the mock's length.
func HasExtraNonNoisyKeys(mockVal, reqVal interface{}, nc *NoiseChecker) bool {
	switch mv := mockVal.(type) {
	case map[string]interface{}:
		rv, ok := reqVal.(map[string]interface{})
		if !ok {
			return false
		}
		// Build set of all mock keys — noisy keys are still valid keys,
		// we only skip their value comparison, not their presence.
		mockKeys := make(map[string]struct{}, len(mv))
		for k := range mv {
			mockKeys[k] = struct{}{}
		}
		for k := range rv {
			if _, exists := mockKeys[k]; !exists {
				return true
			}
		}
		// Recurse into shared non-noisy keys
		for k, mockField := range mv {
			if nc.IsNoisyValue(mockField) {
				continue
			}
			if reqField, exists := rv[k]; exists {
				if HasExtraNonNoisyKeys(mockField, reqField, nc) {
					return true
				}
			}
		}
		return false
	case []interface{}:
		rv, ok := reqVal.([]interface{})
		if !ok {
			return false
		}
		// Request array has more elements than mock array — extra data
		if len(rv) > len(mv) {
			return true
		}
		for i := 0; i < len(mv) && i < len(rv); i++ {
			if nc.IsNoisyValue(mv[i]) {
				continue
			}
			if HasExtraNonNoisyKeys(mv[i], rv[i], nc) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// JSONBodyMatchScore recursively compares mock and request JSON values,
// excluding noisy (obfuscated) values from scoring. Noisy values don't
// count towards matched or total — they are tracked separately.
func JSONBodyMatchScore(mockVal, reqVal interface{}, nc *NoiseChecker) (matched, total, noisy int) {
	if nc.IsNoisyValue(mockVal) {
		return 0, 0, 1
	}

	switch mv := mockVal.(type) {
	case map[string]interface{}:
		rv, ok := reqVal.(map[string]interface{})
		if !ok {
			return 0, 1, 0
		}
		for key, mockField := range mv {
			if nc.IsNoisyValue(mockField) {
				noisy++
				continue
			}
			reqField, exists := rv[key]
			if !exists {
				total++
				continue
			}
			m, t, n := JSONBodyMatchScore(mockField, reqField, nc)
			matched += m
			total += t
			noisy += n
		}
		return

	case []interface{}:
		rv, ok := reqVal.([]interface{})
		if !ok {
			return 0, 1, 0
		}
		for i := 0; i < len(mv); i++ {
			if nc.IsNoisyValue(mv[i]) {
				noisy++
				continue
			}
			if i >= len(rv) {
				total++
				continue
			}
			m, t, n := JSONBodyMatchScore(mv[i], rv[i], nc)
			matched += m
			total += t
			noisy += n
		}
		return

	default:
		total = 1
		if mockVal == reqVal {
			matched = 1
		}
		return
	}
}
