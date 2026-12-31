package dynamicval

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestClockUnits_WeekdayHourMinute(t *testing.T) {
	// 2026-12-25 is Friday; 2026-12-26 is Saturday.
	fri1415 := time.Date(2026, 12, 25, 14, 15, 0, 0, time.UTC)
	sat1642 := time.Date(2026, 12, 26, 16, 42, 0, 0, time.UTC)
	thu1000 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	fri1000 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	sun0905 := time.Date(2026, 12, 27, 9, 5, 0, 0, time.UTC)
	mon1442 := time.Date(2026, 12, 28, 14, 42, 0, 0, time.UTC)
	wed2300 := time.Date(2026, 12, 23, 23, 0, 0, 0, time.UTC)
	thu0059 := time.Date(2026, 12, 24, 0, 59, 0, 0, time.UTC)

	t.Run("weekday_words_positive", func(t *testing.T) {
		cases := []struct {
			name  string
			field string
			rec   string
			live  string
			recAt time.Time
			now   time.Time
		}{
			{"upper_empty_field", "", "FRIDAY", "SATURDAY", fri1415, sat1642},
			{"upper_day_of_week", "day_of_week", "FRIDAY", "SATURDAY", fri1415, sat1642},
			{"upper_qualified_col", "t.day_of_week", "FRIDAY", "SATURDAY", fri1415, sat1642},
			{"upper_generic_field", "schedule", "FRIDAY", "SATURDAY", fri1415, sat1642},
			{"title_full", "", "Friday", "Saturday", fri1415, sat1642},
			{"lower_full", "weekday", "friday", "saturday", fri1415, sat1642},
			{"upper_short", "", "FRI", "SAT", fri1415, sat1642},
			{"title_short", "dow", "Fri", "Sat", fri1415, sat1642},
			{"lower_short", "", "fri", "sat", fri1415, sat1642},
			{"thu_fri_title", "", "Thursday", "Friday", thu1000, fri1000},
			{"thu_fri_short", "", "Thu", "Fri", thu1000, fri1000},
			{"sun_mon_upper", "", "SUNDAY", "MONDAY", sun0905, mon1442},
			{"sun_mon_short", "", "Sun", "Mon", sun0905, mon1442},
			{"wed_thu_short", "", "Wed", "Thu", wed2300, thu0059},
			{"mon_tue_upper", "", "MON", "TUE", mon1442, mon1442.Add(24 * time.Hour)},
			{"mon_tue_title", "", "Monday", "Tuesday", mon1442, mon1442.Add(24 * time.Hour)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				opts := Options{RecordedAt: tc.recAt, Now: tc.now}
				v, k, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
				require.Equal(t, VerdictUnclear, v, "field=%q %q->%q msg=%q", tc.field, tc.rec, tc.live, msg)
				require.Equal(t, KindNone, k)
				_, legacyOK := MatchFieldValue(tc.field, tc.rec, tc.live, opts)
				require.False(t, legacyOK)
				optsWithField := opts
				optsWithField.FieldName = tc.field
				// Weekday names participate in SameClockDistance so parallel
				// today/tomorrow queries match their own clock distance.
				require.True(t, SameClockDistance(tc.rec, tc.live, optsWithField))
			})
		}
	})

	t.Run("weekday_numbers_positive", func(t *testing.T) {
		fields := []string{
			"weekday", "day_of_week", "created_day_of_week", "dayofweek", "dayOfWeek", "day-of-week",
			"dayOfWeekIso", "day_of_week_iso", "day",
			"dow", "isodow", "iso_dow", "wday", "tm_wday", "week_day", "order_week_day", "weekDay",
			"extract_dow", "extract_isodow", "t.day_of_week", "stats:day_of_week",
			"weekday_no", "weekday_number", "day_of_week_num", "dow_idx",
			"EXTRACT(DOW FROM created_at)",
			"(EXTRACT(DOW FROM created_at))",
			"extract(isodow from o.created_at)",
			"DATE_PART('dow', created_at)",
			"DATE_PART('isodow', o.ts)",
			"DAYOFWEEK(created_at)",
			"WEEKDAY(o.created_at)",
		}
		for _, field := range fields {
			opts := Options{RecordedAt: fri1415, Now: sat1642}
			v, k, msg := MatchFieldValueVerdict(field, "5", "6", opts)
			require.Equal(t, VerdictUnclear, v, "field=%q 5->6 msg=%q", field, msg)
			require.Equal(t, KindNone, k)
			opts.FieldName = field
			require.True(t, SameClockDistance("5", "6", opts), "SameClockDistance must accept weekday field=%q", field)
		}

		conventions := []struct {
			name  string
			rec   string
			live  string
			recAt time.Time
			now   time.Time
		}{
			{"fri_sat_sun0_or_iso1", "5", "6", fri1415, sat1642},
			{"fri_sat_padded", "05", "06", fri1415, sat1642},
			{"fri_sat_mon0", "4", "5", fri1415, sat1642},
			{"fri_sat_sun1", "6", "7", fri1415, sat1642},
			{"sun_mon_sun0", "0", "1", sun0905, mon1442},
			{"sun_mon_mon0", "6", "0", sun0905, mon1442},
			{"sun_mon_iso1", "7", "1", sun0905, mon1442},
			{"sun_mon_sun1", "1", "2", sun0905, mon1442},
			{"thu_fri_sun0_or_iso1", "4", "5", thu1000, fri1000},
			{"thu_fri_mon0", "3", "4", thu1000, fri1000},
			{"thu_fri_sun1", "5", "6", thu1000, fri1000},
		}
		for _, tc := range conventions {
			t.Run(tc.name, func(t *testing.T) {
				v, _, msg := MatchFieldValueVerdict("day_of_week", tc.rec, tc.live, Options{RecordedAt: tc.recAt, Now: tc.now})
				require.Equal(t, VerdictUnclear, v, "%s (%s->%s) msg=%q", tc.name, tc.rec, tc.live, msg)
			})
		}
	})

	t.Run("hour_numbers_positive", func(t *testing.T) {
		fields := []string{
			"hour", "hr", "hour_of_day", "created_hour_of_day", "event_hour_of_day",
			"hr_of_day", "created_hr_of_day", "utc_hr_of_day",
			"hourOfDay", "hourofday", "hour_start", "hour_utc",
			"utc_hour", "local_hour", "created_hour", "event_hour",
			"extract_hour", "current_hour", "clock_hour", "report_hour",
			"hour_bucket", "hour_slot", "hour_no", "hour_number", "hour_num",
			"t.hour", "hourly_stats.hour", "stats:hour", "utc_hr", "created_hr",
			"EXTRACT(HOUR FROM created_at)",
			"(EXTRACT(HOUR FROM created_at))",
			"extract(hour from o.created_at)",
			"DATE_PART('hour', created_at)",
			"HOUR(o.created_at)",
			"(HOUR(created_at))",
		}
		for _, field := range fields {
			opts := Options{RecordedAt: fri1415, Now: sat1642}
			v, k, msg := MatchFieldValueVerdict(field, "14", "16", opts)
			require.Equal(t, VerdictUnclear, v, "field=%q 14->16 msg=%q", field, msg)
			require.Equal(t, KindNone, k)
			opts.FieldName = field
			require.True(t, SameClockDistance("14", "16", opts), "SameClockDistance must accept hour field=%q", field)
		}

		// Zero-padded and unpadded hours, including midnight wrap.
		for _, tc := range []struct {
			name  string
			rec   string
			live  string
			recAt time.Time
			now   time.Time
		}{
			{"padded_09_14", "09", "14", sun0905, mon1442},
			{"unpadded_9_14", "9", "14", sun0905, mon1442},
			{"midnight_23_00", "23", "00", wed2300, thu0059},
			{"midnight_23_0", "23", "0", wed2300, thu0059},
		} {
			t.Run(tc.name, func(t *testing.T) {
				v, _, msg := MatchFieldValueVerdict("hour", tc.rec, tc.live, Options{RecordedAt: tc.recAt, Now: tc.now})
				require.Equal(t, VerdictUnclear, v, "%s msg=%q", tc.name, msg)
			})
		}
	})

	t.Run("minute_numbers_positive", func(t *testing.T) {
		fields := []string{
			"minute", "minute_of_hour", "minuteOfHour", "minuteofhour",
			"clock_minute", "event_minute", "created_minute", "extract_minute",
			"current_minute", "utc_minute", "local_minute", "minute_bucket",
			"minute_no", "minute_number", "t.minute", "stats:minute",
			"EXTRACT(MINUTE FROM created_at)",
			"(EXTRACT(MINUTE FROM created_at))",
			"DATE_PART('minute', o.ts)",
			"MINUTE(created_at)",
			"(MINUTE(created_at))",
		}
		for _, field := range fields {
			opts := Options{RecordedAt: fri1415, Now: sat1642}
			v, k, msg := MatchFieldValueVerdict(field, "15", "42", opts)
			require.Equal(t, VerdictUnclear, v, "field=%q 15->42 msg=%q", field, msg)
			require.Equal(t, KindNone, k)
			opts.FieldName = field
			require.False(t, SameClockDistance("15", "42", opts), "SameClockDistance must exclude minute field=%q", field)
		}

		for _, tc := range []struct {
			name  string
			rec   string
			live  string
			recAt time.Time
			now   time.Time
		}{
			{"padded_05_42", "05", "42", sun0905, mon1442},
			{"unpadded_5_42", "5", "42", sun0905, mon1442},
			{"wrap_00_59", "00", "59", wed2300, thu0059},
			{"wrap_0_59", "0", "59", wed2300, thu0059},
		} {
			t.Run(tc.name, func(t *testing.T) {
				v, _, msg := MatchFieldValueVerdict("minute", tc.rec, tc.live, Options{RecordedAt: tc.recAt, Now: tc.now})
				require.Equal(t, VerdictUnclear, v, "%s msg=%q", tc.name, msg)
			})
		}
	})

	t.Run("one_common_zone_ist_and_la_cross_midnight", func(t *testing.T) {
		// IST (+05:30): 2026-12-25T20:15:00Z -> Sat 2026-12-26 01:45 IST,
		//               2026-12-26T20:42:00Z -> Sun 2026-12-27 02:12 IST.
		recIST := time.Date(2026, 12, 25, 20, 15, 0, 0, time.UTC)
		nowIST := time.Date(2026, 12, 26, 20, 42, 0, 0, time.UTC)
		optsIST := Options{RecordedAt: recIST, Now: nowIST}
		for _, tc := range []struct{ field, rec, live string }{
			{"", "SATURDAY", "SUNDAY"},
			{"day_of_week", "6", "0"},
			{"isodow", "6", "7"},
			{"hour", "1", "2"},
			{"hour", "01", "02"},
			{"minute", "45", "12"},
		} {
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, optsIST)
			require.Equal(t, VerdictUnclear, v, "IST field=%q %q->%q msg=%q", tc.field, tc.rec, tc.live, msg)
		}

		// LA (-08:00): 2026-12-26T02:10:00Z -> Fri 2026-12-25 18:10 PST,
		//              2026-12-27T04:25:00Z -> Sat 2026-12-26 20:25 PST.
		recLA := time.Date(2026, 12, 26, 2, 10, 0, 0, time.UTC)
		nowLA := time.Date(2026, 12, 27, 4, 25, 0, 0, time.UTC)
		optsLA := Options{RecordedAt: recLA, Now: nowLA}
		for _, tc := range []struct{ field, rec, live string }{
			{"", "FRIDAY", "SATURDAY"},
			{"day_of_week", "5", "6"},
			{"hour", "18", "20"},
			{"minute", "10", "25"},
		} {
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, optsLA)
			require.Equal(t, VerdictUnclear, v, "LA field=%q %q->%q msg=%q", tc.field, tc.rec, tc.live, msg)
		}
	})

	t.Run("known_value_and_incomplete_index_like_month", func(t *testing.T) {
		ks := NewKnownSet()
		resp := NewKnownSet()
		resp.AddAnswerScalar("FRIDAY")
		resp.AddAnswerScalar("DECEMBER")
		ks.MergeMockOriginAtStream(nil, resp, fri1415.Add(-time.Second).UnixNano(), fri1415.UnixNano(), false)
		ks.Freeze()

		// Full English weekday names mirror English month names in KnownSet:
		// skipped from FromOutside/InRecordedSet and routed to answerDates.
		require.False(t, ks.FromOutside("FRIDAY"))
		require.False(t, ks.InRecordedSet("FRIDAY"))
		require.True(t, ks.IsAnswerDate("FRIDAY"))
		require.False(t, ks.FromOutside("DECEMBER"))
		require.True(t, ks.IsAnswerDate("DECEMBER"))

		optsKS := Options{
			RecordedAt:           fri1415,
			Now:                  sat1642,
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
			IsKnownDate:          ks.IsAnswerDate,
			WasAnsweredBefore:    ks.AnsweredBefore,
		}
		vPathWD, _, msgPathWD := MatchValueVerdict("/api/v1/FRIDAY/metrics", "/api/v1/SATURDAY/metrics", optsKS)
		require.Equal(t, VerdictUnclear, vPathWD, "msg=%q", msgPathWD)
		vPathMo, _, msgPathMo := MatchValueVerdict("/api/v1/DECEMBER/metrics", "/api/v1/JANUARY/metrics", Options{
			RecordedAt:           thu1000,
			Now:                  time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC),
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
			IsKnownDate:          ks.IsAnswerDate,
			WasAnsweredBefore:    ks.AnsweredBefore,
		})
		require.Equal(t, VerdictUnclear, vPathMo, "msg=%q", msgPathMo)

		// Exercise known short numeric tokens ("5", "14", "15") and "FRIDAY"
		// via a custom IsKnownValue callback since AddAnswerScalar drops <6 bytes.
		knownTokens := map[string]bool{"FRIDAY": true, "5": true, "14": true, "15": true}
		opts := Options{
			RecordedAt:           fri1415,
			Now:                  sat1642,
			IsKnownValue:         func(s string) bool { return knownTokens[s] },
			IsKnownRecordedValue: func(s string) bool { return knownTokens[s] },
		}
		for _, tc := range []struct{ field, rec, live string }{
			{"day_of_week", "FRIDAY", "SATURDAY"},
			{"day_of_week", "5", "6"},
			{"hour", "14", "16"},
			{"minute", "15", "42"},
		} {
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
			require.Equal(t, VerdictUnclear, v, "known clock match field=%q %q->%q msg=%q", tc.field, tc.rec, tc.live, msg)

			incOpts := opts
			incOpts.IndexIncomplete = true
			vInc, _, msgInc := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, incOpts)
			require.Equal(t, VerdictUnclear, vInc, "incomplete clock match field=%q %q->%q msg=%q", tc.field, tc.rec, tc.live, msgInc)

			// Weekday and hour participate in SameClockDistance; minute stays excluded.
			optsSCD := opts
			optsSCD.FieldName = tc.field
			optsSCD.IsKnownValue = nil
			if tc.field == "minute" {
				require.False(t, SameClockDistance(tc.rec, tc.live, optsSCD))
			} else {
				require.True(t, SameClockDistance(tc.rec, tc.live, optsSCD))
			}
		}

		// Legacy calendar units still satisfy SameClockDistance (e.g. English months).
		require.True(t, SameClockDistance("December", "January", Options{
			RecordedAt: thu1000,
			Now:        time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC),
		}))

		// Non-clock values stay VerdictDifferent even with IndexIncomplete.
		incOpts := Options{RecordedAt: fri1415, Now: sat1642, IndexIncomplete: true}
		vBadWD, _, _ := MatchFieldValueVerdict("day_of_week", "MONDAY", "TUESDAY", incOpts)
		require.Equal(t, VerdictDifferent, vBadWD)
		vBadHr, _, _ := MatchFieldValueVerdict("hour", "08", "09", incOpts)
		require.Equal(t, VerdictDifferent, vBadHr)
	})

	t.Run("legacy_calendar_monotonicity_preserved", func(t *testing.T) {
		dec24 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		jan02 := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
		cases := []struct {
			name  string
			field string
			rec   string
			live  string
			recAt time.Time
			now   time.Time
			want  Verdict
		}{
			{"requests_per_hour_compact_date_hour_current", "requests_per_hour", "2026122514", "2026122616", fri1415, sat1642, VerdictAppMinted},
			{"requests_per_hour_compact_date_hour_offset", "requests_per_hour", "2026122314", "2026122416", fri1415, sat1642, VerdictUnclear},
			{"sql_max_month", "MAX(month)", "12", "1", dec24, jan02, VerdictUnclear},
			{"min_day_legacy", "min_day", "25", "26", fri1415, sat1642, VerdictUnclear},
			{"max_day_legacy", "max_day", "25", "26", fri1415, sat1642, VerdictUnclear},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, Options{RecordedAt: tc.recAt, Now: tc.now})
				require.Equal(t, tc.want, v, "%s field=%q %q->%q msg=%q", tc.name, tc.field, tc.rec, tc.live, msg)
			})
		}
	})

	t.Run("nested_json_clock_units", func(t *testing.T) {
		opts := Options{RecordedAt: fri1415, Now: sat1642}
		vGood, _, msg := MatchValueVerdict(
			`{"store_id":5,"day_of_week":"FRIDAY","hour":14,"minute":15}`,
			`{"store_id":5,"day_of_week":"SATURDAY","hour":16,"minute":42}`,
			opts,
		)
		require.Equal(t, VerdictUnclear, vGood, "msg=%q", msg)

		vBad, _, _ := MatchValueVerdict(
			`{"store_id":5,"day_of_week":"MONDAY","hour":14}`,
			`{"store_id":5,"day_of_week":"TUESDAY","hour":16}`,
			opts,
		)
		require.Equal(t, VerdictDifferent, vBad)
	})

	t.Run("walk_b1_weekday_neighbours_day_col_and_fa1_fa2_fa5", func(t *testing.T) {
		fri0830 := time.Date(2026, 12, 25, 8, 30, 0, 0, time.UTC)
		sat0830 := time.Date(2026, 12, 26, 8, 30, 0, 0, time.UTC)
		sat1415 := time.Date(2026, 12, 26, 14, 15, 0, 0, time.UTC)
		clocks := []struct {
			name  string
			recAt time.Time
			now   time.Time
		}{
			{"0830_utc", fri0830, sat0830},
			{"1415_utc", fri1415, sat1415},
		}
		for _, c := range clocks {
			opts := Options{RecordedAt: c.recAt, Now: c.now, AppZone: time.UTC}
			// Today's weekday (Fri->Sat: 5->6 in Sun=0/Mon=1, 4->5 in Mon=0,
			// 6->7 in Sun=1, FRIDAY->SATURDAY) fits the clock shift.
			vTodayNum, _, msgToday := MatchFieldValueVerdict("day_of_week", "5", "6", opts)
			require.Equal(t, VerdictUnclear, vTodayNum, "%s today 5->6 msg=%q", c.name, msgToday)
			vTodayWord, _, msgTodayW := MatchFieldValueVerdict("day_of_week", "FRIDAY", "SATURDAY", opts)
			require.Equal(t, VerdictUnclear, vTodayWord, "%s today FRI->SAT msg=%q", c.name, msgTodayW)
			// Misfit weekdays (tomorrow 6->0 / SATURDAY->SUNDAY, yesterday
			// THURSDAY->FRIDAY) do not fit Fri->Sat and must refuse.
			vNum, _, msgNum := MatchFieldValueVerdict("day_of_week", "6", "0", opts)
			require.Equal(t, VerdictDifferent, vNum, "%s misfit tomorrow 6->0 msg=%q", c.name, msgNum)
			vWord, _, msgWord := MatchFieldValueVerdict("day_of_week", "SATURDAY", "SUNDAY", opts)
			require.Equal(t, VerdictDifferent, vWord, "%s misfit tomorrow SAT->SUN msg=%q", c.name, msgWord)
			vYestW, _, msgYestW := MatchFieldValueVerdict("day_of_week", "THURSDAY", "FRIDAY", opts)
			require.Equal(t, VerdictDifferent, vYestW, "%s misfit yesterday THU->FRI msg=%q", c.name, msgYestW)

			// Today (5->6) matches SameClockDistance; misfit (6->0, 5->0) does not.
			optsDOW := opts
			optsDOW.FieldName = "day_of_week"
			require.True(t, SameClockDistance("5", "6", optsDOW), "%s today 5->6", c.name)
			require.False(t, SameClockDistance("6", "0", optsDOW), "%s misfit 6->0", c.name)
			require.False(t, SameClockDistance("5", "0", optsDOW), "%s mismatch 5->0", c.name)
			vBadPair, _, _ := MatchFieldValueVerdict("day_of_week", "5", "0", opts)
			require.Equal(t, VerdictDifferent, vBadPair, "%s mismatch 5->0 must refuse", c.name)

			// Run 3: bare column named "day" holding today's weekday (5->6) fits,
			// while misfit weekday (6->0) and explicit day-of-month / business day
			// fields stay VerdictDifferent.
			for _, dayField := range []string{"day", "t.day", "opening_hours.day", "(day)"} {
				vDayToday, _, msgDT := MatchFieldValueVerdict(dayField, "5", "6", opts)
				require.Equal(t, VerdictUnclear, vDayToday, "%s %s 5->6 msg=%q", c.name, dayField, msgDT)
				vDayTom, _, msgDTom := MatchFieldValueVerdict(dayField, "6", "0", opts)
				require.Equal(t, VerdictDifferent, vDayTom, "%s %s misfit 6->0 msg=%q", c.name, dayField, msgDTom)
			}
			optsDay := opts
			optsDay.FieldName = "day"
			require.True(t, SameClockDistance("5", "6", optsDay), "%s day SameClockDistance 5->6", c.name)
			require.False(t, SameClockDistance("6", "0", optsDay), "%s day SameClockDistance misfit 6->0", c.name)
			vDayBad, _, _ := MatchFieldValueVerdict("day", "5", "0", opts)
			require.Equal(t, VerdictDifferent, vDayBad, "%s day 5->0 must refuse", c.name)
			for _, nonBareDay := range []string{
				"min_day", "max_day", "day_of_month", "DAYOFMONTH(created_at)",
				"mday", "billing_day", "due_day", "created_day",
			} {
				vNonBare, _, msgNB := MatchFieldValueVerdict(nonBareDay, "5", "6", opts)
				require.Equal(t, VerdictDifferent, vNonBare, "%s %s 5->6 must refuse (msg=%q)", c.name, nonBareDay, msgNB)
			}
		}

		// Parallel this-hour and next-hour queries replayed 1 hour later.
		opts1h := Options{
			RecordedAt: time.Date(2026, 12, 25, 14, 15, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 25, 15, 15, 0, 0, time.UTC),
			FieldName:  "hour",
		}
		require.True(t, SameClockDistance("14", "15", opts1h))
		require.True(t, SameClockDistance("15", "16", opts1h))
		require.False(t, SameClockDistance("14", "16", opts1h))

		// Floored 5/10/15/30-minute buckets ONLY when the field
		// name says bucket, slot, or window; plain minute / *_minute accepts
		// exact clock minute (+ up to 10s older minute) and refuses stepped diffs.
		optsMin := Options{RecordedAt: fri1415, Now: sat1642}
		for _, field := range []string{"minute_bucket", "minute_slot", "minute_window"} {
			for _, tc := range []struct{ name, rec, live string }{
				{"bucket_5m", "15", "40"},
				{"bucket_10m", "10", "40"},
				{"bucket_15m", "15", "30"},
				{"bucket_30m", "0", "30"},
			} {
				v, _, msg := MatchFieldValueVerdict(field, tc.rec, tc.live, optsMin)
				require.Equal(t, VerdictUnclear, v, "%s %s msg=%q", field, tc.name, msg)
			}
		}
		for _, plainField := range []string{"minute", "created_minute", "minute_of_hour"} {
			for _, tc := range []struct{ name, rec, live string }{
				{"step_5m", "15", "40"},
				{"step_10m", "10", "40"},
				{"step_15m", "15", "30"},
				{"step_30m", "0", "30"},
			} {
				v, _, msg := MatchFieldValueVerdict(plainField, tc.rec, tc.live, optsMin)
				require.Equal(t, VerdictDifferent, v, "%s %s must refuse stepped minute (msg=%q)", plainField, tc.name, msg)
			}
			vExact, _, msgExact := MatchFieldValueVerdict(plainField, "15", "42", optsMin)
			require.Equal(t, VerdictUnclear, vExact, "%s exact clock minute must serve (msg=%q)", plainField, msgExact)
		}
		opts10s := Options{
			RecordedAt: time.Date(2026, 12, 25, 10, 18, 0, 0, time.UTC),
			Now:        sat1642,
		}
		v10s, _, msg10s := MatchFieldValueVerdict("minute", "17", "42", opts10s)
		require.Equal(t, VerdictUnclear, v10s, "10s-older minute msg=%q", msg10s)
		opts15s := Options{
			RecordedAt: time.Date(2026, 12, 25, 10, 18, 15, 0, time.UTC),
			Now:        sat1642,
		}
		v15s, _, _ := MatchFieldValueVerdict("minute", "17", "42", opts15s)
		require.Equal(t, VerdictDifferent, v15s, "15s-older minute must stay Different")

		// FA2: weekday and month names inside plain text.
		vTextWD, _, msgTextWD := MatchFieldValueVerdict("message", "Daily report for Friday", "Daily report for Saturday", optsMin)
		require.Equal(t, VerdictUnclear, vTextWD, "msg=%q", msgTextWD)
		vTextWDBad, _, _ := MatchFieldValueVerdict("message", "Daily report for Monday", "Daily report for Tuesday", optsMin)
		require.Equal(t, VerdictDifferent, vTextWDBad)
		vTextMo, _, msgTextMo := MatchFieldValueVerdict("message", "Invoice for December", "Invoice for January", Options{
			RecordedAt: thu1000,
			Now:        time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC),
		})
		require.Equal(t, VerdictUnclear, vTextMo, "msg=%q", msgTextMo)

		// FA5: hour_start, hour_utc, dayOfWeekIso, day_of_week_iso.
		for _, f := range []string{"hour_start", "hour_utc"} {
			v, _, msg := MatchFieldValueVerdict(f, "14", "16", optsMin)
			require.Equal(t, VerdictUnclear, v, "field=%q msg=%q", f, msg)
		}
		for _, f := range []string{"dayOfWeekIso", "day_of_week_iso"} {
			v, _, msg := MatchFieldValueVerdict(f, "5", "6", optsMin)
			require.Equal(t, VerdictUnclear, v, "field=%q msg=%q", f, msg)
		}
		for _, f := range []string{"max_hour_start", "max_day_of_week_iso"} {
			v, _, _ := MatchFieldValueVerdict(f, "14", "16", optsMin)
			require.Equal(t, VerdictDifferent, v, "disqualified field=%q", f)
		}
	})

	t.Run("negative_non_clock_wrong_field_mismatched_zone_and_range", func(t *testing.T) {
		laLoc := time.FixedZone("PST", -8*3600)
		istLoc := time.FixedZone("IST", 5*3600+30*60)
		fri0830 := time.Date(2026, 12, 25, 8, 30, 0, 0, time.UTC)
		sat0830 := time.Date(2026, 12, 26, 8, 30, 0, 0, time.UTC)

		neg := []struct {
			name  string
			field string
			rec   string
			live  string
			recAt time.Time
			now   time.Time
		}{
			// Weekday words that do not fit the clock.
			{"non_clock_mon_tue_on_thu_fri", "", "MONDAY", "TUESDAY", thu1000, fri1000},
			{"non_clock_mon_tue_on_fri_sat", "day_of_week", "MONDAY", "TUESDAY", fri1415, sat1642},
			{"non_clock_fri_mon_on_fri_sat", "day_of_week", "FRIDAY", "MONDAY", fri1415, sat1642},
			{"non_clock_short_wed_fri", "", "Wed", "Fri", fri1415, sat1642},
			{"mixed_style_full_abbrev", "day_of_week", "Friday", "Sat", fri1415, sat1642},
			{"mixed_case_upper_lower", "day_of_week", "FRIDAY", "saturday", fri1415, sat1642},
			{"same_day_diff_case", "day_of_week", "Friday", "FRIDAY", fri1415, sat1642},
			{"status_words_unchanged", "status", "PAID", "FAILED", fri1415, sat1642},
			{"weekday_word_non_calendar_field", "amount", "FRIDAY", "SATURDAY", fri1415, sat1642},
			{"weekday_word_order_id", "order_id", "FRIDAY", "SATURDAY", fri1415, sat1642},
			{"hr_id_weekday", "hr_id", "FRIDAY", "SATURDAY", fri1415, sat1642},
			{"hr_no_weekday", "hr_no", "FRIDAY", "SATURDAY", fri1415, sat1642},
			{"hr_number_weekday", "hr_number", "FRIDAY", "SATURDAY", fri1415, sat1642},
			{"hr_id_year", "hr_id", "2026", "2027", thu1000, time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)},
			{"hr_no_year", "hr_no", "2026", "2027", thu1000, time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)},
			{"hr_number_year", "hr_number", "2026", "2027", thu1000, time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)},

			// Numeric weekdays that do not fit the clock or field name.
			{"non_clock_weekday_num_1_2", "day_of_week", "1", "2", fri0830, sat0830},
			{"non_clock_weekday_num_0_1", "weekday", "0", "1", fri0830, sat0830},
			{"non_clock_weekday_num_2_3", "day_of_week", "2", "3", fri1415, sat1642},
			{"non_clock_weekday_num_5_1", "day_of_week", "5", "1", fri1415, sat1642},
			{"mixed_weekday_conv_0_7", "day_of_week", "0", "7", sun0905, mon1442},
			{"weekday_num_mixed_pad_05_6", "day_of_week", "05", "6", fri1415, sat1642},
			{"weekday_num_mixed_pad_5_06", "day_of_week", "5", "06", fri1415, sat1642},
			{"weekday_num_empty_field", "", "5", "6", fri1415, sat1642},
			{"weekday_num_status_field", "status", "5", "6", fri1415, sat1642},
			{"weekday_num_amount_field", "amount", "5", "6", fri1415, sat1642},
			{"weekday_num_count_field", "count", "5", "6", fri1415, sat1642},
			{"weekday_num_weekday_count", "weekday_count", "5", "6", fri1415, sat1642},
			{"weekday_num_weekdays_plural", "weekdays", "5", "6", fri1415, sat1642},
			{"weekday_num_per_weekday", "price_per_weekday", "5", "6", fri1415, sat1642},
			{"weekday_num_events_per_dow", "events_per_dow", "5", "6", fri1415, sat1642},
			{"weekday_num_events_per_wday", "events_per_wday", "5", "6", fri1415, sat1642},
			{"weekday_num_count_day_of_week", "count_day_of_week", "5", "6", fri1415, sat1642},
			{"weekday_num_min_day_of_week", "min_day_of_week", "5", "6", fri1415, sat1642},
			{"weekday_num_max_day_of_week", "max_day_of_week", "5", "6", fri1415, sat1642},
			{"weekday_num_price_day_of_week", "price_day_of_week", "5", "6", fri1415, sat1642},
			{"weekday_num_count_week_day", "count_week_day", "5", "6", fri1415, sat1642},
			{"weekday_num_total_week_day", "total_week_day", "5", "6", fri1415, sat1642},
			{"weekday_num_avg_day_of_week", "avg_day_of_week", "5", "6", fri1415, sat1642},
			{"weekday_num_avg_weekday", "avg_weekday", "5", "6", fri1415, sat1642},
			{"weekday_num_sql_max_day_of_week", "MAX(day_of_week)", "5", "6", fri1415, sat1642},
			{"weekday_num_same_val_padded", "day_of_week", "05", "5", fri1415, sat1642},
			{"weekday_num_out_of_range", "day_of_week", "7", "8", fri1415, sat1642},
			{"weekday_num_negative", "day_of_week", "-1", "0", fri1415, sat1642},
			{"weekday_num_day_of_month_24_2", "day_of_week", "24", "2", thu1000, time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)},

			// Non-clock hours and excluded hour field names.
			{"non_clock_hour_08_09", "hour", "08", "09", fri1415, sat1642},
			{"same_hour_clock_14_16", "hour", "14", "16", fri1415, fri1415.Add(10 * time.Minute)},
			{"hour_mixed_pad_01_2", "hour", "01", "2", time.Date(2026, 12, 25, 20, 15, 0, 0, time.UTC), time.Date(2026, 12, 26, 20, 42, 0, 0, time.UTC)},
			{"hour_empty_field", "", "14", "16", fri1415, sat1642},
			{"hour_amount_field", "amount", "14", "16", fri1415, sat1642},
			{"hour_hourly_rate", "hourly_rate", "14", "16", fri1415, sat1642},
			{"hour_hours_worked", "hours_worked", "14", "16", fri1415, sat1642},
			{"hour_work_hours", "work_hours", "14", "16", fri1415, sat1642},
			{"hour_billable_hours", "billable_hours", "14", "16", fri1415, sat1642},
			{"hour_duration_hours", "duration_hours", "14", "16", fri1415, sat1642},
			{"hour_ttl_hours", "ttl_hours", "14", "16", fri1415, sat1642},
			{"hour_timeout_hours", "timeout_hours", "14", "16", fri1415, sat1642},
			{"hour_max_hours", "max_hours", "14", "16", fri1415, sat1642},
			{"hour_duration_hour", "duration_hour", "14", "16", fri1415, sat1642},
			{"hour_timeout_hour", "timeout_hour", "14", "16", fri1415, sat1642},
			{"hour_ttl_hour", "ttl_hour", "14", "16", fri1415, sat1642},
			{"hour_max_hour", "max_hour", "14", "16", fri1415, sat1642},
			{"hour_min_hour", "min_hour", "14", "16", fri1415, sat1642},
			{"hour_min_hour_of_day", "min_hour_of_day", "14", "16", fri1415, sat1642},
			{"hour_max_hour_of_day", "max_hour_of_day", "14", "16", fri1415, sat1642},
			{"hour_count_hour_of_day", "count_hour_of_day", "14", "16", fri1415, sat1642},
			{"hour_price_hour_of_day", "price_hour_of_day", "14", "16", fri1415, sat1642},
			{"hour_total_hour_of_day", "total_hour_of_day", "14", "16", fri1415, sat1642},
			{"hour_rate_hour_of_day", "rate_hour_of_day", "14", "16", fri1415, sat1642},
			{"hour_limit_hour_of_day", "limit_hour_of_day", "14", "16", fri1415, sat1642},
			{"hour_amount_hour_of_day", "amount_hour_of_day", "14", "16", fri1415, sat1642},
			{"hour_cost_hour_of_day", "cost_hour_of_day", "14", "16", fri1415, sat1642},
			{"hour_qty_hour_of_day", "qty_hour_of_day", "14", "16", fri1415, sat1642},
			{"hour_price_per_hour", "price_per_hour", "14", "16", fri1415, sat1642},
			{"hour_requests_per_hour", "requests_per_hour", "14", "16", fri1415, sat1642},
			{"hour_events_per_hr", "events_per_hr", "14", "16", fri1415, sat1642},
			{"hour_avg_hour", "avg_hour", "14", "16", fri1415, sat1642},
			{"hour_sum_hour", "sum_hour", "14", "16", fri1415, sat1642},
			{"hour_mean_hour", "mean_hour", "14", "16", fri1415, sat1642},
			{"hour_median_hour", "median_hour", "14", "16", fri1415, sat1642},
			{"hour_std_hour", "std_hour", "14", "16", fri1415, sat1642},
			{"hour_stddev_hour", "stddev_hour", "14", "16", fri1415, sat1642},
			{"hour_avg_hr", "avg_hr", "14", "16", fri1415, sat1642},
			{"hour_resting_hr", "resting_hr", "14", "16", fri1415, sat1642},
			{"hour_resting_hr_of_day", "resting_hr_of_day", "14", "16", fri1415, sat1642},
			{"hour_avg_hr_of_day", "avg_hr_of_day", "14", "16", fri1415, sat1642},
			{"hour_sql_sum_hour", "SUM(hour)", "14", "16", fri1415, sat1642},
			{"hour_sql_count_hour", "COUNT(hour)", "14", "16", fri1415, sat1642},
			{"hour_sql_diff", "HOUR(end_at) - HOUR(start_at)", "14", "16", fri1415, sat1642},
			{"hour_sql_extract_diff", "EXTRACT(HOUR FROM end_at) - EXTRACT(HOUR FROM start_at)", "14", "16", fri1415, sat1642},
			{"hour_sql_plus_count", "HOUR(created_at) + COUNT(id)", "14", "16", fri1415, sat1642},
			{"day_sql_diff", "DAY(end_at) - DAY(start_at)", "25", "26", fri1415, sat1642},
			{"unlisted_second_of_hour", "second_of_hour", "14", "16", fri1415, sat1642},
			{"unlisted_quarter_of_hour", "quarter_of_hour", "14", "16", fri1415, sat1642},
			{"unlisted_minute_of_day", "minute_of_day", "25", "26", fri1415, sat1642},
			{"unlisted_hour_of_week", "hour_of_week", "52", "53", thu1000, time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)},
			{"hour_same_val_padded", "hour", "09", "9", sun0905, mon1442},
			{"hour_out_of_range", "hour", "24", "25", fri1415, sat1642},

			// Non-clock minutes and excluded minute/min field names.
			{"non_clock_minute_10_20", "minute", "10", "20", fri1415, sat1642},
			{"non_clock_minute_15_12", "minute", "15", "12", fri1415, sat1642},
			{"minute_mixed_pad_05_6", "minute", "05", "6", sun0905, time.Date(2026, 12, 28, 14, 6, 0, 0, time.UTC)},
			{"minute_empty_field", "", "15", "42", fri1415, sat1642},
			{"minute_standalone_min", "min", "15", "42", fri1415, sat1642},
			{"minute_min_price", "min_price", "15", "42", fri1415, sat1642},
			{"minute_min_amount", "min_amount", "15", "42", fri1415, sat1642},
			{"minute_min_id", "min_id", "15", "42", fri1415, sat1642},
			{"minute_min_age", "min_age", "15", "42", fri1415, sat1642},
			{"minute_min_qty", "min_qty", "15", "42", fri1415, sat1642},
			{"minute_min_score", "min_score", "15", "42", fri1415, sat1642},
			{"minute_min_count", "min_count", "15", "42", fri1415, sat1642},
			{"minute_min_val", "min_val", "15", "42", fri1415, sat1642},
			{"minute_duration_minutes", "duration_minutes", "15", "42", fri1415, sat1642},
			{"minute_timeout_minutes", "timeout_minutes", "15", "42", fri1415, sat1642},
			{"minute_ttl_minutes", "ttl_minutes", "15", "42", fri1415, sat1642},
			{"minute_duration_minute", "duration_minute", "15", "42", fri1415, sat1642},
			{"minute_timeout_minute", "timeout_minute", "15", "42", fri1415, sat1642},
			{"minute_requests_per_minute", "requests_per_minute", "15", "42", fri1415, sat1642},
			{"minute_max_minute", "max_minute", "15", "42", fri1415, sat1642},
			{"minute_min_minute", "min_minute", "15", "42", fri1415, sat1642},
			{"minute_avg_minute", "avg_minute", "15", "42", fri1415, sat1642},
			{"minute_sum_minute", "sum_minute", "15", "42", fri1415, sat1642},
			{"minute_sql_avg_minute", "AVG(minute)", "15", "42", fri1415, sat1642},
			{"minute_sql_datepart_diff", "DATE_PART('minute', end_at) - DATE_PART('minute', start_at)", "15", "42", fri1415, sat1642},
			{"unlisted_second_of_minute", "second_of_minute", "15", "42", fri1415, sat1642},
			{"minute_same_val_padded", "minute", "05", "5", sun0905, mon1442},
			{"minute_out_of_range", "minute", "60", "61", fri1415, sat1642},

			// Mismatched zones: rec in UTC, live in LA/IST with NO single common zone.
			{
				"mismatched_zone_hour_utc_la", "hour", "14", "16",
				time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC),
				time.Date(2026, 12, 26, 16, 0, 0, 0, laLoc), // 2026-12-27 00:00 UTC (+10h mod 24, never +2h)
			},
			{
				"mismatched_zone_minute_utc_ist", "minute", "15", "42",
				time.Date(2026, 12, 25, 14, 15, 0, 0, time.UTC),
				time.Date(2026, 12, 26, 16, 42, 0, 0, istLoc), // 11:12 UTC (-3m mod 60, never +27m)
			},
			{
				"mismatched_zone_weekday_4h_apart", "day_of_week", "SATURDAY", "FRIDAY",
				time.Date(2026, 12, 25, 23, 0, 0, 0, time.UTC),
				time.Date(2026, 12, 26, 3, 0, 0, 0, time.UTC),
			},

			// Missing RecordedAt must refuse all clock-unit pairs.
			{"zero_rec_at_weekday_word", "day_of_week", "FRIDAY", "SATURDAY", time.Time{}, sat1642},
			{"zero_rec_at_weekday_num", "day_of_week", "5", "6", time.Time{}, sat1642},
			{"zero_rec_at_hour", "hour", "14", "16", time.Time{}, sat1642},
			{"zero_rec_at_minute", "minute", "15", "42", time.Time{}, sat1642},
		}
		for _, tc := range neg {
			t.Run(tc.name, func(t *testing.T) {
				opts := Options{RecordedAt: tc.recAt, Now: tc.now}
				v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
				require.Equal(t, VerdictDifferent, v, "%s field=%q %q->%q got %s (%q)", tc.name, tc.field, tc.rec, tc.live, v, msg)
			})
		}
	})
}

// TestDynamicVal_ClockUnitsMonotoneAgainstBase compiles frozen copies of the
// prior commits and verifies zero old served pairs are newly refused and zero
// VerdictAppMinted pairs are downgraded across calendar, clock-unit, and
// negative-control matrices.
func TestDynamicVal_ClockUnitsMonotoneAgainstBase(t *testing.T) {
	type monoPair struct {
		Name string `json:"name"`
		Rec  string `json:"rec"`
		Live string `json:"live"`
	}
	type monoClock struct {
		Name  string    `json:"name"`
		RecAt time.Time `json:"recAt"`
		Now   time.Time `json:"now"`
	}
	type monoSpec struct {
		Fields []string    `json:"fields"`
		Pairs  []monoPair  `json:"pairs"`
		Clocks []monoClock `json:"clocks"`
		Modes  []string    `json:"modes"`
	}

	laLoc := time.FixedZone("PST", -8*3600)
	spec := monoSpec{
		Fields: []string{
			"", "date", "period", "month", "day", "week", "quarter", "year",
			"weekday", "day_of_week", "dow", "isodow", "week_day", "EXTRACT(DOW FROM created_at)",
			"hour", "hr", "hour_of_day", "utc_hour", "EXTRACT(HOUR FROM created_at)",
			"minute", "minute_of_hour", "clock_minute", "EXTRACT(MINUTE FROM created_at)",
			"status", "amount", "price", "count", "min", "min_price", "order_id",
			"hourly_rate", "hours_worked", "timeout_hours", "duration_minutes", "weekday_count",
			"month_id", "rate_month", "maxYear", "minMonth",
			"requests_per_hour", "hr_id", "hr_no", "hr_number", "MAX(month)", "min_hour_of_day",
			"pid", "processId", "process_id", "host.processId",
		},
		Pairs: []monoPair{
			{"wd_fri_sat_upper", "FRIDAY", "SATURDAY"},
			{"wd_fri_sat_short", "Fri", "Sat"},
			{"wd_mon_tue_upper", "MONDAY", "TUESDAY"},
			{"wd_sat_sun_upper", "SATURDAY", "SUNDAY"},
			{"wd_num_5_6", "5", "6"},
			{"wd_num_4_5", "4", "5"},
			{"wd_num_0_1", "0", "1"},
			{"wd_num_1_2", "1", "2"},
			{"hour_14_16", "14", "16"},
			{"hour_01_02", "01", "02"},
			{"hour_08_09", "08", "09"},
			{"minute_15_42", "15", "42"},
			{"minute_45_12", "45", "12"},
			{"minute_10_20", "10", "20"},
			{"month_12_1", "12", "1"},
			{"month_dec_jan", "December", "January"},
			{"year_2026_2027", "2026", "2027"},
			{"ym_202612_202701", "202612", "202701"},
			{"ymd_20261225_20261226", "20261225", "20261226"},
			{"ymdh_2026122514_2026122616", "2026122514", "2026122616"},
			{"iso_20261225_20261226", "2026-12-25", "2026-12-26"},
			{"rfc3339_1d", "2026-12-25T14:15:00Z", "2026-12-26T16:42:00Z"},
			{"status_paid_failed", "PAID", "FAILED"},
			{"plain_num_100_200", "100", "200"},
			{"pid_48213_51877", "48213", "51877"},
			{"uuid_v4", "550e8400-e29b-41d4-a716-446655440000", "661f9511-f3ac-42e5-b827-557766551111"},
		},
		Clocks: []monoClock{
			{"fri_sat_utc", time.Date(2026, 12, 25, 14, 15, 0, 0, time.UTC), time.Date(2026, 12, 26, 16, 42, 0, 0, time.UTC)},
			{"dec24_jan2", time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC), time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)},
			{"ist_cross_mid", time.Date(2026, 12, 25, 20, 15, 0, 0, time.UTC), time.Date(2026, 12, 26, 20, 42, 0, 0, time.UTC)},
			{"mismatched_utc_la", time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC), time.Date(2026, 12, 26, 16, 0, 0, 0, laLoc)},
		},
		Modes: []string{"unknown", "rec_in_answer", "rec_in_request", "incomplete", "live_in_answer"},
	}

	emptyKS := NewKnownSet()
	emptyKS.Freeze()
	ansSets := make([][]*KnownSet, len(spec.Clocks))
	reqSets := make([][]*KnownSet, len(spec.Clocks))
	liveAnsSets := make([][]*KnownSet, len(spec.Clocks))
	for ci, cc := range spec.Clocks {
		ansSets[ci] = make([]*KnownSet, len(spec.Pairs))
		reqSets[ci] = make([]*KnownSet, len(spec.Pairs))
		liveAnsSets[ci] = make([]*KnownSet, len(spec.Pairs))
		for pi, p := range spec.Pairs {
			ksA := NewKnownSet()
			resp := NewKnownSet()
			resp.AddAnswerScalar(p.Rec)
			ksA.MergeMockOriginAtStream(nil, resp, cc.RecAt.Add(-2*time.Second).UnixNano(), cc.RecAt.Add(-time.Second).UnixNano(), false)
			ksA.Freeze()
			ansSets[ci][pi] = ksA

			ksR := NewKnownSet()
			req := NewKnownSet()
			req.AddRequestScalar(p.Rec)
			ksR.MergeMockOriginAtStream(req, nil, cc.RecAt.UnixNano(), cc.RecAt.Add(time.Second).UnixNano(), false)
			ksR.Freeze()
			reqSets[ci][pi] = ksR

			ksL := NewKnownSet()
			respL := NewKnownSet()
			respL.AddAnswerScalar(p.Live)
			ksL.MergeMockOriginAtStream(nil, respL, cc.RecAt.Add(-2*time.Second).UnixNano(), cc.RecAt.Add(-time.Second).UnixNano(), false)
			ksL.Freeze()
			liveAnsSets[ci][pi] = ksL
		}
	}

	totalCases := len(spec.Clocks) * len(spec.Pairs) * len(spec.Modes) * len(spec.Fields)
	headVerdicts := make(map[string]string, totalCases)
	for ci, cc := range spec.Clocks {
		for pi, p := range spec.Pairs {
			for _, mode := range spec.Modes {
				opts := Options{RecordedAt: cc.RecAt, Now: cc.Now}
				switch mode {
				case "unknown":
					opts.IsKnownValue = emptyKS.FromOutside
					opts.IsKnownRecordedValue = emptyKS.InRecordedSet
					opts.WasAnsweredBefore = emptyKS.AnsweredBefore
				case "rec_in_answer":
					ks := ansSets[ci][pi]
					opts.IsKnownValue = ks.FromOutside
					opts.IsKnownRecordedValue = ks.InRecordedSet
					opts.WasAnsweredBefore = ks.AnsweredBefore
				case "rec_in_request":
					ks := reqSets[ci][pi]
					opts.IsKnownValue = ks.FromOutside
					opts.IsKnownRecordedValue = ks.InRecordedSet
					opts.WasAnsweredBefore = ks.AnsweredBefore
				case "incomplete":
					ks := ansSets[ci][pi]
					opts.IndexIncomplete = true
					opts.IsKnownValue = ks.FromOutside
					opts.IsKnownRecordedValue = ks.InRecordedSet
					opts.WasAnsweredBefore = ks.AnsweredBefore
				case "live_in_answer":
					ks := liveAnsSets[ci][pi]
					opts.IsKnownValue = ks.FromOutside
					opts.IsKnownRecordedValue = ks.InRecordedSet
					opts.WasAnsweredBefore = ks.AnsweredBefore
				}
				for _, field := range spec.Fields {
					v, _, _ := MatchFieldValueVerdict(field, p.Rec, p.Live, opts)
					key := cc.Name + "|" + p.Name + "|" + mode + "|" + field
					headVerdicts[key] = v.String()
				}
			}
		}
	}
	require.Equal(t, totalCases, len(headVerdicts))

	// Always verify key rows even in git-less environments.
	require.Equal(t, VerdictUnclear.String(), headVerdicts["fri_sat_utc|wd_fri_sat_upper|unknown|day_of_week"])
	require.Equal(t, VerdictUnclear.String(), headVerdicts["fri_sat_utc|wd_fri_sat_upper|unknown|"])
	require.Equal(t, VerdictDifferent.String(), headVerdicts["fri_sat_utc|wd_mon_tue_upper|unknown|day_of_week"])
	require.Equal(t, VerdictUnclear.String(), headVerdicts["fri_sat_utc|wd_num_5_6|unknown|day_of_week"])
	require.Equal(t, VerdictDifferent.String(), headVerdicts["fri_sat_utc|wd_num_5_6|unknown|amount"])
	require.Equal(t, VerdictUnclear.String(), headVerdicts["fri_sat_utc|hour_14_16|unknown|hour"])
	require.Equal(t, VerdictDifferent.String(), headVerdicts["fri_sat_utc|hour_14_16|unknown|timeout_hours"])
	require.Equal(t, VerdictDifferent.String(), headVerdicts["mismatched_utc_la|hour_14_16|unknown|hour"])
	require.Equal(t, VerdictUnclear.String(), headVerdicts["fri_sat_utc|minute_15_42|unknown|minute"])
	require.Equal(t, VerdictDifferent.String(), headVerdicts["fri_sat_utc|minute_15_42|unknown|min"])
	require.Equal(t, VerdictUnclear.String(), headVerdicts["ist_cross_mid|minute_45_12|unknown|minute"])
	require.Equal(t, VerdictAppMinted.String(), headVerdicts["fri_sat_utc|ymdh_2026122514_2026122616|unknown|requests_per_hour"])
	require.Equal(t, VerdictDifferent.String(), headVerdicts["fri_sat_utc|hour_14_16|unknown|requests_per_hour"])
	require.Equal(t, VerdictDifferent.String(), headVerdicts["fri_sat_utc|hour_14_16|unknown|min_hour_of_day"])
	require.Equal(t, VerdictUnclear.String(), headVerdicts["dec24_jan2|month_12_1|unknown|MAX(month)"])
	require.Equal(t, VerdictDifferent.String(), headVerdicts["dec24_jan2|year_2026_2027|unknown|hr_id"])
	require.Equal(t, VerdictDifferent.String(), headVerdicts["fri_sat_utc|wd_fri_sat_upper|unknown|hr_id"])
	require.Equal(t, VerdictUnclear.String(), headVerdicts["fri_sat_utc|pid_48213_51877|unknown|pid"])
	require.Equal(t, VerdictUnclear.String(), headVerdicts["fri_sat_utc|pid_48213_51877|unknown|processId"])
	require.Equal(t, VerdictUnclear.String(), headVerdicts["fri_sat_utc|pid_48213_51877|unknown|process_id"])
	require.Equal(t, VerdictUnclear.String(), headVerdicts["fri_sat_utc|pid_48213_51877|unknown|host.processId"])

	const (
		baseParentSHA = "04e3a86e59af3dd5e029e58e4e7768703cec0580"
		frozenBaseSHA = "5eb9dc9eeb9428fe5e6e4230a46cf9cf89f62420"
	)
	hasCommit := func(sha string) bool {
		return exec.Command("git", "cat-file", "-e", sha+"^{commit}").Run() == nil
	}
	if !hasCommit(baseParentSHA) {
		if os.Getenv("REQUIRE_MONOTONE_GIT") == "1" {
			t.Fatalf("REQUIRE_MONOTONE_GIT=1 but parent commit %s is unavailable in git", baseParentSHA)
		}
		t.Skipf("parent commit %s unavailable in git; skipping frozen-copy comparison", baseParentSHA)
	}

	specBytes, err := json.Marshal(spec)
	require.NoError(t, err)

	const frozenDriverSrc = `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"time"

	dv "frozenclockmono/dv"
)

type monoPair struct {
	Name string ` + "`json:\"name\"`" + `
	Rec  string ` + "`json:\"rec\"`" + `
	Live string ` + "`json:\"live\"`" + `
}

type monoClock struct {
	Name  string    ` + "`json:\"name\"`" + `
	RecAt time.Time ` + "`json:\"recAt\"`" + `
	Now   time.Time ` + "`json:\"now\"`" + `
}

type monoSpec struct {
	Fields []string    ` + "`json:\"fields\"`" + `
	Pairs  []monoPair  ` + "`json:\"pairs\"`" + `
	Clocks []monoClock ` + "`json:\"clocks\"`" + `
	Modes  []string    ` + "`json:\"modes\"`" + `
}

func main() {
	var spec monoSpec
	if err := json.NewDecoder(os.Stdin).Decode(&spec); err != nil {
		panic(err)
	}
	emptyKS := dv.NewKnownSet()
	emptyKS.Freeze()
	ansSets := make([][]*dv.KnownSet, len(spec.Clocks))
	reqSets := make([][]*dv.KnownSet, len(spec.Clocks))
	liveAnsSets := make([][]*dv.KnownSet, len(spec.Clocks))
	for ci, cc := range spec.Clocks {
		ansSets[ci] = make([]*dv.KnownSet, len(spec.Pairs))
		reqSets[ci] = make([]*dv.KnownSet, len(spec.Pairs))
		liveAnsSets[ci] = make([]*dv.KnownSet, len(spec.Pairs))
		for pi, p := range spec.Pairs {
			ksA := dv.NewKnownSet()
			resp := dv.NewKnownSet()
			resp.AddAnswerScalar(p.Rec)
			ksA.MergeMockOriginAtStream(nil, resp, cc.RecAt.Add(-2*time.Second).UnixNano(), cc.RecAt.Add(-time.Second).UnixNano(), false)
			ksA.Freeze()
			ansSets[ci][pi] = ksA

			ksR := dv.NewKnownSet()
			req := dv.NewKnownSet()
			req.AddRequestScalar(p.Rec)
			ksR.MergeMockOriginAtStream(req, nil, cc.RecAt.UnixNano(), cc.RecAt.Add(time.Second).UnixNano(), false)
			ksR.Freeze()
			reqSets[ci][pi] = ksR

			ksL := dv.NewKnownSet()
			respL := dv.NewKnownSet()
			respL.AddAnswerScalar(p.Live)
			ksL.MergeMockOriginAtStream(nil, respL, cc.RecAt.Add(-2*time.Second).UnixNano(), cc.RecAt.Add(-time.Second).UnixNano(), false)
			ksL.Freeze()
			liveAnsSets[ci][pi] = ksL
		}
	}
	w := bufio.NewWriterSize(os.Stdout, 1<<20)
	defer w.Flush()
	for ci, cc := range spec.Clocks {
		for pi, p := range spec.Pairs {
			for _, mode := range spec.Modes {
				opts := dv.Options{RecordedAt: cc.RecAt, Now: cc.Now}
				switch mode {
				case "unknown":
					opts.IsKnownValue = emptyKS.FromOutside
					opts.IsKnownRecordedValue = emptyKS.InRecordedSet
					opts.WasAnsweredBefore = emptyKS.AnsweredBefore
				case "rec_in_answer":
					ks := ansSets[ci][pi]
					opts.IsKnownValue = ks.FromOutside
					opts.IsKnownRecordedValue = ks.InRecordedSet
					opts.WasAnsweredBefore = ks.AnsweredBefore
				case "rec_in_request":
					ks := reqSets[ci][pi]
					opts.IsKnownValue = ks.FromOutside
					opts.IsKnownRecordedValue = ks.InRecordedSet
					opts.WasAnsweredBefore = ks.AnsweredBefore
				case "incomplete":
					ks := ansSets[ci][pi]
					opts.IndexIncomplete = true
					opts.IsKnownValue = ks.FromOutside
					opts.IsKnownRecordedValue = ks.InRecordedSet
					opts.WasAnsweredBefore = ks.AnsweredBefore
				case "live_in_answer":
					ks := liveAnsSets[ci][pi]
					opts.IsKnownValue = ks.FromOutside
					opts.IsKnownRecordedValue = ks.InRecordedSet
					opts.WasAnsweredBefore = ks.AnsweredBefore
				}
				for _, field := range spec.Fields {
					v, _, _ := dv.MatchFieldValueVerdict(field, p.Rec, p.Live, opts)
					fmt.Fprintf(w, "%s|%s|%s|%s=%s\n", cc.Name, p.Name, mode, field, v.String())
				}
			}
		}
	}
}
`

	runFrozen := func(sha, label string) map[string]string {
		dir := filepath.Join(t.TempDir(), label)
		dvDir := filepath.Join(dir, "dv")
		require.NoError(t, os.MkdirAll(dvDir, 0o755))
		for _, fname := range []string{"dynamicval.go", "known_set.go", "presigned.go", "timestamp.go"} {
			out, gerr := exec.Command("git", "show", sha+":pkg/agent/proxy/integrations/dynamicval/"+fname).Output()
			require.NoError(t, gerr, "git show %s:%s", sha, fname)
			require.NoError(t, os.WriteFile(filepath.Join(dvDir, fname), out, 0o600))
		}
		require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module frozenclockmono\n\ngo 1.23\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte(frozenDriverSrc), 0o600))

		cmd := exec.Command("go", "run", ".")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off")
		cmd.Stdin = bytes.NewReader(specBytes)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		require.NoError(t, cmd.Run(), "frozen %s run failed: %s", label, stderr.String())

		res := make(map[string]string, totalCases)
		sc := bufio.NewScanner(&stdout)
		for sc.Scan() {
			k, v, ok := strings.Cut(sc.Text(), "=")
			if ok {
				res[k] = v
			}
		}
		require.NoError(t, sc.Err())
		require.Equal(t, totalCases, len(res), "frozen %s produced unexpected count", label)
		return res
	}

	parentVerdicts := runFrozen(baseParentSHA, "base_parent")
	parentHourOfDayMisclass := 0
	for key, hv := range headVerdicts {
		pv := parentVerdicts[key]
		if pv != VerdictDifferent.String() && hv == VerdictDifferent.String() {
			// Prior to hour-of-day support, "hour_of_day" and "min_hour_of_day"
			// fell through to bareCalendarUnitDay because their trailing word is
			// "day", falsely matching non-clock hour pairs that happened to
			// match a day-of-month offset (e.g. +7 days -> 1/2). Only allow that
			// exact correction.
			parts := strings.Split(key, "|")
			if len(parts) == 4 && (parts[3] == "hour_of_day" || parts[3] == "min_hour_of_day") {
				parentHourOfDayMisclass++
				continue
			}
			t.Fatalf("monotone violation vs parent (%s): parent=%s head=%s", key, pv, hv)
		}
		if pv == VerdictAppMinted.String() && hv != VerdictAppMinted.String() {
			t.Fatalf("app_minted downgrade vs parent (%s): parent=%s head=%s", key, pv, hv)
		}
	}
	require.Greater(t, parentHourOfDayMisclass, 0, "expected hour_of_day day-of-month misclassification check to exercise")
	t.Logf("COMPARED_MONOTONE_CASES=%d parent=%s", totalCases, baseParentSHA)

	if !hasCommit(frozenBaseSHA) {
		if os.Getenv("REQUIRE_MONOTONE_GIT") == "1" {
			t.Fatalf("REQUIRE_MONOTONE_GIT=1 set but frozen base commit %s is unavailable in git", frozenBaseSHA)
		}
		t.Skipf("frozen base commit %s not available in git history", frozenBaseSHA)
	}
	baseVerdicts := runFrozen(frozenBaseSHA, "frozen_base")
	for key, hv := range headVerdicts {
		bv := baseVerdicts[key]
		if bv != VerdictDifferent.String() && hv == VerdictDifferent.String() {
			t.Fatalf("monotone violation vs base (%s): base=%s head=%s", key, bv, hv)
		}
		if bv == VerdictAppMinted.String() && hv != VerdictAppMinted.String() {
			t.Fatalf("app_minted downgrade vs base (%s): base=%s head=%s", key, bv, hv)
		}
	}
	t.Logf("COMPARED_MONOTONE_BASE_CASES=%d base=%s", totalCases, frozenBaseSHA)
}
