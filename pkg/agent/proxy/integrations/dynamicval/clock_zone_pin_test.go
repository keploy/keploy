package dynamicval

import (
	"strconv"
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
		ist := time.FixedZone("IST", 5*3600+30*60)
		if !SameClockDistanceAcrossZones(rec, recAt.In(ist), live, now) {
			t.Fatal("expected SameClockDistanceAcrossZones to allow IST -> UTC when zone is present")
		}
		if OutsideToInsideClockMismatchWithOptions(rec, recAt, live, now, opts) {
			t.Fatal("expected OutsideToInsideClockMismatch to allow Docker(+05:30) -> CI(UTC)")
		}
		// Embedded ts: token with 1h mismatch stays refused even with an unpinned ClockZonePin.
		if !OutsideToInsideClockMismatchWithOptions("ts:2026-12-26 00:05:07", time.Date(2026, 12, 26, 0, 5, 7, 0, time.UTC), "ts:2026-12-25 23:05:12", time.Date(2026, 12, 26, 0, 5, 12, 0, time.UTC), Options{ClockZonePin: NewClockZonePin()}) {
			t.Fatal("expected embedded ts: 1h mismatch to stay refused with unpinned ClockZonePin")
		}
		// Control expiry (+1h -> +1h) under pinned (+22, 0) passes; extended expiry (+1h -> +2h) fails.
		expOpts := Options{RecordedAt: recAt, Now: now, FieldName: "expires_at", ClockZonePin: pin}
		if !MatchTimestamp("2026-12-25 16:30:00", "2026-12-26 11:00:05", expOpts) {
			t.Fatal("expected +1h -> +1h expiry control under pinned (+22, 0) to pass")
		}
		if MatchTimestamp("2026-12-25 16:30:00", "2026-12-26 12:00:05", expOpts) {
			t.Fatal("expected +1h -> +2h extended expiry under pinned (+22, 0) to be refused")
		}
		if !OutsideToInsideClockMismatchWithOptions("2026-12-25 16:30:00", recAt, "2026-12-26 12:00:05", now, expOpts) {
			t.Fatal("expected +1h -> +2h extended expiry under pinned (+22, 0) to be refused by outside door")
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
		ist := time.FixedZone("IST", 5*3600+30*60)
		if !SameClockDistanceAcrossZones(rec, recAt, live, now.In(ist)) {
			t.Fatal("expected SameClockDistanceAcrossZones to allow UTC -> IST when zone is present")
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
		// Same-zone UTC (0, 0) stays allowed after (+8, +4) pin; conflicting
		// cross-zone pair (+22, 0) must be refused.
		if !MatchTimestamp("2026-10-20 10:00:00", "2026-12-26 10:00:05", opts) {
			t.Fatal("expected same-zone UTC (0, 0) pair to stay allowed after (+8, +4) pin")
		}
		if MatchTimestamp("2026-10-20 15:30:00", "2026-12-26 10:00:05", opts) {
			t.Fatal("expected conflicting cross-zone (+22, 0) pair to be refused after (+8, +4) pin")
		}
		if !OutsideToInsideClockMismatchWithOptions("2026-10-20 15:30:00", oct20, "2026-12-26 10:00:05", dec26, opts) {
			t.Fatal("expected outside door to refuse conflicting cross-zone (+22, 0) pair after (+8, +4) pin")
		}
	})

	t.Run("extended_expiry_utc_plus1h_to_plus2h_refused_and_control_allowed", func(t *testing.T) {
		recPlus1h := "2026-12-25 11:00:00"
		livePlus1h := "2026-12-26 11:00:05"
		livePlus2h := "2026-12-26 12:00:05"

		for _, field := range []string{"expires_at", ""} {
			pin := NewClockZonePin()
			opts := Options{RecordedAt: recAt, Now: now, FieldName: field, ClockZonePin: pin}
			if MatchTimestamp(recPlus1h, livePlus2h, opts) {
				t.Fatalf("extended expiry (+1h -> +2h, field=%q) must stay refused by MatchTimestamp", field)
			}
			if !OutsideToInsideClockMismatchWithOptions(recPlus1h, recAt, livePlus2h, now, opts) {
				t.Fatalf("extended expiry (+1h -> +2h, field=%q) must stay refused by OutsideToInsideClockMismatch", field)
			}
			if _, _, pinned := pin.Pair(); pinned {
				t.Fatalf("refused extended expiry (field=%q) must not pin ClockZonePin", field)
			}
			if !MatchTimestamp(recPlus1h, livePlus1h, opts) {
				t.Fatalf("expiry control (+1h -> +1h, field=%q) must stay allowed by MatchTimestamp", field)
			}
			if OutsideToInsideClockMismatchWithOptions(recPlus1h, recAt, livePlus1h, now, opts) {
				t.Fatalf("expiry control (+1h -> +1h, field=%q) must stay allowed by OutsideToInsideClockMismatch", field)
			}
		}
		if SameClockDistanceAcrossZones(recPlus1h, recAt, livePlus2h, now) {
			t.Fatal("extended expiry (+1h -> +2h) must stay refused by SameClockDistanceAcrossZones")
		}
	})

	t.Run("expiry_fields_never_pin", func(t *testing.T) {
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

	t.Run("mixed_json_extended_expiry_and_conflicting_cross_zone_refused", func(t *testing.T) {
		pin := NewClockZonePin()
		// Step 1: UTC current-time naive timestamp passes without pinning.
		optsUTC := Options{RecordedAt: recAt, Now: now, FieldName: "created_at", ClockZonePin: pin}
		if !MatchTimestamp("2026-12-25 10:00:00", "2026-12-26 10:00:05", optsUTC) {
			t.Fatal("expected UTC current-time naive timestamp to match")
		}
		if _, _, pinned := pin.Pair(); pinned {
			t.Fatal("same-zone UTC match must not pin ClockZonePin")
		}
		// Step 2: Kolkata->UTC pins (+22, 0), and a second different cross-zone (+8, 0) is refused.
		if !MatchTimestamp("2026-12-25 15:30:00", "2026-12-26 10:00:05", optsUTC) {
			t.Fatal("expected (+22, 0) to match and pin")
		}
		if MatchTimestamp("2026-12-25 12:00:00", "2026-12-26 10:00:05", optsUTC) {
			t.Fatal("expected conflicting cross-zone (+8, 0) to be refused once (+22, 0) is pinned")
		}
		if !OutsideToInsideClockMismatchWithOptions("2026-12-25 12:00:00", recAt, "2026-12-26 10:00:05", now, optsUTC) {
			t.Fatal("expected outside door to refuse conflicting cross-zone (+8, 0) once (+22, 0) is pinned")
		}

		// Single JSON object containing BOTH created_at AND expires_at:
		// UTC extended expiry (+1h -> +2h) refused; Docker->CI control (+1h -> +1h) allowed deterministically.
		for i := 0; i < 20; i++ {
			pinExp := NewClockZonePin()
			recBad := `{"expires_at":"2026-12-25 11:00:00","created_at":"2026-12-25 10:00:00"}`
			liveBad := `{"expires_at":"2026-12-26 12:00:05","created_at":"2026-12-26 10:00:05"}`
			if !OutsideToInsideClockMismatchWithOptions(recBad, recAt, liveBad, now, Options{RecordedAt: recAt, Now: now, ClockZonePin: pinExp}) {
				t.Fatalf("iter %d: expected JSON with created_at + extended expires_at to be refused", i)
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

func TestDynamicVal_HostRenameThreadPoolAndCountdownSeconds(t *testing.T) {
	t.Run("host_rename_plain_words_unclear_while_non_host_and_known_refused", func(t *testing.T) {
		for _, field := range []string{"host", "hostname", "host_name", "node", "node_name", "instance", "instance_name", "body.host"} {
			v, _, _ := MatchFieldValueVerdict(field, "devbox", "builder", Options{})
			if v != VerdictUnclear {
				t.Fatalf("host field %q (devbox -> builder) = %v, want VerdictUnclear", field, v)
			}
		}
		// Non-host plain words stay refused.
		for _, field := range []string{"user", "name", "author", ""} {
			v, _, _ := MatchFieldValueVerdict(field, "alice", "bob", Options{})
			if v != VerdictDifferent {
				t.Fatalf("non-host field %q (alice -> bob) = %v, want VerdictDifferent", field, v)
			}
		}
		// Known or inbound host values stay refused.
		vKnown, _, _ := MatchFieldValueVerdict("host", "devbox", "builder", Options{
			IsKnownValue: func(v string) bool { return v == "builder" },
		})
		if vKnown != VerdictDifferent {
			t.Fatalf("known host builder = %v, want VerdictDifferent", vKnown)
		}
		vInbound, _, _ := MatchFieldValueVerdict("host", "devbox", "builder", Options{
			IsInboundFieldValue: func(f, v string) bool { return f == "host" && v == "devbox" },
		})
		if vInbound != VerdictDifferent {
			t.Fatalf("inbound host devbox = %v, want VerdictDifferent", vInbound)
		}
	})

	t.Run("thread_worker_pool_labels_bypass_recorded_only_not_inbound", func(t *testing.T) {
		recordedOnly := Options{
			IsKnownRecordedValue: func(v string) bool { return v == "http-nio-8080-exec-2" || v == "worker-12" },
		}
		for _, tc := range []struct {
			field, rec, live string
		}{
			{"thread", "http-nio-8080-exec-1", "http-nio-8080-exec-2"},
			{"thread_name", "http-nio-8080-exec-1", "http-nio-8080-exec-2"},
			{"worker", "worker-1", "worker-12"},
			{"worker_name", "worker-1", "worker-12"},
			{"worker_id", "worker-1", "worker-12"},
		} {
			v, _, _ := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, recordedOnly)
			if v != VerdictUnclear {
				t.Fatalf("thread/worker field %q (%q -> %q) = %v, want VerdictUnclear", tc.field, tc.rec, tc.live, v)
			}
		}
		// Must stay refused when live value came from inbound or prior answer (IsKnownValue).
		vInbound := Options{
			IsKnownValue:         func(v string) bool { return v == "http-nio-8080-exec-2" },
			IsKnownRecordedValue: func(v string) bool { return v == "http-nio-8080-exec-2" },
		}
		if v, _, _ := MatchFieldValueVerdict("thread", "http-nio-8080-exec-1", "http-nio-8080-exec-2", vInbound); v != VerdictDifferent {
			t.Fatalf("inbound/answer thread label = %v, want VerdictDifferent", v)
		}
		// Non-thread field with recorded-only value stays refused.
		if v, _, _ := MatchFieldValueVerdict("service", "http-nio-8080-exec-1", "http-nio-8080-exec-2", recordedOnly); v != VerdictDifferent {
			t.Fatalf("non-thread field with recorded-only value = %v, want VerdictDifferent", v)
		}
		// Different prefix stays refused when recorded-only.
		if v, _, _ := MatchFieldValueVerdict("thread", "http-nio-8080-exec-1", "grpc-nio-8080-exec-2", Options{
			IsKnownRecordedValue: func(v string) bool { return v == "grpc-nio-8080-exec-2" },
		}); v != VerdictDifferent {
			t.Fatalf("different thread prefix = %v, want VerdictDifferent", v)
		}
	})

	t.Run("countdown_seconds_non_round_within_60s_unclear_round_config_refused", func(t *testing.T) {
		for _, field := range []string{"expires_in", "ttl", "remaining_seconds", "remaining_sec", "seconds_left", "secs_left"} {
			if v, _, _ := MatchFieldValueVerdict(field, "3598", "3597", Options{}); v != VerdictUnclear {
				t.Fatalf("countdown field %q (3598 -> 3597) = %v, want VerdictUnclear", field, v)
			}
			if v, _, _ := MatchFieldValueVerdict(field, "3600", "3599", Options{}); v != VerdictUnclear {
				t.Fatalf("countdown field %q (3600 -> 3599) = %v, want VerdictUnclear", field, v)
			}
		}
		// Negative controls: round config changes stay refused.
		for _, tc := range []struct {
			field, rec, live string
		}{
			{"expires_in", "3600", "7200"},
			{"ttl", "60", "120"},
			{"ttl", "300", "360"},
			{"expires_in", "3598", "3500"},
			{"expires_in", "1", "0"},
			{"quantity", "3598", "3597"},
		} {
			if v, _, _ := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, Options{}); v != VerdictDifferent {
				t.Fatalf("negative control %q (%q -> %q) = %v, want VerdictDifferent", tc.field, tc.rec, tc.live, v)
			}
		}
		// Known/inbound countdown value stays refused.
		if v, _, _ := MatchFieldValueVerdict("expires_in", "3598", "3597", Options{
			IsKnownValue: func(v string) bool { return v == "3597" },
		}); v != VerdictDifferent {
			t.Fatalf("known countdown value = %v, want VerdictDifferent", v)
		}
	})
}

func TestClockZone_CrossZonePinAllowsSameZoneAndRefusesConflictingCrossZone(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)

	t.Run("kolkata_to_utc_pin_still_allows_naive_utc_to_utc", func(t *testing.T) {
		pin := NewClockZonePin()
		opts := Options{RecordedAt: recAt, Now: now, FieldName: "last_seen_at", ClockZonePin: pin}
		// Call 1 pins (+5:30, 0).
		if !MatchTimestamp("2026-12-25 15:30:00", "2026-12-26 10:00:05", opts) {
			t.Fatal("expected Kolkata->UTC naive timestamp to match and pin (+22, 0)")
		}
		// Call 2 sends naive UTC->UTC (0, 0): must STILL be allowed.
		if !MatchTimestamp("2026-12-25 10:00:00", "2026-12-26 10:00:05", opts) {
			t.Fatal("expected naive UTC->UTC to stay allowed after (+22, 0) cross-zone pin")
		}
		if OutsideToInsideClockMismatchWithOptions("2026-12-25 10:00:00", recAt, "2026-12-26 10:00:05", now, opts) {
			t.Fatal("expected outside door to allow naive UTC->UTC after (+22, 0) cross-zone pin")
		}
		// Conflicting cross-zone pair (+2:00 -> UTC) must stay REFUSED.
		if MatchTimestamp("2026-12-25 12:00:00", "2026-12-26 10:00:05", opts) {
			t.Fatal("expected conflicting cross-zone (+8, 0) to be refused after (+22, 0) pin")
		}
		if !OutsideToInsideClockMismatchWithOptions("2026-12-25 12:00:00", recAt, "2026-12-26 10:00:05", now, opts) {
			t.Fatal("expected outside door to refuse conflicting cross-zone (+8, 0) after (+22, 0) pin")
		}
		// Extended expiry (+1h -> +2h) in UTC or Kolkata->UTC must stay REFUSED.
		expOpts := Options{RecordedAt: recAt, Now: now, FieldName: "expires_at", ClockZonePin: pin}
		if MatchTimestamp("2026-12-25 11:00:00", "2026-12-26 12:00:05", expOpts) {
			t.Fatal("expected UTC extended expiry (+1h -> +2h) to stay refused")
		}
		if MatchTimestamp("2026-12-25 16:30:00", "2026-12-26 12:00:05", expOpts) {
			t.Fatal("expected Kolkata->UTC extended expiry (+1h -> +2h) to stay refused")
		}
	})

	t.Run("naive_utc_to_utc_first_does_not_pin_or_block_kolkata_to_utc", func(t *testing.T) {
		pin := NewClockZonePin()
		opts := Options{RecordedAt: recAt, Now: now, FieldName: "created_at", ClockZonePin: pin}
		// Call 1: naive UTC->UTC must pass WITHOUT pinning.
		if !MatchTimestamp("2026-12-25 10:00:00", "2026-12-26 10:00:05", opts) {
			t.Fatal("expected naive UTC->UTC to match")
		}
		if _, _, pinned := pin.Pair(); pinned {
			t.Fatal("same-zone UTC->UTC must not establish a cross-zone pin")
		}
		// Call 2: Kolkata->UTC must now match and pin (+22, 0).
		if !MatchTimestamp("2026-12-25 15:30:00", "2026-12-26 10:00:05", opts) {
			t.Fatal("expected Kolkata->UTC to match after unpinned same-zone UTC->UTC")
		}
		z1, z2, pinned := pin.Pair()
		if !pinned || z1 != 22 || z2 != 0 {
			t.Fatalf("pin.Pair() = (%d, %d, %v), want (22, 0, true)", z1, z2, pinned)
		}
		// Call 3: conflicting cross-zone (+2:00 -> UTC) must stay REFUSED.
		if MatchTimestamp("2026-12-25 12:00:00", "2026-12-26 10:00:05", opts) {
			t.Fatal("expected conflicting cross-zone (+8, 0) to be refused after (+22, 0) pin")
		}
	})
}

func TestCompactDateTimeSameZoneStartupStampAndInvoiceControl(t *testing.T) {
	t.Run("same_day_startup_stamp_older_than_5m_allowed", func(t *testing.T) {
		// Service started at 14:12, recorded call at 14:32 (-20m); replayed same day
		// after starting at 16:00, call at 16:01 (-1m).
		recAt := time.Date(2026, 12, 25, 14, 32, 0, 0, time.UTC)
		now := time.Date(2026, 12, 25, 16, 1, 0, 0, time.UTC)
		opts := Options{RecordedAt: recAt, Now: now, ClockZonePin: NewClockZonePin()}
		if !MatchTimestamp("20261225141200", "20261225160000", opts) {
			t.Fatal("expected same-zone 14-digit startup batchNo (-20m -> -1m) to match")
		}
		v, k, msg := MatchFieldValueVerdict("batchNo", "20261225141200", "20261225160000", opts)
		if v != VerdictAppMinted || k != KindTimestamp {
			t.Fatalf("MatchFieldValueVerdict(batchNo) = (%v, %v, %q), want (VerdictAppMinted, KindTimestamp)", v, k, msg)
		}
	})

	t.Run("pod_up_since_yesterday_startup_stamp_allowed", func(t *testing.T) {
		// Recorded pod started the previous day (14:12 on Dec 24, call on Dec 25 14:32);
		// replayed next day (started 16:00 on Dec 26, call at 16:01).
		recAt := time.Date(2026, 12, 25, 14, 32, 0, 0, time.UTC)
		now := time.Date(2026, 12, 26, 16, 1, 0, 0, time.UTC)
		opts := Options{RecordedAt: recAt, Now: now, ClockZonePin: NewClockZonePin()}
		if !MatchTimestamp("20261224141200", "20261226160000", opts) {
			t.Fatal("expected same-zone 14-digit startup batchNo from previous day to match")
		}
		v, k, msg := MatchFieldValueVerdict("batchNo", "20261224141200", "20261226160000", opts)
		if v != VerdictAppMinted || k != KindTimestamp {
			t.Fatalf("MatchFieldValueVerdict(batchNo prev day) = (%v, %v, %q), want (VerdictAppMinted, KindTimestamp)", v, k, msg)
		}
	})

	t.Run("invoice_no_14_digit_counter_same_date_stays_different", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 10, 15, 0, 0, time.UTC)
		now := time.Date(2026, 12, 25, 11, 16, 0, 0, time.UTC)
		opts := Options{RecordedAt: recAt, Now: now, ClockZonePin: NewClockZonePin()}
		v, _, msg := MatchFieldValueVerdict("invoice_no", "20261224000123", "20261224000124", opts)
		if v != VerdictDifferent {
			t.Fatalf("invoice_no counter change = (%v, %q), want VerdictDifferent", v, msg)
		}
	})
}

func TestStatelessMatchTimestampNilPinRefusesUnpinnedShifts(t *testing.T) {
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)
	opts := Options{RecordedAt: recAt, Now: now, FieldName: "updated_at"} // ClockZonePin is nil

	for _, tc := range []struct {
		name string
		live string
	}{
		{"plus_1h", "2026-12-26 11:00:05"},
		{"plus_5h30m", "2026-12-26 15:30:05"},
		{"minus_6h", "2026-12-26 04:00:05"},
	} {
		if MatchTimestamp("2026-12-26 10:00:00", tc.live, opts) {
			t.Fatalf("stateless MatchTimestamp (nil ClockZonePin) must refuse %s shift (%q)", tc.name, tc.live)
		}
	}
}

func TestClockZonePin_VetoedJSONNeverPinsAndNestedExpiryDeterministic(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)

	t.Run("vetoed_multi_field_json_never_pins", func(t *testing.T) {
		pin := NewClockZonePin()
		rec := `{"a_ts":"2026-12-25 11:00:00","b_ts":"2026-12-25 18:00:00"}`
		live := `{"a_ts":"2026-12-26 10:00:05","b_ts":"2026-12-26 10:00:05"}`
		opts := Options{RecordedAt: recAt, Now: now, ClockZonePin: pin}
		if !OutsideToInsideClockMismatchWithOptions(rec, recAt, live, now, opts) {
			t.Fatal("expected conflicting multi-field JSON to be vetoed")
		}
		if z1, z2, pinned := pin.Pair(); pinned {
			t.Fatalf("vetoed multi-field JSON must not pin ClockZonePin, got (%d, %d, true)", z1, z2)
		}
	})

	t.Run("nested_expiry_deterministic_across_100_runs", func(t *testing.T) {
		for _, pair := range []struct {
			name, rec, live string
		}{
			{
				name: "session_and_created_at",
				rec:  `{"session":{"expires_at":"2026-12-25 16:30:00"},"created_at":"2026-12-25 15:30:00"}`,
				live: `{"session":{"expires_at":"2026-12-26 11:00:05"},"created_at":"2026-12-26 10:00:05"}`,
			},
			{
				name: "lexicographically_first_nested_expiry",
				rec:  `{"a_session":{"expires_at":"2026-12-25 16:30:00"},"z_created_at":"2026-12-25 15:30:00"}`,
				live: `{"a_session":{"expires_at":"2026-12-26 11:00:05"},"z_created_at":"2026-12-26 10:00:05"}`,
			},
		} {
			for i := 0; i < 100; i++ {
				pin := NewClockZonePin()
				opts := Options{RecordedAt: recAt, Now: now, ClockZonePin: pin}
				if OutsideToInsideClockMismatchWithOptions(pair.rec, recAt, pair.live, now, opts) {
					t.Fatalf("%s iter %d: expected nested expiry JSON to pass deterministically", pair.name, i)
				}
				z1, z2, pinned := pin.Pair()
				if !pinned || z1 != 22 || z2 != 0 {
					t.Fatalf("%s iter %d: pin = (%d, %d, %v), want (22, 0, true)", pair.name, i, z1, z2, pinned)
				}
			}
		}
	})
}

func TestOutsideClockDoor_DifferingHistoricalDateDoesNotBypassInboundDayVeto(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)
	opts := Options{
		RecordedAt: recAt,
		Now:        now,
		HasInboundDay: func(y, m, d int) bool {
			return y == 2026 && m == 12 && d == 26
		},
	}
	rec := `{"dob":"1990-05-12","visit":"2026-12-25"}`
	live := `{"dob":"1990-05-13","visit":"2026-12-26"}`
	if !OutsideToInsideClockMismatchWithOptions(rec, recAt, live, now, opts) {
		t.Fatal("expected differing historical dob + inbound visit day to be vetoed")
	}
}

func TestDynamicVal_ThreadPoolInboundCountdownAndHostPlainWordsGuards(t *testing.T) {
	t.Run("inbound_short_header_worker_value_stays_different", func(t *testing.T) {
		opts := Options{
			IsInboundFieldValue: func(field, val string) bool {
				return field == "worker" && val == "wrk-2"
			},
		}
		v, _, msg := MatchFieldValueVerdict("worker", "wrk-1", "wrk-2", opts)
		if v != VerdictDifferent {
			t.Fatalf("inbound header worker wrk-1 -> wrk-2 = (%v, %q), want VerdictDifferent", v, msg)
		}
	})

	t.Run("negative_countdown_and_large_ttl_jumps_stay_different", func(t *testing.T) {
		for _, tc := range []struct {
			field, rec, live string
		}{
			{"ttl", "-3598", "-3597"},
			{"expires_in", "-3598", "-3597"},
			{"ttl", "30", "60"},
			{"ttl", "90", "120"},
			{"ttl", "30", "45"},
		} {
			if v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, Options{}); v != VerdictDifferent {
				t.Fatalf("%s (%s -> %s) = (%v, %q), want VerdictDifferent", tc.field, tc.rec, tc.live, v, msg)
			}
		}
		for _, tc := range []struct {
			field, rec, live string
		}{
			{"expires_in", "3598", "3597"},
			{"ttl", "899", "897"},
			{"ttl", "42", "38"},
			{"ttl", "30", "28"},
		} {
			if v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, Options{}); v != VerdictUnclear {
				t.Fatalf("%s (%s -> %s) = (%v, %q), want VerdictUnclear", tc.field, tc.rec, tc.live, v, msg)
			}
		}
	})

	t.Run("multi_word_human_name_in_host_field_stays_different", func(t *testing.T) {
		if v, _, msg := MatchFieldValueVerdict("host", "Alice Smith", "Bob Jones", Options{}); v != VerdictDifferent {
			t.Fatalf("host Alice Smith -> Bob Jones = (%v, %q), want VerdictDifferent", v, msg)
		}
		if v, _, msg := MatchFieldValueVerdict("host", "devbox", "builder", Options{}); v != VerdictUnclear {
			t.Fatalf("host devbox -> builder = (%v, %q), want VerdictUnclear", v, msg)
		}
	})
}

func TestClockZone_TwoNonZeroRealWorldZonesISTToNYC(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 10, 0, 3, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)
	rec := "2026-12-25 15:30:03"  // Asia/Kolkata (+05:30, z1=+22)
	live := "2026-12-26 05:00:05" // America/New_York (-05:00, z2=-20)

	pin := NewClockZonePin()
	opts := Options{RecordedAt: recAt, Now: now, FieldName: "created_at", ClockZonePin: pin}
	if OutsideToInsideClockMismatchWithOptions(`{"service":"orders","created_at":"`+rec+`"}`, recAt, `{"service":"orders","created_at":"`+live+`"}`, now, opts) {
		t.Fatal("expected IST->NYC created_at JSON to pass outside clock door")
	}
	z1, z2, pinned := pin.Pair()
	if !pinned || z1 != 22 || z2 != -20 {
		t.Fatalf("pin.Pair() = (%d, %d, %v), want (22, -20, true)", z1, z2, pinned)
	}
	if !MatchTimestamp(rec, live, opts) {
		t.Fatal("expected MatchTimestamp to allow IST->NYC created_at")
	}
	if v, k, msg := MatchFieldValueVerdict("created_at", rec, live, opts); v != VerdictAppMinted || k != KindTimestamp {
		t.Fatalf("MatchFieldValueVerdict = (%v, %v, %q), want (VerdictAppMinted, KindTimestamp)", v, k, msg)
	}
	// Non-now future field must NOT pin two non-zero offsets on an unpinned pin.
	freshPin := NewClockZonePin()
	futureOpts := Options{RecordedAt: recAt, Now: now, FieldName: "starts_at", ClockZonePin: freshPin}
	if MatchTimestamp("2026-12-25 16:30:03", "2026-12-26 11:00:05", futureOpts) {
		t.Fatal("unpinned non-now starts_at must not pin two non-zero offsets")
	}
	if _, _, p := freshPin.Pair(); p {
		t.Fatal("refused starts_at must not pin ClockZonePin")
	}
}

func TestOutsideClockDoor_JSONPreScanNonExpiryFutureFieldsDeterministic(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 10, 0, 3, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)

	for _, tc := range []struct {
		name, rec, live string
	}{
		{
			name: "created_at_and_starts_at",
			rec:  `{"created_at":"2026-12-25 15:30:03","starts_at":"2026-12-25 16:30:03"}`,
			live: `{"created_at":"2026-12-26 10:00:05","starts_at":"2026-12-26 11:00:05"}`,
		},
		{
			name: "lexicographically_first_future_starts_at",
			rec:  `{"a_starts_at":"2026-12-25 16:30:03","z_created_at":"2026-12-25 15:30:03"}`,
			live: `{"a_starts_at":"2026-12-26 11:00:05","z_created_at":"2026-12-26 10:00:05"}`,
		},
	} {
		for i := 0; i < 50; i++ {
			pin := NewClockZonePin()
			opts := Options{RecordedAt: recAt, Now: now, ClockZonePin: pin}
			if OutsideToInsideClockMismatchWithOptions(tc.rec, recAt, tc.live, now, opts) {
				t.Fatalf("%s iter %d: expected JSON with future field + created_at to pass deterministically", tc.name, i)
			}
			z1, z2, pinned := pin.Pair()
			if !pinned || z1 != 22 || z2 != 0 {
				t.Fatalf("%s iter %d: pin = (%d, %d, %v), want (22, 0, true)", tc.name, i, z1, z2, pinned)
			}
		}
	}
}

func TestClockZone_ExactQuarterHourGridBucketNeverPins(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 10, 1, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 1, 0, 0, time.UTC)
	pin := NewClockZonePin()

	// Hour bucket "15:00:00" vs "10:00:00" at 10:01Z must NOT pin (20, 0).
	bucketOpts := Options{RecordedAt: recAt, Now: now, FieldName: "bucket_start", ClockZonePin: pin}
	_ = MatchTimestamp("2026-12-25 15:00:00", "2026-12-26 10:00:00", bucketOpts)
	_ = OutsideToInsideClockMismatchWithOptions(`{"bucket_start":"2026-12-25 15:00:00"}`, recAt, `{"bucket_start":"2026-12-26 10:00:00"}`, now, bucketOpts)
	if z1, z2, pinned := pin.Pair(); pinned {
		t.Fatalf("grid bucket must not pin ClockZonePin, got (%d, %d, true)", z1, z2)
	}

	// Subsequent genuine IST->UTC last_seen_at must pin (22, 0) and pass.
	seenOpts := Options{RecordedAt: recAt, Now: now, FieldName: "last_seen_at", ClockZonePin: pin}
	if !MatchTimestamp("2026-12-25 15:31:00", "2026-12-26 10:01:00", seenOpts) {
		t.Fatal("expected subsequent IST->UTC last_seen_at to match")
	}
	if OutsideToInsideClockMismatchWithOptions(`{"last_seen_at":"2026-12-25 15:31:00"}`, recAt, `{"last_seen_at":"2026-12-26 10:01:00"}`, now, seenOpts) {
		t.Fatal("expected subsequent IST->UTC last_seen_at to pass outside door")
	}
	if z1, z2, pinned := pin.Pair(); !pinned || z1 != 22 || z2 != 0 {
		t.Fatalf("pin.Pair() = (%d, %d, %v), want (22, 0, true)", z1, z2, pinned)
	}
}

func TestDynamicVal_InboundFieldLiveDoesNotTripMeasuredPIDOrClientPort(t *testing.T) {
	for _, tc := range []struct {
		name, field, rec, live string
		want                   Verdict
	}{
		{"measured_duration_ms", "duration_ms", "12", "15", VerdictUnclear},
		{"short_pid", "pid", "4123", "4125", VerdictUnclear},
		{"client_port", "client_port", "51234", "51235", VerdictUnclear},
		{"worker_still_enforces_inbound", "worker", "wrk-1", "wrk-2", VerdictDifferent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := Options{
				IsInboundFieldValue: func(field, val string) bool {
					return field == tc.field && val == tc.live
				},
			}
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
			if v != tc.want {
				t.Fatalf("%s (%s -> %s) = (%v, %q), want %v", tc.field, tc.rec, tc.live, v, msg, tc.want)
			}
		})
	}
}

func TestClockZone_NewfoundlandNDTMinus10QuarterHourOffsetPins(t *testing.T) {
	// America/St_Johns summer NDT (UTC-02:30 -> -10 quarter-hours) to
	// America/New_York summer EDT (UTC-04:00 -> -16 quarter-hours).
	recAt := time.Date(2026, 7, 15, 14, 0, 3, 0, time.UTC)
	now := time.Date(2026, 7, 16, 14, 0, 5, 0, time.UTC)
	rec := "2026-07-15 11:30:03"
	live := "2026-07-16 10:00:05"

	pin := NewClockZonePin()
	opts := Options{RecordedAt: recAt, Now: now, FieldName: "created_at", ClockZonePin: pin}
	if OutsideToInsideClockMismatchWithOptions(`{"created_at":"`+rec+`"}`, recAt, `{"created_at":"`+live+`"}`, now, opts) {
		t.Fatal("expected NDT(-10)->EDT(-16) created_at to pass outside clock door")
	}
	z1, z2, pinned := pin.Pair()
	if !pinned || z1 != -10 || z2 != -16 {
		t.Fatalf("pin.Pair() = (%d, %d, %v), want (-10, -16, true)", z1, z2, pinned)
	}
}

func TestHuntZones_LoneExpiryAndFromAcrossDST(t *testing.T) {
	recAt := time.Date(2026, 10, 20, 13, 0, 7, 0, time.UTC) // 09:00:07 EDT (-04:00)
	now := time.Date(2026, 12, 24, 14, 0, 9, 0, time.UTC)   // 09:00:09 EST (-05:00)

	t.Run("lone_expiresAt_across_ny_dst_served_without_pin", func(t *testing.T) {
		pin := NewClockZonePin()
		opts := Options{RecordedAt: recAt, Now: now, ClockZonePin: pin}
		rec := `{"owner":"orders","expiresAt":"2026-10-20T10:00:07"}`
		live := `{"owner":"orders","expiresAt":"2026-12-24T10:00:09"}`
		if OutsideToInsideClockMismatchWithOptions(rec, recAt, live, now, opts) {
			t.Fatal("expected lone expiresAt across NY EDT->EST DST to pass outside clock door")
		}
		if z1, z2, pinned := pin.Pair(); pinned {
			t.Fatalf("pure same-zone DST expiry must not pin ClockZonePin, got (%d, %d)", z1, z2)
		}
	})

	t.Run("lone_from_now_minus_24h_across_ny_dst_served_without_pin", func(t *testing.T) {
		pin := NewClockZonePin()
		opts := Options{RecordedAt: recAt, Now: now, ClockZonePin: pin}
		rec := `{"owner":"orders","from":"2026-10-19T09:00:07"}`
		live := `{"owner":"orders","from":"2026-12-23T09:00:09"}`
		if OutsideToInsideClockMismatchWithOptions(rec, recAt, live, now, opts) {
			t.Fatal("expected lone from=now-24h across NY EDT->EST DST to pass outside clock door")
		}
		if z1, z2, pinned := pin.Pair(); pinned {
			t.Fatalf("pure same-zone DST from=now-24h must not pin ClockZonePin, got (%d, %d)", z1, z2)
		}
	})

	t.Run("wrong_expiry_across_dst_still_refused", func(t *testing.T) {
		pin := NewClockZonePin()
		opts := Options{RecordedAt: recAt, Now: now, ClockZonePin: pin}
		rec := `{"owner":"orders","expiresAt":"2026-10-20T10:00:07"}`
		liveWrong := `{"owner":"orders","expiresAt":"2026-12-24T12:00:09"}`
		if !OutsideToInsideClockMismatchWithOptions(rec, recAt, liveWrong, now, opts) {
			t.Fatal("expected wrong expiry (+1h -> +3h) across NY DST to stay refused")
		}
		// UTC winter->summer extended expiry (+1h -> +2h) must stay refused.
		jan := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
		jul := time.Date(2026, 7, 15, 10, 0, 5, 0, time.UTC)
		pin2 := NewClockZonePin()
		opts2 := Options{RecordedAt: jan, Now: jul, ClockZonePin: pin2}
		if !OutsideToInsideClockMismatchWithOptions(`{"expires_at":"2026-01-15 11:00:00"}`, jan, `{"expires_at":"2026-07-15 12:00:05"}`, jul, opts2) {
			t.Fatal("expected extended UTC expiry (+1h -> +2h) across Jan->Jul to stay refused")
		}
	})
}

func TestHuntZones_ISTToNYCOrdinaryTimeFields(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 14, 0, 7, 0, time.UTC)
	now := time.Date(2026, 12, 26, 15, 0, 5, 0, time.UTC)
	for _, field := range []string{"requestTime", "orderTime", "txnDateTime"} {
		t.Run(field, func(t *testing.T) {
			pin := NewClockZonePin()
			opts := Options{RecordedAt: recAt, Now: now, FieldName: field, ClockZonePin: pin}
			rec := `{"event":"ready","` + field + `":"2026-12-24T19:30:07"}`
			live := `{"event":"ready","` + field + `":"2026-12-26T10:00:05"}`
			if OutsideToInsideClockMismatchWithOptions(rec, recAt, live, now, opts) {
				t.Fatalf("expected IST->NYC %s to pass outside clock door", field)
			}
			z1, z2, pinned := pin.Pair()
			if !pinned || z1 != 22 || z2 != -20 {
				t.Fatalf("%s pin.Pair() = (%d, %d, %v), want (22, -20, true)", field, z1, z2, pinned)
			}
			if !MatchTimestamp("2026-12-24T19:30:07", "2026-12-26T10:00:05", opts) {
				t.Fatalf("expected MatchTimestamp to allow IST->NYC %s", field)
			}
		})
	}
}

func TestOutsideClockDoor_StandaloneFieldNameDerivesProcessStartAndDurationFlags(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 10, 0, 7, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)
	recMS := strconv.FormatInt(recAt.Add(-24*time.Hour).UnixMilli(), 10)
	liveMS := strconv.FormatInt(now.Add(-5*time.Minute).UnixMilli(), 10)
	opts := Options{
		RecordedAt:   recAt,
		Now:          now,
		FieldName:    "lastDirtyTimestamp",
		ClockZonePin: NewClockZonePin(),
	}
	if OutsideToInsideClockMismatchWithOptions(recMS, recAt, liveMS, now, opts) {
		t.Fatalf("expected standalone lastDirtyTimestamp (%s -> %s) to be excused as process-start timestamp", recMS, liveMS)
	}
}

func TestClockZone_AppZoneUTCAllowsInCodeDSTFallback(t *testing.T) {
	nyLoc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("LoadLocation(America/New_York): %v", err)
	}
	recAt := time.Date(2026, 10, 20, 13, 0, 7, 0, time.UTC) // 09:00:07 EDT (-04:00)
	now := time.Date(2026, 12, 24, 14, 0, 9, 0, time.UTC)   // 09:00:09 EST (-05:00)

	t.Run("form_body_since_with_utc_app_zone_served", func(t *testing.T) {
		pin := NewClockZonePin()
		opts := Options{RecordedAt: recAt, Now: now, AppZone: time.UTC, ClockZonePin: pin}
		rec := "since=2026-10-20T09%3A00%3A07&limit=50"
		live := "since=2026-12-24T09%3A00%3A09&limit=50"
		if OutsideToInsideClockMismatchWithOptions(rec, recAt, live, now, opts) {
			t.Fatal("expected form body since across NY DST with UTC AppZone to pass outside clock door")
		}
		if z1, z2, pinned := pin.Pair(); pinned {
			t.Fatalf("pure DST fallback must not pin ClockZonePin, got (%d, %d)", z1, z2)
		}
	})

	t.Run("lone_expiresAt_and_from_with_utc_app_zone_served", func(t *testing.T) {
		pinExp := NewClockZonePin()
		optsExp := Options{RecordedAt: recAt, Now: now, AppZone: time.UTC, ClockZonePin: pinExp}
		if OutsideToInsideClockMismatchWithOptions(
			`{"owner":"orders","expiresAt":"2026-10-20T10:00:07"}`, recAt,
			`{"owner":"orders","expiresAt":"2026-12-24T10:00:09"}`, now, optsExp,
		) {
			t.Fatal("expected lone expiresAt (+1h) across NY DST with UTC AppZone to pass outside clock door")
		}
		if !MatchTimestamp("2026-10-20T10:00:07", "2026-12-24T10:00:09", Options{
			RecordedAt: recAt, Now: now, FieldName: "expiresAt", AppZone: time.UTC, ClockZonePin: NewClockZonePin(),
		}) {
			t.Fatal("expected MatchTimestamp to allow lone expiresAt (+1h) across NY DST with UTC AppZone")
		}

		pinFrom := NewClockZonePin()
		optsFrom := Options{RecordedAt: recAt, Now: now, AppZone: time.UTC, ClockZonePin: pinFrom}
		if OutsideToInsideClockMismatchWithOptions(
			`{"owner":"orders","from":"2026-10-19T09:00:07"}`, recAt,
			`{"owner":"orders","from":"2026-12-23T09:00:09"}`, now, optsFrom,
		) {
			t.Fatal("expected lone from=now-24h across NY DST with UTC AppZone to pass outside clock door")
		}
		if !MatchTimestamp("2026-10-19T09:00:07", "2026-12-23T09:00:09", Options{
			RecordedAt: recAt, Now: now, FieldName: "from", AppZone: time.UTC, ClockZonePin: NewClockZonePin(),
		}) {
			t.Fatal("expected MatchTimestamp to allow lone from=now-24h across NY DST with UTC AppZone")
		}
	})

	t.Run("wrong_expiry_still_refused", func(t *testing.T) {
		// Real New York AppZone (Oct offset != Dec offset) refuses +1h -> +2h.
		nyOpts := Options{RecordedAt: recAt, Now: now, AppZone: nyLoc, ClockZonePin: NewClockZonePin()}
		if !OutsideToInsideClockMismatchWithOptions(
			`{"owner":"orders","expiresAt":"2026-10-20T10:00:07"}`, recAt,
			`{"owner":"orders","expiresAt":"2026-12-24T11:00:09"}`, now, nyOpts,
		) {
			t.Fatal("expected wrong expiry (+1h -> +2h) across NY DST with NY AppZone to stay refused")
		}
		// UTC AppZone refuses NY spring-forward +1h -> +2h (Feb EST -> Jun EDT).
		feb := time.Date(2026, 2, 20, 14, 0, 7, 0, time.UTC) // 09:00:07 EST (-05:00)
		jun := time.Date(2026, 6, 20, 13, 0, 9, 0, time.UTC) // 09:00:09 EDT (-04:00)
		if !OutsideToInsideClockMismatchWithOptions(
			`{"owner":"orders","expiresAt":"2026-02-20T10:00:07"}`, feb,
			`{"owner":"orders","expiresAt":"2026-06-20T11:00:09"}`, jun,
			Options{RecordedAt: feb, Now: jun, AppZone: time.UTC, ClockZonePin: NewClockZonePin()},
		) {
			t.Fatal("expected wrong expiry (+1h -> +2h) across NY spring-forward with UTC AppZone to stay refused")
		}
		// UTC AppZone refuses UTC Jan->Jul +1h -> +2h.
		jan := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
		jul := time.Date(2026, 7, 15, 10, 0, 5, 0, time.UTC)
		if !OutsideToInsideClockMismatchWithOptions(
			`{"owner":"orders","expiresAt":"2026-01-15T11:00:00"}`, jan,
			`{"owner":"orders","expiresAt":"2026-07-15T12:00:05"}`, jul,
			Options{RecordedAt: jan, Now: jul, AppZone: time.UTC, ClockZonePin: NewClockZonePin()},
		) {
			t.Fatal("expected extended UTC expiry (+1h -> +2h) across Jan->Jul with UTC AppZone to stay refused")
		}
	})
}

func TestClockZone_ChangedWindowRefusedAndRealZonesPass(t *testing.T) {
	nyLoc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("LoadLocation(America/New_York): %v", err)
	}
	recAt := time.Date(2026, 12, 24, 10, 0, 3, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)

	for _, zoneCase := range []struct {
		name string
		loc  *time.Location
	}{
		{"utc_app_zone", time.UTC},
		{"nil_app_zone", nil},
	} {
		t.Run(zoneCase.name, func(t *testing.T) {
			for _, tc := range []struct {
				field, rec, live string
			}{
				{"from", "2026-12-24T09:00:02", "2026-12-26T08:00:04"},
				{"since", "2026-12-24T09:00:02", "2026-12-26T08:00:04"},
				{"remindAt", "2026-12-24T11:00:03", "2026-12-26T12:00:05"},
				{"pickupTime", "2026-12-24T11:00:03", "2026-12-26T12:00:05"},
				{"startTime", "2026-12-24T11:00:03", "2026-12-26T12:00:05"},
			} {
				pin := NewClockZonePin()
				opts := Options{RecordedAt: recAt, Now: now, FieldName: tc.field, AppZone: zoneCase.loc, ClockZonePin: pin}
				recJSON := `{"` + tc.field + `":"` + tc.rec + `"}`
				liveJSON := `{"` + tc.field + `":"` + tc.live + `"}`
				if !OutsideToInsideClockMismatchWithOptions(recJSON, recAt, liveJSON, now, opts) {
					t.Fatalf("%s (%s): changed window %s -> %s must be refused by outside clock door", zoneCase.name, tc.field, tc.rec, tc.live)
				}
				if MatchTimestamp(tc.rec, tc.live, opts) {
					t.Fatalf("%s (%s): changed window %s -> %s must be refused by MatchTimestamp", zoneCase.name, tc.field, tc.rec, tc.live)
				}
				if z1, z2, pinned := pin.Pair(); pinned {
					t.Fatalf("%s (%s): refused window must not pin ClockZonePin, got (%d, %d)", zoneCase.name, tc.field, z1, z2)
				}
			}
		})
	}

	t.Run("real_cross_zone_ist_to_utc_and_ist_to_nyc_with_app_zone_pass", func(t *testing.T) {
		pinUTC := NewClockZonePin()
		optsUTC := Options{RecordedAt: recAt, Now: now, FieldName: "created_at", AppZone: time.UTC, ClockZonePin: pinUTC}
		if OutsideToInsideClockMismatchWithOptions(
			`{"created_at":"2026-12-24T15:30:03"}`, recAt,
			`{"created_at":"2026-12-26T10:00:05"}`, now, optsUTC,
		) {
			t.Fatal("expected IST->UTC created_at with UTC AppZone to pass")
		}
		if z1, z2, pinned := pinUTC.Pair(); !pinned || z1 != 22 || z2 != 0 {
			t.Fatalf("IST->UTC pin = (%d, %d, %v), want (22, 0, true)", z1, z2, pinned)
		}

		// Lone unpinned IST->UTC since (positive real-world offset + live now)
		// is answered without creating a pin; US->UTC stays refused.
		pinSince := NewClockZonePin()
		optsSince := Options{RecordedAt: recAt, Now: now, FieldName: "since", AppZone: time.UTC, ClockZonePin: pinSince}
		if OutsideToInsideClockMismatchWithOptions(
			`{"since":"2026-12-24T15:30:03"}`, recAt,
			`{"since":"2026-12-26T10:00:05"}`, now, optsSince,
		) {
			t.Fatal("expected unpinned lone IST->UTC since=now to be answered")
		}
		if z1, z2, pinned := pinSince.Pair(); pinned {
			t.Fatalf("unpinned lone since must not pin ClockZonePin, got (%d, %d)", z1, z2)
		}
		if !OutsideToInsideClockMismatchWithOptions(
			`{"since":"2026-12-24T05:00:03"}`, recAt,
			`{"since":"2026-12-26T10:00:05"}`, now, optsSince,
		) {
			t.Fatal("expected unpinned lone US->UTC since to stay refused")
		}
		if z1, z2, pinned := pinSince.Pair(); pinned {
			t.Fatalf("refused US->UTC since must not pin ClockZonePin, got (%d, %d)", z1, z2)
		}

		pinNY := NewClockZonePin()
		optsNY := Options{RecordedAt: recAt, Now: now, FieldName: "requestTime", AppZone: nyLoc, ClockZonePin: pinNY}
		if OutsideToInsideClockMismatchWithOptions(
			`{"requestTime":"2026-12-24T15:30:03"}`, recAt,
			`{"requestTime":"2026-12-26T05:00:05"}`, now, optsNY,
		) {
			t.Fatal("expected IST->NYC requestTime with NY AppZone to pass")
		}
		if z1, z2, pinned := pinNY.Pair(); !pinned || z1 != 22 || z2 != -20 {
			t.Fatalf("IST->NYC pin = (%d, %d, %v), want (22, -20, true)", z1, z2, pinned)
		}
	})

	t.Run("nil_app_zone_snake_case_now_fields_ist_to_nyc_pass", func(t *testing.T) {
		for _, field := range []string{"request_time", "order_time", "txn_date_time"} {
			pin := NewClockZonePin()
			opts := Options{RecordedAt: recAt, Now: now, FieldName: field, ClockZonePin: pin}
			if OutsideToInsideClockMismatchWithOptions(
				`{"`+field+`":"2026-12-24T15:30:03"}`, recAt,
				`{"`+field+`":"2026-12-26T05:00:05"}`, now, opts,
			) {
				t.Fatalf("expected IST->NYC %s with nil AppZone to pass", field)
			}
			if z1, z2, pinned := pin.Pair(); !pinned || z1 != 22 || z2 != -20 {
				t.Fatalf("%s pin = (%d, %d, %v), want (22, -20, true)", field, z1, z2, pinned)
			}
		}
	})
}

func TestClockZone_CompoundFilterNowNamesRefusedWhenAppZoneNil(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 3, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)

	for _, field := range []string{"updated_since", "created_before", "modified_after", "created_gte"} {
		t.Run(field, func(t *testing.T) {
			pin := NewClockZonePin()
			opts := Options{RecordedAt: recAt, Now: now, FieldName: field, ClockZonePin: pin}
			rec := "2026-12-24T09:00:02"
			live := "2026-12-26T08:00:04"
			if !OutsideToInsideClockMismatchWithOptions(
				`{"`+field+`":"`+rec+`"}`, recAt,
				`{"`+field+`":"`+live+`"}`, now, opts,
			) {
				t.Fatalf("%s: compound filter window (%s -> %s) must be refused by outside clock door when AppZone is nil", field, rec, live)
			}
			if MatchTimestamp(rec, live, opts) {
				t.Fatalf("%s: compound filter window (%s -> %s) must be refused by MatchTimestamp when AppZone is nil", field, rec, live)
			}
			if z1, z2, pinned := pin.Pair(); pinned {
				t.Fatalf("%s: refused compound filter must not pin ClockZonePin, got (%d, %d)", field, z1, z2)
			}
		})
	}
}

func TestClockZone_WindowEndingNowRefusedAndNeverPins(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 17, 3, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 17, 5, 0, time.UTC)
	recWin := `{"start":"2026-12-24T08:17:02","end":"2026-12-24T09:17:02"}`
	liveWin := `{"start":"2026-12-26T09:17:04","end":"2026-12-26T10:17:04"}`

	for _, zc := range []struct {
		name string
		loc  *time.Location
	}{
		{"utc_app_zone", time.UTC},
		{"nil_app_zone", nil},
	} {
		t.Run(zc.name, func(t *testing.T) {
			pin := NewClockZonePin()
			opts := Options{RecordedAt: recAt, Now: now, AppZone: zc.loc, ClockZonePin: pin}
			if !OutsideToInsideClockMismatchWithOptions(recWin, recAt, liveWin, now, opts) {
				t.Fatalf("%s: previous-hour -> last-hour start/end window must be refused", zc.name)
			}
			if z1, z2, pinned := pin.Pair(); pinned {
				t.Fatalf("%s: refused start/end window must not pin ClockZonePin, got (%d, %d)", zc.name, z1, z2)
			}

			// Follow-on expiresAt (+1h -> +2h) on the same pin must stay refused.
			expRec := `{"owner":"orders","expiresAt":"2026-12-24T11:17:03"}`
			expLive := `{"owner":"orders","expiresAt":"2026-12-26T12:17:05"}`
			if !OutsideToInsideClockMismatchWithOptions(expRec, recAt, expLive, now, opts) {
				t.Fatalf("%s: follow-on expiresAt +1h->+2h after refused window must stay refused", zc.name)
			}
		})
	}

	t.Run("existing_pin_from_created_at_still_allows_window_fields", func(t *testing.T) {
		pin := NewClockZonePin()
		opts := Options{RecordedAt: recAt, Now: now, AppZone: time.UTC, ClockZonePin: pin}
		// Step 1: created_at establishes IST->UTC pin (22, 0).
		if OutsideToInsideClockMismatchWithOptions(
			`{"created_at":"2026-12-24T15:47:03"}`, recAt,
			`{"created_at":"2026-12-26T10:17:05"}`, now, opts,
		) {
			t.Fatal("expected IST->UTC created_at to pass and establish pin")
		}
		if z1, z2, pinned := pin.Pair(); !pinned || z1 != 22 || z2 != 0 {
			t.Fatalf("pin.Pair() = (%d, %d, %v), want (22, 0, true)", z1, z2, pinned)
		}
		// Step 2: subsequent start/end window in IST->UTC uses the existing pin and passes.
		if OutsideToInsideClockMismatchWithOptions(
			`{"start":"2026-12-24T14:47:03","end":"2026-12-24T15:47:03"}`, recAt,
			`{"start":"2026-12-26T09:17:05","end":"2026-12-26T10:17:05"}`, now, opts,
		) {
			t.Fatal("expected start/end window under existing IST->UTC pin to pass")
		}
		// Step 3: lone since under existing pin also passes.
		if OutsideToInsideClockMismatchWithOptions(
			`{"since":"2026-12-24T15:47:03"}`, recAt,
			`{"since":"2026-12-26T10:17:05"}`, now, opts,
		) {
			t.Fatal("expected since under existing IST->UTC pin to pass")
		}
	})
}
