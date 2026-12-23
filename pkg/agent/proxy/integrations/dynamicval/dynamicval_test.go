package dynamicval

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMatchValue_ClosedAllowlistAndRejections(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
	opts := Options{RecordedAt: recAt, Now: now}

	t.Run("accepts_closed_dynamic_classes", func(t *testing.T) {
		cases := []struct {
			name string
			rec  string
			live string
			want Kind
		}{
			{"uuid", "550e8400-e29b-41d4-a716-446655440000", "661f9511-f3ac-52e5-b827-557766551111", KindUUID},
			{"uuid_no_dash", "550e8400e29b41d4a716446655440000", "661f9511f3ac52e5b827557766551111", KindUUID},
			{"ulid", "01ARZ3NDEKTSV4RRFFQ69G5FAV", "01BX5ZZKBKACTAV9WEVGEMMVRZ", KindULID},
			{"objectid", "507f1f77bcf86cd799439011", "65a1b2c3d4e5f60718293a4b", KindObjectID},
			{"ksuid", "0ujtsYcgvSTl8PAuAdqWYSMnLOv", "27b9kZdhwTUm9QBvBerXZTNpMPw", KindKSUID},
			{"hex_16_span_id", "00f067aa0ba902b7", "99a1bb22cc33dd44", KindHexID},
			{"hex_20_nonce", "9f8e7d6c5b4a3210abcd", "1a2b3c4d5e6f7890ef12", KindHexID},
			{"prefixed_uuid", "req-550e8400-e29b-41d4-a716-446655440000", "req-661f9511-f3ac-52e5-b827-557766551111", KindPrefixedID},
			{"prefixed_objectid", "ord_507f1f77bcf86cd799439011", "ord_65a1b2c3d4e5f60718293a4b", KindPrefixedID},
			{"id_in_front_suffix", "550e8400-e29b-41d4-a716-446655440000.json", "661f9511-f3ac-52e5-b827-557766551111.json", KindPrefixedID},
			{"id_in_middle", "user/507f1f77bcf86cd799439011/avatar", "user/65a1b2c3d4e5f60718293a4b/avatar", KindPrefixedID},
			{"opaque_token", "K9mP2xR7vN4qT8wB1cF5hJ3z", "L8nQ3yS6wM5rU9xC2dG6jK4a", KindOpaqueToken},
			{"rfc3339_near_clocks", "2026-12-23T10:00:05Z", "2026-12-24T02:00:05Z", KindTimestamp},
			{"rfc3339_expires_in_24h", "2026-12-24T10:00:00Z", "2026-12-25T02:00:03Z", KindTimestamp},
			{"rfc3339_since_30_days", "2026-11-23T10:00:00Z", "2026-11-24T01:59:58Z", KindTimestamp},
			{"naive_sql_python_datetime", "2026-12-23 10:00:00.123456", "2026-12-24 02:00:02.654321", KindTimestamp},
			{"naive_sql_expires_in_24h", "2026-12-24 10:00:00", "2026-12-25 02:00:02", KindTimestamp},
			{"plain_date_today_both_sides", "2026-12-23", "2026-12-24", KindTimestamp},
			{"unix_sec_near_clocks", "1798020000", "1798077600", KindTimestamp},
			{"unix_ms_near_clocks", "1798020000000", "1798077600000", KindTimestamp},
			{"unix_us_near_clocks", "1798020000123456", "1798077600654321", KindTimestamp},
			{"unix_ns_near_clocks", "1798020000123456789", "1798077600987654321", KindTimestamp},
			{"unix_float_python_time", "1798020000.123456", "1798077600.654321", KindTimestamp},
			{"unix_sec_expires_in_24h", "1798106400", "1798164002", KindTimestamp},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, ok := MatchValue(tc.rec, tc.live, opts)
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
			// Required 02:28 refusal cases:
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
			// Additional guards:
			{"plain_string", "book", "pen", opts},
			{"plain_slug", "order-payment-pending", "order-payment-cancelled", opts},
			{"static_past_date", "2025-01-01T00:00:00Z", "2025-06-01T00:00:00Z", opts},
			{"changed_ttl_24h_to_48h", "2026-12-24T10:00:00Z", "2026-12-26T02:00:00Z", opts},
			{"changed_ttl_5m_to_55m", "2026-12-23T10:05:00Z", "2026-12-24T02:55:00Z", opts},
			{"changed_ttl_15m_to_45m", "2026-12-23T10:15:00Z", "2026-12-24T02:45:00Z", opts},
			{"clock_offset_sign_flip_plus30m_to_minus30m", "2026-12-23T10:30:00Z", "2026-12-24T01:30:00Z", opts},
			{"clock_offset_outside_30s_window", "2026-12-23T10:00:00Z", "2026-12-24T02:00:45Z", opts},
			{"plain_date_not_today", "2026-12-22", "2026-12-23", opts},
			{"missing_recorded_anchor", "2026-12-23T10:00:05Z", "2026-12-24T02:00:05Z", Options{Now: now}},
			{"phone_number_even_when_replay_1s_later", "1234567890", "1234567891", Options{RecordedAt: recAt, Now: recAt.Add(time.Second)}},
			{"short_token_under_20", "Ab9xK2mP7qR4zT1w", "Xy7zQ3nL8vB2mN9p", opts},
			{"different_prefix", "ord_507f1f77bcf86cd799439011", "inv_65a1b2c3d4e5f60718293a4b", opts},
			{"different_suffix", "550e8400-e29b-41d4-a716-446655440000.json", "661f9511-f3ac-52e5-b827-557766551111.xml", opts},
			{"different_middle_wrapper", "user/507f1f77bcf86cd799439011/avatar", "admin/65a1b2c3d4e5f60718293a4b/avatar", opts},
			{"mismatched_classes", "550e8400-e29b-41d4-a716-446655440000", "507f1f77bcf86cd799439011", opts},
			{
				"token_seen_in_clear_earlier",
				"K9mP2xR7vN4qT8wB1cF5hJ3z",
				"L8nQ3yS6wM5rU9xC2dG6jK4a",
				Options{
					RecordedAt: recAt,
					Now:        now,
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

	t.Run("headers_correlation_date_and_credentials", func(t *testing.T) {
		k, ok := MatchHeader("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", "00-11112222333344445555666677778888-9999aaaabbbbcccc-01", opts)
		require.True(t, ok)
		require.Equal(t, KindCorrelationHeader, k)

		k, ok = MatchHeader("Date", "Wed, 23 Dec 2026 10:00:00 GMT", "Thu, 24 Dec 2026 02:00:00 GMT", opts)
		require.True(t, ok)
		require.Equal(t, KindTimestamp, k)

		_, ok = MatchHeader("X-Custom-Tenant", "acme", "globex", opts)
		require.False(t, ok)

		require.True(t, IsCredentialHeader("Authorization"))
		require.True(t, IsCredentialHeader("x-api-key"))
		require.False(t, IsCredentialHeader("Content-Type"))
	})
}
