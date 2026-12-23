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
			{"ulid", "01ARZ3NDEKTSV4RRFFQ69G5FAV", "01BX5ZZKBKACTAV9WEVGEMMVRZ", KindULID},
			{"objectid", "507f1f77bcf86cd799439011", "65a1b2c3d4e5f60718293a4b", KindObjectID},
			{"ksuid", "0ujtsYcgvSTl8PAuAdqWYSMnLOv", "27b9kZdhwTUm9QBvBerXZTNpMPw", KindKSUID},
			{"prefixed_uuid", "req-550e8400-e29b-41d4-a716-446655440000", "req-661f9511-f3ac-52e5-b827-557766551111", KindPrefixedID},
			{"prefixed_objectid", "ord_507f1f77bcf86cd799439011", "ord_65a1b2c3d4e5f60718293a4b", KindPrefixedID},
			{"opaque_token", "K9mP2xR7vN4qT8wB1cF5hJ3z", "L8nQ3yS6wM5rU9xC2dG6jK4a", KindOpaqueToken},
			{"rfc3339_near_clocks", "2026-12-23T10:00:05Z", "2026-12-24T02:00:05Z", KindTimestamp},
			{"unix_sec_near_clocks", "1798020000", "1798077600", KindTimestamp},
			{"unix_ms_near_clocks", "1798020000000", "1798077600000", KindTimestamp},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, ok := MatchValue(tc.rec, tc.live, opts)
				require.True(t, ok)
				require.Equal(t, tc.want, got)
			})
		}
	})

	t.Run("rejects_business_values_plain_10_digit_numbers_short_tokens_and_clear_data", func(t *testing.T) {
		rejectCases := []struct {
			name string
			rec  string
			live string
			o    Options
		}{
			{"plain_string", "book", "pen", opts},
			{"plain_number", "100", "200", opts},
			{"plain_slug", "order-payment-pending", "order-payment-cancelled", opts},
			{"plain_10_digit_number", "1234567890", "1234567891", opts},
			{"static_past_date", "2025-01-01T00:00:00Z", "2025-06-01T00:00:00Z", opts},
			{"missing_recorded_anchor", "2026-12-23T10:00:05Z", "2026-12-24T02:00:05Z", Options{Now: now}},
			{"short_token_under_20", "Ab9xK2mP7qR4zT1w", "Xy7zQ3nL8vB2mN9p", opts},
			{"different_prefix", "ord_507f1f77bcf86cd799439011", "inv_65a1b2c3d4e5f60718293a4b", opts},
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
				require.False(t, ok, "must reject %s", tc.name)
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
