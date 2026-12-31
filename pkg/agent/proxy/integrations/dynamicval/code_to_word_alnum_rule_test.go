package dynamicval

import "testing"

// TestCodeToSingleCaseWord_AlnumOnlyRule verifies the simplified bidirectional
// code-against-plain-word rule:
//   - Refuse (VerdictDifferent) in both directions ONLY when the code is a
//     single contiguous run of ASCII letters and digits with no separator
//     (no '-', '_', '.', ':', '/', '+', '=', or space), is not a 12-hex or
//     64-hex container ID (upper or lower case), and satisfies the existing
//     case/length mismatch conditions against a single-case ASCII word --
//     regardless of former host/OTel/header/owner field names.
//   - Do NOT refuse (keep non-refusal behavior) when the code contains any
//     separator or is a 12-hex or 64-hex container ID, regardless of field name.
func TestCodeToSingleCaseWord_AlnumOnlyRule(t *testing.T) {
	opts := Options{}

	t.Run("Refuse_SingleRunAlnumCode_RegardlessOfFormerHostOrOwnerFields", func(t *testing.T) {
		rows := []struct {
			name  string
			field string
			code  string
			word  string
		}{
			// Former owner/peer/OTel/X-*/_host/_id exemptions must all be removed.
			{"owner_short_alnum", "owner", "1KI6", "alice"},
			{"body_owner_upper_alnum", "body.owner", "X9K2M4P7Q1", "acme"},
			{"peer_mixed_alnum", "peer", "Ab3Cd5Ef7G", "mallory"},
			{"otel_k8s_pod_name_alnum", "k8s.pod.name", "1KI6", "localhost"},
			{"header_x_pod_name_8hex", "X-Pod-Name", "A1B2C3D4", "localhost"},
			{"field_redis_host_alnum", "redis_host", "ZX9Q2M", "localhost"},
			{"field_server_id_alnum", "server_id", "K7M2P9", "primary"},
			{"field_container_id_non12hex", "container.id", "9F8E7D6C5B", "macbook"},
			// Standard business fields must continue refusing single-run alnum codes.
			{"status_short_alnum", "status", "1KI6", "shipped"},
			{"code_upper_alnum", "code", "A9X2M7Q4", "active"},
			{"unnamed_mixed_alnum", "", "Ab3Cd5Ef7", "ready"},
			// Length-difference > 2 with same-case letters + digits.
			{"same_case_len_diff_gt2", "owner", "a1b2c3d4e5f6g", "alice"},
		}
		for _, tc := range rows {
			t.Run(tc.name, func(t *testing.T) {
				if v, _, r := MatchFieldValueVerdict(tc.field, tc.code, tc.word, opts); v != VerdictDifferent {
					t.Errorf("forward (%s %q -> %q): got %v (%q), want VerdictDifferent", tc.field, tc.code, tc.word, v, r)
				}
				if v, _, r := MatchFieldValueVerdict(tc.field, tc.word, tc.code, opts); v != VerdictDifferent {
					t.Errorf("reverse (%s %q -> %q): got %v (%q), want VerdictDifferent", tc.field, tc.word, tc.code, v, r)
				}
			})
		}
	})

	t.Run("NotRefused_WithSeparatorOrContainerHexID", func(t *testing.T) {
		rows := []struct {
			name  string
			field string
			code  string
			word  string
		}{
			// Explicitly required non-refusal rows with separators.
			{"usr_dash_digits_to_alice", "status", "USR-4821", "alice"},
			{"digits_rpl_dash_to_shipped", "status", "123-rpl-01", "shipped"},
			{"web_dash_ordinal", "", "web-01", "localhost"},
			{"web_rpl_alnum_tail", "", "web-rpl-ab12cd", "localhost"},
			{"double_dash_pod", "", "team--app-bcdfg", "localhost"},
			{"thread_pool_exec", "label", "http-nio-8080-exec-12", "main"},
			{"tier_dash_num", "plan", "tier-1", "enterprise"},
			{"promo_dash_code", "coupon_code", "PROMO-9X2K", "none"},
			{"underscore_sep", "label", "acct_4821", "alice"},
			{"slash_sep", "label", "svc/v1", "api"},
			{"colon_sep", "label", "node:01", "localhost"},
			{"dot_sep", "label", "node.01", "localhost"},
			{"space_sep", "label", "id 01", "alice"},
			{"plus_eq_non_alnum", "label", "a+b=c", "token"},
			// 12-hex and 64-hex container IDs (both upper and lower case, any field).
			{"upper_12hex_container_id", "status", "9F8E7D6C5B4A", "shipped"},
			{"lower_12hex_container_id", "status", "9f8e7d6c5b4a", "macbook"},
			{"upper_64hex_container_id", "status", "9F8E7D6C5B4A32109F8E7D6C5B4A32109F8E7D6C5B4A32109F8E7D6C5B4A3210", "macbook"},
			{"lower_64hex_container_id", "status", "9f8e7d6c5b4a32109f8e7d6c5b4a32109f8e7d6c5b4a32109f8e7d6c5b4a3210", "macbook"},
		}
		for _, tc := range rows {
			t.Run(tc.name, func(t *testing.T) {
				if v, _, r := MatchFieldValueVerdict(tc.field, tc.code, tc.word, opts); v == VerdictDifferent {
					t.Errorf("forward (%s %q -> %q): got %v (%q), want non-refusal", tc.field, tc.code, tc.word, v, r)
				}
				if v, _, r := MatchFieldValueVerdict(tc.field, tc.word, tc.code, opts); v == VerdictDifferent {
					t.Errorf("reverse (%s %q -> %q): got %v (%q), want non-refusal", tc.field, tc.word, tc.code, v, r)
				}
			})
		}
	})

	t.Run("NotRefused_SameCaseAndCloseLength", func(t *testing.T) {
		// Earlier condition still holds: code uses the word's letter case AND
		// |len(code)-len(word)| <= 2 -> must NOT be refused.
		rows := []struct {
			name string
			code string
			word string
		}{
			{"lower_alnum_close_len", "abc12", "hello"},
			{"upper_alnum_close_len", "ABC12", "HELLO"},
		}
		for _, tc := range rows {
			t.Run(tc.name, func(t *testing.T) {
				if v, _, r := MatchFieldValueVerdict("label", tc.code, tc.word, opts); v == VerdictDifferent {
					t.Errorf("forward (%q -> %q): got %v (%q), want non-refusal", tc.code, tc.word, v, r)
				}
				if v, _, r := MatchFieldValueVerdict("label", tc.word, tc.code, opts); v == VerdictDifferent {
					t.Errorf("reverse (%q -> %q): got %v (%q), want non-refusal", tc.word, tc.code, v, r)
				}
			})
		}
	})
}
