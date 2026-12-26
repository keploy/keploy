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
		{"unit_seconds_decimal_duration", "duration", "1.24 seconds", "1.31 seconds"},
		{"unit_seconds_decimal_note", "note", "1.24 seconds", "1.31 seconds"},
		{"unit_milliseconds", "note", "10 milliseconds", "12 milliseconds"},
		{"unit_sec", "note", "10 sec", "12 sec"},
		{"unit_secs", "note", "10 secs", "12 secs"},
		{"unit_ms_upper", "note", "10 MS", "12 MS"},
		{"unit_seconds_title", "note", "10 Seconds", "12 Seconds"},
		{"unit_sec_upper", "note", "10 SEC", "12 SEC"},
		{"unit_microseconds", "note", "250 microseconds", "310 microseconds"},
		{"unit_nanoseconds", "note", "500 nanoseconds", "620 nanoseconds"},
		{"cross_unit_ms_to_s", "note", "done in 980 ms", "done in 1.02 s"},
		{"cross_unit_same_num_ms_to_s", "note", "done in 10 ms", "done in 10 s"},
		{"cross_unit_sec_to_seconds", "note", "done in 10 sec", "done in 10 seconds"},
		{"cross_unit_ms_to_milliseconds", "note", "done in 10 ms", "done in 12 milliseconds"},
		{"cross_unit_space_to_nospace", "note", "5 ms", "999ms"},
		{"startup_decimal_s", "log", "started in 2.31s", "started in 2.08s"},
		{"done_in_5s", "note", "done in 5s", "done in 7s"},
		{"took_3s", "log", "took 3s", "took 5s"},
		{"duration_field_bare_s", "duration", "5s", "15s"},
		{"latency_field_bare_s", "latency", "5s", "15s"},
		{"elapsed_field_bare_s", "elapsed", "5s", "15s"},
		{"exec_time_field_bare_s", "exec_time", "5s", "15s"},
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

	t.Run("outside_known_different_field_or_answer_still_refused", func(t *testing.T) {
		opts := Options{
			RecordedAt: recAt,
			Now:        now,
			IsKnownValue: func(s string) bool {
				return s == "done in 10 ms"
			},
		}
		for _, field := range []string{"note", "", "body"} {
			v, kind, msg := MatchFieldValueVerdict(field, "done in 10 ms", "done in 12 ms", opts)
			require.Equal(t, VerdictDifferent, v, "field=%q rec outside known must stay refused: msg=%q", field, msg)
			require.Equal(t, KindNone, kind)

			vRev, kindRev, msgRev := MatchFieldValueVerdict(field, "done in 12 ms", "done in 10 ms", opts)
			require.Equal(t, VerdictDifferent, vRev, "field=%q live outside known must stay refused: msg=%q", field, msgRev)
			require.Equal(t, KindNone, kindRev)
		}
	})

	t.Run("index_incomplete_with_known_still_refused", func(t *testing.T) {
		optsKnownVal := Options{
			RecordedAt:      recAt,
			Now:             now,
			IndexIncomplete: true,
			IsKnownValue: func(s string) bool {
				return s == "done in 10 ms"
			},
		}
		v, kind, msg := MatchFieldValueVerdict("note", "done in 10 ms", "done in 12 ms", optsKnownVal)
		require.Equal(t, VerdictDifferent, v, "incomplete+IsKnownValue must stay refused: msg=%q", msg)
		require.Equal(t, KindNone, kind)

		optsKnownRec := Options{
			RecordedAt:      recAt,
			Now:             now,
			IndexIncomplete: true,
			IsKnownRecordedValue: func(s string) bool {
				return s == "done in 10 ms"
			},
		}
		vRec, kindRec, msgRec := MatchFieldValueVerdict("note", "done in 12 ms", "done in 10 ms", optsKnownRec)
		require.Equal(t, VerdictDifferent, vRec, "incomplete+IsKnownRecordedValue must stay refused: msg=%q", msgRec)
		require.Equal(t, KindNone, kindRec)
	})

	t.Run("json_text_inbound_leaf_still_refused", func(t *testing.T) {
		opts := Options{
			RecordedAt: recAt,
			Now:        now,
			IsInboundFieldValue: func(field, val string) bool {
				return field == "note" && val == "done in 10 ms"
			},
		}
		v, kind, msg := MatchFieldValueVerdict("payload", `{"note":"done in 10 ms"}`, `{"note":"done in 12 ms"}`, opts)
		require.Equal(t, VerdictDifferent, v, "JSON leaf inbound value must stay refused: msg=%q", msg)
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

	notMeasuredUnclear := []struct {
		name string
		rec  string
		live string
	}{
		{"items", "5 items", "7 items"},
		{"retries", "3 retries", "5 retries"},
		{"px_space", "100 px", "200 px"},
		{"px_nospace", "100px", "200px"},
		{"kg_space", "20 kg", "25 kg"},
		{"kg_nospace", "20kg", "25kg"},
		{"mb_space", "45.2 MB", "46.1 MB"},
		{"mb_nospace", "123MB", "131MB"},
		{"bytes", "100 bytes", "124 bytes"},
		{"clock_am", "10 AM", "11 AM"},
		{"italian_date", "24 dicembre", "25 dicembre"},
		{"shoe_size_US", "10 US", "11 US"},
		{"uppercase_NS", "10 NS", "12 NS"},
	}
	for _, tc := range notMeasuredUnclear {
		t.Run("not_measured_"+tc.name, func(t *testing.T) {
			v, kind, msg := MatchFieldValueVerdict("note", tc.rec, tc.live, baseOpts)
			require.Equal(t, VerdictUnclear, v, "fwd %s must stay VerdictUnclear (not refused): msg=%q", tc.name, msg)
			require.Equal(t, KindNone, kind, "fwd %s must not be KindMeasured: msg=%q", tc.name, msg)

			vRev, kindRev, msgRev := MatchFieldValueVerdict("note", tc.live, tc.rec, baseOpts)
			require.Equal(t, VerdictUnclear, vRev, "rev %s must stay VerdictUnclear: msg=%q", tc.name, msgRev)
			require.Equal(t, KindNone, kindRev, "rev %s must not be KindMeasured: msg=%q", tc.name, msgRev)

			knownOpts := baseOpts
			knownOpts.IsKnownRecordedValue = func(s string) bool { return s == tc.rec || s == tc.live }
			vKnown, kindKnown, msgKnown := MatchFieldValueVerdict("note", tc.rec, tc.live, knownOpts)
			require.Equal(t, VerdictDifferent, vKnown, "known %s must be refused: msg=%q", tc.name, msgKnown)
			require.Equal(t, KindNone, kindKnown)
		})
	}

	currencyRefused := []struct {
		name string
		rec  string
		live string
	}{
		{"usd", "10 USD", "12 USD"},
		{"eur_prefix", "EUR 100", "EUR 200"},
		{"dollar_commas", "$1,000.00", "$2,000.00"},
	}
	for _, tc := range currencyRefused {
		t.Run("currency_"+tc.name, func(t *testing.T) {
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

func TestDurationText_BareIntegerSecondsGuard(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	baseOpts := Options{RecordedAt: recAt, Now: now}

	t.Run("mysql_probe_resolution_15s_vs_999ms", func(t *testing.T) {
		_, kind, msg := MatchFieldValueVerdict("resolution", "15s", "999ms", Options{IndexIncomplete: true})
		require.Equal(t, KindNone, kind, "MySQL probe on resolution=15s must not be KindMeasured: msg=%q", msg)
	})

	nonMeasured := []struct {
		name  string
		field string
		rec   string
		live  string
	}{
		{"resolution_5s_vs_15s", "resolution", "5s", "15s"},
		{"length_15s_vs_30s", "length", "15s", "30s"},
		{"model_iphone_5s_vs_6s", "model", "iphone 5s", "iphone 6s"},
		{"decade_1980s_vs_1990s", "decade", "1980s", "1990s"},
		{"step_15s_vs_60s", "step", "15s", "60s"},
	}
	for _, tc := range nonMeasured {
		t.Run(tc.name, func(t *testing.T) {
			v, kind, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, baseOpts)
			require.Equal(t, VerdictUnclear, v, "msg=%q", msg)
			require.Equal(t, KindNone, kind, "%s must not be KindMeasured: msg=%q", tc.name, msg)

			knownOpts := baseOpts
			knownOpts.IsKnownRecordedValue = func(s string) bool { return s == tc.rec || s == tc.live }
			vKnown, kindKnown, msgKnown := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, knownOpts)
			require.Equal(t, VerdictDifferent, vKnown, "known %s must be refused: msg=%q", tc.name, msgKnown)
			require.Equal(t, KindNone, kindKnown)
		})
	}
}

func TestDurationText_CounterRow2_SettingColumnsAndPrefixes(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	baseOpts := Options{RecordedAt: recAt, Now: now}

	refusedCases := []struct {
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
		{"col_retry_delay", "retry_delay", "50 ms", "100 ms"},
		{"col_sla_threshold", "sla_threshold", "100 ms", "200 ms"},
		{"col_interval", "interval", "5 s", "10 s"},
		{"col_window", "window", "30 s", "60 s"},
		{"col_retention", "retention", "30 s", "60 s"},
		{"col_deadline", "deadline", "500 ms", "1000 ms"},
		{"col_budget", "budget", "50 ms", "100 ms"},
		{"col_debounce", "debounce", "100 ms", "250 ms"},
		{"col_throttle", "throttle", "100 ms", "250 ms"},
		{"col_body_limit", "body.limit", "10 ms", "20 ms"},
		{"col_query_timeout", "query.timeout", "10 ms", "20 ms"},
		{"text_prefix_limit_note", "note", "limit 10 ms", "limit 20 ms"},
		{"text_prefix_limit_empty", "", "limit 10 ms", "limit 20 ms"},
		{"text_prefix_threshold", "note", "threshold 10 ms", "threshold 20 ms"},
		{"text_prefix_parenthesized_limit_changed", "log", "query ran in 10 ms (limit 50 ms)", "query ran in 10 ms (limit 100 ms)"},
		{"text_prefix_fractional_runtime_and_changed_limit", "log", "query ran in 10.2 ms (limit 50 ms)", "query ran in 12.4 ms (limit 100 ms)"},
		{"col_max_wait", "max_wait", "100 ms", "200 ms"},
		{"col_min_wait", "min_wait", "10 ms", "20 ms"},
		{"col_max_backoff", "max_backoff", "500 ms", "1000 ms"},
		{"col_default_ttl_s", "default_ttl", "30 s", "60 s"},
		{"col_default_ttl_seconds", "default_ttl", "30 seconds", "60 seconds"},
		{"json_limit_key", "payload", `{"limit":"10 ms"}`, `{"limit":"20 ms"}`},
		{"text_prefix_timeout_eq", "rule", "timeout=100ms", "timeout=300ms"},
		{"text_prefix_timeout_colon", "rule", "timeout: 100 ms", "timeout: 300 ms"},
		{"text_prefix_query_timeout_eq", "cfg", "query_timeout=100ms", "query_timeout=300ms"},
	}

	for _, tc := range refusedCases {
		t.Run("refused_"+tc.name, func(t *testing.T) {
			v, kind, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, baseOpts)
			require.Equal(t, VerdictDifferent, v, "fwd %s must be refused: msg=%q", tc.name, msg)
			require.Equal(t, KindNone, kind)

			vRev, kindRev, msgRev := MatchFieldValueVerdict(tc.field, tc.live, tc.rec, baseOpts)
			require.Equal(t, VerdictDifferent, vRev, "rev %s must be refused: msg=%q", tc.name, msgRev)
			require.Equal(t, KindNone, kindRev)
		})
	}

	telemetryMeasured := []struct {
		name  string
		field string
		rec   string
		live  string
	}{
		{"col_queue_wait", "queue_wait", "9 ms", "12 ms"},
		{"col_wait_time", "wait_time", "3 ms", "9 ms"},
		{"col_lock_wait", "lock_wait", "12 ms", "18 ms"},
		{"col_wait_ms", "wait_ms", "3 ms", "9 ms"},
		{"col_replication_delay", "replication_delay", "12 ms", "18 ms"},
		{"slack_avg_max", "log", "Sync finished: 1200 rows, avg 5 ms, max 44 ms", "Sync finished: 1200 rows, avg 6 ms, max 51 ms"},
		{"stats_min_avg_max", "log", "min=1.2ms avg=3.4ms max=8.9ms", "min=1.4ms avg=3.8ms max=9.5ms"},
		{"wait_and_exec", "log", "wait=4ms exec=10ms", "wait=6ms exec=12ms"},
		{"timeout_after_error", "log", "timeout after 5003 ms", "timeout after 5001 ms"},
		{"retry_in_jitter", "log", "retry in 312 ms", "retry in 287 ms"},
		{"col_config_load_time", "config_load_time", "12.4ms", "15.1ms"},
		{"col_policy_eval_time", "policy_eval_time", "0.42ms", "0.51ms"},
		{"col_config_reload_duration", "config_reload_duration", "1.24s", "1.31s"},
		{"col_retention_job_duration", "retention_job_duration", "2.1 s", "2.4 s"},
		{"col_timeout_elapsed", "timeout_elapsed", "500 ms", "520 ms"},
		{"log_rate_limit_wait", "log", "rate_limit_wait=1.2ms", "rate_limit_wait=1.9ms"},
		{"text_expires_in_seconds", "note", "Access token expires in 3598 seconds", "Access token expires in 3597 seconds"},
		{"text_retry_after_jitter", "note", "rate limited, retry after 312 ms", "rate limited, retry after 287 ms"},
		{"text_expires_in_short", "note", "expires in 10 s", "expires in 20 s"},
		{"col_fcm_ttl", "ttl", "3598.123000000s", "3597.877000000s"},
		{"col_cache_ttl", "cache_ttl", "10 s", "20 s"},
		{"col_expires_in", "expires_in", "3598s", "3597s"},
		{"col_backoff", "backoff", "312.4ms", "287.1ms"},
		{"col_retry_backoff", "retry_backoff", "50 ms", "100 ms"},
		{"col_rate_limit_wait", "rate_limit_wait", "1.2ms", "1.9ms"},
		{"col_rate_limit_wait_short", "rate_limit_wait", "1.2ms", "1.5ms"},
		{"col_lock_wait_bare_s", "lock_wait", "5s", "6s"},
		{"col_session_ttl", "session_ttl", "3598s", "3597s"},
		{"col_lock_ttl", "lock_ttl", "29s", "28s"},
		{"col_session_expires_in", "session_expires_in", "3598s", "3597s"},
		{"text_prefix_ttl_computed", "note", "ttl 3598 s", "ttl 3597 s"},
		{"col_retry_delay_fractional_jitter", "retry_delay", "312.4ms", "287.1ms"},
		{"col_timings_policy_fractional", "timings.policy", "0.42ms", "0.51ms"},
		{"col_policy_check_fractional", "policy_check", "0.42ms", "0.51ms"},
		{"col_timeout_message_sentence", "timeout_message", "timeout after 5003 ms", "timeout after 5001 ms"},
		{"text_fractional_runtime_unchanged_limit", "log", "query ran in 10.2 ms (limit 50 ms)", "query ran in 12.4 ms (limit 50 ms)"},
		{"text_over_limit_alert", "note", "Response time over limit: 812 ms", "Response time over limit: 790 ms"},
		{"text_exceeded_threshold_alert", "note", "exceeded threshold (812 ms)", "exceeded threshold (790 ms)"},
		{"text_over_limit_snake_alert", "note", "over_limit: 812 ms", "over_limit: 790 ms"},
		{"text_exceeded_threshold_hyphen_alert", "note", "exceeded-threshold: 812 ms", "exceeded-threshold: 790 ms"},
		{"text_exceeded_timeout_alert", "note", "Request exceeded timeout: 5003 ms", "Request exceeded timeout: 5001 ms"},
	}

	for _, tc := range telemetryMeasured {
		t.Run("measured_"+tc.name, func(t *testing.T) {
			v, kind, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, baseOpts)
			require.Equal(t, VerdictUnclear, v, "fwd %s must stay measured: msg=%q", tc.name, msg)
			require.Equal(t, KindMeasured, kind, "fwd %s must be KindMeasured: msg=%q", tc.name, msg)
			require.Equal(t, "measured duration in text", msg)

			vRev, kindRev, msgRev := MatchFieldValueVerdict(tc.field, tc.live, tc.rec, baseOpts)
			require.Equal(t, VerdictUnclear, vRev, "rev %s must stay measured: msg=%q", tc.name, msgRev)
			require.Equal(t, KindMeasured, kindRev, "rev %s must be KindMeasured: msg=%q", tc.name, msgRev)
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
		{"dollar_commas_and_duration", "paid $1,000 in 12 ms", "paid $2,000 in 14 ms"},
		{"dollar_commas_dec_and_duration", "charged $1,000.00 in 12 ms", "charged $2,000.00 in 14 ms"},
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
		{"same_dollar_commas_diff_duration", "paid $1,000 in 12 ms", "paid $1,000 in 14 ms"},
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

	notRefusedPriceLists := []struct {
		name string
		rec  string
		live string
	}{
		{"unrelated_reordered_price_list", "Tea $5, Milk $3", "Milk $3, Tea $5"},
		{"reordered_price_list_with_duration", "Tea $5, Milk $3 in 10 ms", "Milk $3, Tea $5 in 12 ms"},
	}
	for _, tc := range notRefusedPriceLists {
		t.Run("not_refused_"+tc.name, func(t *testing.T) {
			v, kind, msg := MatchFieldValueVerdict("note", tc.rec, tc.live, baseOpts)
			require.Equal(t, VerdictUnclear, v, "reordered/non-duration price list must not refuse: msg=%q", msg)
			require.Equal(t, KindNone, kind)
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
