package util

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
)

var byteBoundRun atomic.Int64

func TestNewNoiseCheckerWithExact_LargeExactZeroRegexpCompile(t *testing.T) {
	if nc := NewNoiseCheckerWithExact(nil, nil); nc != nil {
		t.Fatalf("NewNoiseCheckerWithExact(nil, nil) = %v, want nil", nc)
	}
	if nc := NewNoiseCheckerWithExact([]string{}, []string{}); nc != nil {
		t.Fatalf("NewNoiseCheckerWithExact(empty, empty) = %v, want nil", nc)
	}
	if nc := NewNoiseCheckerWithExact(nil, []string{""}); nc != nil {
		t.Fatalf("NewNoiseCheckerWithExact(nil, empty-string) = %v, want nil", nc)
	}

	big8MiB := strings.Repeat("A", 8<<20)

	noiseCacheMu.RLock()
	cacheLenBefore := len(noiseCache)
	cacheBytesBefore := noiseCacheBytes
	noiseCacheMu.RUnlock()
	compilesBefore := NoiseCompiles()
	unanchoredBefore := UnanchoredCompiles()

	nc := NewNoiseCheckerWithExact(nil, []string{big8MiB})
	if nc == nil {
		t.Fatal("NewNoiseCheckerWithExact returned nil for non-empty exact value")
	}
	if len(nc.patterns) != 0 {
		t.Fatalf("expected 0 compiled regex patterns, got %d", len(nc.patterns))
	}
	if !nc.IsNoisy(big8MiB) {
		t.Fatal("IsNoisy failed to match exact 8 MiB value")
	}
	if nc.IsNoisy(big8MiB[:len(big8MiB)-1]) || nc.IsNoisy("other") {
		t.Fatal("IsNoisy matched non-matching value")
	}
	if !nc.IsNoisyWithin("prefix-" + big8MiB + "-suffix") {
		t.Fatal("IsNoisyWithin failed to match 8 MiB exact substring")
	}
	if nc.IsNoisyWithin("unrelated-value") {
		t.Fatal("IsNoisyWithin matched unrelated value")
	}

	if got := NoiseCompiles() - compilesBefore; got != 0 {
		t.Fatalf("expected 0 regex compiles for exact values, got %d", got)
	}
	if got := UnanchoredCompiles() - unanchoredBefore; got != 0 {
		t.Fatalf("expected 0 unanchored regex compiles for exact values, got %d", got)
	}
	noiseCacheMu.RLock()
	cacheLenAfter := len(noiseCache)
	cacheBytesAfter := noiseCacheBytes
	noiseCacheMu.RUnlock()
	if cacheLenAfter != cacheLenBefore || cacheBytesAfter != cacheBytesBefore {
		t.Fatalf("noiseCache mutated by exact-only NoiseChecker: len %d->%d, bytes %d->%d",
			cacheLenBefore, cacheLenAfter, cacheBytesBefore, cacheBytesAfter)
	}
}

func TestNewNoiseCheckerWithExact_AllHelpersWorkWithoutRegexPatterns(t *testing.T) {
	nc := NewNoiseCheckerWithExact(nil, []string{"SECRET_VAL"})
	if nc == nil {
		t.Fatal("expected non-nil NoiseChecker")
	}
	if !nc.IsNoisyValue("SECRET_VAL") || nc.IsNoisyValue("other") || nc.IsNoisyValue(42) {
		t.Fatal("IsNoisyValue mismatch on exact-only NoiseChecker")
	}
	stripped := StripNoisyJSON(`{"keep":"ok","secret":"SECRET_VAL"}`, nc)
	if strings.Contains(stripped, "SECRET_VAL") || !strings.Contains(stripped, `"keep":"ok"`) {
		t.Fatalf("StripNoisyJSON = %q, expected secret stripped and keep preserved", stripped)
	}
	mockObj := map[string]interface{}{"secret": "SECRET_VAL", "keep": "ok"}
	reqObj := map[string]interface{}{"secret": "LIVE_VAL", "keep": "ok"}
	if HasExtraNonNoisyKeys(mockObj, reqObj, nc) {
		t.Fatal("HasExtraNonNoisyKeys reported extra keys on matching shape")
	}
	matched, total, noisy := JSONBodyMatchScore(mockObj, reqObj, nc)
	if matched != 1 || total != 1 || noisy != 1 {
		t.Fatalf("JSONBodyMatchScore = (%d, %d, %d), want (1, 1, 1)", matched, total, noisy)
	}

	combined := NewNoiseCheckerWithExact([]string{`^pat_[0-9]+$`}, []string{"EXACT_ONLY"})
	if !combined.IsNoisy("EXACT_ONLY") || !combined.IsNoisy("pat_123") || combined.IsNoisy("miss") {
		t.Fatal("combined NoiseChecker IsNoisy mismatch")
	}
	if !combined.IsNoisyWithin("x EXACT_ONLY y") || !combined.IsNoisyWithin("x pat_456 y") || combined.IsNoisyWithin("x miss y") {
		t.Fatal("combined NoiseChecker IsNoisyWithin mismatch")
	}
}

func TestNoiseCachesRespectByteBounds(t *testing.T) {
	// Patterns larger than maxSingleCachedPatternBytes must compile and match
	// directly without being inserted into either global cache.
	oversizedBody := strings.Repeat("z", maxSingleCachedPatternBytes)
	oversizedPat := "^" + oversizedBody + "$"
	if len(oversizedPat) <= maxSingleCachedPatternBytes {
		t.Fatalf("oversized pattern length %d must exceed %d", len(oversizedPat), maxSingleCachedPatternBytes)
	}
	nc := NewNoiseChecker([]string{oversizedPat})
	if nc == nil {
		t.Fatal("expected oversized pattern to compile directly")
	}
	if !nc.IsNoisy(oversizedBody) {
		t.Fatal("oversized pattern failed IsNoisy")
	}
	if !nc.IsNoisyWithin("pre-" + oversizedBody + "-post") {
		t.Fatal("oversized pattern failed IsNoisyWithin")
	}
	noiseCacheMu.RLock()
	_, inNoise := noiseCache[oversizedPat]
	noiseCacheMu.RUnlock()
	if inNoise {
		t.Fatal("oversized pattern must not be inserted into noiseCache")
	}
	unanchoredMu.RLock()
	_, inUnanchored := unanchoredCache[oversizedPat]
	unanchoredMu.RUnlock()
	if inUnanchored {
		t.Fatal("oversized pattern must not be inserted into unanchoredCache")
	}

	// Inserting enough cacheable patterns to exceed maxNoiseCacheBytes (while
	// staying far below maxNoiseCacheSize) must reset both caches and keep
	// their tracked byte totals within maxNoiseCacheBytes at every step.
	run := byteBoundRun.Add(1)
	count := maxNoiseCacheBytes/maxSingleCachedPatternBytes + 2
	if count >= maxNoiseCacheSize {
		t.Fatalf("test setup error: count %d must stay below maxNoiseCacheSize %d", count, maxNoiseCacheSize)
	}
	var prevNoiseBytes, prevUnanchoredBytes int
	noiseEvicted := false
	unanchoredEvicted := false
	for i := 0; i < count; i++ {
		prefix := fmt.Sprintf("^bytebound%d_%04d_", run, i)
		padLen := maxSingleCachedPatternBytes - len(prefix) - 1
		pat := prefix + strings.Repeat("a", padLen) + "$"
		if len(pat) != maxSingleCachedPatternBytes {
			t.Fatalf("pattern length = %d, want %d", len(pat), maxSingleCachedPatternBytes)
		}
		checker := NewNoiseChecker([]string{pat})
		if checker == nil {
			t.Fatalf("failed to build checker for pattern %d", i)
		}
		_ = checker.IsNoisyWithin("nomatch")

		noiseCacheMu.RLock()
		nb := noiseCacheBytes
		nl := len(noiseCache)
		noiseCacheMu.RUnlock()
		if nb > maxNoiseCacheBytes {
			t.Fatalf("noiseCacheBytes = %d exceeds maxNoiseCacheBytes %d", nb, maxNoiseCacheBytes)
		}
		if nl > maxNoiseCacheSize {
			t.Fatalf("noiseCache len = %d exceeds maxNoiseCacheSize %d", nl, maxNoiseCacheSize)
		}
		if i > 0 && nb < prevNoiseBytes {
			noiseEvicted = true
		}
		prevNoiseBytes = nb

		unanchoredMu.RLock()
		ub := unanchoredCacheBytes
		ul := len(unanchoredCache)
		unanchoredMu.RUnlock()
		if ub > maxNoiseCacheBytes {
			t.Fatalf("unanchoredCacheBytes = %d exceeds maxNoiseCacheBytes %d", ub, maxNoiseCacheBytes)
		}
		if ul > maxNoiseCacheSize {
			t.Fatalf("unanchoredCache len = %d exceeds maxNoiseCacheSize %d", ul, maxNoiseCacheSize)
		}
		if i > 0 && ub < prevUnanchoredBytes {
			unanchoredEvicted = true
		}
		prevUnanchoredBytes = ub
	}
	if !noiseEvicted {
		t.Fatal("expected noiseCache to evict when exceeding maxNoiseCacheBytes")
	}
	if !unanchoredEvicted {
		t.Fatal("expected unanchoredCache to evict when exceeding maxNoiseCacheBytes")
	}
}
