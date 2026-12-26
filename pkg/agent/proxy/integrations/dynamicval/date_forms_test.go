package dynamicval

import (
	"testing"
	"time"
)

func TestExtraDateForms_MatchTimestampAndVerdict(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 14, 30, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 14, 30, 0, 0, time.UTC)
	opts := Options{RecordedAt: recAt, Now: now}

	// Single-digit month/day clock for unpadded vs padded checks.
	recAtMay := time.Date(2026, 5, 6, 9, 15, 0, 0, time.UTC)
	nowMay := time.Date(2026, 5, 7, 9, 15, 0, 0, time.UTC)
	optsMay := Options{RecordedAt: recAtMay, Now: nowMay}

	// Day crossing 9 -> 10 (single digit to two digits without leading zero).
	recAtCross := time.Date(2026, 5, 9, 8, 0, 0, 0, time.UTC)
	nowCross := time.Date(2026, 5, 10, 10, 0, 0, 0, time.UTC)
	optsCross := Options{RecordedAt: recAtCross, Now: nowCross}

	todayCases := []struct {
		name string
		rec  string
		live string
		opts Options
	}{
		{"hive_slash_padded", "year=2026/month=12/day=25", "year=2026/month=12/day=26", opts},
		{"hive_slash_unpadded", "year=2026/month=5/day=6", "year=2026/month=5/day=7", optsMay},
		{"hive_slash_9_to_10", "year=2026/month=5/day=9", "year=2026/month=5/day=10", optsCross},
		{"hive_amp_padded", "year=2026&month=12&day=25", "year=2026&month=12&day=26", opts},
		{"hive_amp_unpadded", "year=2026&month=5&day=6", "year=2026&month=5&day=7", optsMay},
		{"short_slash_padded", "y=2026/m=12/d=25", "y=2026/m=12/d=26", opts},
		{"short_slash_unpadded", "y=2026/m=5/d=6", "y=2026/m=5/d=7", optsMay},
		{"short_amp_padded", "y=2026&m=12&d=25", "y=2026&m=12&d=26", opts},
		{"short_amp_unpadded", "y=2026&m=5&d=6", "y=2026&m=5&d=7", optsMay},
		{"hive_slash_hour_padded", "year=2026/month=12/day=25/hour=14", "year=2026/month=12/day=26/hour=14", opts},
		{"hive_slash_hour_unpadded", "year=2026/month=5/day=6/hour=9", "year=2026/month=5/day=7/hour=9", optsMay},
		{"hive_slash_hour_8_to_10", "year=2026/month=5/day=9/hour=8", "year=2026/month=5/day=10/hour=10", optsCross},
		{"hive_amp_hour_padded", "year=2026&month=12&day=25&hour=14", "year=2026&month=12&day=26&hour=14", opts},
		{"hive_slash_h_short", "year=2026/month=12/day=25/h=14", "year=2026/month=12/day=26/h=14", opts},
		{"short_slash_h_padded", "y=2026/m=05/d=06/h=09", "y=2026/m=05/d=07/h=09", optsMay},
		{"short_slash_h_unpadded", "y=2026/m=5/d=6/h=9", "y=2026/m=5/d=7/h=9", optsMay},
		{"short_amp_h_unpadded", "y=2026&m=5&d=6&h=9", "y=2026&m=5&d=7&h=9", optsMay},
		{"short_amp_hour_long", "y=2026&m=12&d=25&hour=14", "y=2026&m=12&d=26&hour=14", opts},
		{"named_short", "Dec 25, 2026", "Dec 26, 2026", opts},
		{"named_full", "December 25, 2026", "December 26, 2026", opts},
		{"named_single_digit_day", "May 6, 2026", "May 7, 2026", optsMay},
		{"named_padded_day", "May 06, 2026", "May 07, 2026", optsMay},
		{"named_9_to_10", "May 9, 2026", "May 10, 2026", optsCross},
		{"named_upper", "DEC 25, 2026", "DEC 26, 2026", opts},
		{"named_lower", "december 25, 2026", "december 26, 2026", opts},
		{"named_april_to_may_full", "April 30, 2026", "May 1, 2026", Options{
			RecordedAt: time.Date(2026, 4, 30, 12, 0, 0, 0, time.UTC),
			Now:        time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC),
		}},
		{"named_apr_to_may_abbrev", "Apr 30, 2026", "May 1, 2026", Options{
			RecordedAt: time.Date(2026, 4, 30, 12, 0, 0, 0, time.UTC),
			Now:        time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC),
		}},
	}

	for _, tc := range todayCases {
		t.Run(tc.name, func(t *testing.T) {
			if !MatchTimestamp(tc.rec, tc.live, tc.opts) {
				t.Fatalf("MatchTimestamp(%q, %q) = false, want true", tc.rec, tc.live)
			}
			v, k, msg := MatchValueVerdict(tc.rec, tc.live, tc.opts)
			if v != VerdictAppMinted || k != KindTimestamp {
				t.Fatalf("MatchValueVerdict(%q, %q) = (%v, %v, %q), want (app_minted, timestamp)", tc.rec, tc.live, v, k, msg)
			}
		})
	}
}

func TestExtraDateForms_SameClockDistanceAndCrossZone(t *testing.T) {
	recUTC := time.Date(2026, 12, 25, 14, 30, 0, 0, time.UTC)
	nowUTC := time.Date(2026, 12, 26, 14, 30, 0, 0, time.UTC)
	optsUTC := Options{RecordedAt: recUTC, Now: nowUTC}

	nyLoc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load NY loc: %v", err)
	}
	istLoc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatalf("load IST loc: %v", err)
	}
	// Recorded 2026-12-25 14:30 UTC, replayed in NY evening 2026-12-25 22:00 EST (2026-12-26 03:00 UTC)
	// and next day NY 2026-12-26 22:00 EST (2026-12-27 03:00 UTC).
	nowNYNext := time.Date(2026, 12, 26, 22, 0, 0, 0, nyLoc)
	nowISTNext := time.Date(2026, 12, 26, 20, 0, 0, 0, istLoc)

	// Positive pairs: same offset (0d = today, -1d = yesterday, +1d = tomorrow, -1h = prev hour)
	// AND standalone + embedded (Redis key, URL path).
	posCases := []struct {
		name          string
		rec           string
		live          string
		recAt         time.Time
		now           time.Time
		checkSameDist bool
	}{
		// Standalone day forms: yesterday (-1d) and tomorrow (+1d)
		{"hive_yesterday", "year=2026/month=12/day=24", "year=2026/month=12/day=25", recUTC, nowUTC, true},
		{"hive_tomorrow", "year=2026/month=12/day=26", "year=2026/month=12/day=27", recUTC, nowUTC, true},
		{"short_amp_yesterday", "y=2026&m=12&d=24", "y=2026&m=12&d=25", recUTC, nowUTC, true},
		{"named_short_yesterday", "Dec 24, 2026", "Dec 25, 2026", recUTC, nowUTC, true},
		{"named_short_tomorrow", "Dec 26, 2026", "Dec 27, 2026", recUTC, nowUTC, true},
		{"named_full_yesterday", "December 24, 2026", "December 25, 2026", recUTC, nowUTC, true},
		{"named_full_tomorrow", "December 26, 2026", "December 27, 2026", recUTC, nowUTC, true},
		// Standalone hour forms: -1h and +2h
		{"hive_hour_minus1", "year=2026/month=12/day=25/hour=13", "year=2026/month=12/day=26/hour=13", recUTC, nowUTC, true},
		{"short_amp_h_plus2", "y=2026&m=12&d=25&h=16", "y=2026&m=12&d=26&h=16", recUTC, nowUTC, true},
		// Cross-zone: CI UTC -> NY local day and IST local day
		{"hive_utc_to_ny", "year=2026/month=12/day=25", "year=2026/month=12/day=26", recUTC, nowNYNext, false},
		{"named_full_utc_to_ny", "December 25, 2026", "December 26, 2026", recUTC, nowNYNext, false},
		{"hive_utc_to_ist", "year=2026/month=12/day=25", "year=2026/month=12/day=26", recUTC, nowISTNext, false},
		// Embedded in Redis key and URL path
		{"embedded_redis_hive_today", "f_redis_hive:year=2026/month=12/day=25", "f_redis_hive:year=2026/month=12/day=26", recUTC, nowUTC, false},
		{"embedded_redis_hive_tomorrow", "f_redis_hive:year=2026/month=12/day=26", "f_redis_hive:year=2026/month=12/day=27", recUTC, nowUTC, false},
		{"embedded_redis_named_short", "f_redis_named:Dec 25, 2026", "f_redis_named:Dec 26, 2026", recUTC, nowUTC, false},
		{"embedded_redis_named_full", "f_redis_named:December 25, 2026", "f_redis_named:December 26, 2026", recUTC, nowUTC, false},
		{"embedded_path_hive", "/events/year=2026/month=12/day=25/summary", "/events/year=2026/month=12/day=26/summary", recUTC, nowUTC, false},
		{"embedded_path_hive_hour", "/events/year=2026/month=12/day=25/hour=14/part", "/events/year=2026/month=12/day=26/hour=14/part", recUTC, nowUTC, false},
		{"embedded_query_short_amp", "/api?y=2026&m=12&d=25&fmt=json", "/api?y=2026&m=12&d=26&fmt=json", recUTC, nowUTC, false},
		{"embedded_query_short_amp_hour", "/api?y=2026&m=12&d=25&h=14&fmt=json", "/api?y=2026&m=12&d=26&h=14&fmt=json", recUTC, nowUTC, false},
	}

	for _, tc := range posCases {
		t.Run(tc.name, func(t *testing.T) {
			if !SameClockDistanceAcrossZones(tc.rec, tc.recAt, tc.live, tc.now) {
				t.Fatalf("SameClockDistanceAcrossZones(%q, %q) = false, want true", tc.rec, tc.live)
			}
			if tc.checkSameDist {
				if !SameClockDistance(tc.rec, tc.live, optsUTC) {
					t.Fatalf("SameClockDistance(%q, %q) = false, want true", tc.rec, tc.live)
				}
			}
		})
	}

	// "Only the other one is there" (wrong distance MUST be false in every helper!).
	wrongDistCases := []struct {
		name string
		rec  string
		live string
	}{
		{"hive_recorded_yesterday_asked_today", "year=2026/month=12/day=24", "year=2026/month=12/day=26"},
		{"hive_recorded_today_asked_tomorrow", "year=2026/month=12/day=25", "year=2026/month=12/day=27"},
		{"hive_recorded_hour13_asked_hour14", "year=2026/month=12/day=25/hour=13", "year=2026/month=12/day=26/hour=14"},
		{"short_amp_recorded_yesterday_asked_today", "y=2026&m=12&d=24", "y=2026&m=12&d=26"},
		{"named_short_recorded_yesterday_asked_today", "Dec 24, 2026", "Dec 26, 2026"},
		{"named_full_recorded_yesterday_asked_today", "December 24, 2026", "December 26, 2026"},
		{"embedded_redis_hive_wrong_day", "f_redis_hive:year=2026/month=12/day=24", "f_redis_hive:year=2026/month=12/day=26"},
		{"embedded_path_hive_wrong_hour", "/events/year=2026/month=12/day=25/hour=13/part", "/events/year=2026/month=12/day=26/hour=14/part"},
		{"embedded_redis_named_wrong_day", "f_redis_named:December 24, 2026", "f_redis_named:December 26, 2026"},
		{"embedded_redis_named_short_wrong_day", "f_redis_named:Dec 24, 2026", "f_redis_named:Dec 26, 2026"},
		{"embedded_path_hive_wrong_day", "/events/year=2026/month=12/day=24/summary", "/events/year=2026/month=12/day=26/summary"},
		{"embedded_query_short_amp_wrong_day", "/api?y=2026&m=12&d=24&fmt=json", "/api?y=2026&m=12&d=26&fmt=json"},
		{"short_amp_h_plus2_wrong_hour", "y=2026&m=12&d=25&h=16", "y=2026&m=12&d=26&h=14"},
		{"short_slash_wrong_day", "y=2026/m=12/d=24", "y=2026/m=12/d=26"},
		{"short_slash_h_wrong_hour", "y=2026/m=12/d=25/h=13", "y=2026/m=12/d=26/h=14"},
		{"hive_amp_wrong_day", "year=2026&month=12&day=24", "year=2026&month=12&day=26"},
		{"hive_amp_hour_wrong_hour", "year=2026&month=12&day=25&hour=13", "year=2026&month=12&day=26&hour=14"},
		{"hive_slash_h_wrong_hour", "year=2026/month=12/day=25/h=13", "year=2026/month=12/day=26/h=14"},
	}

	for _, tc := range wrongDistCases {
		t.Run("wrong_dist_"+tc.name, func(t *testing.T) {
			if MatchTimestamp(tc.rec, tc.live, optsUTC) {
				t.Fatalf("MatchTimestamp(%q, %q) = true, want false", tc.rec, tc.live)
			}
			if SameClockDistance(tc.rec, tc.live, optsUTC) {
				t.Fatalf("SameClockDistance(%q, %q) = true, want false", tc.rec, tc.live)
			}
			if SameClockDistanceAcrossZones(tc.rec, recUTC, tc.live, nowUTC) {
				t.Fatalf("SameClockDistanceAcrossZones(%q, %q) = true, want false", tc.rec, tc.live)
			}
			if v, _, _ := MatchValueVerdict(tc.rec, tc.live, optsUTC); v == VerdictAppMinted {
				t.Fatalf("MatchValueVerdict(%q, %q) = app_minted, want non-app_minted", tc.rec, tc.live)
			}
		})
	}

	// Cross-zone "only the other one is there" wrong-distance cases (NY and IST).
	crossZoneWrong := []struct {
		name  string
		rec   string
		live  string
		recAt time.Time
		now   time.Time
	}{
		{"hive_utc_to_ny_wrong_day", "year=2026/month=12/day=23", "year=2026/month=12/day=26", recUTC, nowNYNext},
		{"named_full_utc_to_ny_wrong_day", "December 23, 2026", "December 26, 2026", recUTC, nowNYNext},
		{"hive_utc_to_ist_wrong_day", "year=2026/month=12/day=24", "year=2026/month=12/day=26", recUTC, nowISTNext},
		{"unpadded_9_to_10_wrong_day", "year=2026/month=5/day=8", "year=2026/month=5/day=10",
			time.Date(2026, 5, 9, 12, 0, 0, 0, time.UTC), time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)},
		{"april_30_to_may_1_wrong_day", "April 29, 2026", "May 1, 2026",
			time.Date(2026, 4, 30, 12, 0, 0, 0, time.UTC), time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)},
	}
	for _, tc := range crossZoneWrong {
		t.Run("cross_zone_wrong_"+tc.name, func(t *testing.T) {
			if SameClockDistanceAcrossZones(tc.rec, tc.recAt, tc.live, tc.now) {
				t.Fatalf("SameClockDistanceAcrossZones(%q, %q) = true, want false", tc.rec, tc.live)
			}
			if SameClockDistance(tc.rec, tc.live, Options{RecordedAt: tc.recAt, Now: tc.now}) {
				t.Fatalf("SameClockDistance(%q, %q) = true, want false", tc.rec, tc.live)
			}
		})
	}
}

func TestExtraDateForms_EmbeddedTemplateVerdict(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 14, 30, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 14, 30, 0, 0, time.UTC)
	opts := Options{RecordedAt: recAt, Now: now}

	cases := []struct {
		name string
		rec  string
		live string
	}{
		{"redis_hive_key", "f_redis_hive_tt:year=2026/month=12/day=25", "f_redis_hive_tt:year=2026/month=12/day=26"},
		{"redis_hive_hour_key", "f_redis_hive_hr:year=2026/month=12/day=25/hour=14", "f_redis_hive_hr:year=2026/month=12/day=26/hour=14"},
		{"url_path_hive", "/f_httppath_hive_tt/year=2026/month=12/day=25", "/f_httppath_hive_tt/year=2026/month=12/day=26"},
		{"query_short_amp", "prefix&y=2026&m=12&d=25&tail=ok", "prefix&y=2026&m=12&d=26&tail=ok"},
		{"redis_named_key", "f_redis_named_tt:Dec 25, 2026", "f_redis_named_tt:Dec 26, 2026"},
		{"redis_named_full_key", "f_redis_named_tt:December 25, 2026", "f_redis_named_tt:December 26, 2026"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, _, reason := MatchValueVerdict(tc.rec, tc.live, opts)
			if v != VerdictUnclear || reason != ReasonSameTemplateDifferentEmbeddedDates {
				t.Fatalf("MatchValueVerdict(%q, %q) = (%v, %q), want (unclear, %q)",
					tc.rec, tc.live, v, reason, ReasonSameTemplateDifferentEmbeddedDates)
			}
		})
	}
}

func TestExtraDateForms_NotADayRejected(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 14, 30, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 14, 30, 0, 0, time.UTC)
	opts := Options{RecordedAt: recAt, Now: now}

	nonDayPairs := []struct {
		name string
		rec  string
		live string
	}{
		// Required explicit non-days:
		{"month_alone", "month=11", "month=12"},
		{"day_alone", "day=25", "day=26"},
		{"year_alone", "year=2025", "year=2026"},
		{"year_month_no_day", "year=2026/month=11", "year=2026/month=12"},
		{"month_day_no_year", "month=12/day=25", "month=12/day=26"},
		{"picture_height_y1080", "y=1080", "y=720"},
		{"picture_size_xy", "x=1920&y=1080", "x=1280&y=720"},
		{"version_dotted", "1.2.3", "1.2.4"},
		{"version_v_prefix", "v2.1.0", "v2.2.0"},
		{"version_year_like", "2026.1.0", "2026.2.0"},
		// Embedded non-days MUST stay VerdictDifferent:
		{"embedded_month_alone", "/reports/month=11", "/reports/month=12"},
		{"embedded_day_alone", "/reports/day=25", "/reports/day=26"},
		{"embedded_y1080", "/img?w=1920&y=1080", "/img?w=1920&y=720"},
		// Malformed / out-of-closed-list / invalid calendar dates:
		{"mixed_sep_slash_amp", "year=2026/month=12&day=25", "year=2026/month=12&day=26"},
		{"mixed_long_short_keys", "year=2026/m=12/day=25", "year=2026/m=12/day=26"},
		{"wrong_sep_colon", "year=2026:month=12:day=25", "year=2026:month=12:day=26"},
		{"extra_minute_segment_changing", "year=2026/month=12/day=25/minute=30", "year=2026/month=12/day=26/minute=31"},
		{"extra_minute_same_day_changing", "year=2026/month=12/day=25/minute=30", "year=2026/month=12/day=25/minute=31"},
		{"extra_minute_with_hour_changing", "year=2026/month=12/day=25/hour=14/minute=30", "year=2026/month=12/day=26/hour=14/minute=31"},
		{"invalid_feb_30_hive", "year=2026/month=02/day=28", "year=2026/month=02/day=30"},
		{"invalid_feb_29_nonleap_hive", "year=2026/month=02/day=28", "year=2026/month=02/day=29"},
		{"invalid_month_13_hive", "year=2026/month=12/day=25", "year=2026/month=13/day=01"},
		{"invalid_hour_24_hive", "year=2026/month=12/day=25/hour=23", "year=2026/month=12/day=26/hour=24"},
		{"invalid_hour_24_both_sides", "year=2026/month=12/day=25/hour=24", "year=2026/month=12/day=26/hour=24"},
		{"invalid_hour_24_with_suffix", "/events/year=2026/month=12/day=25/hour=24/part", "/events/year=2026/month=12/day=26/hour=24/part"},
		{"invalid_hour_trailing_alnum", "year=2026/month=12/day=25/hour=14x", "year=2026/month=12/day=26/hour=14x"},
		{"invalid_hour_023_both_sides", "year=2026/month=12/day=25/hour=023", "year=2026/month=12/day=26/hour=023"},
		{"invalid_path_h24_both_sides", "y=2026/m=12/d=25/h=24", "y=2026/m=12/d=26/h=24"},
		{"invalid_query_h24_both_sides", "y=2026&m=12&d=25&h=24", "y=2026&m=12&d=26&h=24"},
		{"invalid_three_digit_day", "year=2026/month=12/day=025", "year=2026/month=12/day=026"},
		{"named_no_comma", "Dec 25 2026", "Dec 26 2026"},
		{"named_no_day", "Dec 2025", "Dec 2026"},
		{"named_no_year", "Dec 25", "Dec 26"},
		{"named_feb_30", "Feb 28, 2026", "Feb 30, 2026"},
		{"named_mixed_case_month", "dEc 25, 2026", "dEc 26, 2026"},
		{"cross_form_hive_vs_named", "year=2026/month=12/day=25", "Dec 26, 2026"},
		{"cross_form_long_vs_short", "year=2026/month=12/day=25", "y=2026/m=12/d=26"},
		{"cross_form_slash_vs_amp", "year=2026/month=12/day=25", "year=2026&month=12&day=26"},
		{"cross_form_day_vs_hour", "year=2026/month=12/day=25", "year=2026/month=12/day=26/hour=14"},
		{"cross_form_abbrev_vs_full", "Dec 25, 2026", "December 26, 2026"},
		// Embedded cross-form mismatches MUST NOT mask to the same template:
		{"embedded_cross_long_vs_short", "/p/year=2026/month=12/day=25", "/p/y=2026/m=12/d=26"},
		{"embedded_cross_slash_vs_amp", "/p/year=2026/month=12/day=25", "/p/year=2026&month=12&day=26"},
		{"embedded_cross_day_vs_hour", "/p/year=2026/month=12/day=25", "/p/year=2026/month=12/day=26/hour=14"},
		{"embedded_cross_h_vs_hour", "/p/year=2026/month=12/day=25/h=14", "/p/year=2026/month=12/day=26/hour=14"},
	}

	for _, tc := range nonDayPairs {
		t.Run(tc.name, func(t *testing.T) {
			if MatchTimestamp(tc.rec, tc.live, opts) {
				t.Fatalf("MatchTimestamp(%q, %q) = true, want false", tc.rec, tc.live)
			}
			if SameClockDistance(tc.rec, tc.live, opts) {
				t.Fatalf("SameClockDistance(%q, %q) = true, want false", tc.rec, tc.live)
			}
			if SameClockDistanceAcrossZones(tc.rec, recAt, tc.live, now) {
				t.Fatalf("SameClockDistanceAcrossZones(%q, %q) = true, want false", tc.rec, tc.live)
			}
			if looksLikeTimestampPair(tc.rec, tc.live) {
				t.Fatalf("looksLikeTimestampPair(%q, %q) = true, want false", tc.rec, tc.live)
			}
			if isBothTodayPlainDatePair(tc.rec, tc.live, opts) {
				t.Fatalf("isBothTodayPlainDatePair(%q, %q) = true, want false", tc.rec, tc.live)
			}
			v, _, reason := MatchValueVerdict(tc.rec, tc.live, opts)
			if v == VerdictAppMinted || reason == ReasonSameTemplateDifferentEmbeddedDates || reason == "unrecognized date or time value" {
				t.Fatalf("MatchValueVerdict(%q, %q) = (%v, %q), must not recognize as date", tc.rec, tc.live, v, reason)
			}
			// If a non-day came from outside (KnownSet), MatchValueVerdict must stay VerdictDifferent.
			knownOpts := opts
			knownOpts.IsKnownValue = func(s string) bool { return s == tc.rec || s == tc.live }
			kv, _, kReason := MatchValueVerdict(tc.rec, tc.live, knownOpts)
			if kv != VerdictDifferent {
				t.Fatalf("known non-day MatchValueVerdict(%q, %q) = (%v, %q), want different", tc.rec, tc.live, kv, kReason)
			}
		})
	}
}

func TestExtraDateForms_KnownSetSkipsDateFormsNotNonDays(t *testing.T) {
	// Tomorrow/today dates in recorded mocks must NOT pollute KnownSet so
	// today on replay can match yesterday's today mock even when yesterday's
	// tomorrow mock carried today's date string.
	skipped := []string{
		"year=2026/month=12/day=26",
		"year=2026/month=5/day=7",
		"year=2026&month=12&day=26",
		"y=2026/m=12/d=26",
		"y=2026&m=5&d=7",
		"year=2026/month=12/day=26/hour=14",
		"y=2026&m=12&d=26&h=9",
		"Dec 26, 2026",
		"December 26, 2026",
		"May 5, 2026",
	}
	for _, s := range skipped {
		if !isKnownSetSkippedDate(s) {
			t.Fatalf("isKnownSetSkippedDate(%q) = false, want true", s)
		}
	}

	notSkipped := []string{
		"month=12",
		"day=26",
		"y=1080",
		"1.2.3",
		"v2.1.0",
		"year=2026/month=12",
		"Dec 26 2026",
		"Feb 30, 2026",
	}
	for _, s := range notSkipped {
		if isKnownSetSkippedDate(s) {
			t.Fatalf("isKnownSetSkippedDate(%q) = true, want false", s)
		}
	}

	// Both-today known-value downgrade works identically to ISO dates.
	recAt := time.Date(2026, 12, 25, 14, 30, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 14, 30, 0, 0, time.UTC)
	knownOpts := Options{
		RecordedAt: recAt,
		Now:        now,
		IsKnownValue: func(v string) bool {
			return v == "year=2026/month=12/day=26" || v == "December 26, 2026"
		},
	}
	for _, pair := range [][2]string{
		{"year=2026/month=12/day=25", "year=2026/month=12/day=26"},
		{"December 25, 2026", "December 26, 2026"},
	} {
		v, _, _ := MatchValueVerdict(pair[0], pair[1], knownOpts)
		if v != VerdictUnclear {
			t.Fatalf("known both-today MatchValueVerdict(%q, %q) = %v, want unclear", pair[0], pair[1], v)
		}
	}
}

func TestExtraDateForms_BoundariesAndExistingGuards(t *testing.T) {
	// Leap day valid (2024), non-leap day invalid (2026).
	recLeap := time.Date(2024, 2, 28, 12, 0, 0, 0, time.UTC)
	nowLeap := time.Date(2024, 2, 29, 12, 0, 0, 0, time.UTC)
	optsLeap := Options{RecordedAt: recLeap, Now: nowLeap}
	for _, pair := range [][2]string{
		{"year=2024/month=2/day=28", "year=2024/month=2/day=29"},
		{"y=2024&m=02&d=28&h=0", "y=2024&m=02&d=29&h=0"},
		{"Feb 28, 2024", "Feb 29, 2024"},
		{"February 28, 2024", "February 29, 2024"},
	} {
		if !SameClockDistance(pair[0], pair[1], optsLeap) {
			t.Fatalf("leap day SameClockDistance(%q, %q) = false, want true", pair[0], pair[1])
		}
	}

	// Hour boundaries 0, 00, 23 valid.
	recH0 := time.Date(2026, 12, 25, 0, 10, 0, 0, time.UTC)
	nowH0 := time.Date(2026, 12, 26, 0, 10, 0, 0, time.UTC)
	if !MatchTimestamp("year=2026/month=12/day=25/hour=0", "year=2026/month=12/day=26/hour=0", Options{RecordedAt: recH0, Now: nowH0}) {
		t.Fatal("hour=0 boundary should match")
	}
	recH23 := time.Date(2026, 12, 25, 23, 10, 0, 0, time.UTC)
	nowH23 := time.Date(2026, 12, 26, 23, 10, 0, 0, time.UTC)
	if !MatchTimestamp("y=2026&m=12&d=25&h=23", "y=2026&m=12&d=26&h=23", Options{RecordedAt: recH23, Now: nowH23}) {
		t.Fatal("h=23 boundary should match")
	}

	// Picture height after date query (&h=1080): constant height keeps date
	// template; changed height (&h=1080 -> &h=720) must NOT match!
	recAt := time.Date(2026, 12, 25, 14, 30, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 14, 30, 0, 0, time.UTC)
	opts := Options{RecordedAt: recAt, Now: now}
	if !SameClockDistanceAcrossZones("/img?y=2026&m=12&d=25&h=1080", recAt, "/img?y=2026&m=12&d=26&h=1080", now) {
		t.Fatal("date with constant picture height &h=1080 should match")
	}
	if SameClockDistanceAcrossZones("/img?y=2026&m=12&d=25&h=1080", recAt, "/img?y=2026&m=12&d=26&h=720", now) {
		t.Fatal("date with changed picture height &h=1080 -> &h=720 must NOT match")
	}
	if v, _, reason := MatchValueVerdict("/img?y=2026&m=12&d=25&h=1080", "/img?y=2026&m=12&d=26&h=720", opts); v == VerdictAppMinted || reason == ReasonSameTemplateDifferentEmbeddedDates {
		t.Fatalf("changed picture height verdict = (%v, %q), must not treat height diff as date template", v, reason)
	}

	// Zero RecordedAt: MatchTimestamp refuses; MatchValueVerdict reports missing request time for valid dates only.
	zeroOpts := Options{}
	if MatchTimestamp("year=2026/month=12/day=25", "year=2026/month=12/day=26", zeroOpts) {
		t.Fatal("MatchTimestamp with zero RecordedAt must return false")
	}
	if v, _, reason := MatchValueVerdict("year=2026/month=12/day=25", "year=2026/month=12/day=26", zeroOpts); v != VerdictUnclear || reason != "recording has no request time" {
		t.Fatalf("zero RecordedAt valid date = (%v, %q), want (unclear, recording has no request time)", v, reason)
	}
	if _, _, reason := MatchValueVerdict("month=11", "month=12", zeroOpts); reason == "recording has no request time" {
		t.Fatalf("zero RecordedAt non-day must not report missing request time, got %q", reason)
	}

	// Existing WasAnsweredBefore & IsKnownDate guards apply automatically.
	ansOpts := Options{
		RecordedAt: recAt,
		Now:        now,
		WasAnsweredBefore: func(v string, _ time.Time) bool {
			return v == "year=2026/month=12/day=25" || v == "year=2026/month=12/day=26"
		},
	}
	if v, _, _ := MatchValueVerdict("year=2026/month=12/day=25", "year=2026/month=12/day=26", ansOpts); v != VerdictUnclear {
		t.Fatalf("WasAnsweredBefore should downgrade to unclear, got %v", v)
	}
	if SameClockDistance("year=2026/month=12/day=25", "year=2026/month=12/day=26", ansOpts) {
		t.Fatal("WasAnsweredBefore must refuse SameClockDistance")
	}
	knownDateOpts := Options{
		RecordedAt:  recAt,
		Now:         now,
		IsKnownDate: func(v string) bool { return v == "December 26, 2026" },
	}
	if SameClockDistance("December 25, 2026", "December 26, 2026", knownDateOpts) {
		t.Fatal("IsKnownDate must refuse SameClockDistance")
	}

	// Same non-UTC zone on both sides: wrong hour or wrong day must stay refused.
	nyLoc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load NY loc: %v", err)
	}
	recNY := time.Date(2026, 12, 25, 19, 30, 0, 0, nyLoc)
	nowNY := time.Date(2026, 12, 26, 19, 30, 0, 0, nyLoc)
	if !SameClockDistanceAcrossZones("year=2026/month=12/day=25", recNY, "year=2026/month=12/day=26", nowNY) {
		t.Fatal("same-zone NY today->today should match")
	}
	if SameClockDistanceAcrossZones("year=2026/month=12/day=24", recNY, "year=2026/month=12/day=26", nowNY) {
		t.Fatal("same-zone NY yesterday->today must NOT match")
	}
	if SameClockDistanceAcrossZones("year=2026/month=12/day=25/hour=18", recNY, "year=2026/month=12/day=26/hour=19", nowNY) {
		t.Fatal("same-zone NY -1h -> 0h must NOT match")
	}

	// Partial calendar folders (day=, month=, year=, year=/month=) and picture
	// dimensions (y=1080) are NOT recognized as dates, and MUST stay
	// VerdictUnclear (never hard-refused as VerdictDifferent) so URL/path
	// segment judges (HTTP, generic) that split Hive URLs on '/' continue to
	// serve them on later replay days.
	for _, pair := range [][2]string{
		{"y=1080", "y=720"},
		{"day=25", "day=26"},
		{"month=11", "month=12"},
		{"year=2025", "year=2026"},
		{"year=2026/month=11", "year=2026/month=12"},
		{"month=11/day=25", "month=12/day=26"},
		{"x=1920&y=1080", "x=1280&y=720"},
		{"w=1920&h=1080", "w=1280&h=720"},
	} {
		v, _, reason := MatchValueVerdict(pair[0], pair[1], opts)
		if v != VerdictUnclear {
			t.Fatalf("MatchValueVerdict(%q, %q) = (%v, %q), want unclear", pair[0], pair[1], v, reason)
		}
	}

	// Dynamic key=number tokens outside the closed non-day fragment list MUST
	// stay VerdictUnclear (never falsely hard-refused as VerdictDifferent).
	for _, pair := range [][2]string{
		{"hour=14", "hour=15"},
		{"h=14", "h=15"},
		{"seq=1", "seq=2"},
		{"attempt=1", "attempt=2"},
		{"retry=1", "retry=2"},
		{"ttl=59", "ttl=58"},
		{"expires_in=3599", "expires_in=3598"},
		{"backoff=100", "backoff=120"},
		{"wait=10", "wait=12"},
		{"order=1001", "order=1002"},
		{"offset=10", "offset=20"},
		{"count=5", "count=6"},
		{"v=1", "v=2"},
		{"port=54321", "port=54322"},
		{"score=0.91", "score=0.92"},
	} {
		v, _, reason := MatchValueVerdict(pair[0], pair[1], opts)
		if v != VerdictUnclear {
			t.Fatalf("dynamic kv MatchValueVerdict(%q, %q) = (%v, %q), want unclear", pair[0], pair[1], v, reason)
		}
	}

	// End-to-end KnownSet text extraction: recorded answers with partitioned
	// and English-month dates MUST NOT poison FromOutside with split fragments
	// ("2026/month", "12/day", "26/hour", "2026/m") and MUST populate
	// answerDates (IsAnswerDate).
	ks := NewKnownSet()
	ks.AddAnswerTokensFromText(`{"next":"year=2026/month=12/day=26/hour=14","k":"f_redis:year=2026/month=12/day=26","s":"y=2026/m=12/d=26","d":"December 26, 2026","n":"f_redis:Dec 26, 2026"}`)
	ks.Freeze()
	for _, poison := range []string{
		"2026/month", "12/day", "26/hour", "2026/m",
		"year=2026/month=12/day=26/hour=14",
		"year=2026/month=12/day=26",
		"y=2026/m=12/d=26",
		"December 26, 2026",
		"Dec 26, 2026",
	} {
		if ks.FromOutside(poison) {
			t.Fatalf("KnownSet.FromOutside(%q) = true, want false", poison)
		}
	}
	for _, ansDate := range []string{
		"year=2026/month=12/day=26/hour=14",
		"year=2026/month=12/day=26",
		"y=2026/m=12/d=26",
		"December 26, 2026",
		"Dec 26, 2026",
	} {
		if !ks.IsAnswerDate(ansDate) {
			t.Fatalf("KnownSet.IsAnswerDate(%q) = false, want true", ansDate)
		}
	}
	ksOpts := Options{
		RecordedAt:   recAt,
		Now:          now,
		IsKnownValue: ks.FromOutside,
		IsKnownDate:  ks.IsAnswerDate,
	}
	if v, _, reason := MatchValueVerdict("year=2026/month=12/day=25/hour=01", "year=2026/month=12/day=26/hour=01", ksOpts); v != VerdictUnclear {
		t.Fatalf("non-poisoned -13h partition MatchValueVerdict = (%v, %q), want unclear", v, reason)
	}
	if !SameClockDistance("year=2026/month=12/day=25/hour=01", "year=2026/month=12/day=26/hour=01", ksOpts) {
		t.Fatal("non-poisoned -13h partition SameClockDistance = false, want true")
	}

	// Known today / current-hour extra date forms embedded in wrappers MUST
	// downgrade to VerdictUnclear (matching ISO and YYYYMMDDHH parity).
	knownWrapOpts := Options{
		RecordedAt: recAt,
		Now:        now,
		IsKnownValue: func(s string) bool {
			return s == "year=2026/month=12/day=26" ||
				s == "Dec 26, 2026" ||
				s == "year=2026/month=12/day=26/hour=14"
		},
	}
	for _, pair := range [][2]string{
		{"job-1001:year=2026/month=12/day=25", "job-1002:year=2026/month=12/day=26"},
		{"job-1001:Dec 25, 2026", "job-1002:Dec 26, 2026"},
		{"year=2026/month=12/day=25/hour=14", "year=2026/month=12/day=26/hour=14"},
		{"job-1001:year=2026/month=12/day=25/hour=14", "job-1002:year=2026/month=12/day=26/hour=14"},
	} {
		v, _, reason := MatchValueVerdict(pair[0], pair[1], knownWrapOpts)
		if v != VerdictUnclear {
			t.Fatalf("wrapped known today MatchValueVerdict(%q, %q) = (%v, %q), want unclear", pair[0], pair[1], v, reason)
		}
	}

	// Weak inbound numeric pair ("25" -> "26") MUST NOT hijack slash-partitioned
	// dates via isCompositeURLOrPathWeakPair.
	weakInbOpts := Options{
		RecordedAt: recAt,
		Now:        now,
		IsInboundPair: func(rec, live string) bool {
			return rec == "25" && live == "26"
		},
	}
	if v, k, reason := MatchValueVerdict("year=2026/month=12/day=25", "year=2026/month=12/day=26", weakInbOpts); v != VerdictAppMinted || k != KindTimestamp {
		t.Fatalf("weak inbound pair hijacked slash partition: got (%v, %v, %q), want (app_minted, timestamp)", v, k, reason)
	}
	// Far future (+10d, +11d crossing year boundary into January single-digit
	// month/day) must match exact distance for all closed-list forms.
	for _, pair := range [][2]string{
		{"year=2027/month=01/day=04", "year=2027/month=01/day=05"},
		{"year=2027/month=1/day=4", "year=2027/month=1/day=5"},
		{"year=2027&month=01&day=04", "year=2027&month=01&day=05"},
		{"year=2027&month=1&day=4", "year=2027&month=1&day=5"},
		{"y=2027/m=01/d=04", "y=2027/m=01/d=05"},
		{"y=2027/m=1/d=4", "y=2027/m=1/d=5"},
		{"y=2027&m=01&d=04", "y=2027&m=01&d=05"},
		{"y=2027&m=1&d=4", "y=2027&m=1&d=5"},
		{"Jan 4, 2027", "Jan 5, 2027"},
		{"January 4, 2027", "January 5, 2027"},
	} {
		if !SameClockDistance(pair[0], pair[1], opts) {
			t.Fatalf("far +10d SameClockDistance(%q, %q) = false, want true", pair[0], pair[1])
		}
		if !SameClockDistanceAcrossZones(pair[0], recAt, pair[1], now) {
			t.Fatalf("far +10d SameClockDistanceAcrossZones(%q, %q) = false, want true", pair[0], pair[1])
		}
	}
}
