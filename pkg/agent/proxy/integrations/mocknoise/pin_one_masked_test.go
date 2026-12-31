package mocknoise

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

// TestPinOne_MaskedBareKindAndNestedArrays is the table test covering
// every B5 (bare-kind compound leaf masking without a word denylist) and B6/B2
// (lists-in-lists same index depth & same names) value from the review.
func TestPinOne_MaskedBareKindAndNestedArrays(t *testing.T) {
	t.Run("B5_bare_kind_compound_leaves_value_form_or_trailing_kind_redacted", func(t *testing.T) {
		rows := []struct {
			name     string
			meta     string
			path     string
			val      string
			wantMask bool
		}{
			// clear metadata leaves must stay UNMASKED.
			{"mirror_card_last4", "card: mysql", "body.card_last4", "4242", false},
			{"mirror_card_customer", "card: mysql", "body.card_customer", "cust-24567", false},
			{"mirror_email_subject", "email: mysql", "body.email_subject", "Welcome", false},
			{"mirror_email_subject_redacted", "email: mysql", "body.email_subject", "REDACTED", false},
			{"mirror_email_subject_empty", "email: mysql", "body.email_subject", "", false},
			{"mirror_email_opt_in", "email: mysql", "body.email_opt_in", "true", false},
			{"mirror_phone_country", "phone: mysql", "body.phone_country", "US", false},
			{"mirror_ip_version", "ip: mysql", "body.ip_version", "4", false},
			{"clear_card_id", "card: mysql", "body.card_id", "card-100", false},
			{"clear_email_template_id", "email: mysql", "body.email_template_id", "tpl-1", false},
			{"clear_email_verified", "email: mysql", "body.email_verified", "true", false},
			{"clear_phone_status", "phone: mysql", "body.phone_status", "active", false},
			{"clear_card_brand", "card: mysql", "body.card_brand", "visa", false},
			{"clear_card_token", "card: mysql", "body.card_token", "tok-1", false},

			// prefixed PII leaves whose last word is the kind must be MASKED
			// on empty or redaction markers.
			{"mirror_verified_email_redacted", "email: mysql", "body.verified_email", "REDACTED", true},
			{"mirror_verified_email_empty", "email: mysql", "body.verified_email", "", true},
			{"mirror_provider_email_redacted", "email: mysql", "body.provider_email", "REDACTED", true},
			{"mirror_provider_email_empty", "email: mysql", "body.provider_email", "", true},
			{"mirror_network_ip_redacted", "ip: mysql", "body.network_ip", "REDACTED", true},
			{"mirror_network_ip_empty", "ip: mysql", "body.network_ip", "", true},
			{"mirror_ref_phone_empty", "phone: mysql", "body.ref_phone", "", true},
			{"home_phone_empty", "phone: mysql", "body.home_phone", "", true},
			{"user_email_redacted", "email: mysql", "body.user_email", "REDACTED", true},
			{"user_email_empty", "email: mysql", "body.user_email", "", true},

			// Value carries the kind's structural form -> MASKED.
			{"work_phone_10_digits", "phone: mysql", "body.work_phone", "9876543210", true},
			{"billing_card_16_digits", "card: mysql", "body.billing_card", "4111111111111111", true},
			{"user_ssn_9_digits", "ssn: mysql", "body.user_ssn", "123456789", true},
			{"user_email_at_form", "email: mysql", "body.user_email", "alice@example.com", true},
			{"client_ip_ipv4_form", "ip: mysql", "body.client_ip", "192.0.2.15", true},
		}
		for _, tc := range rows {
			t.Run(tc.name, func(t *testing.T) {
				m := &models.Mock{
					Kind: models.MySQL,
					Spec: models.MockSpec{Metadata: map[string]string{PIIFieldsMetadataKey: tc.meta}},
				}
				rpm := NewRequestPlaceMatcher(m)
				if got := rpm.IsPlaceMasked(tc.path, tc.val); got != tc.wantMask {
					t.Fatalf("meta=%q path=%q val=%q: got %v, want %v", tc.meta, tc.path, tc.val, got, tc.wantMask)
				}
			})
		}
	})

	t.Run("B6_B2_lists_in_lists_same_index_depth_and_same_names", func(t *testing.T) {
		rows := []struct {
			name     string
			meta     string
			path     string
			wantMask bool
		}{
			// Mirror B6: segment/depth boundary cases.
			{"mirror_2d_root_rejects_named_orders_2d", "email: [][]", "orders[0][1]", false},
			{"mirror_2d_root_rejects_3d_root", "email: [][]", "body[0][1][2]", false},
			{"mirror_2d_root_email_rejects_3d_root_email", "email: [][].email", "body[0][1][2].email", false},
			{"2d_root_email_rejects_named_items_2d", "email: [][].email", "items.0.1.email", false},

			// Same depth and same names match; mismatched names or depth do not.
			{"2d_root_matches_body_0_1", "email: [][]", "body[0][1]", true},
			{"2d_root_rejects_1d_body_0", "email: [][]", "body[0]", false},
			{"2d_root_email_matches_body_0_1_email", "email: [][].email", "body[0][1].email", true},
			{"2d_named_items_email_matches_items_0_1_email", "email: items[][].email", "items.0.1.email", true},
			{"2d_named_items_email_rejects_other_0_1_email", "email: items[][].email", "other.0.1.email", false},
			{"2d_named_items_email_rejects_3d_items", "email: items[][].email", "items.0.1.2.email", false},

			// Concrete 2D and nested array positional isolation (incl. mirror B2 adjacency).
			{"concrete_body_0_1_self", "email: body[0][1]", "body[0][1]", true},
			{"concrete_body_0_1_vs_1_1_isolated", "email: body[0][1]", "body[1][1]", false},
			{"concrete_bracket_0_1_self", "email: [0][1]", "[0][1]", true},
			{"concrete_bracket_0_1_vs_1_1_isolated", "email: [0][1]", "[1][1]", false},
			{"concrete_body_0_1_email_self", "email: body[0][1].email", "body[0][1].email", true},
			{"concrete_body_0_1_email_vs_1_1_isolated", "email: body[0][1].email", "body[1][1].email", false},
			{"mirror_B2_adj_body_0_items_1_email_self", "email: body[0].items[1].email", "body[0].items[1].email", true},
			{"mirror_B2_adj_body_0_items_1_vs_1_items_1_isolated", "email: body[0].items[1].email", "body[1].items[1].email", false},
			{"1d_root_array_email_still_matches", "email: [].email", "body[0].email", true},
		}
		for _, tc := range rows {
			t.Run(tc.name, func(t *testing.T) {
				m := &models.Mock{
					Kind: models.HTTP,
					Spec: models.MockSpec{Metadata: map[string]string{PIIFieldsMetadataKey: tc.meta}},
				}
				rpm := NewRequestPlaceMatcher(m)
				if got := rpm.IsPlaceMasked(tc.path, "clear@example.com"); got != tc.wantMask {
					t.Fatalf("meta=%q path=%q: got %v, want %v", tc.meta, tc.path, got, tc.wantMask)
				}
			})
		}
	})
}
