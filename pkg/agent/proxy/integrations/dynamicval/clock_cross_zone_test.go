package dynamicval

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"gopkg.in/yaml.v3"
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
			name:     "row37c/IST/standalone_bare_hour_rejected_without_label",
			recorded: "20", recordedAt: recDec24NightUTC,
			live: "02", now: nowDec26IST, want: false,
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

func TestSameNonUTCZoneOnlySameDistance(t *testing.T) {
	cet := time.FixedZone("CET", 1*3600)
	eat := time.FixedZone("EAT", 3*3600)
	ist := time.FixedZone("IST", 5*3600+30*60)
	est := time.FixedZone("EST", -5*3600)

	at := func(s string, loc *time.Location) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v.In(loc)
	}

	rows := []struct {
		name, rec string
		recAt     time.Time
		live      string
		now       time.Time
		want      bool
	}{
		// Berlin (+01:00)
		{"CET control: this hour", "2026-12-25:14", at("2026-12-25T14:20:00+01:00", cet), "2026-12-26:14", at("2026-12-26T14:50:00+01:00", cet), true},
		{"CET wrong: recorded this hour, asked 1h ago", "2026-12-25:14", at("2026-12-25T14:20:00+01:00", cet), "2026-12-26:13", at("2026-12-26T14:50:00+01:00", cet), false},
		{"CET wrong: hour label swapped", "hour:13", at("2026-12-25T14:20:00+01:00", cet), "hour:14", at("2026-12-26T14:50:00+01:00", cet), false},
		{"CET wrong: same day 5 min later repeat", "stats:2026-12-25:14", at("2026-12-25T14:20:00+01:00", cet), "stats:2026-12-25:13", at("2026-12-25T14:25:00+01:00", cet), false},
		{"CET wrong: JS toISOString recorded -1h, asked now", "2026-12-25T12:20:00Z", at("2026-12-25T14:20:00+01:00", cet), "2026-12-26T13:50:00Z", at("2026-12-26T14:50:00+01:00", cet), false},
		// Nairobi (+03:00)
		{"EAT control: this hour", "2026-12-25:14", at("2026-12-25T14:20:00+03:00", eat), "2026-12-26:14", at("2026-12-26T14:50:00+03:00", eat), true},
		{"EAT wrong: recorded this hour, asked 3h ago", "2026-12-25:14", at("2026-12-25T14:20:00+03:00", eat), "2026-12-26:11", at("2026-12-26T14:50:00+03:00", eat), false},
		{"EAT wrong: SQL datetime recorded now, asked 3h ago", "2026-12-25 14:20:00", at("2026-12-25T14:20:00+03:00", eat), "2026-12-26 11:50:00", at("2026-12-26T14:50:00+03:00", eat), false},
		// New York (-05:00)
		{"EST control: this hour", "2026-12-25:14", at("2026-12-25T14:20:00-05:00", est), "2026-12-26:14", at("2026-12-26T14:50:00-05:00", est), true},
		{"EST wrong: recorded this hour, asked 5h ago", "2026-12-25:14", at("2026-12-25T14:20:00-05:00", est), "2026-12-26:09", at("2026-12-26T14:50:00-05:00", est), false},
		// India (+05:30) night & 5h offset
		{"IST night control: today to today at 02:20", "2026-12-25", at("2026-12-25T02:20:00+05:30", ist), "2026-12-26", at("2026-12-26T02:20:00+05:30", ist), true},
		{"IST night wrong: yesterday to today at 02:20", "2026-12-24", at("2026-12-25T02:20:00+05:30", ist), "2026-12-26", at("2026-12-26T02:20:00+05:30", ist), false},
		{"IST wrong: recorded this hour, asked 5h ago", "2026-12-25:14", at("2026-12-25T14:20:00+05:30", ist), "2026-12-26:09", at("2026-12-26T14:50:00+05:30", ist), false},
	}
	for _, r := range rows {
		got := SameClockDistanceAcrossZones(r.rec, r.recAt, r.live, r.now)
		t.Logf("ROW %-52s got %-5v want %-5v same=%v", r.name, got, r.want, got == r.want)
		if got != r.want {
			t.Errorf("%s: got %v, want %v", r.name, got, r.want)
		}
	}
}

func TestCrossZoneBareTwoDigitAndLayoutsAndBounds(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+30*60)
	utc10 := time.Date(2026, 12, 25, 10, 15, 0, 0, time.UTC)
	utc12 := time.Date(2026, 12, 26, 12, 30, 0, 0, time.UTC)
	utc20 := time.Date(2026, 12, 26, 20, 40, 0, 0, time.UTC)

	rows := []struct {
		name, rec string
		recAt     time.Time
		live      string
		now       time.Time
		want      bool
	}{
		// Bare two-digit numbers without field name/label must NEVER match.
		{"bare_two_digit/limit_10_vs_20", "10", utc10, "20", utc20, false},
		{"bare_two_digit/type_id_10_vs_12", "10", utc10, "12", utc12, false},
		{"bare_two_digit/page_10_vs_11", "10", utc10, "11", time.Date(2026, 12, 26, 11, 20, 0, 0, time.UTC), false},
		// US & Indian ambiguous numeric dates try all layouts.
		{"us_date/jan_2_to_jan_4_utc_to_ist", "01/02/2027", time.Date(2027, 1, 2, 20, 57, 0, 0, time.UTC), "01/04/2027", time.Date(2027, 1, 3, 20, 57, 0, 0, time.UTC).In(ist), true},
		{"us_date/dec_5_to_dec_6_utc", "12/05/2026", time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC), "12/06/2026", time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC), true},
		{"indian_date/unpadded_5_1_to_6_1_ist", "5/1/2027", time.Date(2027, 1, 5, 14, 0, 0, 0, ist), "6/1/2027", time.Date(2027, 1, 6, 14, 0, 0, 0, ist), true},
		{"us_date/wrong_distance_rejected", "01/01/2027", time.Date(2027, 1, 2, 20, 57, 0, 0, time.UTC), "01/04/2027", time.Date(2027, 1, 3, 20, 57, 0, 0, time.UTC).In(ist), false},
		// End-of-day (23:59:59) and local-midnight UTC (18:30:00Z = 00:00:00+05:30).
		{"bounds/laravel_end_of_day_utc", "2026-12-25 23:59:59", time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC), "2026-12-26 23:59:59", time.Date(2026, 12, 26, 16, 0, 0, 0, time.UTC), true},
		{"bounds/mongo_start_of_day_ist_in_utc", "2026-12-24T18:30:00Z", time.Date(2026, 12, 25, 10, 0, 0, 0, ist), "2026-12-25T18:30:00Z", time.Date(2026, 12, 26, 16, 0, 0, 0, ist), true},
		{"bounds/mongo_start_of_day_ist_wrong_day_rejected", "2026-12-23T18:30:00Z", time.Date(2026, 12, 25, 10, 0, 0, 0, ist), "2026-12-25T18:30:00Z", time.Date(2026, 12, 26, 16, 0, 0, 0, ist), false},
		// Explicit Z strings compare true instant offsets (never stripped to naive wall clocks).
		{"explicit_z/utc_to_ist_future_5h30m_rejected", "2026-12-24T20:57:00Z", time.Date(2026, 12, 24, 20, 57, 0, 0, time.UTC), "2026-12-26T02:27:00Z", time.Date(2026, 12, 25, 20, 57, 0, 0, time.UTC).In(ist), false},
		{"explicit_z/ist_to_utc_mirror_wrong_instant_rejected", "2026-12-25T02:27:00Z", time.Date(2026, 12, 25, 2, 27, 0, 0, ist), "2026-12-25T20:57:00Z", time.Date(2026, 12, 25, 20, 57, 0, 0, time.UTC), false},
		// Time-of-day HH:MM and HH:MM:SS bounded to +/-3h so fixed business hours 11h away are rejected.
		{"tod_bound/fixed_business_hhmm_11h_away_rejected", "09:00", time.Date(2026, 12, 24, 20, 0, 0, 0, time.UTC), "14:30", time.Date(2026, 12, 25, 20, 0, 0, 0, time.UTC).In(ist), false},
		{"tod_bound/fixed_business_hhmmss_11h_away_rejected", "09:00:00", time.Date(2026, 12, 24, 20, 0, 0, 0, time.UTC), "14:30:00", time.Date(2026, 12, 25, 20, 0, 0, 0, time.UTC).In(ist), false},
		// DST EDT (-04:00) -> EST (-05:00) fits; same-offset +/-1h is rejected.
		{"dst/fixed_edt_to_est_fits", "2026-07-15T14", time.Date(2026, 7, 15, 14, 10, 0, 0, time.FixedZone("EDT", -4*3600)), "2026-12-25T13", time.Date(2026, 12, 25, 13, 10, 0, 0, time.FixedZone("EST", -5*3600)), true},
		{"dst/same_offset_plus1h_rejected", "2026-12-25T14", time.Date(2026, 12, 25, 14, 10, 0, 0, time.FixedZone("EST", -5*3600)), "2026-12-25T15", time.Date(2026, 12, 25, 14, 10, 0, 0, time.FixedZone("EST", -5*3600)), false},
	}
	for _, r := range rows {
		got := SameClockDistanceAcrossZones(r.rec, r.recAt, r.live, r.now)
		if got != r.want {
			t.Errorf("%s: got %v, want %v", r.name, got, r.want)
		}
	}
}

func TestPrbatchZonesRightAndWrongDistance(t *testing.T) {
	ist := time.FixedZone("", 5*3600+1800)
	ny := time.FixedZone("", -5*3600)
	at := func(s string, z *time.Location) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v.In(z)
	}
	rows := []struct {
		name, rec string
		recAt     time.Time
		live      string
		now       time.Time
		want      bool
	}{
		{"IST->UTC this hour", "2026-12-25:17", at("2026-12-25T17:20:00+05:30", ist), "2026-12-26:12", at("2026-12-26T12:50:00Z", time.UTC), true},
		{"IST->UTC recorded now, asked 3h ago", "2026-12-25:17", at("2026-12-25T17:20:00+05:30", ist), "2026-12-26:09", at("2026-12-26T12:50:00Z", time.UTC), false},
		{"IST->UTC 3h ago both", "2026-12-25:14", at("2026-12-25T17:20:00+05:30", ist), "2026-12-26:09", at("2026-12-26T12:50:00Z", time.UTC), true},
		{"UTC->IST this hour", "2026-12-25:11", at("2026-12-25T11:50:00Z", time.UTC), "2026-12-26:18", at("2026-12-26T18:20:00+05:30", ist), true},
		{"UTC->IST recorded now, asked 3h ago", "2026-12-25:11", at("2026-12-25T11:50:00Z", time.UTC), "2026-12-26:15", at("2026-12-26T18:20:00+05:30", ist), false},
		{"IST->IST this hour", "2026-12-25:17", at("2026-12-25T17:20:00+05:30", ist), "2026-12-26:18", at("2026-12-26T18:20:00+05:30", ist), true},
		{"IST->IST recorded now, asked 2h ago", "2026-12-25:17", at("2026-12-25T17:20:00+05:30", ist), "2026-12-26:16", at("2026-12-26T18:20:00+05:30", ist), false},
		{"IST->IST night, today", "2026-12-25", at("2026-12-25T03:20:00+05:30", ist), "2026-12-26", at("2026-12-26T03:20:00+05:30", ist), true},
		{"UTC->NY yesterday both", "2026-12-24", at("2026-12-25T14:20:00Z", time.UTC), "2026-12-25", at("2026-12-26T09:50:00-05:00", ny), true},
		{"UTC->NY recorded yesterday, asked today", "2026-12-24", at("2026-12-25T14:20:00Z", time.UTC), "2026-12-26", at("2026-12-26T09:50:00-05:00", ny), false},
		{"NY->UTC this hour", "2026-12-25:09", at("2026-12-25T09:20:00-05:00", ny), "2026-12-26:14", at("2026-12-26T14:50:00Z", time.UTC), true},
		{"NY->UTC recorded now, asked 1h ago", "2026-12-25:09", at("2026-12-25T09:20:00-05:00", ny), "2026-12-26:13", at("2026-12-26T14:50:00Z", time.UTC), false},
		{"night IST->UTC, today->today", "2026-12-25", at("2026-12-25T03:20:00+05:30", ist), "2026-12-26", at("2026-12-26T14:50:00Z", time.UTC), true},
		{"zone lost: never guess", "2026-12-25:17", at("2026-12-25T17:20:00+05:30", time.UTC), "2026-12-26:12", at("2026-12-26T12:50:00Z", time.UTC), false},
		{"in a key, UTC->IST this hour", "rate:7:2026-12-25:11", at("2026-12-25T11:50:00Z", time.UTC), "rate:7:2026-12-26:18", at("2026-12-26T18:20:00+05:30", ist), true},
		{"in a key, UTC->IST 1h ago asked", "rate:7:2026-12-25:11", at("2026-12-25T11:50:00Z", time.UTC), "rate:7:2026-12-26:17", at("2026-12-26T18:20:00+05:30", ist), false},
		{"other user in the key", "rate:7:2026-12-25:11", at("2026-12-25T11:50:00Z", time.UTC), "rate:8:2026-12-26:18", at("2026-12-26T18:20:00+05:30", ist), false},
		{"date+time UTC->UTC, other time", "2026-12-25 14:20:00", at("2026-12-25T14:20:00Z", time.UTC), "2026-12-26 13:50:00", at("2026-12-26T14:50:00Z", time.UTC), false},
		{"date+time UTC->IST now", "2026-12-25 11:50:00", at("2026-12-25T11:50:00Z", time.UTC), "2026-12-26 18:20:00", at("2026-12-26T18:20:00+05:30", ist), true},
	}
	for _, r := range rows {
		got := SameClockDistanceAcrossZones(r.rec, r.recAt, r.live, r.now)
		t.Logf("ROW %-44s got %-5v want %-5v same=%v", r.name, got, r.want, got == r.want)
		if got != r.want {
			t.Errorf("%s: got %v, want %v", r.name, got, r.want)
		}
	}
}

func TestCrossZoneYAMLOffsetRoundTrip(t *testing.T) {
	const rawYAML = "reqTimestampMock: 2026-12-26T02:32:21.578489851+05:30\n"
	var hs models.HTTPSchema
	if err := yaml.Unmarshal([]byte(rawYAML), &hs); err != nil {
		t.Fatalf("yaml.Unmarshal HTTPSchema: %v", err)
	}
	if hs.ReqTimestampMock.IsZero() {
		t.Fatalf("expected non-zero ReqTimestampMock after YAML load")
	}
	if _, off := hs.ReqTimestampMock.Zone(); off != 5*3600+30*60 {
		t.Fatalf("expected +05:30 offset preserved after YAML load (got %s, off=%d)", hs.ReqTimestampMock.Format(time.RFC3339Nano), off)
	}
	nowUTC := time.Date(2026, 12, 25, 21, 5, 0, 0, time.UTC)
	if !SameClockDistanceAcrossZones("2026-12-25", hs.ReqTimestampMock, "2026-12-24", nowUTC) {
		t.Fatalf("expected YAML-loaded +05:30 recordedAt to match yesterday in UTC")
	}
}

func TestClockDayMoved(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+30*60)
	est := time.FixedZone("EST", -5*3600)
	must := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	cases := []struct {
		name  string
		recAt time.Time
		now   time.Time
		want  bool
	}{
		{"zero_recAt", time.Time{}, must("2026-12-26T00:00:00Z"), false},
		{"row37_utc_to_ist_next_day", must("2026-12-24T20:48:00Z"), must("2026-12-25T20:48:00Z").In(ist), true},
		{"row37b_ist_rollover_same_utc_day", must("2026-12-25T06:22:00+05:30"), must("2026-12-26T02:22:00+05:30").In(ist), true},
		{"row37_mirror_at_once_same_day", must("2026-12-26T02:33:00+05:30"), must("2026-12-25T21:05:00Z"), false},
		{"row37d_ist_daytime_to_same_utc_day_ist_rolled", must("2026-12-25T14:30:00+05:30"), must("2026-12-25T21:12:00Z"), true},
		{"mongo_b1_ist_midnight_plus30s", must("2026-12-25T19:29:00Z"), must("2026-12-25T19:29:30Z").In(ist), false},
		{"mongo_b1_ny_0030_est_plus30s", must("2026-12-26T05:30:00Z"), must("2026-12-26T05:30:30Z").In(est), false},
		{"mongo_b1_ny_2330_est_plus30s", must("2026-12-26T04:30:00Z"), must("2026-12-26T04:30:30Z").In(est), false},
	}
	for _, tc := range cases {
		if got := ClockDayMoved(tc.recAt, tc.now); got != tc.want {
			t.Errorf("%s: ClockDayMoved(%s, %s) = %v, want %v", tc.name, tc.recAt, tc.now, got, tc.want)
		}
	}
}

func TestCrossZoneLondonDSTAndWalkFixAlongs(t *testing.T) {
	london, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatalf("LoadLocation(Europe/London): %v", err)
	}
	ist := time.FixedZone("IST", 5*3600+30*60)

	// Summer BST (+01:00) loaded from YAML (fixed offset) -> Winter GMT (+00:00) in Europe/London.
	mustRFC3339 := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	recBST := mustRFC3339("2026-07-15T14:20:00+01:00")
	nowGMT := time.Date(2026, 12, 26, 14, 50, 0, 0, london)
	recBST10 := mustRFC3339("2026-07-15T14:10:00+01:00")
	nowGMT10 := time.Date(2026, 12, 26, 13, 10, 0, 0, london)

	rows := []struct {
		name, rec string
		recAt     time.Time
		live      string
		now       time.Time
		want      bool
	}{
		// London BST (+01:00) -> GMT (+00:00) blocker rows.
		{"london_dst/hour_bucket_now_to_now", "2026-07-15T14", recBST, "2026-12-26T14", nowGMT, true},
		{"london_dst/hour_bucket_prev_to_prev", "2026-07-15T13", recBST, "2026-12-26T13", nowGMT, true},
		{"london_dst/hhmm_slot_now_to_now", "14:20", recBST, "14:50", nowGMT, true},
		{"london_dst/sql_datetime_now_to_now", "2026-07-15 14:10:00", recBST10, "2026-12-26 13:10:00", nowGMT10, true},
		{"london_dst/sql_datetime_prev_to_prev", "2026-07-15 13:10:00", recBST10, "2026-12-26 12:10:00", nowGMT10, true},
		{"london_dst/key_hour_now_to_now", "stats:2026-07-15:14", recBST, "stats:2026-12-26:14", nowGMT, true},
		// Walk 6: JS setHours(0,0,0,0) India -> CI same UTC date.
		{"walk6/js_start_of_day_india_to_ci_same_date", "2026-12-24T18:30:00Z", time.Date(2026, 12, 25, 10, 0, 0, 0, ist), "2026-12-25T00:00:00Z", time.Date(2026, 12, 25, 16, 0, 0, 0, time.UTC), true},
		{"walk6/js_start_of_day_india_to_ci_wrong_day_rejected", "2026-12-23T18:30:00Z", time.Date(2026, 12, 25, 10, 0, 0, 0, ist), "2026-12-25T00:00:00Z", time.Date(2026, 12, 25, 16, 0, 0, 0, time.UTC), false},
		// Walk 7: Java atStartOfDay().toString() (YYYY-MM-DDT00:00) & 23:59.
		{"walk7/java_start_of_day_hhmm_utc_to_ist", "2026-12-24T00:00", time.Date(2026, 12, 24, 20, 57, 0, 0, time.UTC), "2026-12-26T00:00", time.Date(2026, 12, 25, 20, 57, 0, 0, time.UTC).In(ist), true},
		{"walk7/java_end_of_day_2359_utc_to_ist", "2026-12-24T23:59", time.Date(2026, 12, 24, 20, 57, 0, 0, time.UTC), "2026-12-26T23:59", time.Date(2026, 12, 25, 20, 57, 0, 0, time.UTC).In(ist), true},
		{"walk7/java_start_of_day_wrong_day_rejected", "2026-12-23T00:00", time.Date(2026, 12, 24, 20, 57, 0, 0, time.UTC), "2026-12-26T00:00", time.Date(2026, 12, 25, 20, 57, 0, 0, time.UTC).In(ist), false},
		// Walk 8: Java truncatedTo(HOURS) (MM=00, SS=00).
		{"walk8/java_truncated_to_hours_utc", "2026-12-25T14:00:00", time.Date(2026, 12, 25, 14, 20, 0, 0, time.UTC), "2026-12-26T14:00:00", time.Date(2026, 12, 26, 14, 50, 0, 0, time.UTC), true},
		{"walk8/java_truncated_to_hours_wrong_hour_rejected", "2026-12-25T14:00:00", time.Date(2026, 12, 25, 14, 20, 0, 0, time.UTC), "2026-12-26T13:00:00", time.Date(2026, 12, 26, 14, 50, 0, 0, time.UTC), false},
		{"walk26/fixed_nightly_0200_far_from_clock_rejected", "2026-12-25 02:00:00", time.Date(2026, 12, 25, 14, 20, 0, 0, time.UTC), "2026-12-26 02:00:00", time.Date(2026, 12, 26, 14, 50, 0, 0, time.UTC), false},
	}
	for _, r := range rows {
		got := SameClockDistanceAcrossZones(r.rec, r.recAt, r.live, r.now)
		t.Logf("ROW %-52s got %-5v want %-5v same=%v", r.name, got, r.want, got == r.want)
		if got != r.want {
			t.Errorf("%s: got %v, want %v", r.name, got, r.want)
		}
	}
}
func TestSameClockDistanceAcrossZones_YearMonthAndClockMonthMoved(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+30*60)
	recDec := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	nowJan := time.Date(2027, 1, 25, 10, 0, 0, 0, time.UTC)
	nowDecSame := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	ymCases := []struct {
		name  string
		rec   string
		recAt time.Time
		live  string
		now   time.Time
		want  bool
	}{
		{"this_month_one_month_later_iso", "2026-12", recDec, "2027-01", nowJan, true},
		{"prev_month_one_month_later_iso", "2026-11", recDec, "2026-12", nowJan, true},
		{"embedded_like_prefix_one_month_later", "2026-12%", recDec, "2027-01%", nowJan, true},
		{"embedded_path_one_month_later", "/ledger/2026-11/summary", recDec, "/ledger/2026-12/summary", nowJan, true},
		{"embedded_v1_path_one_month_later", "/v1/2026-12", recDec, "/v1/2027-01", nowJan, true},
		{"embedded_path_trailing_digits", "/ledger/2026-12/123", recDec, "/ledger/2027-01/123", nowJan, true},
		{"embedded_prefix_digits_dash", "t1_2026-12", recDec, "t1_2027-01", nowJan, true},
		{"embedded_prefix_digits_underscore", "ledger2_2026_12", recDec, "ledger2_2027_01", nowJan, true},
		{"embedded_sql_where_clause", "WHERE ym = '2026-12'", recDec, "WHERE ym = '2027-01'", nowJan, true},
		{"slash_year_month_one_month_later", "2026/12", recDec, "2027/01", nowJan, true},
		{"dot_year_month_one_month_later", "2026.12", recDec, "2027.01", nowJan, true},
		{"underscore_year_month_one_month_later", "2026_12", recDec, "2027_01", nowJan, true},
		{"compact_year_month_standalone", "202612", recDec, "202701", nowJan, true},
		{"wrong_month_distance_rejected", "2026-11", recDec, "2027-01", nowJan, false},
		{"same_month_clock_does_not_match", "2026-11", recDec, "2026-12", nowDecSame, false},
		{"equal_month_returns_false", "2026-12", recDec, "2026-12", nowJan, false},
		{"far_fixed_year_month_rejected", "2022-01", recDec, "2022-02", nowJan, false},
		{"full_date_not_shrunk_to_year_month", "2026-12-15", recDec, "2027-01-15", time.Date(2027, 1, 24, 10, 0, 0, 0, time.UTC), false},
		{"slash_full_date_not_shrunk", "2026/12/15", recDec, "2027/01/15", time.Date(2027, 1, 24, 10, 0, 0, 0, time.UTC), false},
		{"embedded_full_date_not_shrunk", "pfx:2026-12-15", recDec, "pfx:2027-01-15", time.Date(2027, 1, 24, 10, 0, 0, 0, time.UTC), false},
		{"ist_local_month_rollover_same_utc_dec", "2026-12", time.Date(2026, 12, 31, 14, 0, 0, 0, ist), "2027-01", time.Date(2026, 12, 31, 19, 0, 0, 0, time.UTC), true},
	}
	for _, tc := range ymCases {
		if got := SameClockDistanceAcrossZones(tc.rec, tc.recAt, tc.live, tc.now); got != tc.want {
			t.Errorf("%s: SameClockDistanceAcrossZones(%q, %s, %q, %s) = %v, want %v", tc.name, tc.rec, tc.recAt, tc.live, tc.now, got, tc.want)
		}
	}

	movedCases := []struct {
		name  string
		recAt time.Time
		now   time.Time
		want  bool
	}{
		{"zero_recAt", time.Time{}, nowJan, false},
		{"same_month_next_day", recDec, nowDecSame, false},
		{"one_month_later", recDec, nowJan, true},
		{"cross_zone_immediate_no_false_move", time.Date(2026, 12, 31, 19, 29, 0, 0, time.UTC), time.Date(2026, 12, 31, 19, 29, 30, 0, time.UTC).In(ist), false},
		{"local_ist_month_rollover_same_utc_day", time.Date(2026, 12, 31, 14, 0, 0, 0, ist), time.Date(2026, 12, 31, 19, 0, 0, 0, time.UTC), true},
	}
	for _, tc := range movedCases {
		if got := ClockMonthMoved(tc.recAt, tc.now); got != tc.want {
			t.Errorf("%s: ClockMonthMoved(%s, %s) = %v, want %v", tc.name, tc.recAt, tc.now, got, tc.want)
		}
	}
}
