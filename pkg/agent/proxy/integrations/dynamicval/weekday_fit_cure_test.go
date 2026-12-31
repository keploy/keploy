package dynamicval

import (
	"testing"
	"time"
)

func TestWeekdayFit_MisfitWeekdayIsDifferentOnEveryDay(t *testing.T) {
	// Sunday 2026-12-27 -> Monday 2026-12-28: weekday 5->6 does NOT fit
	// Sunday->Monday in any numbering convention (Sun is 0/1/6/7, Mon is 0/1).
	// Previously matchWeekdayNumberWithOffset accepted d=-1 (Sat->Sun in Mon=0:
	// 5->6) and matchOneCommonZone swept UTC-12..UTC+14 even when AppZone was
	// known, turning 5->6 into VerdictUnclear + SameClockDistance==true across
	// all protocols on small sets.
	sunMonHours := []int{2, 6, 10, 13, 18, 22}
	for _, hr := range sunMonHours {
		recAt := time.Date(2026, 12, 27, hr, 15, 0, 0, time.UTC)
		now := time.Date(2026, 12, 28, hr, 20, 0, 0, time.UTC)
		for _, tc := range []struct {
			name    string
			appZone *time.Location
		}{
			{"appzone_utc", time.UTC},
			{"appzone_ist", time.FixedZone("IST", 5*3600+30*60)},
		} {
			opts := Options{RecordedAt: recAt, Now: now, AppZone: tc.appZone, FieldName: "day_of_week"}
			for _, field := range []string{"day_of_week", "weekday", "dow", "isodow", "day"} {
				fOpts := opts
				fOpts.FieldName = field
				v, _, reason := MatchFieldValueVerdict(field, "5", "6", fOpts)
				if v != VerdictDifferent {
					t.Errorf("Sun->Mon hr=%02d %s field=%q 5->6 verdict = %v (%q), want VerdictDifferent", hr, tc.name, field, v, reason)
				}
				if SameClockDistance("5", "6", fOpts) {
					t.Errorf("Sun->Mon hr=%02d %s field=%q 5->6 SameClockDistance = true, want false", hr, tc.name, field)
				}
			}
		}
	}

	// Even with AppZone==nil at midday UTC (13:30 UTC), Sun->Mon 5->6 must be
	// refused (d=-1 yesterday Sat->Sun must not match).
	recMid := time.Date(2026, 12, 27, 13, 30, 0, 0, time.UTC)
	nowMid := time.Date(2026, 12, 28, 13, 35, 0, 0, time.UTC)
	optsNilMid := Options{RecordedAt: recMid, Now: nowMid, FieldName: "day_of_week"}
	if v, _, reason := MatchFieldValueVerdict("day_of_week", "5", "6", optsNilMid); v != VerdictDifferent {
		t.Errorf("Sun->Mon 13:30 UTC nil AppZone 5->6 verdict = %v (%q), want VerdictDifferent", v, reason)
	}
	if SameClockDistance("5", "6", optsNilMid) {
		t.Errorf("Sun->Mon 13:30 UTC nil AppZone 5->6 SameClockDistance = true, want false")
	}

	// Across Mon->Tue, Tue->Wed, Wed->Thu (AppZone UTC), 5->6 does NOT fit
	// (5->6 only fits Thu->Fri Sun1, Fri->Sat Sun0/ISO1, Sat->Sun Mon0).
	for _, tc := range []struct {
		name  string
		recAt time.Time
		now   time.Time
	}{
		{"mon_tue", time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC), time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)},
		{"tue_wed", time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC), time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)},
		{"wed_thu", time.Date(2026, 12, 30, 18, 0, 0, 0, time.UTC), time.Date(2026, 12, 31, 18, 0, 0, 0, time.UTC)},
		{"same_day_mon", time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC), time.Date(2026, 12, 28, 14, 0, 0, 0, time.UTC)},
	} {
		opts := Options{RecordedAt: tc.recAt, Now: tc.now, AppZone: time.UTC, FieldName: "day_of_week"}
		if v, _, reason := MatchFieldValueVerdict("day_of_week", "5", "6", opts); v != VerdictDifferent {
			t.Errorf("%s 5->6 verdict = %v (%q), want VerdictDifferent", tc.name, v, reason)
		}
		if SameClockDistance("5", "6", opts) {
			t.Errorf("%s 5->6 SameClockDistance = true, want false", tc.name)
		}
	}

	// English weekday names that do not fit the clock day (e.g. Friday->Saturday
	// on Sun->Mon) must also be VerdictDifferent.
	for _, pair := range [][2]string{
		{"FRIDAY", "SATURDAY"},
		{"Friday", "Saturday"},
		{"SATURDAY", "SUNDAY"},
		{"MONDAY", "TUESDAY"},
	} {
		opts := Options{RecordedAt: recMid, Now: nowMid, AppZone: time.UTC, FieldName: "day_of_week"}
		if v, _, reason := MatchFieldValueVerdict("day_of_week", pair[0], pair[1], opts); v != VerdictDifferent {
			t.Errorf("Sun->Mon %s->%s verdict = %v (%q), want VerdictDifferent", pair[0], pair[1], v, reason)
		}
		if SameClockDistance(pair[0], pair[1], opts) {
			t.Errorf("Sun->Mon %s->%s SameClockDistance = true, want false", pair[0], pair[1])
		}
	}
}

func TestWeekdayFit_FittingWeekdayStaysAllowed(t *testing.T) {
	recSun := time.Date(2026, 12, 27, 13, 30, 0, 0, time.UTC)
	nowMon := time.Date(2026, 12, 28, 13, 35, 0, 0, time.UTC)
	opts := Options{RecordedAt: recSun, Now: nowMon, AppZone: time.UTC, FieldName: "day_of_week"}

	// DOWFIT=1 on Sun 2026-12-27 -> Mon 2026-12-28 across all 4 numeric
	// conventions plus English weekday names.
	for _, tc := range []struct {
		name, rec, live string
	}{
		{"iso_mon1_7_to_1", "7", "1"},
		{"sun0_0_to_1", "0", "1"},
		{"sun1_1_to_2", "1", "2"},
		{"mon0_6_to_0", "6", "0"},
		{"word_title", "Sunday", "Monday"},
		{"word_upper", "SUNDAY", "MONDAY"},
		{"word_abbrev", "Sun", "Mon"},
	} {
		v, _, reason := MatchFieldValueVerdict("day_of_week", tc.rec, tc.live, opts)
		if v != VerdictUnclear {
			t.Errorf("%s (%s->%s) verdict = %v (%q), want VerdictUnclear", tc.name, tc.rec, tc.live, v, reason)
		}
		if !SameClockDistance(tc.rec, tc.live, opts) {
			t.Errorf("%s (%s->%s) SameClockDistance = false, want true", tc.name, tc.rec, tc.live)
		}
	}
}
