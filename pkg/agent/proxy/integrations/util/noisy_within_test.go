package util

import (
	"fmt"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
)

// IsNoisyWithin finds a pattern's value in a text that holds it among other
// text, with the pattern's own anchors (of each alternative too) dropped,
// and never reads a pattern of anchors alone as one that matches any text.
func TestIsNoisyWithin(t *testing.T) {
	for _, tc := range []struct {
		name     string
		patterns []string
		value    string
		want     bool
	}{
		{"the value alone", []string{`^xq7Lm2$`}, "xq7Lm2", true},
		{"the value inside a statement", []string{`^xq7Lm2$`}, "SELECT 1 FROM t WHERE k = 'xq7Lm2'", true},
		{"after a scheme", []string{`^xq7Lm2$`}, "Bearer xq7Lm2", true},
		{"an alternative of an alternation", []string{`^aaa$|^xq7Lm2$`}, "k = 'xq7Lm2'", true},
		{"a group", []string{`(^xq7Lm2$)`}, "k = 'xq7Lm2'", true},
		{"an alternation after a shared begin anchor", []string{`^(?:aaa$|xq7Lm2$)`}, "k = 'xq7Lm2'", true},
		{"a pattern with no anchors", []string{`xq7Lm2`}, "k = 'xq7Lm2'", true},
		{"the value of a pattern after another", []string{`^aaa$`, `^bbb$`, `^xq7Lm2$`}, "k = 'xq7Lm2'", true},
		{"a text without the value", []string{`^xq7Lm2$`}, "SELECT 1 FROM t WHERE k = 'other'", false},
		{"a pattern of anchors alone", []string{`^$`}, "SELECT 1", false},
		{"the value inside XML", []string{`^REDACTED_abc$`}, `<a>REDACTED_abc</a>`, true},
		{"a quoted dollar is the value's", []string{`REDACTED_abc\$`}, `pay REDACTED_abc$ now`, true},
		{"a quoted dollar is not an anchor", []string{`REDACTED_abc\$`}, `pay REDACTED_abc now`, false},
		{"a quoted backslash before the anchor", []string{`^REDACTED\\$`}, `x REDACTED\ y`, true},
		{"a pattern that does not compile", []string{`^(REDACTED$`}, `(REDACTED`, false},
		{"no patterns", nil, "xq7Lm2", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := NewNoiseChecker(tc.patterns).IsNoisyWithin(tc.value); got != tc.want {
				t.Fatalf("IsNoisyWithin(%q) with %q = %v, want %v", tc.value, tc.patterns, got, tc.want)
			}
		})
	}
}

var withinRun atomic.Int64

// A pattern is compiled without its anchors once, however many values and
// checkers (a recording's, a copy's) read it.
func TestIsNoisyWithinCompilesAPatternOnce(t *testing.T) {
	const n = 20
	run := withinRun.Add(1)
	patterns := make([]string, n)
	for i := range patterns {
		// Use a real regex character class so this exercises the unanchored
		// regex cache (anchored literals bypass regexp compilation completely).
		patterns[i] = fmt.Sprintf("^REDACTED_once%d_%d[0-9]?$", run, i)
	}
	compiles := UnanchoredCompiles()
	for checker := 0; checker < 3; checker++ {
		nc := NewNoiseChecker(patterns)
		for i := 0; i < 5; i++ {
			if !nc.IsNoisyWithin(fmt.Sprintf("k = 'REDACTED_once%d_%d'", run, i)) || nc.IsNoisyWithin("k = 'other'") {
				t.Fatal("the row is of values the patterns name, and one they do not")
			}
		}
	}
	if got := UnanchoredCompiles() - compiles; got != n {
		t.Errorf("%d patterns read by 3 checkers were compiled without their anchors %d times, want %d", n, got, n)
	}
}

func TestNoiseChecker_AnchoredLiterals_9072PatternsTwice_ZeroCompiles(t *testing.T) {
	// Equivalence check against regexp.Compile on tricky metacharacters and emails.
	cases := []struct {
		raw   string
		other string
	}{
		{"fake-user-0001@mask.invalid", "fake-user-0002@mask.invalid"},
		{"a+b*c?d(e)|[f]{g}^h$i\\j.k", "a+b*c?d(e)|[f]{g}^h$i\\jXk"},
		{"+91-98450-24538", "+91-98450-24539"},
		{"simple_token", "other_token"},
	}
	for _, tc := range cases {
		pat := "^" + regexp.QuoteMeta(tc.raw) + "$"
		nc := NewNoiseChecker([]string{pat})
		if !nc.IsNoisy(tc.raw) || nc.IsNoisy(tc.other) || nc.IsNoisy("x"+tc.raw) || nc.IsNoisy(tc.raw+"\n") {
			t.Fatalf("IsNoisy mismatch for %q", tc.raw)
		}
		if !nc.IsNoisyWithin("prefix "+tc.raw+" suffix") || nc.IsNoisyWithin("prefix "+tc.other+" suffix") {
			t.Fatalf("IsNoisyWithin mismatch for %q", tc.raw)
		}
	}

	const n = 9072
	pats := make([]string, n)
	vals := make([]string, n)
	for i := 0; i < n; i++ {
		v := fmt.Sprintf("fake-user-%05d@mask.invalid", i)
		vals[i] = v
		pats[i] = "^" + regexp.QuoteMeta(v) + "$"
	}
	beforeNoise := NoiseCompiles()
	beforeUnanch := UnanchoredCompiles()
	walk := func() {
		for i := 0; i < n; i++ {
			nc := NewNoiseChecker([]string{pats[i]})
			if !nc.IsNoisy(vals[i]) || !nc.IsNoisyWithin("email="+vals[i]+";") {
				t.Fatalf("pattern %d did not match", i)
			}
		}
	}
	walk()
	walk()
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(off int) {
			defer wg.Done()
			for i := off; i < n; i += 16 {
				nc := NewNoiseChecker([]string{pats[i]})
				if !nc.IsNoisy(vals[i]) {
					t.Errorf("concurrent pattern %d did not match", i)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	if got := NoiseCompiles() - beforeNoise; got != 0 {
		t.Fatalf("9072 anchored-literal patterns walked twice compiled %d regexes, want 0", got)
	}
	if got := UnanchoredCompiles() - beforeUnanch; got != 0 {
		t.Fatalf("9072 anchored-literal patterns walked twice compiled %d unanchored regexes, want 0", got)
	}
}

// A pattern that does not compile is kept as one (getCachedRegexp), never
// read within a text, and never compiled without its anchors.
func TestIsNoisyWithinReadsNoPatternThatDoesNotCompile(t *testing.T) {
	pat := fmt.Sprintf("^(unclosed%d$", withinRun.Add(1))
	compiles := UnanchoredCompiles()
	for i := 0; i < 2; i++ {
		if NewNoiseChecker([]string{pat}).IsNoisyWithin("(unclosed") {
			t.Fatal("a pattern that does not compile matched")
		}
	}
	noiseCacheMu.RLock()
	re, kept := noiseCache[pat]
	noiseCacheMu.RUnlock()
	if !kept || re != nil {
		t.Errorf("a pattern that does not compile is not kept as one (kept %v, %v)", kept, re)
	}
	if got := UnanchoredCompiles() - compiles; got != 0 {
		t.Errorf("a pattern that does not compile was compiled without its anchors %d times", got)
	}
}

// The patterns compiled without their anchors are bounded: a full cache is
// emptied.
func TestIsNoisyWithinPatternsAreBounded(t *testing.T) {
	run := withinRun.Add(1)
	for i := 0; i <= maxNoiseCacheSize; i++ {
		_ = NewNoiseChecker([]string{fmt.Sprintf("^bounded%d_%d$", run, i)}).IsNoisyWithin("x")
		unanchoredMu.RLock()
		n := len(unanchoredCache)
		unanchoredMu.RUnlock()
		if n > maxNoiseCacheSize {
			t.Fatalf("%d patterns compiled without their anchors are kept, more than %d", n, maxNoiseCacheSize)
		}
	}
}
