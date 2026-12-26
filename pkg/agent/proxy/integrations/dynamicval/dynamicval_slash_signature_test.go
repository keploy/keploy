package dynamicval

import (
	"encoding/base64"
	"testing"
)

func TestBase64SlashSignaturesAndGuards(t *testing.T) {
	sig1 := "Y5Zz5JAto8/KOPJvPln+T3HNYMJbX8Ja9R5v9Kvl+jg="
	sig2 := "odLrA7gyDbN1Rf8jy7kR0qqtMSUL/miRdYQO7bFm/N0="
	ksuidPrefixSig := "1aB2cD3eF4gH5jK6mN7pQ8rS9tU/vW0xY1zA2bC3dE0="
	leadingDoubleSlashSig := "/aB3//cD9+eF2gH7jK4mN8pQ1rS5tU0vW6xY3zA9bC0="

	t.Run("sign_and_mac_field_names_are_app_minted", func(t *testing.T) {
		for _, field := range []string{"query.sign", "query.mac", "query.Signature"} {
			v, k, reason := MatchFieldValueVerdict(field, sig1, sig2, Options{})
			if v != VerdictAppMinted || k != KindBase64Token {
				t.Fatalf("field=%q: got verdict=%v kind=%v reason=%q; want VerdictAppMinted/KindBase64Token", field, v, k, reason)
			}
		}
	})

	t.Run("compound_sign_or_mac_names_not_widened", func(t *testing.T) {
		for _, field := range []string{"call_sign", "client_mac"} {
			if IsOpaqueTokenFieldName(field) {
				t.Fatalf("IsOpaqueTokenFieldName(%q) must stay false", field)
			}
		}
	})

	t.Run("ksuid_like_prefix_chunk_in_base64_signature_not_rejected", func(t *testing.T) {
		v, k, reason := MatchFieldValueVerdict("query.sign", ksuidPrefixSig, leadingDoubleSlashSig, Options{})
		if v != VerdictAppMinted || k != KindBase64Token {
			t.Fatalf("got verdict=%v kind=%v reason=%q; want VerdictAppMinted/KindBase64Token", v, k, reason)
		}
	})

	t.Run("IsBase64BinaryTokenPair_field_independent_and_guarded", func(t *testing.T) {
		if !IsBase64BinaryTokenPair(sig1, sig2, Options{FieldName: "query.s"}) {
			t.Fatalf("expected true for arbitrary query param 'query.s'")
		}
		if !IsBase64BinaryTokenPair(sig1, sig2, Options{FieldName: "query.s", IndexIncomplete: true}) {
			t.Fatalf("expected true under IndexIncomplete so callers do not split on '/'")
		}
		if IsBase64BinaryTokenPair(sig1, sig2, Options{FieldName: "query.digest"}) {
			t.Fatalf("denied digest field must fail closed")
		}
		if IsBase64BinaryTokenPair(sig1, sig2, Options{FieldName: "query.s", MockReplay: true}) {
			t.Fatalf("MockReplay must fail closed")
		}
		if IsBase64BinaryTokenPair(sig1, sig2, Options{
			FieldName:    "query.s",
			IsKnownValue: func(s string) bool { return s == sig2 },
		}) {
			t.Fatalf("known value must fail closed")
		}
		if IsBase64BinaryTokenPair("/v1/orders/10001", "/v1/orders/10002", Options{FieldName: "query.path"}) {
			t.Fatalf("plain slash path must not match IsBase64BinaryTokenPair")
		}
		b64JSON1 := base64.StdEncoding.EncodeToString([]byte(`{"role":"admin","q":"???"}`))
		b64JSON2 := base64.StdEncoding.EncodeToString([]byte(`{"role":"viewer","q":"???"}`))
		if IsBase64BinaryTokenPair(b64JSON1, b64JSON2, Options{FieldName: "query.tok"}) {
			t.Fatalf("Base64-JSON must not match IsBase64BinaryTokenPair")
		}
		if !IsBase64JSONOrTextPair(b64JSON1, b64JSON2) {
			t.Fatalf("Base64-JSON must match IsBase64JSONOrTextPair")
		}
		b64Text1 := base64.StdEncoding.EncodeToString([]byte("role:admin?x=1&y=???"))
		b64Text2 := base64.StdEncoding.EncodeToString([]byte("role:viewer?x=1&y=???"))
		if IsBase64BinaryTokenPair(b64Text1, b64Text2, Options{FieldName: "query.tok"}) {
			t.Fatalf("Base64 readable ASCII must not match IsBase64BinaryTokenPair")
		}
		if !IsBase64JSONOrTextPair(b64Text1, b64Text2) {
			t.Fatalf("Base64 readable ASCII must match IsBase64JSONOrTextPair")
		}
		if IsBase64JSONOrTextPair(sig1, sig2) {
			t.Fatalf("binary Base64 signature must not match IsBase64JSONOrTextPair")
		}
	})

	t.Run("plain_paths_and_word_expressions_never_match_base64_shape", func(t *testing.T) {
		badPairs := [][2]string{
			{"/v1/TenantA/orders12", "/v2/TenantB/orders34"},
			{"v1/TenantA/item12345", "v2/TenantB/item67890"},
			{"alice+sales/orders/a", "bob+billing/orders/b"},
			{"v1/users/alice/profile==", "v2/users/bobbb/setting=="},
			{"customer+order+pending", "refund+blocked+by+risk"},
			{"customer_order_pending==", "refund_blocked_by_risk=="},
			{"Users/AliceSmith/Orders123", "Users/BobJones/Billing456"},
			{"alice+Bob+Carol/item", "david+Eve+Frank/cart"},
			{"UserA+UserB/orders/1", "TeamX+TeamY/quotes/2"},
			{"order+Alice+Bob+1234", "quote+Carol+Dan+5678"},
			{"users/alice/K9mN2pQ7rS4tU8vW1xY3", "users/bobby/A3bC6dE9fG2hJ5kM8nP1"},
			{"users/bobby/M7nP4qR9sT2uV6wX1yZ3", "users/bobby/A3bC6dE9fG2hJ5kM8nP1"},
			{"/v1/admin/K9mN2pQ7rS4tU8vW1xY3AB", "/v1/guest/A3bC6dE9fG2hJ5kM8nP1CD"},
			{"billing/invoices/K9mN2pQ7rS4tU8vW1xY", "shipping/receipts/A3bC6dE9fG2hJ5kM8n"},
			{"users/alice/Y5Zz5JAto8/KOPJvPln+jg=", "users/bobby/odLrA7gyDb/miRdYQ/N0="},
		}
		for _, p := range badPairs {
			if IsBase64BinaryTokenShape(p[0], p[1]) {
				t.Fatalf("IsBase64BinaryTokenShape(%q, %q) must be false", p[0], p[1])
			}
			if IsBase64BinaryTokenPair(p[0], p[1], Options{FieldName: "query.path"}) {
				t.Fatalf("IsBase64BinaryTokenPair(%q, %q) must be false", p[0], p[1])
			}
		}
	})

	t.Run("multi_delimiter_20B_hmac_sha1_and_16B_mac_signatures_match", func(t *testing.T) {
		pairs := [][2]string{
			{"QTDqKZCE/VC8P+9d3/ngzCHDfJI=", "1YZZ/COBS/8U5n+XWWqfdHAxwss="},
			{"42wTholc+2x/QqYjwenXrg==", "S5JRbhj+DSH+3D/d8/1GiA=="},
		}
		for _, p := range pairs {
			if !IsBase64BinaryTokenShape(p[0], p[1]) {
				t.Fatalf("IsBase64BinaryTokenShape(%q, %q) must be true", p[0], p[1])
			}
			if !IsBase64BinaryTokenPair(p[0], p[1], Options{FieldName: "query.s"}) {
				t.Fatalf("IsBase64BinaryTokenPair(%q, %q) must be true", p[0], p[1])
			}
		}
	})

	t.Run("slash_wrapped_md5_and_objectid_stay_structured_or_digest", func(t *testing.T) {
		for _, s := range []string{
			"prefA/507f1f77bcf86cd799439011=",
			"prefAB/507f1f77bcf86cd799439010=",
			"etagAB/e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b854=",
		} {
			if !isAnyStructuredOrDigest(s) {
				t.Fatalf("isAnyStructuredOrDigest(%q) must stay true", s)
			}
		}
		for _, p := range [][2]string{
			{"etagAB/d41d8cd98f00b204e9800998ecf8427c=", "etagCD/098f6bcd4621d373cade4e832627b4f4="},
			{"prefAB/507f1f77bcf86cd799439010=", "prefCD/65f1f77bcf86cd7994390220="},
			{"etagAB/e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b854=", "etagCD/2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824="},
		} {
			if IsBase64BinaryTokenShape(p[0], p[1]) {
				t.Fatalf("IsBase64BinaryTokenShape(%q, %q) must be false for slash-wrapped MD5/ObjectID/SHA256", p[0], p[1])
			}
		}
	})

	t.Run("short_numeric_allcaps_camel_and_padded_word_paths_rejected", func(t *testing.T) {
		pairs := [][2]string{
			{"v1/K9mN2pQ7rS4tU8vW1xY4", "v2/A3bC6dE9fG2hJ5kM8nP0"},
			{"v1/Y5Zz5JAto8+KOPJvPln+jg00=", "v2/odLrA7gyDb+miRdYQ+N00000="},
			{"us/K9mN2pQ7rS4tU8vW1xY4", "eu/A3bC6dE9fG2hJ5kM8nP0"},
			{"u1/K9mN2pQ7rS4tU8vW1xY4", "u2/A3bC6dE9fG2hJ5kM8nP0"},
			{"1001/K9mN2pQ7rS4tU8vW1xY", "1002/A3bC6dE9fG2hJ5kM8nP"},
			{"ALICE/K9mN2pQ7rS4tU8vW1x", "BOBBY/A3bC6dE9fG2hJ5kM8n"},
			{"ACMECORP/M7nP4qR9sT2uV6wX1yZ", "ACMECORP/A3bC6dE9fG2hJ5kM8nP"},
			{"user1/Y5Zz5JAto8+KOPJvPln+g=", "user2/odLrA7gyDb+miRdYQ+N00="},
			{"TenantA/Y5Zz5JAto8+KOPJvPln+jg==", "TenantB/odLrA7gyDb+miRdYQ+N00g=="},
			{"AliceSmith/Y5Zz5JAto8+KOPJvPlng=", "BobJones/odLrA7gyDb+miRdYQ+N000="},
			{"US+Alice+Bob+Carol+Order120=", "EU+David+Eve+Frank+Quote454="},
			{"US/CA/TX/Order1/Item2/Abc40=", "EU/FR/DE/Quote2/Cart3/Xyz84="},
			{"ALICE/NHvS+Fy9lJ0XVQC8aACTs=", "bobby/v9VOwgbI+Un9ocGCe5syc="},
			{"ACME/LvavZ+KkAxipf2FGWRs3J8rweY=", "TenantB/pVXnXQKTZKdLf+GLNDLwnwQ="},
			{"1001/zYFCo+q9p8gCI71tN2lZZ8nUC8=", "alice/oHkDy+36LXMVprtFG5YvxSUdA="},
			{"u1/pZ0UKjpc6iTarMle4saS+IcA=", "alice/rRB5ZRbNADCHP2Wjuw+y0="},
			{"US/K9mN2pQ7rS4tU8vW1xY4", "eu/M7nP4qR9sT2uV6wX1yZ4"},
			{"Bob/K9mN2pQ7rS4tU8vW1xY4", "MAX/M7nP4qR9sT2uV6wX1yZ4"},
			{"/alice/APuvIsKuHjtvE+9DQY2M=", "bobby/rXdYqJ0qQ8Nvl+s2IjyxM="},
			{"Y5Zz5JAto8+KOPJvPln+j/users=", "odLrA7gyDb+miRdYQ+N00/items="},
			{"Y5Zz5JAto8+KOPJvPl/billing==", "odLrA7gyDb+miRdYQ+/staging=="},
			{"org10000/nimXczccvv4x5+FD24=", "org20000/w3dgXHS48td+ScDg7E="},
			{"users/alice/pF1Qc+jlKeznCwAvEPA=", "v9VOwgbI+Un9ocGCe5syc123454="},
			{"users/alice/pF1Qc+jlKeznCwAvEPA=", "QTDqKZCE/KYUDZ+9VaQYTswx3P9hG1A="},
			{"users/alice/bob/v9VOwgbI+Un9ocGCe5syc=", "users/alice/rXdYqJ0qQ8Nvl+s2IjyxM="},
			{"users/alice/TenantB/pF1Qc+jlKeznCwAvEPA=", "users/alice/v9VOwgbI+Un9ocGCe5syc123454="},
			{"users/alice/org10000/nimXczccvv4x5+FD24=", "users/alice/v9VOwgbI+Un9ocGCe5syc123454="},
			{"users/alice/1001/zYFCo+q9p8gCI71tN2lZZ8nUC8=", "users/alice/v9VOwgbI+Un9ocGCe5syc123454="},
			{"users/alice/v1/Y5Zz5JAto8+KOPJvPln+jg00=", "users/alice/v9VOwgbI+Un9ocGCe5syc123454="},
			{"users/bobby/eyJ1c2VyIjoiYWxpY2UiLCJyb2xlIjoiYWRtaW4ifQ==", "users/bobby/eyJyb2xlIjoiZ3Vlc3QiLCJ1c2VyIjoiYm9iIn0="},
			{"bob/YWxpY2U6U3VwZXJTZWNyZXQ5OQ==", "bob/YWRtaW46T3RoZXJQYXNzMTIzNA=="},
			{"bobby/eyJyb2xlIjoiYWRtaW4iLCJxIjoiPz8/IiwiayI6IjAxMjM0NTY3ODlhYmNkZSJ9", "bobby/eyJrIjoiOTg3NjU0MzIxMHd4eXoxIiwicSI6Ij8/PyIsInJvbGUiOiJndWVzdCJ9"},
			{"DE89370400440532013000/kL9+mN8pQ7rS6tU4=", "GB29NWBK60161331926819/xY9+zW8vU7tS6rQ4="},
			{"u10000/kL9+mN8pQ7rS6tU5vW4xY3zA2bC1dE0fG1hI=", "u20000/Xy9+zW8vU7tS6rQ5pO4nM3lK2jI1hG0fE2dA="},
			{"id10000/kL9+mN8pQ7rS6tU5vW4xY3zA2bC1dE0fG1h=", "id20000/Xy9+zW8vU7tS6rQ5pO4nM3lK2jI1hG0fE2d="},
			{"AAA/kL9+mN8pQ7rS6tU5vW4xY3zA2bC1dE0fG1hI=", "BBB/Xy9+zW8vU7tS6rQ5pO4nM3lK2jI1hG0fE2dA="},
		}
		for _, p := range pairs {
			if IsBase64BinaryTokenShape(p[0], p[1]) {
				t.Fatalf("IsBase64BinaryTokenShape(%q, %q) must be false", p[0], p[1])
			}
			if v, k, _ := MatchFieldValueVerdict("query.token", p[0], p[1], Options{}); v == VerdictAppMinted && k == KindBase64Token {
				t.Fatalf("MatchFieldValueVerdict(query.token, %q, %q) must not classify slash-path/word pair as KindBase64Token", p[0], p[1])
			}
		}
		if !IsBase64JSONOrTextPair(
			"users/bobby/eyJ1c2VyIjoiYWxpY2UiLCJyb2xlIjoiYWRtaW4ifQ==",
			"users/bobby/eyJyb2xlIjoiZ3Vlc3QiLCJ1c2VyIjoiYm9iIn0=",
		) {
			t.Fatalf("prefixed Base64-JSON must be detected by IsBase64JSONOrTextPair")
		}
		if !IsBase64JSONOrTextPair(
			"bob/YWxpY2U6U3VwZXJTZWNyZXQ5OQ==",
			"bob/YWRtaW46T3RoZXJQYXNzMTIzNA==",
		) {
			t.Fatalf("prefixed Base64 Basic credentials must be detected by IsBase64JSONOrTextPair")
		}
		if !IsBase64JSONOrTextPair(
			"bobby/eyJyb2xlIjoiYWRtaW4iLCJxIjoiPz8/IiwiayI6IjAxMjM0NTY3ODlhYmNkZSJ9",
			"bobby/eyJrIjoiOTg3NjU0MzIxMHd4eXoxIiwicSI6Ij8/PyIsInJvbGUiOiJndWVzdCJ9",
		) {
			t.Fatalf("prefixed unpadded slash-only Base64-JSON must be detected by IsBase64JSONOrTextPair")
		}
		if !isAnyStructuredOrDigest("DE89370400440532013000/kL9+mN8pQ7rS6tU4=") {
			t.Fatalf("slash-wrapped IBAN must stay structured/digest")
		}
	})

	t.Run("equal_human_path_edge_with_base64_signature_matches", func(t *testing.T) {
		pairs := [][2]string{
			// Whole-value Base64 with equal leading/trailing human edge (including leading '/' and trailing '=').
			{"bobby/v9VOwgbI+Un9ocGCe5syc=", "bobby/rXdYqJ0qQ8Nvl+s2IjyxM="},
			{"/bobby/XdYqJ0qQ8Nvl+s2IjyxM=", "/bobby/9VOwgbI+Un9ocGCe5syc="},
			{"TenantB/pVXnXQKTZKdLf+GLNDLwnwQ=", "TenantB/LvavZ+KkAxipf2FGWRs3J8o="},
			{"eu/pVXnXQKTZKdLf+GLNDLwnwg==", "eu/LvavZ+KkAxipf2FGWRs3J8g=="},
			{"MAX/pVXnXQKTZKdLf+GLNDLwnwQ=", "MAX/LvavZ+KkAxipf2FGWRs3J8o="},
			{"org20000/w3dgXHS48td+ScDg7E=", "org20000/nimXczccvv4x5+FD24="},
			{"users/alice/pF1Qc+jlKeznCwAvEPA=", "users/alice/rXdYqJ0qQ8Nvl+s2Ijyx"},
			{"odLrA7gyDb+miRdYQ+N00/items=", "rXdYqJ0qQ8Nvl+s2IjyxM/items="},
			{"odLrA7gyDb+miRdYQ+/staging==", "rXdYqJ0qQ8Nvl+s2Ij/staging=="},
			// Equal edge followed/preceded by independent Base64 signatures containing both '+' and '/'.
			{"bobby/QTDqKZCE/VC8P+9d3/ngzCHDfJI=", "bobby/1YZZ/COBS/8U5n+XWWqfdHAxwss="},
			{"/bobby/42wTholc+2x/QqYjwenXrg==", "/bobby/S5JRbhj+DSH+3D/d8/1GiA=="},
			{"users/alice/QTDqKZCE/VC8P+9d3/ngzCHDfJI=", "users/alice/1YZZ/COBS/8U5n+XWWqfdHAxwss="},
			{"QTDqKZCE/VC8P+9d3/ngzCHDfJI/items=", "1YZZ/COBS/8U5n+XWWqfdHAxwss/items="},
			{"42wTholc+2x/QqYjwenXrg/staging==", "S5JRbhj+DSH+3D/d8/1GiA/staging=="},
		}
		for _, p := range pairs {
			if !IsBase64BinaryTokenShape(p[0], p[1]) {
				t.Fatalf("IsBase64BinaryTokenShape(%q, %q) must be true when leading/trailing human edge is equal", p[0], p[1])
			}
			if !IsBase64BinaryTokenPair(p[0], p[1], Options{FieldName: "query.path"}) {
				t.Fatalf("IsBase64BinaryTokenPair(%q, %q) must be true when leading/trailing human edge is equal", p[0], p[1])
			}
		}
	})

	t.Run("shared_prefix_base64_still_keeps_whole_shape_but_fails_policy_pair", func(t *testing.T) {
		recShared := "AAAAAAAAAAAA1234567/T3HNYMJbX8Ja9R5v9Kvl2jg="
		liveShared := "AAAAAAAAAAAA9876543/R0qqtMSULmiRdYQO7bFm3N0="
		if !IsBase64BinaryTokenShape(recShared, liveShared) {
			t.Fatalf("shared-prefix Base64 must still be classified as whole shape so callers do not split on '/'")
		}
		if IsBase64BinaryTokenPair(recShared, liveShared, Options{FieldName: "query.s"}) {
			t.Fatalf("shared-prefix Base64 must fail IsBase64BinaryTokenPair policy check")
		}
	})

	t.Run("unpadded_24_byte_one_side_slash_one_side_no_marker_matches", func(t *testing.T) {
		noMarker := "aB3cD9eF2gH7jK4mN8pQ1rS5tU0vW6xY"
		withSlash := "xBAmZDNVeJAcURuJDEwj/kbPEuMabcde"
		if !IsBase64BinaryTokenShape(noMarker, withSlash) {
			t.Fatalf("unpadded 24-byte Base64 pair with marker on one side must match shape")
		}
		if !IsBase64BinaryTokenPair(noMarker, withSlash, Options{FieldName: "query.s"}) {
			t.Fatalf("unpadded 24-byte Base64 pair with marker on one side must match pair")
		}
	})

	t.Run("wrapped_digests_and_uuids_with_equals_stay_structured_or_digest", func(t *testing.T) {
		for _, s := range []string{
			"to_11111111-2222-3333-8444-555555555555",
			"g_da39a3ee5e6b4b0d3255bfef95601890afd80709",
			"prefix_507f1f77bcf86cd799439011",
			"sha256/deadbeef12345678=",
			"sha256_deadbeef12345678",
			"commit-deadbeef12345678",
			"md5/d41d8cd98f00b204e9800998ecf8427e+123",
		} {
			if !isAnyStructuredOrDigest(s) {
				t.Fatalf("isAnyStructuredOrDigest(%q) must stay true", s)
			}
		}
		for _, p := range [][2]string{
			{"to_11111111-2222-3333-8444-555555555555=", "to_aaaaaaaa-bbbb-3ccc-8ddd-eeeeeeeeeeee="},
			{"g_da39a3ee5e6b4b0d3255bfef95601890afd80709==", "g_2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c=="},
			{"prefix_507f1f77bcf86cd799439011=", "prefix_65f1f77bcf86cd7994390222="},
			{"sha256_deadbeef12345678=", "sha256_2cf24dba5fb0a30e="},
			{"commit-deadbeef12345678=", "commit-2cf24dba5fb0a30e="},
		} {
			if IsBase64BinaryTokenShape(p[0], p[1]) {
				t.Fatalf("IsBase64BinaryTokenShape(%q, %q) must be false", p[0], p[1])
			}
		}
	})

	t.Run("unpadded_24_byte_slash_only_zero_digit_signature_matches", func(t *testing.T) {
		u1 := "xBAmZDNVeJAcURuJDEwj/kbPEuMabcde"
		u2 := "TFF/zSQUYaJXecoYdnHGCGyUcVExyzAB"
		if !IsBase64BinaryTokenShape(u1, u2) {
			t.Fatalf("unpadded 24-byte zero-digit slash-only Base64 must match shape")
		}
		v, k, reason := MatchFieldValueVerdict("query.sign", u1, u2, Options{})
		if v != VerdictAppMinted || k != KindBase64Token {
			t.Fatalf("unpadded 24-byte zero-digit slash-only Base64 under query.sign: got verdict=%v kind=%v reason=%q", v, k, reason)
		}
	})
}
