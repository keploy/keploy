package dynamicval

import (
	"fmt"
	"testing"
	"time"
)

func TestDiffersOnlyByDate(t *testing.T) {
	refDay1 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	refDay2 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	sameDayOpts := Options{RecordedAt: refDay2, Now: refDay2}
	diffDayOpts := Options{RecordedAt: refDay1, Now: refDay2}

	cases := []struct {
		name    string
		recVal  string
		liveVal string
		opts    Options
		want    bool
	}{
		{
			name:    "compact8_same_day_5digit_customer_code_false",
			recVal:  "cust-20261230-00017",
			liveVal: "cust-20261230-00018",
			opts:    sameDayOpts,
			want:    false,
		},
		{
			name:    "compact8_diff_day_diff_5digit_customer_code_false",
			recVal:  "cust-20261229-00017",
			liveVal: "cust-20261230-00018",
			opts:    diffDayOpts,
			want:    false,
		},
		{
			name:    "compact8_diff_day_same_5digit_customer_code_true",
			recVal:  "cust-20261229-00017",
			liveVal: "cust-20261230-00017",
			opts:    diffDayOpts,
			want:    true,
		},
		{
			name:    "iso_same_day_5digit_customer_code_false",
			recVal:  "cust-2026-12-30-00017",
			liveVal: "cust-2026-12-30-00018",
			opts:    sameDayOpts,
			want:    false,
		},
		{
			name:    "iso_diff_day_diff_5digit_customer_code_false",
			recVal:  "cust-2026-12-29-00017",
			liveVal: "cust-2026-12-30-00018",
			opts:    diffDayOpts,
			want:    false,
		},
		{
			name:    "iso_diff_day_same_5digit_customer_code_true",
			recVal:  "cust-2026-12-29-00017",
			liveVal: "cust-2026-12-30-00017",
			opts:    diffDayOpts,
			want:    true,
		},
		{
			name:    "order_number_same_day_diff_seq_false",
			recVal:  "ORD-20261230-4821",
			liveVal: "ORD-20261230-7302",
			opts:    sameDayOpts,
			want:    false,
		},
		{
			name:    "order_number_diff_day_diff_seq_false",
			recVal:  "ORD-20261229-4821",
			liveVal: "ORD-20261230-7302",
			opts:    diffDayOpts,
			want:    false,
		},
		{
			name:    "same_date_only_outer_separator_diff_false",
			recVal:  "cust-20261230-00017",
			liveVal: "cust_20261230_00017",
			opts:    sameDayOpts,
			want:    false,
		},
		{
			name:    "diff_date_with_outer_separator_diff_false",
			recVal:  "cust-2026-12-29-00017",
			liveVal: "cust_2026-12-30_00017",
			opts:    diffDayOpts,
			want:    false,
		},
		{
			name:    "same_date_different_date_delimiter_false",
			recVal:  "cust-2026-12-30-00017",
			liveVal: "cust-2026/12/30-00017",
			opts:    sameDayOpts,
			want:    false,
		},
		{
			name:    "same_date_and_time_different_time_sep_false",
			recVal:  "2026-12-30 10:00:01",
			liveVal: "2026-12-30T10:00:01",
			opts:    sameDayOpts,
			want:    false,
		},
		{
			name:    "same_date_and_hyphen_time_vs_colon_time_false",
			recVal:  "job-2026-12-30T10-00-01",
			liveVal: "job-2026-12-30T10:00:01",
			opts:    sameDayOpts,
			want:    false,
		},
		{
			name:    "equal_values_false",
			recVal:  "cust-20261230-00017",
			liveVal: "cust-20261230-00017",
			opts:    sameDayOpts,
			want:    false,
		},
		{
			name:    "valid_6digit_hhmmss_attached_time_diff_true",
			recVal:  "job-20261230-100021",
			liveVal: "job-20261230-100022",
			opts:    sameDayOpts,
			want:    true,
		},
		{
			name:    "invalid_6digit_hour25_false",
			recVal:  "job-20261230-250000",
			liveVal: "job-20261230-250001",
			opts:    sameDayOpts,
			want:    false,
		},
		{
			name:    "invalid_calendar_date_feb30_false",
			recVal:  "job-2026-02-30-00017",
			liveVal: "job-2026-02-31-00017",
			opts:    diffDayOpts,
			want:    false,
		},
		{
			name:    "pure_iso_date_moved_true",
			recVal:  "2026-12-29",
			liveVal: "2026-12-30",
			opts:    diffDayOpts,
			want:    true,
		},
		{
			name:    "pure_rfc3339_moved_true",
			recVal:  "2026-12-30T10:00:01Z",
			liveVal: "2026-12-30T10:00:02Z",
			opts:    sameDayOpts,
			want:    true,
		},
		{
			name:    "pure_rfc3339_frac_moved_true",
			recVal:  "2026-12-30T10:00:01.100Z",
			liveVal: "2026-12-30T10:00:01.200Z",
			opts:    sameDayOpts,
			want:    true,
		},
		{
			name:    "pure_named_month_date_moved_true",
			recVal:  "29-Dec-2026",
			liveVal: "30-Dec-2026",
			opts:    diffDayOpts,
			want:    true,
		},
		{
			name:    "pure_extra_date_form_moved_true",
			recVal:  "Dec 29, 2026",
			liveVal: "Dec 30, 2026",
			opts:    diffDayOpts,
			want:    true,
		},
		{
			name:    "pure_iso_date_equal_false",
			recVal:  "2026-12-30",
			liveVal: "2026-12-30",
			opts:    sameDayOpts,
			want:    false,
		},
		{
			name:    "far_from_clock_compact8_account_number_false",
			recVal:  "account_20231105",
			liveVal: "account_20231106",
			opts:    diffDayOpts,
			want:    false,
		},
		{
			name:    "zero_clock_compact8_not_excused_false",
			recVal:  "cust-20261229-00017",
			liveVal: "cust-20261230-00017",
			opts:    Options{},
			want:    false,
		},
		{
			name:    "zero_clock_iso_date_only_diff_true",
			recVal:  "cust-2026-12-29-00017",
			liveVal: "cust-2026-12-30-00017",
			opts:    Options{},
			want:    true,
		},
		{
			name:    "embedded_unix_ms_same_rest_true",
			recVal:  fmt.Sprintf("evt-%d-00017", refDay1.UnixMilli()),
			liveVal: fmt.Sprintf("evt-%d-00017", refDay2.UnixMilli()),
			opts:    diffDayOpts,
			want:    true,
		},
		{
			name:    "embedded_unix_ms_diff_rest_false",
			recVal:  fmt.Sprintf("evt-%d-00017", refDay2.UnixMilli()),
			liveVal: fmt.Sprintf("evt-%d-00018", refDay2.UnixMilli()),
			opts:    sameDayOpts,
			want:    false,
		},
		{
			name:    "two_dates_same_rest_true",
			recVal:  "range-2026-12-28-to-2026-12-29",
			liveVal: "range-2026-12-29-to-2026-12-30",
			opts:    diffDayOpts,
			want:    true,
		},
		{
			name:    "two_dates_diff_rest_false",
			recVal:  "range-2026-12-28-to-2026-12-29-a",
			liveVal: "range-2026-12-29-to-2026-12-30-b",
			opts:    diffDayOpts,
			want:    false,
		},
		{
			name:    "plain_non_dated_customer_false",
			recVal:  "cust-24567",
			liveVal: "cust-88888",
			opts:    diffDayOpts,
			want:    false,
		},
		{
			name:    "mock_replay_never_excuses",
			recVal:  "cust-20261229-00017",
			liveVal: "cust-20261230-00017",
			opts:    Options{RecordedAt: refDay1, Now: refDay2, MockReplay: true},
			want:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DiffersOnlyByDate(tc.recVal, tc.liveVal, tc.opts); got != tc.want {
				t.Fatalf("DiffersOnlyByDate(%q, %q) = %v, want %v", tc.recVal, tc.liveVal, got, tc.want)
			}
		})
	}
}
