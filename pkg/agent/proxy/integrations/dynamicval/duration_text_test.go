package dynamicval

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDurationText_MeasuredPositiveAndUnits(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	baseOpts := Options{RecordedAt: recAt, Now: now}

	cases := []struct {
		name  string
		field string
		rec   string
		live  string
	}{
		{"sentence_ms_note", "note", "done in 10 ms", "done in 12 ms"},
		{"sentence_ms_message", "message", "completed in 10 ms", "completed in 12 ms"},
		{"sentence_ms_log", "log", "request took 10 ms", "request took 12 ms"},
		{"sentence_ms_empty_field", "", "done in 10 ms", "done in 12 ms"},
		{"sentence_ms_summary", "summary", "query finished in 41 ms", "query finished in 58 ms"},
		{"bare_ms_note", "note", "5 ms", "7 ms"},
		{"bare_ms_latency", "latency", "10 ms", "12 ms"},
		{"bare_ms_elapsed", "elapsed", "10 ms", "12 ms"},
		{"bare_ms_empty_field", "", "5 ms", "7 ms"},
		{"unit_s_decimal", "log", "done 1.5s", "done 2.3s"},
		{"unit_ms_decimal_zero", "log", "took 0.04 ms", "took 0.12 ms"},
		{"unit_us_ascii", "log", "took 250 us", "took 310 us"},
		{"unit_us_micro_sign", "log", "took 250 \u00b5s", "took 310 \u00b5s"},
		{"unit_us_greek_mu", "log", "took 250 \u03bcs", "took 310 \u03bcs"},
		{"unit_ns_nospace", "log", "500ns", "620ns"},
		{"cross_unit_ms_to_s", "note", "done in 980 ms", "done in 1.02 s"},
		{"cross_unit_same_num_ms_to_s", "note", "done in 10 ms", "done in 10 s"},
		{"cross_unit_space_to_nospace", "note", "5 ms", "999ms"},
		{"multi_duration_kv", "", "dns=2ms total=14.2ms", "dns=3ms total=18.9ms"},
		{"multi_duration_words", "log", "dns 2 ms total 10 ms", "dns 3 ms total 12 ms"},
		{"kv_attempt_unchanged", "", "attempt=3 dur=10ms", "attempt=3 dur=12ms"},
		{"domain_note_column", "booking_note", "done in 10 ms", "done in 12 ms"},
		{"session_log_column", "session_log", "done in 10 ms", "done in 12 ms"},
		{"unchanged_limit_runtime_changed", "log", "query ran in 10 ms (limit 50 ms)", "query ran in 12 ms (limit 50 ms)"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, kind, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, baseOpts)
			require.Equal(t, VerdictUnclear, v, "fwd msg=%q", msg)
			require.Equal(t, KindMeasured, kind, "fwd msg=%q", msg)
			require.Equal(t, "measured duration in text", msg)

			vRev, kindRev, msgRev := MatchFieldValueVerdict(tc.field, tc.live, tc.rec, baseOpts)
			require.Equal(t, VerdictUnclear, vRev, "rev msg=%q", msgRev)
			require.Equal(t, KindMeasured, kindRev, "rev msg=%q", msgRev)
			require.Equal(t, "measured duration in text", msgRev)

			incompOpts := baseOpts
			incompOpts.IndexIncomplete = true
			vInc, kindInc, msgInc := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, incompOpts)
			require.Equal(t, VerdictUnclear, vInc, "incomp msg=%q", msgInc)
			require.Equal(t, KindMeasured, kindInc, "incomp msg=%q", msgInc)
			require.Equal(t, "origin index is incomplete", msgInc)
		})
	}

	t.Run("equal_strings_unchanged", func(t *testing.T) {
		for _, s := range []string{"done in 10 ms", "5 ms"} {
			v, kind, msg := MatchFieldValueVerdict("note", s, s, baseOpts)
			require.Equal(t, VerdictDifferent, v)
			require.Equal(t, KindNone, kind)
			require.Empty(t, msg)
		}
	})
}

func TestDurationText_MsOtherAndMsSame(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	t.Run("msother_known_from_another_test", func(t *testing.T) {
		opts := Options{
			RecordedAt: recAt,
			Now:        now,
			IsKnownRecordedValue: func(s string) bool {
				return s == "done in 10 ms" || s == "10 ms" || s == "10"
			},
		}
		v, kind, msg := MatchFieldValueVerdict("note", "done in 12 ms", "done in 10 ms", opts)
		require.Equal(t, VerdictUnclear, v, "msg=%q", msg)
		require.Equal(t, KindMeasured, kind, "msg=%q", msg)
		require.Equal(t, "measured duration in text", msg)

		vRev, kindRev, msgRev := MatchFieldValueVerdict("note", "done in 10 ms", "done in 12 ms", opts)
		require.Equal(t, VerdictUnclear, vRev, "rev msg=%q", msgRev)
		require.Equal(t, KindMeasured, kindRev, "rev msg=%q", msgRev)
		require.Equal(t, "measured duration in text", msgRev)
	})

	t.Run("msother_inbound_same_field_still_refused", func(t *testing.T) {
		opts := Options{
			RecordedAt: recAt,
			Now:        now,
			IsInboundFieldValue: func(field, val string) bool {
				return field == "note" && val == "done in 10 ms"
			},
		}
		v, kind, msg := MatchFieldValueVerdict("note", "done in 10 ms", "done in 12 ms", opts)
		require.Equal(t, VerdictDifferent, v, "own inbound field value must stay refused: msg=%q", msg)
		require.Equal(t, KindNone, kind)
	})

	t.Run("mssame_bare_and_sentence_with_known_and_clear_count", func(t *testing.T) {
		opts := Options{
			RecordedAt: recAt,
			Now:        now,
			IsKnownRecordedValue: func(s string) bool {
				return s == "7 ms" || s == "5 ms" || s == "done in 7 ms" || s == "done in 5 ms"
			},
			RecClearCount:  func(string) int { return 2 },
			LiveClearCount: func(string) int { return 2 },
		}
		for _, pair := range [][2]string{
			{"5 ms", "7 ms"},
			{"done in 5 ms", "done in 7 ms"},
		} {
			v, kind, msg := MatchFieldValueVerdict("note", pair[0], pair[1], opts)
			require.Equal(t, VerdictUnclear, v, "%v msg=%q", pair, msg)
			require.Equal(t, KindMeasured, kind, "%v msg=%q", pair, msg)
			require.Equal(t, "measured duration in text", msg)
		}
	})
}

func TestDurationText_CounterRow1_OtherUnitWords(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	baseOpts := Options{RecordedAt: recAt, Now: now}

	refused := []struct {
		name string
		rec  string
		live string
	}{
		{"items", "5 items", "7 items"},
		{"usd", "10 USD", "12 USD"},
		{"retries", "3 retries", "5 retries"},
		{"px_space", "100 px", "200 px"},
		{"px_nospace", "100px", "200px"},
		{"kg_space", "20 kg", "25 kg"},
		{"kg_nospace", "20kg", "25kg"},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			v, kind, msg := MatchFieldValueVerdict("note", tc.rec, tc.live, baseOpts)
			require.Equal(t, VerdictDifferent, v, "msg=%q", msg)
			require.Equal(t, KindNone, kind)

			vRev, kindRev, msgRev := MatchFieldValueVerdict("note", tc.live, tc.rec, baseOpts)
			require.Equal(t, VerdictDifferent, vRev, "rev msg=%q", msgRev)
			require.Equal(t, KindNone, kindRev)
		})
	}

	nonMeasuredBoundaries := []struct {
		name string
		rec  string
		live string
	}{
		{"10seats", "10seats", "12seats"},
		{"10steps", "10steps", "12steps"},
		{"v2ms", "v2ms", "v3ms"},
		{"id10s", "id10s", "id12s"},
		{"id_10s", "id_10s", "id_12s"},
		{"10ms2", "10ms2", "12ms2"},
	}
	for _, tc := range nonMeasuredBoundaries {
		t.Run("boundary_"+tc.name, func(t *testing.T) {
			_, kind, msg := MatchFieldValueVerdict("note", tc.rec, tc.live, baseOpts)
			require.NotEqual(t, KindMeasured, kind, "boundary %s must not be KindMeasured (msg=%q)", tc.name, msg)

			knownOpts := baseOpts
			knownOpts.IsKnownRecordedValue = func(s string) bool { return s == tc.rec || s == tc.live }
			vKnown, kindKnown, msgKnown := MatchFieldValueVerdict("note", tc.rec, tc.live, knownOpts)
			require.Equal(t, VerdictDifferent, vKnown, "known boundary %s must be refused (msg=%q)", tc.name, msgKnown)
			require.Equal(t, KindNone, kindKnown)
		})
	}
}

func TestDurationText_CounterRow2_SettingColumnsAndPrefixes(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	baseOpts := Options{RecordedAt: recAt, Now: now}

	cases := []struct {
		name  string
		field string
		rec   string
		live  string
	}{
		{"col_limit", "limit", "10 ms", "20 ms"},
		{"col_timeout", "timeout", "10 ms", "20 ms"},
		{"col_timeout_ms", "timeout_ms", "10 ms", "20 ms"},
		{"col_setting_limit_text", "setting", "limit 10 ms", "limit 20 ms"},
		{"col_config", "config", "10 ms", "20 ms"},
		{"col_policy", "policy", "10 s", "20 s"},
		{"col_sla_limit", "sla_limit", "100 ms", "200 ms"},
		{"col_max_duration", "max_duration", "10 ms", "20 ms"},
		{"col_retry_delay", "retry_delay", "50 ms", "100 ms"},
		{"col_retry_backoff", "retry_backoff", "50 ms", "100 ms"},
		{"col_cache_ttl", "cache_ttl", "10 s", "20 s"},
		{"col_sla_threshold", "sla_threshold", "100 ms", "200 ms"},
		{"col_interval", "interval", "5 s", "10 s"},
		{"col_window", "window", "30 s", "60 s"},
		{"col_deadline", "deadline", "500 ms", "1000 ms"},
		{"col_budget", "budget", "50 ms", "100 ms"},
		{"col_debounce", "debounce", "100 ms", "250 ms"},
		{"col_throttle", "throttle", "100 ms", "250 ms"},
		{"col_body_limit", "body.limit", "10 ms", "20 ms"},
		{"col_query_timeout", "query.timeout", "10 ms", "20 ms"},
		{"text_prefix_limit_note", "note", "limit 10 ms", "limit 20 ms"},
		{"text_prefix_limit_empty", "", "limit 10 ms", "limit 20 ms"},
		{"text_prefix_timeout_colon", "note", "timeout: 10 ms", "timeout: 20 ms"},
		{"text_prefix_max_eq", "note", "max=10ms", "max=20ms"},
		{"text_prefix_ttl", "note", "ttl 10 s", "ttl 20 s"},
		{"text_prefix_expires_in", "note", "expires in 10 s", "expires in 20 s"},
		{"text_prefix_retry_after", "note", "retry after 10 ms", "retry after 20 ms"},
		{"text_prefix_parenthesized_limit_changed", "log", "query ran in 10 ms (limit 50 ms)", "query ran in 10 ms (limit 100 ms)"},
		{"json_limit_key", "payload", `{"limit":"10 ms"}`, `{"limit":"20 ms"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, kind, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, baseOpts)
			require.Equal(t, VerdictDifferent, v, "fwd %s must be refused: msg=%q", tc.name, msg)
			require.Equal(t, KindNone, kind)

			vRev, kindRev, msgRev := MatchFieldValueVerdict(tc.field, tc.live, tc.rec, baseOpts)
			require.Equal(t, VerdictDifferent, vRev, "rev %s must be refused: msg=%q", tc.name, msgRev)
			require.Equal(t, KindNone, kindRev)
		})
	}
}

func TestDurationText_CounterRow3_AmountNextToDuration(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	baseOpts := Options{RecordedAt: recAt, Now: now}

	refused := []struct {
		name string
		rec  string
		live string
	}{
		{"dollar_amount_and_duration", "charged $10.00 in 12 ms", "charged $15.00 in 14 ms"},
		{"usd_amount_and_duration", "total 100 USD took 10 ms", "total 200 USD took 12 ms"},
		{"euro_amount_and_duration", "paid \u20ac42.50 in 8 ms", "paid \u20ac99.00 in 9 ms"},
		{"eur_suffix_and_duration", "settled 250 EUR in 15 ms", "settled 300 EUR in 18 ms"},
		{"usd_prefix_and_duration", "amount USD 40.00 took 10 ms", "amount USD 55.00 took 12 ms"},
		{"gbp_and_duration", "refunded \u00a312.00 in 5 ms", "refunded \u00a318.00 in 6 ms"},
		{"kv_dollar_and_duration", "price=$10.00 took=12ms", "price=$15.00 took=14ms"},
	}
	for _, tc := range refused {
		t.Run("refused_"+tc.name, func(t *testing.T) {
			v, kind, msg := MatchFieldValueVerdict("note", tc.rec, tc.live, baseOpts)
			require.Equal(t, VerdictDifferent, v, "amount must decide (refused): msg=%q", msg)
			require.Equal(t, KindNone, kind)

			vRev, kindRev, msgRev := MatchFieldValueVerdict("note", tc.live, tc.rec, baseOpts)
			require.Equal(t, VerdictDifferent, vRev, "rev amount must decide (refused): msg=%q", msgRev)
			require.Equal(t, KindNone, kindRev)
		})
	}

	sameAmount := []struct {
		name string
		rec  string
		live string
	}{
		{"same_dollar_diff_duration", "charged $10.00 in 12 ms", "charged $10.00 in 14 ms"},
		{"same_usd_diff_duration", "total 100 USD took 10 ms", "total 100 USD took 12 ms"},
		{"same_euro_diff_duration", "paid \u20ac42.50 in 8 ms", "paid \u20ac42.50 in 11 ms"},
	}
	for _, tc := range sameAmount {
		t.Run("measured_"+tc.name, func(t *testing.T) {
			v, kind, msg := MatchFieldValueVerdict("note", tc.rec, tc.live, baseOpts)
			require.Equal(t, VerdictUnclear, v, "same amount + diff duration must be measured: msg=%q", msg)
			require.Equal(t, KindMeasured, kind)
			require.Equal(t, "measured duration in text", msg)
		})
	}
}

func TestDurationText_BoundsAndMalformed(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	baseOpts := Options{RecordedAt: recAt, Now: now}

	t.Run("over_4096_bytes_not_measured", func(t *testing.T) {
		pad := strings.Repeat("a", 4100)
		_, kind, _ := MatchFieldValueVerdict("log", pad+" 10 ms", pad+" 12 ms", baseOpts)
		require.NotEqual(t, KindMeasured, kind)
	})

	t.Run("over_8_spans_not_measured", func(t *testing.T) {
		var rParts, lParts []string
		for i := 1; i <= 9; i++ {
			rParts = append(rParts, fmt.Sprintf("s%d=%dms", i, i))
			lParts = append(lParts, fmt.Sprintf("s%d=%dms", i, i+10))
		}
		_, kind, _ := MatchFieldValueVerdict("log", strings.Join(rParts, " "), strings.Join(lParts, " "), baseOpts)
		require.NotEqual(t, KindMeasured, kind)
	})

	malformed := []struct {
		name string
		rec  string
		live string
	}{
		{"negative_duration", "took -10 ms", "took -12 ms"},
		{"leading_dot", "took .5 ms", "took .7 ms"},
		{"trailing_dot", "took 10. ms", "took 12. ms"},
		{"currency_prefixed_s", "$10s", "$12s"},
	}
	for _, tc := range malformed {
		t.Run(tc.name, func(t *testing.T) {
			_, kind, msg := MatchFieldValueVerdict("note", tc.rec, tc.live, baseOpts)
			require.NotEqual(t, KindMeasured, kind, "malformed %s must not be KindMeasured (msg=%q)", tc.name, msg)
		})
	}
}
