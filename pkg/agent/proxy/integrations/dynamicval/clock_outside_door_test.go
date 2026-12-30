package dynamicval

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestOutsideToInsideClockMismatch_DoorMatrix(t *testing.T) {
	// Same-day replay in UTC covering PostgreSQL, MySQL, Redis, MongoDB,
	// HTTP/1.1, HTTP/2, and gRPC outside-to-inside clock shapes.
	recAt := time.Date(2026, 12, 26, 0, 5, 7, 0, time.UTC)
	now := time.Date(2026, 12, 26, 0, 5, 12, 0, time.UTC)

	tests := []struct {
		name     string
		recorded string
		live     string
		want     bool // true = REFUSE mismatch, false = ALLOW
	}{
		// --- Standalone day / key / time / ts / hour (only_y_asked_t, only_t_asked_y, only_t_asked_2y) ---
		{"day_only_y_asked_t", "2026-12-25", "2026-12-26", true},
		{"day_only_t_asked_y", "2026-12-26", "2026-12-25", true},
		{"day_only_t_asked_2y", "2026-12-26", "2026-12-24", true},
		{"day_equal_control", "2026-12-26", "2026-12-26", false},

		{"key_only_y_asked_t", "visits:2026-12-25", "visits:2026-12-26", true},
		{"key_only_t_asked_y", "visits:2026-12-26", "visits:2026-12-25", true},
		{"key_only_t_asked_2y", "visits:2026-12-26", "visits:2026-12-24", true},
		{"key_equal_control", "visits:2026-12-26", "visits:2026-12-26", false},

		{"time_only_y_asked_t", "2026-12-25 00:05:07", "2026-12-26 00:05:12", true},
		{"time_only_t_asked_y", "2026-12-26 00:05:07", "2026-12-25 00:05:12", true},
		{"time_only_t_asked_2y", "2026-12-26 00:05:07", "2026-12-24 00:05:12", true},
		{"time_both_n0_same_offset", "2026-12-26 00:05:07", "2026-12-26 00:05:12", false},
		{"time_both_nm1_same_offset", "2026-12-25 00:05:07", "2026-12-25 00:05:12", false},

		{"ts_only_y_asked_t_1h", "ts:2026-12-25 23:05:07", "ts:2026-12-26 00:05:12", true},
		{"ts_only_t_asked_y_1h", "ts:2026-12-26 00:05:07", "ts:2026-12-25 23:05:12", true},
		{"ts_only_t_asked_2y_2h", "ts:2026-12-26 00:05:07", "ts:2026-12-25 22:05:12", true},
		{"ts_both_n0_same_offset", "ts:2026-12-26 00:05:07", "ts:2026-12-26 00:05:12", false},
		{"ts_both_nm1_same_offset", "ts:2026-12-25 23:05:07", "ts:2026-12-25 23:05:12", false},

		{"hour_only_y_asked_t_1h", "log:2026-12-25:23", "log:2026-12-26:00", true},
		{"hour_only_t_asked_y_1h", "log:2026-12-26:00", "log:2026-12-25:23", true},
		{"hour_only_t_asked_2y_2h", "log:2026-12-26:00", "log:2026-12-25:22", true},
		{"hour_equal_control", "log:2026-12-26:00", "log:2026-12-26:00", false},

		// --- Redis ZREVRANGEBYLEX brackets and prefixed GET keys ---
		{"redis_zrev_time_y_asked_t", "[2026-12-25 00:05:07~", "[2026-12-26 00:05:12~", true},
		{"redis_zrev_time_t_asked_y", "[2026-12-26 00:05:07~", "[2026-12-25 00:05:12~", true},
		{"redis_zrev_time_both_n0", "[2026-12-26 00:05:07~", "[2026-12-26 00:05:12~", false},
		{"redis_zrev_ts_y_asked_t", "[ts:2026-12-25 23:05:07~", "[ts:2026-12-26 00:05:12~", true},
		{"redis_zrev_ts_t_asked_2y", "[ts:2026-12-26 00:05:07~", "[ts:2026-12-25 22:05:12~", true},
		{"redis_zrev_ts_both_n0", "[ts:2026-12-26 00:05:07~", "[ts:2026-12-26 00:05:12~", false},
		{"redis_get_hour_1h", "d_redis_hour_read_y_asked_t:log:2026-12-25:23", "d_redis_hour_read_y_asked_t:log:2026-12-26:00", true},
		{"redis_get_key_day", "d_redis_key_read_t_asked_y:visits:2026-12-26", "d_redis_key_read_t_asked_y:visits:2026-12-25", true},

		// --- SQL text reads and writes (PG ClientCursor / MySQL plain) ---
		{
			"sql_read_day_y_asked_t",
			"SELECT val FROM d_pgtext_day_read_y_asked_t WHERE k = '2026-12-25'",
			"SELECT val FROM d_pgtext_day_read_y_asked_t WHERE k = '2026-12-26'",
			true,
		},
		{
			"sql_write_day_t_asked_y",
			"INSERT INTO d_pgtext_day_write_t_asked_y(k, val) VALUES ('2026-12-26', 'w') RETURNING nr",
			"INSERT INTO d_pgtext_day_write_t_asked_y(k, val) VALUES ('2026-12-25', 'w') RETURNING nr",
			true,
		},
		{
			"sql_write_ts_1h_t_asked_y",
			"INSERT INTO d_mysql_ts_write_t_asked_y(k, val) VALUES ('ts:2026-12-26 00:05:07', 'w')",
			"INSERT INTO d_mysql_ts_write_t_asked_y(k, val) VALUES ('ts:2026-12-25 23:05:12', 'w')",
			true,
		},
		{
			"sql_write_with_sibling_uuid_day_mismatch",
			"INSERT INTO events(req_id, k, val) VALUES ('a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d', '2026-12-25', 'w')",
			"INSERT INTO events(req_id, k, val) VALUES ('f9e8d7c6-b5a4-4321-9876-543210fedcba', '2026-12-26', 'w')",
			true,
		},
		{
			"sql_write_with_sibling_uuid_same_day_allowed",
			"INSERT INTO events(req_id, k, val) VALUES ('a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d', '2026-12-26', 'w')",
			"INSERT INTO events(req_id, k, val) VALUES ('f9e8d7c6-b5a4-4321-9876-543210fedcba', '2026-12-26', 'w')",
			false,
		},

		// --- HTTP/1.1 GET (path + URL-encoded query) and POST JSON bodies ---
		{
			"http_get_path_day",
			"/d_http_day_read_y_asked_t/2026-12-25",
			"/d_http_day_read_y_asked_t/2026-12-26",
			true,
		},
		{
			"http_get_query_urlencoded_time_mismatch",
			"/d_http_time_read_y_asked_t?at=2026-12-25%2000%3A05%3A07",
			"/d_http_time_read_y_asked_t?at=2026-12-26%2000%3A05%3A12",
			true,
		},
		{
			"http_get_query_urlencoded_ts_mismatch",
			"/d_http_ts_read_t_asked_y?at=ts%3A2026-12-26%2000%3A05%3A07",
			"/d_http_ts_read_t_asked_y?at=ts%3A2026-12-25%2023%3A05%3A12",
			true,
		},
		{
			"http_get_query_urlencoded_ts_same_offset",
			"/d_http_ts_read_both?at=ts%3A2026-12-26%2000%3A05%3A07",
			"/d_http_ts_read_both?at=ts%3A2026-12-26%2000%3A05%3A12",
			false,
		},
		{
			"http_get_query_form_plus_time_mismatch",
			"/d_http_time_read_y_asked_t?at=2026-12-25+00%3A05%3A07",
			"/d_http_time_read_y_asked_t?at=2026-12-26+00%3A05%3A12",
			true,
		},
		{
			"http_get_query_form_plus_rfc3339_offset_preserved",
			"/events?at=2026-12-26T05%3A35%3A07+05%3A30",
			"/events?at=2026-12-26T05%3A35%3A12+05%3A30",
			false,
		},
		{
			"sql_birthday_and_clock_day_combined",
			"SELECT * FROM u WHERE dob = '1990-04-12' AND day = '2026-12-25'",
			"SELECT * FROM u WHERE dob = '1990-04-13' AND day = '2026-12-26'",
			true,
		},
		{
			"http_get_multi_query_with_uuid_and_day",
			"/reports?req_id=11111111-2222-4333-8444-555555555555&at=2026-12-25",
			"/reports?req_id=aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee&at=2026-12-26",
			true,
		},
		{
			"http_post_json_day_mismatch",
			`{"at":"2026-12-25"}`,
			`{"at":"2026-12-26"}`,
			true,
		},
		{
			"http_post_json_ts_mismatch",
			`{"at":"ts:2026-12-26 00:05:07"}`,
			`{"at":"ts:2026-12-25 23:05:12"}`,
			true,
		},
		{
			"http_post_json_sibling_uuid_and_day_mismatch",
			`{"req_id":"11111111-2222-4333-8444-555555555555","at":"2026-12-25"}`,
			`{"req_id":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee","at":"2026-12-26"}`,
			true,
		},
		{
			"http_post_json_reordered_keys_day_mismatch",
			`{"at":"2026-12-25","op":"write"}`,
			`{"op":"write","at":"2026-12-26"}`,
			true,
		},
		{
			"http_post_json_sibling_uuid_same_day_allowed",
			`{"req_id":"11111111-2222-4333-8444-555555555555","at":"2026-12-26"}`,
			`{"req_id":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee","at":"2026-12-26"}`,
			false,
		},
		{
			"http_post_json_hour_key_mismatch",
			`{"hour":"00"}`,
			`{"hour":"23"}`,
			true,
		},

		// --- RFC3339, fractional seconds, Unix epochs, HH:MM(:SS), labelled hour ---
		{"rfc3339_1h_mismatch", "2026-12-25T23:05:07Z", "2026-12-26T00:05:12Z", true},
		{"rfc3339_same_offset_allowed", "2026-12-26T00:05:07Z", "2026-12-26T00:05:12Z", false},
		{"rfc3339_nano_mismatch", "2026-12-25T23:05:07.123456Z", "2026-12-26T00:05:12.654321Z", true},
		{"rfc3339_nano_same_offset", "2026-12-26T00:05:07.123456Z", "2026-12-26T00:05:12.654321Z", false},
		{
			"epoch_sec_1d_mismatch",
			fmt.Sprintf("%d", recAt.Add(-24*time.Hour).Unix()),
			fmt.Sprintf("%d", now.Unix()),
			true,
		},
		{
			"epoch_sec_same_offset_allowed",
			fmt.Sprintf("%d", recAt.Unix()),
			fmt.Sprintf("%d", now.Unix()),
			false,
		},
		{
			"epoch_ms_1h_mismatch",
			fmt.Sprintf("%d", recAt.Add(-time.Hour).UnixMilli()),
			fmt.Sprintf("%d", now.UnixMilli()),
			true,
		},
		{
			"json_numeric_epoch_mismatch",
			fmt.Sprintf(`{"ts":%d,"id":"a"}`, recAt.Add(-time.Hour).Unix()),
			fmt.Sprintf(`{"ts":%d,"id":"b"}`, now.Unix()),
			true,
		},
		{"hhmmss_1h_mismatch", "23:05:07", "00:05:12", true},
		{"hhmmss_same_offset_allowed", "00:05:07", "00:05:12", false},
		{"hhmm_1h_mismatch", "23:05", "00:05", true},
		{"labelled_hour_mismatch", "hour:23", "hour:00", true},
		{"path_hour_mismatch", "/metrics/h/23/count", "/metrics/h/00/count", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := OutsideToInsideClockMismatch(tc.recorded, recAt, tc.live, now)
			if got != tc.want {
				t.Fatalf("OutsideToInsideClockMismatch(%q, %q) = %v, want %v", tc.recorded, tc.live, got, tc.want)
			}
		})
	}
}

func TestOutsideToInsideClockMismatch_NextDayRepeatStartAndSwapDay(t *testing.T) {
	// Recorded at app startup on Dec 25, replayed inside a test on Dec 26.
	recAt := time.Date(2026, 12, 25, 10, 15, 30, 0, time.UTC)
	now := time.Date(2026, 12, 26, 14, 42, 10, 0, time.UTC)

	tests := []struct {
		name     string
		recorded string
		live     string
		want     bool
	}{
		// repeatstart: today recorded on day 1 -> today asked on day 2 = SAME distance (0d == 0d) -> ALLOW
		{"repeatstart_day_today", "2026-12-25", "2026-12-26", false},
		{"repeatstart_key_today", "visits:2026-12-25", "visits:2026-12-26", false},
		{"repeatstart_day_yesterday", "2026-12-24", "2026-12-25", false},
		{"repeatstart_hour_now", "log:2026-12-25:10", "log:2026-12-26:14", false},
		{"repeatstart_time_now", "2026-12-25 10:15:30", "2026-12-26 14:42:10", false},
		{"repeatstart_ts_now", "ts:2026-12-25 10:15:30", "ts:2026-12-26 14:42:10", false},
		{"repeatstart_midnight_epoch", fmt.Sprintf("%d", time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC).Unix()), fmt.Sprintf("%d", time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC).Unix()), false},

		// swapday equal date: day 1 recorded "2026-12-25", day 2 asks "2026-12-25" -> equal string -> ALLOW
		{"swapday_equal_date", "2026-12-25", "2026-12-25", false},
		{"swapday_equal_key", "visits:2026-12-25", "visits:2026-12-25", false},

		// Mismatches on next-day replay: day 1 recorded yesterday (-1d), day 2 asks today (0d) -> REFUSE
		{"nextday_y_asked_t_day", "2026-12-24", "2026-12-26", true},
		{"nextday_t_asked_2y_day", "2026-12-25", "2026-12-24", true},
		{"nextday_hour_wrong_offset", "log:2026-12-25:09", "log:2026-12-26:14", true},
		{"nextday_ts_wrong_offset", "ts:2026-12-25 09:15:30", "ts:2026-12-26 14:42:10", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := OutsideToInsideClockMismatch(tc.recorded, recAt, tc.live, now)
			if got != tc.want {
				t.Fatalf("OutsideToInsideClockMismatch(%q, %q) = %v, want %v", tc.recorded, tc.live, got, tc.want)
			}
		})
	}
}

func TestOutsideToInsideClockMismatch_CrossZoneAndPostMidnight(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+30*60)
	ny := time.FixedZone("EST", -5*3600)
	london, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatalf("load Europe/London: %v", err)
	}

	tests := []struct {
		name     string
		recorded string
		recAt    time.Time
		live     string
		now      time.Time
		want     bool
	}{
		// India 00:20 IST (same non-UTC zone on both sides): only_y_asked_t MUST BE REFUSED!
		{
			name:     "ist_post_midnight_only_y_asked_t_refused",
			recorded: "2026-12-25",
			recAt:    time.Date(2026, 12, 26, 0, 20, 0, 0, ist),
			live:     "2026-12-26",
			now:      time.Date(2026, 12, 26, 0, 20, 5, 0, ist),
			want:     true,
		},
		{
			name:     "ist_post_midnight_only_t_asked_y_refused",
			recorded: "visits:2026-12-26",
			recAt:    time.Date(2026, 12, 26, 0, 20, 0, 0, ist),
			live:     "visits:2026-12-25",
			now:      time.Date(2026, 12, 26, 0, 20, 5, 0, ist),
			want:     true,
		},
		// New York 00:20 EST (same non-UTC zone on both sides): only_y_asked_t MUST BE REFUSED!
		{
			name:     "ny_post_midnight_only_y_asked_t_refused",
			recorded: "2026-12-25",
			recAt:    time.Date(2026, 12, 26, 0, 20, 0, 0, ny),
			live:     "2026-12-26",
			now:      time.Date(2026, 12, 26, 0, 20, 5, 0, ny),
			want:     true,
		},
		// Genuine cross-zone CI UTC -> IST laptop: UTC today ("2026-12-25") -> IST today ("2026-12-26") = SAME distance (0d == 0d) -> ALLOW!
		{
			name:     "ci_utc_to_ist_today_allowed",
			recorded: "2026-12-25",
			recAt:    time.Date(2026, 12, 25, 18, 50, 0, 0, time.UTC),
			live:     "2026-12-26",
			now:      time.Date(2026, 12, 26, 0, 20, 5, 0, ist),
			want:     false,
		},
		// Genuine cross-zone CI UTC -> IST laptop: UTC yesterday ("2026-12-24") -> IST today ("2026-12-26") = WRONG distance -> REFUSE!
		{
			name:     "ci_utc_to_ist_wrong_day_refused",
			recorded: "2026-12-24",
			recAt:    time.Date(2026, 12, 25, 18, 50, 0, 0, time.UTC),
			live:     "2026-12-26",
			now:      time.Date(2026, 12, 26, 0, 20, 5, 0, ist),
			want:     true,
		},
		// Mirror: IST laptop -> CI UTC: IST today ("2026-12-26") -> UTC today ("2026-12-25") = SAME distance -> ALLOW!
		{
			name:     "ist_to_ci_utc_today_allowed",
			recorded: "2026-12-26",
			recAt:    time.Date(2026, 12, 26, 0, 20, 0, 0, ist),
			live:     "2026-12-25",
			now:      time.Date(2026, 12, 25, 18, 50, 5, 0, time.UTC),
			want:     false,
		},
		// London summer BST (+01:00) -> winter GMT (+00:00) local day match -> ALLOW!
		{
			name:     "london_bst_to_gmt_today_allowed",
			recorded: "2026-07-10",
			recAt:    time.Date(2026, 7, 10, 0, 30, 0, 0, time.FixedZone("", 3600)),
			live:     "2026-12-26",
			now:      time.Date(2026, 12, 26, 0, 30, 0, 0, london),
			want:     false,
		},
		// London summer BST (+01:00) -> winter GMT (+00:00) wrong day -> REFUSE!
		{
			name:     "london_bst_to_gmt_wrong_day_midday_refused",
			recorded: "2026-07-09",
			recAt:    time.Date(2026, 7, 10, 14, 30, 0, 0, time.FixedZone("", 3600)),
			live:     "2026-12-26",
			now:      time.Date(2026, 12, 26, 14, 30, 0, 0, london),
			want:     true,
		},
		{
			name:     "london_bst_to_gmt_wrong_day_post_midnight_refused",
			recorded: "2026-07-08",
			recAt:    time.Date(2026, 7, 10, 0, 30, 0, 0, time.FixedZone("", 3600)),
			live:     "2026-12-26",
			now:      time.Date(2026, 12, 26, 0, 30, 0, 0, london),
			want:     true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := OutsideToInsideClockMismatch(tc.recorded, tc.recAt, tc.live, tc.now)
			if got != tc.want {
				t.Fatalf("OutsideToInsideClockMismatch(%q, %q) = %v, want %v", tc.recorded, tc.live, got, tc.want)
			}
		})
	}
}

func TestOutsideToInsideClockMismatch_NonClockHistoricalAndBounds(t *testing.T) {
	recAt := time.Date(2026, 12, 26, 14, 20, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 14, 20, 5, 0, time.UTC)

	tests := []struct {
		name     string
		recorded string
		recAt    time.Time
		live     string
		now      time.Time
		want     bool
	}{
		// Birthdays and old historical invoice/control dates (> 400 days from clock) MUST NOT trigger mismatch!
		{"birthday_iso", "1990-04-12", recAt, "1990-04-13", now, false},
		{"birthday_embedded", "dob:1990-04-12", recAt, "dob:1991-06-15", now, false},
		{"old_invoice_2024", "2024-01-01", recAt, "2024-01-02", now, false},
		{"old_table_control_2020", "events_20200101", recAt, "events_20200102", now, false},
		{"old_timestamp_1995", "1995-08-20 12:00:00", recAt, "1995-08-21 12:00:00", now, false},
		{"old_json_birthday", `{"user":"alice","dob":"1990-04-12"}`, recAt, `{"user":"bob","dob":"1991-05-10"}`, now, false},

		// Plain non-clock strings, counts, IDs, phone numbers, versions -> NEVER mismatch
		{"plain_words", "alpha", recAt, "beta", now, false},
		{"plain_numbers", "100", recAt, "200", now, false},
		{"unlabelled_2digit", "14", recAt, "13", now, false},
		{"unlabelled_embedded_2digit", "order-14-item", recAt, "order-13-item", now, false},
		{"phone_numbers_10digit", "9876543210", recAt, "9876543211", now, false},
		{"old_10digit_ids", "1000000001", recAt, "1000000002", now, false},
		{"unrelated_business_hours_far_from_clock", "08:00", recAt, "20:00", now, false},
		{"mismatched_date_vs_word", "2026-12-26", recAt, "today", now, false},

		// Equal clock second jitter within +/-10s tolerance -> ALLOW
		{"hhmmss_same_clock_second_within_tol", "14:20:00", recAt, "14:20:02", recAt, false},
		{"hhmmss_same_clock_second_over_tol", "14:20:00", recAt, "13:20:00", recAt, true},

		// Zero recordedAt / empty / oversized (> 64 KiB) -> fail open to existing parser behavior (false)
		{"zero_recordedAt", "2026-12-25", time.Time{}, "2026-12-26", now, false},
		{"empty_recorded", "", recAt, "2026-12-26", now, false},
		{"empty_live", "2026-12-25", recAt, "", now, false},
		{"boundary_65536_bytes_checked_refused", strings.Repeat("x", 65536-11) + " 2026-12-25", recAt, strings.Repeat("x", 65536-11) + " 2026-12-26", now, true},
		{"boundary_65537_bytes_over_limit_allowed", strings.Repeat("x", 65537-11) + " 2026-12-25", recAt, strings.Repeat("x", 65537-11) + " 2026-12-26", now, false},
		{"oversized_payload_1MB", strings.Repeat("x", 1024*1024) + "2026-12-25", recAt, strings.Repeat("x", 1024*1024) + "2026-12-26", now, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := OutsideToInsideClockMismatch(tc.recorded, tc.recAt, tc.live, tc.now)
			if got != tc.want {
				t.Fatalf("OutsideToInsideClockMismatch = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOutsideToInsideClockMismatchAny_PositionalSlices(t *testing.T) {
	recAt := time.Date(2026, 12, 26, 0, 5, 7, 0, time.UTC)
	now := time.Date(2026, 12, 26, 0, 5, 12, 0, time.UTC)

	// Redis ZREVRANGEBYLEX args: [key, max, min, "LIMIT", "0", "1"]
	if !OutsideToInsideClockMismatchAny(
		[]string{"d_redis_ts_read", "[ts:2026-12-25 23:05:07~", "-", "LIMIT", "0", "1"},
		recAt,
		[]string{"d_redis_ts_read", "[ts:2026-12-26 00:05:12~", "-", "LIMIT", "0", "1"},
		now,
	) {
		t.Fatal("expected Redis ZREVRANGEBYLEX 1h ts mismatch to return true")
	}

	// PG/MySQL prepared bind params: [uuid, day, val]
	if !OutsideToInsideClockMismatchAny(
		[]string{"11111111-2222-4333-8444-555555555555", "2026-12-25", "w"},
		recAt,
		[]string{"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", "2026-12-26", "w"},
		now,
	) {
		t.Fatal("expected SQL bind param day mismatch to return true")
	}

	// Same clock distance bind params (next-day repeatstart): must return false
	nextDay := time.Date(2026, 12, 27, 0, 5, 12, 0, time.UTC)
	if OutsideToInsideClockMismatchAny(
		[]string{"11111111-2222-4333-8444-555555555555", "2026-12-26", "w"},
		recAt,
		[]string{"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", "2026-12-27", "w"},
		nextDay,
	) {
		t.Fatal("expected next-day same-distance bind param to return false")
	}

	// Mismatched lengths or empty -> false
	if OutsideToInsideClockMismatchAny([]string{"2026-12-25"}, recAt, []string{"2026-12-26", "extra"}, now) {
		t.Fatal("expected mismatched slice lengths to return false")
	}
	if OutsideToInsideClockMismatchAny(nil, recAt, nil, now) {
		t.Fatal("expected empty slices to return false")
	}
}

func TestOutsideToInsideClockMismatch_ToleranceRoundedPeriodsAndSets(t *testing.T) {
	tests := []struct {
		name     string
		recorded string
		recAt    time.Time
		live     string
		now      time.Time
		want     bool // true = REFUSE mismatch, false = ALLOW
	}{
		// --- Pre-call capture lag / poller drift within +/-5m tolerance ---
		{
			name:     "litellm_slow_start_25s_to_0s_allowed",
			recorded: `{"startTime":"2026-12-25T10:15:05Z"}`,
			recAt:    time.Date(2026, 12, 25, 10, 15, 30, 0, time.UTC),
			live:     `{"startTime":"2026-12-26T14:42:10Z"}`,
			now:      time.Date(2026, 12, 26, 14, 42, 10, 0, time.UTC),
			want:     false,
		},
		{
			name:     "eureka_heartbeat_epoch_ms_30s_to_60s_allowed",
			recorded: fmt.Sprintf("/eureka/apps/SVC?lastDirtyTimestamp=%d", time.Date(2026, 12, 25, 10, 15, 0, 0, time.UTC).UnixMilli()),
			recAt:    time.Date(2026, 12, 25, 10, 15, 30, 0, time.UTC),
			live:     fmt.Sprintf("/eureka/apps/SVC?lastDirtyTimestamp=%d", time.Date(2026, 12, 26, 14, 41, 10, 0, time.UTC).UnixMilli()),
			now:      time.Date(2026, 12, 26, 14, 42, 10, 0, time.UTC),
			want:     false,
		},
		{
			name:     "poller_since_60s_to_95s_allowed",
			recorded: "/events?since=2026-12-25T10:14:30Z",
			recAt:    time.Date(2026, 12, 25, 10, 15, 30, 0, time.UTC),
			live:     "/events?since=2026-12-26T14:40:35Z",
			now:      time.Date(2026, 12, 26, 14, 42, 10, 0, time.UTC),
			want:     false,
		},
		{
			name:     "door_ts_1h_mismatch_still_refused",
			recorded: "ts:2026-12-26 00:05:07",
			recAt:    time.Date(2026, 12, 26, 0, 5, 7, 0, time.UTC),
			live:     "ts:2026-12-25 23:05:12",
			now:      time.Date(2026, 12, 26, 0, 5, 12, 0, time.UTC),
			want:     true,
		},

		// --- Rounded times: RFC3339, epochs, naive -24h, 15m/5m grids, minute edge ---
		{
			name:     "go_hour_truncated_rfc3339_allowed",
			recorded: "/metrics?start=2026-12-25T10:00:00Z",
			recAt:    time.Date(2026, 12, 25, 10, 15, 30, 0, time.UTC),
			live:     "/metrics?start=2026-12-26T14:00:00Z",
			now:      time.Date(2026, 12, 26, 14, 42, 10, 0, time.UTC),
			want:     false,
		},
		{
			name:     "ist_hour_truncated_rfc3339_allowed",
			recorded: `{"bucket":"2026-12-25T10:00:00+05:30"}`,
			recAt:    time.Date(2026, 12, 25, 10, 15, 30, 0, time.FixedZone("IST", 5*3600+30*60)),
			live:     `{"bucket":"2026-12-26T14:00:00+05:30"}`,
			now:      time.Date(2026, 12, 26, 14, 42, 10, 0, time.FixedZone("IST", 5*3600+30*60)),
			want:     false,
		},
		{
			name:     "go_hour_truncated_rfc3339_wrong_hour_refused",
			recorded: "/metrics?start=2026-12-25T09:00:00Z",
			recAt:    time.Date(2026, 12, 25, 10, 15, 30, 0, time.UTC),
			live:     "/metrics?start=2026-12-26T14:00:00Z",
			now:      time.Date(2026, 12, 26, 14, 42, 10, 0, time.UTC),
			want:     true,
		},
		{
			name:     "grafana_epoch_60s_step_allowed",
			recorded: fmt.Sprintf("/query_range?start=%d", time.Date(2026, 12, 25, 9, 15, 0, 0, time.UTC).Unix()),
			recAt:    time.Date(2026, 12, 25, 10, 15, 30, 0, time.UTC),
			live:     fmt.Sprintf("/query_range?start=%d", time.Date(2026, 12, 26, 13, 42, 0, 0, time.UTC).Unix()),
			now:      time.Date(2026, 12, 26, 14, 42, 5, 0, time.UTC),
			want:     false,
		},
		{
			name:     "java_minus_24h_truncated_to_hours_allowed",
			recorded: "2026-12-24T10:00:00",
			recAt:    time.Date(2026, 12, 25, 10, 15, 30, 0, time.UTC),
			live:     "2026-12-25T14:00:00",
			now:      time.Date(2026, 12, 26, 14, 42, 10, 0, time.UTC),
			want:     false,
		},
		{
			name:     "quarter_hour_bucket_15m_allowed",
			recorded: "2026-12-25T10:15",
			recAt:    time.Date(2026, 12, 25, 10, 22, 0, 0, time.UTC),
			live:     "2026-12-26T14:30",
			now:      time.Date(2026, 12, 26, 14, 31, 0, 0, time.UTC),
			want:     false,
		},
		{
			name:     "cron_next_run_5m_grid_allowed",
			recorded: `{"next_run_at":"2026-12-25T10:20:00Z"}`,
			recAt:    time.Date(2026, 12, 25, 10, 17, 50, 0, time.UTC),
			live:     `{"next_run_at":"2026-12-26T14:45:00Z"}`,
			now:      time.Date(2026, 12, 26, 14, 40, 50, 0, time.UTC),
			want:     false,
		},
		{
			name:     "hhmm_minute_edge_jitter_allowed",
			recorded: "10:15",
			recAt:    time.Date(2026, 12, 25, 10, 15, 59, 0, time.UTC),
			live:     "14:42",
			now:      time.Date(2026, 12, 26, 14, 43, 1, 0, time.UTC),
			want:     false,
		},

		// --- Period starts/ends: month start, year start, month end, Monday of week ---
		{
			name:     "month_start_nov_to_dec_allowed",
			recorded: `{"month_start":"2026-11-01"}`,
			recAt:    time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC),
			live:     `{"month_start":"2026-12-01"}`,
			now:      time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
			want:     false,
		},
		{
			name:     "month_start_compact_path_allowed",
			recorded: "/usage/20261101",
			recAt:    time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC),
			live:     "/usage/20261201",
			now:      time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
			want:     false,
		},
		{
			name:     "month_start_dec31_to_jan1_allowed",
			recorded: `{"from":"2026-12-01"}`,
			recAt:    time.Date(2026, 12, 31, 18, 0, 0, 0, time.UTC),
			live:     `{"from":"2027-01-01"}`,
			now:      time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC),
			want:     false,
		},
		{
			name:     "month_end_nov30_to_dec31_allowed",
			recorded: `{"to":"2026-11-30"}`,
			recAt:    time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC),
			live:     `{"to":"2026-12-31"}`,
			now:      time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
			want:     false,
		},
		{
			name:     "one_month_ago_nov25_to_dec26_allowed",
			recorded: "2026-10-25",
			recAt:    time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC),
			live:     "2026-11-26",
			now:      time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
			want:     false,
		},
		{
			name:     "week_start_monday_wed_to_next_week_sat_allowed",
			recorded: `{"week_start":"2026-12-21"}`,
			recAt:    time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC), // Wed
			live:     `{"week_start":"2026-12-28"}`,
			now:      time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC), // Sat of next week
			want:     false,
		},
		{
			name:     "week_start_wrong_week_still_refused",
			recorded: `{"week_start":"2026-12-14"}`,
			recAt:    time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC), // last Monday (-1w)
			live:     `{"week_start":"2026-12-28"}`,
			now:      time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC), // this Monday (0w)
			want:     true,
		},
		{
			name:     "midnight_rfc3339_month_start_allowed",
			recorded: "2026-11-01T00:00:00Z",
			recAt:    time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC),
			live:     "2026-12-01T00:00:00Z",
			now:      time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
			want:     false,
		},

		// --- Reordered equal dates in JSON arrays and numeric JSON hour ---
		{
			name:     "json_array_same_dates_reordered_allowed",
			recorded: `{"dates":["2026-12-26","2026-12-27"]}`,
			recAt:    time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
			live:     `{"dates":["2026-12-27","2026-12-26"]}`,
			now:      time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC),
			want:     false,
		},
		{
			name:     "json_array_different_date_after_cancel_refused",
			recorded: `{"dates":["2026-12-25","2026-12-26"]}`,
			recAt:    time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
			live:     `{"dates":["2026-12-26","2026-12-27"]}`,
			now:      time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC),
			want:     true,
		},
		{
			name:     "json_numeric_hour_mismatch_refused",
			recorded: `{"hour":10}`,
			recAt:    time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
			live:     `{"hour":9}`,
			now:      time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC),
			want:     true,
		},
		{
			name:     "json_numeric_hour_same_distance_allowed",
			recorded: `{"hour":10}`,
			recAt:    time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC),
			live:     `{"hour":14}`,
			now:      time.Date(2026, 12, 26, 14, 0, 5, 0, time.UTC),
			want:     false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := OutsideToInsideClockMismatch(tc.recorded, tc.recAt, tc.live, tc.now)
			if got != tc.want {
				t.Fatalf("OutsideToInsideClockMismatch(%q, %q) = %v, want %v", tc.recorded, tc.live, got, tc.want)
			}
		})
	}
}

func TestOutsideToInsideClockMismatch_CompoundFormsPeriodsAndRollingLists(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+30*60)
	u1 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	u2 := time.Date(2026, 12, 25, 10, 5, 0, 0, time.UTC)
	day1 := time.Date(2026, 12, 25, 10, 15, 30, 0, time.UTC)
	day2 := time.Date(2026, 12, 26, 14, 42, 10, 0, time.UTC)
	const uuidA = "0b7d3c52-1f7e-4a34-9d55-3f2f7a1c9e10"
	const uuidB = "d41f6a80-77c1-4c0e-8f0a-52b9f1e6c733"
	pad19KB := strings.Repeat("lorem ipsum ", 1600)

	tests := []struct {
		name     string
		recorded string
		recAt    time.Time
		live     string
		now      time.Time
		want     bool
	}{
		// --- Compound paths, keys, ranges, SQL inside JSON, sibling IDs, 8-digit JSON numbers, months, weeks, 19 KB text ---
		{"path_two_dates_refused", "/report/2026-12-24/2026-12-25", u1, "/report/2026-12-23/2026-12-24", u2, true},
		{"key_two_dates_refused", "visits:2026-12-24:2026-12-25", u1, "visits:2026-12-23:2026-12-24", u2, true},
		{"json_range_dotdot_refused", `{"range":"2026-12-24..2026-12-25"}`, u1, `{"range":"2026-12-23..2026-12-24"}`, u2, true},
		{"json_sql_between_refused", `{"q":"d BETWEEN '2026-12-24' AND '2026-12-25'"}`, u1, `{"q":"d BETWEEN '2026-12-23' AND '2026-12-24'"}`, u2, true},
		{"json_url_multi_query_refused", `{"url":"/reports?req_id=` + uuidA + `&at=2026-12-24"}`, u1, `{"url":"/reports?req_id=` + uuidB + `&at=2026-12-25"}`, u2, true},
		{"path_uuid_and_date_refused", "/u/" + uuidA + "/2026-12-24", u1, "/u/" + uuidB + "/2026-12-25", u2, true},
		{"key_uuid_and_date_refused", "report:" + uuidA + ":2026-12-24", u1, "report:" + uuidB + ":2026-12-25", u2, true},
		{"key_date_and_uuid_refused", "report:2026-12-24:" + uuidA, u1, "report:2026-12-25:" + uuidB, u2, true},
		{"key_uuid_same_day_allowed", "report:" + uuidA + ":2026-12-25", u1, "report:" + uuidB + ":2026-12-25", u2, false},
		{"json_number_compact_date_refused", `{"d":20261224}`, u1, `{"d":20261225}`, u2, true},
		{"json_number_compact_date_next_day_allowed", `{"d":20261225}`, day1, `{"d":20261226}`, day2, false},
		{"year_month_same_month_refused", "2026-11", u1, "2026-12", u2, true},
		{"key_year_month_same_month_refused", "sales:2026-11", u1, "sales:2026-12", u2, true},
		{"year_month_next_month_allowed", "2026-11", time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC), "2026-12", day2, false},
		{"year_month_historical_allowed", "2020-01", u1, "2020-02", u2, false},
		{"iso_week_same_week_refused", "2026-W51", u1, "2026-W52", u2, true},
		{"iso_week_next_week_allowed", "2026-W52", day1, "2026-W53", time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC), false},
		{"long_19kb_text_date_refused", pad19KB + "2026-12-24", u1, pad19KB + "2026-12-25", u2, true},

		// --- Ordered rolling date lists on next-day / next-month replay ---
		{
			name:     "rolling_list_yesterday_today_next_day_allowed",
			recorded: `{"dates":["2026-12-24","2026-12-25"]}`,
			recAt:    day1,
			live:     `{"dates":["2026-12-25","2026-12-26"]}`,
			now:      day2,
			want:     false,
		},
		{
			name:     "rolling_list_last_7_days_next_day_allowed",
			recorded: `{"dates":["2026-12-19","2026-12-20","2026-12-21","2026-12-22","2026-12-23","2026-12-24","2026-12-25"]}`,
			recAt:    day1,
			live:     `{"dates":["2026-12-20","2026-12-21","2026-12-22","2026-12-23","2026-12-24","2026-12-25","2026-12-26"]}`,
			now:      day2,
			want:     false,
		},
		{
			name:     "rolling_list_prev_curr_month_start_allowed",
			recorded: `{"months":["2026-11-01","2026-12-01"]}`,
			recAt:    time.Date(2026, 12, 31, 18, 0, 0, 0, time.UTC),
			live:     `{"months":["2026-12-01","2027-01-01"]}`,
			now:      time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC),
			want:     false,
		},

		// --- Week-start rule restricted to Monday / Sunday only ---
		{
			name:     "non_weekstart_thursday_yesterday_to_today_refused",
			recorded: "visits:2026-12-24",
			recAt:    time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC), // Fri
			live:     "visits:2026-12-31",
			now:      time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC), // Thu
			want:     true,
		},
		{
			name:     "non_weekstart_thursday_today_to_yesterday_refused",
			recorded: "visits:2026-12-24",
			recAt:    time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC), // Thu
			live:     "visits:2026-12-31",
			now:      time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC), // Fri
			want:     true,
		},
		{
			name:     "week_start_sunday_wed_to_sun_allowed",
			recorded: `{"week_start":"2026-12-20"}`,
			recAt:    time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC), // Wed
			live:     `{"week_start":"2026-12-27"}`,
			now:      time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC), // Sun
			want:     false,
		},

		// --- Fractional-offset zone hour grid misalignment and local-zone hour-rounded epochs ---
		{
			name:     "ist_naive_hour_grid_wrong_hour_refused",
			recorded: "2026-12-26 10:00:00",
			recAt:    time.Date(2026, 12, 26, 10, 40, 0, 0, ist),
			live:     "2026-12-27 09:00:00",
			now:      time.Date(2026, 12, 27, 10, 15, 0, 0, ist),
			want:     true,
		},
		{
			name:     "ist_local_date_hour_wrong_hour_refused",
			recorded: "2026-12-26T10",
			recAt:    time.Date(2026, 12, 26, 10, 40, 0, 0, ist),
			live:     "2026-12-27T09",
			now:      time.Date(2026, 12, 27, 10, 15, 0, 0, ist),
			want:     true,
		},
		{
			name:     "ist_naive_hour_grid_same_hour_allowed",
			recorded: "2026-12-26 10:00:00",
			recAt:    time.Date(2026, 12, 26, 10, 40, 0, 0, ist),
			live:     "2026-12-27 14:00:00",
			now:      time.Date(2026, 12, 27, 14, 15, 0, 0, ist),
			want:     false,
		},
		{
			name:     "ist_utc_date_hour_bucket_allowed",
			recorded: "2026-12-25T04",
			recAt:    time.Date(2026, 12, 25, 10, 15, 0, 0, ist),
			live:     "2026-12-26T09",
			now:      time.Date(2026, 12, 26, 14, 42, 0, 0, ist),
			want:     false,
		},
		{
			name:     "ist_utc_naive_hour_grid_allowed",
			recorded: "2026-12-25 04:00:00",
			recAt:    time.Date(2026, 12, 25, 10, 15, 0, 0, ist),
			live:     "2026-12-26 09:00:00",
			now:      time.Date(2026, 12, 26, 14, 42, 0, 0, ist),
			want:     false,
		},
		{
			name:     "explicit_ist_offset_hour_grid_utc_clocks_allowed",
			recorded: `{"bucket":"2026-12-25T15:00:00+05:30"}`,
			recAt:    day1,
			live:     `{"bucket":"2026-12-26T20:00:00+05:30"}`,
			now:      day2,
			want:     false,
		},
		{
			name:     "explicit_ist_offset_hour_grid_wrong_hour_utc_clocks_refused",
			recorded: `{"bucket":"2026-12-25T15:00:00+05:30"}`,
			recAt:    day1,
			live:     `{"bucket":"2026-12-26T19:00:00+05:30"}`,
			now:      day2,
			want:     true,
		},
		{
			name:     "ist_hour_truncated_epoch_sec_allowed",
			recorded: fmt.Sprintf(`{"from":%d}`, time.Date(2026, 12, 25, 10, 0, 0, 0, ist).Unix()),
			recAt:    time.Date(2026, 12, 25, 10, 15, 30, 0, ist),
			live:     fmt.Sprintf(`{"from":%d}`, time.Date(2026, 12, 26, 14, 0, 0, 0, ist).Unix()),
			now:      time.Date(2026, 12, 26, 14, 42, 10, 0, ist),
			want:     false,
		},
		{
			name:     "ist_hour_truncated_epoch_ms_allowed",
			recorded: fmt.Sprintf(`{"from":%d}`, time.Date(2026, 12, 25, 10, 0, 0, 0, ist).UnixMilli()),
			recAt:    time.Date(2026, 12, 25, 10, 15, 30, 0, ist),
			live:     fmt.Sprintf(`{"from":%d}`, time.Date(2026, 12, 26, 14, 0, 0, 0, ist).UnixMilli()),
			now:      time.Date(2026, 12, 26, 14, 42, 10, 0, ist),
			want:     false,
		},
		{
			name:     "ist_hour_truncated_epoch_wrong_hour_refused",
			recorded: fmt.Sprintf(`{"from":%d}`, time.Date(2026, 12, 26, 10, 0, 0, 0, ist).Unix()),
			recAt:    time.Date(2026, 12, 26, 10, 40, 0, 0, ist),
			live:     fmt.Sprintf(`{"from":%d}`, time.Date(2026, 12, 27, 9, 0, 0, 0, ist).Unix()),
			now:      time.Date(2026, 12, 27, 10, 15, 0, 0, ist),
			want:     true,
		},

		// --- Fixed time-of-day on next-day replay ---
		{"fixed_tod_delivery_1800_next_day_allowed", `{"pickup_at":"2026-12-25T18:00:00Z"}`, day1, `{"pickup_at":"2026-12-26T18:00:00Z"}`, day2, false},
		{"fixed_tod_nightly_0200_next_day_allowed", `{"next_run_at":"2026-12-26T02:00:00Z"}`, day1, `{"next_run_at":"2026-12-27T02:00:00Z"}`, day2, false},
		{"fixed_tod_ist_start_of_day_utc_next_day_allowed", `{"from":"2026-12-24T18:30:00.000Z"}`, day1, `{"from":"2026-12-25T18:30:00.000Z"}`, day2, false},
		{"fixed_tod_batch_counter_dhm_next_day_allowed", "202612250042", day1, "202612260042", day2, false},
		{"fixed_tod_etl_run_dh_next_day_allowed", "20261225-01", day1, "20261226-01", day2, false},
		{
			name:     "fixed_tod_epoch_1800_next_day_allowed",
			recorded: fmt.Sprintf("%d", time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC).Unix()),
			recAt:    day1,
			live:     fmt.Sprintf("%d", time.Date(2026, 12, 26, 18, 0, 0, 0, time.UTC).Unix()),
			now:      day2,
			want:     false,
		},
		{"fixed_tod_same_day_wrong_day_refused", `{"pickup_at":"2026-12-25T18:00:00Z"}`, u1, `{"pickup_at":"2026-12-26T18:00:00Z"}`, u2, true},

		// --- One month ago with time, clamped month end, quarters, previous business day ---
		{
			name:     "one_month_ago_with_time_allowed",
			recorded: `{"from":"2026-11-26T10:15:30Z"}`,
			recAt:    time.Date(2026, 12, 26, 10, 15, 30, 0, time.UTC),
			live:     `{"from":"2026-12-05T14:42:10Z"}`,
			now:      time.Date(2027, 1, 5, 14, 42, 10, 0, time.UTC),
			want:     false,
		},
		{
			name:     "one_month_ago_epoch_allowed",
			recorded: fmt.Sprintf("%d", time.Date(2026, 11, 26, 10, 15, 30, 0, time.UTC).Unix()),
			recAt:    time.Date(2026, 12, 26, 10, 15, 30, 0, time.UTC),
			live:     fmt.Sprintf("%d", time.Date(2026, 12, 5, 14, 42, 10, 0, time.UTC).Unix()),
			now:      time.Date(2027, 1, 5, 14, 42, 10, 0, time.UTC),
			want:     false,
		},
		{
			name:     "one_month_ago_clamped_dec31_allowed",
			recorded: "2026-11-29",
			recAt:    time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC),
			live:     "2026-11-30",
			now:      time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC),
			want:     false,
		},
		{
			name:     "quarter_start_dec_to_jan_allowed",
			recorded: `{"from":"2026-10-01"}`,
			recAt:    time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
			live:     `{"from":"2027-01-01"}`,
			now:      time.Date(2027, 1, 5, 10, 0, 0, 0, time.UTC),
			want:     false,
		},
		{
			name:     "quarter_end_dec_to_jan_allowed",
			recorded: `{"to":"2026-12-31"}`,
			recAt:    time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
			live:     `{"to":"2027-03-31"}`,
			now:      time.Date(2027, 1, 5, 10, 0, 0, 0, time.UTC),
			want:     false,
		},
		{
			name:     "quarter_start_wrong_quarter_refused",
			recorded: `{"from":"2026-07-01"}`,
			recAt:    time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
			live:     `{"from":"2027-01-01"}`,
			now:      time.Date(2027, 1, 5, 10, 0, 0, 0, time.UTC),
			want:     true,
		},
		{
			name:     "prev_business_day_mon_to_tue_allowed",
			recorded: `{"as_of":"2026-12-25"}`,
			recAt:    time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC), // Mon -> Fri
			live:     `{"as_of":"2026-12-28"}`,
			now:      time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC), // Tue -> Mon
			want:     false,
		},

		// --- Process start times older than 5m ---
		{
			name:     "process_startup_3d_to_10s_json_allowed",
			recorded: `{"metadata":{"startup":"2026-12-22T10:15:30Z"}}`,
			recAt:    day1,
			live:     `{"metadata":{"startup":"2026-12-26T14:42:00Z"}}`,
			now:      day2,
			want:     false,
		},
		{
			name:     "process_last_dirty_timestamp_3d_to_10s_query_allowed",
			recorded: fmt.Sprintf("/eureka/apps/SVC?lastDirtyTimestamp=%d", day1.Add(-72*time.Hour).UnixMilli()),
			recAt:    day1,
			live:     fmt.Sprintf("/eureka/apps/SVC?lastDirtyTimestamp=%d", day2.Add(-10*time.Second).UnixMilli()),
			now:      day2,
			want:     false,
		},
		{
			name:     "process_started_at_past_allowed",
			recorded: `{"started_at":"2026-12-22T10:15:30Z"}`,
			recAt:    day1,
			live:     `{"started_at":"2026-12-26T14:42:00Z"}`,
			now:      day2,
			want:     false,
		},
		{
			name:     "sql_started_at_same_day_wrong_day_refused",
			recorded: "SELECT * FROM shifts WHERE started_at = '2026-12-25 09:00:00'",
			recAt:    day2,
			live:     "SELECT * FROM shifts WHERE started_at = '2026-12-26 09:00:00'",
			now:      day2.Add(5 * time.Second),
			want:     true,
		},
		{
			name:     "sql_started_at_same_tod_within_30m_refused",
			recorded: "SELECT * FROM shifts WHERE started_at = '2026-12-25 09:00:00'",
			recAt:    time.Date(2026, 12, 26, 9, 10, 0, 0, time.UTC),
			live:     "SELECT * FROM shifts WHERE started_at = '2026-12-26 09:00:00'",
			now:      time.Date(2026, 12, 26, 9, 10, 5, 0, time.UTC),
			want:     true,
		},
		{
			name:     "json_started_at_old_live_time_refused",
			recorded: `{"started_at":"2026-12-25T09:00:00Z"}`,
			recAt:    day2,
			live:     `{"started_at":"2026-12-26T08:00:00Z"}`,
			now:      day2.Add(5 * time.Second),
			want:     true,
		},

		// --- Dates as JSON keys (single, rolling maps, multi-key) and numeric hour field restriction ---
		{
			name:     "json_date_key_mismatch_refused",
			recorded: `{"$inc":{"days.2026-12-25":1}}`,
			recAt:    day2,
			live:     `{"$inc":{"days.2026-12-26":1}}`,
			now:      day2.Add(5 * time.Second),
			want:     true,
		},
		{
			name:     "json_date_key_next_day_allowed",
			recorded: `{"$inc":{"days.2026-12-25":1}}`,
			recAt:    day1,
			live:     `{"$inc":{"days.2026-12-26":1}}`,
			now:      day2,
			want:     false,
		},
		{
			name:     "rolling_map_2_days_next_day_allowed",
			recorded: `{"counts":{"2026-12-24":5,"2026-12-25":12}}`,
			recAt:    day1,
			live:     `{"counts":{"2026-12-25":5,"2026-12-26":12}}`,
			now:      day2,
			want:     false,
		},
		{
			name:     "rolling_map_7_days_next_day_allowed",
			recorded: `{"usage":{"2026-12-19":12,"2026-12-20":8,"2026-12-21":15,"2026-12-22":7,"2026-12-23":11,"2026-12-24":6,"2026-12-25":9}}`,
			recAt:    day1,
			live:     `{"usage":{"2026-12-20":12,"2026-12-21":8,"2026-12-22":15,"2026-12-23":7,"2026-12-24":11,"2026-12-25":6,"2026-12-26":9}}`,
			now:      day2,
			want:     false,
		},
		{
			name:     "map_2_moved_date_keys_same_day_refused",
			recorded: `{"counts":{"2026-12-23":1,"2026-12-24":2}}`,
			recAt:    day2,
			live:     `{"counts":{"2026-12-25":1,"2026-12-26":2}}`,
			now:      day2.Add(5 * time.Second),
			want:     true,
		},
		{
			name:     "map_2_shifted_date_keys_same_day_refused",
			recorded: `{"counts":{"2026-12-24":5,"2026-12-25":12}}`,
			recAt:    day2,
			live:     `{"counts":{"2026-12-25":5,"2026-12-26":12}}`,
			now:      day2.Add(5 * time.Second),
			want:     true,
		},
		{
			name:     "json_uptime_hours_not_hour_of_day_allowed",
			recorded: `{"uptime_hours":3}`,
			recAt:    time.Date(2026, 12, 26, 2, 0, 0, 0, time.UTC),
			live:     `{"uptime_hours":0}`,
			now:      time.Date(2026, 12, 26, 2, 0, 5, 0, time.UTC),
			want:     false,
		},
		{
			name:     "json_requests_per_hour_not_hour_of_day_allowed",
			recorded: `{"requests_per_hour":3}`,
			recAt:    time.Date(2026, 12, 26, 2, 0, 0, 0, time.UTC),
			live:     `{"requests_per_hour":5}`,
			now:      time.Date(2026, 12, 26, 2, 0, 5, 0, time.UTC),
			want:     false,
		},
		{
			name:     "json_rate_per_hr_not_hour_of_day_allowed",
			recorded: `{"ratePerHr":3}`,
			recAt:    time.Date(2026, 12, 26, 2, 0, 0, 0, time.UTC),
			live:     `{"ratePerHr":5}`,
			now:      time.Date(2026, 12, 26, 2, 0, 5, 0, time.UTC),
			want:     false,
		},
		{
			name:     "json_height_h_not_hour_of_day_allowed",
			recorded: `{"h":10}`,
			recAt:    time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
			live:     `{"h":9}`,
			now:      time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC),
			want:     false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := OutsideToInsideClockMismatch(tc.recorded, tc.recAt, tc.live, tc.now)
			if got != tc.want {
				t.Fatalf("OutsideToInsideClockMismatch(%q, %q) = %v, want %v", tc.recorded, tc.live, got, tc.want)
			}
		})
	}

	// Verify yesterday -> today is refused across every replay day 1..14 when
	// recorded on a non-weekstart weekday (Thu 2026-12-17 recorded Fri Dec 18).
	recFri := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	for offset := 1; offset <= 14; offset++ {
		liveDay := recFri.AddDate(0, 0, offset)
		liveStr := liveDay.Format("2006-01-02")
		if !OutsideToInsideClockMismatch("2026-12-17", recFri, liveStr, liveDay) {
			t.Fatalf("expected yesterday->today refusal at +%dd (%s %s), got false", offset, liveDay.Weekday(), liveStr)
		}
	}
}

func TestOutsideToInsideClockMismatchWithOptions_InboundCalendarDay(t *testing.T) {
	day1 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	// KnownSet round-trip: AddInbound populates inboundDays without adding the
	// extracted day string into FromOutside (s.flags); AddAnswer/AddRequest do
	// not populate inboundDays; MergeOutsideFrom, Freeze, and Reset work.
	ks := NewKnownSet()
	if ks.HasInboundDays() || ks.HasInboundDay(2026, 12, 25) {
		t.Fatal("empty KnownSet must report no inbound days")
	}
	ks.AddAnswer("2026-12-25T10:00:00Z")
	ks.AddRequest("2026-12-25T10:00:00Z")
	if ks.HasInboundDays() {
		t.Fatal("AddAnswer/AddRequest must not populate inboundDays")
	}

	ks.AddInbound("2026-12-25T10:00:00Z")
	if !ks.HasInboundDays() || !ks.HasInboundDay(2026, 12, 25) || ks.HasInboundDay(2026, 12, 26) {
		t.Fatal("mutable KnownSet did not index 2026-12-25 from AddInbound")
	}
	if ks.FromOutside("2026-12-25") {
		t.Fatal("AddInbound(timestamp) must NOT insert extracted day into FromOutside")
	}

	// Direct addInbound with recordAnyValue=false must also index inboundDays
	// without adding the extracted day string to FromOutside.
	t.Run("direct_addInbound_populates_inbound_days", func(t *testing.T) {
		ksDirect := NewKnownSet()
		ksDirect.addInbound("2026-12-25T10:00:00Z", false, true)
		if !ksDirect.HasInboundDay(2026, 12, 25) || ksDirect.FromOutside("2026-12-25") {
			t.Fatal("direct addInbound must populate inboundDays without altering FromOutside")
		}
	})

	// MergeOutsideFrom mutable -> mutable, then Freeze.
	merged := NewKnownSet()
	merged.MergeOutsideFrom(ks)
	if !merged.HasInboundDays() || !merged.HasInboundDay(2026, 12, 25) || merged.HasInboundDay(2026, 12, 26) {
		t.Fatal("MergeOutsideFrom (mutable) lost inboundDays")
	}
	merged.Freeze()
	if !merged.HasInboundDays() || !merged.HasInboundDay(2026, 12, 25) || merged.HasInboundDay(2026, 12, 26) {
		t.Fatal("Freeze lost inboundDays")
	}
	if merged.FromOutside("2026-12-25") {
		t.Fatal("frozen KnownSet must NOT treat extracted day as FromOutside")
	}

	// MergeOutsideFrom frozen -> mutable, then Reset clears inboundDays.
	reused := NewKnownSet()
	reused.MergeOutsideFrom(merged)
	if !reused.HasInboundDay(2026, 12, 25) {
		t.Fatal("MergeOutsideFrom (frozen) lost inboundDays")
	}
	reused.Reset()
	if reused.HasInboundDays() || reused.HasInboundDay(2026, 12, 25) {
		t.Fatal("Reset did not clear inboundDays")
	}

	// Also test AddInboundTokensFromText across embedded URLs and JSON.
	ksText := NewKnownSet()
	ksText.AddInboundTokensFromText(`GET /orders?at=2026-12-25T10:00:00Z {"extra":"visits:2026-12-20"}`)
	ksText.Freeze()
	if !ksText.HasInboundDay(2026, 12, 25) || !ksText.HasInboundDay(2026, 12, 20) || ksText.HasInboundDay(2026, 12, 26) {
		t.Fatal("AddInboundTokensFromText failed to extract inbound calendar days")
	}
	if ksText.FromOutside("2026-12-25") {
		t.Fatal("AddInboundTokensFromText must not add extracted day 2026-12-25 to FromOutside")
	}

	optsNoAt := Options{RecordedAt: day1, Now: day2}
	optsAt := Options{
		RecordedAt:    day1,
		Now:           day2,
		IsKnownValue:  merged.FromOutside,
		HasInboundDay: merged.HasInboundDay,
	}

	// Verify MatchValue does not falsely trip isKnownPair on at.own0
	// (rec="2026-12-25", live="2026-12-26", inbound="2026-12-25T10:00:00Z").
	if _, ok := MatchValue("2026-12-25", "2026-12-26", optsAt); !ok {
		t.Fatal("expected MatchValue to allow next-day clock shift when inbound only carried full timestamp")
	}

	// Five core inbound-day bar cases across all five date spellings.
	type daySpelling struct {
		name string
		d24  string
		d25  string
		d26  string
	}
	spellings := []daySpelling{
		{"iso", "2026-12-24", "2026-12-25", "2026-12-26"},
		{"compact", "20261224", "20261225", "20261226"},
		{"dmy_slash", "24/12/2026", "25/12/2026", "26/12/2026"},
		{"ymd_slash", "2026/12/24", "2026/12/25", "2026/12/26"},
		{"ymd_dot", "2026.12.24", "2026.12.25", "2026.12.26"},
	}

	for _, sp := range spellings {
		t.Run("spelling_"+sp.name, func(t *testing.T) {
			// noat.own0 / noat.own1 (no inbound time): answered (false)
			if OutsideToInsideClockMismatchWithOptions(sp.d25, day1, sp.d26, day2, optsNoAt) {
				t.Fatalf("noat.own0(%s) = true, want false", sp.name)
			}
			if OutsideToInsideClockMismatchWithOptions(sp.d24, day1, sp.d25, day2, optsNoAt) {
				t.Fatalf("noat.own1(%s) = true, want false", sp.name)
			}

			// at.own0 (inbound 2026-12-25T10:00:00Z; live=2026-12-26 vs rec=2026-12-25): answered (false)
			if OutsideToInsideClockMismatchWithOptions(sp.d25, day1, sp.d26, day2, optsAt) {
				t.Fatalf("at.own0(%s) = true, want false", sp.name)
			}

			// oneother / at.own1 (inbound 2026-12-25T10:00:00Z; live=2026-12-25 vs rec=2026-12-24): refused (true)
			if !OutsideToInsideClockMismatchWithOptions(sp.d24, day1, sp.d25, day2, optsAt) {
				t.Fatalf("at.own1/oneother(%s) = false, want true", sp.name)
			}

			// oneboth: live=2026-12-25 vs rec=2026-12-25 equal -> allowed (false)
			if OutsideToInsideClockMismatchWithOptions(sp.d25, day1, sp.d25, day2, optsAt) {
				t.Fatalf("oneboth_equal(%s) = true, want false", sp.name)
			}

			// HasInboundLiveDate matches live=d25 and does not match live=d26 or optsNoAt.
			if !HasInboundLiveDate(sp.d25, optsAt) {
				t.Fatalf("HasInboundLiveDate(%q, optsAt) = false, want true", sp.d25)
			}
			if HasInboundLiveDate(sp.d26, optsAt) {
				t.Fatalf("HasInboundLiveDate(%q, optsAt) = true, want false", sp.d26)
			}
			if HasInboundLiveDate(sp.d25, optsNoAt) {
				t.Fatalf("HasInboundLiveDate(%q, optsNoAt) = true, want false", sp.d25)
			}
		})
	}

	// Embedded keys, paths, JSON, datetimes, and epochs under optsAt.
	embeddedCases := []struct {
		name string
		rec  string
		live string
		want bool
	}{
		{"key_at_own1_refused", "visits:2026-12-24", "visits:2026-12-25", true},
		{"key_at_own0_allowed", "visits:2026-12-25", "visits:2026-12-26", false},
		{"path_at_own1_refused", "/reports/2026-12-24", "/reports/2026-12-25", true},
		{"path_at_own0_allowed", "/reports/2026-12-25", "/reports/2026-12-26", false},
		{"json_str_at_own1_refused", `{"day":"2026-12-24"}`, `{"day":"2026-12-25"}`, true},
		{"json_str_at_own0_allowed", `{"day":"2026-12-25"}`, `{"day":"2026-12-26"}`, false},
		{"json_num_at_own1_refused", `{"d":20261224}`, `{"d":20261225}`, true},
		{"json_num_at_own0_allowed", `{"d":20261225}`, `{"d":20261226}`, false},
		{"rfc3339_at_own1_refused", "2026-12-24T10:00:00Z", "2026-12-25T10:00:00Z", true},
		{"rfc3339_at_own0_allowed", "2026-12-25T10:00:00Z", "2026-12-26T10:00:00Z", false},
		{"epoch_at_own1_refused", fmt.Sprintf("%d", time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC).Unix()), fmt.Sprintf("%d", time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC).Unix()), true},
		{"epoch_at_own0_allowed", fmt.Sprintf("%d", time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC).Unix()), fmt.Sprintf("%d", time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC).Unix()), false},
	}
	for _, tc := range embeddedCases {
		t.Run(tc.name, func(t *testing.T) {
			got := OutsideToInsideClockMismatchWithOptions(tc.rec, day1, tc.live, day2, optsAt)
			if got != tc.want {
				t.Fatalf("OutsideToInsideClockMismatchWithOptions(%q, %q) = %v, want %v", tc.rec, tc.live, got, tc.want)
			}
		})
	}

	// OutsideToInsideClockMismatchAnyWithOptions positional slices.
	if !OutsideToInsideClockMismatchAnyWithOptions(
		[]string{"k", "2026-12-24"}, day1,
		[]string{"k", "2026-12-25"}, day2,
		optsAt,
	) {
		t.Fatal("expected positional slice with inbound live day to be refused")
	}
	if OutsideToInsideClockMismatchAnyWithOptions(
		[]string{"k", "2026-12-25"}, day1,
		[]string{"k", "2026-12-26"}, day2,
		optsAt,
	) {
		t.Fatal("expected positional slice with non-inbound next-day live date to be allowed")
	}

	// HasInboundLiveDate on embedded key/path/JSON and epoch.
	for _, live := range []string{
		"visits:2026-12-25",
		"/reports/2026-12-25",
		`{"day":"25/12/2026"}`,
		`{"d":20261225}`,
		fmt.Sprintf("%d", time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC).Unix()),
	} {
		if !HasInboundLiveDate(live, optsAt) {
			t.Fatalf("HasInboundLiveDate(%q, optsAt) = false, want true", live)
		}
	}
	if HasInboundLiveDate("visits:2026-12-26", optsAt) {
		t.Fatal("HasInboundLiveDate(visits:2026-12-26, optsAt) = true, want false")
	}

	// Timed values ("now" heartbeats, epochs, hour/minute buckets, and process
	// start times) must NOT be falsely refused when the open test's inbound
	// request carries today's date (2026-12-26), while day bounds and literal
	// inbound timestamps on a different day stay refused.
	ksToday := NewKnownSet()
	ksToday.AddInbound("2026-12-26")
	ksToday.Freeze()

	sameDayRec := time.Date(2026, 12, 26, 10, 15, 30, 0, time.UTC)
	sameDayNow := time.Date(2026, 12, 26, 10, 40, 10, 0, time.UTC)
	sameDayLater := time.Date(2026, 12, 26, 14, 42, 10, 0, time.UTC)
	nextDayRec := time.Date(2026, 12, 25, 10, 15, 30, 0, time.UTC)
	nextDayNow := time.Date(2026, 12, 26, 14, 42, 10, 0, time.UTC)

	optsToday := Options{
		IsKnownValue:  ksToday.FromOutside,
		HasInboundDay: ksToday.HasInboundDay,
	}

	timedInboundCases := []struct {
		name  string
		rec   string
		recAt time.Time
		live  string
		now   time.Time
		want  bool
	}{
		{
			name:  "same_day_rfc3339_heartbeat_with_inbound_today_allowed",
			rec:   `{"event":"beat","at":"2026-12-26T10:15:30Z"}`,
			recAt: sameDayRec,
			live:  `{"event":"beat","at":"2026-12-26T10:40:10Z"}`,
			now:   sameDayNow,
			want:  false,
		},
		{
			name:  "same_day_json_epoch_with_inbound_today_allowed",
			rec:   fmt.Sprintf(`{"ts":%d}`, sameDayRec.Unix()),
			recAt: sameDayRec,
			live:  fmt.Sprintf(`{"ts":%d}`, sameDayNow.Unix()),
			now:   sameDayNow,
			want:  false,
		},
		{
			name:  "same_day_epoch_token_with_inbound_today_allowed",
			rec:   fmt.Sprintf("%d", sameDayRec.Unix()),
			recAt: sameDayRec,
			live:  fmt.Sprintf("%d", sameDayNow.Unix()),
			now:   sameDayNow,
			want:  false,
		},
		{
			name:  "same_day_date_hour_bucket_with_inbound_today_allowed",
			rec:   "2026-12-26T10",
			recAt: sameDayRec,
			live:  "2026-12-26T14",
			now:   sameDayLater,
			want:  false,
		},
		{
			name:  "same_day_date_hour_minute_with_inbound_today_allowed",
			rec:   "2026-12-26T10:15",
			recAt: sameDayRec,
			live:  "2026-12-26T10:40",
			now:   sameDayNow,
			want:  false,
		},
		{
			name:  "next_day_rfc3339_now_with_inbound_today_allowed",
			rec:   `{"stop":"2026-12-25T10:15:30Z"}`,
			recAt: nextDayRec,
			live:  `{"stop":"2026-12-26T14:42:10Z"}`,
			now:   nextDayNow,
			want:  false,
		},
		{
			name:  "next_day_json_epoch_now_with_inbound_today_allowed",
			rec:   fmt.Sprintf(`{"ts":%d}`, nextDayRec.Unix()),
			recAt: nextDayRec,
			live:  fmt.Sprintf(`{"ts":%d}`, nextDayNow.Unix()),
			now:   nextDayNow,
			want:  false,
		},
		{
			name:  "next_day_date_hour_now_with_inbound_today_allowed",
			rec:   "2026-12-25T10",
			recAt: nextDayRec,
			live:  "2026-12-26T14",
			now:   nextDayNow,
			want:  false,
		},
		{
			name:  "process_startup_with_inbound_today_allowed",
			rec:   `{"metadata":{"startup":"2026-12-22T10:15:30Z"}}`,
			recAt: nextDayRec,
			live:  `{"metadata":{"startup":"2026-12-26T14:42:00Z"}}`,
			now:   nextDayNow,
			want:  false,
		},
		{
			name:  "process_last_dirty_timestamp_with_inbound_today_allowed",
			rec:   fmt.Sprintf("/eureka/apps/SVC?lastDirtyTimestamp=%d", nextDayRec.Add(-72*time.Hour).UnixMilli()),
			recAt: nextDayRec,
			live:  fmt.Sprintf("/eureka/apps/SVC?lastDirtyTimestamp=%d", nextDayNow.Add(-10*time.Second).UnixMilli()),
			now:   nextDayNow,
			want:  false,
		},
		{
			name:  "process_started_at_with_inbound_today_allowed",
			rec:   `{"started_at":"2026-12-22T10:15:30Z"}`,
			recAt: nextDayRec,
			live:  `{"started_at":"2026-12-26T14:42:00Z"}`,
			now:   nextDayNow,
			want:  false,
		},
		{
			name:  "same_day_rfc3339_1h_mismatch_with_inbound_today_refused",
			rec:   `{"at":"2026-12-26T09:15:30Z"}`,
			recAt: sameDayRec,
			live:  `{"at":"2026-12-26T10:40:10Z"}`,
			now:   sameDayNow,
			want:  true,
		},
		{
			name:  "next_day_rfc3339_midnight_bound_with_inbound_today_refused",
			rec:   `{"from":"2026-12-25T00:00:00Z"}`,
			recAt: nextDayRec,
			live:  `{"from":"2026-12-26T00:00:00Z"}`,
			now:   nextDayNow,
			want:  true,
		},
	}

	for _, tc := range timedInboundCases {
		t.Run(tc.name, func(t *testing.T) {
			got := OutsideToInsideClockMismatchWithOptions(tc.rec, tc.recAt, tc.live, tc.now, optsToday)
			if got != tc.want {
				t.Fatalf("OutsideToInsideClockMismatchWithOptions(%q, %q) = %v, want %v", tc.rec, tc.live, got, tc.want)
			}
		})
	}
}

func TestOutsideToInsideClockMismatch_InboundDayExtractionSpellings(t *testing.T) {
	t.Run("offset_rfc3339_plus_0530_emits_both_local_and_utc_days", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInbound("2026-12-26T01:30:00+05:30")
		ks.Freeze()
		if !ks.HasInboundDay(2026, 12, 26) {
			t.Fatal("expected local wall day 2026-12-26 to be indexed")
		}
		if !ks.HasInboundDay(2026, 12, 25) {
			t.Fatal("expected UTC day 2026-12-25 to be indexed from +05:30 instant")
		}
		if ks.HasInboundDay(2026, 12, 24) {
			t.Fatal("unexpected day 2026-12-24 indexed")
		}
	})

	t.Run("offset_sql_datetime_plus_0530_emits_both_days", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInbound("2026-12-26 01:30:00+05:30")
		ks.Freeze()
		if !ks.HasInboundDay(2026, 12, 26) || !ks.HasInboundDay(2026, 12, 25) {
			t.Fatal("expected both local 2026-12-26 and UTC 2026-12-25 to be indexed")
		}
	})

	t.Run("offset_negative_cross_midnight_emits_both_days", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInbound("2026-12-25T20:30:00-05:00")
		ks.Freeze()
		if !ks.HasInboundDay(2026, 12, 25) || !ks.HasInboundDay(2026, 12, 26) {
			t.Fatal("expected both local 2026-12-25 and UTC 2026-12-26 to be indexed")
		}
	})

	t.Run("offset_negative_same_utc_day_and_z_utc", func(t *testing.T) {
		for _, raw := range []string{"2026-12-25T20:00:00Z", "2026-12-25T15:00:00-05:00"} {
			ks := NewKnownSet()
			ks.AddInbound(raw)
			ks.Freeze()
			if !ks.HasInboundDay(2026, 12, 25) || ks.HasInboundDay(2026, 12, 26) {
				t.Fatalf("expected only 2026-12-25 from %q", raw)
			}
		}
	})

	t.Run("epoch_10digit_seconds_emits_utc_day", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInbound("1798228800")
		ks.Freeze()
		if !ks.HasInboundDay(2026, 12, 25) {
			t.Fatal("expected 2026-12-25 from 10-digit Unix epoch 1798228800")
		}
		if ks.HasInboundDay(2026, 12, 26) {
			t.Fatal("unexpected 2026-12-26 from 1798228800")
		}
	})

	t.Run("epoch_13digit_millis_emits_utc_day", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInbound("1798228800000")
		ks.Freeze()
		if !ks.HasInboundDay(2026, 12, 25) {
			t.Fatal("expected 2026-12-25 from 13-digit Unix epoch 1798228800000")
		}
	})

	t.Run("tokens_from_text_url_offset_plus_0530", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInboundTokensFromText("GET /orders?at=2026-12-26T01:30:00+05:30 HTTP/1.1")
		ks.Freeze()
		if !ks.HasInboundDay(2026, 12, 26) || !ks.HasInboundDay(2026, 12, 25) {
			t.Fatal("expected both 2026-12-26 and 2026-12-25 from full URL text with +05:30")
		}
	})

	t.Run("tokens_from_text_urlencoded_offset_plus_0530", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInboundTokensFromText("/orders?at=2026-12-26T01%3A30%3A00%2B05%3A30")
		ks.Freeze()
		if !ks.HasInboundDay(2026, 12, 26) || !ks.HasInboundDay(2026, 12, 25) {
			t.Fatal("expected both 2026-12-26 and 2026-12-25 from percent-encoded +05:30 URL")
		}
	})

	t.Run("tokens_from_text_json_and_url_epochs", func(t *testing.T) {
		for _, payload := range []string{
			`{"at":1798228800}`,
			`{"at":"1798228800000"}`,
			`/events?at=1798228800`,
			`/at/1798228800`,
			`/at/1798228800000`,
		} {
			ks := NewKnownSet()
			ks.AddInboundTokensFromText(payload)
			ks.Freeze()
			if !ks.HasInboundDay(2026, 12, 25) {
				t.Fatalf("expected 2026-12-25 from %q", payload)
			}
		}
	})

	t.Run("negative_18digit_order_id_not_sliced_as_epoch", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInboundTokensFromText(`{"order_id":"100017982288009999","ref":179822880012345678}`)
		ks.Freeze()
		if ks.HasInboundDay(2026, 12, 25) {
			t.Fatal("18-digit order ID containing 1798228800 must NOT emit 2026-12-25")
		}
	})

	t.Run("compact_date_hour_not_misclassified_as_epoch", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInbound("2026122510")
		ks.Freeze()
		if !ks.HasInboundDay(2026, 12, 25) {
			t.Fatal("expected 2026-12-25 from compact date-hour 2026122510")
		}
		if ks.HasInboundDay(2034, 3, 16) {
			t.Fatal("compact date-hour 2026122510 must NOT be parsed as epoch seconds")
		}
	})
}

func TestOutsideToInsideClockMismatch_RollingWindowsWithInboundDay(t *testing.T) {
	day1 := time.Date(2026, 12, 25, 10, 15, 30, 0, time.UTC)
	day2 := time.Date(2026, 12, 26, 14, 42, 10, 0, time.UTC)

	ks25 := NewKnownSet()
	ks25.AddInbound("2026-12-25T10:00:00Z")
	ks25.Freeze()
	opts25 := Options{
		RecordedAt:    day1,
		Now:           day2,
		IsKnownValue:  ks25.FromOutside,
		HasInboundDay: ks25.HasInboundDay,
	}

	tests := []struct {
		name  string
		rec   string
		recAt time.Time
		live  string
		now   time.Time
		opts  Options
		want  bool
	}{
		{
			name:  "rfc3339_now_minus_24h_with_inbound_day_allowed",
			rec:   "2026-12-24T10:15:30Z",
			recAt: day1,
			live:  "2026-12-25T14:42:10Z",
			now:   day2,
			opts:  opts25,
			want:  false,
		},
		{
			name:  "epoch_sec_now_minus_24h_with_inbound_day_allowed",
			rec:   fmt.Sprintf("%d", day1.Add(-24*time.Hour).Unix()),
			recAt: day1,
			live:  fmt.Sprintf("%d", day2.Add(-24*time.Hour).Unix()),
			now:   day2,
			opts:  opts25,
			want:  false,
		},
		{
			name:  "epoch_ms_now_minus_24h_with_inbound_day_allowed",
			rec:   fmt.Sprintf("%d", day1.Add(-24*time.Hour).UnixMilli()),
			recAt: day1,
			live:  fmt.Sprintf("%d", day2.Add(-24*time.Hour).UnixMilli()),
			now:   day2,
			opts:  opts25,
			want:  false,
		},
		{
			name:  "epoch_sec_now_minus_1h_across_midnight_with_inbound_day_allowed",
			rec:   fmt.Sprintf("%d", time.Date(2026, 12, 24, 23, 30, 0, 0, time.UTC).Unix()),
			recAt: time.Date(2026, 12, 25, 0, 30, 0, 0, time.UTC),
			live:  fmt.Sprintf("%d", time.Date(2026, 12, 25, 23, 30, 5, 0, time.UTC).Unix()),
			now:   time.Date(2026, 12, 26, 0, 30, 5, 0, time.UTC),
			opts:  opts25,
			want:  false,
		},
		{
			name:  "epoch_ms_now_plus_1h_across_midnight_with_inbound_day_allowed",
			rec:   fmt.Sprintf("%d", time.Date(2026, 12, 24, 0, 30, 0, 0, time.UTC).UnixMilli()),
			recAt: time.Date(2026, 12, 23, 23, 30, 0, 0, time.UTC),
			live:  fmt.Sprintf("%d", time.Date(2026, 12, 25, 0, 30, 5, 0, time.UTC).UnixMilli()),
			now:   time.Date(2026, 12, 24, 23, 30, 5, 0, time.UTC),
			opts:  opts25,
			want:  false,
		},
		{
			name:  "date_hour_24h_ago_with_inbound_day_allowed",
			rec:   "2026-12-24T10",
			recAt: day1,
			live:  "2026-12-25T14",
			now:   day2,
			opts:  opts25,
			want:  false,
		},
		{
			name:  "rolling_list_7_days_with_inbound_day_allowed",
			rec:   `{"dates":["2026-12-19","2026-12-20","2026-12-21","2026-12-22","2026-12-23","2026-12-24","2026-12-25"]}`,
			recAt: day1,
			live:  `{"dates":["2026-12-20","2026-12-21","2026-12-22","2026-12-23","2026-12-24","2026-12-25","2026-12-26"]}`,
			now:   day2,
			opts:  opts25,
			want:  false,
		},
		{
			name:  "rolling_map_7_days_with_inbound_day_allowed",
			rec:   `{"usage":{"2026-12-19":1,"2026-12-20":2,"2026-12-21":3,"2026-12-22":4,"2026-12-23":5,"2026-12-24":6,"2026-12-25":7}}`,
			recAt: day1,
			live:  `{"usage":{"2026-12-20":1,"2026-12-21":2,"2026-12-22":3,"2026-12-23":4,"2026-12-24":5,"2026-12-25":6,"2026-12-26":7}}`,
			now:   day2,
			opts:  opts25,
			want:  false,
		},
		{
			name:  "day_first_dmy_map_keys_month_turn_allowed",
			rec:   `{"counts":{"30/11/2026":1,"01/12/2026":2}}`,
			recAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
			live:  `{"counts":{"01/12/2026":1,"02/12/2026":2}}`,
			now:   time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC),
			opts:  Options{},
			want:  false,
		},
		// Refusal controls:
		{
			name:  "rfc3339_literal_inbound_still_refused",
			rec:   "2026-12-24T10:00:00Z",
			recAt: time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC),
			live:  "2026-12-25T10:00:00Z",
			now:   time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
			opts:  opts25,
			want:  true,
		},
		{
			name:  "rfc3339_eod_inbound_still_refused",
			rec:   "2026-12-24T23:59:59Z",
			recAt: day1,
			live:  "2026-12-25T23:59:59Z",
			now:   day2,
			opts:  opts25,
			want:  true,
		},
		{
			name:  "rfc3339_wrong_distance_inbound_still_refused",
			rec:   "2026-12-24T08:15:30Z",
			recAt: day1,
			live:  "2026-12-25T14:42:10Z",
			now:   day2,
			opts:  opts25,
			want:  true,
		},
		{
			name:  "single_plain_date_array_inbound_still_refused",
			rec:   `{"dates":["2026-12-24"]}`,
			recAt: day1,
			live:  `{"dates":["2026-12-25"]}`,
			now:   day2,
			opts:  opts25,
			want:  true,
		},
		{
			name:  "rolling_list_all_live_days_inbound_refused",
			rec:   `{"dates":["2026-12-24","2026-12-24"]}`,
			recAt: day1,
			live:  `{"dates":["2026-12-25","2026-12-25"]}`,
			now:   day2,
			opts:  opts25,
			want:  true,
		},
		{
			name:  "rolling_list_wrong_shift_with_inbound_refused",
			rec:   `{"dates":["2026-12-18","2026-12-19"]}`,
			recAt: day1,
			live:  `{"dates":["2026-12-25","2026-12-26"]}`,
			now:   day2,
			opts:  opts25,
			want:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := OutsideToInsideClockMismatchWithOptions(tc.rec, tc.recAt, tc.live, tc.now, tc.opts)
			if got != tc.want {
				t.Fatalf("OutsideToInsideClockMismatchWithOptions(%q, %q) = %v, want %v", tc.rec, tc.live, got, tc.want)
			}
		})
	}

	// Parity check: full RFC3339 UTC timestamp whose local day in now.Location()
	// (Asia/Kolkata) matches an inbound day must be refused when offset differs.
	t.Run("rfc3339_utc_live_checked_in_now_local_zone_inbound_day_refused", func(t *testing.T) {
		ist := time.FixedZone("IST", 5*3600+30*60)
		ks26 := NewKnownSet()
		ks26.AddInbound("2026-12-26")
		ks26.Freeze()
		opts26 := Options{
			IsKnownValue:  ks26.FromOutside,
			HasInboundDay: ks26.HasInboundDay,
		}
		recAtIST := time.Date(2026, 12, 25, 10, 15, 0, 0, ist)
		nowIST := time.Date(2026, 12, 26, 14, 42, 0, 0, ist)
		// 2026-12-25T19:00:00Z is 2026-12-26 00:30:00+05:30 (inbound day in IST)
		// with a different clock offset from recAt/now (same TOD 19:00Z).
		if !OutsideToInsideClockMismatchWithOptions("2026-12-24T19:00:00Z", recAtIST, "2026-12-25T19:00:00Z", nowIST, opts26) {
			t.Fatal("expected UTC RFC3339 whose now.Location() day is inbound to be refused")
		}
	})

	// Rolling map where ALL live date keys are inbound days stays refused.
	t.Run("rolling_map_all_live_keys_inbound_refused", func(t *testing.T) {
		ksBoth := NewKnownSet()
		ksBoth.AddInbound("2026-12-25")
		ksBoth.AddInbound("2026-12-26")
		ksBoth.Freeze()
		optsBoth := Options{
			IsKnownValue:  ksBoth.FromOutside,
			HasInboundDay: ksBoth.HasInboundDay,
		}
		if !OutsideToInsideClockMismatchWithOptions(
			`{"counts":{"2026-12-24":1,"2026-12-25":2}}`, day1,
			`{"counts":{"2026-12-25":1,"2026-12-26":2}}`, day2,
			optsBoth,
		) {
			t.Fatal("expected map where all live keys are inbound days to be refused")
		}
	})
}

func TestOutsideToInsideClockMismatch_ProcessStartDurationsWeekEndAndCron(t *testing.T) {
	day1 := time.Date(2026, 12, 25, 10, 15, 30, 0, time.UTC)
	day2 := time.Date(2026, 12, 26, 14, 42, 10, 0, time.UTC)
	const uuidA = "0b7d3c52-1f7e-4a34-9d55-3f2f7a1c9e10"
	const uuidB = "d41f6a80-77c1-4c0e-8f0a-52b9f1e6c733"

	tests := []struct {
		name  string
		rec   string
		recAt time.Time
		live  string
		now   time.Time
		want  bool
	}{
		// --- Tiered process start times ---
		{
			name:  "unambiguous_startup_45m_uptime_allowed",
			rec:   `{"metadata":{"startup":"2026-12-22T10:15:30Z"}}`,
			recAt: day1,
			live:  `{"metadata":{"startup":"2026-12-26T13:57:10Z"}}`,
			now:   day2,
			want:  false,
		},
		{
			name:  "unambiguous_last_dirty_timestamp_45m_uptime_allowed",
			rec:   fmt.Sprintf("/eureka/apps/SVC?lastDirtyTimestamp=%d", day1.Add(-72*time.Hour).UnixMilli()),
			recAt: day1,
			live:  fmt.Sprintf("/eureka/apps/SVC?lastDirtyTimestamp=%d", day2.Add(-45*time.Minute).UnixMilli()),
			now:   day2,
			want:  false,
		},
		{
			name:  "unambiguous_boot_time_2h_uptime_allowed",
			rec:   `{"boot_time":"2026-12-22T10:15:30Z"}`,
			recAt: day1,
			live:  `{"boot_time":"2026-12-26T12:42:10Z"}`,
			now:   day2,
			want:  false,
		},
		{
			name:  "unambiguous_boot_timestamp_2h_uptime_allowed",
			rec:   fmt.Sprintf(`{"boot_timestamp":%d}`, day1.Add(-72*time.Hour).Unix()),
			recAt: day1,
			live:  fmt.Sprintf(`{"boot_timestamp":%d}`, day2.Add(-2*time.Hour).Unix()),
			now:   day2,
			want:  false,
		},
		{
			name:  "unambiguous_up_since_2h_uptime_allowed",
			rec:   `{"up_since":"2026-12-22T10:15:30Z"}`,
			recAt: day1,
			live:  `{"up_since":"2026-12-26T12:42:10Z"}`,
			now:   day2,
			want:  false,
		},
		{
			name:  "prometheus_process_start_time_seconds_single_diff_allowed",
			rec:   fmt.Sprintf("process_start_time_seconds %d", day1.Add(-72*time.Hour).Unix()),
			recAt: day1,
			live:  fmt.Sprintf("process_start_time_seconds %d", day2.Add(-45*time.Minute).Unix()),
			now:   day2,
			want:  false,
		},
		{
			name:  "prometheus_process_start_time_seconds_multi_token_allowed",
			rec:   fmt.Sprintf("process_start_time_seconds %d\nhttp_requests_total 5", day1.Add(-72*time.Hour).Unix()),
			recAt: day1,
			live:  fmt.Sprintf("process_start_time_seconds %d\nhttp_requests_total 9", day2.Add(-45*time.Minute).Unix()),
			now:   day2,
			want:  false,
		},
		{
			name:  "query_last_dirty_timestamp_multi_token_allowed",
			rec:   fmt.Sprintf("/eureka/apps/SVC?req_id=%s&lastDirtyTimestamp=%d", uuidA, day1.Add(-72*time.Hour).UnixMilli()),
			recAt: day1,
			live:  fmt.Sprintf("/eureka/apps/SVC?req_id=%s&lastDirtyTimestamp=%d", uuidB, day2.Add(-45*time.Minute).UnixMilli()),
			now:   day2,
			want:  false,
		},
		{
			name:  "ambiguous_start_time_10s_ago_allowed",
			rec:   `{"start_time":"2026-12-22T10:15:30Z"}`,
			recAt: day1,
			live:  `{"start_time":"2026-12-26T14:42:00Z"}`,
			now:   day2,
			want:  false,
		},
		{
			name:  "ambiguous_start_time_45m_ago_refused",
			rec:   `{"start_time":"2026-12-22T10:15:30Z"}`,
			recAt: day1,
			live:  `{"start_time":"2026-12-26T13:57:10Z"}`,
			now:   day2,
			want:  true,
		},
		{
			name:  "ambiguous_started_at_sql_same_tod_refused",
			rec:   "SELECT * FROM shifts WHERE started_at = '2026-12-25 09:00:00'",
			recAt: time.Date(2026, 12, 26, 9, 10, 0, 0, time.UTC),
			live:  "SELECT * FROM shifts WHERE started_at = '2026-12-26 09:00:00'",
			now:   time.Date(2026, 12, 26, 9, 10, 5, 0, time.UTC),
			want:  true,
		},

		// --- Measured durations HH:MM:SS and MM:SS ---
		{
			name:  "duration_field_hhmmss_at_midnight_allowed",
			rec:   `{"duration":"00:00:03"}`,
			recAt: time.Date(2026, 12, 26, 0, 0, 10, 0, time.UTC),
			live:  `{"duration":"00:00:45"}`,
			now:   time.Date(2026, 12, 26, 0, 0, 15, 0, time.UTC),
			want:  false,
		},
		{
			name:  "elapsed_field_hhmmss_at_midnight_allowed",
			rec:   `{"elapsed":"00:00:03"}`,
			recAt: time.Date(2026, 12, 26, 0, 0, 10, 0, time.UTC),
			live:  `{"elapsed":"00:00:45"}`,
			now:   time.Date(2026, 12, 26, 0, 0, 15, 0, time.UTC),
			want:  false,
		},
		{
			name:  "processing_time_field_mmss_near_clock_allowed",
			rec:   `{"processing_time":"02:15"}`,
			recAt: time.Date(2026, 12, 26, 2, 15, 10, 0, time.UTC),
			live:  `{"processing_time":"02:48"}`,
			now:   time.Date(2026, 12, 26, 2, 15, 20, 0, time.UTC),
			want:  false,
		},
		{
			name:  "positional_hhmmss_duration_far_from_clock_allowed",
			rec:   "00:00:03",
			recAt: time.Date(2026, 12, 26, 22, 0, 0, 0, time.UTC),
			live:  "00:00:45",
			now:   time.Date(2026, 12, 26, 22, 5, 0, 0, time.UTC),
			want:  false,
		},
		{
			name:  "positional_mmss_0015_0048_far_from_clock_allowed",
			rec:   "00:15",
			recAt: time.Date(2026, 12, 26, 22, 0, 0, 0, time.UTC),
			live:  "00:48",
			now:   time.Date(2026, 12, 26, 22, 5, 0, 0, time.UTC),
			want:  false,
		},
		{
			name:  "positional_mmss_0215_0248_far_from_clock_allowed",
			rec:   "02:15",
			recAt: time.Date(2026, 12, 26, 22, 0, 0, 0, time.UTC),
			live:  "02:48",
			now:   time.Date(2026, 12, 26, 22, 5, 0, 0, time.UTC),
			want:  false,
		},
		{
			name:  "clock_hhmmss_near_now_still_refused",
			rec:   "21:00:00",
			recAt: time.Date(2026, 12, 26, 22, 0, 0, 0, time.UTC),
			live:  "22:05:00",
			now:   time.Date(2026, 12, 26, 22, 5, 0, 0, time.UTC),
			want:  true,
		},

		// --- Week ending on Saturday or Friday ---
		{
			name:  "week_end_saturday_plain_date_allowed",
			rec:   `{"from":"2026-12-20","to":"2026-12-26"}`,
			recAt: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC), // Wed
			live:  `{"from":"2026-12-27","to":"2027-01-02"}`,
			now:   time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC), // Mon
			want:  false,
		},
		{
			name:  "week_end_saturday_eod_rfc3339_allowed",
			rec:   `{"from":"2026-12-20T00:00:00.000Z","to":"2026-12-26T23:59:59.999Z"}`,
			recAt: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC), // Wed
			live:  `{"from":"2026-12-27T00:00:00.000Z","to":"2027-01-02T23:59:59.999Z"}`,
			now:   time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC), // Mon
			want:  false,
		},
		{
			name:  "week_end_friday_workweek_plain_date_allowed",
			rec:   `{"from":"2026-12-21","to":"2026-12-25"}`,
			recAt: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC), // Wed
			live:  `{"from":"2026-12-28","to":"2027-01-01"}`,
			now:   time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC), // Mon
			want:  false,
		},
		{
			name:  "week_end_friday_eod_rfc3339_allowed",
			rec:   `{"from":"2026-12-21T00:00:00.000Z","to":"2026-12-25T23:59:59.999Z"}`,
			recAt: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC), // Wed
			live:  `{"from":"2026-12-28T00:00:00.000Z","to":"2027-01-01T23:59:59.999Z"}`,
			now:   time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC), // Mon
			want:  false,
		},
		{
			name:  "yesterday_saturday_before_clock_asked_as_today_refused",
			rec:   "2026-12-26",
			recAt: time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC), // Sun asking yesterday Sat
			live:  "2027-01-02",
			now:   time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC), // Sat asking today Sat
			want:  true,
		},
		{
			name:  "yesterday_friday_before_clock_asked_as_today_refused",
			rec:   "2026-12-25",
			recAt: time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC), // Sat asking yesterday Fri
			live:  "2027-01-01",
			now:   time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC), // Fri asking today Fri
			want:  true,
		},

		// --- Multi-hour cron / candle grid steps ---
		{
			name:  "cron_6h_next_run_rfc3339_allowed",
			rec:   `{"next_run_at":"2026-12-25T12:00:00Z"}`,
			recAt: day1,
			live:  `{"next_run_at":"2026-12-26T18:00:00Z"}`,
			now:   day2,
			want:  false,
		},
		{
			name:  "cron_4h_candle_epoch_allowed",
			rec:   fmt.Sprintf(`{"bucket":%d}`, time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC).Unix()),
			recAt: time.Date(2026, 12, 25, 11, 15, 30, 0, time.UTC),
			live:  fmt.Sprintf(`{"bucket":%d}`, time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC).Unix()),
			now:   day2,
			want:  false,
		},
		{
			name:  "cron_12h_next_run_allowed",
			rec:   `{"next_run_at":"2026-12-25T12:00:00Z"}`,
			recAt: day1,
			live:  `{"next_run_at":"2026-12-27T00:00:00Z"}`,
			now:   day2,
			want:  false,
		},
		{
			name:  "cron_6h_wrong_bucket_midnight_refused",
			rec:   `{"next_run_at":"2026-12-25T12:00:00Z"}`,
			recAt: day1,
			live:  `{"next_run_at":"2026-12-26T00:00:00Z"}`,
			now:   day2,
			want:  true,
		},
		{
			name:  "cron_6h_wrong_bucket_same_day_refused",
			rec:   `{"next_run_at":"2026-12-25T12:00:00Z"}`,
			recAt: time.Date(2026, 12, 26, 14, 40, 0, 0, time.UTC),
			live:  `{"next_run_at":"2026-12-26T12:00:00Z"}`,
			now:   day2,
			want:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := OutsideToInsideClockMismatch(tc.rec, tc.recAt, tc.live, tc.now)
			if got != tc.want {
				t.Fatalf("OutsideToInsideClockMismatch(%q, %q) = %v, want %v", tc.rec, tc.live, got, tc.want)
			}
		})
	}
}

func TestOutsideToInsideClockMismatch_MultiZoneMatrix(t *testing.T) {
	ist, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatalf("load Asia/Kolkata: %v", err)
	}
	la, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatalf("load America/Los_Angeles: %v", err)
	}

	zones := []struct {
		name string
		loc  *time.Location
	}{
		{"UTC", time.UTC},
		{"Asia_Kolkata", ist},
		{"America_Los_Angeles", la},
	}

	inboundSpellings := []struct {
		name string
		text string
	}{
		{"z_utc", "/orders?at=2026-12-25T20:00:00Z"},
		{"ist_plus_0530", "/orders?at=2026-12-26T01:30:00+05:30"},
		{"est_minus_0500", "/orders?at=2026-12-25T15:00:00-05:00"},
		{"epoch_sec", `{"at":1798228800}`},
		{"epoch_ms", `{"at":1798228800000}`},
	}

	for _, z := range zones {
		t.Run(z.name, func(t *testing.T) {
			recAt := time.Date(2026, 12, 25, 10, 15, 30, 0, z.loc)
			now := time.Date(2026, 12, 26, 14, 42, 10, 0, z.loc)
			optsNoInbound := Options{RecordedAt: recAt, Now: now}

			for _, sp := range inboundSpellings {
				t.Run("inbound_"+sp.name, func(t *testing.T) {
					ks := NewKnownSet()
					ks.AddInboundTokensFromText(sp.text)
					ks.Freeze()
					optsIn := Options{
						RecordedAt:    recAt,
						Now:           now,
						IsKnownValue:  ks.FromOutside,
						HasInboundDay: ks.HasInboundDay,
					}

					// Plain live date 2026-12-25 must be refused with inbound day,
					// allowed without inbound day.
					if !OutsideToInsideClockMismatchWithOptions("2026-12-24", recAt, "2026-12-25", now, optsIn) {
						t.Fatalf("zone=%s spelling=%s: expected inbound day 2026-12-25 to be refused", z.name, sp.name)
					}
					if OutsideToInsideClockMismatchWithOptions("2026-12-24", recAt, "2026-12-25", now, optsNoInbound) {
						t.Fatalf("zone=%s spelling=%s: expected 2026-12-25 without inbound day to be allowed", z.name, sp.name)
					}

					// Rolling now-24h RFC3339 & epoch must be allowed both with and without inbound day.
					rec24 := recAt.Add(-24 * time.Hour).UTC().Format(time.RFC3339)
					live24 := now.Add(-24 * time.Hour).UTC().Format(time.RFC3339)
					if OutsideToInsideClockMismatchWithOptions(rec24, recAt, live24, now, optsIn) {
						t.Fatalf("zone=%s spelling=%s: expected rolling now-24h RFC3339 to be allowed", z.name, sp.name)
					}
					rec24Ep := fmt.Sprintf("%d", recAt.Add(-24*time.Hour).Unix())
					live24Ep := fmt.Sprintf("%d", now.Add(-24*time.Hour).Unix())
					if OutsideToInsideClockMismatchWithOptions(rec24Ep, recAt, live24Ep, now, optsIn) {
						t.Fatalf("zone=%s spelling=%s: expected rolling now-24h epoch to be allowed", z.name, sp.name)
					}

					// Rolling 7-day list and map must be allowed even when inbound day overlaps.
					if OutsideToInsideClockMismatchWithOptions(
						`{"dates":["2026-12-19","2026-12-20","2026-12-21","2026-12-22","2026-12-23","2026-12-24","2026-12-25"]}`, recAt,
						`{"dates":["2026-12-20","2026-12-21","2026-12-22","2026-12-23","2026-12-24","2026-12-25","2026-12-26"]}`, now,
						optsIn,
					) {
						t.Fatalf("zone=%s spelling=%s: expected rolling 7-day list to be allowed", z.name, sp.name)
					}
					if OutsideToInsideClockMismatchWithOptions(
						`{"usage":{"2026-12-19":1,"2026-12-20":2,"2026-12-21":3,"2026-12-22":4,"2026-12-23":5,"2026-12-24":6,"2026-12-25":7}}`, recAt,
						`{"usage":{"2026-12-20":1,"2026-12-21":2,"2026-12-22":3,"2026-12-23":4,"2026-12-24":5,"2026-12-25":6,"2026-12-26":7}}`, now,
						optsIn,
					) {
						t.Fatalf("zone=%s spelling=%s: expected rolling 7-day map to be allowed", z.name, sp.name)
					}

					// Unambiguous process startup at 45m uptime allowed with and without inbound day.
					recStart := fmt.Sprintf(`{"metadata":{"startup":"%s"}}`, recAt.Add(-72*time.Hour).UTC().Format(time.RFC3339))
					liveStart := fmt.Sprintf(`{"metadata":{"startup":"%s"}}`, now.Add(-45*time.Minute).UTC().Format(time.RFC3339))
					if OutsideToInsideClockMismatchWithOptions(recStart, recAt, liveStart, now, optsIn) {
						t.Fatalf("zone=%s spelling=%s: expected startup at 45m uptime to be allowed with inbound", z.name, sp.name)
					}
					if OutsideToInsideClockMismatchWithOptions(recStart, recAt, liveStart, now, optsNoInbound) {
						t.Fatalf("zone=%s spelling=%s: expected startup at 45m uptime to be allowed without inbound", z.name, sp.name)
					}

					// Measured duration HH:MM:SS allowed with and without inbound day.
					if OutsideToInsideClockMismatchWithOptions(`{"duration":"00:00:03"}`, recAt, `{"duration":"00:00:45"}`, now, optsIn) {
						t.Fatalf("zone=%s spelling=%s: expected duration HH:MM:SS to be allowed", z.name, sp.name)
					}
				})
			}

			// Week end (Sat & Fri), 6h cron next run, and DMY map keys at month turn.
			wed := time.Date(2026, 12, 23, 10, 0, 0, 0, z.loc)
			mon := time.Date(2026, 12, 28, 10, 0, 0, 0, z.loc)
			if OutsideToInsideClockMismatch(`{"to":"2026-12-26"}`, wed, `{"to":"2027-01-02"}`, mon) {
				t.Fatalf("zone=%s: expected Saturday week end to be allowed", z.name)
			}
			if OutsideToInsideClockMismatch(`{"to":"2026-12-25"}`, wed, `{"to":"2027-01-01"}`, mon) {
				t.Fatalf("zone=%s: expected Friday workweek end to be allowed", z.name)
			}
			dec1 := time.Date(2026, 12, 1, 10, 0, 0, 0, z.loc)
			dec2 := time.Date(2026, 12, 2, 10, 0, 0, 0, z.loc)
			if OutsideToInsideClockMismatch(`{"counts":{"30/11/2026":1,"01/12/2026":2}}`, dec1, `{"counts":{"01/12/2026":1,"02/12/2026":2}}`, dec2) {
				t.Fatalf("zone=%s: expected DMY map keys across month turn to be allowed", z.name)
			}
			recCron := time.Date(2026, 12, 25, 10, 15, 0, 0, z.loc)
			nowCron := time.Date(2026, 12, 26, 14, 42, 0, 0, z.loc)
			recRun := time.Date(2026, 12, 25, 12, 0, 0, 0, z.loc).Format(time.RFC3339)
			liveRun := time.Date(2026, 12, 26, 18, 0, 0, 0, z.loc).Format(time.RFC3339)
			if OutsideToInsideClockMismatch(recRun, recCron, liveRun, nowCron) {
				t.Fatalf("zone=%s: expected 6h cron next run to be allowed", z.name)
			}
		})
	}
}

func TestOutsideToInsideClockMismatch_ExtraDateForms(t *testing.T) {
	ist, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatalf("load Asia/Kolkata: %v", err)
	}
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load America/New_York: %v", err)
	}

	day1 := time.Date(2026, 12, 25, 10, 15, 0, 0, time.UTC)
	day1Later := time.Date(2026, 12, 25, 10, 18, 0, 0, time.UTC)
	day1Shift4h := time.Date(2026, 12, 25, 14, 15, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 26, 14, 42, 0, 0, time.UTC)
	dec31 := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	jan1 := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	dec10 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	dec11 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	feb1 := time.Date(2027, 2, 1, 10, 0, 0, 0, time.UTC)
	feb2 := time.Date(2027, 2, 2, 10, 0, 0, 0, time.UTC)

	t.Run("partitioned_slash_and_query_days", func(t *testing.T) {
		cases := []struct {
			name  string
			rec   string
			recAt time.Time
			live  string
			now   time.Time
			want  bool
		}{
			// Refused: yesterday vs today on same-day replay, and today vs yesterday.
			{
				name:  "long_slash_same_day_yesterday_vs_today_refused",
				rec:   "year=2026/month=12/day=24",
				recAt: day1,
				live:  "year=2026/month=12/day=25",
				now:   day1Later,
				want:  true,
			},
			{
				name:  "long_slash_today_vs_yesterday_refused",
				rec:   "year=2026/month=12/day=25",
				recAt: day1,
				live:  "year=2026/month=12/day=24",
				now:   day1Later,
				want:  true,
			},
			{
				name:  "long_query_same_day_yesterday_vs_today_refused",
				rec:   "year=2026&month=12&day=24",
				recAt: day1,
				live:  "year=2026&month=12&day=25",
				now:   day1Later,
				want:  true,
			},
			{
				name:  "short_slash_unpadded_same_day_refused",
				rec:   "y=2026/m=1/d=5",
				recAt: time.Date(2026, 1, 6, 10, 0, 0, 0, time.UTC),
				live:  "y=2026/m=1/d=6",
				now:   time.Date(2026, 1, 6, 10, 5, 0, 0, time.UTC),
				want:  true,
			},
			{
				name:  "short_query_same_day_refused",
				rec:   "y=2026&m=12&d=24",
				recAt: day1,
				live:  "y=2026&m=12&d=25",
				now:   day1Later,
				want:  true,
			},
			{
				name:  "url_path_embedded_long_slash_refused",
				rec:   "/s3/year=2026/month=12/day=24/file.parquet",
				recAt: day1,
				live:  "/s3/year=2026/month=12/day=25/file.parquet",
				now:   day1Later,
				want:  true,
			},
			{
				name:  "url_path_multi_diff_uuid_long_slash_refused",
				rec:   "/tenants/11111111-1111-4111-8111-111111111111/year=2026/month=12/day=24/items",
				recAt: day1,
				live:  "/tenants/22222222-2222-4222-8222-222222222222/year=2026/month=12/day=25/items",
				now:   day1Later,
				want:  true,
			},
			{
				name:  "query_multi_diff_long_amp_refused",
				rec:   "/events?req=11111111-1111-4111-8111-111111111111&year=2026&month=12&day=24&tenant=acme",
				recAt: day1,
				live:  "/events?req=22222222-2222-4222-8222-222222222222&year=2026&month=12&day=25&tenant=acme",
				now:   day1Later,
				want:  true,
			},
			{
				name:  "query_short_amp_with_picture_height_refused",
				rec:   "/img?req=11111111-1111-4111-8111-111111111111&y=2026&m=12&d=24&h=1080",
				recAt: day1,
				live:  "/img?req=22222222-2222-4222-8222-222222222222&y=2026&m=12&d=25&h=1080",
				now:   day1Later,
				want:  true,
			},
			{
				name:  "json_field_long_slash_refused",
				rec:   `{"part":"year=2026/month=12/day=24","tenant":"acme"}`,
				recAt: day1,
				live:  `{"part":"year=2026/month=12/day=25","tenant":"acme"}`,
				now:   day1Later,
				want:  true,
			},
			{
				name:  "sql_literal_long_slash_refused",
				rec:   "SELECT * FROM events WHERE req_id = '11111111-1111-4111-8111-111111111111' AND part = 'year=2026/month=12/day=24'",
				recAt: day1,
				live:  "SELECT * FROM events WHERE req_id = '22222222-2222-4222-8222-222222222222' AND part = 'year=2026/month=12/day=25'",
				now:   day1Later,
				want:  true,
			},
			{
				name:  "redis_colon_slash_key_multi_diff_refused",
				rec:   "s3:req-11111111:year=2026/month=12/day=24/items",
				recAt: day1,
				live:  "s3:req-22222222:year=2026/month=12/day=25/items",
				now:   day1Later,
				want:  true,
			},
			{
				name:  "percent_encoded_partition_refused",
				rec:   "/archive?part=year%3D2026%2Fmonth%3D12%2Fday%3D24",
				recAt: day1,
				live:  "/archive?part=year%3D2026%2Fmonth%3D12%2Fday%3D25",
				now:   day1Later,
				want:  true,
			},
			// Allowed: +1d shift, cross-zone UTC/IST/NY, month/year rollover.
			{
				name:  "long_slash_next_day_shift_allowed",
				rec:   "/s3/year=2026/month=12/day=25/file.parquet",
				recAt: day1,
				live:  "/s3/year=2026/month=12/day=26/file.parquet",
				now:   day2,
				want:  false,
			},
			{
				name:  "short_query_year_rollover_unpadded_allowed",
				rec:   "/events?tenant=a&y=2026&m=12&d=31",
				recAt: dec31,
				live:  "/events?tenant=a&y=2027&m=1&d=1",
				now:   jan1,
				want:  false,
			},
			{
				name:  "long_slash_cross_zone_utc_to_ist_allowed",
				rec:   "year=2026/month=12/day=25",
				recAt: time.Date(2026, 12, 25, 22, 0, 0, 0, time.UTC),
				live:  "year=2026/month=12/day=26",
				now:   time.Date(2026, 12, 26, 3, 30, 0, 0, ist),
				want:  false,
			},
			{
				name:  "short_slash_cross_zone_ny_to_utc_allowed",
				rec:   "y=2026/m=12/d=25",
				recAt: time.Date(2026, 12, 25, 20, 0, 0, 0, ny),
				live:  "y=2026/m=12/d=26",
				now:   time.Date(2026, 12, 26, 1, 0, 0, 0, time.UTC),
				want:  false,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := OutsideToInsideClockMismatch(tc.rec, tc.recAt, tc.live, tc.now); got != tc.want {
					t.Fatalf("OutsideToInsideClockMismatch(%q, %q) = %v, want %v", tc.rec, tc.live, got, tc.want)
				}
			})
		}
	})

	t.Run("partitioned_hours_and_multi_token", func(t *testing.T) {
		cases := []struct {
			name  string
			rec   string
			recAt time.Time
			live  string
			now   time.Time
			want  bool
		}{
			{
				name:  "long_slash_hour_wrong_day_same_day_replay_refused",
				rec:   "year=2026/month=12/day=24/hour=10",
				recAt: day1,
				live:  "year=2026/month=12/day=25/hour=10",
				now:   day1Later,
				want:  true,
			},
			{
				name:  "long_slash_hour_wrong_hour_same_day_replay_refused",
				rec:   "year=2026/month=12/day=25/hour=09",
				recAt: day1,
				live:  "year=2026/month=12/day=25/hour=10",
				now:   day1Later,
				want:  true,
			},
			{
				name:  "url_path_multi_diff_long_slash_hour_wrong_day_refused",
				rec:   "/logs/11111111-1111-4111-8111-111111111111/year=2026/month=12/day=24/hour=10/part.gz",
				recAt: day1,
				live:  "/logs/22222222-2222-4222-8222-222222222222/year=2026/month=12/day=25/hour=10/part.gz",
				now:   day1Later,
				want:  true,
			},
			{
				name:  "query_multi_diff_short_amp_hour_wrong_hour_refused",
				rec:   "/logs?req=11111111-1111-4111-8111-111111111111&y=2026&m=12&d=25&h=9&tenant=acme",
				recAt: day1,
				live:  "/logs?req=22222222-2222-4222-8222-222222222222&y=2026&m=12&d=25&h=10&tenant=acme",
				now:   day1Later,
				want:  true,
			},
			{
				name:  "long_slash_hour_same_clock_shift_4h_allowed",
				rec:   "/events/year=2026/month=12/day=25/hour=10",
				recAt: day1,
				live:  "/events/year=2026/month=12/day=25/hour=14",
				now:   day1Shift4h,
				want:  false,
			},
			{
				name:  "short_query_hour_next_day_shift_allowed",
				rec:   "/logs?tenant=a&y=2026&m=12&d=25&h=10",
				recAt: day1,
				live:  "/logs?tenant=a&y=2026&m=12&d=26&h=14",
				now:   day2,
				want:  false,
			},
			{
				name:  "short_query_hour_year_rollover_allowed",
				rec:   "/logs?y=2026&m=12&d=31&h=10",
				recAt: dec31,
				live:  "/logs?y=2027&m=1&d=1&h=10",
				now:   jan1,
				want:  false,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := OutsideToInsideClockMismatch(tc.rec, tc.recAt, tc.live, tc.now); got != tc.want {
					t.Fatalf("OutsideToInsideClockMismatch(%q, %q) = %v, want %v", tc.rec, tc.live, got, tc.want)
				}
			})
		}
	})

	t.Run("english_month_day_year_and_containers", func(t *testing.T) {
		cases := []struct {
			name  string
			rec   string
			recAt time.Time
			live  string
			now   time.Time
			want  bool
		}{
			{
				name:  "full_month_standalone_same_day_refused",
				rec:   "December 24, 2026",
				recAt: day1,
				live:  "December 25, 2026",
				now:   day1Later,
				want:  true,
			},
			{
				name:  "lowercase_abbrev_standalone_same_day_refused",
				rec:   "dec 24, 2026",
				recAt: day1,
				live:  "dec 25, 2026",
				now:   day1Later,
				want:  true,
			},
			{
				name:  "uppercase_full_standalone_same_day_refused",
				rec:   "DECEMBER 24, 2026",
				recAt: day1,
				live:  "DECEMBER 25, 2026",
				now:   day1Later,
				want:  true,
			},
			{
				name:  "json_field_full_month_refused",
				rec:   `{"label":"December 24, 2026"}`,
				recAt: day1,
				live:  `{"label":"December 25, 2026"}`,
				now:   day1Later,
				want:  true,
			},
			{
				name:  "sql_literal_abbrev_month_refused",
				rec:   "SELECT * FROM events WHERE label = 'Dec 24, 2026'",
				recAt: day1,
				live:  "SELECT * FROM events WHERE label = 'Dec 25, 2026'",
				now:   day1Later,
				want:  true,
			},
			{
				name:  "sql_literal_full_month_with_uuid_refused",
				rec:   "SELECT * FROM events WHERE req_id = '11111111-1111-4111-8111-111111111111' AND label = 'December 24, 2026'",
				recAt: day1,
				live:  "SELECT * FROM events WHERE req_id = '22222222-2222-4222-8222-222222222222' AND label = 'December 25, 2026'",
				now:   day1Later,
				want:  true,
			},
			{
				name:  "unquoted_sentence_multi_diff_refused",
				rec:   "req=11111111-1111-4111-8111-111111111111 Report for Dec 24, 2026",
				recAt: day1,
				live:  "req=22222222-2222-4222-8222-222222222222 Report for Dec 25, 2026",
				now:   day1Later,
				want:  true,
			},
			{
				name:  "url_encoded_query_multi_diff_refused",
				rec:   "/report?req=11111111-1111-4111-8111-111111111111&label=Dec%2024%2C%202026",
				recAt: day1,
				live:  "/report?req=22222222-2222-4222-8222-222222222222&label=Dec%2025%2C%202026",
				now:   day1Later,
				want:  true,
			},
			{
				name:  "form_plus_encoded_query_multi_diff_refused",
				rec:   "/report?req=11111111-1111-4111-8111-111111111111&label=December+24%2C+2026",
				recAt: day1,
				live:  "/report?req=22222222-2222-4222-8222-222222222222&label=December+25%2C+2026",
				now:   day1Later,
				want:  true,
			},
			{
				name:  "full_month_year_rollover_allowed",
				rec:   "Report for December 31, 2026",
				recAt: dec31,
				live:  "Report for January 1, 2027",
				now:   jan1,
				want:  false,
			},
			{
				name:  "abbrev_month_year_rollover_allowed",
				rec:   "SELECT * FROM events WHERE label = 'Dec 31, 2026'",
				recAt: dec31,
				live:  "SELECT * FROM events WHERE label = 'Jan 1, 2027'",
				now:   jan1,
				want:  false,
			},
			{
				name:  "full_month_cross_zone_utc_to_ist_allowed",
				rec:   "December 25, 2026",
				recAt: time.Date(2026, 12, 25, 22, 0, 0, 0, time.UTC),
				live:  "December 26, 2026",
				now:   time.Date(2026, 12, 26, 3, 30, 0, 0, ist),
				want:  false,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := OutsideToInsideClockMismatch(tc.rec, tc.recAt, tc.live, tc.now); got != tc.want {
					t.Fatalf("OutsideToInsideClockMismatch(%q, %q) = %v, want %v", tc.rec, tc.live, got, tc.want)
				}
			})
		}
	})

	t.Run("rolling_json_arrays_and_maps_with_inbound_overlap", func(t *testing.T) {
		ks25TS := NewKnownSet()
		ks25TS.AddInbound("2026-12-25T10:00:00Z")
		ks25TS.Freeze()
		opts25TS := Options{
			RecordedAt:    day1,
			Now:           day2,
			IsKnownValue:  ks25TS.FromOutside,
			HasInboundDay: ks25TS.HasInboundDay,
		}

		// Rolling array of full English months with non-literal inbound overlap must be allowed.
		if OutsideToInsideClockMismatchWithOptions(
			`{"dates":["December 24, 2026","December 25, 2026"]}`, day1,
			`{"dates":["December 25, 2026","December 26, 2026"]}`, day2,
			opts25TS,
		) {
			t.Fatal("expected rolling full-month JSON array with inbound overlap to be allowed")
		}

		// Rolling map of full English months with non-literal inbound overlap must be allowed.
		if OutsideToInsideClockMismatchWithOptions(
			`{"usage":{"December 24, 2026":1,"December 25, 2026":2}}`, day1,
			`{"usage":{"December 25, 2026":1,"December 26, 2026":2}}`, day2,
			opts25TS,
		) {
			t.Fatal("expected rolling full-month JSON map with inbound overlap to be allowed")
		}

		// Literal inbound date inside rolling array/map must stay refused.
		ks25Lit := NewKnownSet()
		ks25Lit.AddInbound("December 25, 2026")
		ks25Lit.Freeze()
		opts25Lit := Options{
			RecordedAt:    day1,
			Now:           day2,
			IsKnownValue:  ks25Lit.FromOutside,
			HasInboundDay: ks25Lit.HasInboundDay,
		}
		if !OutsideToInsideClockMismatchWithOptions(
			`{"dates":["December 24, 2026","December 25, 2026"]}`, day1,
			`{"dates":["December 25, 2026","December 26, 2026"]}`, day2,
			opts25Lit,
		) {
			t.Fatal("expected rolling JSON array containing literal inbound date to be refused")
		}
		if !OutsideToInsideClockMismatchWithOptions(
			`{"usage":{"December 24, 2026":1,"December 25, 2026":2}}`, day1,
			`{"usage":{"December 25, 2026":1,"December 26, 2026":2}}`, day2,
			opts25Lit,
		) {
			t.Fatal("expected rolling JSON map containing literal inbound date key to be refused")
		}

		// Chronological sorting of non-zero-padded partition map keys (day=9 before day=10).
		if OutsideToInsideClockMismatch(
			`{"counts":{"year=2026/month=12/day=9":1,"year=2026/month=12/day=10":2}}`, dec10,
			`{"counts":{"year=2026/month=12/day=10":1,"year=2026/month=12/day=11":2}}`, dec11,
		) {
			t.Fatal("expected rolling unpadded partition JSON map keys to sort chronologically and be allowed")
		}

		// Chronological sorting of English month map keys across Jan->Feb (Feb sorts before Jan lexicographically).
		if OutsideToInsideClockMismatch(
			`{"counts":{"Jan 31, 2027":1,"Feb 1, 2027":2}}`, feb1,
			`{"counts":{"Feb 1, 2027":1,"Feb 2, 2027":2}}`, feb2,
		) {
			t.Fatal("expected Jan/Feb English month JSON map keys to sort chronologically and be allowed")
		}
	})

	t.Run("inbound_calendar_day_extraction_and_veto", func(t *testing.T) {
		inboundSources := []struct {
			name string
			text string
			y    int
			m    int
			d    int
		}{
			{"long_slash_path", "GET /s3/year=2026/month=12/day=26/data HTTP/1.1", 2026, 12, 26},
			{"long_query", "GET /events?tenant=a&year=2026&month=12&day=26 HTTP/1.1", 2026, 12, 26},
			{"short_slash_hour", "GET /logs/y=2026/m=12/d=26/h=10 HTTP/1.1", 2026, 12, 26},
			{"short_query_unpadded", "GET /logs?y=2026&m=1&d=5&h=9 HTTP/1.1", 2026, 1, 5},
			{"abbrev_month_json", `{"label":"Dec 26, 2026"}`, 2026, 12, 26},
			{"full_month_sql", "SELECT * FROM events WHERE label = 'December 26, 2026'", 2026, 12, 26},
			{"single_digit_day_five_digits", "Dec 5, 2026", 2026, 12, 5},
			{"percent_encoded_named_month", "/report?label=Dec%2026%2C%202026", 2026, 12, 26},
			{"form_plus_encoded_named_month", "/report?label=Dec+26%2C+2026", 2026, 12, 26},
			{"percent_encoded_partition", "/archive?part=year%3D2026%2Fmonth%3D12%2Fday%3D26", 2026, 12, 26},
		}
		for _, src := range inboundSources {
			t.Run(src.name, func(t *testing.T) {
				ks := NewKnownSet()
				ks.AddInboundTokensFromText(src.text)
				if !ks.HasInboundDay(src.y, src.m, src.d) {
					t.Fatalf("mutable KnownSet missed inbound day %04d-%02d-%02d from %q", src.y, src.m, src.d, src.text)
				}
				ks.Freeze()
				if !ks.HasInboundDay(src.y, src.m, src.d) {
					t.Fatalf("frozen KnownSet missed inbound day %04d-%02d-%02d from %q", src.y, src.m, src.d, src.text)
				}
				opts := Options{HasInboundDay: ks.HasInboundDay}
				if !HasInboundLiveDate(src.text, opts) {
					t.Fatalf("HasInboundLiveDate(%q) = false, want true", src.text)
				}
			})
		}

		// Direct AddInboundFieldValue must also extract inbound calendar days.
		ksField := NewKnownSet()
		ksField.AddInboundFieldValue("partition", "year=2026/month=12/day=25")
		ksField.AddInboundFieldValue("label", "Dec 5, 2026")
		ksField.Freeze()
		if !ksField.HasInboundDay(2026, 12, 25) || !ksField.HasInboundDay(2026, 12, 5) {
			t.Fatal("AddInboundFieldValue failed to extract extra-date-form inbound days")
		}

		// Inbound day in extra date form refuses outside recording of another day
		// (even on next-day replay), while non-inbound next-day clock shift is allowed.
		ksIn := NewKnownSet()
		ksIn.AddInboundTokensFromText("/report?part=y=2026&m=12&d=25")
		ksIn.Freeze()
		optsIn := Options{
			RecordedAt:    day1,
			Now:           day2,
			IsKnownValue:  ksIn.FromOutside,
			HasInboundDay: ksIn.HasInboundDay,
		}
		optsNoIn := Options{RecordedAt: day1, Now: day2}

		vetoPairs := []struct {
			name string
			rec  string
			live string
		}{
			{"long_slash", "year=2026/month=12/day=24", "year=2026/month=12/day=25"},
			{"short_query", "/events?y=2026&m=12&d=24", "/events?y=2026&m=12&d=25"},
			{"full_month", "December 24, 2026", "December 25, 2026"},
			{"abbrev_month", "Dec 24, 2026", "Dec 25, 2026"},
			{"long_slash_hour", "year=2026/month=12/day=24/hour=10", "year=2026/month=12/day=25/hour=10"},
		}
		for _, vp := range vetoPairs {
			if !OutsideToInsideClockMismatchWithOptions(vp.rec, day1, vp.live, day2, optsIn) {
				t.Fatalf("%s: expected inbound day 2026-12-25 to refuse outside recording (%q vs %q)", vp.name, vp.rec, vp.live)
			}
			if OutsideToInsideClockMismatchWithOptions(vp.rec, day1, vp.live, day2, optsNoIn) {
				t.Fatalf("%s: expected non-inbound +1d shift to be allowed (%q vs %q)", vp.name, vp.rec, vp.live)
			}
		}

		// Own day=0 (2026-12-26 not in inbound set): next-day replay stays allowed.
		if OutsideToInsideClockMismatchWithOptions("year=2026/month=12/day=25", day1, "year=2026/month=12/day=26", day2, optsIn) {
			t.Fatal("expected non-inbound live day 2026-12-26 to be allowed")
		}
	})

	t.Run("static_non_day_fragments_and_dimensions", func(t *testing.T) {
		refusePairs := []struct {
			name string
			rec  string
			live string
		}{
			{"y_dim_standalone", "y=1080", "y=720"},
			{"y_dim_query_param", "/img?y=1080", "/img?y=720"},
			{"y_dim_json_string", `{"dim":"y=1080"}`, `{"dim":"y=720"}`},
			{"xy_dim_query_multi_diff", "/img?req=11111111-1111-4111-8111-111111111111&x=1920&y=1080", "/img?req=22222222-2222-4222-8222-222222222222&x=1280&y=720"},
			{"day_fragment_alone", "day=25", "day=26"},
			{"month_fragment_alone", "month=11", "month=12"},
			{"partial_year_month_same_day", "year=2026/month=11", "year=2026/month=12"},
		}
		for _, tc := range refusePairs {
			t.Run(tc.name, func(t *testing.T) {
				if !OutsideToInsideClockMismatchWithOptions(tc.rec, day1, tc.live, day1Later, Options{}) {
					t.Fatalf("%s: expected static non-day fragment pair (%q vs %q) to be refused", tc.name, tc.rec, tc.live)
				}
				ks := NewKnownSet()
				ks.AddInboundTokensFromText(tc.live)
				if ks.HasInboundDays() {
					t.Fatalf("%s: non-date fragment %q must not extract inbound calendar days", tc.name, tc.live)
				}
			})
		}

		// Identical y=1080 -> y=1080 stays allowed.
		for _, same := range []string{"y=1080", "/img?y=1080", `{"dim":"y=1080"}`} {
			if OutsideToInsideClockMismatchWithOptions(same, day1, same, day1Later, Options{}) {
				t.Fatalf("identical %q -> %q must be allowed", same, same)
			}
		}

		// Monthly Hive partition rollover on year boundary stays allowed.
		if OutsideToInsideClockMismatchWithOptions(
			"lake/raw/year=2026/month=12/part-0.parquet", dec31,
			"lake/raw/year=2027/month=01/part-0.parquet", jan1,
			Options{},
		) {
			t.Fatal("expected monthly Hive partition year-boundary rollover to be allowed")
		}
	})

	t.Run("non_date_negatives", func(t *testing.T) {
		negPairs := []struct {
			name string
			rec  string
			live string
		}{
			{"seq_counter", "seq=1", "seq=2"},
			{"attempt_counter", "attempt=1", "attempt=2"},
			{"ttl_value", "ttl=60", "ttl=120"},
			{"invalid_hour_24_vs_25_alone", "hour=24", "hour=25"},
			{"invalid_hour_24_vs_25_with_date", "year=2026/month=12/day=25/hour=24", "year=2026/month=12/day=25/hour=25"},
			{"invalid_short_hour_24_vs_25_path", "/s3/y=2026/m=12/d=25/h=24/file.parquet", "/s3/y=2026/m=12/d=25/h=25/file.parquet"},
			{"invalid_hour_24_vs_25_query", "/logs?y=2026&m=12&d=25&h=24", "/logs?y=2026&m=12&d=25&h=25"},
		}
		for _, tc := range negPairs {
			if OutsideToInsideClockMismatch(tc.rec, day1, tc.live, day1Later) {
				t.Fatalf("%s: non-date negative (%q vs %q) must not be falsely refused", tc.name, tc.rec, tc.live)
			}
			ks := NewKnownSet()
			ks.AddInboundTokensFromText(tc.live)
			if ks.HasInboundDays() {
				t.Fatalf("%s: non-date negative %q must not extract inbound calendar days", tc.name, tc.live)
			}
		}
	})

	t.Run("amp_query_strings_and_urls", func(t *testing.T) {
		dec5 := time.Date(2026, 12, 5, 10, 15, 0, 0, time.UTC)
		dec5Later := time.Date(2026, 12, 5, 14, 42, 0, 0, time.UTC)
		dec6 := time.Date(2026, 12, 6, 14, 42, 0, 0, time.UTC)

		cases := []struct {
			name  string
			rec   string
			recAt time.Time
			live  string
			now   time.Time
			want  bool
		}{
			{"qmark_long_2digit_wrong_day_refused", "?year=2026&month=12&day=25", day1, "?year=2026&month=12&day=24", day1Later, true},
			{"bare_long_2digit_wrong_day_refused", "year=2026&month=12&day=25", day1, "year=2026&month=12&day=24", day1Later, true},
			{"qmark_short_2digit_wrong_day_refused", "?y=2026&m=12&d=25", day1, "?y=2026&m=12&d=24", day1Later, true},
			{"bare_short_2digit_wrong_day_refused", "y=2026&m=12&d=25", day1, "y=2026&m=12&d=24", day1Later, true},
			{"qmark_long_1digit_wrong_day_refused", "?year=2026&month=12&day=5", dec5, "?year=2026&month=12&day=4", dec5Later, true},
			{"qmark_short_1digit_wrong_day_refused", "?y=2026&m=12&d=5", dec5, "?y=2026&m=12&d=4", dec5Later, true},
			{"qmark_long_2digit_next_day_allowed", "?year=2026&month=12&day=25", day1, "?year=2026&month=12&day=26", day2, false},
			{"bare_long_2digit_next_day_allowed", "year=2026&month=12&day=25", day1, "year=2026&month=12&day=26", day2, false},
			{"qmark_short_2digit_next_day_allowed", "?y=2026&m=12&d=25", day1, "?y=2026&m=12&d=26", day2, false},
			{"bare_short_2digit_next_day_allowed", "y=2026&m=12&d=25", day1, "y=2026&m=12&d=26", day2, false},
			{"qmark_long_1digit_next_day_allowed", "?year=2026&month=12&day=5", dec5, "?year=2026&month=12&day=6", dec6, false},
			{"qmark_short_1digit_next_day_allowed", "?y=2026&m=12&d=5", dec5, "?y=2026&m=12&d=6", dec6, false},
			{"url_long_2digit_wrong_day_refused", "/events?year=2026&month=12&day=25", day1, "/events?year=2026&month=12&day=24", day1Later, true},
			{"url_long_2digit_next_day_allowed", "/events?year=2026&month=12&day=25", day1, "/events?year=2026&month=12&day=26", day2, false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := OutsideToInsideClockMismatchWithOptions(tc.rec, tc.recAt, tc.live, tc.now, Options{}); got != tc.want {
					t.Fatalf("OutsideToInsideClockMismatchWithOptions(%q, %q) = %v, want %v", tc.rec, tc.live, got, tc.want)
				}
			})
		}
	})

	t.Run("same_clock_distance_extra_date_forms", func(t *testing.T) {
		day2SameTOD := time.Date(2026, 12, 26, 10, 15, 0, 0, time.UTC)
		optsDay := Options{RecordedAt: day1, Now: day2SameTOD}
		optsHour := Options{RecordedAt: day1, Now: day2}
		cases := []struct {
			name string
			rec  string
			live string
			opts Options
			want bool
		}{
			{"long_slash_next_day", "year=2026/month=12/day=25", "year=2026/month=12/day=26", optsDay, true},
			{"long_slash_equal_false", "year=2026/month=12/day=25", "year=2026/month=12/day=25", optsDay, false},
			{"long_slash_wrong_day_false", "year=2026/month=12/day=24", "year=2026/month=12/day=26", optsDay, false},
			{"long_amp_next_day", "year=2026&month=12&day=25", "year=2026&month=12&day=26", optsDay, true},
			{"long_amp_wrong_day_false", "year=2026&month=12&day=24", "year=2026&month=12&day=26", optsDay, false},
			{"short_slash_next_day", "y=2026/m=12/d=25", "y=2026/m=12/d=26", optsDay, true},
			{"short_slash_wrong_day_false", "y=2026/m=12/d=24", "y=2026/m=12/d=26", optsDay, false},
			{"short_amp_next_day", "y=2026&m=12&d=25", "y=2026&m=12&d=26", optsDay, true},
			{"short_amp_wrong_day_false", "y=2026&m=12&d=24", "y=2026&m=12&d=26", optsDay, false},
			{"named_abbrev_next_day", "Dec 25, 2026", "Dec 26, 2026", optsDay, true},
			{"named_abbrev_plus10_vs_plus11_false", "Jan 4, 2027", "Jan 6, 2027", optsDay, false},
			{"long_slash_hour_matching_clock", "year=2026/month=12/day=25/hour=10", "year=2026/month=12/day=26/hour=14", optsHour, true},
			{"long_slash_hour_wrong_clock_false", "year=2026/month=12/day=25/hour=10", "year=2026/month=12/day=26/hour=13", optsHour, false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := SameClockDistance(tc.rec, tc.live, tc.opts); got != tc.want {
					t.Fatalf("SameClockDistance(%q, %q) = %v, want %v", tc.rec, tc.live, got, tc.want)
				}
			})
		}
	})
}

func TestOutsideToInsideClockMismatch_InboundJWTAndCookieHeaders(t *testing.T) {
	day1 := time.Date(2026, 12, 25, 10, 15, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 26, 14, 42, 0, 0, time.UTC)

	makeJWT := func(payloadJSON string) string {
		hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
		pay := base64.RawURLEncoding.EncodeToString([]byte(payloadJSON))
		return hdr + "." + pay + ".sig1234567890"
	}

	t.Run("jwt_iat_on_yesterday_allows_plain_yesterday", func(t *testing.T) {
		jwt := makeJWT(`{"sub":"user-1","iat":1798189200,"nbf":1798189200}`)
		for _, tc := range []struct {
			name string
			feed func(*KnownSet)
		}{
			{"header_line", func(ks *KnownSet) { ks.AddInboundTokensFromText("Authorization: Bearer " + jwt) }},
			{"raw_bearer", func(ks *KnownSet) {
				ks.AddInboundFieldValue("Authorization", "Bearer "+jwt)
				ks.AddInboundTokensFromText("Bearer " + jwt)
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ks := NewKnownSet()
				tc.feed(ks)
				ks.Freeze()
				if ks.HasInboundDay(2026, 12, 25) {
					t.Fatalf("JWT iat/nbf must not populate inbound day 2026-12-25")
				}
				opts := Options{
					RecordedAt:    day1,
					Now:           day2,
					IsKnownValue:  ks.FromOutside,
					HasInboundDay: ks.HasInboundDay,
				}
				if OutsideToInsideClockMismatchWithOptions("2026-12-24", day1, "2026-12-25", day2, opts) {
					t.Fatal("expected plain 2026-12-25 to be allowed when only JWT iat/nbf had that day")
				}
			})
		}
	})

	t.Run("jwt_exp_on_today_allows_plain_today", func(t *testing.T) {
		jwt := makeJWT(`{"sub":"user-1","exp":1798275600,"auth_time":1798275600}`)
		for _, tc := range []struct {
			name string
			feed func(*KnownSet)
		}{
			{"header_line", func(ks *KnownSet) { ks.AddInboundTokensFromText("Authorization: Bearer " + jwt) }},
			{"raw_bearer", func(ks *KnownSet) {
				ks.AddInboundFieldValue("Authorization", "Bearer "+jwt)
				ks.AddInboundTokensFromText("Bearer " + jwt)
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ks := NewKnownSet()
				tc.feed(ks)
				ks.Freeze()
				if ks.HasInboundDay(2026, 12, 26) {
					t.Fatalf("JWT exp/auth_time must not populate inbound day 2026-12-26")
				}
				opts := Options{
					RecordedAt:    day1,
					Now:           day2,
					IsKnownValue:  ks.FromOutside,
					HasInboundDay: ks.HasInboundDay,
				}
				if OutsideToInsideClockMismatchWithOptions("2026-12-25", day1, "2026-12-26", day2, opts) {
					t.Fatal("expected plain 2026-12-26 to be allowed when only JWT exp/auth_time had that day")
				}
			})
		}
	})

	t.Run("cookie_ga_unix_epoch_allows_plain_yesterday", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			feed func(*KnownSet)
		}{
			{"header_line", func(ks *KnownSet) {
				ks.AddInboundTokensFromText("GET /orders HTTP/1.1\r\nCookie: _ga=GA1.1.123456.1798189200; _session_ts=1798189200\r\n\r\n")
			}},
			{"raw_cookie_value", func(ks *KnownSet) {
				ks.AddInboundFieldValue("Cookie", "_ga=GA1.1.123456.1798189200")
				ks.AddInboundTokensFromText("_ga=GA1.1.123456.1798189200")
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ks := NewKnownSet()
				tc.feed(ks)
				ks.Freeze()
				if ks.HasInboundDay(2026, 12, 25) {
					t.Fatalf("Cookie header Unix epoch must not populate inbound day 2026-12-25")
				}
				opts := Options{
					RecordedAt:    day1,
					Now:           day2,
					IsKnownValue:  ks.FromOutside,
					HasInboundDay: ks.HasInboundDay,
				}
				if OutsideToInsideClockMismatchWithOptions("2026-12-24", day1, "2026-12-25", day2, opts) {
					t.Fatal("expected plain 2026-12-25 to be allowed when only Cookie header had that epoch")
				}
			})
		}
	})

	t.Run("cookie_base64_session_json_iat_allows_plain_yesterday", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInboundTokensFromText("Cookie: session=eyJ1c2VyIjoiYSIsImlhdCI6MTc5ODE4OTIwMH0")
		ks.Freeze()
		if ks.HasInboundDay(2026, 12, 25) {
			t.Fatal("Cookie base64 session JSON iat must not populate inbound day 2026-12-25")
		}
		opts := Options{
			RecordedAt:    day1,
			Now:           day2,
			IsKnownValue:  ks.FromOutside,
			HasInboundDay: ks.HasInboundDay,
		}
		if OutsideToInsideClockMismatchWithOptions("2026-12-24", day1, "2026-12-25", day2, opts) {
			t.Fatal("expected plain 2026-12-25 to be allowed when only Cookie base64 session iat had that day")
		}
	})

	t.Run("add_inbound_header_suppresses_auth_cookie_epochs_and_preserves_indexing", func(t *testing.T) {
		noEpochCases := []struct {
			name    string
			hdrName string
			val     string
		}{
			{"cookie_cf_clearance", "Cookie", "cf_clearance=abc-1798189200-1.2.1.1"},
			{"cookie_wordpress", "Cookie", "wordpress_logged_in=alice%7C1798189200%7Ctok"},
			{"cookie_ga_session", "Cookie", "_ga=GA1.1.123456.1798189200; _session_ts=1798189200"},
			{"cookie_express_session", "Cookie", "session=eyJ1c2VyIjoiYSIsImlhdCI6MTc5ODE4OTIwMH0"},
			{"auth_signature", "Authorization", `Signature keyId="k1",created=1798189200,expires=1798275600`},
			{"auth_hawk", "Authorization", `Hawk id="1", ts="1798189200", nonce="abc12345"`},
			{"proxy_auth", "Proxy-Authorization", `Hawk id="1", ts="1798189200"`},
			{"set_cookie", "Set-Cookie", "session=eyJ1c2VyIjoiYSIsImlhdCI6MTc5ODE4OTIwMH0; Path=/"},
			{"x_auth_token", "X-Auth-Token", "tok-1798189200-secret"},
		}
		for _, tc := range noEpochCases {
			t.Run(tc.name, func(t *testing.T) {
				ks := NewKnownSet()
				ks.AddInboundHeader(tc.hdrName, tc.val)
				ks.Freeze()
				if ks.HasInboundDay(2026, 12, 25) || ks.HasInboundDay(2026, 12, 26) {
					t.Fatalf("AddInboundHeader(%q, %q) must not populate inbound day 2026-12-25 or 2026-12-26", tc.hdrName, tc.val)
				}
				if !ks.FromOutside(tc.val) {
					t.Fatalf("AddInboundHeader(%q, %q) lost FromOutside", tc.hdrName, tc.val)
				}
				if !ks.HasInboundFieldValue(tc.hdrName, tc.val) {
					t.Fatalf("AddInboundHeader(%q, %q) lost HasInboundFieldValue", tc.hdrName, tc.val)
				}
				if !ks.HasAnyInboundFieldValue(tc.val) {
					t.Fatalf("AddInboundHeader(%q, %q) lost HasAnyInboundFieldValue", tc.hdrName, tc.val)
				}
			})
		}

		// Non-auth headers never extract Unix-epoch inbound days, while plain
		// calendar dates and phrase words remain indexed.
		ksNonAuthEpoch := NewKnownSet()
		ksNonAuthEpoch.AddInboundHeader("X-Report-Window", "1798228800 cedar")
		ksNonAuthEpoch.Freeze()
		if ksNonAuthEpoch.HasInboundDay(2026, 12, 25) {
			t.Fatal("AddInboundHeader(X-Report-Window) must not extract Unix epoch inbound day 2026-12-25")
		}
		if !ksNonAuthEpoch.HasOutsideWordOrPhrase("cedar") {
			t.Fatal("AddInboundHeader(X-Report-Window) lost phrase word indexing")
		}
		ksNonAuthDate := NewKnownSet()
		ksNonAuthDate.AddInboundHeader("X-Report-Date", "2026-12-25 cedar")
		ksNonAuthDate.Freeze()
		if !ksNonAuthDate.HasInboundDay(2026, 12, 25) {
			t.Fatal("AddInboundHeader(X-Report-Date) must still extract plain ISO inbound day 2026-12-25")
		}
		if !ksNonAuthDate.HasOutsideWordOrPhrase("cedar") {
			t.Fatal("AddInboundHeader(X-Report-Date) lost phrase word indexing")
		}

		// Cookie header still preserves phrase word indexing alongside epoch suppression.
		ksCookiePhrase := NewKnownSet()
		ksCookiePhrase.AddInboundHeader("Cookie", "wordpress_logged_in=cedar%7C1798189200%7Ctok")
		ksCookiePhrase.Freeze()
		if ksCookiePhrase.HasInboundDay(2026, 12, 25) {
			t.Fatal("AddInboundHeader(Cookie) must suppress Unix epoch inbound day 2026-12-25")
		}
		if !ksCookiePhrase.HasOutsideWordOrPhrase("cedar") {
			t.Fatal("AddInboundHeader(Cookie) lost phrase word indexing")
		}
	})

	t.Run("body_query_path_unix_epoch_still_refused_as_inbound_day", func(t *testing.T) {
		jwt := makeJWT(`{"sub":"user-1","exp":1798275600}`)
		sources := []struct {
			name string
			text string
		}{
			{"json_body", `{"at":1798228800}`},
			{"query_param", "/orders?at=1798228800"},
			{"url_path", "/at/1798228800"},
			{"http_with_auth_cookie_and_json_body", "GET /orders HTTP/1.1\r\nAuthorization: Bearer " + jwt + "\r\nCookie: _ga=GA1.1.123456.1798275600\r\n\r\n{\"at\":1798228800}"},
		}
		for _, src := range sources {
			t.Run(src.name, func(t *testing.T) {
				ks := NewKnownSet()
				ks.AddInboundTokensFromText(src.text)
				ks.Freeze()
				if !ks.HasInboundDay(2026, 12, 25) {
					t.Fatalf("expected inbound day 2026-12-25 from %q", src.text)
				}
				if ks.HasInboundDay(2026, 12, 26) {
					t.Fatalf("auth/cookie headers alongside body must not leak 2026-12-26 from %q", src.text)
				}
				opts := Options{
					RecordedAt:    day1,
					Now:           day2,
					IsKnownValue:  ks.FromOutside,
					HasInboundDay: ks.HasInboundDay,
				}
				if !OutsideToInsideClockMismatchWithOptions("2026-12-24", day1, "2026-12-25", day2, opts) {
					t.Fatalf("expected plain 2026-12-25 to be refused for %q", src.text)
				}
			})
		}
	})
}

func TestOutsideToInsideClockMismatch_RollingObjectWindowsAndTimeGridSlots(t *testing.T) {
	day1 := time.Date(2026, 12, 25, 10, 45, 12, 0, time.UTC)
	day2 := time.Date(2026, 12, 26, 14, 10, 48, 0, time.UTC)

	t.Run("json_object_two_date_and_day_bound_fields_with_inbound_timestamp", func(t *testing.T) {
		ksTS := NewKnownSet()
		ksTS.AddInbound("2026-12-25T10:00:00Z")
		ksTS.Freeze()
		optsTS := Options{
			RecordedAt:    day1,
			Now:           day2,
			IsKnownValue:  ksTS.FromOutside,
			HasInboundDay: ksTS.HasInboundDay,
		}

		ksLit := NewKnownSet()
		ksLit.AddInboundTokensFromText("/orders?date=2026-12-25")
		ksLit.Freeze()
		optsLit := Options{
			RecordedAt:    day1,
			Now:           day2,
			IsKnownValue:  ksLit.FromOutside,
			HasInboundDay: ksLit.HasInboundDay,
		}

		// Plain date from/to object with non-literal inbound timestamp -> allowed.
		if OutsideToInsideClockMismatchWithOptions(
			`{"from":"2026-12-24","to":"2026-12-25"}`, day1,
			`{"from":"2026-12-25","to":"2026-12-26"}`, day2,
			optsTS,
		) {
			t.Fatal("expected 2-field plain-date JSON object with non-literal inbound day overlap to be allowed")
		}

		// Day-bound RFC3339 from/to object with non-literal inbound timestamp -> allowed.
		if OutsideToInsideClockMismatchWithOptions(
			`{"from":"2026-12-24T00:00:00Z","to":"2026-12-25T23:59:59Z"}`, day1,
			`{"from":"2026-12-25T00:00:00Z","to":"2026-12-26T23:59:59Z"}`, day2,
			optsTS,
		) {
			t.Fatal("expected 2-field day-bound RFC3339 JSON object with non-literal inbound day overlap to be allowed")
		}

		// Day-bound epoch from/to object with non-literal inbound timestamp -> allowed.
		recEpFrom := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC).Unix()
		recEpTo := time.Date(2026, 12, 25, 23, 59, 59, 0, time.UTC).Unix()
		liveEpFrom := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC).Unix()
		liveEpTo := time.Date(2026, 12, 26, 23, 59, 59, 0, time.UTC).Unix()
		if OutsideToInsideClockMismatchWithOptions(
			fmt.Sprintf(`{"from":%d,"to":%d}`, recEpFrom, recEpTo), day1,
			fmt.Sprintf(`{"from":%d,"to":%d}`, liveEpFrom, liveEpTo), day2,
			optsTS,
		) {
			t.Fatal("expected 2-field day-bound epoch JSON object with non-literal inbound day overlap to be allowed")
		}

		// Same objects and rolling list/map with literal "2026-12-25" in request -> refused.
		if !OutsideToInsideClockMismatchWithOptions(
			`{"from":"2026-12-24","to":"2026-12-25"}`, day1,
			`{"from":"2026-12-25","to":"2026-12-26"}`, day2,
			optsLit,
		) {
			t.Fatal("expected 2-field JSON object with literal inbound date 2026-12-25 to be refused")
		}
		if !OutsideToInsideClockMismatchWithOptions(
			`{"dates":["2026-12-24","2026-12-25"]}`, day1,
			`{"dates":["2026-12-25","2026-12-26"]}`, day2,
			optsLit,
		) {
			t.Fatal("expected rolling JSON array with literal inbound date 2026-12-25 to be refused")
		}
		if !OutsideToInsideClockMismatchWithOptions(
			`{"usage":{"2026-12-24":1,"2026-12-25":2}}`, day1,
			`{"usage":{"2026-12-25":1,"2026-12-26":2}}`, day2,
			optsLit,
		) {
			t.Fatal("expected rolling JSON map with literal inbound date 2026-12-25 to be refused")
		}

		// Both bounds on inbound day (no non-inbound live day) -> refused.
		if !OutsideToInsideClockMismatchWithOptions(
			`{"from":"2026-12-24T00:00:00Z","to":"2026-12-24T23:59:59Z"}`, day1,
			`{"from":"2026-12-25T00:00:00Z","to":"2026-12-25T23:59:59Z"}`, day2,
			optsTS,
		) {
			t.Fatal("expected 2-field object where all live bounds fall on inbound day to be refused")
		}
	})

	t.Run("mtd_equal_start_bound_rfc3339_sql_and_string_epoch", func(t *testing.T) {
		ksDay2 := NewKnownSet()
		ksDay2.AddInbound("2026-12-26T10:00:00Z")
		ksDay2.Freeze()
		optsDay2 := Options{
			RecordedAt:    day1,
			Now:           day2,
			IsKnownValue:  ksDay2.FromOutside,
			HasInboundDay: ksDay2.HasInboundDay,
		}

		ksDec1 := NewKnownSet()
		ksDec1.AddInbound("2026-12-01T10:00:00Z")
		ksDec1.Freeze()
		optsDec1 := Options{
			RecordedAt:    day1,
			Now:           day2,
			IsKnownValue:  ksDec1.FromOutside,
			HasInboundDay: ksDec1.HasInboundDay,
		}

		ksBoth := NewKnownSet()
		ksBoth.AddInbound("2026-12-01T10:00:00Z")
		ksBoth.AddInbound("2026-12-26T10:00:00Z")
		ksBoth.Freeze()
		optsBoth := Options{
			RecordedAt:    day1,
			Now:           day2,
			IsKnownValue:  ksBoth.FromOutside,
			HasInboundDay: ksBoth.HasInboundDay,
		}

		// MTD RFC3339 window: unchanged start bound 2026-12-01T00:00:00Z + rolling end bound.
		if OutsideToInsideClockMismatchWithOptions(
			`{"from":"2026-12-01T00:00:00Z","to":"2026-12-25T23:59:59Z"}`, day1,
			`{"from":"2026-12-01T00:00:00Z","to":"2026-12-26T23:59:59Z"}`, day2,
			optsDay2,
		) {
			t.Fatal("expected MTD RFC3339 object window with unchanged start bound to be allowed when live end hits inbound day")
		}
		if OutsideToInsideClockMismatchWithOptions(
			`{"from":"2026-12-01T00:00:00Z","to":"2026-12-25T23:59:59Z"}`, day1,
			`{"from":"2026-12-01T00:00:00Z","to":"2026-12-26T23:59:59Z"}`, day2,
			optsDec1,
		) {
			t.Fatal("expected MTD RFC3339 object window to be allowed when inbound has 2026-12-01")
		}

		// MTD SQL datetime window with unchanged start bound.
		if OutsideToInsideClockMismatchWithOptions(
			`{"from":"2026-12-01 00:00:00","to":"2026-12-25 23:59:59"}`, day1,
			`{"from":"2026-12-01 00:00:00","to":"2026-12-26 23:59:59"}`, day2,
			optsDay2,
		) {
			t.Fatal("expected MTD SQL datetime object window with unchanged start bound to be allowed")
		}

		// MTD string Unix epoch window with unchanged start bound.
		dec1Start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Unix()
		dec25End := time.Date(2026, 12, 25, 23, 59, 59, 0, time.UTC).Unix()
		dec26End := time.Date(2026, 12, 26, 23, 59, 59, 0, time.UTC).Unix()
		if OutsideToInsideClockMismatchWithOptions(
			fmt.Sprintf(`{"from":"%d","to":"%d"}`, dec1Start, dec25End), day1,
			fmt.Sprintf(`{"from":"%d","to":"%d"}`, dec1Start, dec26End), day2,
			optsDay2,
		) {
			t.Fatal("expected MTD string epoch object window with unchanged start bound to be allowed")
		}

		// Both bounds inbound (no non-inbound live day) stays refused.
		if !OutsideToInsideClockMismatchWithOptions(
			`{"from":"2026-12-01T00:00:00Z","to":"2026-12-25T23:59:59Z"}`, day1,
			`{"from":"2026-12-01T00:00:00Z","to":"2026-12-26T23:59:59Z"}`, day2,
			optsBoth,
		) {
			t.Fatal("expected MTD RFC3339 object window where all bounds fall on inbound days to be refused")
		}

		// Literal inbound start bound keeps window refused when end hits inbound day.
		ksLit := NewKnownSet()
		ksLit.AddInbound("2026-12-01T00:00:00Z")
		ksLit.AddInbound("2026-12-26T10:00:00Z")
		ksLit.Freeze()
		optsLit := Options{
			RecordedAt:    day1,
			Now:           day2,
			IsKnownValue:  ksLit.FromOutside,
			HasInboundDay: ksLit.HasInboundDay,
		}
		if !OutsideToInsideClockMismatchWithOptions(
			`{"from":"2026-12-01T00:00:00Z","to":"2026-12-25T23:59:59Z"}`, day1,
			`{"from":"2026-12-01T00:00:00Z","to":"2026-12-26T23:59:59Z"}`, day2,
			optsLit,
		) {
			t.Fatal("expected MTD RFC3339 object window with literal inbound start bound to be refused")
		}
	})

	t.Run("hhmm_and_hhmmss_grid_slots", func(t *testing.T) {
		cases := []struct {
			name  string
			rec   string
			recAt time.Time
			live  string
			now   time.Time
			want  bool
		}{
			{
				name:  "hhmm_1h_floor_slot_allowed",
				rec:   `{"slot":"10:00"}`,
				recAt: day1, // 10:45:12
				live:  `{"slot":"14:00"}`,
				now:   day2, // 14:10:48
				want:  false,
			},
			{
				name:  "hhmm_hourly_map_keys_allowed",
				rec:   `{"08:00":1,"09:00":2,"10:00":3}`,
				recAt: day1,
				live:  `{"12:00":1,"13:00":2,"14:00":3}`,
				now:   day2,
				want:  false,
			},
			{
				name:  "hhmmss_1h_floor_slot_allowed",
				rec:   "10:00:00",
				recAt: day1,
				live:  "14:00:00",
				now:   day2,
				want:  false,
			},
			{
				name:  "hhmm_30m_floor_slot_allowed",
				rec:   `{"slot":"10:30"}`,
				recAt: day1, // 10:45 -> floor 30m = 10:30
				live:  `{"slot":"14:00"}`,
				now:   day2, // 14:10 -> floor 30m = 14:00
				want:  false,
			},
			{
				name:  "hhmm_wrong_1h_slot_refused",
				rec:   `{"slot":"09:00"}`,
				recAt: day1,
				live:  `{"slot":"14:00"}`,
				now:   day2,
				want:  true,
			},
			{
				name:  "hhmmss_wrong_1h_slot_refused",
				rec:   "09:00:00",
				recAt: day1,
				live:  "14:00:00",
				now:   day2,
				want:  true,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := OutsideToInsideClockMismatch(tc.rec, tc.recAt, tc.live, tc.now); got != tc.want {
					t.Fatalf("OutsideToInsideClockMismatch(%q, %q) = %v, want %v", tc.rec, tc.live, got, tc.want)
				}
			})
		}
	})
}

func TestOutsideToInsideClockMismatch_ProcessStartDeploymentAndLeaseKeys(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	recPast := "2026-12-20T08:00:00Z"
	livePast10m := "2026-12-26T09:50:00Z"
	liveFuture := "2026-12-26T10:30:00Z"

	for _, key := range []string{
		"builtAt",
		"built_at",
		"deployedAt",
		"deployed_at",
		"acquireTime",
		"acquire_time",
		"bootedAt",
		"booted_at",
		"startupTime",
		"startup_time",
		"startTimeUnixNano",
	} {
		t.Run("json_"+key+"_past_allowed", func(t *testing.T) {
			rec := fmt.Sprintf(`{"service":"orders",%q:%q,"status":"UP"}`, key, recPast)
			live := fmt.Sprintf(`{"service":"orders",%q:%q,"status":"UP"}`, key, livePast10m)
			if OutsideToInsideClockMismatch(rec, recAt, live, now) {
				t.Fatalf("expected deployment/lease/boot field %q to be allowed when live is 10m old", key)
			}
		})
		t.Run("json_"+key+"_future_refused", func(t *testing.T) {
			rec := fmt.Sprintf(`{"service":"orders",%q:%q,"status":"UP"}`, key, recPast)
			live := fmt.Sprintf(`{"service":"orders",%q:%q,"status":"UP"}`, key, liveFuture)
			if !OutsideToInsideClockMismatch(rec, recAt, live, now) {
				t.Fatalf("expected future timestamp under %q to stay refused", key)
			}
		})
	}
}

func TestOutsideToInsideClockMismatch_HeaderInboundDayRules(t *testing.T) {
	day1 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	noDayHeaders := []struct {
		name    string
		hdrName string
		val     string
	}{
		{"cookie_optanon_iso", "Cookie", "OptanonAlertBoxClosed=2026-12-25T10:00:00.000Z"},
		{"cookie_base64_iso_date", "Cookie", "session=eyJkYXRlIjoiMjAyNi0xMi0yNSJ9"},
		{"auth_aws_sigv4", "Authorization", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261225/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-date, Signature=abcdef123456"},
		{"x_amz_date", "X-Amz-Date", "20261225T090000Z"},
		{"http_date", "Date", "Fri, 25 Dec 2026 10:00:00 GMT"},
		{"if_modified_since", "If-Modified-Since", "Fri, 25 Dec 2026 10:00:00 GMT"},
		{"if_unmodified_since", "If-Unmodified-Since", "Fri, 25 Dec 2026 10:00:00 GMT"},
		{"x_slack_request_timestamp", "X-Slack-Request-Timestamp", "1798189200"},
		{"stripe_signature", "Stripe-Signature", "t=1798189200,v1=abc123456"},
		{"tracestate_new_relic", "tracestate", "33@nr=0-0-1-1-abc-def-1-1-1798189200123"},
		{"x_request_start", "X-Request-Start", "t=1798189200"},
		{"x_queue_start", "X-Queue-Start", "t=1798189200"},
		{"x_api_key_date", "X-Api-Key", "key-2026-12-25-secret"},
		{"x_webhook_timestamp", "X-Webhook-Timestamp", "2026-12-25T10:00:00Z"},
		{"arbitrary_header_unix_epoch", "X-Custom-Epoch-Header", "1798228800"},
	}

	for _, tc := range noDayHeaders {
		t.Run("header_"+tc.name, func(t *testing.T) {
			ks := NewKnownSet()
			ks.AddInboundHeader(tc.hdrName, tc.val)
			ks.Freeze()
			if ks.HasInboundDay(2026, 12, 25) || ks.HasInboundDay(2026, 12, 26) {
				t.Fatalf("AddInboundHeader(%q, %q) must not populate inbound day 2026-12-25 or 2026-12-26", tc.hdrName, tc.val)
			}
			if !ks.FromOutside(tc.val) {
				t.Fatalf("AddInboundHeader(%q, %q) lost FromOutside", tc.hdrName, tc.val)
			}
			if !ks.HasInboundFieldValue(tc.hdrName, tc.val) {
				t.Fatalf("AddInboundHeader(%q, %q) lost HasInboundFieldValue", tc.hdrName, tc.val)
			}
			if !ks.HasAnyInboundFieldValue(tc.val) {
				t.Fatalf("AddInboundHeader(%q, %q) lost HasAnyInboundFieldValue", tc.hdrName, tc.val)
			}
			opts := Options{
				RecordedAt:    day1,
				Now:           day2,
				IsKnownValue:  ks.FromOutside,
				HasInboundDay: ks.HasInboundDay,
			}
			if OutsideToInsideClockMismatchWithOptions("2026-12-24", day1, "2026-12-25", day2, opts) {
				t.Fatalf("expected plain 2026-12-25 yesterday to be allowed when only %s=%q was present", tc.hdrName, tc.val)
			}
		})
	}

	t.Run("short_header_value_does_not_pollute_from_outside", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInboundHeader("DNT", "1")
		ks.Freeze()
		if ks.FromOutside("1") {
			t.Fatal("AddInboundHeader(DNT, 1) must not pollute global FromOutside")
		}
		if !ks.HasInboundFieldValue("DNT", "1") {
			t.Fatal("AddInboundHeader(DNT, 1) must preserve HasInboundFieldValue")
		}
		if !ks.HasAnyInboundFieldValue("1") {
			t.Fatal("AddInboundHeader(DNT, 1) must preserve HasAnyInboundFieldValue")
		}
	})

	t.Run("body_query_path_unix_epoch_stays_refused", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			text string
		}{
			{"body_epoch", `{"at":1798228800}`},
			{"query_epoch", "/orders?at=1798228800"},
			{"path_epoch", "/at/1798228800"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ks := NewKnownSet()
				ks.AddInboundTokensFromText(tc.text)
				ks.Freeze()
				if !ks.HasInboundDay(2026, 12, 25) {
					t.Fatalf("expected %q to populate inbound day 2026-12-25", tc.text)
				}
				opts := Options{
					RecordedAt:    day1,
					Now:           day2,
					IsKnownValue:  ks.FromOutside,
					HasInboundDay: ks.HasInboundDay,
				}
				if !OutsideToInsideClockMismatchWithOptions("2026-12-24", day1, "2026-12-25", day2, opts) {
					t.Fatalf("expected plain 2026-12-25 to stay refused for %q", tc.text)
				}
			})
		}
	})
}

func TestOutsideToInsideClockMismatch_NaiveLocalDSTTransition(t *testing.T) {
	oct20 := time.Date(2026, 10, 20, 10, 0, 0, 0, time.UTC)
	dec26 := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)
	oct20US := time.Date(2026, 10, 20, 14, 0, 0, 0, time.UTC)
	dec26US := time.Date(2026, 12, 26, 14, 0, 5, 0, time.UTC)
	dec25 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		name  string
		rec   string
		recAt time.Time
		live  string
		now   time.Time
		want  bool
	}{
		{
			name:  "berlin_sql_naive_across_dst_allowed",
			rec:   "2026-10-20 12:00:00.123",
			recAt: oct20,
			live:  "2026-12-26 11:00:05.456",
			now:   dec26,
			want:  false,
		},
		{
			name:  "berlin_json_naive_across_dst_allowed",
			rec:   `{"last_seen_at":"2026-10-20T12:00:00.123"}`,
			recAt: oct20,
			live:  `{"last_seen_at":"2026-12-26T11:00:05.456"}`,
			now:   dec26,
			want:  false,
		},
		{
			name:  "us_eastern_naive_across_dst_allowed",
			rec:   "2026-10-20 10:00:00",
			recAt: oct20US,
			live:  "2026-12-26 09:00:05",
			now:   dec26US,
			want:  false,
		},
		{
			name:  "non_dst_pair_1h_off_refused",
			rec:   "2026-12-25 12:00:00",
			recAt: dec25,
			live:  "2026-12-26 11:00:05",
			now:   dec26,
			want:  true,
		},
		{
			name:  "explicit_utc_z_1h_off_across_dst_refused",
			rec:   "2026-10-20T12:00:00Z",
			recAt: oct20,
			live:  "2026-12-26T11:00:05Z",
			now:   dec26,
			want:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := OutsideToInsideClockMismatch(tc.rec, tc.recAt, tc.live, tc.now); got != tc.want {
				t.Fatalf("OutsideToInsideClockMismatch(%q, %q) = %v, want %v", tc.rec, tc.live, got, tc.want)
			}
		})
	}

	t.Run("conflicting_cross_zone_shift_refused_when_dst_pair_pinned", func(t *testing.T) {
		pin := NewClockZonePin()
		if !pin.TryPin(8, 4) {
			t.Fatal("expected cross-zone Berlin DST pin (8, 4) to succeed")
		}
		opts := Options{RecordedAt: oct20, Now: dec26, ClockZonePin: pin}
		if !OutsideToInsideClockMismatchWithOptions("2026-10-20 15:30:00", oct20, "2026-12-26 10:00:05", dec26, opts) {
			t.Fatal("expected conflicting (+22, 0) naive timestamp to be refused when (8, 4) is pinned")
		}
	})
}

func TestOutsideToInsideClockMismatch_RollingObjectEqualLiteralAndAncientDate(t *testing.T) {
	day1 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	t.Run("equal_literal_field_does_not_break_rolling_window", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInbound("2026-01-01T00:00:00Z")
		ks.AddInbound("2026-12-25T10:00:00Z")
		ks.Freeze()
		opts := Options{
			RecordedAt:    day1,
			Now:           day2,
			IsKnownValue:  ks.FromOutside,
			HasInboundDay: ks.HasInboundDay,
		}
		rec := `{"contractStart":"2026-01-01T00:00:00Z","from":"2026-12-24T00:00:00Z","to":"2026-12-25T23:59:59Z"}`
		live := `{"contractStart":"2026-01-01T00:00:00Z","from":"2026-12-25T00:00:00Z","to":"2026-12-26T23:59:59Z"}`
		if OutsideToInsideClockMismatchWithOptions(rec, day1, live, day2, opts) {
			t.Fatal("expected equal literal contractStart not to break rolling from/to window")
		}
	})

	t.Run("ancient_birth_date_never_counts_as_rolling_window_bound", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInbound("2026-12-26T10:00:00Z")
		ks.Freeze()
		opts := Options{
			RecordedAt:    day1,
			Now:           day2,
			IsKnownValue:  ks.FromOutside,
			HasInboundDay: ks.HasInboundDay,
		}
		rec := `{"dob":"1990-05-12T00:00:00Z","visit":"2026-12-25T00:00:00Z"}`
		live := `{"dob":"1990-05-12T00:00:00Z","visit":"2026-12-26T00:00:00Z"}`
		if !OutsideToInsideClockMismatchWithOptions(rec, day1, live, day2, opts) {
			t.Fatal("expected ancient equal dob not to pair with visit as a rolling window")
		}

		recPlain := `{"dob":"1990-05-12","visit":"2026-12-25"}`
		livePlain := `{"dob":"1990-05-12","visit":"2026-12-26"}`
		if !OutsideToInsideClockMismatchWithOptions(recPlain, day1, livePlain, day2, opts) {
			t.Fatal("expected ancient plain equal dob not to pair with visit as a rolling window")
		}
	})
}

func TestOutsideToInsideClockMismatch_IsNoisedField(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	recJSON := `{"service":"orders","meta":{"snapshotAt":"2026-12-20T08:00:00Z"},"otherAt":"2026-12-25T10:00:00Z"}`
	liveJSON := `{"service":"orders","meta":{"snapshotAt":"2026-12-26T09:50:00Z"},"otherAt":"2026-12-26T10:00:00Z"}`

	if !OutsideToInsideClockMismatchWithOptions(recJSON, recAt, liveJSON, now, Options{}) {
		t.Fatal("expected unmarked meta.snapshotAt to be refused")
	}
	if OutsideToInsideClockMismatchWithOptions(recJSON, recAt, liveJSON, now, Options{
		IsNoisedField: func(path string) bool { return path == "body.meta.snapshotAt" },
	}) {
		t.Fatal("expected body.meta.snapshotAt noise match to skip outside clock refusal")
	}
	if OutsideToInsideClockMismatchWithOptions(recJSON, recAt, liveJSON, now, Options{
		IsNoisedField: func(path string) bool { return leafFieldName(path) == "snapshotAt" },
	}) {
		t.Fatal("expected flat leaf snapshotAt noise match to skip outside clock refusal")
	}
	if !OutsideToInsideClockMismatchWithOptions(recJSON, recAt, liveJSON, now, Options{
		IsNoisedField: func(path string) bool { return path == "body.snapshotAt" },
	}) {
		t.Fatal("expected top-level body.snapshotAt noise not to excuse nested meta.snapshotAt")
	}
	if !OutsideToInsideClockMismatchWithOptions(recJSON, recAt, liveJSON, now, Options{
		IsNoisedField: func(path string) bool { return path == "body.otherAt" },
	}) {
		t.Fatal("expected noise on unrelated field body.otherAt not to excuse meta.snapshotAt")
	}

	// Positional FieldName skip (e.g. SQL column or parameter path).
	if OutsideToInsideClockMismatchWithOptions("2026-12-20 08:00:00", recAt, "2026-12-26 09:50:00", now, Options{
		FieldName:     "body.parameters.0.value",
		IsNoisedField: func(path string) bool { return path == "body.parameters.0.value" },
	}) {
		t.Fatal("expected positional FieldName noise match to skip outside clock refusal")
	}
	// Embedded key=value token skip.
	if OutsideToInsideClockMismatchWithOptions("snapshotAt=2026-12-20T08:00:00Z", recAt, "snapshotAt=2026-12-26T09:50:00Z", now, Options{
		IsNoisedField: func(path string) bool { return path == "snapshotAt" },
	}) {
		t.Fatal("expected embedded key=value noise match to skip outside clock refusal")
	}
}

func TestSharedNaiveLocalDST_MongoStyleUpdateAndTierSelection(t *testing.T) {
	oct20 := time.Date(2026, 10, 20, 10, 0, 0, 0, time.UTC)
	dec26 := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)
	oct20US := time.Date(2026, 10, 20, 14, 0, 0, 0, time.UTC)
	dec26US := time.Date(2026, 12, 26, 14, 0, 5, 0, time.UTC)
	dec25 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	optsBerlin := Options{RecordedAt: oct20, Now: dec26, FieldName: "last_seen_at"}
	optsUS := Options{RecordedAt: oct20US, Now: dec26US, FieldName: "last_seen_at"}
	optsNoDST := Options{RecordedAt: dec25, Now: dec26, FieldName: "last_seen_at"}

	t.Run("mongo_updateMany_set_last_seen_at_dst_allowed", func(t *testing.T) {
		recDoc := `{"update":"sessions","updates":[{"q":{"active":true},"u":{"$set":{"last_seen_at":"2026-10-20 12:00:00.123"}},"multi":true}]}`
		liveDoc := `{"update":"sessions","updates":[{"q":{"active":true},"u":{"$set":{"last_seen_at":"2026-12-26 11:00:05.456"}},"multi":true}]}`
		if OutsideToInsideClockMismatchWithOptions(recDoc, oct20, liveDoc, dec26, optsBerlin) {
			t.Fatal("expected Mongo-style updateMany $set last_seen_at across Europe DST transition to be allowed")
		}
		if !MatchTimestamp("2026-10-20 12:00:00.123", "2026-12-26 11:00:05.456", optsBerlin) {
			t.Fatal("expected MatchTimestamp to accept Berlin CEST->CET naive local time")
		}
		if v, kind, _ := MatchValueVerdict("2026-10-20 12:00:00.123", "2026-12-26 11:00:05.456", optsBerlin); v != VerdictAppMinted || kind != KindTimestamp {
			t.Fatalf("MatchValueVerdict = (%v, %v), want (VerdictAppMinted, KindTimestamp)", v, kind)
		}
		if !SameClockDistanceAcrossZones("2026-10-20 12:00:00.123", oct20, "2026-12-26 11:00:05.456", dec26) {
			t.Fatal("expected SameClockDistanceAcrossZones to accept Berlin CEST->CET naive local time")
		}
		if !MatchTimestamp("2026-10-20 10:00:00", "2026-12-26 09:00:05", optsUS) {
			t.Fatal("expected MatchTimestamp to accept US EDT->EST naive local time")
		}
	})

	t.Run("midnight_boundary_across_dst_same_clock_distance_allowed", func(t *testing.T) {
		// 22:30Z on Oct 20 is 00:30 Oct 21 in Berlin (+2); 22:30Z on Dec 26 is 23:30 Dec 26 (+1).
		recLate := time.Date(2026, 10, 20, 22, 30, 0, 0, time.UTC)
		nowLate := time.Date(2026, 12, 26, 22, 30, 5, 0, time.UTC)
		optsLate := Options{RecordedAt: recLate, Now: nowLate, FieldName: "last_seen_at"}
		if !SameClockDistance("2026-10-21 00:30:00", "2026-12-26 23:30:05", optsLate) {
			t.Fatal("expected SameClockDistance to allow Berlin midnight boundary across DST transition")
		}
	})

	t.Run("three_hours_off_refused_everywhere", func(t *testing.T) {
		recDoc := `{"update":"sessions","updates":[{"q":{"active":true},"u":{"$set":{"last_seen_at":"2026-10-20 12:00:00.123"}},"multi":true}]}`
		live3h := `{"update":"sessions","updates":[{"q":{"active":true},"u":{"$set":{"last_seen_at":"2026-12-26 09:00:05.456"}},"multi":true}]}`
		if !OutsideToInsideClockMismatchWithOptions(recDoc, oct20, live3h, dec26, optsBerlin) {
			t.Fatal("expected 3h-off Mongo updateMany to be refused by OutsideToInsideClockMismatch")
		}
		if MatchTimestamp("2026-10-20 12:00:00.123", "2026-12-26 09:00:05.456", optsBerlin) {
			t.Fatal("expected 3h-off naive timestamp to be refused by MatchTimestamp")
		}
		if SameClockDistanceAcrossZones("2026-10-20 12:00:00.123", oct20, "2026-12-26 09:00:05.456", dec26) {
			t.Fatal("expected 3h-off naive timestamp to be refused by SameClockDistanceAcrossZones")
		}
		if got := ClassifyClockDistance("2026-10-20 12:00:00.123", "2026-12-26 09:00:05.456", optsBerlin); got != ClockDistanceNone {
			t.Fatalf("ClassifyClockDistance(3h off) = %v, want ClockDistanceNone", got)
		}
	})

	t.Run("no_dst_change_and_explicit_zone_refused_everywhere", func(t *testing.T) {
		if MatchTimestamp("2026-12-25 12:00:00", "2026-12-26 11:00:05", optsNoDST) {
			t.Fatal("expected 1h-off naive timestamp without DST transition to be refused by MatchTimestamp")
		}
		if SameClockDistanceAcrossZones("2026-12-25 12:00:00", dec25, "2026-12-26 11:00:05", dec26) {
			t.Fatal("expected 1h-off naive timestamp without DST transition to be refused by SameClockDistanceAcrossZones")
		}
		if got := ClassifyClockDistance("2026-12-25 12:00:00", "2026-12-26 11:00:05", optsNoDST); got != ClockDistanceNone {
			t.Fatalf("ClassifyClockDistance(no DST) = %v, want ClockDistanceNone", got)
		}
		if MatchTimestamp("2026-10-20T12:00:00Z", "2026-12-26T11:00:05Z", optsBerlin) {
			t.Fatal("expected explicit-zone 1h-off timestamp across DST dates to be refused by MatchTimestamp")
		}
		if got := ClassifyClockDistance("2026-10-20T12:00:00Z", "2026-12-26T11:00:05Z", optsBerlin); got != ClockDistanceNone {
			t.Fatalf("ClassifyClockDistance(explicit Z) = %v, want ClockDistanceNone", got)
		}
	})

	t.Run("three_tier_selection_prefers_same_distance_and_refuses_ambiguous_dst", func(t *testing.T) {
		live := "2026-12-26 11:00:05"
		// Candidate 0: Berlin CEST->CET (DST tier 3).
		t0 := ClassifyClockDistance("2026-10-20 12:00:00", live, optsBerlin)
		// Candidate 1: exact same clock distance (+1h fixed, tier 2).
		t1 := ClassifyClockDistance("2026-10-20 11:00:00", live, optsBerlin)
		// Candidate 2: exact equal (tier 1).
		t2 := ClassifyClockDistance(live, live, optsBerlin)
		if t0 != ClockDistanceNaiveDST || t1 != ClockDistanceSame || t2 != ClockDistanceEqual {
			t.Fatalf("tiers = (%v, %v, %v), want (NaiveDST, Same, Equal)", t0, t1, t2)
		}

		// Equal beats Same and NaiveDST.
		if idx, tier, ok := PickClockDistanceCandidate([]ClockDistanceTier{t0, t1, t2}); !ok || idx != 2 || tier != ClockDistanceEqual {
			t.Fatalf("Pick(dst,same,equal) = (%d, %v, %v), want (2, Equal, true)", idx, tier, ok)
		}
		// Same clock distance beats NaiveDST even when NaiveDST appears earlier.
		if idx, tier, ok := PickClockDistanceCandidate([]ClockDistanceTier{t0, t1}); !ok || idx != 1 || tier != ClockDistanceSame {
			t.Fatalf("Pick(dst,same) = (%d, %v, %v), want (1, Same, true)", idx, tier, ok)
		}
		// Sole NaiveDST candidate is accepted.
		if idx, tier, ok := PickClockDistanceCandidate([]ClockDistanceTier{ClockDistanceNone, t0}); !ok || idx != 1 || tier != ClockDistanceNaiveDST {
			t.Fatalf("Pick(none,dst) = (%d, %v, %v), want (1, NaiveDST, true)", idx, tier, ok)
		}
		// Two NaiveDST candidates without Equal/Same are ambiguous -> refused.
		if idx, tier, ok := PickClockDistanceCandidate([]ClockDistanceTier{t0, t0}); ok || idx != -1 || tier != ClockDistanceNone {
			t.Fatalf("Pick(dst,dst) = (%d, %v, %v), want (-1, None, false)", idx, tier, ok)
		}
	})
}
