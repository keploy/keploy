package dynamicval

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func makeTestJWT(t *testing.T, payload map[string]any, sigLen int) string {
	t.Helper()
	hdrJSON, err := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT"})
	require.NoError(t, err)
	payJSON, err := json.Marshal(payload)
	require.NoError(t, err)
	sig := make([]byte, sigLen)
	for i := range sig {
		sig[i] = byte((i*37 + len(payJSON)) & 0xff)
	}
	return base64.RawURLEncoding.EncodeToString(hdrJSON) + "." +
		base64.RawURLEncoding.EncodeToString(payJSON) + "." +
		base64.RawURLEncoding.EncodeToString(sig)
}

func TestMatchValue_ClosedAllowlistAndRejections(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
	opts := Options{RecordedAt: recAt, Now: now}

	t.Run("accepts_closed_dynamic_classes", func(t *testing.T) {
		cases := []struct {
			name string
			rec  string
			live string
			o    Options
			want Kind
		}{
			{"uuid_v4", "550e8400-e29b-41d4-a716-446655440000", "661f9511-f3ac-42e5-b827-557766551111", opts, KindUUID},
			{"uuid_v4_no_dash", "550e8400e29b41d4a716446655440000", "661f9511f3ac42e5b827557766551111", opts, KindUUID},
			{"uuid_v7", makeTestUUIDv7(recAt, 0x1a2b, 0x8defa3b4c5d6e7f8), makeTestUUIDv7(now, 0x5c6d, 0x9abc1234567890ef), opts, KindUUID},
			{"ulid", makeTestULID(recAt, "TSV4RRFFQ69G5FAV"), makeTestULID(now, "KACTAV9WEVGEMMVR"), opts, KindULID},
			{"objectid", makeTestObjectID(recAt, "bcf86cd799439011"), makeTestObjectID(now, "d4e5f60718293a4b"), opts, KindObjectID},
			{"ksuid", makeTestKSUID(recAt, 1), makeTestKSUID(now, 2), opts, KindKSUID},
			{"hex_16_span_id", "00f067aa0ba902b7", "99a1bb22cc33dd44", Options{RecordedAt: recAt, Now: now, FieldName: "span_id"}, KindHexID},
			{"hex_20_nonce", "9f8e7d6c5b4a3210abcd", "1a2b3c4d5e6f7890ef12", Options{RecordedAt: recAt, Now: now, FieldName: "nonce"}, KindHexID},
			{"hex_32_trace_id", "4bf92f3577b34da6a3ce929d0e0e4736", "9a8b7c6d5e4f3021a9b8c7d6e5f40123", Options{RecordedAt: recAt, Now: now, FieldName: "trace_id"}, KindHexID},
			{"prefixed_uuid", "req-550e8400-e29b-41d4-a716-446655440000", "req-661f9511-f3ac-42e5-b827-557766551111", opts, KindPrefixedID},
			{"prefixed_objectid", "ord_" + makeTestObjectID(recAt, "bcf86cd799439011"), "ord_" + makeTestObjectID(now, "d4e5f60718293a4b"), opts, KindPrefixedID},
			{"id_in_front_suffix", "550e8400-e29b-41d4-a716-446655440000.json", "661f9511-f3ac-42e5-b827-557766551111.json", opts, KindPrefixedID},
			{"id_in_middle", "user/" + makeTestObjectID(recAt, "bcf86cd799439011") + "/avatar", "user/" + makeTestObjectID(now, "d4e5f60718293a4b") + "/avatar", opts, KindPrefixedID},
			{"opaque_token_named_nonce", "K9mP2xR7vN4qT8wB1cF5hJ3z", "L8nQ3yS6wM5rU9xC2dG6jK4a", Options{RecordedAt: recAt, Now: now, FieldName: "nonce"}, KindOpaqueToken},
			{"opaque_token_observed_changing", "K9mP2xR7vN4qT8wB1cF5hJ3z", "L8nQ3yS6wM5rU9xC2dG6jK4a", Options{RecordedAt: recAt, Now: now, ObservedChanging: true}, KindOpaqueToken},
			{"rfc3339_near_clocks", "2026-12-23T10:00:05Z", "2026-12-24T02:00:05Z", opts, KindTimestamp},
			{"rfc3339_expires_in_24h", "2026-12-24T10:00:00Z", "2026-12-25T02:00:03Z", opts, KindTimestamp},
			{"rfc3339_since_30_days", "2026-11-23T10:00:00Z", "2026-11-24T01:59:58Z", opts, KindTimestamp},
			{"naive_sql_python_datetime", "2026-12-23 10:00:00.123456", "2026-12-24 02:00:02.654321", opts, KindTimestamp},
			{"naive_sql_expires_in_24h", "2026-12-24 10:00:00", "2026-12-25 02:00:02", opts, KindTimestamp},
			{"plain_date_today_both_sides", "2026-12-23", "2026-12-24", opts, KindTimestamp},
			{"unix_sec_near_clocks", "1798020000", "1798077600", opts, KindTimestamp},
			{"unix_ms_near_clocks", "1798020000000", "1798077600000", opts, KindTimestamp},
			{"unix_us_near_clocks", "1798020000123456", "1798077600654321", opts, KindTimestamp},
			{"unix_ns_near_clocks", "1798020000123456789", "1798077600987654321", opts, KindTimestamp},
			{"unix_float_python_time", "1798020000.123456", "1798077600.654321", opts, KindTimestamp},
			{"unix_sec_expires_in_24h", "1798106400", "1798164002", opts, KindTimestamp},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, ok := MatchValue(tc.rec, tc.live, tc.o)
				require.True(t, ok, "expected %s (%q -> %q) to match", tc.name, tc.rec, tc.live)
				require.Equal(t, tc.want, got)
			})
		}
	})

	t.Run("rejects_business_values_and_required_refusal_cases", func(t *testing.T) {
		rejectCases := []struct {
			name string
			rec  string
			live string
			o    Options
		}{
			{"amount", "100.50", "200.50", opts},
			{"amount_integer", "100", "200", opts},
			{"phone_number_10_digits", "1234567890", "1234567891", opts},
			{"phone_number_e164", "+14155551234", "+14155559876", opts},
			{"order_number", "ORD-100042", "ORD-100043", opts},
			{"order_number_16_digits_no_hex_alpha", "1000000000000042", "1000000000000043", opts},
			{"version_string", "1.2.3", "1.2.4", opts},
			{"version_string_vprefix", "v2.10.0", "v2.11.0", opts},
			{"date_of_birth_plain_date", "1990-05-15", "1991-06-20", opts},
			{"date_of_birth_rfc3339", "1990-05-15T00:00:00Z", "1991-06-20T00:00:00Z", opts},
			{"plain_string", "book", "pen", opts},
			{"plain_slug", "order-payment-pending", "order-payment-cancelled", opts},
			{"static_past_date", "2025-01-01T00:00:00Z", "2025-06-01T00:00:00Z", opts},
			{"changed_ttl_24h_to_48h", "2026-12-24T10:00:00Z", "2026-12-26T02:00:00Z", opts},
			{"plain_date_not_today", "2026-12-20", "2026-12-21", opts},
			{"missing_recorded_anchor", "2026-12-23T10:00:05Z", "2026-12-24T02:00:05Z", Options{Now: now}},
			{"phone_number_even_when_replay_1s_later", "1234567890", "1234567891", Options{RecordedAt: recAt, Now: recAt.Add(time.Second)}},
			{"short_token_under_20", "Ab9xK2mP7qR4zT1w", "Xy7zQ3nL8vB2mN9p", Options{RecordedAt: recAt, Now: now, FieldName: "nonce"}},
			{"different_prefix", "ord_507f1f77bcf86cd799439011", "inv_65a1b2c3d4e5f60718293a4b", opts},
			{"different_suffix", "550e8400-e29b-41d4-a716-446655440000.json", "661f9511-f3ac-42e5-b827-557766551111.xml", opts},
			{"different_middle_wrapper", "user/507f1f77bcf86cd799439011/avatar", "admin/65a1b2c3d4e5f60718293a4b/avatar", opts},
			{"mismatched_classes", "550e8400-e29b-41d4-a716-446655440000", "507f1f77bcf86cd799439011", opts},
			{
				"token_seen_in_clear_earlier",
				"K9mP2xR7vN4qT8wB1cF5hJ3z",
				"L8nQ3yS6wM5rU9xC2dG6jK4a",
				Options{
					RecordedAt: recAt,
					Now:        now,
					FieldName:  "nonce",
					SeenClear:  func(v string) bool { return v == "L8nQ3yS6wM5rU9xC2dG6jK4a" },
				},
			},
			{
				"token_repeated_in_same_request",
				"K9mP2xR7vN4qT8wB1cF5hJ3z",
				"L8nQ3yS6wM5rU9xC2dG6jK4a",
				Options{
					RecordedAt:     recAt,
					Now:            now,
					FieldName:      "nonce",
					LiveClearCount: func(string) int { return 2 },
				},
			},
		}
		for _, tc := range rejectCases {
			t.Run(tc.name, func(t *testing.T) {
				got, ok := MatchValue(tc.rec, tc.live, tc.o)
				require.False(t, ok, "must reject %s (%q -> %q)", tc.name, tc.rec, tc.live)
				require.Equal(t, KindNone, got)
			})
		}
	})
}

// ── Full 14-Class Adversarial & False-Red Test Table (Rules 1–5) ───────────

// Class 1: Known values from the recorded set or inbound request
// MUST be refused for EVERY kind, including inner IDs inside prefixed wrappers.
func TestClass01_Rule1_KnownValueRefusedEveryKind(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)

	ks := NewKnownSet()
	ks.AddInbound("661f9511-f3ac-42e5-b827-557766551111")
	ks.AddInbound("65a1b2c3d4e5f60718293a4b")
	ks.AddInbound("01BX5ZZKBKACTAV9WEVGEMMVRZ")
	ks.AddInbound("27b9kZdhwTUm9QBvBerXZTNpMPw")
	ks.AddInbound("99a1bb22cc33dd44")
	ks.AddInbound("L8nQ3yS6wM5rU9xC2dG6jK4a")
	ks.AddInbound("2026-12-24")
	ks.AddInbound("user-b-secret-bearer-token")
	ks.AddInbound("1871234567890123999")

	opts := Options{
		RecordedAt:   recAt,
		Now:          now,
		FieldName:    "request_id",
		IsKnownValue: ks.Contains,
	}

	cases := []struct {
		name string
		rec  string
		live string
	}{
		{"uuid_live_known", "550e8400-e29b-41d4-a716-446655440000", "661f9511-f3ac-42e5-b827-557766551111"},
		{"uuid_live_known_uppercase", "550e8400-e29b-41d4-a716-446655440000", "661F9511-F3AC-42E5-B827-557766551111"},
		{"uuid_rec_known", "661f9511-f3ac-42e5-b827-557766551111", "772a0622-04bd-43f6-a938-668877662222"},
		{"prefixed_uuid_inner_known", "cust_550e8400-e29b-41d4-a716-446655440000", "cust_661f9511-f3ac-42e5-b827-557766551111"},
		{"wrapped_objectid_inner_known", "user/507f1f77bcf86cd799439011/avatar", "user/65a1b2c3d4e5f60718293a4b/avatar"},
		{"ulid_known", "01ARZ3NDEKTSV4RRFFQ69G5FAV", "01BX5ZZKBKACTAV9WEVGEMMVRZ"},
		{"ksuid_known", "0ujtsYcgvSTl8PAuAdqWYSMnLOv", "27b9kZdhwTUm9QBvBerXZTNpMPw"},
		{"hex_id_known", "00f067aa0ba902b7", "99a1bb22cc33dd44"},
		{"opaque_token_known", "K9mP2xR7vN4qT8wB1cF5hJ3z", "L8nQ3yS6wM5rU9xC2dG6jK4a"},
		{"plain_date_known", "2026-12-23", "2026-12-24"},
		{"snowflake_known", "1871234567890123456", "1871234567890123999"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			k, ok, reason := MatchValueWithReason(tc.rec, tc.live, opts)
			require.False(t, ok, "known value must be refused for %s", tc.name)
			require.Equal(t, KindNone, k)
			require.Contains(t, reason, "request_id")
			require.Contains(t, reason, "keploy.yml")
		})
	}

	// SeenClear alone must also refuse structured IDs and prefixed IDs.
	seenOpts := Options{
		RecordedAt: recAt,
		Now:        now,
		SeenClear:  func(v string) bool { return v == "661f9511-f3ac-42e5-b827-557766551111" },
	}
	_, ok := MatchValue("550e8400-e29b-41d4-a716-446655440000", "661f9511-f3ac-42e5-b827-557766551111", seenOpts)
	require.False(t, ok)
	_, ok = MatchValue("cust_550e8400-e29b-41d4-a716-446655440000", "cust_661f9511-f3ac-42e5-b827-557766551111", seenOpts)
	require.False(t, ok)

	// Known value in headers (Idempotency-Key, prefixed X-Request-Id, compound
	// traceparent/b3, suffixed short x-request-id, & Authorization Bearer).
	_, ok = MatchHeader("Idempotency-Key", "550e8400-e29b-41d4-a716-446655440000", "661f9511-f3ac-42e5-b827-557766551111", opts)
	require.False(t, ok)
	_, ok = MatchHeader("X-Request-Id", "req-550e8400-e29b-41d4-a716-446655440000", "req-661f9511-f3ac-42e5-b827-557766551111", opts)
	require.False(t, ok)
	_, ok = MatchHeader("Authorization", "Bearer user-a-secret-bearer-token", "Bearer user-b-secret-bearer-token", opts)
	require.False(t, ok)

	// Prefixed known ID inside Authorization, X-Api-Key, and Cookie (same AND
	// differing prefixes like v1_ vs v2_, live_ vs test_, old_ vs new_) -> refused.
	_, ok = MatchHeader("Authorization", "Bearer tok_550e8400-e29b-41d4-a716-446655440000", "Bearer tok_661f9511-f3ac-42e5-b827-557766551111", opts)
	require.False(t, ok)
	_, ok = MatchHeader("Authorization", "Bearer v1_550e8400-e29b-41d4-a716-446655440000", "Bearer v2_661f9511-f3ac-42e5-b827-557766551111", opts)
	require.False(t, ok)
	_, ok = MatchHeader("X-Api-Key", "sk_550e8400-e29b-41d4-a716-446655440000", "sk_661f9511-f3ac-42e5-b827-557766551111", opts)
	require.False(t, ok)
	_, ok = MatchHeader("X-Api-Key", "live_550e8400-e29b-41d4-a716-446655440000", "test_661f9511-f3ac-42e5-b827-557766551111", opts)
	require.False(t, ok)
	_, ok = MatchHeader("Cookie", "session=sess_550e8400-e29b-41d4-a716-446655440000", "session=sess_661f9511-f3ac-42e5-b827-557766551111", opts)
	require.False(t, ok)
	_, ok = MatchHeader("Cookie", "session=old_550e8400-e29b-41d4-a716-446655440000", "session=new_661f9511-f3ac-42e5-b827-557766551111", opts)
	require.False(t, ok)
	// Mismatched-prefix opaque token with known inner value -> refused.
	_, ok = MatchFieldValue("token", "a_K9mP2xR7vN4qT8wB1cF5hJ3z", "b_L8nQ3yS6wM5rU9xC2dG6jK4a", opts)
	require.False(t, ok)
	// Hyphenated known UUID AND underscore-wrapped known UUID inside single- and multi-member tracestate -> refused.
	_, ok = MatchHeader("tracestate", "vendor=550e8400-e29b-41d4-a716-446655440000", "vendor=661f9511-f3ac-42e5-b827-557766551111", opts)
	require.False(t, ok)
	_, ok = MatchHeader("tracestate", "vendor=tok_550e8400-e29b-41d4-a716-446655440000", "vendor=tok_661f9511-f3ac-42e5-b827-557766551111", opts)
	require.False(t, ok)
	_, ok = MatchHeader("tracestate", "vendor=tok_550e8400-e29b-41d4-a716-446655440000,dd=s:1", "vendor=tok_661f9511-f3ac-42e5-b827-557766551111,dd=s:1", opts)
	require.False(t, ok)
	// Intermediate wrapped known segment inside short x-request-id -> refused.
	interKnown := Options{IsKnownValue: func(v string) bool { return v == "req-b7e4m1q20y" }}
	_, ok = MatchHeader("x-request-id", "a-req-a8f3k2p90x-1", "a-req-b7e4m1q20y-1", interKnown)
	require.False(t, ok)
	// Full Cookie header value known -> refused.
	fullCookieKnown := Options{IsKnownValue: func(v string) bool { return v == "session=xyz789; role=admin" }}
	_, ok = MatchHeader("Cookie", "session=abc123; role=admin", "session=xyz789; role=admin", fullCookieKnown)
	require.False(t, ok)
	// RFC 6265 quoted Cookie value known -> refused.
	ksQuoted := NewKnownSet()
	ksQuoted.AddInboundTokensFromText(`session="user-b-secret-token"`)
	_, ok = MatchHeader("Cookie", `session="user-a-secret-token"`, `session="user-b-secret-token"`, Options{IsKnownValue: ksQuoted.Contains})
	require.False(t, ok)

	// Prefixed opaque token with known inner value -> refused.
	_, ok = MatchValue("tok_K9mP2xR7vN4qT8wB1cF5hJ3z", "tok_L8nQ3yS6wM5rU9xC2dG6jK4a", opts)
	require.False(t, ok)
	// Compound traceparent with known trace ID segment -> refused.
	traceKnown := Options{IsKnownValue: func(v string) bool { return v == "11112222333344445555666677778888" }}
	_, ok = MatchHeader("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", "00-11112222333344445555666677778888-9999aaaabbbbcccc-01", traceKnown)
	require.False(t, ok)
	// Suffixed short x-request-id with known inner token -> refused.
	shortKnown := Options{IsKnownValue: func(v string) bool { return v == "b7e4m1q20y" }}
	_, ok = MatchHeader("x-request-id", "req-a8f3k2p90x-1", "req-b7e4m1q20y-1", shortKnown)
	require.False(t, ok)
	// Compact JSON unquoted numbers after ':' (inbound timestamps & Snowflakes) -> refused!
	ksCompact := NewKnownSet()
	ksCompact.AddInboundTokensFromText(`{"created_at":1798020000,"request_id":187123456789012345}`)
	require.True(t, ksCompact.Contains("1798020000"))
	require.True(t, ksCompact.Contains("187123456789012345"))
	_, ok = MatchValue("1798020000", "1798077600", Options{RecordedAt: recAt, Now: now, IsKnownValue: ksCompact.Contains})
	require.False(t, ok)
	_, ok = MatchFieldValue("request_id", "187123456789012300", "187123456789012345", Options{IsKnownValue: ksCompact.Contains})
	require.False(t, ok)

	// KnownSet indexes full space-separated SQL/Python datetimes from inbound text.
	ksSQL := NewKnownSet()
	ksSQL.AddInboundTokensFromText(`{"created_at":"2026-12-23 10:00:00"}`)
	require.True(t, ksSQL.Contains("2026-12-23 10:00:00"))
	_, ok = MatchValue("2026-12-23 10:00:00", "2026-12-24 02:00:00", Options{RecordedAt: recAt, Now: now, IsKnownValue: ksSQL.Contains})
	require.False(t, ok)

	// KnownSet extracts IDs with BOTH prefix and suffix without '/'.
	ksBoth := NewKnownSet()
	ksBoth.AddInboundTokensFromText("cust_661f9511-f3ac-42e5-b827-557766551111.json")
	require.True(t, ksBoth.Contains("661f9511-f3ac-42e5-b827-557766551111"))
	_, ok = MatchValue("550e8400-e29b-41d4-a716-446655440000", "661f9511-f3ac-42e5-b827-557766551111", Options{IsKnownValue: ksBoth.Contains})
	require.False(t, ok)
}

// Class 2: git SHAs, digests, all-zero/counting UUIDs, UUID v3/v5,
// fixture ObjectIDs/HexIDs, and 27-char PascalCase words MUST remain exact.
func TestClass02_Rule4_FixturesDigestsV3V5AndWordsRefused(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
	opts := Options{RecordedAt: recAt, Now: now}
	namedOpts := Options{RecordedAt: recAt, Now: now, FieldName: "token", ObservedChanging: true}

	cases := []struct {
		name string
		rec  string
		live string
		o    Options
	}{
		{"nil_vs_max_uuid", "00000000-0000-0000-0000-000000000000", "ffffffff-ffff-ffff-ffff-ffffffffffff", opts},
		{"fixture_counting_uuid_v4", "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002", opts},
		{"fixture_uuid_b1_ff", "00000000-0000-4000-8000-0000000000b1", "00000000-0000-4000-8000-0000000000ff", opts},
		{"repeated_digit_uuid", "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222", opts},
		{"counting_high_entropy_uuid_v4", "550e8400-e29b-41d4-a716-446655440001", "550e8400-e29b-41d4-a716-446655440002", opts},
		{"counting_uuid_v1", "f47ac101-58cc-11ef-8a12-0242ac120002", "f47ac102-58cc-11ef-8a12-0242ac120002", opts},
		{"deterministic_uuid_v3", "a6edc906-2f9f-3fb2-a373-efac406f0ef2", "b7f2d118-3a0e-3cd1-9482-fabc517e1fa3", opts},
		{"deterministic_uuid_v5", "a6edc906-2f9f-5fb2-a373-efac406f0ef2", "b7f2d118-3a0e-5cd1-9482-fabc517e1fa3", opts},
		{"deterministic_uuid_v5_even_in_named_field", "a6edc906-2f9f-5fb2-a373-efac406f0ef2", "b7f2d118-3a0e-5cd1-9482-fabc517e1fa3", namedOpts},
		{"deterministic_uuid_v5_in_gt256_path", strings.Repeat("a", 260) + "/a6edc906-2f9f-5fb2-a373-efac406f0ef2", strings.Repeat("a", 260) + "/b7f2d118-3a0e-5cd1-9482-fabc517e1fa3", namedOpts},
		{"deterministic_uuid_v5_suffix_gt256_path", strings.Repeat("a", 260) + "/a6edc906-2f9f-5fb2-a373-efac406f0ef2_v1", strings.Repeat("a", 260) + "/b7f2d118-3a0e-5cd1-9482-fabc517e1fa3_v1", namedOpts},
		{"gt256_diff_prefix_md5", strings.Repeat("a", 260) + "/foo_md5_a8ef25c7e312", strings.Repeat("a", 260) + "/bar_md5_91bc48d2f07a", namedOpts},
		{"gt256_wrapped_git_sha", strings.Repeat("a", 260) + "/rev_4539a186be225441c7d92501c2216713d1f08225", strings.Repeat("a", 260) + "/rev_a8ef25c7e31234567890abcdef1234567890abcd", namedOpts},
		{"cross_version_uuid_v4_vs_v7", "550e8400-e29b-41d4-a716-446655440000", "019b4a8c-5678-7def-9abc-222222222222", opts},
		{"fixture_objectid", "0000000000000000000000a1", "0000000000000000000000a2", opts},
		{"counting_objectid", "507f1f77bcf86cd799439001", "507f1f77bcf86cd799439002", opts},
		{"leading_counting_objectid", "017f1f77bcf86cd799439011", "027f1f77bcf86cd799439011", opts},
		{"fixture_hex_id", "00000000000000a1", "00000000000000a2", opts},
		{"sequential_hex_order", "a000000000001042", "a000000000001043", opts},
		{"prefixed_fixture_hex", "order-00000000000000a1", "order-00000000000000a2", opts},
		{"git_sha_40_hex", "4539a186be225441c7d92501c2216713d1f08225", "a8ef25c7e31234567890abcdef1234567890abcd", opts},
		{"git_sha_40_hex_in_commit_field", "4539a186be225441c7d92501c2216713d1f08225", "a8ef25c7e31234567890abcdef1234567890abcd", Options{RecordedAt: recAt, Now: now, FieldName: "commit", ObservedChanging: true}},
		{"git_sha_40_hex_in_etag_field", "4539a186be225441c7d92501c2216713d1f08225", "a8ef25c7e31234567890abcdef1234567890abcd", Options{RecordedAt: recAt, Now: now, FieldName: "etag", ObservedChanging: true}},
		{"sha256_digest_prefixed", "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", "sha256:2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae", opts},
		{"sha256_digest_bare_64_hex", "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", "2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae", opts},
		{"md5_digest_prefixed", "md5:d41d8cd98f00b204e9800998ecf8427e", "md5:098f6bcd4621d373cade4e832627b4f6", opts},
		{"md5_digest_underscore", "md5_d41d8cd98f00b204e9800998ecf8427e", "md5_098f6bcd4621d373cade4e832627b4f6", opts},
		{"md5_digest_nested_colon", "etag:md5:d41d8cd98f00b204e9800998ecf8427e", "etag:md5:098f6bcd4621d373cade4e832627b4f6", opts},
		{"md5_digest_slash", "md5/d41d8cd98f00b204e9800998ecf8427e", "md5/098f6bcd4621d373cade4e832627b4f6", opts},
		{"md5_digest_subprefix", "md5:v1:d41d8cd98f00b204e9800998ecf8427e", "md5:v1:098f6bcd4621d373cade4e832627b4f6", opts},
		{"digest_subprefix_slash", "digest/v1/d41d8cd98f00b204e9800998ecf8427e", "digest/v1/098f6bcd4621d373cade4e832627b4f6", opts},
		{"md5_digest_suffix", "d41d8cd98f00b204e9800998ecf8427e.md5", "098f6bcd4621d373cade4e832627b4f6.md5", opts},
		{"short_md5_suffix_even_named", "a8ef25c7e312.md5", "91bc48d2f07a.md5", namedOpts},
		{"nested_short_md5_shared_lead_char", "etag:md5:a8ef25c7e312", "etag:md5:a91bc48d2f07", namedOpts},
		{"nested_short_commit_shared_lead_char", "repo/commit/a8ef25c7e312", "repo/commit/a91bc48d2f07", namedOpts},
		{"nested_underscore_md5_shared_lead_char", "foo_md5_a8ef25c7e312", "foo_md5_a91bc48d2f07", namedOpts},
		{"nested_underscore_md5_diff_prefix", "foo_md5_a8ef25c7e312", "bar_md5_91bc48d2f07a", namedOpts},
		{"short_md5_suffix_diff_prefix", "1_a8ef25c7e31234.md5", "2_91bc48d2f07abc.md5", namedOpts},
		{"digest_underscore_32hex", "digest_d41d8cd98f00b204e9800998ecf8427e", "digest_098f6bcd4621d373cade4e832627b4f6", opts},
		{"prefixed_git_sha_even_named", "rev_4539a186be225441c7d92501c2216713d1f08225", "rev_a8ef25c7e31234567890abcdef1234567890abcd", namedOpts},
		{"suffixed_git_sha_even_named", "4539a186be225441c7d92501c2216713d1f08225.tar", "a8ef25c7e31234567890abcdef1234567890abcd.tar", namedOpts},
		{"prefixed_sha256_even_named", "v1_e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", "v1_2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae", namedOpts},
		{"ksuid_27_char_english_words", "CustomerAccountSubscription", "CustomerAccountCancellation", opts},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			k, ok := MatchValue(tc.rec, tc.live, tc.o)
			require.False(t, ok, "must refuse %s (%q -> %q)", tc.name, tc.rec, tc.live)
			require.Equal(t, KindNone, k)
		})
	}
	require.False(t, IsKSUID("CustomerAccountSubscription"))
}

// Class 3 (T1-3, Rules 2 & 3): No guessing in free text; non-allowlisted
// headers compared strictly; opaque tokens pass ONLY in named dynamic fields
// or when ObservedChanging is true.
func TestClass03_Rules2And3_NoFreeTextGuessingAndHeaderAllowlist(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
	opts := Options{RecordedAt: recAt, Now: now}

	// Non-allowlisted headers MUST be compared strictly/exactly!
	exactHeaders := []struct {
		name, hdr, rec, live string
	}{
		{"x_amz_target_dynamodb", "X-Amz-Target", "DynamoDB_20120810.PutItem", "DynamoDB_20120810.GetItem"},
		{"x_amz_target_sqs", "X-Amz-Target", "AmazonSQS.SendMessage", "AmazonSQS.DeleteMessage"},
		{"host_header", "Host", "api-v1.payments.acme.com", "api-v2.payments.acme.com"},
		{"x_tenant_id", "X-Tenant-Id", "tenant-acme-prod-0001", "tenant-globex-prod-0002"},
		{"x_tenant_id_uuid", "X-Tenant-Id", "550e8400-e29b-41d4-a716-446655440000", "661f9511-f3ac-42e5-b827-557766551111"},
		{"x_amz_content_sha256", "X-Amz-Content-Sha256", "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", "2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae"},
		{"custom_header", "X-Custom-Tenant", "acme", "globex"},
	}
	for _, tc := range exactHeaders {
		t.Run(tc.name, func(t *testing.T) {
			k, ok := MatchHeader(tc.hdr, tc.rec, tc.live, opts)
			require.False(t, ok, "header %s must be exact", tc.hdr)
			require.Equal(t, KindNone, k)
		})
	}

	// Free-text opaque tokens & business identifiers MUST be refused.
	freeTextRejects := []struct {
		name, field, rec, live string
		obs                    bool
	}{
		{"opaque_free_text_empty_field", "", "K9mP2xR7vN4qT8wB1cF5hJ3z", "L8nQ3yS6wM5rU9xC2dG6jK4a", false},
		{"opaque_business_field", "order_code", "K9mP2xR7vN4qT8wB1cF5hJ3z", "L8nQ3yS6wM5rU9xC2dG6jK4a", false},
		{"order_state_not_oauth_state", "order_state", "K9mP2xR7vN4qT8wB1cF5hJ3z", "L8nQ3yS6wM5rU9xC2dG6jK4a", false},
		{"pascal_enum", "event_type", "OrderPaymentSucceeded", "OrderPaymentCancelled", true},
		{"invoice_number", "nonce", "INV-2026-ACME-000142", "INV-2026-ACME-000143", true},
		{"sku_code", "token", "SKU-LAPTOP-PRO-16GB-2026", "SKU-LAPTOP-AIR-32GB-2026", true},
		{"semver_prerelease", "etag", "v2.10.0-alpha.1-build.42", "v2.11.0-alpha.1-build.43", true},
		{"service_name", "state", "order-service-v1-prod", "order-service-v2-prod", true},
		{"java_class_name", "token", "com.acme.orders.CreateOrder", "com.acme.orders.CancelOrder", true},
	}
	for _, tc := range freeTextRejects {
		t.Run(tc.name, func(t *testing.T) {
			o := Options{RecordedAt: recAt, Now: now, FieldName: tc.field, ObservedChanging: tc.obs}
			_, ok := MatchValue(tc.rec, tc.live, o)
			require.False(t, ok, "must reject %s", tc.name)
		})
	}

	// Opaque tokens PASS in every Rule-3 allowlisted dynamic field name.
	allowedFields := []string{
		"token", "access_token", "nonce", "signature", "state", "oauth_state",
		"csrf_token", "idempotency_key", "request_id", "trace_id", "span_id",
		"correlation_id", "session_id", "jti", "body.auth.csrfToken",
	}
	for _, f := range allowedFields {
		t.Run("allowed_field_"+f, func(t *testing.T) {
			k, ok := MatchFieldValue(f, "K9mP2xR7vN4qT8wB1cF5hJ3z", "L8nQ3yS6wM5rU9xC2dG6jK4a", opts)
			require.True(t, ok, "field %q should allow opaque token", f)
			require.Equal(t, KindOpaqueToken, k)
		})
	}
}

// Class 4: Credentials enforce same scheme, Basic keeps its user,
// JWT identity claims match, and Cookies are compared per-name (only session/token
// cookie names may change).
func TestClass04_Rule2_CredentialsBasicSchemeAndCookies(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
	opts := Options{RecordedAt: recAt, Now: now}

	// IsCredentialHeader excludes "cookie" so naive callers cannot bypass per-name cookie checks.
	require.True(t, IsCredentialHeader("Authorization"))
	require.True(t, IsCredentialHeader("x-api-key"))
	require.False(t, IsCredentialHeader("Cookie"))
	require.False(t, IsCredentialHeader("Content-Type"))

	// Scheme mismatch: Bearer vs Basic -> refused.
	_, ok := MatchHeader("Authorization", "Bearer tok123456", "Basic YWxpY2U6c2VjcmV0", opts)
	require.False(t, ok)

	// Basic auth different user (alice vs bob, including tab separator) -> refused.
	alice1 := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:secret1"))
	alice2 := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:secret2"))
	bob1 := "Basic " + base64.StdEncoding.EncodeToString([]byte("bob:secret1"))
	_, ok = MatchHeader("Authorization", alice1, bob1, opts)
	require.False(t, ok, "Basic auth with different user must be refused")
	_, ok = MatchHeader("Authorization", "Basic\t"+base64.StdEncoding.EncodeToString([]byte("alice:secret1")), "Basic\t"+base64.StdEncoding.EncodeToString([]byte("bob:secret2")), opts)
	require.False(t, ok, "Basic auth with tab separator and different user must be refused")

	// Basic auth same user rotating password -> allowed.
	k, ok := MatchHeader("Authorization", alice1, alice2, opts)
	require.True(t, ok, "Basic auth same user with rotating password should pass")
	require.Equal(t, KindCredentialHeader, k)

	// Bearer JWT: same non-temporal claims, different exp/jti -> allowed;
	// ANY custom claim change (user_id, is_admin, oid) or oversized JWT -> refused.
	jwtA1 := makeTestJWT(t, map[string]any{"sub": "user-1", "iss": "auth.acme", "is_admin": false, "iat": 1000, "jti": "j1"}, 64)
	jwtA2 := makeTestJWT(t, map[string]any{"sub": "user-1", "iss": "auth.acme", "is_admin": false, "iat": 2000, "jti": "j2"}, 64)
	jwtB := makeTestJWT(t, map[string]any{"sub": "user-2", "iss": "auth.acme", "is_admin": false, "iat": 2000, "jti": "j3"}, 64)
	jwtAdmin := makeTestJWT(t, map[string]any{"sub": "user-1", "iss": "auth.acme", "is_admin": true, "iat": 2000, "jti": "j4"}, 64)
	k, ok = MatchHeader("Authorization", "Bearer "+jwtA1, "Bearer "+jwtA2, opts)
	require.True(t, ok)
	require.Equal(t, KindCredentialHeader, k)
	_, ok = MatchHeader("Authorization", "Bearer "+jwtA1, "Bearer "+jwtB, opts)
	require.False(t, ok, "JWT with different sub must be refused")
	_, ok = MatchHeader("Authorization", "Bearer "+jwtA1, "Bearer "+jwtAdmin, opts)
	require.False(t, ok, "JWT with different custom claim is_admin must be refused")

	// 64-bit integer non-temporal JWT claim (> 2^53) MUST preserve full precision!
	hdr64 := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	sig64 := base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	intJWT1 := hdr64 + "." + base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"svc","user_id":9007199254740992,"iat":1000}`)) + "." + sig64
	intJWT2 := hdr64 + "." + base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"svc","user_id":9007199254740993,"iat":2000}`)) + "." + sig64
	_, ok = MatchHeader("Authorization", "Bearer "+intJWT1, "Bearer "+intJWT2, opts)
	require.False(t, ok, "distinct 64-bit integer JWT claim > 2^53 must be refused")

	// Oversized JWT (> 4096 chars) with different sub MUST STILL be refused!
	hugeJWT1 := makeTestJWT(t, map[string]any{"sub": "user-1", "blob": strings.Repeat("x", 4500), "iat": 1000}, 64)
	hugeJWT2 := makeTestJWT(t, map[string]any{"sub": "user-2", "blob": strings.Repeat("x", 4500), "iat": 2000}, 64)
	_, ok = MatchHeader("Authorization", "Bearer "+hugeJWT1, "Bearer "+hugeJWT2, opts)
	require.False(t, ok, "oversized JWT with different sub must be refused")

	// Unsecured alg:none JWT (both different sub AND RS256 -> none downgrade) MUST be refused!
	noneJWT1 := "eyJhbGciOiJub25lIn0.eyJzdWIiOiJ1c2VyLTEiLCJpYXQiOjEwMDB9."
	noneJWT2 := "eyJhbGciOiJub25lIn0.eyJzdWIiOiJ1c2VyLTIiLCJpYXQiOjIwMDB9."
	_, ok = MatchHeader("Authorization", "Bearer "+noneJWT1, "Bearer "+noneJWT2, opts)
	require.False(t, ok, "alg:none JWT with different sub must be refused")
	noneSameSub := "eyJhbGciOiJub25lIn0.eyJzdWIiOiJ1c2VyLTEiLCJpc3MiOiJhdXRoLmFjbWUiLCJpc19hZG1pbiI6ZmFsc2UsImlhdCI6MjAwMH0."
	_, ok = MatchHeader("Authorization", "Bearer "+jwtA1, "Bearer "+noneSameSub, opts)
	require.False(t, ok, "RS256 -> alg:none JWT downgrade must be refused")

	// RFC 6265 quoted Cookie JWT with different sub MUST be refused!
	_, ok = MatchHeader("Cookie", `session="`+jwtA1+`"`, `session="`+jwtB+`"`, opts)
	require.False(t, ok, "quoted Cookie JWT with different sub must be refused")
	// RFC 6265 quoted Cookie JWT with identical identity claims passes!
	k, ok = MatchHeader("Cookie", `session="`+jwtA1+`"`, `session="`+jwtA2+`"`, opts)
	require.True(t, ok)
	require.Equal(t, KindCredentialHeader, k)

	// Cookie: non-session app state changed (role, currency, session_role, token_balance) -> refused!
	_, ok = MatchHeader("Cookie", "session=abc123; role=admin; currency=EUR", "session=xyz789; role=user; currency=USD", opts)
	require.False(t, ok)
	_, ok = MatchHeader("Cookie", "tenant=acme; cart_id=1", "tenant=globex; cart_id=999", opts)
	require.False(t, ok)
	_, ok = MatchHeader("Cookie", "session_role=admin; session_user=alice", "session_role=user; session_user=bob", opts)
	require.False(t, ok)
	_, ok = MatchHeader("Cookie", "token_balance=100", "token_balance=9999", opts)
	require.False(t, ok)
	// Cookie: added/removed cookie -> refused!
	_, ok = MatchHeader("Cookie", "session=abc123; role=admin", "session=xyz789", opts)
	require.False(t, ok)
	// Cookie: ONLY session/token cookies changed -> allowed (with token shape)!
	k, ok = MatchHeader("Cookie", "session=sess9f2K7pQxV3; role=admin; currency=EUR", "session=sess4tR8mWzL0c; role=admin; currency=EUR", opts)
	require.True(t, ok)
	require.Equal(t, KindCredentialHeader, k)
	k, ok = MatchHeader("Cookie", "JSESSIONID=A1B2C3D4E5F60718; csrftoken=K9mP2xR7vN4q; lang=en", "JSESSIONID=9F8E7D6C5B4A3210; csrftoken=L8nQ3yS6wM5r; lang=en", opts)
	require.True(t, ok)
	require.Equal(t, KindCredentialHeader, k)
}

// Class 5: Midnight dates count as dates (today only); otherwise
// same clock offset within 10s, <= 400 days, same sign; consistent plain-date TZ;
// numeric epoch short-replay guard.
func TestClass05_Rule5_StrictTimestampsAndMidnightDates(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
	opts := Options{RecordedAt: recAt, Now: now}

	// Midnight business date 24h apart on 24h-later nightly replay -> REFUSED!
	opts24h := Options{RecordedAt: recAt, Now: recAt.Add(24 * time.Hour)}
	require.False(t, MatchTimestamp("2027-07-04T00:00:00Z", "2027-07-05T00:00:00Z", opts24h))
	require.False(t, MatchTimestamp("1990-05-15T00:00:00Z", "1990-05-16T00:00:00Z", opts24h))

	// Midnight date that IS today on both sides -> PASS!
	require.True(t, MatchTimestamp("2026-12-23T00:00:00Z", "2026-12-24T00:00:00Z", opts))
	// Midnight date timezone checks: mismatched offsets refused; non-today
	// midnight refused; matching +05:30 and EST-local-today formatted as Z pass.
	require.False(t, MatchTimestamp("2026-12-23T00:00:00+05:30", "2026-12-24T00:00:00-08:00", opts))
	estMidnight := time.FixedZone("EST", -5*3600)
	require.False(t, MatchTimestamp("2026-12-21T00:00:00Z", "2026-12-22T00:00:00Z", Options{
		RecordedAt: time.Date(2026, 12, 23, 22, 0, 0, 0, estMidnight),
		Now:        time.Date(2026, 12, 24, 22, 0, 0, 0, estMidnight),
	}))
	require.True(t, MatchTimestamp("2026-12-23T00:00:00Z", "2026-12-24T00:00:00Z", Options{
		RecordedAt: time.Date(2026, 12, 23, 22, 0, 0, 0, estMidnight),
		Now:        time.Date(2026, 12, 24, 22, 0, 0, 0, estMidnight),
	}))
	require.True(t, MatchTimestamp("2026-12-23T00:00:00+05:30", "2026-12-24T00:00:00+05:30", Options{
		RecordedAt: time.Date(2026, 12, 22, 20, 0, 0, 0, time.UTC),
		Now:        time.Date(2026, 12, 23, 20, 0, 0, 0, time.UTC),
	}))

	// Birthdate on immediate replay (5s later, > 400 days) -> REFUSED!
	opts5s := Options{RecordedAt: recAt, Now: recAt.Add(5 * time.Second)}
	require.False(t, MatchTimestamp("1990-05-15T00:00:00Z", "1990-05-15T00:00:01Z", opts5s))

	// > 400 days cap -> REFUSED; <= 400 days (399d) -> PASS!
	require.False(t, MatchTimestamp(
		recAt.Add(401*24*time.Hour+time.Minute).Format(time.RFC3339),
		now.Add(401*24*time.Hour+time.Minute).Format(time.RFC3339),
		opts,
	))
	require.True(t, MatchTimestamp(
		recAt.Add(399*24*time.Hour+time.Minute).Format(time.RFC3339),
		now.Add(399*24*time.Hour+time.Minute+3*time.Second).Format(time.RFC3339),
		opts,
	))

	// Changed TTL (+5m vs +55m) and sign flip (-45m vs +45m, -4s vs +4s) -> REFUSED!
	require.False(t, MatchTimestamp("2026-12-23T10:05:00Z", "2026-12-24T02:55:00Z", opts))
	require.False(t, MatchTimestamp("2026-12-23T09:15:00Z", "2026-12-24T02:45:00Z", opts))
	require.False(t, MatchTimestamp("2026-12-23T09:59:56Z", "2026-12-24T02:00:04Z", opts))

	// Dual-timezone plain-date loophole (EST 22:00 vs 22:00:05 same local/UTC day) -> REFUSED!
	est := time.FixedZone("EST", -5*3600)
	estRec := time.Date(2026, 12, 23, 22, 0, 0, 0, est)
	estNow := estRec.Add(5 * time.Second)
	require.False(t, MatchTimestamp("2026-12-23", "2026-12-24", Options{RecordedAt: estRec, Now: estNow}))

	// 10-digit / 13-digit numeric IDs on short 3s replay -> REFUSED!
	shortOpts := Options{RecordedAt: time.Unix(1798020000, 0).UTC(), Now: time.Unix(1798020003, 0).UTC()}
	require.False(t, MatchTimestamp("1780000001", "1780000002", shortOpts))
	require.False(t, MatchTimestamp("1790000000042", "1790000000043", shortOpts))
	// Genuine near-clock Unix epoch on 3s replay -> PASS!
	require.True(t, MatchTimestamp("1798020000", "1798020003", shortOpts))
}

// Class 6: Prefixed/suffixed UUID v7 (same 65s prefix), UUID v1 (same
// MAC suffix), and braced {uuid} MUST PASS.
func TestClass06_T2_PrefixedUUIDv7v1AndBraced(t *testing.T) {
	opts := Options{}
	cases := []struct {
		name, rec, live string
	}{
		{"prefixed_uuid_v7_same_65s", "req-019b4a8c-1234-7abc-8def-111111111111", "req-019b4a8c-5678-7def-9abc-222222222222"},
		{"prefixed_uuid_v1_same_mac", "req-f47ac10b-58cc-11ef-8a12-0242ac120002", "req-a9d3e812-58cc-11ef-8a12-0242ac120002"},
		{"wrapped_path_uuid_v7", "user/019b4a8c-1234-7abc-8def-111111111111/avatar", "user/019b4a8c-5678-7def-9abc-222222222222/avatar"},
		{"braced_uuid_v4", "{550e8400-e29b-41d4-a716-446655440000}", "{661f9511-f3ac-42e5-b827-557766551111}"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			k, ok := MatchValue(tc.rec, tc.live, opts)
			require.True(t, ok, "expected %s to match", tc.name)
			require.Equal(t, KindPrefixedID, k)
		})
	}
}

// Class 7: Naive SQL/Python datetimes MUST PASS when RecordedAt is UTC
// and replay runs on a non-UTC timezone (e.g. IST +05:30 or PST -08:00).
func TestClass07_T2_NaiveDateTimeNonUTCHost(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+30*60)
	recAtUTC := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	nowIST := time.Date(2026, 12, 24, 7, 30, 0, 0, ist) // == 2026-12-24 02:00:00 UTC

	// Naive UTC datetimes on an IST host.
	require.True(t, MatchTimestamp(
		"2026-12-23 10:00:00.123456",
		"2026-12-24 02:00:00.654321",
		Options{RecordedAt: recAtUTC, Now: nowIST},
	))
	// Naive IST local datetimes on an IST host.
	require.True(t, MatchTimestamp(
		"2026-12-23 15:30:00.123456",
		"2026-12-24 07:30:00.654321",
		Options{RecordedAt: recAtUTC, Now: nowIST},
	))
}

// Class 8: All missing standard timestamp formats MUST PASS.
func TestClass08_T2_MissingTimestampFormats(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
	opts := Options{RecordedAt: recAt, Now: now}

	cases := []struct {
		name, rec, live string
	}{
		{"pg_timestamptz_short_offset", "2026-12-23 10:00:00.123456+00", "2026-12-24 02:00:00.654321+00"},
		{"python_str_datetime_utc", "2026-12-23 10:00:00.123456+00:00", "2026-12-24 02:00:00.654321+00:00"},
		{"naive_iso_t_localdatetime", "2026-12-23T10:00:00.123456", "2026-12-24T02:00:00.654321"},
		{"iso_no_colon_offset", "2026-12-23T15:30:00+0530", "2026-12-24T07:30:00+0530"},
		{"java_zoned_datetime", "2026-12-23T15:30:00.123+05:30[Asia/Kolkata]", "2026-12-24T07:30:00.456+05:30[Asia/Kolkata]"},
		{"go_time_string", "2026-12-23 10:00:00.123456 +0000 UTC", "2026-12-24 02:00:00.654321 +0000 UTC"},
		{"go_time_string_monotonic", "2026-12-23 10:00:00.123456 +0000 UTC m=+0.00123", "2026-12-24 02:00:00.654321 +0000 UTC m=+0.00456"},
		{"aws_x_amz_date", "20261223T100000Z", "20261224T020000Z"},
		{"rfc2822_single_digit_day", "Thu, 3 Dec 2026 10:00:00 +0000", "Fri, 4 Dec 2026 02:00:00 +0000"},
		{"js_date_to_string", "Wed Dec 23 2026 10:00:00 GMT+0000 (Coordinated Universal Time)", "Thu Dec 24 2026 02:00:00 GMT+0000 (Coordinated Universal Time)"},
		{"unix_int_vs_float", "1798020000", "1798077600.123"},
		{"unix_float_gt_9_frac_digits", "1798020000.1234567890", "1798077600.6543210987"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.True(t, MatchTimestamp(tc.rec, tc.live, opts), "expected %s (%q -> %q) to pass", tc.name, tc.rec, tc.live)
		})
	}
}

// Class 9: Long JWTs (> 256 chars) pass in credential/token fields when
// identity claims match, and are refused in free text or when identity differs.
func TestClass09_T2_LongJWTsInCredentialFields(t *testing.T) {
	longJWT1 := makeTestJWT(t, map[string]any{"sub": "u-42", "iss": "https://idp.example.com", "iat": 1700000000, "jti": "id-1"}, 256)
	longJWT2 := makeTestJWT(t, map[string]any{"sub": "u-42", "iss": "https://idp.example.com", "iat": 1700003600, "jti": "id-2"}, 256)
	longJWTDiffSub := makeTestJWT(t, map[string]any{"sub": "u-99", "iss": "https://idp.example.com", "iat": 1700003600, "jti": "id-3"}, 256)
	require.Greater(t, len(longJWT1), 300)

	// Allowed in credential field.
	k, ok := MatchFieldValue("access_token", longJWT1, longJWT2, Options{})
	require.True(t, ok)
	require.Equal(t, KindJWT, k)

	// Allowed in Authorization header.
	k, ok = MatchHeader("Authorization", "Bearer "+longJWT1, "Bearer "+longJWT2, Options{})
	require.True(t, ok)
	require.Equal(t, KindCredentialHeader, k)

	// Refused in free text (empty field name or non-credential field).
	_, ok = MatchValue(longJWT1, longJWT2, Options{})
	require.False(t, ok)
	_, ok = MatchFieldValue("notes", longJWT1, longJWT2, Options{})
	require.False(t, ok)

	// Refused when identity claim (sub) differs.
	_, ok = MatchFieldValue("access_token", longJWT1, longJWTDiffSub, Options{})
	require.False(t, ok)
}

// Class 10: Standard Base64 nonces/tokens with '+', '/', '=' pass in
// named token fields or ObservedChanging, and are refused in free text.
func TestClass10_T2_Base64Tokens(t *testing.T) {
	b1 := "9kP2xR7vN4qT8wB1cF5hJQ=="
	b2 := "8nQ3yS6wM5rU9xC2dG6jKA=="
	b3 := "K9mP2+R7vN4/T8wB1cF5hJ3zQ2wE4rT6yU8iO0pA1sD="
	b4 := "L8nQ3+S6wM5/U9xC2dG6jK4aR3xF5sU7zV9jP1qB2tE="

	k, ok := MatchFieldValue("nonce", b1, b2, Options{})
	require.True(t, ok)
	require.Equal(t, KindBase64Token, k)

	k, ok = MatchFieldValue("signature", b3, b4, Options{})
	require.True(t, ok)
	require.Equal(t, KindBase64Token, k)

	// Unpadded Base64 where only one side happened to contain '+'/'/' -> PASS!
	k, ok = MatchFieldValue("nonce", "K9mP2xR7vN4qT8wB1cF5hJ3z", "L8nQ3+S6wM5/U9xC2dG6jK4a", Options{})
	require.True(t, ok)
	require.Equal(t, KindBase64Token, k)

	// Refused in free text.
	_, ok = MatchValue(b1, b2, Options{})
	require.False(t, ok)
	_, ok = MatchValue(b3, b4, Options{})
	require.False(t, ok)
}

// Class 11: Tracing & correlation headers (b3, sentry-trace, datadog,
// cloud-trace-context, uber-trace-id, short x-request-id, Self=...;Root=1-...).
func TestClass11_T2_CorrelationAndTracingHeaders(t *testing.T) {
	opts := Options{}
	cases := []struct {
		name, hdr, rec, live string
	}{
		{"traceparent", "traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", "00-11112222333344445555666677778888-9999aaaabbbbcccc-01"},
		{"b3_single", "b3", "80f198ee56343ba864fe8b2a57d3eff7-e457b5a2e4d86bd1-1", "11a2b3c4d5e6f708192a3b4c5d6e7f80-a1b2c3d4e5f60718-1"},
		{"sentry_trace", "sentry-trace", "80f198ee56343ba864fe8b2a57d3eff7-e457b5a2e4d86bd1-1", "11a2b3c4d5e6f708192a3b4c5d6e7f80-a1b2c3d4e5f60718-1"},
		{"datadog_trace_id", "x-datadog-trace-id", "492837465918273645", "918273645192837465"},
		{"cloud_trace_context", "x-cloud-trace-context", "105445aa7843bc8bf206b12000100000/123456;o=1", "205445aa7843bc8bf206b12000100001/654321;o=1"},
		{"uber_trace_id", "uber-trace-id", "4bf92f3577b34da6:00f067aa0ba902b7:0:1", "9a8b7c6d5e4f3021:99a1bb22cc33dd44:0:1"},
		{"short_x_request_id", "x-request-id", "req-a8f3k2p9", "req-b7e4m1q2"},
		{"amzn_trace_self_root", "x-amzn-trace-id", "Self=1-6758b2a1-111122223333444455556666;Root=1-6758b2a1-abcdef0123456789abcdef01", "Self=1-6758b2a9-7777888899990000aaaabbbb;Root=1-6758b2a9-1234567890abcdef12345678"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			k, ok := MatchHeader(tc.hdr, tc.rec, tc.live, opts)
			require.True(t, ok, "expected %s (%s) to pass", tc.name, tc.hdr)
			require.NotEqual(t, KindNone, k)
		})
	}
}

// Class 12: Snowflake IDs pass ONLY by dynamic field name, never free text.
func TestClass12_T2_SnowflakeOnlyByFieldName(t *testing.T) {
	s1, s2 := "1871234567890123456", "1871234567890123999"

	k, ok := MatchFieldValue("snowflake_id", s1, s2, Options{})
	require.True(t, ok)
	require.Equal(t, KindSnowflake, k)

	k, ok = MatchFieldValue("request_id", s1, s2, Options{})
	require.True(t, ok)
	require.Equal(t, KindSnowflake, k)

	// Allowed via ObservedChanging even on a custom field name.
	k, ok = MatchValue(s1, s2, Options{FieldName: "event_seq", ObservedChanging: true})
	require.True(t, ok)
	require.Equal(t, KindSnowflake, k)

	// Refused in free text or business fields!
	_, ok = MatchValue(s1, s2, Options{})
	require.False(t, ok)
	_, ok = MatchFieldValue("account_number", s1, s2, Options{})
	require.False(t, ok)
	_, ok = MatchFieldValue("order_id", s1, s2, Options{})
	require.False(t, ok)
}

// Class 13: Wrapped NanoID / CUID / CUID2 / Stripe IDs pass ONLY by
// dynamic field name, never in free text or business entity fields.
func TestClass13_T2_WrappedNanoIDCUIDStripeOnlyByFieldName(t *testing.T) {
	cases := []struct {
		name, rec, live string
	}{
		{"wrapped_cuid2", "user/tz4a98xxat96iws9zmbrgj3a/avatar", "user/kp9m24bbcd87jxt1qnwsfk5b/avatar"},
		{"wrapped_nanoid", "files/V1StGXR8_Z5jdHi6B-myT/download", "files/K8PqM2W9_A4kcFj7C-nzR/download"},
		{"wrapped_stripe_pi", "payments/pi_3N8xK2LkdIwHu7ix0aB1cD2e/confirm", "payments/pi_9M4pL7QweJxKv2mz8cF6gH1r/confirm"},
		{"short_stripe_cus", "cus_NffrFeUfNV2Hib", "cus_P9kLm2QrST8Wxy"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			k, ok := MatchFieldValue("session_id", tc.rec, tc.live, Options{})
			require.True(t, ok, "expected %s to pass under dynamic field name", tc.name)
			require.Equal(t, KindOpaqueToken, k)

			// Allowed via ObservedChanging on custom field name.
			k, ok = MatchValue(tc.rec, tc.live, Options{FieldName: "custom_ref", ObservedChanging: true})
			require.True(t, ok, "expected %s to pass under ObservedChanging", tc.name)
			require.Equal(t, KindOpaqueToken, k)

			// Refused in free text and business fields!
			_, ok = MatchValue(tc.rec, tc.live, Options{})
			require.False(t, ok, "expected %s to be refused in free text", tc.name)
			_, ok = MatchFieldValue("customer_path", tc.rec, tc.live, Options{})
			require.False(t, ok, "expected %s to be refused in business field", tc.name)
		})
	}
}

// Class 14: X-Amz-Date, X-Amz-Security-Token, X-Csrf-Token,
// Sec-WebSocket-Key, X-Id-Token, X-Vault-Token + refusal diagnostics.
func TestClass14_T2_RotatingCredentialHandshakeHeadersAndRefusalMessage(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
	opts := Options{RecordedAt: recAt, Now: now}

	k, ok := MatchHeader("Date", "Wed, 23 Dec 2026 10:00:00 GMT", "Thu, 24 Dec 2026 02:00:00 GMT", opts)
	require.True(t, ok)
	require.Equal(t, KindTimestamp, k)

	k, ok = MatchHeader("X-Amz-Date", "20261223T100000Z", "20261224T020000Z", opts)
	require.True(t, ok)
	require.Equal(t, KindTimestamp, k)

	secTok1 := "IQoJb3JpZ2luX2VjEC0aCXVzLWVhc3QtMSJHMEUCIQ" + strings.Repeat("A+B/C1D2", 40) + "=="
	secTok2 := "IQoJb3JpZ2luX2VjEC0aCXVzLWVhc3QtMSJHMEUCIQ" + strings.Repeat("X+Y/Z9W8", 40) + "=="
	k, ok = MatchHeader("X-Amz-Security-Token", secTok1, secTok2, opts)
	require.True(t, ok)
	require.Equal(t, KindCredentialHeader, k)

	k, ok = MatchHeader("X-Csrf-Token", "9kP2xR7vN4qT8wB1cF5hJQ==", "8nQ3yS6wM5rU9xC2dG6jKA==", opts)
	require.True(t, ok)
	require.NotEqual(t, KindNone, k)

	k, ok = MatchHeader("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==", "MTIzNDU2Nzg5MDEyMzQ1Ng==", opts)
	require.True(t, ok)
	require.Equal(t, KindCorrelationHeader, k)

	k, ok = MatchHeader("X-Vault-Token", "hvs.CAESIJ1a2b3c4d5e6f7g8h9i0j", "hvs.CAESIK9z8y7x6w5v4u3t2s1r0q", opts)
	require.True(t, ok)
	require.Equal(t, KindCredentialHeader, k)

	// Refusal diagnostic names the field and how to mark it as changing.
	msg := RefusalMessage("body.order_code")
	require.Contains(t, msg, "body.order_code")
	require.Contains(t, msg, "keploy.yml")

	// Fast-path give-up guard: BOTH right below MaxJWTLen (16,001 B alpha-only
	// and 15,601 B digit-bearing, entering loops!) AND above MaxJWTLen (60 KiB)
	// must reject with bounded linear (non-quadratic) work, checked via a
	// box-independent same-run scaling ratio rather than a fixed wall-clock cap.
	medianDur := func(rec, live string) time.Duration {
		var durs [3]time.Duration
		for i := range durs {
			start := time.Now()
			_, matched := MatchValue(rec, live, Options{FieldName: "token", ObservedChanging: true})
			durs[i] = time.Since(start)
			require.False(t, matched)
		}
		if durs[0] > durs[1] {
			durs[0], durs[1] = durs[1], durs[0]
		}
		if durs[1] > durs[2] {
			durs[1], durs[2] = durs[2], durs[1]
		}
		if durs[0] > durs[1] {
			durs[0], durs[1] = durs[1], durs[0]
		}
		return durs[1]
	}
	var maxInCapDur time.Duration
	for _, tc := range []struct {
		unit, suf string
		reps      int
	}{
		{"a-", "-b", 4000},   // 16,001 B <= MaxJWTLen (alpha-only, enters loop)
		{"a1-", "-b1", 2600}, // 15,601 B <= MaxJWTLen (digit-bearing, enters loop)
	} {
		smallReps := tc.reps / 8
		smallRec := strings.Repeat(tc.unit, smallReps) + "x" + strings.Repeat(tc.suf, smallReps)
		smallLive := strings.Repeat(tc.unit, smallReps) + "y" + strings.Repeat(tc.suf, smallReps)
		bigRec := strings.Repeat(tc.unit, tc.reps) + "x" + strings.Repeat(tc.suf, tc.reps)
		bigLive := strings.Repeat(tc.unit, tc.reps) + "y" + strings.Repeat(tc.suf, tc.reps)
		smallDur := medianDur(smallRec, smallLive)
		bigDur := medianDur(bigRec, bigLive)
		if bigDur > maxInCapDur {
			maxInCapDur = bigDur
		}
		// 8x input length is ~8x for O(N) and ~64x for O(N^2); floor smallDur
		// to 100us to avoid clock-quantization noise on fast hosts.
		floorDur := smallDur
		if floorDur < 100*time.Microsecond {
			floorDur = 100 * time.Microsecond
		}
		require.Less(t, bigDur, floorDur*32, "8x larger input scaled super-linearly: small=%v big=%v", smallDur, bigDur)
	}
	// 60,001 B > MaxJWTLen must hit the early length cap and finish faster than
	// the 16 KiB in-cap inputs measured in the same run.
	overCapRec := strings.Repeat("a-", 15000) + "x" + strings.Repeat("-b", 15000)
	overCapLive := strings.Repeat("a-", 15000) + "y" + strings.Repeat("-b", 15000)
	overCapDur := medianDur(overCapRec, overCapLive)
	require.LessOrEqual(t, overCapDur, maxInCapDur+5*time.Millisecond, "over-MaxJWTLen input must give up early: overCap=%v inCap=%v", overCapDur, maxInCapDur)

	// Rule 4 regression: slash-separated URL paths (lowercase, TitleCase, and
	// >256 B wrapped git commit SHAs) MUST NOT match as KindBase64Token, while
	// genuine unpadded slash-only random Base64 tokens continue to match.
	require.False(t, IsBase64Token("orgs/acme/invoices/10042"))
	require.False(t, IsBase64Token("Orgs/Acme/Invoices/10042"))
	_, ok = MatchValue("orgs/acme/invoices/10042", "orgs/glob/receipts/20089", Options{FieldName: "token", ObservedChanging: true})
	require.False(t, ok)
	_, ok = MatchValue("Orgs/Acme/Invoices/10042", "Orgs/Glob/Receipts/20089", Options{FieldName: "token", ObservedChanging: true})
	require.False(t, ok)
	longCommitRec := "orgA/repo100/" + strings.Repeat("dirA/", 48) + "commit/4539a186be225441c7d92501c2216713d1f08225"
	longCommitLive := "orgB/repo200/" + strings.Repeat("dirB/", 48) + "commit/a8ef25c7e31234567890abcdef1234567890abcd"
	require.False(t, IsBase64Token(longCommitRec))
	_, ok = MatchValue(longCommitRec, longCommitLive, Options{FieldName: "token", ObservedChanging: true})
	require.False(t, ok)
	// Real unpadded slash-only Base64 tokens still match.
	b64SlashRec := "aB3dE6fG9hJ2/kL5mN8pQ1rS"
	b64SlashLive := "xY4zW7vU0tS3/qR6pO9nM2lK"
	require.True(t, IsBase64Token(b64SlashRec))
	k, ok = MatchValue(b64SlashRec, b64SlashLive, Options{FieldName: "token"})
	require.True(t, ok)
	require.Equal(t, KindBase64Token, k)

	// Memory bound regression: KnownSet must clone stored keys on insert so
	// zero-copy lowercase subslices never pin multi-MB mock bodies on the heap.
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	ks := NewKnownSet()
	for i := 0; i < 64; i++ {
		buf := make([]byte, 512*1024)
		for j := range buf {
			buf[j] = 'a'
		}
		id := fmt.Sprintf("550e8400-e29b-41d4-a716-%012x", i)
		copy(buf, `{"id":"`+id+`","blob":"`)
		ks.AddRecordedTokensFromText(fmt.Sprintf("mock-%d", i), string(buf))
	}
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&after)
	require.True(t, ks.ContainsAny("550e8400-e29b-41d4-a716-000000000007"))
	var retained int64
	if after.HeapAlloc > before.HeapAlloc {
		retained = int64(after.HeapAlloc - before.HeapAlloc)
	}
	// 64 * 512 KiB = 32 MiB of source buffers; cloning keys keeps retained heap well under 8 MiB.
	require.Less(t, retained, int64(8*1024*1024), "KnownSet pinned multi-MB body buffers on heap")
}
