package dynamicval

import (
	"strings"
	"testing"
)

// TestPinOne_DualStructuredID is the table test covering all B4
// dual-ID mirror values and the invariant that ExtractSingleEmbeddedStructuredID
// rejects any text containing 2+ structured IDs while IsWrappedOrBareStructuredID,
// IsAppMintedOrRuntimeBucketValue, and StripStructuredIDsClassified keep their
// existing behavior on dual-ID strings.
func TestPinOne_DualStructuredID(t *testing.T) {
	uA := "550e8400-e29b-41d4-a716-446655440000"
	uB := "6ba7b810-9dad-41d1-80b4-00c04fd430c8"

	t.Run("ExtractSingleEmbeddedStructuredID", func(t *testing.T) {
		rows := []struct {
			name   string
			val    string
			wantOK bool
			wantID string
		}{
			{"two_ids_dash", uA + "-" + uB, false, ""},
			{"two_ids_underscore", uA + "_" + uB, false, ""},
			{"mirror_B4_prefix_id_mid_id", "own-" + uA + "-x-" + uB, false, ""},
			{"mirror_B4_id_mid_id_suffix", uA + "-x-" + uB + "-end", false, ""},
			{"three_part_ord_id_mid_id", "ord-" + uA + "-mid-" + uB, false, ""},
			{"slash_after_interior_id", "ord-" + uA + "-mid/" + uB, false, ""},
			{"two_slash_separated_ids", "/" + uA + "/" + uB, false, ""},
			{"single_prefixed_id_allowed", "own-" + uA, true, uA},
			{"single_path_embedded_id_allowed", "/orders/" + uA + "/items", true, uA},
		}
		for _, tc := range rows {
			t.Run(tc.name, func(t *testing.T) {
				_, id, _, ok := ExtractSingleEmbeddedStructuredID(tc.val)
				if ok != tc.wantOK || id != tc.wantID {
					t.Fatalf("ExtractSingleEmbeddedStructuredID(%q) = (id=%q, ok=%v), want (id=%q, ok=%v)",
						tc.val, id, ok, tc.wantID, tc.wantOK)
				}
			})
		}
	})

	t.Run("IsWrappedOrBareAndStripKeepExistingBehavior", func(t *testing.T) {
		rows := []struct {
			name string
			val  string
		}{
			{"dash_joined_dual_uuid", uA + "-" + uB},
			{"underscore_joined_dual_uuid", uA + "_" + uB},
		}
		for _, tc := range rows {
			t.Run(tc.name, func(t *testing.T) {
				if !IsWrappedOrBareStructuredID(tc.val) {
					t.Fatalf("IsWrappedOrBareStructuredID(%q) = false, want true", tc.val)
				}
				if !IsAppMintedOrRuntimeBucketValue("key", tc.val) {
					t.Fatalf("IsAppMintedOrRuntimeBucketValue(\"key\", %q) = false, want true", tc.val)
				}
				stripped, _, hadNonPod := StripStructuredIDsClassified(tc.val)
				if !hadNonPod {
					t.Fatalf("StripStructuredIDsClassified(%q): hadNonPod=false, want true", tc.val)
				}
				if strings.Contains(stripped, uA) || strings.Contains(stripped, uB) {
					t.Fatalf("StripStructuredIDsClassified(%q): stripped=%q still contains raw UUID", tc.val, stripped)
				}
			})
		}
	})
}
