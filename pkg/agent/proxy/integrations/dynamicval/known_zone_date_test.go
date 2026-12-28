package dynamicval

import (
	"testing"
	"time"
)

func TestSameClockDateInKnownZonesAndRank(t *testing.T) {
	origLocal := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = origLocal })

	ist := time.FixedZone("IST", 5*3600+30*60)

	t.Run("straddle_utc1345_and_utc0100_orders_known_zone_before_phantom_offset", func(t *testing.T) {
		cases := []struct {
			name     string
			recAt    time.Time
			now      time.Time
			recYest  string
			recToday string
			liveYest string
			liveTod  string
		}{
			{
				name:     "utc1345_iso",
				recAt:    time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
				now:      time.Date(2026, 12, 26, 10, 30, 0, 0, time.UTC),
				recYest:  "2026-12-23",
				recToday: "2026-12-24",
				liveYest: "2026-12-25",
				liveTod:  "2026-12-26",
			},
			{
				name:     "utc1345_nS",
				recAt:    time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
				now:      time.Date(2026, 12, 26, 10, 30, 0, 0, time.UTC),
				recYest:  "Dec 23, 2026",
				recToday: "Dec 24, 2026",
				liveYest: "Dec 25, 2026",
				liveTod:  "Dec 26, 2026",
			},
			{
				name:     "utc1345_L2s",
				recAt:    time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
				now:      time.Date(2026, 12, 26, 10, 30, 0, 0, time.UTC),
				recYest:  "year=2026/month=12/day=23",
				recToday: "year=2026/month=12/day=24",
				liveYest: "year=2026/month=12/day=25",
				liveTod:  "year=2026/month=12/day=26",
			},
			{
				name:     "utc1345_compact",
				recAt:    time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
				now:      time.Date(2026, 12, 26, 10, 30, 0, 0, time.UTC),
				recYest:  "20261223",
				recToday: "20261224",
				liveYest: "20261225",
				liveTod:  "20261226",
			},
			{
				name:     "utc0100_cross_midnight_iso",
				recAt:    time.Date(2026, 12, 25, 22, 51, 52, 0, time.UTC),
				now:      time.Date(2026, 12, 27, 23, 21, 52, 0, time.UTC),
				recYest:  "2026-12-24",
				recToday: "2026-12-25",
				liveYest: "2026-12-26",
				liveTod:  "2026-12-27",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				opts := Options{RecordedAt: tc.recAt, Now: tc.now, AppZone: time.UTC}
				if !SameClockDateInKnownZones(tc.recToday, tc.liveTod, opts) {
					t.Fatalf("recToday->liveTod must be known-zone")
				}
				if got := ClockDateZoneRank(tc.recToday, tc.liveTod, opts); got != DateZoneRankKnownZone {
					t.Fatalf("recToday->liveTod rank=%d, want %d", got, DateZoneRankKnownZone)
				}
				if !SameClockDateInKnownZones(tc.recYest, tc.liveYest, opts) {
					t.Fatalf("recYest->liveYest must be known-zone")
				}
				if got := ClockDateZoneRank(tc.recYest, tc.liveYest, opts); got != DateZoneRankKnownZone {
					t.Fatalf("recYest->liveYest rank=%d, want %d", got, DateZoneRankKnownZone)
				}
				// Cross pair: recYest -> liveTod fits SameClockDistance via phantom offset,
				// but NOT in any known zone -> rank 1.
				if !SameClockDistance(tc.recYest, tc.liveTod, opts) {
					t.Fatalf("expected SameClockDistance(recYest, liveTod)=true on straddle")
				}
				if SameClockDateInKnownZones(tc.recYest, tc.liveTod, opts) {
					t.Fatalf("recYest->liveTod must NOT be known-zone on straddle")
				}
				if got := ClockDateZoneRank(tc.recYest, tc.liveTod, opts); got != DateZoneRankOtherOffset {
					t.Fatalf("recYest->liveTod rank=%d, want %d", got, DateZoneRankOtherOffset)
				}
				// Opposite cross pair: recToday -> liveYest does not fit in any zone -> rank 2.
				if got := ClockDateZoneRank(tc.recToday, tc.liveYest, opts); got != DateZoneRankMismatch {
					t.Fatalf("recToday->liveYest rank=%d, want %d", got, DateZoneRankMismatch)
				}
			})
		}
	})

	t.Run("no_straddle_exact_same_time_of_day", func(t *testing.T) {
		opts := Options{
			RecordedAt: time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
		}
		if got := ClockDateZoneRank("2026-12-24", "2026-12-26", opts); got != DateZoneRankKnownZone {
			t.Fatalf("today->today rank=%d, want 0", got)
		}
		if got := ClockDateZoneRank("2026-12-23", "2026-12-26", opts); got != DateZoneRankMismatch {
			t.Fatalf("yest->today without straddle rank=%d, want 2", got)
		}
	})

	t.Run("ist_plus0530_across_midnight_and_0100_app_time", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 18, 45, 0, 0, time.UTC) // 2026-12-25 00:15 +05:30
		now := time.Date(2026, 12, 26, 18, 15, 0, 0, time.UTC)   // 2026-12-26 23:45 +05:30

		utcApp := Options{RecordedAt: recAt, Now: now, AppZone: time.UTC}
		if !SameClockDistance("2026-12-25", "2026-12-26", utcApp) {
			t.Fatalf("SameClockDistance must stay true for +05:30 across midnight")
		}
		if got := ClockDateZoneRank("2026-12-25", "2026-12-26", utcApp); got != DateZoneRankOtherOffset {
			t.Fatalf("UTC app seeing +05:30 across midnight rank=%d, want 1", got)
		}

		learned := Options{RecordedAt: recAt, Now: now, AppZone: ist}
		if !SameClockDateInKnownZones("2026-12-25", "2026-12-26", learned) {
			t.Fatalf("learned AppZone +05:30 must be known-zone")
		}
		if got := ClockDateZoneRank("2026-12-25", "2026-12-26", learned); got != DateZoneRankKnownZone {
			t.Fatalf("learned +05:30 across midnight rank=%d, want 0", got)
		}

		// App in +05:30 beside UTC agent at 01:00 app time (19:30 UTC):
		// recorded at 15:30 +05:30 (10:00 UTC) with yesterday="2026-12-24" and
		// today="2026-12-25"; replayed at 2026-12-28 01:00 +05:30 (2026-12-27 19:30 UTC)
		// asking app-yesterday "2026-12-27" (which equals agent-UTC today).
		recDay := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		now0100 := time.Date(2026, 12, 27, 19, 30, 0, 0, time.UTC)

		istOpts := Options{RecordedAt: recDay, Now: now0100, AppZone: ist}
		if got := ClockDateZoneRank("2026-12-24", "2026-12-27", istOpts); got != DateZoneRankKnownZone {
			t.Fatalf("AppZone +05:30 right day rank=%d, want 0", got)
		}
		if got := ClockDateZoneRank("2026-12-25", "2026-12-27", istOpts); got != DateZoneRankOtherOffset {
			t.Fatalf("AppZone +05:30 wrong UTC-only day rank=%d, want 1", got)
		}

		// Unknown app zone (AppZone == nil): never guesses agent UTC over +05:30;
		// both valid SameClockDistance candidates share rank 0 (recorded order).
		unknownOpts := Options{RecordedAt: recDay, Now: now0100}
		if got := ClockDateZoneRank("2026-12-24", "2026-12-27", unknownOpts); got != DateZoneRankKnownZone {
			t.Fatalf("unknown zone valid +05:30 day rank=%d, want 0", got)
		}
		if got := ClockDateZoneRank("2026-12-25", "2026-12-27", unknownOpts); got != DateZoneRankKnownZone {
			t.Fatalf("unknown zone valid UTC day rank=%d, want 0", got)
		}
		if got := ClockDateZoneRank("2026-12-24", "2026-12-28", unknownOpts); got != DateZoneRankMismatch {
			t.Fatalf("unknown zone impossible distance rank=%d, want 2", got)
		}

		// Unknown app zone, equal dates (same day and cross-day, including
		// whitespace-padded equals): must be rank 0 (never rank 2).
		sameDayUnknown := Options{
			RecordedAt: recDay,
			Now:        recDay.Add(30 * time.Minute),
		}
		if !SameClockDateInKnownZones("2026-12-25", "2026-12-25", sameDayUnknown) {
			t.Fatalf("unknown zone same-day equal date must return true")
		}
		if got := ClockDateZoneRank("2026-12-25", "2026-12-25", sameDayUnknown); got != DateZoneRankKnownZone {
			t.Fatalf("unknown zone same-day equal date rank=%d, want 0", got)
		}
		if got := ClockDateZoneRank(" 2026-12-25 ", "2026-12-25", sameDayUnknown); got != DateZoneRankKnownZone {
			t.Fatalf("unknown zone padded equal date rank=%d, want 0", got)
		}
		if got := ClockDateZoneRank("2026-12-20", "2026-12-20", unknownOpts); got != DateZoneRankKnownZone {
			t.Fatalf("unknown zone static equal date rank=%d, want 0", got)
		}

		// Known app zone (+05:30), fixed/static equal date replayed days later
		// (e.g. birth date dob='1990-05-01' or slot_day='2026-12-30' beside a
		// moved today's date): MUST return true / rank 0 (never rank 2).
		if !SameClockDateInKnownZones("1990-05-01", "1990-05-01", istOpts) {
			t.Fatalf("known IST zone equal birth date must return true")
		}
		if got := ClockDateZoneRank("1990-05-01", "1990-05-01", istOpts); got != DateZoneRankKnownZone {
			t.Fatalf("known IST zone equal birth date rank=%d, want 0", got)
		}
		if got := ClockDateZoneRank(" 2026-12-30 ", "2026-12-30", istOpts); got != DateZoneRankKnownZone {
			t.Fatalf("known IST zone padded equal date rank=%d, want 0", got)
		}
	})

	t.Run("non_day_values_and_zero_clocks_return_known_zone", func(t *testing.T) {
		opts := Options{
			RecordedAt: time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 26, 10, 30, 0, 0, time.UTC),
		}
		if !SameClockDateInKnownZones("2026-12-24T10:00:00Z", "2026-12-26T10:30:00Z", opts) {
			t.Fatalf("full timestamp must return true")
		}
		if got := ClockDateZoneRank("alpha", "beta", opts); got != DateZoneRankKnownZone {
			t.Fatalf("non-date rank=%d, want 0", got)
		}
		if got := ClockDateZoneRank("2026-12-23", "2026-12-26", Options{}); got != DateZoneRankKnownZone {
			t.Fatalf("zero clock rank=%d, want 0", got)
		}
	})
}
