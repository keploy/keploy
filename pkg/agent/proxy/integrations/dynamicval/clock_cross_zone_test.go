package dynamicval

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestSameClockDistanceAcrossZones(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+30*60)
	jst := time.FixedZone("JST", 9*3600)
	nzdt := time.FixedZone("NZDT", 13*3600)
	plus22 := time.FixedZone("+22", 22*3600)
	est := time.FixedZone("EST", -5*3600)
	pst := time.FixedZone("PST", -8*3600)
	hst := time.FixedZone("HST", -10*3600)

	// Row 37 primary anchor: recorded 24 Dec 20:57 UTC, replayed 25 Dec 20:57 UTC (= 26 Dec 02:27 IST).
	recDec24NightUTC := time.Date(2026, 12, 24, 20, 57, 0, 0, time.UTC)
	nowDec26IST := time.Date(2026, 12, 25, 20, 57, 0, 0, time.UTC).In(ist)

	// Row 37 daytime record: 24 Dec 01:00 UTC -> 26 Dec 02:27 IST.
	recDec24DayUTC := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)

	// Row 37b same UTC day: 25 Dec 01:00 UTC -> 25 Dec 20:57 UTC (= 26 Dec 02:27 IST).
	recDec25MorningUTC := time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC)

	// Behind zones: recorded 24 Dec 02:00 UTC, replayed 26 Dec 02:00 UTC (= 25 Dec 21:00 EST).
	recDec24EarlyUTC := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
	nowDec25EST := time.Date(2026, 12, 26, 2, 0, 0, 0, time.UTC).In(est)

	// Mirror image: recorded on India laptop (25 Dec 02:27 IST = 24 Dec 20:57 UTC),
	// replayed in CI UTC (26 Dec 20:57 UTC).
	recDec25ISTPreserved := time.Date(2026, 12, 25, 2, 27, 0, 0, ist)
	nowDec26CIUTC := time.Date(2026, 12, 26, 20, 57, 0, 0, time.UTC)

	// Year-end rollover: 31 Dec 20:30 UTC -> 1 Jan 20:30 UTC (= 2 Jan 02:00 IST).
	recYearEndUTC := time.Date(2026, 12, 31, 20, 30, 0, 0, time.UTC)
	nowNewYearIST := time.Date(2027, 1, 1, 20, 30, 0, 0, time.UTC).In(ist)

	tests := []struct {
		name       string
		recorded   string
		recordedAt time.Time
		live       string
		now        time.Time
		want       bool
	}{
		// --- 1. Row 37 Ahead (Asia/Kolkata, Asia/Tokyo, Pacific/Auckland, Made/Plus22) ---
		{
			name:     "ahead/IST/today_iso",
			recorded: "2026-12-24", recordedAt: recDec24NightUTC,
			live: "2026-12-26", now: nowDec26IST, want: true,
		},
		{
			name:     "ahead/IST/yesterday_iso",
			recorded: "2026-12-23", recordedAt: recDec24NightUTC,
			live: "2026-12-25", now: nowDec26IST, want: true,
		},
		{
			name:     "ahead/IST/embedded_key",
			recorded: "visits:2026-12-24", recordedAt: recDec24NightUTC,
			live: "visits:2026-12-26", now: nowDec26IST, want: true,
		},
		{
			name:     "ahead/IST/table_name_compact",
			recorded: "events_20261224", recordedAt: recDec24NightUTC,
			live: "events_20261226", now: nowDec26IST, want: true,
		},
		{
			name:     "ahead/IST/url_path",
			recorded: "/reports/2026-12-24/summary", recordedAt: recDec24NightUTC,
			live: "/reports/2026-12-26/summary", now: nowDec26IST, want: true,
		},
		{
			name:     "ahead/IST/slash_date",
			recorded: "2026/12/24", recordedAt: recDec24NightUTC,
			live: "2026/12/26", now: nowDec26IST, want: true,
		},
		{
			name:     "ahead/IST/named_mon_dd_yyyy",
			recorded: "Dec 24, 2026", recordedAt: recDec24NightUTC,
			live: "Dec 26, 2026", now: nowDec26IST, want: true,
		},
		{
			name:     "ahead/IST/named_dd_mon_yyyy",
			recorded: "24 Dec 2026", recordedAt: recDec24NightUTC,
			live: "26 Dec 2026", now: nowDec26IST, want: true,
		},
		{
			name:     "ahead/IST/named_dd_dash_mon_yyyy",
			recorded: "24-Dec-2026", recordedAt: recDec24NightUTC,
			live: "26-Dec-2026", now: nowDec26IST, want: true,
		},
		{
			name:     "ahead/IST/rfc3339_cut_to_day",
			recorded: "2026-12-24T00:00:00Z", recordedAt: recDec24NightUTC,
			live: "2026-12-26T00:00:00+05:30", now: nowDec26IST, want: true,
		},
		{
			name:     "ahead/IST/daytime_record_1d01h",
			recorded: "2026-12-24", recordedAt: recDec24DayUTC,
			live: "2026-12-26", now: nowDec26IST, want: true,
		},
		{
			name:     "ahead/IST/daytime_record_1d01h_yesterday",
			recorded: "2026-12-23", recordedAt: recDec24DayUTC,
			live: "2026-12-25", now: nowDec26IST, want: true,
		},
		{
			name:     "ahead/IST/row37b_same_utc_day_0d01h_today",
			recorded: "2026-12-25", recordedAt: recDec25MorningUTC,
			live: "2026-12-26", now: nowDec26IST, want: true,
		},
		{
			name:     "ahead/IST/row37b_same_utc_day_0d01h_yesterday",
			recorded: "2026-12-24", recordedAt: recDec25MorningUTC,
			live: "2026-12-25", now: nowDec26IST, want: true,
		},
		{
			name:     "ahead/JST/today",
			recorded: "2026-12-24", recordedAt: time.Date(2026, 12, 24, 16, 0, 0, 0, time.UTC),
			live: "2026-12-26", now: time.Date(2026, 12, 25, 16, 0, 0, 0, time.UTC).In(jst), want: true,
		},
		{
			name:     "ahead/NZDT/today",
			recorded: "2026-12-24", recordedAt: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
			live: "2026-12-26", now: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC).In(nzdt), want: true,
		},
		{
			name:     "ahead/Made_Plus22/today",
			recorded: "2026-12-24", recordedAt: time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC),
			live: "2026-12-26", now: time.Date(2026, 12, 25, 3, 0, 0, 0, time.UTC).In(plus22), want: true,
		},
		{
			name:     "ahead/Made_Plus22/hour",
			recorded: "2026-12-24:03", recordedAt: time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC),
			live: "2026-12-26:01", now: time.Date(2026, 12, 25, 3, 0, 0, 0, time.UTC).In(plus22), want: true,
		},

		// --- 2. Behind (America/New_York, America/Los_Angeles, Pacific/Honolulu) ---
		{
			name:     "behind/EST/equal_24h_same_local_day_is_false",
			recorded: "2026-12-25", recordedAt: time.Date(2026, 12, 25, 2, 0, 0, 0, time.UTC),
			live: "2026-12-25", now: nowDec25EST, want: false,
		},
		{
			name:     "behind/EST/equal_yesterday_is_false",
			recorded: "2026-12-24", recordedAt: time.Date(2026, 12, 25, 2, 0, 0, 0, time.UTC),
			live: "2026-12-24", now: nowDec25EST, want: false,
		},
		{
			name:     "behind/EST/2d_record_today_utc_to_est",
			recorded: "2026-12-24", recordedAt: recDec24EarlyUTC,
			live: "2026-12-25", now: nowDec25EST, want: true,
		},
		{
			name:     "behind/EST/2d_record_yesterday_utc_to_est",
			recorded: "2026-12-23", recordedAt: recDec24EarlyUTC,
			live: "2026-12-24", now: nowDec25EST, want: true,
		},
		{
			name:     "behind/EST/2d20h_record",
			recorded: "2026-12-24", recordedAt: time.Date(2026, 12, 24, 20, 0, 0, 0, time.UTC),
			live: "2026-12-25", now: nowDec25EST, want: true,
		},
		{
			name:     "behind/EST/utc_to_utc_pair1_still_works",
			recorded: "2026-12-25", recordedAt: time.Date(2026, 12, 25, 2, 0, 0, 0, time.UTC),
			live: "2026-12-26", now: nowDec25EST, want: true,
		},
		{
			name:     "behind/PST/2d_record",
			recorded: "2026-12-24", recordedAt: time.Date(2026, 12, 24, 4, 0, 0, 0, time.UTC),
			live: "2026-12-25", now: time.Date(2026, 12, 26, 4, 0, 0, 0, time.UTC).In(pst), want: true,
		},
		{
			name:     "behind/HST/2d_record",
			recorded: "2026-12-24", recordedAt: time.Date(2026, 12, 24, 6, 0, 0, 0, time.UTC),
			live: "2026-12-25", now: time.Date(2026, 12, 26, 6, 0, 0, 0, time.UTC).In(hst), want: true,
		},

		// --- 3. Row 37c Hours & Minutes across zones (including fractional +05:30) ---
		{
			name:     "row37c/IST/compact_date_hour_current",
			recorded: "2026122420", recordedAt: recDec24NightUTC,
			live: "2026122602", now: nowDec26IST, want: true,
		},
		{
			name:     "row37c/IST/compact_date_hour_prev",
			recorded: "2026122419", recordedAt: recDec24NightUTC,
			live: "2026122601", now: nowDec26IST, want: true,
		},
		{
			name:     "row37c/IST/path_date_slash_hour",
			recorded: "/h/2026-12-24/20", recordedAt: recDec24NightUTC,
			live: "/h/2026-12-26/02", now: nowDec26IST, want: true,
		},
		{
			name:     "row37c/IST/perioddays_colon_hour1",
			recorded: "stats:2026-12-24:20", recordedAt: recDec24NightUTC,
			live: "stats:2026-12-26:02", now: nowDec26IST, want: true,
		},
		{
			name:     "row37c/IST/perioddays_colon_hour3_minus2h",
			recorded: "stats:2026-12-24:18", recordedAt: recDec24NightUTC,
			live: "stats:2026-12-26:00", now: nowDec26IST, want: true,
		},
		{
			name:     "row37c/IST/perioddays_slash_hour",
			recorded: "/metrics/2026/12/24/20/count", recordedAt: recDec24NightUTC,
			live: "/metrics/2026/12/26/02/count", now: nowDec26IST, want: true,
		},
		{
			name:     "row37c/IST/iso_date_hour_minute",
			recorded: "2026-12-24T20:57", recordedAt: recDec24NightUTC,
			live: "2026-12-26T02:27", now: nowDec26IST, want: true,
		},
		{
			name:     "row37c/IST/embedded_iso_date_hour_minute",
			recorded: "metrics:2026-12-24T20:57", recordedAt: recDec24NightUTC,
			live: "metrics:2026-12-26T02:27", now: nowDec26IST, want: true,
		},
		{
			name:     "row37c/IST/compact_date_hour_minute",
			recorded: "202612242057", recordedAt: recDec24NightUTC,
			live: "202612260227", now: nowDec26IST, want: true,
		},
		{
			name:     "row37c/IST/hhmm_current",
			recorded: "20:57", recordedAt: recDec24NightUTC,
			live: "02:27", now: nowDec26IST, want: true,
		},
		{
			name:     "row37c/IST/hhmm_prev_minute",
			recorded: "20:56", recordedAt: recDec24NightUTC,
			live: "02:26", now: nowDec26IST, want: true,
		},
		{
			name:     "row37c/IST/hour_label_key",
			recorded: "hour:20", recordedAt: recDec24NightUTC,
			live: "hour:02", now: nowDec26IST, want: true,
		},
		{
			name:     "row37c/IST/hour_label_path",
			recorded: "/h/20", recordedAt: recDec24NightUTC,
			live: "/h/02", now: nowDec26IST, want: true,
		},
		{
			name:     "row37c/IST/standalone_bare_hour",
			recorded: "20", recordedAt: recDec24NightUTC,
			live: "02", now: nowDec26IST, want: true,
		},
		{
			name:     "row37c/IST/wrong_hour_compact",
			recorded: "2026122420", recordedAt: recDec24NightUTC,
			live: "2026122605", now: nowDec26IST, want: false,
		},
		{
			name:     "row37c/IST/wrong_hour_path",
			recorded: "/h/2026-12-24/20", recordedAt: recDec24NightUTC,
			live: "/h/2026-12-26/05", now: nowDec26IST, want: false,
		},
		{
			name:     "row37c/IST/wrong_minute_hhmm",
			recorded: "20:57", recordedAt: recDec24NightUTC,
			live: "02:20", now: nowDec26IST, want: false,
		},
		{
			name:     "row37c/IST/wrong_minute_embedded_does_not_shrink_to_hour",
			recorded: "metrics:2026-12-24T20:57", recordedAt: recDec24NightUTC,
			live: "metrics:2026-12-26T02:57", now: nowDec26IST, want: false,
		},

		// --- 4. Mirror Image (India laptop -> CI UTC) ---
		// 4a. Preserved +05:30 offset on recordedAt
		{
			name:     "mirror/preserved_offset/today",
			recorded: "2026-12-25", recordedAt: recDec25ISTPreserved,
			live: "2026-12-26", now: nowDec26CIUTC, want: true,
		},
		{
			name:     "mirror/preserved_offset/yesterday",
			recorded: "2026-12-24", recordedAt: recDec25ISTPreserved,
			live: "2026-12-25", now: nowDec26CIUTC, want: true,
		},
		{
			name:     "mirror/preserved_offset/hour_compact",
			recorded: "2026122502", recordedAt: recDec25ISTPreserved,
			live: "2026122620", now: nowDec26CIUTC, want: true,
		},
		{
			name:     "mirror/preserved_offset/hour_colon_embedded",
			recorded: "stats:2026-12-25:02", recordedAt: recDec25ISTPreserved,
			live: "stats:2026-12-26:20", now: nowDec26CIUTC, want: true,
		},
		{
			name:     "mirror/preserved_offset/minute_iso",
			recorded: "2026-12-25T02:27", recordedAt: recDec25ISTPreserved,
			live: "2026-12-26T20:57", now: nowDec26CIUTC, want: true,
		},
		{
			name:     "mirror/preserved_offset/minute_hhmm",
			recorded: "02:27", recordedAt: recDec25ISTPreserved,
			live: "20:57", now: nowDec26CIUTC, want: true,
		},
		{
			name:     "mirror/preserved_offset/wrong_hour_rejected",
			recorded: "2026122502", recordedAt: recDec25ISTPreserved,
			live: "2026122618", now: nowDec26CIUTC, want: false,
		},
		{
			name:     "mirror/preserved_offset/wrong_day_rejected",
			recorded: "2026-12-22", recordedAt: recDec25ISTPreserved,
			live: "2026-12-26", now: nowDec26CIUTC, want: false,
		},

		// --- 5. Negative / Guard Cases (ALL MUST RETURN FALSE) ---
		{
			name:     "guard/equal_date",
			recorded: "2026-12-24", recordedAt: recDec24NightUTC,
			live: "2026-12-24", now: nowDec26IST, want: false,
		},
		{
			name:     "guard/equal_hhmm",
			recorded: "20:57", recordedAt: recDec24NightUTC,
			live: "20:57", now: nowDec26IST, want: false,
		},
		{
			name:     "guard/textkeyfix_old_fixed_dates",
			recorded: "2024-01-01", recordedAt: recDec24NightUTC,
			live: "2024-01-02", now: nowDec26IST, want: false,
		},
		{
			name:     "guard/textkeyfix_old_fixed_dates_embedded",
			recorded: "visits:2024-01-01", recordedAt: recDec24NightUTC,
			live: "visits:2024-01-02", now: nowDec26IST, want: false,
		},
		{
			name:     "guard/wrong_distance_4d_vs_0d",
			recorded: "2026-12-20", recordedAt: recDec24NightUTC,
			live: "2026-12-26", now: nowDec26IST, want: false,
		},
		{
			name:     "guard/wrong_distance_utc_to_utc",
			recorded: "2026-12-20", recordedAt: time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
			live: "2026-12-25", now: time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC), want: false,
		},
		{
			name:     "guard/non_matching_prefix",
			recorded: "user-1:2026-12-24", recordedAt: recDec24NightUTC,
			live: "user-2:2026-12-26", now: nowDec26IST, want: false,
		},
		{
			name:     "guard/non_matching_suffix",
			recorded: "visits:2026-12-24:a", recordedAt: recDec24NightUTC,
			live: "visits:2026-12-26:b", now: nowDec26IST, want: false,
		},
		{
			name:     "guard/non_hour_numeric_id_order",
			recorded: "order-10", recordedAt: recDec24NightUTC,
			live: "order-16", now: nowDec26IST, want: false,
		},
		{
			name:     "guard/non_hour_path_segment_orders",
			recorded: "/orders/20", recordedAt: recDec24NightUTC,
			live: "/orders/02", now: nowDec26IST, want: false,
		},
		{
			name:     "guard/non_date_8_digits",
			recorded: "12345678", recordedAt: recDec24NightUTC,
			live: "12345679", now: nowDec26IST, want: false,
		},
		{
			name:     "guard/alnum_boundary_compact_date",
			recorded: "abc20261224def", recordedAt: recDec24NightUTC,
			live: "abc20261226def", now: nowDec26IST, want: false,
		},
		{
			name:     "guard/zero_recordedAt",
			recorded: "2026-12-24", recordedAt: time.Time{},
			live: "2026-12-26", now: nowDec26IST, want: false,
		},
		{
			name:     "guard/empty_recorded",
			recorded: "", recordedAt: recDec24NightUTC,
			live: "2026-12-26", now: nowDec26IST, want: false,
		},
		{
			name:     "guard/empty_live",
			recorded: "2026-12-24", recordedAt: recDec24NightUTC,
			live: "", now: nowDec26IST, want: false,
		},
		{
			name:     "guard/over_4096_bytes",
			recorded: strings.Repeat("a", 4090) + ":2026-12-24", recordedAt: recDec24NightUTC,
			live: strings.Repeat("a", 4090) + ":2026-12-26", now: nowDec26IST, want: false,
		},

		// --- 6. Month / Year-End Rollover ---
		{
			name:     "rollover/year_end_day",
			recorded: "2026-12-31", recordedAt: recYearEndUTC,
			live: "2027-01-02", now: nowNewYearIST, want: true,
		},
		{
			name:     "rollover/year_end_compact_hour",
			recorded: "2026123120", recordedAt: recYearEndUTC,
			live: "2027010202", now: nowNewYearIST, want: true,
		},
		{
			name:     "rollover/year_end_embedded_key",
			recorded: "logs:2026-12-31:20", recordedAt: recYearEndUTC,
			live: "logs:2027-01-02:02", now: nowNewYearIST, want: true,
		},

		// --- 7. Row 37d Date+Time across zones (India -> UTC & MongoDB UTC -> India) ---
		// 7a. Recorded 2026-12-26 02:32 +05:30, replayed 2026-12-25 21:05 UTC ("now, then yesterday")
		{
			name:     "row37d/india_night_to_utc/now_naive_iso",
			recorded: "2026-12-26T02:32:00", recordedAt: time.Date(2026, 12, 26, 2, 32, 0, 0, ist),
			live: "2026-12-25T21:05:00", now: time.Date(2026, 12, 25, 21, 5, 0, 0, time.UTC), want: true,
		},
		{
			name:     "row37d/india_night_to_utc/yesterday_naive_iso",
			recorded: "2026-12-25T02:32:00", recordedAt: time.Date(2026, 12, 26, 2, 32, 0, 0, ist),
			live: "2026-12-24T21:05:00", now: time.Date(2026, 12, 25, 21, 5, 0, 0, time.UTC), want: true,
		},
		{
			name:     "row37d/india_night_to_utc/now_rfc3339",
			recorded: "2026-12-26T02:32:00+05:30", recordedAt: time.Date(2026, 12, 26, 2, 32, 0, 0, ist),
			live: "2026-12-25T21:05:00Z", now: time.Date(2026, 12, 25, 21, 5, 0, 0, time.UTC), want: true,
		},
		{
			name:     "row37d/india_night_to_utc/equal_date_trap_rejected",
			recorded: "2026-12-25T02:32:00", recordedAt: time.Date(2026, 12, 26, 2, 32, 0, 0, ist),
			live: "2026-12-25T21:05:00", now: time.Date(2026, 12, 25, 21, 5, 0, 0, time.UTC), want: false,
		},
		// 7b. Recorded 2026-12-25 14:30 +05:30, replayed SAME DAY 2026-12-25 21:12 UTC
		{
			name:     "row37d/india_afternoon_same_day_utc/now_naive_iso",
			recorded: "2026-12-25T14:30:00", recordedAt: time.Date(2026, 12, 25, 14, 30, 0, 0, ist),
			live: "2026-12-25T21:12:00", now: time.Date(2026, 12, 25, 21, 12, 0, 0, time.UTC), want: true,
		},
		{
			name:     "row37d/india_afternoon_same_day_utc/yesterday_naive_iso",
			recorded: "2026-12-24T14:30:00", recordedAt: time.Date(2026, 12, 25, 14, 30, 0, 0, ist),
			live: "2026-12-24T21:12:00", now: time.Date(2026, 12, 25, 21, 12, 0, 0, time.UTC), want: true,
		},
		{
			name:     "row37d/india_afternoon_same_day_utc/now_sql_space",
			recorded: "2026-12-25 14:30:00", recordedAt: time.Date(2026, 12, 25, 14, 30, 0, 0, ist),
			live: "2026-12-25 21:12:00", now: time.Date(2026, 12, 25, 21, 12, 0, 0, time.UTC), want: true,
		},
		{
			name:     "row37d/india_afternoon_same_day_utc/now_embedded_key",
			recorded: "events:2026-12-25T14:30:00", recordedAt: time.Date(2026, 12, 25, 14, 30, 0, 0, ist),
			live: "events:2026-12-25T21:12:00", now: time.Date(2026, 12, 25, 21, 12, 0, 0, time.UTC), want: true,
		},
		{
			name:     "row37d/india_afternoon_same_day_utc/now_rfc3339",
			recorded: "2026-12-25T14:30:00+05:30", recordedAt: time.Date(2026, 12, 25, 14, 30, 0, 0, ist),
			live: "2026-12-25T21:12:00Z", now: time.Date(2026, 12, 25, 21, 12, 0, 0, time.UTC), want: true,
		},
		{
			name:     "row37d/india_afternoon_same_day_utc/cross_now_vs_yesterday_rejected",
			recorded: "2026-12-25T14:30:00", recordedAt: time.Date(2026, 12, 25, 14, 30, 0, 0, ist),
			live: "2026-12-24T21:12:00", now: time.Date(2026, 12, 25, 21, 12, 0, 0, time.UTC), want: false,
		},
		{
			name:     "row37d/india_afternoon_same_day_utc/equal_date_5h30m_off_rejected",
			recorded: "2026-12-25T14:30:00", recordedAt: time.Date(2026, 12, 25, 14, 30, 0, 0, ist),
			live: "2026-12-25T15:42:00", now: time.Date(2026, 12, 25, 21, 12, 0, 0, time.UTC), want: false,
		},
		// 7c. Recorded 2026-12-24 14:30 +05:30, replayed next day 2026-12-25 21:12 UTC
		{
			name:     "row37d/india_prev_afternoon_to_utc/now",
			recorded: "2026-12-24T14:30:00", recordedAt: time.Date(2026, 12, 24, 14, 30, 0, 0, ist),
			live: "2026-12-25T21:12:00", now: time.Date(2026, 12, 25, 21, 12, 0, 0, time.UTC), want: true,
		},
		{
			name:     "row37d/india_prev_afternoon_to_utc/yesterday",
			recorded: "2026-12-23T14:30:00", recordedAt: time.Date(2026, 12, 24, 14, 30, 0, 0, ist),
			live: "2026-12-24T21:12:00", now: time.Date(2026, 12, 25, 21, 12, 0, 0, time.UTC), want: true,
		},
		{
			name:     "row37d/india_prev_afternoon_to_utc/equal_date_trap_rejected",
			recorded: "2026-12-24T14:30:00", recordedAt: time.Date(2026, 12, 24, 14, 30, 0, 0, ist),
			live: "2026-12-24T21:12:00", now: time.Date(2026, 12, 25, 21, 12, 0, 0, time.UTC), want: false,
		},
		// 7d. MongoDB counter-case: recorded in UTC, replayed in India, "yesterday, then now"
		{
			name:     "row37d/mongo_utc_to_india/yesterday",
			recorded: "2026-12-23T20:57:00", recordedAt: recDec24NightUTC,
			live: "2026-12-25T02:27:00", now: nowDec26IST, want: true,
		},
		{
			name:     "row37d/mongo_utc_to_india/now",
			recorded: "2026-12-24T20:57:00", recordedAt: recDec24NightUTC,
			live: "2026-12-26T02:27:00", now: nowDec26IST, want: true,
		},
		{
			name:     "row37d/mongo_utc_to_india/cross_now_vs_yesterday_rejected",
			recorded: "2026-12-24T20:57:00", recordedAt: recDec24NightUTC,
			live: "2026-12-25T02:27:00", now: nowDec26IST, want: false,
		},
		{
			name:     "row37d/mongo_utc_to_india/cross_yesterday_vs_now_rejected",
			recorded: "2026-12-23T20:57:00", recordedAt: recDec24NightUTC,
			live: "2026-12-26T02:27:00", now: nowDec26IST, want: false,
		},
		{
			name:     "row37d/hhmmss_time_of_day",
			recorded: "14:30:00", recordedAt: time.Date(2026, 12, 25, 14, 30, 0, 0, ist),
			live: "21:12:00", now: time.Date(2026, 12, 25, 21, 12, 0, 0, time.UTC), want: true,
		},
		{
			name:     "row37d/hhmmss_wrong_time_rejected",
			recorded: "14:30:00", recordedAt: time.Date(2026, 12, 25, 14, 30, 0, 0, ist),
			live: "15:42:00", now: time.Date(2026, 12, 25, 21, 12, 0, 0, time.UTC), want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := SameClockDistanceAcrossZones(tc.recorded, tc.recordedAt, tc.live, tc.now)
			if got != tc.want {
				t.Fatalf("SameClockDistanceAcrossZones(%q, %s, %q, %s) = %v, want %v",
					tc.recorded, tc.recordedAt.Format(time.RFC3339),
					tc.live, tc.now.Format(time.RFC3339),
					got, tc.want)
			}
		})
	}

	// Verify 7-day range (days7: 2026-12-18..24 -> 2026-12-20..26).
	t.Run("ahead/IST/days7_range", func(t *testing.T) {
		for k := 0; k <= 6; k++ {
			recStr := fmt.Sprintf("2026-12-%02d", 24-k)
			liveStr := fmt.Sprintf("2026-12-%02d", 26-k)
			if !SameClockDistanceAcrossZones(recStr, recDec24NightUTC, liveStr, nowDec26IST) {
				t.Fatalf("days7 k=%d: expected true for %s -> %s", k, recStr, liveStr)
			}
			// Embedded in path.
			recPath := "/days/" + recStr + "/summary"
			livePath := "/days/" + liveStr + "/summary"
			if !SameClockDistanceAcrossZones(recPath, recDec24NightUTC, livePath, nowDec26IST) {
				t.Fatalf("days7 path k=%d: expected true for %s -> %s", k, recPath, livePath)
			}
		}
	})

	// Verify live clock using process time.Local (exercises real TZ=Asia/Kolkata and TZ=America/New_York runs).
	t.Run("process_local_tz", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 20, 57, 0, 0, time.UTC)
		liveAt := time.Date(2026, 12, 25, 20, 57, 0, 0, time.UTC).In(time.Local)
		recDay := recAt.UTC().Format("2006-01-02")
		liveDay := liveAt.Format("2006-01-02")
		if recDay != liveDay {
			if !SameClockDistanceAcrossZones(recDay, recAt, liveDay, liveAt) {
				t.Fatalf("process local TZ=%s: expected true for day %s -> %s", liveAt.Location(), recDay, liveDay)
			}
		}
		recHour := recAt.UTC().Format("2006-01-02:15")
		liveHour := liveAt.Format("2006-01-02:15")
		if recHour != liveHour {
			if !SameClockDistanceAcrossZones("stats:"+recHour, recAt, "stats:"+liveHour, liveAt) {
				t.Fatalf("process local TZ=%s: expected true for hour %s -> %s", liveAt.Location(), recHour, liveHour)
			}
		}
		recMin := recAt.UTC().Format("2006-01-02T15:04")
		liveMin := liveAt.Format("2006-01-02T15:04")
		if recMin != liveMin {
			if !SameClockDistanceAcrossZones(recMin, recAt, liveMin, liveAt) {
				t.Fatalf("process local TZ=%s: expected true for minute %s -> %s", liveAt.Location(), recMin, liveMin)
			}
		}
		if SameClockDistanceAcrossZones("2024-01-01", recAt, "2024-01-02", liveAt) {
			t.Fatalf("process local TZ=%s: fixed old dates must be rejected", liveAt.Location())
		}
	})
}

// Both clocks in UTC: only the same distance from the clock may fit.
func TestUTCToUTCOnlySameDistance(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v.UTC()
	}
	rows := []struct {
		name, rec, recAt, live, now string
		want                        bool
	}{
		{"control: today to today", "2026-12-25", "2026-12-25T09:20:00Z", "2026-12-26", "2026-12-26T09:50:00Z", true},
		{"control: three hours ago both", "2026-12-25:11", "2026-12-25T14:20:00Z", "2026-12-26:11", "2026-12-26T14:50:00Z", true},
		{"morning: recorded yesterday, asked today", "2026-12-24", "2026-12-25T09:20:00Z", "2026-12-26", "2026-12-26T09:50:00Z", false},
		{"afternoon: recorded today, asked yesterday", "2026-12-25", "2026-12-25T14:20:00Z", "2026-12-26", "2026-12-27T14:50:00Z", false},
		{"key: recorded this hour, asked 1 hour ago", "2026-12-25:14", "2026-12-25T14:20:00Z", "2026-12-26:13", "2026-12-26T14:50:00Z", false},
		{"key: recorded this hour, asked 3 hours ago", "2026-12-25:14", "2026-12-25T14:20:00Z", "2026-12-26:11", "2026-12-26T14:50:00Z", false},
		{"bare hour: recorded this hour, asked 2 hours ago", "14", "2026-12-25T14:20:00Z", "12", "2026-12-26T14:50:00Z", false},
		{"date and time: recorded now, asked 3 hours ago", "2026-12-25 14:20:00", "2026-12-25T14:20:00Z", "2026-12-26 11:50:00", "2026-12-26T14:50:00Z", false},
	}
	for _, r := range rows {
		got := SameClockDistanceAcrossZones(r.rec, at(r.recAt), r.live, at(r.now))
		t.Logf("ROW %-52s got %-5v want %-5v same=%v", r.name, got, r.want, got == r.want)
		if got != r.want {
			t.Errorf("%s: got %v, want %v", r.name, got, r.want)
		}
	}
}

// Both clocks in India (+05:30): only the same distance from the clock may fit.
func TestISTToISTOnlySameDistance(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+30*60)
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v.In(ist)
	}
	rows := []struct {
		name, rec, recAt, live, now string
		want                        bool
	}{
		{"control: today to today", "2026-12-25", "2026-12-25T09:20:00+05:30", "2026-12-26", "2026-12-26T09:50:00+05:30", true},
		{"control: three hours ago both", "2026-12-25:11", "2026-12-25T14:20:00+05:30", "2026-12-26:11", "2026-12-26T14:50:00+05:30", true},
		{"morning: recorded yesterday, asked today", "2026-12-24", "2026-12-25T09:20:00+05:30", "2026-12-26", "2026-12-26T09:50:00+05:30", false},
		{"afternoon: recorded today, asked yesterday", "2026-12-25", "2026-12-25T14:20:00+05:30", "2026-12-26", "2026-12-27T14:50:00+05:30", false},
		{"key: recorded this hour, asked 1 hour ago", "2026-12-25:14", "2026-12-25T14:20:00+05:30", "2026-12-26:13", "2026-12-26T14:50:00+05:30", false},
		{"key: recorded this hour, asked 3 hours ago", "2026-12-25:14", "2026-12-25T14:20:00+05:30", "2026-12-26:11", "2026-12-26T14:50:00+05:30", false},
		{"bare hour: recorded this hour, asked 2 hours ago", "14", "2026-12-25T14:20:00+05:30", "12", "2026-12-26T14:50:00+05:30", false},
		{"date and time: recorded now, asked 3 hours ago", "2026-12-25 14:20:00", "2026-12-25T14:20:00+05:30", "2026-12-26 11:50:00", "2026-12-26T14:50:00+05:30", false},
	}
	for _, r := range rows {
		got := SameClockDistanceAcrossZones(r.rec, at(r.recAt), r.live, at(r.now))
		t.Logf("ROW %-52s got %-5v want %-5v same=%v", r.name, got, r.want, got == r.want)
		if got != r.want {
			t.Errorf("%s: got %v, want %v", r.name, got, r.want)
		}
	}
}
