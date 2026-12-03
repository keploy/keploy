package matcher

import (
	"slices"
	"testing"
)

func TestJSONMatchKeyLeavesOutAnExactEntry(t *testing.T) {
	noise := map[string][]string{ExactKey("version"): {}, ExactKey("data[].at"): {}}
	a := JSONMatchKey(map[string]interface{}{"version": "a", "data": []interface{}{map[string]interface{}{"at": 1.0, "n": 1.0}}}, noise)
	b := JSONMatchKey(map[string]interface{}{"version": "b", "data": []interface{}{map[string]interface{}{"at": 2.0, "n": 1.0}}}, noise)
	if a != b {
		t.Fatal("two documents the comparison finds equal under the exact entries have different keys")
	}
}

func TestExactCovers(t *testing.T) {
	for _, c := range []struct {
		path, entry string
		want        bool
	}{
		{"version", "version", true},
		{"data.version", "version", false},
		{"data.versionlabel", "data.version", false},
		{"data.version.major", "data.version", true},
		{"data[].at", "data.at", true},
		{"[].heartbeats[].at", "heartbeats.at", true},
		{"[].heartbeats[].at", "heartbeats", true},
		{"version", "", false},
		{".version", "version", true},
	} {
		if got := exactCovers(c.path, c.entry); got != c.want {
			t.Errorf("exactCovers(%q, %q) = %v, want %v", c.path, c.entry, got, c.want)
		}
	}
}

func TestHeaderKeyCovers(t *testing.T) {
	for _, c := range []struct {
		name, key string
		want      bool
	}{
		{"X-Build", ExactKey("x-build"), true},
		{"X-Build-Id", ExactKey("x-build"), false},
		{"X-Build-Id", "x-build", true},
	} {
		if got := HeaderKeyCovers(c.name, c.key); got != c.want {
			t.Errorf("HeaderKeyCovers(%q, %q) = %v, want %v", c.name, c.key, got, c.want)
		}
	}
}

func TestExactKeyCovers(t *testing.T) {
	for _, c := range []struct {
		path, key, rank string
		covers, exact   bool
	}{
		{"version", ExactKey("version"), "version", true, true},
		{"data.Version", ExactKey("data.version"), "data.version", true, true},
		{"data.version", ExactKey("version"), "version", false, true},
		{"items[].at", ExactKey("items.at"), "items.at", true, true},
		{"results.0b7c5d9e-1c1f-4a55-9a8e-7f3c2e1d4b6a.traceid", ExactKey("results.{id}.traceId"), "results.{id}.traceid", true, true},
		{"data.version", "version", "", false, false},
	} {
		rank, covers, exact := ExactKeyCovers(c.path, c.key)
		if rank != c.rank || covers != c.covers || exact != c.exact {
			t.Errorf("ExactKeyCovers(%q, %q) = %q, %v, %v; want %q, %v, %v", c.path, c.key, rank, covers, exact, c.rank, c.covers, c.exact)
		}
	}
}

func TestHeaderNoiseEntry(t *testing.T) {
	rule := ExactKey("X-Build")
	for _, c := range []struct {
		noise    map[string][]string
		key      string
		patterns []string
		ok       bool
	}{
		{map[string][]string{"x-build": {}, rule: {"^b-"}}, "x-build", nil, true},
		{map[string][]string{"build": {"^c-"}, "x-build": {"^d-"}, rule: {"^b-"}}, "x-build", []string{"^d-", "^b-"}, true},
		{map[string][]string{"build": {"^c-"}, rule: {}}, rule, nil, true},
		{map[string][]string{rule: {"^b-"}}, rule, []string{"^b-"}, true},
		{map[string][]string{"x-build-id": {}, ExactKey("x-build-id"): {}}, "", nil, false},
	} {
		key, patterns, ok := HeaderNoiseEntry("X-Build", c.noise)
		if key != c.key || ok != c.ok || len(patterns) != len(c.patterns) || (len(patterns) > 0 && !slices.Equal(patterns, c.patterns)) {
			t.Errorf("HeaderNoiseEntry over %v = %q %q %v, want %q %q %v", c.noise, key, patterns, ok, c.key, c.patterns, c.ok)
		}
		if got, noisy := SubstringKeyMatch("X-Build", c.noise); noisy != c.ok || len(got) != len(c.patterns) {
			t.Errorf("SubstringKeyMatch over %v = %q %v, want HeaderNoiseEntry's patterns", c.noise, got, noisy)
		}
	}
}

func TestHeaderNoiseEntry_RefusesSubstringPatternShadowingProtectedHeaders(t *testing.T) {
	hex32 := []string{"^[0-9a-f]{32}$"}
	noise := map[string][]string{
		"key":              hex32,
		"token":            hex32,
		"x-id":             hex32,
		"secret":           {"^.*$"},
		"etag":             {},
		"x-amz-request-id": {},
		"x-amz-":           {},
	}

	// Substring pattern entries MUST NOT shadow protected headers.
	for _, prot := range []string{"X-Api-Key", "X-Auth-Token", "X-Idempotency-Key", "X-Client-Secret"} {
		if key, pats, ok := HeaderNoiseEntry(prot, noise); ok {
			t.Errorf("HeaderNoiseEntry(%q) = (%q, %v, true), want refused (false)", prot, key, pats)
		}
	}

	// User-stored unconditional (blank) entries on protected headers ARE preserved.
	for _, hdr := range []string{"ETag", "X-Amz-Request-Id", "X-Amz-Trace-Id"} {
		if _, pats, ok := HeaderNoiseEntry(hdr, noise); !ok || len(pats) != 0 {
			t.Errorf("HeaderNoiseEntry(%q) = (pats=%v, ok=%v), want unconditional match (ok=true, len=0)", hdr, pats, ok)
		}
	}

	// User-stored exact pattern entries on protected headers ARE preserved.
	exactNoise := map[string][]string{
		"x-api-key":              {"^sk-"},
		ExactKey("x-auth-token"): {"^tok-"},
	}
	if _, pats, ok := HeaderNoiseEntry("X-Api-Key", exactNoise); !ok || !slices.Equal(pats, []string{"^sk-"}) {
		t.Errorf("exact pattern on X-Api-Key = (%v, %v), want ([^sk-], true)", pats, ok)
	}
	if _, pats, ok := HeaderNoiseEntry("X-Auth-Token", exactNoise); !ok || !slices.Equal(pats, []string{"^tok-"}) {
		t.Errorf("ExactKey pattern on X-Auth-Token = (%v, %v), want ([^tok-], true)", pats, ok)
	}

	// Substring pattern on a non-protected header continues to match as before.
	if key, pats, ok := HeaderNoiseEntry("X-Custom-Key", noise); !ok || key != "key" || !slices.Equal(pats, hex32) {
		t.Errorf("HeaderNoiseEntry(X-Custom-Key) = (%q, %v, %v), want (key, %v, true)", key, pats, ok, hex32)
	}
}
