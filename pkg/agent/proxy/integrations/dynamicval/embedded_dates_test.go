package dynamicval

import (
	"testing"
	"time"
)

func TestDiffersOnlyInEmbeddedDate_AllShapes(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	baseOpts := Options{RecordedAt: recAt, Now: now}

	yearTurnOpts := Options{
		RecordedAt: time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC),
		Now:        time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC),
	}
	nextMonthOpts := Options{
		RecordedAt: time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
		Now:        time.Date(2027, 1, 5, 10, 0, 0, 0, time.UTC),
	}

	tests := []struct {
		name          string
		rec           string
		live          string
		opts          Options
		wantMatched   bool
		wantSameClock bool
	}{
		// 1. Hive partition paths (padded, unpadded, short keys, year-month, dt=).
		{
			name:          "hive_year_month_day_padded_same_clock",
			rec:           "s3://lake/events/year=2026/month=12/day=24/part-0.parquet",
			live:          "s3://lake/events/year=2026/month=12/day=25/part-0.parquet",
			opts:          baseOpts,
			wantMatched:   true,
			wantSameClock: true,
		},
		{
			name:          "hive_year_month_day_unpadded_year_turn",
			rec:           "s3://lake/events/year=2026/month=12/day=31/part-0.parquet",
			live:          "s3://lake/events/year=2027/month=1/day=1/part-0.parquet",
			opts:          yearTurnOpts,
			wantMatched:   true,
			wantSameClock: true,
		},
		{
			name:          "hive_short_y_m_d_same_clock",
			rec:           "s3://lake/events/y=2026/m=12/d=24/data.parquet",
			live:          "s3://lake/events/y=2026/m=12/d=25/data.parquet",
			opts:          baseOpts,
			wantMatched:   true,
			wantSameClock: true,
		},
		{
			name:          "hive_dt_iso_same_clock",
			rec:           "s3://lake/events/dt=2026-12-24/data.parquet",
			live:          "s3://lake/events/dt=2026-12-25/data.parquet",
			opts:          baseOpts,
			wantMatched:   true,
			wantSameClock: true,
		},
		{
			name:          "hive_year_month_only_same_clock",
			rec:           "s3://lake/rollup/year=2026/month=12/summary.parquet",
			live:          "s3://lake/rollup/year=2027/month=01/summary.parquet",
			opts:          nextMonthOpts,
			wantMatched:   true,
			wantSameClock: true,
		},
		{
			name:          "hive_wrong_clock_distance",
			rec:           "s3://lake/events/year=2026/month=12/day=20/part-0.parquet",
			live:          "s3://lake/events/year=2026/month=12/day=25/part-0.parquet",
			opts:          baseOpts,
			wantMatched:   true,
			wantSameClock: false,
		},
		{
			name:          "hive_mismatched_key_style_rejected",
			rec:           "s3://lake/events/year=2026/month=12/day=24/part-0.parquet",
			live:          "s3://lake/events/y=2026/m=12/d=25/part-0.parquet",
			opts:          baseOpts,
			wantMatched:   false,
			wantSameClock: false,
		},
		{
			name:          "hive_invalid_calendar_day_rejected",
			rec:           "s3://lake/events/year=2026/month=02/day=30/part-0.parquet",
			live:          "s3://lake/events/year=2026/month=02/day=28/part-0.parquet",
			opts:          baseOpts,
			wantMatched:   false,
			wantSameClock: false,
		},

		// 2. Year-month (2026-12, 2026/12).
		{
			name:          "year_month_dash_same_clock",
			rec:           "billing-2026-12.csv",
			live:          "billing-2027-01.csv",
			opts:          nextMonthOpts,
			wantMatched:   true,
			wantSameClock: true,
		},
		{
			name:          "year_month_slash_same_clock",
			rec:           "archive/2026/12/ledger.json",
			live:          "archive/2027/01/ledger.json",
			opts:          nextMonthOpts,
			wantMatched:   true,
			wantSameClock: true,
		},
		{
			name:          "year_month_invalid_month_rejected",
			rec:           "billing-2026-13.csv",
			live:          "billing-2026-12.csv",
			opts:          nextMonthOpts,
			wantMatched:   false,
			wantSameClock: false,
		},
		{
			name:          "year_month_out_of_range_year_rejected",
			rec:           "billing-1969-12.csv",
			live:          "billing-1969-11.csv",
			opts:          nextMonthOpts,
			wantMatched:   false,
			wantSameClock: false,
		},

		// 3. English prose dates (strictly calendar-validated).
		{
			name:          "prose_short_month_comma_same_clock",
			rec:           "Daily digest for Dec 24, 2026",
			live:          "Daily digest for Dec 25, 2026",
			opts:          baseOpts,
			wantMatched:   true,
			wantSameClock: true,
		},
		{
			name:          "prose_day_short_month_year_same_clock",
			rec:           "Statement 24 Dec 2026 final",
			live:          "Statement 25 Dec 2026 final",
			opts:          baseOpts,
			wantMatched:   true,
			wantSameClock: true,
		},
		{
			name:          "prose_weekday_month_day_year_same_clock",
			rec:           "Generated on Thu Dec 24 2026",
			live:          "Generated on Fri Dec 25 2026",
			opts:          baseOpts,
			wantMatched:   true,
			wantSameClock: true,
		},
		{
			name:          "prose_full_month_comma_same_clock",
			rec:           "Summary for December 24, 2026",
			live:          "Summary for December 25, 2026",
			opts:          baseOpts,
			wantMatched:   true,
			wantSameClock: true,
		},
		{
			name:          "prose_day_full_month_year_same_clock",
			rec:           "Issued 24 December 2026",
			live:          "Issued 25 December 2026",
			opts:          baseOpts,
			wantMatched:   true,
			wantSameClock: true,
		},
		{
			name:          "prose_invalid_day_50_rejected",
			rec:           "Digest for May 50, 2026",
			live:          "Digest for May 25, 2026",
			opts:          baseOpts,
			wantMatched:   false,
			wantSameClock: false,
		},
		{
			name:          "prose_non_leap_feb_29_rejected",
			rec:           "Digest for Feb 29, 2026",
			live:          "Digest for Feb 28, 2026",
			opts:          baseOpts,
			wantMatched:   false,
			wantSameClock: false,
		},
		{
			name:          "prose_may_i_help_not_a_date",
			rec:           "May I help you today?",
			live:          "Can I help you today?",
			opts:          baseOpts,
			wantMatched:   false,
			wantSameClock: false,
		},

		// 4. Unpadded slash dates (single consistent order; ambiguous stays sameClock=false).
		{
			name:          "slash_unambiguous_mdy_same_clock",
			rec:           "report 12/24/2026 ready",
			live:          "report 12/25/2026 ready",
			opts:          baseOpts,
			wantMatched:   true,
			wantSameClock: true,
		},
		{
			name:          "slash_unambiguous_dmy_same_clock",
			rec:           "report 24/12/2026 ready",
			live:          "report 25/12/2026 ready",
			opts:          baseOpts,
			wantMatched:   true,
			wantSameClock: true,
		},
		{
			name:          "slash_unpadded_disambiguated_mdy",
			rec:           "window 12/9/2026 to 12/24/2026",
			live:          "window 12/10/2026 to 12/25/2026",
			opts:          baseOpts,
			wantMatched:   true,
			wantSameClock: true,
		},
		{
			name:          "slash_unpadded_disambiguated_dmy",
			rec:           "window 9/12/2026 to 24/12/2026",
			live:          "window 10/12/2026 to 25/12/2026",
			opts:          baseOpts,
			wantMatched:   true,
			wantSameClock: true,
		},
		{
			name:          "slash_ambiguous_both_orders_fit_never_guesses_clock",
			rec:           "run 12/9/2026 complete",
			live:          "run 11/8/2026 complete",
			opts:          baseOpts,
			wantMatched:   true,
			wantSameClock: false,
		},
		{
			name:          "slash_ambiguous_adjacent_day_still_unclear_clock",
			rec:           "run 9/12/2026 complete",
			live:          "run 10/12/2026 complete",
			opts:          Options{RecordedAt: time.Date(2026, 9, 12, 10, 0, 0, 0, time.UTC), Now: time.Date(2026, 10, 12, 10, 0, 0, 0, time.UTC)},
			wantMatched:   true,
			wantSameClock: false,
		},
		{
			name:          "slash_mixed_mdy_vs_dmy_rejected",
			rec:           "report 12/24/2026 ready",
			live:          "report 25/12/2026 ready",
			opts:          baseOpts,
			wantMatched:   false,
			wantSameClock: false,
		},

		// 5. Prefixed/suffixed textkey strings + counter-rows.
		{
			name:          "textkey_visits_iso_same_clock",
			rec:           "visits:2026-12-24",
			live:          "visits:2026-12-25",
			opts:          baseOpts,
			wantMatched:   true,
			wantSameClock: true,
		},
		{
			name:          "textkey_stats_compact_same_clock",
			rec:           "stats:20261224",
			live:          "stats:20261225",
			opts:          baseOpts,
			wantMatched:   true,
			wantSameClock: true,
		},
		{
			name:          "textkey_visits_user_same_prefix_same_clock",
			rec:           "visits:user-7:2026-12-24",
			live:          "visits:user-7:2026-12-25",
			opts:          baseOpts,
			wantMatched:   true,
			wantSameClock: true,
		},
		{
			name:          "textkey_report_suffixed_v1_same_clock",
			rec:           "report_2026-12-24_v1",
			live:          "report_2026-12-25_v1",
			opts:          baseOpts,
			wantMatched:   true,
			wantSameClock: true,
		},
		{
			name:          "counter_row_different_user_prefix_rejected",
			rec:           "visits:user-7:2026-12-24",
			live:          "visits:user-8:2026-12-25",
			opts:          baseOpts,
			wantMatched:   false,
			wantSameClock: false,
		},
		{
			name:          "counter_row_invoice_vs_stats_prefix_rejected",
			rec:           "invoice:20261224",
			live:          "stats:20261224",
			opts:          baseOpts,
			wantMatched:   false,
			wantSameClock: false,
		},
		{
			name:          "counter_row_invoice_prefixed_8_digit_id_rejected",
			rec:           "invoice:20261224",
			live:          "invoice:20261225",
			opts:          baseOpts,
			wantMatched:   false,
			wantSameClock: false,
		},
		{
			name:          "counter_row_non_calendar_field_name_rejects_compact_8_digit",
			rec:           "stats:20261224",
			live:          "stats:20261225",
			opts:          Options{FieldName: "invoice_id", RecordedAt: recAt, Now: now},
			wantMatched:   false,
			wantSameClock: false,
		},
		{
			name:          "counter_row_bare_10_digit_epoch_rejected",
			rec:           "1798200000",
			live:          "1798200010",
			opts:          baseOpts,
			wantMatched:   false,
			wantSameClock: false,
		},
		{
			name:          "counter_row_bare_15_digit_id_rejected",
			rec:           "851000000000000",
			live:          "851000000000001",
			opts:          baseOpts,
			wantMatched:   false,
			wantSameClock: false,
		},
		{
			name:          "counter_row_bare_12_digit_id_rejected",
			rec:           "202612240017",
			live:          "202612240018",
			opts:          baseOpts,
			wantMatched:   false,
			wantSameClock: false,
		},
		{
			name:          "counter_row_identical_strings_false",
			rec:           "visits:2026-12-24",
			live:          "visits:2026-12-24",
			opts:          baseOpts,
			wantMatched:   false,
			wantSameClock: false,
		},
		{
			name:          "known_live_date_blocks_same_clock_without_mutating_known_set",
			rec:           "visits:2026-12-24",
			live:          "visits:2026-12-25",
			opts:          Options{RecordedAt: recAt, Now: now, IsKnownDate: func(v string) bool { return v == "2026-12-25" }},
			wantMatched:   true,
			wantSameClock: false,
		},
		// Format/padding consistency and unmoved date across day boundary.
		{
			name:          "hive_padded_vs_unpadded_rejected",
			rec:           "s3://lake/year=2026/month=01/day=05/p.parquet",
			live:          "s3://lake/year=2026/month=1/day=5/p.parquet",
			opts:          baseOpts,
			wantMatched:   false,
			wantSameClock: false,
		},
		{
			name:          "prose_short_dmy_vs_full_mdy_rejected",
			rec:           "Report 24 Dec 2026",
			live:          "Report December 25, 2026",
			opts:          baseOpts,
			wantMatched:   false,
			wantSameClock: false,
		},
		{
			name:          "prose_mdy_vs_dmy_same_day_rejected",
			rec:           "Report Dec 24, 2026",
			live:          "Report 24 Dec 2026",
			opts:          baseOpts,
			wantMatched:   false,
			wantSameClock: false,
		},
		{
			name:          "prose_case_only_unmoved_on_day_d_plus_1_not_same_clock",
			rec:           "Digest dec 24, 2026",
			live:          "Digest Dec 24, 2026",
			opts:          baseOpts,
			wantMatched:   true,
			wantSameClock: false,
		},
		{
			name:          "prose_without_weekday_vs_with_weekday_rejected",
			rec:           "Report Dec 24, 2026",
			live:          "Report Fri Dec 25 2026",
			opts:          baseOpts,
			wantMatched:   false,
			wantSameClock: false,
		},
		{
			name:          "prose_wrong_weekday_for_calendar_date_rejected",
			rec:           "Generated on Mon Dec 24 2026",
			live:          "Generated on Tue Dec 25 2026",
			opts:          baseOpts,
			wantMatched:   false,
			wantSameClock: false,
		},
		{
			name:          "slash_padded_vs_unpadded_rejected",
			rec:           "report 12/09/2026 ready",
			live:          "report 12/9/2026 ready",
			opts:          baseOpts,
			wantMatched:   false,
			wantSameClock: false,
		},
		// Incomplete index and known-origin checks (full WasAnsweredBefore + raw span).
		{
			name:          "index_incomplete_blocks_same_clock",
			rec:           "visits:2026-12-24",
			live:          "visits:2026-12-25",
			opts:          Options{RecordedAt: recAt, Now: now, IndexIncomplete: true},
			wantMatched:   true,
			wantSameClock: false,
		},
		{
			name: "was_answered_before_full_string_blocks_same_clock",
			rec:  "visits:2026-12-24",
			live: "visits:2026-12-25",
			opts: Options{
				RecordedAt:        recAt,
				Now:               now,
				WasAnsweredBefore: func(v string, _ time.Time) bool { return v == "visits:2026-12-25" },
			},
			wantMatched:   true,
			wantSameClock: false,
		},
		{
			name: "raw_span_known_value_compact_blocks_same_clock",
			rec:  "stats:20261223",
			live: "stats:20261224",
			opts: Options{
				RecordedAt:   recAt,
				Now:          now,
				IsKnownValue: func(v string) bool { return v == "20261224" },
			},
			wantMatched:   true,
			wantSameClock: false,
		},
		{
			name: "raw_span_known_value_prose_blocks_same_clock",
			rec:  "Digest for Dec 23, 2026",
			live: "Digest for Dec 24, 2026",
			opts: Options{
				RecordedAt:   recAt,
				Now:          now,
				IsKnownValue: func(v string) bool { return v == "Dec 24, 2026" },
			},
			wantMatched:   true,
			wantSameClock: false,
		},
		{
			name: "raw_span_known_value_slash_blocks_same_clock",
			rec:  "report 12/23/2026 ready",
			live: "report 12/24/2026 ready",
			opts: Options{
				RecordedAt:   recAt,
				Now:          now,
				IsKnownValue: func(v string) bool { return v == "12/24/2026" },
			},
			wantMatched:   true,
			wantSameClock: false,
		},
		{
			name: "raw_span_was_answered_before_prose_blocks_same_clock",
			rec:  "Digest for Dec 24, 2026",
			live: "Digest for Dec 25, 2026",
			opts: Options{
				RecordedAt:        recAt,
				Now:               now,
				WasAnsweredBefore: func(v string, _ time.Time) bool { return v == "Dec 25, 2026" },
			},
			wantMatched:   true,
			wantSameClock: false,
		},
		// Calendar metric prefixes and separated entity IDs allowed; non-calendar prefixes rejected.
		{
			name:          "textkey_daily_count_compact_allowed",
			rec:           "daily_count:20261224",
			live:          "daily_count:20261225",
			opts:          baseOpts,
			wantMatched:   true,
			wantSameClock: true,
		},
		{
			name:          "textkey_rl_user_id_compact_allowed",
			rec:           "rl:user-7:20261224",
			live:          "rl:user-7:20261225",
			opts:          baseOpts,
			wantMatched:   true,
			wantSameClock: true,
		},
		{
			name:          "counter_row_inv_year_month_rejected",
			rec:           "INV-2026-11",
			live:          "INV-2026-12",
			opts:          nextMonthOpts,
			wantMatched:   false,
			wantSameClock: false,
		},
		{
			name:          "counter_row_order_prefixed_8_digit_id_rejected",
			rec:           "order:20261224",
			live:          "order:20261225",
			opts:          baseOpts,
			wantMatched:   false,
			wantSameClock: false,
		},
		{
			name:          "counter_row_ticket_prefixed_8_digit_id_rejected",
			rec:           "ticket:20261224",
			live:          "ticket:20261225",
			opts:          baseOpts,
			wantMatched:   false,
			wantSameClock: false,
		},
		{
			name:          "counter_row_invoice_hash_8_digit_id_rejected",
			rec:           "invoice#20261224",
			live:          "invoice#20261225",
			opts:          baseOpts,
			wantMatched:   false,
			wantSameClock: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			matched, sameClock := DiffersOnlyInEmbeddedDate(tc.rec, tc.live, tc.opts)
			if matched != tc.wantMatched || sameClock != tc.wantSameClock {
				t.Fatalf("DiffersOnlyInEmbeddedDate(%q, %q) = (matched=%v, sameClock=%v), want (matched=%v, sameClock=%v)",
					tc.rec, tc.live, matched, sameClock, tc.wantMatched, tc.wantSameClock)
			}
		})
	}
}

func TestMaskEmbeddedDatesForTemplate(t *testing.T) {
	pairs := []struct {
		name      string
		a         string
		b         string
		wantEqual bool
		wantMin   int
	}{
		{
			name:      "hive_partitions_mask_equally",
			a:         "s3://bucket/year=2026/month=12/day=24/part.parquet",
			b:         "s3://bucket/year=2027/month=1/day=1/part.parquet",
			wantEqual: true,
			wantMin:   1,
		},
		{
			name:      "english_prose_dates_mask_equally",
			a:         "Report for Dec 23, 2026 (final)",
			b:         "Report for Dec 24, 2026 (final)",
			wantEqual: true,
			wantMin:   1,
		},
		{
			name:      "prefixed_textkey_masks_equally",
			a:         "stats:20261224",
			b:         "stats:20261225",
			wantEqual: true,
			wantMin:   1,
		},
		{
			name:      "invoice_prefix_not_masked",
			a:         "invoice:20261224",
			b:         "invoice:20261225",
			wantEqual: false,
			wantMin:   0,
		},
	}
	for _, tc := range pairs {
		t.Run(tc.name, func(t *testing.T) {
			ma, ca := MaskEmbeddedDatesForTemplate(tc.a)
			mb, cb := MaskEmbeddedDatesForTemplate(tc.b)
			if tc.wantMin > 0 && (ca < tc.wantMin || cb < tc.wantMin) {
				t.Fatalf("expected >= %d masked spans, got (%d, %d) for (%q, %q)", tc.wantMin, ca, cb, ma, mb)
			}
			if tc.wantMin == 0 && (ca != 0 || cb != 0) {
				t.Fatalf("expected 0 masked spans, got (%d, %d) for (%q, %q)", ca, cb, ma, mb)
			}
			if (ma == mb) != tc.wantEqual {
				t.Fatalf("masked equal = %v (%q vs %q), want %v", ma == mb, ma, mb, tc.wantEqual)
			}
		})
	}
}

func TestContainsEmbeddedDate(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"stats:20261224", true},
		{"daily_count:20261224", true},
		{"rl:user-7:20261224", true},
		{"visits:2026-12-24", true},
		{"s3://bucket/year=2026/month=12/day=24/part.parquet", true},
		{"Report for Dec 24, 2026", true},
		{"invoice:20261224", false},
		{"invoice#20261224", false},
		{"order:20261224", false},
		{"ticket:20261224", false},
		{"INV-2026-11", false},
		{"1798200000", false},
		{"plain-key", false},
	}
	for _, tc := range cases {
		if got := ContainsEmbeddedDate(tc.in); got != tc.want {
			t.Errorf("ContainsEmbeddedDate(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
