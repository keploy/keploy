package dynamicval

import (
	"sync"
	"testing"
	"time"
)

func TestClockZone_DockerToCIAndCIToDocker(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)
	oct20 := time.Date(2026, 10, 20, 10, 0, 0, 0, time.UTC)
	dec26 := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)

	t.Run("docker_kolkata_to_ci_utc_naive_allowed_and_pinned", func(t *testing.T) {
		pin := NewClockZonePin()
		rec := "2026-12-25 15:30:00.123"
		live := "2026-12-26 10:00:05.456"
		opts := Options{RecordedAt: recAt, Now: now, FieldName: "last_seen_at", ClockZonePin: pin}

		if !MatchTimestamp(rec, live, opts) {
			t.Fatal("expected MatchTimestamp to allow Docker(+05:30) -> CI(UTC) naive local timestamp")
		}
		if v, kind, _ := MatchValueVerdict(rec, live, opts); v != VerdictAppMinted || kind != KindTimestamp {
			t.Fatalf("MatchValueVerdict = (%v, %v), want (VerdictAppMinted, KindTimestamp)", v, kind)
		}
		z1, z2, pinned := pin.Pair()
		if !pinned || z1 != 22 || z2 != 0 {
			t.Fatalf("pin.Pair() = (%d, %d, %v), want (22, 0, true)", z1, z2, pinned)
		}
		if !SameClockDistanceAcrossZones(rec, recAt, live, now) {
			t.Fatal("expected SameClockDistanceAcrossZones to allow Docker(+05:30) -> CI(UTC)")
		}
		if OutsideToInsideClockMismatchWithOptions(rec, recAt, live, now, opts) {
			t.Fatal("expected OutsideToInsideClockMismatch to allow Docker(+05:30) -> CI(UTC)")
		}
		// Control expiry (+1h -> +1h) under pinned (+22, 0) passes; expmore (+1h -> +2h) fails.
		expOpts := Options{RecordedAt: recAt, Now: now, FieldName: "expires_at", ClockZonePin: pin}
		if !MatchTimestamp("2026-12-25 16:30:00", "2026-12-26 11:00:05", expOpts) {
			t.Fatal("expected +1h -> +1h expiry control under pinned (+22, 0) to pass")
		}
		if MatchTimestamp("2026-12-25 16:30:00", "2026-12-26 12:00:05", expOpts) {
			t.Fatal("expected +1h -> +2h expmore under pinned (+22, 0) to be refused")
		}
		if !OutsideToInsideClockMismatchWithOptions("2026-12-25 16:30:00", recAt, "2026-12-26 12:00:05", now, expOpts) {
			t.Fatal("expected +1h -> +2h expmore under pinned (+22, 0) to be refused by outside door")
		}
	})

	t.Run("ci_utc_to_docker_kolkata_naive_allowed_and_pinned", func(t *testing.T) {
		pin := NewClockZonePin()
		rec := "2026-12-25 10:00:00.123"
		live := "2026-12-26 15:30:05.456"
		opts := Options{RecordedAt: recAt, Now: now, FieldName: "last_seen_at", ClockZonePin: pin}

		if !MatchTimestamp(rec, live, opts) {
			t.Fatal("expected MatchTimestamp to allow CI(UTC) -> Docker(+05:30) naive local timestamp")
		}
		if v, kind, _ := MatchValueVerdict(rec, live, opts); v != VerdictAppMinted || kind != KindTimestamp {
			t.Fatalf("MatchValueVerdict = (%v, %v), want (VerdictAppMinted, KindTimestamp)", v, kind)
		}
		z1, z2, pinned := pin.Pair()
		if !pinned || z1 != 0 || z2 != 22 {
			t.Fatalf("pin.Pair() = (%d, %d, %v), want (0, 22, true)", z1, z2, pinned)
		}
		if !SameClockDistanceAcrossZones(rec, recAt, live, now) {
			t.Fatal("expected SameClockDistanceAcrossZones to allow CI(UTC) -> Docker(+05:30)")
		}
		if OutsideToInsideClockMismatchWithOptions(rec, recAt, live, now, opts) {
			t.Fatal("expected OutsideToInsideClockMismatch to allow CI(UTC) -> Docker(+05:30)")
		}
	})

	t.Run("berlin_dst_pinned_and_conflicting_pair_refused", func(t *testing.T) {
		pin := NewClockZonePin()
		opts := Options{RecordedAt: oct20, Now: dec26, FieldName: "last_seen_at", ClockZonePin: pin}
		if !MatchTimestamp("2026-10-20 12:00:00.123", "2026-12-26 11:00:05.456", opts) {
			t.Fatal("expected Berlin CEST->CET naive timestamp to match and pin")
		}
		z1, z2, pinned := pin.Pair()
		if !pinned || z1 != 8 || z2 != 4 {
			t.Fatalf("pin.Pair() = (%d, %d, %v), want (8, 4, true)", z1, z2, pinned)
		}
		// Conflicting pair (0, 0) or (+22, 0) must be refused once (+8, +4) is pinned.
		if MatchTimestamp("2026-10-20 10:00:00", "2026-12-26 10:00:05", opts) {
			t.Fatal("expected conflicting UTC (0, 0) pair to be refused after (+8, +4) pin")
		}
		if !OutsideToInsideClockMismatchWithOptions("2026-10-20 10:00:00", oct20, "2026-12-26 10:00:05", dec26, opts) {
			t.Fatal("expected outside door to refuse conflicting (0, 0) pair after (+8, +4) pin")
		}
	})

	t.Run("expmore_utc_plus1h_to_plus2h_refused_and_control_allowed", func(t *testing.T) {
		recPlus1h := "2026-12-25 11:00:00"
		livePlus1h := "2026-12-26 11:00:05"
		livePlus2h := "2026-12-26 12:00:05"

		for _, field := range []string{"expires_at", ""} {
			pin := NewClockZonePin()
			opts := Options{RecordedAt: recAt, Now: now, FieldName: field, ClockZonePin: pin}
			if MatchTimestamp(recPlus1h, livePlus2h, opts) {
				t.Fatalf("expmore (+1h -> +2h, field=%q) must stay refused by MatchTimestamp", field)
			}
			if !OutsideToInsideClockMismatchWithOptions(recPlus1h, recAt, livePlus2h, now, opts) {
				t.Fatalf("expmore (+1h -> +2h, field=%q) must stay refused by OutsideToInsideClockMismatch", field)
			}
			if _, _, pinned := pin.Pair(); pinned {
				t.Fatalf("refused expmore (field=%q) must not pin ClockZonePin", field)
			}
			if !MatchTimestamp(recPlus1h, livePlus1h, opts) {
				t.Fatalf("expmore control (+1h -> +1h, field=%q) must stay allowed by MatchTimestamp", field)
			}
			if OutsideToInsideClockMismatchWithOptions(recPlus1h, recAt, livePlus1h, now, opts) {
				t.Fatalf("expmore control (+1h -> +1h, field=%q) must stay allowed by OutsideToInsideClockMismatch", field)
			}
		}
		if SameClockDistanceAcrossZones(recPlus1h, recAt, livePlus2h, now) {
			t.Fatal("expmore (+1h -> +2h) must stay refused by SameClockDistanceAcrossZones")
		}
	})

	t.Run("guard_a_expiry_deadline_ttl_future_fields_never_pin", func(t *testing.T) {
		expiryFields := []string{
			"expires_at", "expiresAt", "expire_time", "expiry", "expiryDate",
			"exp", "valid_until", "validUntil", "not_after", "notAfter",
			"deadline", "deadline_at", "due_at", "due_date", "ttl",
			"scheduled_at", "scheduledFor", "next_run", "next_run_at",
			"run_at", "end_at", "ends_at", "until", "body.expires_at",
		}
		for _, field := range expiryFields {
			pin := NewClockZonePin()
			opts := Options{RecordedAt: recAt, Now: now, FieldName: field, ClockZonePin: pin}
			// Even with z2 == 0, an expiry field must NEVER establish/pin a zone shift.
			if MatchTimestamp("2026-12-25 15:30:00", "2026-12-26 10:00:05", opts) {
				t.Fatalf("expiry/future field %q must not establish an unpinned zone shift", field)
			}
			if !OutsideToInsideClockMismatchWithOptions("2026-12-25 15:30:00", recAt, "2026-12-26 10:00:05", now, opts) {
				t.Fatalf("outside door must refuse unpinned zone shift on expiry/future field %q", field)
			}
			if _, _, pinned := pin.Pair(); pinned {
				t.Fatalf("expiry/future field %q must never pin ClockZonePin", field)
			}
		}
	})

	t.Run("guard_c_utc_pins_zero_zero_and_refuses_later_shift_and_mixed_json_expmore", func(t *testing.T) {
		pin := NewClockZonePin()
		// Step 1: UTC current-time naive timestamp pins (0, 0).
		optsUTC := Options{RecordedAt: recAt, Now: now, FieldName: "created_at", ClockZonePin: pin}
		if !MatchTimestamp("2026-12-25 10:00:00", "2026-12-26 10:00:05", optsUTC) {
			t.Fatal("expected UTC current-time naive timestamp to match")
		}
		z1, z2, pinned := pin.Pair()
		if !pinned || z1 != 0 || z2 != 0 {
			t.Fatalf("UTC match pin = (%d, %d, %v), want (0, 0, true)", z1, z2, pinned)
		}
		// Step 2: subsequent Kolkata->UTC naive timestamp must now be REFUSED.
		if MatchTimestamp("2026-12-25 15:30:00", "2026-12-26 10:00:05", optsUTC) {
			t.Fatal("expected (+22, 0) to be refused once (0, 0) is pinned")
		}
		if !OutsideToInsideClockMismatchWithOptions("2026-12-25 15:30:00", recAt, "2026-12-26 10:00:05", now, optsUTC) {
			t.Fatal("expected outside door to refuse (+22, 0) once (0, 0) is pinned")
		}

		// Single JSON object containing BOTH created_at AND expires_at:
		// UTC expmore (+1h -> +2h) refused; Docker->CI control (+1h -> +1h) allowed deterministically.
		for i := 0; i < 20; i++ {
			pinExp := NewClockZonePin()
			recBad := `{"expires_at":"2026-12-25 11:00:00","created_at":"2026-12-25 10:00:00"}`
			liveBad := `{"expires_at":"2026-12-26 12:00:05","created_at":"2026-12-26 10:00:05"}`
			if !OutsideToInsideClockMismatchWithOptions(recBad, recAt, liveBad, now, Options{RecordedAt: recAt, Now: now, ClockZonePin: pinExp}) {
				t.Fatalf("iter %d: expected JSON with created_at + expmore expires_at to be refused", i)
			}

			pinCtrl := NewClockZonePin()
			recCtrl := `{"expires_at":"2026-12-25 16:30:00","created_at":"2026-12-25 15:30:00"}`
			liveCtrl := `{"expires_at":"2026-12-26 11:00:05","created_at":"2026-12-26 10:00:05"}`
			if OutsideToInsideClockMismatchWithOptions(recCtrl, recAt, liveCtrl, now, Options{RecordedAt: recAt, Now: now, ClockZonePin: pinCtrl}) {
				t.Fatalf("iter %d: expected JSON with Docker->CI created_at + control expires_at to be allowed", i)
			}
		}
	})

	t.Run("explicit_offset_and_bare_dates_never_use_zone_pin", func(t *testing.T) {
		pin := NewClockZonePin()
		opts := Options{RecordedAt: recAt, Now: now, FieldName: "created_at", ClockZonePin: pin}
		// Explicit Z offset differing by 5h30m must stay refused and never pin.
		if MatchTimestamp("2026-12-25T15:30:00Z", "2026-12-26T10:00:05Z", opts) {
			t.Fatal("explicit-offset RFC3339 timestamps must not use naive ClockZonePin")
		}
		if _, _, pinned := pin.Pair(); pinned {
			t.Fatal("explicit-offset timestamps must never pin ClockZonePin")
		}
		// Bare date must never pin ClockZonePin.
		if !MatchTimestamp("2026-12-25", "2026-12-26", opts) {
			t.Fatal("expected today bare date to match")
		}
		if _, _, pinned := pin.Pair(); pinned {
			t.Fatal("bare calendar dates must never pin ClockZonePin")
		}
	})

	t.Run("same_clock_distance_midnight_wrap_docker_kolkata_to_ci_utc", func(t *testing.T) {
		// 2026-12-25 22:00Z is 2026-12-26 03:30 IST (+05:30); live 2026-12-26 22:00Z is 2026-12-26 22:00 UTC.
		recLate := time.Date(2026, 12, 25, 22, 0, 0, 0, time.UTC)
		nowLate := time.Date(2026, 12, 26, 22, 0, 5, 0, time.UTC)
		pin := NewClockZonePin()
		opts := Options{RecordedAt: recLate, Now: nowLate, FieldName: "last_seen_at", ClockZonePin: pin}
		if !SameClockDistance("2026-12-26 03:30:00", "2026-12-26 22:00:05", opts) {
			t.Fatal("expected SameClockDistance to allow Docker->CI midnight-crossing naive timestamp")
		}
	})

	t.Run("concurrent_pin_race_safety", func(t *testing.T) {
		pin := NewClockZonePin()
		var wg sync.WaitGroup
		for i := 0; i < 32; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				opts := Options{RecordedAt: recAt, Now: now, FieldName: "last_seen_at", ClockZonePin: pin}
				if id%2 == 0 {
					_ = MatchTimestamp("2026-12-25 15:30:00", "2026-12-26 10:00:05", opts)
				} else {
					_ = OutsideToInsideClockMismatchWithOptions("2026-12-25 15:30:00", recAt, "2026-12-26 10:00:05", now, opts)
				}
				_, _, _ = pin.Pair()
			}(i)
		}
		wg.Wait()
		z1, z2, pinned := pin.Pair()
		if !pinned || z1 != 22 || z2 != 0 {
			t.Fatalf("after concurrent race: pin = (%d, %d, %v), want (22, 0, true)", z1, z2, pinned)
		}
	})
}
