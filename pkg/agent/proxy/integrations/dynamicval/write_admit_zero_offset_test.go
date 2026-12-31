package dynamicval

import (
	"testing"
	"time"
)

// TestAdmitBareReceiptWriteDiff_R2F1_NumericZeroOffsetZones_1653_3 pins F1 [S]
// from design spec on 38a98f79d317:
// isSyntheticZeroOffsetZone must not reject standard numeric zero-offset UTC
// zones (+0000, -0000, +00, -00) parsed via Go's MST layout in RFC 1123Z/2822
// (2-digit day), time.RubyDate, and SQL datetime formats, while continuing to
// refuse synthetic named zones (e.g. EST on a non-EST host).
func TestAdmitBareReceiptWriteDiff_R2F1_NumericZeroOffsetZones_1653_3(t *testing.T) {
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 28, 10, 2, 0, 0, time.UTC)

	optsFor := func(field string) Options {
		return Options{
			FieldName:  field,
			RecordedAt: recAt,
			Now:        now,
		}
	}

	cases := []struct {
		name     string
		field    string
		recorded string
		live     string
		want     bool
		// utcHostOnly marks controls whose expected refusal depends on time.Local
		// not matching the named zone abbreviation (e.g. EST on a UTC host).
		utcHostOnly bool
	}{
		{
			name:     "F1a_RFC1123Z_TwoDigitDay_Plus0000_ScheduledAt",
			field:    "scheduled_at",
			recorded: "Sun, 27 Dec 2026 12:00:00 +0000",
			live:     "Mon, 28 Dec 2026 12:00:00 +0000",
			want:     true,
		},
		{
			name:     "F1a_RFC1123Z_TwoDigitDay_Minus0000_ScheduledAt",
			field:    "scheduled_at",
			recorded: "Sun, 27 Dec 2026 12:00:00 -0000",
			live:     "Mon, 28 Dec 2026 12:00:00 -0000",
			want:     true,
		},
		{
			name:     "F1b_RFC1123Z_TwoDigitDay_Plus0000_Shedlock",
			field:    "shedlock.locked_at",
			recorded: "Sun, 27 Dec 2026 11:00:00 +0000",
			live:     "Sun, 27 Dec 2026 11:00:30 +0000",
			want:     true,
		},
		{
			name:     "F1b_RFC1123Z_TwoDigitDay_Minus0000_Shedlock",
			field:    "shedlock.locked_at",
			recorded: "Sun, 27 Dec 2026 11:00:00 -0000",
			live:     "Sun, 27 Dec 2026 11:00:30 -0000",
			want:     true,
		},
		{
			name:     "F1c_RubyDate_Plus0000_ScheduledAt",
			field:    "scheduled_at",
			recorded: "Sun Dec 27 12:00:00 +0000 2026",
			live:     "Mon Dec 28 12:00:00 +0000 2026",
			want:     true,
		},
		{
			name:     "F1c_RubyDate_Plus0000_Shedlock",
			field:    "shedlock.locked_at",
			recorded: "Sun Dec 27 11:00:00 +0000 2026",
			live:     "Sun Dec 27 11:00:30 +0000 2026",
			want:     true,
		},
		{
			name:     "F1d_SQL_Plus0000_Plus0000_Shedlock",
			field:    "shedlock.locked_at",
			recorded: "2026-12-27 11:00:00 +0000 +0000",
			live:     "2026-12-27 11:00:30 +0000 +0000",
			want:     true,
		},
		{
			name:     "F1d_SQL_Plus00_ScheduledAt",
			field:    "scheduled_at",
			recorded: "2026-12-27 12:00:00 +00",
			live:     "2026-12-28 12:00:00 +00",
			want:     true,
		},
		{
			name:     "Control_RFC1123Z_OneDigitDay_Plus0000",
			field:    "scheduled_at",
			recorded: "Sun, 6 Dec 2026 12:00:00 +0000",
			live:     "Mon, 7 Dec 2026 12:00:00 +0000",
			want:     true,
		},
		{
			name:     "Control_RFC1123_GMTPlus00",
			field:    "scheduled_at",
			recorded: "Sun, 27 Dec 2026 12:00:00 GMT+00",
			live:     "Mon, 28 Dec 2026 12:00:00 GMT+00",
			want:     true,
		},
		{
			name:        "Control_SyntheticNamedZone_IST_StillRefused",
			field:       "scheduled_at",
			recorded:    "Sun, 27 Dec 2026 12:00:00 IST",
			live:        "Mon, 28 Dec 2026 12:00:00 IST",
			want:        false,
			utcHostOnly: true,
		},
	}

	localName, localOff := recAt.In(time.Local).Zone()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.utcHostOnly && (localName == "IST" || localOff != 0) {
				t.Skipf("host TZ is %s (off=%d), skipping UTC-host synthetic-IST control", localName, localOff)
			}
			got := AdmitBareReceiptWriteDiffWithOptions(tc.field, tc.recorded, tc.live, optsFor(tc.field))
			if got != tc.want {
				t.Fatalf("AdmitBareReceiptWriteDiffWithOptions(%q, %q, %q) = %v, want %v (TZ=%s)",
					tc.field, tc.recorded, tc.live, got, tc.want, time.Local.String())
			}
		})
	}
}
