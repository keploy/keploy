package models

import (
	"encoding/json"
	"testing"
)

// TestSessionCallRule_ExactPathJSONBehavior exercises exact-path sessionCall
// rules through JSON unmarshaling (matching config/YAML handoff) without
// naming the Path struct field directly: exact path matches and is named,
// while subpaths and differing case fail closed.
func TestSessionCallRule_ExactPathJSONBehavior(t *testing.T) {
	t.Cleanup(func() { SetSessionCalls(nil) })

	var rules []SessionCallRule
	raw := `[{"host":"localhost:8200","method":"GET","path":"/v1/secret/metadata/tokens"}]`
	if err := json.Unmarshal([]byte(raw), &rules); err != nil {
		t.Fatalf("unmarshal sessionCalls: %v", err)
	}
	SetSessionCalls(rules)

	for _, tc := range []struct {
		method, host, path string
		covered, named     bool
	}{
		{"GET", "localhost:8200", "/v1/secret/metadata/tokens", true, true},
		{"GET", "localhost:8200", "/v1/secret/metadata/tokens/sub", false, false},
		{"GET", "localhost:8200", "/v1/secret/metadata/tokens/", false, false},
		{"GET", "localhost:8200", "/V1/SECRET/METADATA/TOKENS", false, false},
		{"POST", "localhost:8200", "/v1/secret/metadata/tokens", false, false},
	} {
		covered, named := SessionCallDeclared(tc.method, tc.host, tc.path)
		if covered != tc.covered || named != tc.named {
			t.Errorf("%s %s%s: covered=%v named=%v; want %v, %v", tc.method, tc.host, tc.path, covered, named, tc.covered, tc.named)
		}
	}
}
