package dynamicval

import (
	"fmt"
	"math/rand"
	"testing"
	"time"
)

func TestSameDatedTextNonDateParts(t *testing.T) {
	refRec := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	refLive := time.Date(2026, 12, 28, 14, 30, 0, 0, time.UTC)

	recSec := refRec.Unix()
	liveSec := refLive.Unix()
	recMs := refRec.UnixMilli()
	liveMs := refLive.UnixMilli()
	outOfWindowSec := refRec.Add(-49 * time.Hour).Unix()
	outOfWindowMs := refRec.Add(-49 * time.Hour).UnixMilli()

	cases := []struct {
		name string
		a    string
		refA time.Time
		b    string
		refB time.Time
		want bool
	}{
		// Separated dates & clock times (always cut, even with zero ref).
		{
			name: "same_prefix_iso_timestamp_dash_time",
			a:    "snapshot-2026-12-27T10-00-21Z",
			b:    "snapshot-2026-12-28T14-30-41Z",
			want: true,
		},
		{
			name: "same_prefix_iso_timestamp_colon_tz",
			a:    "export-2026-12-27T10:00:01.123+05:30",
			b:    "export-2026-12-28T14:30:41.999Z",
			want: true,
		},
		{
			name: "distinct_word_prefix_orders_vs_users",
			a:    "orders-2026-12-27",
			b:    "users-2026-12-28",
			want: false,
		},
		{
			name: "numbered_region_east1_vs_east2_stays_distinct",
			a:    "backup-us-east-1-2026-12-27",
			b:    "backup-us-east-2-2026-12-28",
			want: false,
		},
		{
			name: "numbered_region_east2_same_region_moved_date",
			a:    "backup-us-east-2-2026-12-27",
			b:    "backup-us-east-2-2026-12-28",
			want: true,
		},
		{
			name: "numbered_shard01_vs_shard02_stays_distinct",
			a:    "shard-01-2026-12-27",
			b:    "shard-02-2026-12-28",
			want: false,
		},
		{
			name: "numbered_shard02_same_shard_moved_date",
			a:    "shard-02-2026-12-27",
			b:    "shard-02-2026-12-28",
			want: true,
		},
		{
			name: "version_v1_vs_v2_stays_distinct",
			a:    "job-v1-2026-12-27",
			b:    "job-v2-2026-12-28",
			want: false,
		},
		{
			name: "version_v2_same_version_moved_date",
			a:    "job-v2-2026-12-27",
			b:    "job-v2-2026-12-28",
			want: true,
		},
		{
			name: "trailing_two_number_suffix_not_eaten_as_clock_time",
			a:    "backup-2026-12-27-01-02",
			b:    "backup-2026-12-28-01-03",
			want: false,
		},
		{
			name: "date_position_in_text_is_preserved",
			a:    "a-2026-12-27-b",
			b:    "a-b-2026-12-27",
			want: false,
		},
		{
			name: "standalone_clock_time_same_prefix_matches",
			a:    "tick-10:00:01Z",
			b:    "tick-14:30:41Z",
			want: true,
		},
		{
			name: "whole_year_month_matches",
			a:    "2026-12",
			b:    "2027-01",
			want: true,
		},
		{
			name: "whole_extra_date_form_matches",
			a:    "Dec 26, 2026",
			b:    "Dec 27, 2026",
			want: true,
		},
		{
			name: "plain_non_date_numbers_return_false",
			a:    "orders-12345",
			refA: refRec,
			b:    "orders-67890",
			refB: refLive,
			want: false,
		},
		{
			name: "one_dated_one_undated_returns_false",
			a:    "orders-2026-12-27",
			refA: refRec,
			b:    "orders",
			refB: refLive,
			want: false,
		},

		// --- Bare 8-digit YYYYMMDD: A, A, B + far-from-ref + zero-ref ---
		{
			name: "bare8_A_vs_A_within_48h_matches",
			a:    "etl-20261227-daily",
			refA: refRec,
			b:    "etl-20261228-daily",
			refB: refLive,
			want: true,
		},
		{
			name: "bare8_A_vs_B_within_48h_distinct_prefix",
			a:    "reports_us-east-1_20261227_100021.csv",
			refA: refRec,
			b:    "reports_us-east-2_20261228_143041.csv",
			refB: refLive,
			want: false,
		},
		{
			name: "bare8_A_vs_A_same_numbered_region_within_48h",
			a:    "reports_us-east-2_20261227_100021.csv",
			refA: refRec,
			b:    "reports_us-east-2_20261228_143041.csv",
			refB: refLive,
			want: true,
		},
		{
			name: "bare8_random_ending_within_48h_stays_distinct",
			a:    "etl-20261227-x7f3a",
			refA: refRec,
			b:    "etl-20261228-q9k2x",
			refB: refLive,
			want: false,
		},
		{
			name: "bare8_far_from_ref_account_ids_stay_distinct",
			a:    "account_20231105",
			refA: refRec,
			b:    "account_20231106",
			refB: refLive,
			want: false,
		},
		{
			name: "bare8_zero_ref_never_cut",
			a:    "etl-20261227-daily",
			b:    "etl-20261228-daily",
			want: false,
		},

		// --- Bare 10-digit Unix seconds: A, A, B + far-from-ref + 49h + zero-ref ---
		{
			name: "bare10_A_vs_A_within_48h_matches",
			a:    fmt.Sprintf("orders-%d", recSec),
			refA: refRec,
			b:    fmt.Sprintf("orders-%d", liveSec),
			refB: refLive,
			want: true,
		},
		{
			name: "bare10_A_vs_B_within_48h_distinct_number",
			a:    fmt.Sprintf("orders-1-%d", recSec),
			refA: refRec,
			b:    fmt.Sprintf("orders-2-%d", liveSec),
			refB: refLive,
			want: false,
		},
		{
			name: "bare10_far_from_ref_tenant_ids_stay_distinct",
			a:    "tenant-1712345678",
			refA: refRec,
			b:    "tenant-1798765432",
			refB: refLive,
			want: false,
		},
		{
			name: "bare10_outside_48h_boundary_49h_not_cut",
			a:    fmt.Sprintf("orders-%d", outOfWindowSec),
			refA: refRec,
			b:    fmt.Sprintf("orders-%d", liveSec),
			refB: refLive,
			want: false,
		},
		{
			name: "bare10_zero_ref_never_cut",
			a:    fmt.Sprintf("orders-%d", recSec),
			b:    fmt.Sprintf("orders-%d", liveSec),
			want: false,
		},

		// --- Bare 13-digit Unix ms: A, A, B + far-from-ref + 49h + zero-ref ---
		{
			name: "bare13_A_vs_A_within_48h_matches",
			a:    fmt.Sprintf("orders-%d", recMs),
			refA: refRec,
			b:    fmt.Sprintf("orders-%d", liveMs),
			refB: refLive,
			want: true,
		},
		{
			name: "bare13_A_vs_B_within_48h_distinct_number",
			a:    fmt.Sprintf("orders-1-%d", recMs),
			refA: refRec,
			b:    fmt.Sprintf("orders-2-%d", liveMs),
			refB: refLive,
			want: false,
		},
		{
			name: "bare13_far_from_ref_tenant_ids_stay_distinct",
			a:    "tenant-1712345678123",
			refA: refRec,
			b:    "tenant-1798765432123",
			refB: refLive,
			want: false,
		},
		{
			name: "bare13_outside_48h_boundary_49h_not_cut",
			a:    fmt.Sprintf("orders-%d", outOfWindowMs),
			refA: refRec,
			b:    fmt.Sprintf("orders-%d", liveMs),
			refB: refLive,
			want: false,
		},
		{
			name: "bare13_zero_ref_never_cut",
			a:    fmt.Sprintf("orders-%d", recMs),
			b:    fmt.Sprintf("orders-%d", liveMs),
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SameDatedTextNonDateParts(tc.a, tc.refA, tc.b, tc.refB)
			if got != tc.want {
				sa, okA := DatedTextStaticSkeleton(tc.a, tc.refA)
				sb, okB := DatedTextStaticSkeleton(tc.b, tc.refB)
				t.Fatalf("SameDatedTextNonDateParts(%q, %q) = %v, want %v (skeletons: %q/%v vs %q/%v)",
					tc.a, tc.b, got, tc.want, sa, okA, sb, okB)
			}
		})
	}
}

func TestDatedTextStaticSkeleton_BareNumbersAAB(t *testing.T) {
	refRec := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	refLive := time.Date(2026, 12, 28, 14, 30, 0, 0, time.UTC)

	// Verify A, A, B across all three bare numeric forms:
	// 1. Far-from-ref IDs keep their numeric IDs intact (hasDate == false, A == A, A != B).
	// 2. Within-48h clocks cut only the clock token (hasDate == true, A1 == A2, A != B).
	t.Run("bare8_YYYYMMDD_far_from_ref_A_A_B", func(t *testing.T) {
		sA1, okA1 := DatedTextStaticSkeleton("account_20231105", refRec)
		sA2, okA2 := DatedTextStaticSkeleton("account_20231105", refLive)
		sB, okB := DatedTextStaticSkeleton("account_20231106", refLive)
		if okA1 || okA2 || okB || sA1 != sA2 || sA1 == sB {
			t.Fatalf("far bare8 A,A,B: got (%q,%v) (%q,%v) (%q,%v)", sA1, okA1, sA2, okA2, sB, okB)
		}
	})
	t.Run("bare8_YYYYMMDD_within_48h_A_A_B", func(t *testing.T) {
		sA1, okA1 := DatedTextStaticSkeleton("account_1_20261227", refRec)
		sA2, okA2 := DatedTextStaticSkeleton("account_1_20261228", refLive)
		sB, okB := DatedTextStaticSkeleton("account_2_20261228", refLive)
		if !okA1 || !okA2 || !okB || sA1 != sA2 || sA1 == sB {
			t.Fatalf("near bare8 A,A,B: got (%q,%v) (%q,%v) (%q,%v)", sA1, okA1, sA2, okA2, sB, okB)
		}
	})
	t.Run("bare10_unix_sec_far_from_ref_A_A_B", func(t *testing.T) {
		sA1, okA1 := DatedTextStaticSkeleton("tenant-1712345678", refRec)
		sA2, okA2 := DatedTextStaticSkeleton("tenant-1712345678", refLive)
		sB, okB := DatedTextStaticSkeleton("tenant-1798765432", refLive)
		if okA1 || okA2 || okB || sA1 != sA2 || sA1 == sB {
			t.Fatalf("far bare10 A,A,B: got (%q,%v) (%q,%v) (%q,%v)", sA1, okA1, sA2, okA2, sB, okB)
		}
	})
	t.Run("bare10_unix_sec_within_48h_A_A_B", func(t *testing.T) {
		sA1, okA1 := DatedTextStaticSkeleton(fmt.Sprintf("tenant-a-%d", refRec.Unix()), refRec)
		sA2, okA2 := DatedTextStaticSkeleton(fmt.Sprintf("tenant-a-%d", refLive.Unix()), refLive)
		sB, okB := DatedTextStaticSkeleton(fmt.Sprintf("tenant-b-%d", refLive.Unix()), refLive)
		if !okA1 || !okA2 || !okB || sA1 != sA2 || sA1 == sB {
			t.Fatalf("near bare10 A,A,B: got (%q,%v) (%q,%v) (%q,%v)", sA1, okA1, sA2, okA2, sB, okB)
		}
	})
	t.Run("bare13_unix_ms_far_from_ref_A_A_B", func(t *testing.T) {
		sA1, okA1 := DatedTextStaticSkeleton("tenant-1712345678123", refRec)
		sA2, okA2 := DatedTextStaticSkeleton("tenant-1712345678123", refLive)
		sB, okB := DatedTextStaticSkeleton("tenant-1798765432123", refLive)
		if okA1 || okA2 || okB || sA1 != sA2 || sA1 == sB {
			t.Fatalf("far bare13 A,A,B: got (%q,%v) (%q,%v) (%q,%v)", sA1, okA1, sA2, okA2, sB, okB)
		}
	})
	t.Run("bare13_unix_ms_within_48h_A_A_B", func(t *testing.T) {
		sA1, okA1 := DatedTextStaticSkeleton(fmt.Sprintf("tenant-a-%d", refRec.UnixMilli()), refRec)
		sA2, okA2 := DatedTextStaticSkeleton(fmt.Sprintf("tenant-a-%d", refLive.UnixMilli()), refLive)
		sB, okB := DatedTextStaticSkeleton(fmt.Sprintf("tenant-b-%d", refLive.UnixMilli()), refLive)
		if !okA1 || !okA2 || !okB || sA1 != sA2 || sA1 == sB {
			t.Fatalf("near bare13 A,A,B: got (%q,%v) (%q,%v) (%q,%v)", sA1, okA1, sA2, okA2, sB, okB)
		}
	})
}

func TestMatchDatedTextVerdict(t *testing.T) {
	refRec := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	refLive := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	recMs := refRec.UnixMilli()
	liveMs := refLive.UnixMilli()
	recSec := refRec.Unix()
	liveSec := refLive.Unix()
	opts := Options{RecordedAt: refRec, Now: refLive}

	cases := []struct {
		name        string
		recVal      string
		liveVal     string
		opts        Options
		wantVerdict Verdict
		wantDated   bool
	}{
		{
			name:        "identical_skeleton_calendar_date",
			recVal:      "backup-us-east-1-2026-12-20",
			liveVal:     "backup-us-east-1-2026-12-27",
			opts:        opts,
			wantVerdict: VerdictAppMinted,
			wantDated:   true,
		},
		{
			name:        "pure_fractional_epoch",
			recVal:      fmt.Sprintf("%d.123", recSec),
			liveVal:     fmt.Sprintf("%d.987", liveSec),
			opts:        opts,
			wantVerdict: VerdictAppMinted,
			wantDated:   true,
		},
		{
			name:        "epoch_short_digit_suffix_3_digits",
			recVal:      fmt.Sprintf("ORD-%d-109", recMs),
			liveVal:     fmt.Sprintf("ORD-%d-585", liveMs),
			opts:        opts,
			wantVerdict: VerdictUnclear,
			wantDated:   true,
		},
		{
			name:        "epoch_short_digit_suffix_6_digits",
			recVal:      fmt.Sprintf("ORD-%d-109234", recMs),
			liveVal:     fmt.Sprintf("ORD-%d-58", liveMs),
			opts:        opts,
			wantVerdict: VerdictUnclear,
			wantDated:   true,
		},
		{
			name:        "epoch_same_len_alpha_6_with_equal_ext",
			recVal:      fmt.Sprintf("%d-krkrmx.jpg", recMs),
			liveVal:     fmt.Sprintf("%d-uaystm.jpg", liveMs),
			opts:        opts,
			wantVerdict: VerdictUnclear,
			wantDated:   true,
		},
		{
			name:        "epoch_same_len_alpha_9_with_equal_ext",
			recVal:      fmt.Sprintf("%d-xfoqxvqbf.jpg", recMs),
			liveVal:     fmt.Sprintf("%d-sblkeiboa.jpg", liveMs),
			opts:        opts,
			wantVerdict: VerdictUnclear,
			wantDated:   true,
		},
		{
			name:        "customer_after_epoch_acme_vs_globex_different",
			recVal:      fmt.Sprintf("report-%d-acme.pdf", recMs),
			liveVal:     fmt.Sprintf("report-%d-globex.pdf", liveMs),
			opts:        opts,
			wantVerdict: VerdictDifferent,
			wantDated:   true,
		},
		{
			name:        "region_after_epoch_us_east_1_vs_2_different",
			recVal:      fmt.Sprintf("%d-us-east-1", recMs),
			liveVal:     fmt.Sprintf("%d-us-east-2", liveMs),
			opts:        opts,
			wantVerdict: VerdictDifferent,
			wantDated:   true,
		},
		{
			name:        "tenant_after_epoch_tenant_7_vs_8_different",
			recVal:      fmt.Sprintf("export_%d_tenant-7", recMs),
			liveVal:     fmt.Sprintf("export_%d_tenant-8", liveMs),
			opts:        opts,
			wantVerdict: VerdictDifferent,
			wantDated:   true,
		},
		{
			name:        "prefix_diff_amit_vs_zara_different",
			recVal:      fmt.Sprintf("amit_%d_47ona3", recMs),
			liveVal:     fmt.Sprintf("zara_%d_q9zzz1", liveMs),
			opts:        opts,
			wantVerdict: VerdictDifferent,
			wantDated:   true,
		},
		{
			name:        "same_prefix_amit_random_suffix_unclear",
			recVal:      fmt.Sprintf("amit_%d_47ona3", recMs),
			liveVal:     fmt.Sprintf("amit_%d_q9zzz1", liveMs),
			opts:        opts,
			wantVerdict: VerdictUnclear,
			wantDated:   true,
		},
		{
			name:        "different_file_ext_different",
			recVal:      fmt.Sprintf("%d-krkrmx.jpg", recMs),
			liveVal:     fmt.Sprintf("%d-uaystm.png", liveMs),
			opts:        opts,
			wantVerdict: VerdictDifferent,
			wantDated:   true,
		},
		{
			name:        "short_alpha_5_same_len_different",
			recVal:      fmt.Sprintf("report-%d-alpha.pdf", recMs),
			liveVal:     fmt.Sprintf("report-%d-bravo.pdf", liveMs),
			opts:        opts,
			wantVerdict: VerdictDifferent,
			wantDated:   true,
		},
		{
			name:        "calendar_date_short_digit_suffix_unclear",
			recVal:      "ORD-2026-12-20-109",
			liveVal:     "ORD-2026-12-27-585",
			opts:        opts,
			wantVerdict: VerdictUnclear,
			wantDated:   true,
		},
		{
			name:        "calendar_date_compact8_short_digit_other_day_unclear",
			recVal:      "ORD-20261220-4821",
			liveVal:     "ORD-20261227-7302",
			opts:        opts,
			wantVerdict: VerdictUnclear,
			wantDated:   true,
		},
		{
			name:        "calendar_date_compact8_short_digit_same_day_unclear",
			recVal:      "ORD-20261220-4821",
			liveVal:     "ORD-20261220-7302",
			opts:        Options{RecordedAt: refRec, Now: refRec},
			wantVerdict: VerdictUnclear,
			wantDated:   true,
		},
		{
			name:        "calendar_date_9_digit_suffix_unclear",
			recVal:      "INV-20261220-123456789.pdf",
			liveVal:     "INV-20261227-987654321.pdf",
			opts:        opts,
			wantVerdict: VerdictUnclear,
			wantDated:   true,
		},
		{
			name:        "calendar_date_diff_prefix_stays_different",
			recVal:      "ORD-20261220-4821",
			liveVal:     "INV-20261227-7302",
			opts:        opts,
			wantVerdict: VerdictDifferent,
			wantDated:   true,
		},
		{
			name:        "calendar_date_v1_vs_v2_stays_different",
			recVal:      "job-2026-12-20-v1",
			liveVal:     "job-2026-12-27-v2",
			opts:        opts,
			wantVerdict: VerdictDifferent,
			wantDated:   true,
		},
		{
			name:        "epoch_4char_mixed_same_day_unclear",
			recVal:      fmt.Sprintf("%d-x7k2.jpg", recMs),
			liveVal:     fmt.Sprintf("%d-q9m4.jpg", recMs+1000),
			opts:        Options{RecordedAt: refRec, Now: refRec.Add(time.Second)},
			wantVerdict: VerdictUnclear,
			wantDated:   true,
		},
		{
			name:        "epoch_3char_one_side_mixed_unclear",
			recVal:      fmt.Sprintf("up-%d-a1b.png", recMs),
			liveVal:     fmt.Sprintf("up-%d-xyz.png", liveMs),
			opts:        opts,
			wantVerdict: VerdictUnclear,
			wantDated:   true,
		},
		{
			name:        "epoch_5char_one_side_mixed_unclear",
			recVal:      fmt.Sprintf("up-%d-x7k2p", recMs),
			liveVal:     fmt.Sprintf("up-%d-98765", liveMs),
			opts:        opts,
			wantVerdict: VerdictUnclear,
			wantDated:   true,
		},
		{
			name:        "epoch_2char_v1_v2_stays_different",
			recVal:      fmt.Sprintf("job-%d-v1", recMs),
			liveVal:     fmt.Sprintf("job-%d-v2", liveMs),
			opts:        opts,
			wantVerdict: VerdictDifferent,
			wantDated:   true,
		},
		{
			name:        "calendar_date_same_len_alpha_stays_different",
			recVal:      "2026-12-20-krkrmx.jpg",
			liveVal:     "2026-12-27-uaystm.jpg",
			opts:        opts,
			wantVerdict: VerdictDifferent,
			wantDated:   true,
		},
		{
			name:        "multi_word_prose_not_dated_identifier",
			recVal:      "Created at 2026-12-20 by alice",
			liveVal:     "Created at 2026-12-27 by bob",
			opts:        opts,
			wantVerdict: VerdictUnclear,
			wantDated:   false,
		},
		{
			name:        "far_numeric_id_not_dated",
			recVal:      "tenant-1712345678",
			liveVal:     "tenant-1798765432",
			opts:        opts,
			wantVerdict: VerdictDifferent,
			wantDated:   false,
		},
		{
			name:        "mock_replay_refuses_changed_dated_text",
			recVal:      fmt.Sprintf("ORD-%d-109", recMs),
			liveVal:     fmt.Sprintf("ORD-%d-585", liveMs),
			opts:        Options{RecordedAt: refRec, Now: refLive, MockReplay: true},
			wantVerdict: VerdictDifferent,
			wantDated:   true,
		},
		{
			name:    "known_value_refuses_epoch_suffix",
			recVal:  fmt.Sprintf("ORD-%d-109", recMs),
			liveVal: fmt.Sprintf("ORD-%d-585", liveMs),
			opts: Options{
				RecordedAt: refRec,
				Now:        refLive,
				IsKnownValue: func(s string) bool {
					return s == fmt.Sprintf("ORD-%d-585", liveMs)
				},
			},
			wantVerdict: VerdictDifferent,
			wantDated:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, isDated, reason := MatchDatedTextVerdict(tc.recVal, tc.liveVal, tc.opts)
			if v != tc.wantVerdict || isDated != tc.wantDated {
				t.Fatalf("MatchDatedTextVerdict(%q, %q) = (%s, %v, %q), want (%s, %v)",
					tc.recVal, tc.liveVal, v, isDated, reason, tc.wantVerdict, tc.wantDated)
			}
		})
	}

	// Verify 0 VerdictDifferent across 5 x 1,000 random "<epoch>-<random>" pairs.
	t.Run("five_forms_1000_random_pairs_zero_different", func(t *testing.T) {
		const b36 = "0123456789abcdefghijklmnopqrstuvwxyz"
		const hexChars = "0123456789abcdef"
		const nanoChars = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz_-"
		randFrom := func(rng *rand.Rand, alphabet string, n int) string {
			buf := make([]byte, n)
			for i := range buf {
				buf[i] = alphabet[rng.Intn(len(alphabet))]
			}
			return string(buf)
		}
		forms := []struct {
			name string
			gen  func(*rand.Rand, int64) string
		}{
			{"base36_slice6_jpg", func(r *rand.Rand, ms int64) string { return fmt.Sprintf("%d-%s.jpg", ms, randFrom(r, b36, 6)) }},
			{"base36_substr9_jpg", func(r *rand.Rand, ms int64) string { return fmt.Sprintf("%d-%s.jpg", ms, randFrom(r, b36, 9)) }},
			{"random_bytes4_hex", func(r *rand.Rand, ms int64) string { return fmt.Sprintf("%d-%s", ms, randFrom(r, hexChars, 8)) }},
			{"ord_ms_rand3", func(r *rand.Rand, ms int64) string { return fmt.Sprintf("ORD-%d-%03d", ms, r.Intn(1000)) }},
			{"ms_nanoid_png", func(r *rand.Rand, ms int64) string { return fmt.Sprintf("%d-%s.png", ms, randFrom(r, nanoChars, 21)) }},
		}
		rng := rand.New(rand.NewSource(2026122801))
		for _, f := range forms {
			diffCount := 0
			for i := 0; i < 1000; i++ {
				a := f.gen(rng, recMs+int64(i*17))
				b := f.gen(rng, liveMs+int64(i*17))
				v, isDated, _ := MatchDatedTextVerdict(a, b, opts)
				if !isDated || v == VerdictDifferent {
					if diffCount < 3 {
						t.Errorf("%s pair %d (%q vs %q): got (%s, %v), want dated non-different", f.name, i, a, b, v, isDated)
					}
					diffCount++
				}
			}
			if diffCount != 0 {
				t.Fatalf("%s: %d/1000 VerdictDifferent, want 0", f.name, diffCount)
			}
		}
	})
}
