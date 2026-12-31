package matcher

import (
	"testing"
)

// TestChangedDecodedJSONFieldPaths_MaskedArrayElementFollowedByEqualClearValue
// guards against reporting drift when an earlier array element is masked and
// the trailing element is unchanged (including clear string, null, and empty
// string).
func TestChangedDecodedJSONFieldPaths_MaskedArrayElementFollowedByEqualClearValue(t *testing.T) {
	const maskedVal = "keploy_masked_email_value"
	isMasked := func(v string) bool { return v == maskedVal }

	cases := []struct {
		name     string
		tailVal  any
		tailLive any
	}{
		{name: "clear_string_tail", tailVal: "gold", tailLive: "gold"},
		{name: "null_tail", tailVal: nil, tailLive: nil},
		{name: "empty_string_tail", tailVal: "", tailLive: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exp := map[string]any{
				"attributes": []any{
					map[string]any{"k": "email", "v": maskedVal},
					map[string]any{"k": "plan", "v": tc.tailVal},
				},
			}
			act := map[string]any{
				"attributes": []any{
					map[string]any{"k": "email", "v": "alice@example.com"},
					map[string]any{"k": "plan", "v": tc.tailLive},
				},
			}
			drift := ChangedDecodedJSONFieldPaths(exp, act, nil, nil, false, isMasked)
			if len(drift) != 0 {
				t.Fatalf("masked non-last array element with equal tail %q must produce 0 drift; got %v", tc.name, drift)
			}
		})
	}
}
