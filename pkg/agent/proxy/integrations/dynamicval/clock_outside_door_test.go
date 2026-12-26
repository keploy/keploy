package dynamicval

import (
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

	// Direct addBit with originBitInbound must also index inboundDays without
	// adding the extracted day string to FromOutside.
	t.Run("direct_addBit_populates_inbound_days", func(t *testing.T) {
		ksDirect := NewKnownSet()
		ksDirect.addBit("2026-12-25T10:00:00Z", originBitOutside|originBitInbound)
		if !ksDirect.HasInboundDay(2026, 12, 25) || ksDirect.FromOutside("2026-12-25") {
			t.Fatal("direct addBit(originBitInbound) must populate inboundDays without altering FromOutside")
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
