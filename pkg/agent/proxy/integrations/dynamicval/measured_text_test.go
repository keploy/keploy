package dynamicval

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMeasuredCountAndSizeText_BulkFewLines200AndUnits(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 14, 15, 50, 0, time.UTC)
	now := time.Date(2026, 12, 26, 6, 45, 0, 0, time.UTC)

	// Mirrors bulkfewlines200: 200 writes drawn from 20 unique strings
	// ("Import finished, <1..20> rows written to the archive"), so every
	// string appears 5..18 times in the recording (RecClearCount > 1 and
	// IsKnownRecordedValue == true), while never appearing in inbound HTTP
	// requests or earlier DB answers (IsKnownValue == false).
	recBody := "Import finished, 3 rows written to the archive"
	liveBody := "Import finished, 14 rows written to the archive"

	opts := Options{
		RecordedAt: recAt,
		Now:        now,
		IsKnownRecordedValue: func(v string) bool {
			return v == recBody || v == liveBody
		},
		RecClearCount: func(v string) int {
			if v == recBody || v == liveBody {
				return 12
			}
			return 1
		},
		LiveClearCount: func(v string) int {
			if v == liveBody {
				return 5
			}
			return 1
		},
	}

	for _, field := range []string{"body", "note", "message", "log", ""} {
		v, kind, msg := MatchFieldValueVerdict(field, recBody, liveBody, opts)
		require.Equal(t, VerdictUnclear, v, "field=%q fwd must not refuse: msg=%q", field, msg)
		require.Equal(t, KindMeasured, kind, "field=%q fwd must be KindMeasured: msg=%q", field, msg)
		require.Equal(t, "measured count or size in text", msg)

		vRev, kindRev, msgRev := MatchFieldValueVerdict(field, liveBody, recBody, opts)
		require.Equal(t, VerdictUnclear, vRev, "field=%q rev must not refuse: msg=%q", field, msgRev)
		require.Equal(t, KindMeasured, kindRev, "field=%q rev must be KindMeasured: msg=%q", field, msgRev)
		require.Equal(t, "measured count or size in text", msgRev)
	}

	// Signed durations (e.g. winston format.ms() "+98ms" vs "+123ms") must
	// remain KindMeasured with IsKnownRecordedValue true on both sides.
	t.Run("signed_plus_duration_preserved", func(t *testing.T) {
		knownBoth := Options{
			RecordedAt: recAt,
			Now:        now,
			IsKnownRecordedValue: func(v string) bool {
				return v == "+98ms" || v == "+123ms"
			},
		}
		v, kind, msg := MatchFieldValueVerdict("ms", "+98ms", "+123ms", knownBoth)
		require.Equal(t, VerdictUnclear, v, "fwd +98ms vs +123ms msg=%q", msg)
		require.Equal(t, KindMeasured, kind, "fwd +98ms vs +123ms msg=%q", msg)
		require.Equal(t, "measured duration in text", msg)

		vRev, kindRev, msgRev := MatchFieldValueVerdict("ms", "+123ms", "+98ms", knownBoth)
		require.Equal(t, VerdictUnclear, vRev, "rev +123ms vs +98ms msg=%q", msgRev)
		require.Equal(t, KindMeasured, kindRev, "rev +123ms vs +98ms msg=%q", msgRev)
		require.Equal(t, "measured duration in text", msgRev)

		require.True(t, IsMeasuredEqualValue("ms", "+123ms"))
		require.True(t, IsMeasuredEqualValue("ms", "+98ms"))
	})

	// Positive size and count sentences (multi-word prose context).
	positives := []struct {
		name  string
		field string
		rec   string
		live  string
	}{
		{"rows_singular_to_plural", "body", "Import finished, 1 row written to the archive", "Import finished, 14 rows written to the archive"},
		{"lines_processed", "log", "Parser processed 42 lines from the upload", "Parser processed 98 lines from the upload"},
		{"records_synced", "message", "Worker synced 7 records into the warehouse", "Worker synced 19 records into the warehouse"},
		{"entries_flushed", "note", "Cache flushed 1 entry to cold storage", "Cache flushed 12 entries to cold storage"},
		{"entries_same_num_plural_flip", "note", "Cache flushed 2 entry to cold storage", "Cache flushed 2 entries to cold storage"},
		{"bytes_written", "log", "Stream wrote 512 bytes to the buffer", "Stream wrote 1024 bytes to the buffer"},
		{"mb_exported", "summary", "Backup exported 45.2 MB to remote archive", "Backup exported 46.8 MB to remote archive"},
		{"kb_to_mb_cross_unit", "log", "Backup exported 980 KB to remote archive", "Backup exported 1.02 MB to remote archive"},
		{"kb_compressed", "log", "Compacted snapshot to 128 KB on diskless cache", "Compacted snapshot to 134 KB on diskless cache"},
		{"mixed_count_and_duration", "log", "Import finished, 3 rows written in 12 ms", "Import finished, 14 rows written in 19 ms"},
		{"files_scanned", "note", "Scanner checked 4 files in workspace", "Scanner checked 11 files in workspace"},
		{"events_published", "body", "Relay published 6 events to downstream topic", "Relay published 15 events to downstream topic"},
		{"multi_span_with_prose", "log", "Worker wrote 3 rows, 512 bytes", "Worker wrote 14 rows, 512 bytes"},
		{"unchanged_limit_count_changed", "log", "Import finished, 3 rows written (limit 50 rows)", "Import finished, 14 rows written (limit 50 rows)"},
	}
	baseOpts := Options{RecordedAt: recAt, Now: now}
	for _, tc := range positives {
		t.Run(tc.name, func(t *testing.T) {
			v, kind, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, baseOpts)
			require.Equal(t, VerdictUnclear, v, "fwd %s msg=%q", tc.name, msg)
			require.Equal(t, KindMeasured, kind, "fwd %s msg=%q", tc.name, msg)
			require.True(t, IsMeasuredEqualValue(tc.field, tc.rec), "IsMeasuredEqualValue must agree on rec for %s", tc.name)
			require.True(t, IsMeasuredEqualValue(tc.field, tc.live), "IsMeasuredEqualValue must agree on live for %s", tc.name)

			vRev, kindRev, msgRev := MatchFieldValueVerdict(tc.field, tc.live, tc.rec, baseOpts)
			require.Equal(t, VerdictUnclear, vRev, "rev %s msg=%q", tc.name, msgRev)
			require.Equal(t, KindMeasured, kindRev, "rev %s msg=%q", tc.name, msgRev)

			incompOpts := baseOpts
			incompOpts.IndexIncomplete = true
			vInc, kindInc, msgInc := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, incompOpts)
			require.Equal(t, VerdictUnclear, vInc, "incomp %s msg=%q", tc.name, msgInc)
			require.Equal(t, KindMeasured, kindInc, "incomp %s msg=%q", tc.name, msgInc)
			require.Equal(t, "origin index is incomplete", msgInc)
		})
	}
}

func TestMeasuredCountAndSizeText_GuardsAndNegativeControls(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 14, 15, 50, 0, time.UTC)
	now := time.Date(2026, 12, 26, 6, 45, 0, 0, time.UTC)
	baseOpts := Options{RecordedAt: recAt, Now: now}

	// Must NOT become KindMeasured AND must NOT introduce new hard refusals
	// compared to baseline (except plain numbers like order_no which already refuse).
	notMeasuredNotNewlyRefused := []struct {
		name  string
		field string
		rec   string
		live  string
	}{
		{"plain_number_no_unit", "body", "Import finished, 3 written to the archive", "Import finished, 14 written to the archive"},
		{"different_count_noun", "body", "Import finished, 3 rows written to the archive", "Import finished, 3 files written to the archive"},
		{"size_vs_count_unit", "body", "Backup exported 10 KB to remote archive", "Backup exported 10 rows to remote archive"},
		{"decimal_count_rejected", "body", "Import finished, 3 rows written to the archive", "Import finished, 3.5 rows written to the archive"},
		{"no_space_count_rejected", "body", "Import finished, 3rows written to the archive", "Import finished, 14rows written to the archive"},
		{"different_name_and_count_bulklognumber", "body", "Import finished for Yasmin, 10848 rows written to the archive", "Import finished for Igor, 49433 rows written to the archive"},
		{"different_verb_and_count", "body", "Import finished, 3 rows written to the archive", "Import failed, 14 rows written to the archive"},
		{"zero_vs_nonzero_rows", "body", "Import finished, 0 rows written to the archive", "Import finished, 5 rows written to the archive"},
		{"zero_vs_nonzero_bytes", "log", "Stream wrote 0 bytes to the buffer", "Stream wrote 128 bytes to the buffer"},
		{"outcome_errors_excluded", "body", "Validation completed with 0 errors in payload", "Validation completed with 5 errors in payload"},
		{"commerce_order_items", "body", "Order confirmed with 3 items for customer", "Order confirmed with 5 items for customer"},
		{"commerce_customer_returned_items", "body", "Customer returned 1 item to store", "Customer returned 5 items to store"},
		{"commerce_shipment_items", "body", "Shipment contains 2 items for Bob", "Shipment contains 8 items for Bob"},
		{"commerce_cart_items", "cart_summary", "Updated basket with 3 items in checkout", "Updated basket with 5 items in checkout"},
		{"commerce_field_order", "order_note", "Import finished, 3 rows written to the archive", "Import finished, 14 rows written to the archive"},
		{"commerce_field_camel_acronym_db_order", "DBOrderNote", "Import finished, 3 rows written to the archive", "Import finished, 14 rows written to the archive"},
		{"commerce_field_camel_acronym_sku", "SKUCount", "Import finished, 3 rows written to the archive", "Import finished, 14 rows written to the archive"},
		{"setting_field_camel_acronym_http_max", "HTTPMax", "Import finished, 3 rows written to the archive", "Import finished, 14 rows written to the archive"},
		{"setting_field_camel_digit_v2max", "V2MaxRows", "Import finished, 3 rows written to the archive", "Import finished, 14 rows written to the archive"},
		{"punct_paren_two_bytes_spans", "body", "(100 bytes) (200 bytes)", "(100 bytes) (300 bytes)"},
		{"punct_paren_rows_and_ms", "body", "(3 rows) (10 ms)", "(14 rows) (12 ms)"},
		{"kv_bare_two_spans", "body", "a=3 rows b=512 bytes", "a=14 rows b=512 bytes"},
		{"capacity_provisioned_ram", "body", "Provisioned instance with 16 GB RAM", "Provisioned instance with 64 GB RAM"},
		{"pagination_first_rows", "query_note", "Fetch first 10 rows from the table", "Fetch first 20 rows from the table"},
		{"pagination_top_rows", "log", "Select top 10 rows from archive table", "Select top 25 rows from archive table"},
		{"pagination_pages", "body", "Showing page 1 of 10 pages", "Showing page 1 of 20 pages"},
		{"natural_english_limited_to", "body", "Query limited to 10 rows in archive", "Query limited to 20 rows in archive"},
		{"natural_english_capped_at", "body", "Capped at 100 MB for free tier", "Capped at 500 MB for free tier"},
		{"natural_english_rate_limit", "body", "Rate limit of 100 calls per minute", "Rate limit of 500 calls per minute"},
		{"comparison_op_gte_limit", "body", "Query requires limit >= 10 rows", "Query requires limit >= 20 rows"},
		{"setting_prefix_max_rows", "log", "Configured max 10 rows in export batch", "Configured max 20 rows in export batch"},
		{"setting_prefix_limit_rows", "log", "Configured limit 10 rows in export batch", "Configured limit 20 rows in export batch"},
		{"setting_field_window_summary_not_refused", "window_summary", "Synced 3 rows during last window", "Synced 14 rows during last window"},
		{"setting_field_timeout_error_not_refused", "timeout_error", "Timed out after 3 attempts to connect", "Timed out after 5 attempts to connect"},
		{"setting_field_retention_log_not_refused", "retention_log", "Purged 12 files from cold storage", "Purged 48 files from cold storage"},
		{"setting_field_config_bare_not_refused", "config", "3 items", "5 items"},
		{"setting_field_max_rows", "max_rows_note", "Import finished, 3 rows written to the archive", "Import finished, 14 rows written to the archive"},
		{"setting_field_batch_size", "batch_size", "Import finished, 3 rows written to the archive", "Import finished, 14 rows written to the archive"},
		{"http_query_param_not_measured", "query.q", "Import finished, 3 rows written to the archive", "Import finished, 14 rows written to the archive"},
		{"http_path_param_not_measured", "path.msg", "Import finished, 3 rows written to the archive", "Import finished, 14 rows written to the archive"},
		{"bare_two_tokens_rows", "body", "3 rows", "14 rows"},
		{"bare_two_tokens_bytes", "body", "100 bytes", "200 bytes"},
		{"bare_two_tokens_mb", "body", "45.2 MB", "46.1 MB"},
		{"punct_bracketed_rows", "body", "[ 3 rows ]", "[ 14 rows ]"},
		{"punct_paren_mb", "body", "( 45.2 MB )", "( 46.1 MB )"},
		{"zero_prose_mixed_units", "body", "3 rows 10 ms", "14 rows 12 ms"},
		{"single_prose_word_two_spans", "body", "Wrote 3 rows, 512 bytes", "Wrote 14 rows, 512 bytes"},
		{"sql_dollar_placeholder_not_currency_refused", "log", "Bound parameter $1 returned 3 rows", "Bound parameter $2 returned 5 rows"},
		{"template_dollar_placeholder_not_refused", "log", "Replaced $1 in 2 lines of template", "Replaced $2 in 2 lines of template"},
		{"regex_dollar_group_not_refused", "log", "Matched regex group $1 across 4 files", "Matched regex group $2 across 4 files"},
		{"id_prefixed_number", "body", "Import finished, #3 rows written to archive", "Import finished, #14 rows written to archive"},
		{"plus_prefixed_number", "body", "Import finished, +3 rows written to archive", "Import finished, +14 rows written to archive"},
		{"slash_fraction_rows", "body", "Progress: 3/10 rows written to archive", "Progress: 3/20 rows written to archive"},
		{"negative_number", "body", "Import finished, -3 rows written to archive", "Import finished, -14 rows written to archive"},
		{"over_4096_bytes", "body", strings.Repeat("a ", 2060) + "3 rows done", strings.Repeat("a ", 2060) + "14 rows done"},
		{"over_8_spans", "body", "a 1 rows 2 rows 3 rows 4 rows 5 rows 6 rows 7 rows 8 rows 9 rows z", "a 11 rows 12 rows 13 rows 14 rows 15 rows 16 rows 17 rows 18 rows 19 rows z"},
	}
	for _, tc := range notMeasuredNotNewlyRefused {
		t.Run(tc.name, func(t *testing.T) {
			v, kind, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, baseOpts)
			require.Equal(t, VerdictUnclear, v, "fwd %s must not be newly refused (msg=%q)", tc.name, msg)
			require.NotEqual(t, KindMeasured, kind, "fwd %s must not be KindMeasured (msg=%q)", tc.name, msg)

			vRev, kindRev, msgRev := MatchFieldValueVerdict(tc.field, tc.live, tc.rec, baseOpts)
			require.Equal(t, VerdictUnclear, vRev, "rev %s must not be newly refused (msg=%q)", tc.name, msgRev)
			require.NotEqual(t, KindMeasured, kindRev, "rev %s must not be KindMeasured (msg=%q)", tc.name, msgRev)
		})
	}

	// Plain number without unit stays refused (order_no).
	t.Run("order_no_plain_number_stays_refused", func(t *testing.T) {
		v, kind, msg := MatchFieldValueVerdict("order_no", "439894", "500449", baseOpts)
		require.Equal(t, VerdictDifferent, v, "msg=%q", msg)
		require.Equal(t, KindNone, kind)
	})

	// Known >=6-digit embedded number from inbound request MUST stay refused
	// via Step (4) hasKnownEmbeddedDiffToken (B2).
	t.Run("known_embedded_inbound_number_stays_refused", func(t *testing.T) {
		rec := "Exported 1048576 bytes to remote archive"
		live := "Exported 2097152 bytes to remote archive"
		opts := Options{
			RecordedAt:   recAt,
			Now:          now,
			IsKnownValue: func(v string) bool { return v == "1048576" },
		}
		v, kind, msg := MatchFieldValueVerdict("body", rec, live, opts)
		require.Equal(t, VerdictDifferent, v, "known embedded 1048576 must stay refused: msg=%q", msg)
		require.Equal(t, KindNone, kind)
	})

	// Known from outside (IsKnownValue): must NOT be KindMeasured; and if
	// it also came from an inbound field (IsInboundFieldValue), stays refused.
	t.Run("known_outside_not_measured_and_inbound_refused", func(t *testing.T) {
		rec := "Import finished, 3 rows written to the archive"
		live := "Import finished, 14 rows written to the archive"
		optsKnown := Options{
			RecordedAt:   recAt,
			Now:          now,
			IsKnownValue: func(v string) bool { return v == rec },
		}
		_, kind, msg := MatchFieldValueVerdict("body", rec, live, optsKnown)
		require.Equal(t, KindNone, kind, "known outside must not be KindMeasured: msg=%q", msg)

		optsInbound := Options{
			RecordedAt:          recAt,
			Now:                 now,
			IsInboundFieldValue: func(field, v string) bool { return field == "body" && v == rec },
		}
		v, kindIn, msgIn := MatchFieldValueVerdict("body", rec, live, optsInbound)
		require.Equal(t, VerdictDifferent, v, "inbound field value must stay refused: msg=%q", msgIn)
		require.Equal(t, KindNone, kindIn)
	})

	// IndexIncomplete + RecClearCount > 1 must stay refused (fail-closed).
	t.Run("index_incomplete_with_clear_count_stays_refused", func(t *testing.T) {
		rec := "Import finished, 3 rows written to the archive"
		live := "Import finished, 14 rows written to the archive"
		opts := Options{
			RecordedAt:      recAt,
			Now:             now,
			IndexIncomplete: true,
			RecClearCount:   func(string) int { return 12 },
		}
		v, kind, msg := MatchFieldValueVerdict("body", rec, live, opts)
		require.Equal(t, VerdictDifferent, v, "IndexIncomplete+RecClearCount>1 must stay refused: msg=%q", msg)
		require.Equal(t, KindNone, kind)
	})
}

func TestIsMeasuredEqualValue(t *testing.T) {
	positives := []struct {
		name  string
		field string
		val   string
	}{
		{"scalar_duration_ms", "duration_ms", "12"},
		{"scalar_latency_ms", "latency_ms", "12.5"},
		{"scalar_elapsed_ns", "elapsed_ns", "980000"},
		{"duration_field_bare_s", "duration", "5s"},
		{"sentence_duration_ms", "note", "done in 12 ms"},
		{"bare_duration_ms", "note", "5 ms"},
		{"sentence_duration_with_limit", "log", "query ran in 10 ms (limit 50 ms)"},
		{"nine_span_duration_log_agrees_with_diff", "log", "a=1ms b=2ms c=3ms d=4ms e=5ms f=6ms g=7ms h=8ms total=12ms"},
		{"bulkfewlines200_body", "body", "Import finished, 3 rows written to the archive"},
		{"bulkfewlines200_empty_field", "", "Import finished, 14 rows written to the archive"},
		{"size_mb_sentence", "log", "Backup exported 45.2 MB to remote archive"},
		{"size_bytes_sentence", "log", "Stream wrote 512 bytes to the buffer"},
		{"count_lines_sentence", "message", "Parser processed 42 lines from the upload"},
		{"multi_span_with_two_prose_words", "log", "Worker wrote 3 rows, 512 bytes"},
		{"count_and_duration_sentence", "log", "Import finished, 3 rows written in 12 ms"},
		{"currency_with_duration", "note", "charged $10.00 in 12 ms"},
		{"alert_exceeded_timeout_measured", "note", "Request exceeded timeout: 5003 ms"},
		{"setting_col_sentence_duration_measured", "config", "query ran in 10 ms"},
		{"setting_col_decimal_duration_measured", "config", "10.5 ms"},
	}
	for _, tc := range positives {
		t.Run("pos_"+tc.name, func(t *testing.T) {
			require.True(t, IsMeasuredEqualValue(tc.field, tc.val), "field=%q val=%q must be true", tc.field, tc.val)
		})
	}

	negatives := []struct {
		name  string
		field string
		val   string
	}{
		{"empty", "body", ""},
		{"plain_number_no_unit", "order_no", "439894"},
		{"plain_id", "id", "12"},
		{"plain_number_in_sentence", "body", "Import finished, 3 written to the archive"},
		{"plain_control_word", "body", "vxjvsh"},
		{"plain_phrase", "body", "silent harbor"},
		{"resolution_bare_s", "resolution", "15s"},
		{"model_iphone_5s", "model", "iphone 5s"},
		{"decade_1980s", "decade", "1980s"},
		{"zero_rows_not_coincidental", "body", "Import finished, 0 rows written to the archive"},
		{"zero_bytes_not_coincidental", "log", "Stream wrote 0 bytes to the buffer"},
		{"outcome_errors_excluded", "body", "Validation completed with 5 errors in payload"},
		{"setting_field_timeout_ms", "timeout_ms", "100"},
		{"setting_field_limit", "limit", "10 ms"},
		{"setting_prefix_limit_ms", "note", "limit 10 ms"},
		{"setting_prefix_timeout_ms", "note", "timeout=100ms"},
		{"setting_col_bare_int_duration", "config", "10 ms"},
		{"setting_prefix_limit_rows", "body", "Query limited to 10 rows in archive"},
		{"setting_prefix_capped_mb", "body", "Capped at 100 MB for free tier"},
		{"setting_prefix_cmp_op_rows", "body", "Query requires limit >= 10 rows"},
		{"setting_prefix_max_rows", "body", "Configured max 10 rows in export batch"},
		{"pagination_first_rows", "body", "Fetch first 10 rows from the table"},
		{"setting_field_batch_size", "batch_size", "Import finished, 3 rows written to the archive"},
		{"http_query_param", "query.q", "Import finished, 3 rows written to the archive"},
		{"bare_two_tokens_rows", "body", "3 rows"},
		{"bare_two_tokens_items", "body", "5 items"},
		{"bare_two_tokens_bytes", "body", "100 bytes"},
		{"bare_two_tokens_mb", "body", "45.2 MB"},
		{"punct_bracketed_rows", "body", "[ 3 rows ]"},
		{"punct_paren_mb", "body", "( 45.2 MB )"},
		{"single_prose_word_two_spans", "body", "Wrote 3 rows, 512 bytes"},
		{"commerce_order_items", "body", "Order confirmed with 3 items for customer"},
		{"commerce_field_order_note", "order_note", "Import finished, 3 rows written to the archive"},
		{"commerce_field_camel_db_order", "DBOrderNote", "Import finished, 3 rows written to the archive"},
		{"commerce_field_camel_sku", "SKUCount", "Import finished, 3 rows written to the archive"},
		{"setting_field_camel_http_max", "HTTPMax", "Import finished, 3 rows written to the archive"},
		{"setting_field_camel_v2max", "V2MaxRows", "Import finished, 3 rows written to the archive"},
		{"punct_paren_two_bytes_spans", "body", "(100 bytes) (200 bytes)"},
		{"kv_bare_two_spans", "body", "a=3 rows b=512 bytes"},
		{"commerce_currency_rows", "body", "Settled $10.00 across 3 rows written to archive"},
		{"capacity_provisioned_ram", "body", "Provisioned instance with 16 GB RAM"},
		{"slash_fraction_rows", "body", "Progress: 3/10 rows written to archive"},
		{"plus_prefixed_rows", "body", "Import finished, +3 rows written to archive"},
		{"json_container", "payload", `{"body":"Import finished, 3 rows written to the archive"}`},
		{"over_4096_bytes", "body", strings.Repeat("a ", 2060) + "3 rows done"},
	}
	for _, tc := range negatives {
		t.Run("neg_"+tc.name, func(t *testing.T) {
			require.False(t, IsMeasuredEqualValue(tc.field, tc.val), "field=%q val=%q must be false", tc.field, tc.val)
		})
	}
}

func TestBulkFewLines200_RecordedOrderSimulation(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 14, 15, 50, 0, time.UTC)
	now := time.Date(2026, 12, 26, 6, 45, 0, 0, time.UTC)

	// Build 200 recorded calls drawing <N> in 1..20 (deterministic LCG) and
	// 200 live calls drawing a different permutation of <N> in 1..20.
	const n = 200
	recBodies := make([]string, n)
	recCounts := make(map[string]int, 20)
	for i := 0; i < n; i++ {
		v := (i*7+3)%20 + 1
		s := fmt.Sprintf("Import finished, %d rows written to the archive", v)
		recBodies[i] = s
		recCounts[s]++
	}
	liveBodies := make([]string, n)
	liveCounts := make(map[string]int, 20)
	for i := 0; i < n; i++ {
		v := (i*13+11)%20 + 1
		s := fmt.Sprintf("Import finished, %d rows written to the archive", v)
		liveBodies[i] = s
		liveCounts[s]++
	}

	opts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownRecordedValue: func(v string) bool { return recCounts[v] > 0 },
		RecClearCount:        func(v string) int { return recCounts[v] },
		LiveClearCount:       func(v string) int { return liveCounts[v] },
	}

	// Simulate parser ranking (PG/MySQL/Redis unified):
	//   1. Fewer non-measured unclear leaves
	//   2. More non-measured equal leaves (skipping IsMeasuredEqualValue)
	//   3. Recorded order (lowest unused index)
	used := make([]bool, n)
	for callIdx := 0; callIdx < n; callIdx++ {
		live := liveBodies[callIdx]
		bestIdx := -1
		bestUnclear := 1 << 20
		bestEq := -1
		for candIdx := 0; candIdx < n; candIdx++ {
			if used[candIdx] {
				continue
			}
			rec := recBodies[candIdx]
			unclear := 0
			eq := 0
			if rec == live {
				if !IsMeasuredEqualValue("body", live) {
					eq = 1
				}
			} else {
				v, kind, _ := MatchFieldValueVerdict("body", rec, live, opts)
				if v == VerdictDifferent {
					continue
				}
				if v == VerdictUnclear && kind != KindMeasured {
					unclear = 1
				}
			}
			if bestIdx == -1 ||
				unclear < bestUnclear ||
				(unclear == bestUnclear && eq > bestEq) ||
				(unclear == bestUnclear && eq == bestEq && candIdx < bestIdx) {
				bestIdx = candIdx
				bestUnclear = unclear
				bestEq = eq
			}
		}
		require.Equal(t, callIdx, bestIdx, "call %d must pick recorded index %d in recorded order", callIdx, callIdx)
		used[bestIdx] = true
	}

	// Verify out-of-order intentional selection STILL works when a non-measured
	// word (bulklognumber200) or zero-vs-nonzero outcome distinguishes candidates.
	t.Run("bulklognumber200_out_of_order_name_still_wins", func(t *testing.T) {
		cands := []string{
			"Import finished for Yasmin, 10848 rows written to the archive",
			"Import finished for Igor, 49433 rows written to the archive",
		}
		live := "Import finished for Igor, 77777 rows written to the archive"
		v0, k0, _ := MatchFieldValueVerdict("body", cands[0], live, Options{RecordedAt: recAt, Now: now})
		v1, k1, _ := MatchFieldValueVerdict("body", cands[1], live, Options{RecordedAt: recAt, Now: now})
		require.Equal(t, VerdictUnclear, v0)
		require.Equal(t, KindNone, k0)
		require.Equal(t, VerdictUnclear, v1)
		require.Equal(t, KindMeasured, k1)
	})

	t.Run("zero_vs_nonzero_exact_match_beats_recorded_order", func(t *testing.T) {
		cands := []string{
			"Import finished, 0 rows written to the archive",
			"Import finished, 5 rows written to the archive",
		}
		live := "Import finished, 5 rows written to the archive"
		v0, k0, _ := MatchFieldValueVerdict("body", cands[0], live, Options{RecordedAt: recAt, Now: now})
		require.Equal(t, VerdictUnclear, v0)
		require.Equal(t, KindNone, k0, "0 vs 5 rows must NOT be KindMeasured")
	})
}
