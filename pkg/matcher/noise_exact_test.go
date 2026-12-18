package matcher

import (
	"slices"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"gopkg.in/yaml.v3"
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

func TestExactHeaderNoiseKey_ParseAndSplitNoise(t *testing.T) {
	key := ExactHeaderNoiseKey("  X-Trace  ")
	if key != "header.=x-trace" {
		t.Fatalf("ExactHeaderNoiseKey = %q, want %q", key, "header.=x-trace")
	}
	if strings.ContainsRune(key, '\x00') {
		t.Fatalf("ExactHeaderNoiseKey must not contain NUL bytes: %q", key)
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 0x20 || key[i] > 0x7e {
			t.Fatalf("ExactHeaderNoiseKey must be printable ASCII, got byte 0x%02x in %q", key[i], key)
		}
	}

	for _, c := range []struct {
		in       string
		wantName string
		wantOK   bool
	}{
		{"header.=x-trace", "x-trace", true},
		{"HEADER.=X-Trace-Id", "x-trace-id", true},
		{"Header.=  x.dotted.hdr  ", "x.dotted.hdr", true},
		{"header.x-trace", "", false},
		{"header.=", "", false},
		{"header.=   ", "", false},
		{"body.=x-trace", "", false},
		{"", "", false},
	} {
		gotName, gotOK := ParseExactHeaderNoiseKey(c.in)
		if gotName != c.wantName || gotOK != c.wantOK {
			t.Errorf("ParseExactHeaderNoiseKey(%q) = (%q, %v), want (%q, %v)", c.in, gotName, gotOK, c.wantName, c.wantOK)
		}
	}

	_, hdrNoise, _ := SplitNoise(map[string][]string{
		ExactHeaderNoiseKey("x-trace"):      {"^[0-9a-f]{32}$"},
		ExactHeaderNoiseKey("x.dotted.hdr"): {"^v[0-9]+$"},
		"header.x-plain":                    {"^p-[0-9]+$"},
		"header.foo.bar":                    {"^b-[0-9]+$"},
	}, nil)

	if pats, ok := hdrNoise[ExactKey("x-trace")]; !ok || !slices.Equal(pats, []string{"^[0-9a-f]{32}$"}) {
		t.Fatalf("SplitNoise missing ExactKey(x-trace): got %v (full=%v)", pats, hdrNoise)
	}
	if _, bareExists := hdrNoise["x-trace"]; bareExists {
		t.Fatalf("SplitNoise must not emit bare substring key for exact header entry: %v", hdrNoise)
	}
	if pats, ok := hdrNoise[ExactKey("x.dotted.hdr")]; !ok || !slices.Equal(pats, []string{"^v[0-9]+$"}) {
		t.Fatalf("SplitNoise must preserve dotted exact header name: got %v (full=%v)", pats, hdrNoise)
	}
	if pats, ok := hdrNoise["x-plain"]; !ok || !slices.Equal(pats, []string{"^p-[0-9]+$"}) {
		t.Fatalf("SplitNoise must preserve plain header.<name> key: got %v (full=%v)", pats, hdrNoise)
	}
	if pats, ok := hdrNoise["bar"]; !ok || !slices.Equal(pats, []string{"^b-[0-9]+$"}) {
		t.Fatalf("SplitNoise must preserve plain header.foo.bar last-segment semantics: got %v (full=%v)", pats, hdrNoise)
	}
}

func TestExactHeaderNoiseKey_YAMLAndBSONRoundTrip(t *testing.T) {
	exactKey := ExactHeaderNoiseKey("x-trace")
	wantPats := []string{"^[0-9a-f]{32}$"}
	orig := models.TestCase{
		Name:  "tc-exact-header-noise",
		Noise: map[string][]string{exactKey: wantPats},
	}

	// YAML round-trip.
	yamlBytes, err := yaml.Marshal(&orig)
	if err != nil {
		t.Fatalf("yaml.Marshal failed: %v", err)
	}
	var fromYAML models.TestCase
	if err := yaml.Unmarshal(yamlBytes, &fromYAML); err != nil {
		t.Fatalf("yaml.Unmarshal failed: %v", err)
	}
	if !slices.Equal(fromYAML.Noise[exactKey], wantPats) {
		t.Fatalf("YAML round-trip lost exact noise entry: got %+v", fromYAML.Noise)
	}
	_, yamlHdrNoise, _ := SplitNoise(fromYAML.Noise, nil)
	if !slices.Equal(yamlHdrNoise[ExactKey("x-trace")], wantPats) {
		t.Fatalf("SplitNoise after YAML round-trip = %+v, want ExactKey(x-trace)", yamlHdrNoise)
	}

	// BSON round-trip (proves zero NUL bytes and full MongoDB/cloud compatibility).
	bsonBytes, err := bson.Marshal(&orig)
	if err != nil {
		t.Fatalf("bson.Marshal failed: %v", err)
	}
	var fromBSON models.TestCase
	if err := bson.Unmarshal(bsonBytes, &fromBSON); err != nil {
		t.Fatalf("bson.Unmarshal failed: %v", err)
	}
	if !slices.Equal(fromBSON.Noise[exactKey], wantPats) {
		t.Fatalf("BSON round-trip lost exact noise entry: got %+v", fromBSON.Noise)
	}
	_, bsonHdrNoise, _ := SplitNoise(fromBSON.Noise, nil)
	if !slices.Equal(bsonHdrNoise[ExactKey("x-trace")], wantPats) {
		t.Fatalf("SplitNoise after BSON round-trip = %+v, want ExactKey(x-trace)", bsonHdrNoise)
	}
}

func TestSplitNoise_RejectsEmptyTrailingDotAndNULHeaderKeys(t *testing.T) {
	_, hdrNoise, _ := SplitNoise(map[string][]string{
		"header.x.":             {},
		"header.":               {},
		"header.   ":            {},
		"header.\x00.x-trace":   {},
		"header.\x00x-trace":    {},
		"header.=\x00x-trace":   {},
		"header":                {"", "   ", "\x00.x-trace"},
		"header.x-valid-header": {"^ok$"},
	}, nil)

	if len(hdrNoise) != 1 {
		t.Fatalf("SplitNoise retained invalid header entries: got %+v, want only x-valid-header", hdrNoise)
	}
	if pats, ok := hdrNoise["x-valid-header"]; !ok || !slices.Equal(pats, []string{"^ok$"}) {
		t.Fatalf("SplitNoise dropped valid header entry: got %+v", hdrNoise)
	}
	for _, target := range []string{"Authorization", "X-Trace-Token", "X-Trace"} {
		if key, pats, ok := HeaderNoiseEntry(target, hdrNoise); ok {
			t.Fatalf("invalid header noise entries MUST NOT excuse %q, got key=%q pats=%v", target, key, pats)
		}
	}
	if name, ok := ParseExactHeaderNoiseKey("header.=\x00x-trace"); ok || name != "" {
		t.Fatalf("ParseExactHeaderNoiseKey accepted NUL key: (%q, %v)", name, ok)
	}
	if HeaderKeyCovers("Authorization", "") {
		t.Fatalf("HeaderKeyCovers MUST NOT match empty substring key")
	}

	// Verify warnings are logged for invalid header keys and omitted for valid ones.
	warnedInvalidHeaderKey.Clear()
	core, logs := observer.New(zapcore.WarnLevel)
	invalid := map[string][]string{
		"header.x.":             {"^secret-pattern-never-logged$"},
		"header.\x00.x-trace":   {"^another-pattern$"},
		"header":                {"", "\x00.x-trace"},
		"header.x-valid-header": {"^ok$"},
	}
	// Once for each key, not once for each test case that holds it.
	for range 100 {
		_, hdrNoise, _ = SplitNoise(invalid, zap.New(core))
	}
	if logs.Len() != 4 {
		t.Fatalf("100 SplitNoise calls over 4 invalid keys logged %d warnings, want 4", logs.Len())
	}
	if len(hdrNoise) != 1 {
		t.Fatalf("SplitNoise with logger retained invalid header entries: got %+v", hdrNoise)
	}
	warnedKeys := map[string]bool{}
	for _, entry := range logs.All() {
		if entry.Message != "ignoring invalid header noise key" {
			t.Fatalf("unexpected warn message %q (fields=%v)", entry.Message, entry.ContextMap())
		}
		if len(entry.Context) != 1 || entry.Context[0].Key != "key" {
			t.Fatalf("invalid header warning must log only the key field (never patterns/values), got fields=%v", entry.Context)
		}
		if k, ok := entry.ContextMap()["key"].(string); ok {
			warnedKeys[k] = true
		}
	}
	for _, want := range []string{"header.x.", "header.\x00.x-trace", "", "\x00.x-trace"} {
		if !warnedKeys[want] {
			t.Fatalf("missing warning log for invalid header noise key %q (warned=%v)", want, warnedKeys)
		}
	}

	validCore, validLogs := observer.New(zapcore.WarnLevel)
	_, _, _ = SplitNoise(map[string][]string{
		"header.x-valid-header":        {"^ok$"},
		ExactHeaderNoiseKey("x-trace"): {"^[0-9a-f]+$"},
		"header":                       {"x-request-id"},
	}, zap.New(validCore))
	if validLogs.Len() != 0 {
		t.Fatalf("valid header noise keys emitted unexpected warnings: %+v", validLogs.All())
	}
}
