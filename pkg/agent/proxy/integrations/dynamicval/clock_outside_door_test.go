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

		// Zero recordedAt / empty / oversized (> 16 KiB) -> fail open to existing parser behavior (false)
		{"zero_recordedAt", "2026-12-25", time.Time{}, "2026-12-26", now, false},
		{"empty_recorded", "", recAt, "2026-12-26", now, false},
		{"empty_live", "2026-12-25", recAt, "", now, false},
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
		// --- B1: Pre-call capture lag / poller drift within +/-5m tolerance ---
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

		// --- B2 (rounded times): RFC3339, epochs, naive -24h, 15m/5m grids, minute edge ---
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

		// --- B2 (period starts/ends): month start, year start, month end, Monday of week ---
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

		// --- B3: Reordered equal dates in JSON arrays + Fix-along numeric JSON hour ---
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
