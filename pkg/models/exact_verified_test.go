package models

import (
	"encoding/json"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestExactVerified_YAMLAndJSONRoundTripAndKnownKeys(t *testing.T) {
	entries := []MockEntry{
		{Name: "mock-1", Kind: "Http", ReqTimestampMock: "2026-12-25T10:00:00.010Z"},
		{Name: "mock-2", Kind: "Http", ReqTimestampMock: "2026-12-25T10:00:00.020Z"},
	}
	digest := ExactVerifiedDigest(entries)
	if digest == "" {
		t.Fatal("ExactVerifiedDigest returned empty for non-empty entries")
	}
	if !MappingKeys("test")["exact_verified"] {
		t.Fatal("MappingKeys(test) missing exact_verified")
	}
	if !MappingJSONKeys("test")["exact_verified"] {
		t.Fatal("MappingJSONKeys(test) missing exact_verified")
	}

	orig := MappedTestCase{
		ID:            "test-1",
		Mocks:         entries,
		ExactVerified: digest,
	}

	yData, err := yaml.Marshal(orig)
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	var fromYAML MappedTestCase
	if err := yaml.Unmarshal(yData, &fromYAML); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	if fromYAML.ExactVerified != digest {
		t.Fatalf("YAML round-trip ExactVerified = %q, want %q\n%s", fromYAML.ExactVerified, digest, string(yData))
	}

	jData, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var fromJSON MappedTestCase
	if err := json.Unmarshal(jData, &fromJSON); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if fromJSON.ExactVerified != digest {
		t.Fatalf("JSON round-trip ExactVerified = %q, want %q\n%s", fromJSON.ExactVerified, digest, string(jData))
	}

	// Empty ExactVerified must be omitted on marshal.
	unmarked := MappedTestCase{ID: "test-2", Mocks: entries}
	yUnmarked, err := yaml.Marshal(unmarked)
	if err != nil {
		t.Fatalf("yaml.Marshal unmarked: %v", err)
	}
	if string(yUnmarked) != "" && containsString(string(yUnmarked), "exact_verified") {
		t.Fatalf("unmarked YAML unexpectedly contained exact_verified:\n%s", string(yUnmarked))
	}
	jUnmarked, err := json.Marshal(unmarked)
	if err != nil {
		t.Fatalf("json.Marshal unmarked: %v", err)
	}
	if containsString(string(jUnmarked), "exact_verified") {
		t.Fatalf("unmarked JSON unexpectedly contained exact_verified:\n%s", string(jUnmarked))
	}
}

func TestExactVerifiedDigest_BindsOrderKindNameAndTimestamp(t *testing.T) {
	if got := ExactVerifiedDigest(nil); got != "" {
		t.Fatalf("ExactVerifiedDigest(nil) = %q, want empty", got)
	}
	base := []MockEntry{
		{Name: "mock-1", Kind: "Http", ReqTimestampMock: "2026-12-25T10:00:00.010Z"},
		{Name: "mock-2", Kind: "Http", ReqTimestampMock: "2026-12-25T10:00:00.020Z"},
	}
	dBase := ExactVerifiedDigest(base)

	// Timezone-equivalent RFC3339Nano produces the identical digest.
	tzEquiv := []MockEntry{
		{Name: "mock-1", Kind: "Http", ReqTimestampMock: "2026-12-25T15:30:00.010+05:30"},
		{Name: "mock-2", Kind: "Http", ReqTimestampMock: "2026-12-25T15:30:00.020+05:30"},
	}
	if got := ExactVerifiedDigest(tzEquiv); got != dBase {
		t.Fatalf("timezone-equivalent digest = %q, want %q", got, dBase)
	}

	// Order, name, kind, timestamp, or length change must alter the digest.
	variants := map[string][]MockEntry{
		"reordered": {base[1], base[0]},
		"renamed":   {{Name: "mock-9", Kind: "Http", ReqTimestampMock: base[0].ReqTimestampMock}, base[1]},
		"rekinded":  {{Name: "mock-1", Kind: "MySQL", ReqTimestampMock: base[0].ReqTimestampMock}, base[1]},
		"retimed":   {{Name: "mock-1", Kind: "Http", ReqTimestampMock: "2026-12-25T10:00:00.099Z"}, base[1]},
		"truncated": {base[0]},
	}
	for label, v := range variants {
		if got := ExactVerifiedDigest(v); got == dBase {
			t.Fatalf("variant %s collided with base digest %q", label, dBase)
		}
	}
}

func containsString(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
