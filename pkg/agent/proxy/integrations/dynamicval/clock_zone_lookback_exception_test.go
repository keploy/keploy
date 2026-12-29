package dynamicval

import (
	"testing"
	"time"
)

func TestClockZone_PositiveOffsetLookbackAndStartFieldsAllowedWithoutPinning(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 14, 0, 7, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)
	nyLoc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("LoadLocation(America/New_York): %v", err)
	}
	tokyoLoc, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatalf("LoadLocation(Asia/Tokyo): %v", err)
	}

	t.Run("positive_real_zone_ist_to_utc_allowed_without_pinning", func(t *testing.T) {
		for _, zoneCase := range []struct {
			name string
			loc  *time.Location
		}{
			{"utc_app_zone", time.UTC},
			{"nil_app_zone", nil},
		} {
			for _, field := range []string{"since", "from", "after", "start", "startTime", "start_time", "start_at", "updated_since", "created_after"} {
				t.Run(zoneCase.name+"/"+field, func(t *testing.T) {
					pin := NewClockZonePin()
					opts := Options{
						RecordedAt:   recAt,
						Now:          now,
						FieldName:    field,
						AppZone:      zoneCase.loc,
						ClockZonePin: pin,
					}
					rec := "2026-12-24T19:30:07"
					live := "2026-12-26T10:00:05"
					if OutsideToInsideClockMismatchWithOptions(`{"`+field+`":"`+rec+`"}`, recAt, `{"`+field+`":"`+live+`"}`, now, opts) {
						t.Fatalf("%s (%s): positive real-world IST->UTC look-back/start now must pass outside clock door", zoneCase.name, field)
					}
					if !MatchTimestamp(rec, live, opts) {
						t.Fatalf("%s (%s): positive real-world IST->UTC look-back/start now must pass MatchTimestamp", zoneCase.name, field)
					}
					if v, k, msg := MatchFieldValueVerdict(field, rec, live, opts); v != VerdictAppMinted || k != KindTimestamp {
						t.Fatalf("%s (%s): MatchFieldValueVerdict = (%v, %v, %q), want (VerdictAppMinted, KindTimestamp)", zoneCase.name, field, v, k, msg)
					}
					if z1, z2, pinned := pin.Pair(); pinned {
						t.Fatalf("%s (%s): look-back/start exception must NEVER set ClockZonePin, got (%d, %d)", zoneCase.name, field, z1, z2)
					}
				})
			}
		}
	})

	t.Run("positive_real_zone_ist_to_nyc_with_app_zone_allowed_without_pinning", func(t *testing.T) {
		pin := NewClockZonePin()
		opts := Options{
			RecordedAt:   recAt,
			Now:          now,
			FieldName:    "since",
			AppZone:      nyLoc,
			ClockZonePin: pin,
		}
		rec := "2026-12-24T19:30:07"
		live := "2026-12-26T05:00:05"
		if OutsideToInsideClockMismatchWithOptions(`{"since":"`+rec+`"}`, recAt, `{"since":"`+live+`"}`, now, opts) {
			t.Fatal("IST->NYC since=local now with NY AppZone must pass outside clock door")
		}
		if !MatchTimestamp(rec, live, opts) {
			t.Fatal("IST->NYC since=local now with NY AppZone must pass MatchTimestamp")
		}
		if z1, z2, pinned := pin.Pair(); pinned {
			t.Fatalf("IST->NYC since exception must NEVER set ClockZonePin, got (%d, %d)", z1, z2)
		}
	})

	t.Run("blocked_end_before_until_to_and_expiry_fields_stay_refused", func(t *testing.T) {
		for _, field := range []string{"end", "endTime", "to", "until", "before", "expiresAt", "notAfter", "expire_after", "start_before", "from_until", "scheduled_start"} {
			t.Run(field, func(t *testing.T) {
				pin := NewClockZonePin()
				opts := Options{
					RecordedAt:   recAt,
					Now:          now,
					FieldName:    field,
					AppZone:      time.UTC,
					ClockZonePin: pin,
				}
				rec := "2026-12-24T19:30:07"
				live := "2026-12-26T10:00:05"
				if !OutsideToInsideClockMismatchWithOptions(`{"`+field+`":"`+rec+`"}`, recAt, `{"`+field+`":"`+live+`"}`, now, opts) {
					t.Fatalf("%s: blocked field must stay refused by outside clock door", field)
				}
				if MatchTimestamp(rec, live, opts) {
					t.Fatalf("%s: blocked field must stay refused by MatchTimestamp", field)
				}
				if z1, z2, pinned := pin.Pair(); pinned {
					t.Fatalf("%s: blocked field must not pin ClockZonePin, got (%d, %d)", field, z1, z2)
				}
			})
		}
	})

	t.Run("us_to_utc_and_non_real_offsets_and_non_now_live_stay_refused", func(t *testing.T) {
		cases := []struct {
			name    string
			field   string
			rec     string
			live    string
			appZone *time.Location
		}{
			// Negative offset (US EST -05:00 -> UTC) cannot be told from changed look-back.
			{"us_est_to_utc_since", "since", "2026-12-24T09:00:07", "2026-12-26T10:00:05", time.UTC},
			{"us_est_to_utc_from", "from", "2026-12-24T09:00:07", "2026-12-26T10:00:05", time.UTC},
			{"us_est_to_utc_after", "after", "2026-12-24T09:00:07", "2026-12-26T10:00:05", time.UTC},
			// Changed UTC look-back window (-1h -> now).
			{"utc_minus_1h_to_now_since", "since", "2026-12-24T13:00:07", "2026-12-26T10:00:05", time.UTC},
			// Non-real-world positive offset (+02:15, qh=9).
			{"non_real_world_positive_offset", "since", "2026-12-24T16:15:07", "2026-12-26T10:00:05", time.UTC},
			// Live value not "now" (+1h -> +2h, +5:30 -> -1h).
			{"startTime_plus_1h_to_plus_2h", "startTime", "2026-12-24T15:00:07", "2026-12-26T12:00:05", time.UTC},
			{"ist_since_to_utc_minus_1h", "since", "2026-12-24T19:30:07", "2026-12-26T09:00:05", time.UTC},
			// Tokyo (+09:00) app zone: recorded +05:30 is -3h30m BEHIND Tokyo's clock.
			{"tokyo_app_zone_lookback_behind_local_clock", "since", "2026-12-24T19:30:07", "2026-12-26T19:00:05", tokyoLoc},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				pin := NewClockZonePin()
				opts := Options{
					RecordedAt:   recAt,
					Now:          now,
					FieldName:    tc.field,
					AppZone:      tc.appZone,
					ClockZonePin: pin,
				}
				if !OutsideToInsideClockMismatchWithOptions(`{"`+tc.field+`":"`+tc.rec+`"}`, recAt, `{"`+tc.field+`":"`+tc.live+`"}`, now, opts) {
					t.Fatalf("%s: expected outside clock door refusal", tc.name)
				}
				if MatchTimestamp(tc.rec, tc.live, opts) {
					t.Fatalf("%s: expected MatchTimestamp refusal", tc.name)
				}
				if z1, z2, pinned := pin.Pair(); pinned {
					t.Fatalf("%s: refused pair must not pin ClockZonePin, got (%d, %d)", tc.name, z1, z2)
				}
			})
		}
	})

	t.Run("india_start_end_window_ending_now_stays_refused", func(t *testing.T) {
		pin := NewClockZonePin()
		opts := Options{
			RecordedAt:   recAt,
			Now:          now,
			AppZone:      time.UTC,
			ClockZonePin: pin,
		}
		recWin := `{"start":"2026-12-24T18:30:07","end":"2026-12-24T19:30:07"}`
		liveWin := `{"start":"2026-12-26T09:00:05","end":"2026-12-26T10:00:05"}`
		if !OutsideToInsideClockMismatchWithOptions(recWin, recAt, liveWin, now, opts) {
			t.Fatal("India start/end window ending now without prior pin must stay refused")
		}
		if z1, z2, pinned := pin.Pair(); pinned {
			t.Fatalf("refused India start/end window must not pin ClockZonePin, got (%d, %d)", z1, z2)
		}
	})
}
