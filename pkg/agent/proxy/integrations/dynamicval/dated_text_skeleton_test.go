package dynamicval

import (
	"fmt"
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
