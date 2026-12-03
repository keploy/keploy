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

func TestHeaderNoiseEntry_UserSubstringNoisePreservedAndExactKeyIsolates(t *testing.T) {
	// Plain user noise keys continue to match by case-insensitive substring
	// identically to legacy behavior (including against headers whose names
	// contain those substrings).
	userNoise := map[string][]string{
		"token":   {"^[0-9a-f]{32}$"},
		"cookie":  {"^sid=[a-z]+; Path=/$"},
		"auth":    {"^Bearer [a-z]+$"},
		"session": {"^[0-9]+$"},
		"content": {"^text/plain; charset=[a-z]$"},
	}
	for _, tc := range []struct {
		header  string
		wantKey string
	}{
		{"X-Auth-Token", "token"},
		{"Set-Cookie", "cookie"},
		{"Authorization", "auth"},
		{"X-Session-Id", "session"},
		{"Content-Type", "content"},
	} {
		key, pats, ok := HeaderNoiseEntry(tc.header, userNoise)
		if !ok || key != tc.wantKey || len(pats) != 1 {
			t.Errorf("HeaderNoiseEntry(%q) = (%q, %v, %v), want (%q, 1 pattern, true)", tc.header, key, pats, ok, tc.wantKey)
		}
	}

	// ExactKey confines learned header patterns to exact header names:
	// ExactKey("x-id") matches X-Id and NEVER matches X-Idempotency-Key.
	exactNoise := map[string][]string{
		ExactKey("x-id"): {"^[0-9a-f]{32}$"},
	}
	if key, pats, ok := HeaderNoiseEntry("X-Id", exactNoise); !ok || key != ExactKey("x-id") || !slices.Equal(pats, []string{"^[0-9a-f]{32}$"}) {
		t.Errorf("HeaderNoiseEntry(X-Id) = (%q, %v, %v), want exact match", key, pats, ok)
	}
	if key, pats, ok := HeaderNoiseEntry("X-Idempotency-Key", exactNoise); ok {
		t.Errorf("HeaderNoiseEntry(X-Idempotency-Key) = (%q, %v, true), want false", key, pats)
	}
}
