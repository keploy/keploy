package dynamicval

import "testing"

func TestSameDatedTextNonDateParts(t *testing.T) {
	cases := []struct {
		name string
		a    string
		b    string
		want bool
	}{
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
			name: "random_ending_after_compact_date_stays_distinct",
			a:    "etl-20261227-x7f3a",
			b:    "etl-20261228-q9k2x",
			want: false,
		},
		{
			name: "same_static_suffix_after_compact_date_matches",
			a:    "etl-20261227-daily",
			b:    "etl-20261228-daily",
			want: true,
		},
		{
			name: "date_position_in_text_is_preserved",
			a:    "a-2026-12-27-b",
			b:    "a-b-2026-12-27",
			want: false,
		},
		{
			name: "unix_epoch_with_same_prefix_matches",
			a:    "orders-1735293600",
			b:    "orders-1735380000",
			want: true,
		},
		{
			name: "unix_epoch_with_distinct_number_stays_distinct",
			a:    "orders-1-1735293600",
			b:    "orders-2-1735380000",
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
			b:    "orders-67890",
			want: false,
		},
		{
			name: "plain_10digit_order_id_stays_distinct",
			a:    "order-1000000001",
			b:    "order-1000000002",
			want: false,
		},
		{
			name: "one_dated_one_undated_returns_false",
			a:    "orders-2026-12-27",
			b:    "orders",
			want: false,
		},
		{
			name: "http_path_segment_with_dated_prefix_and_numbered_region",
			a:    "reports_us-east-1_20261227_100021.csv",
			b:    "reports_us-east-2_20261228_143041.csv",
			want: false,
		},
		{
			name: "http_path_segment_same_numbered_region_moved_date_time",
			a:    "reports_us-east-2_20261227_100021.csv",
			b:    "reports_us-east-2_20261228_143041.csv",
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SameDatedTextNonDateParts(tc.a, tc.b)
			if got != tc.want {
				sa, okA := DatedTextStaticSkeleton(tc.a)
				sb, okB := DatedTextStaticSkeleton(tc.b)
				t.Fatalf("SameDatedTextNonDateParts(%q, %q) = %v, want %v (skeletons: %q/%v vs %q/%v)",
					tc.a, tc.b, got, tc.want, sa, okA, sb, okB)
			}
		})
	}
}
