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
