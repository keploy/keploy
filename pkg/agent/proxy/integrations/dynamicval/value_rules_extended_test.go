package dynamicval

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNumericCodesRule(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	baseOpts := Options{RecordedAt: recAt, Now: now}

	positive := []struct {
		name  string
		field string
		rec   string
		live  string
	}{
		{"otp_6", "otp", "483920", "128374"},
		{"code_6", "code", "483920", "128374"},
		{"pin_4", "pin", "1234", "9876"},
		{"passcode_8", "passcode", "48392012", "91827364"},
		{"token_6", "token", "483920", "739104"},
		{"verification_code_6", "verification_code", "551920", "884102"},
		{"verification_6", "verification", "551920", "884102"},
		{"verify_6", "verify", "551920", "884102"},
		{"nonce_8", "nonce", "10293847", "84736251"},
		{"stan_6", "stan", "004821", "009134"},
		{"trace_6", "trace", "612904", "398120"},
		{"key_otp_phone", "otp:+919800000001", "483920", "128374"},
		{"key_otp_email", "OTP:alice@example.com", "483920", "128374"},
		{"key_auth_pin_id", "auth:pin:42", "1234", "9876"},
		{"key_mfa_uuid", "mfa:verification_code:550e8400-e29b-41d4-a716-446655440001", "551920", "884102"},
		{"camel_sms_code", "smsCode", "483920", "128374"},
		{"nested_array_otp", "items[0].otp", "483920", "128374"},
		{"country_parent_verification_code", "country.verification_code", "551920", "884102"},
	}
	for _, tc := range positive {
		t.Run("pos/"+tc.name, func(t *testing.T) {
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, baseOpts)
			require.Equal(t, VerdictUnclear, v, "field=%q %q vs %q: msg=%q", tc.field, tc.rec, tc.live, msg)
		})
	}

	negative := []struct {
		name  string
		field string
		rec   string
		live  string
	}{
		{"country_code_2", "country_code", "91", "44"},
		{"country_code_4", "country_code", "0091", "0044"},
		{"countryCode_camel", "countryCode", "0091", "0044"},
		{"country_code_kebab", "country-code", "0091", "0044"},
		{"country_code_dot", "country.code", "0091", "0044"},
		{"country_code_colon", "country:code", "0091", "0044"},
		{"country_code_colon_id", "country:code:42", "0091", "0044"},
		{"currency_code_3", "currency_code", "840", "978"},
		{"currency_code_4", "currency_code", "0840", "0978"},
		{"product_code", "product_code", "100201", "100202"},
		{"status_code", "status_code", "2001", "4004"},
		{"order_status_code", "order.status_code", "2001", "4004"},
		{"http_status_code", "httpStatusCode", "2001", "4004"},
		{"error_code", "error_code", "5001", "5002"},
		{"zip_code", "zip_code", "94107", "10001"},
		{"postal_code", "postal_code", "560001", "110001"},
		{"area_code", "area_code", "4151", "2121"},
		{"promo_code", "promo_code", "102030", "998877"},
		{"coupon_code", "coupon_code", "102030", "998877"},
		{"discount_code", "discount_code", "102030", "998877"},
		{"otp_diff_len", "otp", "483920", "12837"},
		{"otp_too_short", "otp", "123", "456"},
		{"otp_too_long", "otp", "123456789", "987654321"},
		{"unrelated_amount", "amount", "483920", "128374"},
		{"stored_entity_token", "payment_token", "483920", "128374"},
	}
	for _, tc := range negative {
		t.Run("neg/"+tc.name, func(t *testing.T) {
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, baseOpts)
			require.Equal(t, VerdictDifferent, v, "field=%q %q vs %q: msg=%q", tc.field, tc.rec, tc.live, msg)
		})
	}

	t.Run("known_otp_stays_different", func(t *testing.T) {
		opts := baseOpts
		opts.IsKnownValue = func(v string) bool { return v == "483920" }
		v, _, _ := MatchFieldValueVerdict("otp", "483920", "128374", opts)
		require.Equal(t, VerdictDifferent, v)
	})

	t.Run("repeated_clear_count_stays_different", func(t *testing.T) {
		opts := baseOpts
		opts.RecClearCount = func(v string) int { return 2 }
		v, _, _ := MatchFieldValueVerdict("otp", "483920", "128374", opts)
		require.Equal(t, VerdictDifferent, v)
	})
}

func TestSignedNumbersRule(t *testing.T) {
	recAt := time.UnixMilli(1766554800123).UTC()
	now := time.UnixMilli(1766641200456).UTC()
	baseOpts := Options{RecordedAt: recAt, Now: now}

	t.Run("negative_epoch_timestamp_app_minted", func(t *testing.T) {
		v, k, msg := MatchFieldValueVerdict("score", "-1766554800123", "-1766641200456", baseOpts)
		require.Equal(t, VerdictAppMinted, v, "msg=%q", msg)
		require.Equal(t, KindTimestamp, k)

		k2, ok := MatchFieldValue("score", "-1766554800123", "-1766641200456", baseOpts)
		require.True(t, ok)
		require.Equal(t, KindTimestamp, k2)
	})

	t.Run("positive_sign_epoch_timestamp_app_minted", func(t *testing.T) {
		v, k, msg := MatchFieldValueVerdict("score", "+1766554800123", "+1766641200456", baseOpts)
		require.Equal(t, VerdictAppMinted, v, "msg=%q", msg)
		require.Equal(t, KindTimestamp, k)
	})

	t.Run("negative_epoch_off_clock_unclear", func(t *testing.T) {
		opts := Options{
			RecordedAt: recAt.Add(-30 * time.Second),
			Now:        now.Add(-5 * time.Second),
		}
		v, _, msg := MatchFieldValueVerdict("score", "-1766554800123", "-1766641200456", opts)
		require.Equal(t, VerdictUnclear, v, "msg=%q", msg)
	})

	signedRandoms := []struct {
		name string
		rec  string
		live string
	}{
		{"neg_vs_pos_19", "-4827364827364827364", "1928374655647382910"},
		{"pos_vs_neg_19", "1928374655647382910", "-4827364827364827364"},
		{"neg_vs_neg_19", "-4827364827364827364", "-1928374655647382910"},
		{"neg_vs_pos_15", "-482736482736482", "192837465564738"},
		{"plus_vs_minus_19", "+4827364827364827364", "-1928374655647382910"},
	}
	for _, tc := range signedRandoms {
		t.Run("random/"+tc.name, func(t *testing.T) {
			v, _, msg := MatchFieldValueVerdict("arg", tc.rec, tc.live, baseOpts)
			require.Equal(t, VerdictUnclear, v, "msg=%q", msg)
		})
	}

	negative := []struct {
		name  string
		field string
		rec   string
		live  string
	}{
		{"amount_neg_neg", "amount", "-100", "-250"},
		{"balance_neg_pos", "balance", "-100", "250"},
		{"delta_6_digits", "delta", "-123456", "-654321"},
		{"mixed_19_and_short", "arg", "-4827364827364827364", "-100"},
	}
	for _, tc := range negative {
		t.Run("neg/"+tc.name, func(t *testing.T) {
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, baseOpts)
			require.Equal(t, VerdictDifferent, v, "msg=%q", msg)
		})
	}

	t.Run("known_signed_stays_different", func(t *testing.T) {
		opts := baseOpts
		opts.IsKnownValue = func(v string) bool {
			return v == "-1766554800123" || v == "-4827364827364827364"
		}
		v1, _, _ := MatchFieldValueVerdict("score", "-1766554800123", "-1766641200456", opts)
		require.Equal(t, VerdictDifferent, v1)
		v2, _, _ := MatchFieldValueVerdict("arg", "-4827364827364827364", "1928374655647382910", opts)
		require.Equal(t, VerdictDifferent, v2)
	})
}

func TestMeasuredNumbersRule(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	baseOpts := Options{RecordedAt: recAt, Now: now}

	positive := []struct {
		field string
		rec   string
		live  string
	}{
		{"durationMs", "12", "47"},
		{"duration_ms", "12", "47"},
		{"duration", "12", "47"},
		{"elapsed", "5", "19"},
		{"elapsed_ms", "5", "19"},
		{"latency", "8", "23"},
		{"latency_ms", "8", "23"},
		{"took", "3", "14"},
		{"took_ms", "3", "14"},
		{"rtt", "123", "456"},
		{"rtt_us", "123", "456"},
		{"rttUs", "123", "456"},
		{"rttMicros", "123", "456"},
		{"uptime", "3601", "3720"},
		{"rss", "183456", "192104"},
		{"elapsedMillis", "42", "99"},
		{"latencyNanos", "120400", "410900"},
		{"duration_ns", "120400", "410900"},
		{"request.duration_ms", "12.34", "47.89"},
	}
	for _, tc := range positive {
		t.Run("pos/"+tc.field, func(t *testing.T) {
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, baseOpts)
			require.Equal(t, VerdictUnclear, v, "field=%q msg=%q", tc.field, msg)
		})
	}

	negative := []struct {
		field string
		rec   string
		live  string
	}{
		{"timeout_ms", "5000", "10000"},
		{"timeoutMs", "5000", "10000"},
		{"price_ms", "12", "47"},
		{"retries", "3", "5"},
		{"amount", "12", "47"},
		{"max_duration_limit", "12", "47"},
	}
	for _, tc := range negative {
		t.Run("neg/"+tc.field, func(t *testing.T) {
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, baseOpts)
			require.Equal(t, VerdictDifferent, v, "field=%q msg=%q", tc.field, msg)
		})
	}

	t.Run("known_measured_stays_different", func(t *testing.T) {
		opts := baseOpts
		opts.IsKnownValue = func(v string) bool { return v == "12" }
		v, _, _ := MatchFieldValueVerdict("duration_ms", "12", "47", opts)
		require.Equal(t, VerdictDifferent, v)
	})
}

func TestDateArrayHelper(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 15, 30, 123000000, time.UTC)
	now := time.Date(2026, 12, 25, 11, 16, 31, 456000000, time.UTC)
	baseOpts := Options{RecordedAt: recAt, Now: now, FieldName: "createdAt"}

	s3, ok := FormatDateArray([]any{2026, 12, 24})
	require.True(t, ok)
	require.Equal(t, "2026-12-24", s3)

	s5, ok := FormatDateArray([]any{int64(2026), int32(12), uint(24), uint64(10), float64(15)})
	require.True(t, ok)
	require.Equal(t, "2026-12-24T10:15:00.000000000", s5)

	s7, ok := FormatDateArray([]any{
		json.Number("2026"), json.Number("12"), json.Number("24"),
		json.Number("10"), json.Number("15"), json.Number("30"), json.Number("123000000"),
	})
	require.True(t, ok)
	require.Equal(t, "2026-12-24T10:15:30.123000000", s7)

	// Leap year 2024 Feb 29 is valid; 2026 Feb 29 is invalid.
	_, okLeap := FormatDateArray([]any{2024, 2, 29})
	require.True(t, okLeap)
	_, okNonLeap := FormatDateArray([]any{2026, 2, 29})
	require.False(t, okNonLeap)

	t.Run("7_vs_7", func(t *testing.T) {
		v, k, msg, matched := MatchDateArrayVerdict(
			[]any{2026, 12, 24, 10, 15, 30, 123000000},
			[]any{2026, 12, 25, 11, 16, 31, 456000000},
			baseOpts,
		)
		require.True(t, matched)
		require.Equal(t, VerdictAppMinted, v, "msg=%q", msg)
		require.Equal(t, KindTimestamp, k)
	})

	t.Run("5_vs_7", func(t *testing.T) {
		v, _, msg, matched := MatchDateArrayVerdict(
			[]any{2026, 12, 24, 10, 15},
			[]any{2026, 12, 25, 11, 16, 31, 456000000},
			baseOpts,
		)
		require.True(t, matched)
		require.NotEqual(t, VerdictDifferent, v, "msg=%q", msg)
	})

	t.Run("6_vs_5", func(t *testing.T) {
		v, _, msg, matched := MatchDateArrayVerdict(
			[]any{2026, 12, 24, 10, 15, 30},
			[]any{2026, 12, 25, 11, 16},
			baseOpts,
		)
		require.True(t, matched)
		require.NotEqual(t, VerdictDifferent, v, "msg=%q", msg)
	})

	t.Run("3_vs_3_local_date", func(t *testing.T) {
		v, k, msg, matched := MatchDateArrayVerdict(
			[]any{2026, 12, 24},
			[]any{2026, 12, 25},
			baseOpts,
		)
		require.True(t, matched)
		require.Equal(t, VerdictAppMinted, v, "msg=%q", msg)
		require.Equal(t, KindTimestamp, k)
	})

	t.Run("3_vs_7", func(t *testing.T) {
		v, _, msg, matched := MatchDateArrayVerdict(
			[]any{2026, 12, 24},
			[]any{2026, 12, 25, 11, 16, 31, 456000000},
			baseOpts,
		)
		require.True(t, matched)
		require.NotEqual(t, VerdictDifferent, v, "msg=%q", msg)
	})

	t.Run("equal_after_zero_pad", func(t *testing.T) {
		v, k, msg, matched := MatchDateArrayVerdict(
			[]any{2026, 12, 24, 10, 15},
			[]any{2026, 12, 24, 10, 15, 0, 0},
			baseOpts,
		)
		require.True(t, matched)
		require.Equal(t, VerdictAppMinted, v, "msg=%q", msg)
		require.Equal(t, KindTimestamp, k)
	})

	t.Run("json_string_integration", func(t *testing.T) {
		v, _, msg := MatchFieldValueVerdict(
			"payload",
			`{"createdAt":[2026,12,24,10,15]}`,
			`{"createdAt":[2026,12,25,11,16,31,456000000]}`,
			baseOpts,
		)
		require.NotEqual(t, VerdictDifferent, v, "msg=%q", msg)

		vBad, _, _ := MatchFieldValueVerdict(
			"payload",
			`{"nums":[2026,12,99]}`,
			`{"nums":[2026,12,25]}`,
			baseOpts,
		)
		require.Equal(t, VerdictDifferent, vBad)
	})

	invalidCases := []struct {
		name string
		rec  []any
		live []any
	}{
		{"invalid_day_99", []any{2026, 12, 99}, []any{2026, 12, 25}},
		{"invalid_feb_29_2026", []any{2026, 2, 29}, []any{2026, 2, 28}},
		{"invalid_month_13", []any{2026, 13, 10}, []any{2026, 12, 10}},
		{"year_lt_1970", []any{1969, 12, 31}, []any{2026, 12, 24}},
		{"year_gt_2100", []any{2101, 1, 1}, []any{2026, 12, 24}},
		{"only_2_ints", []any{2026, 12}, []any{2026, 12}},
		{"year_1_out_of_range", []any{1, 2, 3, 4}, []any{1, 2, 3, 5}},
		{"8_ints", []any{2026, 12, 24, 10, 15, 30, 0, 1}, []any{2026, 12, 25, 10, 15, 30, 0, 1}},
		{"invalid_hour_24", []any{2026, 12, 24, 24, 0}, []any{2026, 12, 25, 10, 0}},
		{"invalid_min_60", []any{2026, 12, 24, 10, 60}, []any{2026, 12, 25, 10, 0}},
		{"invalid_sec_60", []any{2026, 12, 24, 10, 15, 60}, []any{2026, 12, 25, 10, 15, 0}},
		{"invalid_nsec", []any{2026, 12, 24, 10, 15, 30, 1000000000}, []any{2026, 12, 25, 10, 15, 30, 0}},
		{"bool_elem", []any{2026, true, 24}, []any{2026, 12, 25}},
		{"string_elem", []any{"2026", "12", "24"}, []any{2026, 12, 25}},
		{"fractional_float", []any{2026.5, 12.0, 24.0}, []any{2026.0, 12.0, 25.0}},
		{"nan_float", []any{math.NaN(), 12.0, 24.0}, []any{2026.0, 12.0, 25.0}},
		{"inf_float", []any{math.Inf(1), 12.0, 24.0}, []any{2026.0, 12.0, 25.0}},
		{"fractional_json_number", []any{json.Number("2026.5"), json.Number("12"), json.Number("24")}, []any{2026, 12, 25}},
	}
	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			v, _, _, matched := MatchDateArrayVerdict(tc.rec, tc.live, baseOpts)
			require.False(t, matched)
			require.Equal(t, VerdictDifferent, v)
		})
	}
}

func TestInboundPairsAndKnownSet(t *testing.T) {
	recUUID := "550e8400-e29b-41d4-a716-446655440001"
	sentUUID := "7c9e6679-7425-40de-944b-e07fc1f90ae1"
	otherUUID := "99999999-9999-4999-8999-999999999999"

	ks := NewKnownSet()
	ks.AddInbound(recUUID)
	ks.AddInbound(sentUUID)
	ks.AddInboundPair(recUUID, sentUUID)
	// Shared-prefix UUID pair to verify delimiter backoff in composite values.
	ks.AddInbound("550e8400-e29b-41d4-a716-446655440001")
	ks.AddInbound("550e8400-e29b-41d4-a716-446655440002")
	ks.AddInboundPair("550e8400-e29b-41d4-a716-446655440001", "550e8400-e29b-41d4-a716-446655440002")

	// Check mutable lookup before Freeze.
	require.True(t, ks.HasInboundPair(recUUID, sentUUID))
	require.False(t, ks.HasInboundPair(sentUUID, recUUID))
	require.False(t, ks.HasInboundPair(recUUID, otherUUID))

	// Check Freeze and MergeOutsideFrom preservation.
	ks.Freeze()
	require.True(t, ks.HasInboundPair(recUUID, sentUUID))
	require.True(t, ks.HasInboundPair("550E8400-E29B-41D4-A716-446655440001", "7C9E6679-7425-40DE-944B-E07FC1F90AE1"))
	require.True(t, ks.HasInboundPair("550e8400e29b41d4a716446655440001", "7c9e6679742540de944be07fc1f90ae1"))
	require.False(t, ks.HasInboundPair(sentUUID, recUUID))
	require.False(t, ks.HasInboundPair(recUUID, otherUUID))

	merged := NewKnownSet()
	merged.MergeOutsideFrom(ks)
	merged.Freeze()
	require.True(t, merged.HasInboundPair(recUUID, sentUUID))
	require.False(t, merged.HasInboundPair(recUUID, otherUUID))

	opts := Options{
		IsKnownValue:  merged.FromOutside,
		IsInboundPair: merged.HasInboundPair,
	}

	// Direct pair and composites pass as VerdictAppMinted, KindID.
	for _, tc := range []struct {
		name string
		rec  string
		live string
	}{
		{"bare", recUUID, sentUUID},
		{"redis_key", "order:" + recUUID, "order:" + sentUUID},
		{"url_path", "/api/orders/" + recUUID, "/api/orders/" + sentUUID},
		{"shared_prefix_composite", "order:550e8400-e29b-41d4-a716-446655440001", "order:550e8400-e29b-41d4-a716-446655440002"},
		{"repeated_segment", "/orders/" + recUUID + "/copy/" + recUUID, "/orders/" + sentUUID + "/copy/" + sentUUID},
	} {
		t.Run("pos/"+tc.name, func(t *testing.T) {
			v, k, msg := MatchFieldValueVerdict("key", tc.rec, tc.live, opts)
			require.Equal(t, VerdictAppMinted, v, "msg=%q", msg)
			require.Equal(t, KindID, k)
		})
	}

	// JSON containing BOTH the templatized inbound pair AND an app-minted UUID.
	t.Run("json_with_inbound_pair_and_app_uuid", func(t *testing.T) {
		v, _, msg := MatchFieldValueVerdict(
			"body",
			`{"orderId":"`+recUUID+`","traceId":"11111111-1111-4111-8111-111111111111"}`,
			`{"orderId":"`+sentUUID+`","traceId":"22222222-2222-4222-8222-222222222222"}`,
			opts,
		)
		require.NotEqual(t, VerdictDifferent, v, "msg=%q", msg)
	})

	// Composite with extra unrelated diff does NOT match IsInboundPairMatch.
	t.Run("neg/composite_extra_diff_not_inbound_pair", func(t *testing.T) {
		require.False(t, opts.IsInboundPairMatch("order:"+recUUID+":alice", "order:"+sentUUID+":bob"))
		_, ok := MatchFieldValue("key", "order:"+recUUID+":alice", "order:"+sentUUID+":bob", opts)
		require.False(t, ok)
	})

	// Unrelated second ID, reversed pair, and composite with extra known ID stay VerdictDifferent.
	for _, tc := range []struct {
		name string
		rec  string
		live string
	}{
		{"unrelated_bare", recUUID, otherUUID},
		{"unrelated_composite", "order:" + recUUID, "order:" + otherUUID},
		{"reversed_bare", sentUUID, recUUID},
		{"composite_extra_known_diff", "order:" + recUUID + ":" + recUUID, "order:" + sentUUID + ":" + otherUUID},
		{"json_unrelated_extra_id", `{"orderId":"` + recUUID + `","extra":"` + recUUID + `"}`, `{"orderId":"` + sentUUID + `","extra":"` + otherUUID + `"}`},
	} {
		t.Run("neg/"+tc.name, func(t *testing.T) {
			v, _, msg := MatchFieldValueVerdict("key", tc.rec, tc.live, opts)
			require.Equal(t, VerdictDifferent, v, "msg=%q", msg)
		})
	}
}

func TestCompactDateHourClockRule(t *testing.T) {
	recUTC := time.Date(2026, 12, 23, 10, 25, 0, 0, time.UTC)
	nowUTC := time.Date(2026, 12, 25, 11, 40, 0, 0, time.UTC)
	utcOpts := Options{RecordedAt: recUTC, Now: nowUTC}

	t.Run("utc_current_hour_column", func(t *testing.T) {
		v, k, msg := MatchFieldValueVerdict("hour_bucket", "2026122310", "2026122511", utcOpts)
		require.Equal(t, VerdictAppMinted, v, "msg=%q", msg)
		require.Equal(t, KindTimestamp, k)
		require.True(t, MatchTimestamp("2026122310", "2026122511", utcOpts))
		require.True(t, SameClockDistance("2026122310", "2026122511", utcOpts))
	})

	t.Run("utc_same_offset_prev_day_hour", func(t *testing.T) {
		// -24h offset (outside any UTC offset -12..+14h): same hour offset -> VerdictUnclear.
		v, _, msg := MatchFieldValueVerdict("hour_bucket", "2026122210", "2026122411", utcOpts)
		require.Equal(t, VerdictUnclear, v, "msg=%q", msg)
		require.True(t, SameClockDistance("2026122210", "2026122411", utcOpts))
	})

	t.Run("ist_timezone", func(t *testing.T) {
		// 05:00Z = 10:30 IST (+05:30); 06:00Z = 11:30 IST (+05:30).
		istOpts := Options{
			RecordedAt: time.Date(2026, 12, 23, 5, 0, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 25, 6, 0, 0, 0, time.UTC),
		}
		v, k, msg := MatchFieldValueVerdict("slot", "2026122310", "2026122511", istOpts)
		require.Equal(t, VerdictAppMinted, v, "msg=%q", msg)
		require.Equal(t, KindTimestamp, k)
		require.True(t, SameClockDistance("2026122310", "2026122511", istOpts))
	})

	t.Run("la_timezone", func(t *testing.T) {
		// 18:15Z = 10:15 PST (-08:00); 19:45Z = 11:45 PST (-08:00).
		laOpts := Options{
			RecordedAt: time.Date(2026, 12, 23, 18, 15, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 25, 19, 45, 0, 0, time.UTC),
		}
		v, k, msg := MatchFieldValueVerdict("slot", "2026122310", "2026122511", laOpts)
		require.Equal(t, VerdictAppMinted, v, "msg=%q", msg)
		require.Equal(t, KindTimestamp, k)
		require.True(t, SameClockDistance("2026122310", "2026122511", laOpts))
	})

	t.Run("embedded_key_templates", func(t *testing.T) {
		for _, pair := range [][2]string{
			{"stats_2026122310", "stats_2026122511"},
			{"bucket:2026122310", "bucket:2026122511"},
		} {
			v, _, msg := MatchFieldValueVerdict("key", pair[0], pair[1], utcOpts)
			require.Equal(t, VerdictUnclear, v, "%q vs %q: msg=%q", pair[0], pair[1], msg)
		}
	})

	negCases := []struct {
		name  string
		field string
		rec   string
		live  string
		opts  Options
	}{
		{"invalid_day_99", "hour_bucket", "2026129910", "2026122511", utcOpts},
		{"invalid_hour_25", "hour_bucket", "2026122325", "2026122511", utcOpts},
		{"old_2020_hours", "hour_bucket", "2020010110", "2020010211", utcOpts},
		{"unrelated_10_digits", "hour_bucket", "1234567890", "9876543210", utcOpts},
		{"non_calendar_amount", "amount", "2026122310", "2026122511", utcOpts},
		{"mismatched_hour_offset", "hour_bucket", "2026122310", "2026122511", Options{
			RecordedAt: time.Date(2026, 12, 23, 14, 0, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC),
		}},
		{"same_clock_hour", "hour_bucket", "2026122310", "2026122511", Options{
			RecordedAt: time.Date(2026, 12, 25, 11, 10, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 25, 11, 20, 0, 0, time.UTC),
		}},
	}
	for _, tc := range negCases {
		t.Run("neg/"+tc.name, func(t *testing.T) {
			o := tc.opts
			o.FieldName = tc.field
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, tc.opts)
			require.Equal(t, VerdictDifferent, v, "msg=%q", msg)
			require.False(t, MatchTimestamp(tc.rec, tc.live, o))
		})
	}

	t.Run("neg/zero_recorded_at_match_timestamp_false", func(t *testing.T) {
		require.False(t, MatchTimestamp("2026122310", "2026122511", Options{FieldName: "hour_bucket"}))
		_, ok := MatchFieldValue("hour_bucket", "2026122310", "2026122511", Options{})
		require.False(t, ok)
	})
}
