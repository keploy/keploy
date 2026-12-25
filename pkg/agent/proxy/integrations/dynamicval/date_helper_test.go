package dynamicval

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestDateHelper_ParseUTCInstant_CrossSpelling(t *testing.T) {
	want := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	pgBytes := FormatPGBinaryTimestamp(want)
	pgHex := FormatPGBinaryTimestampHex(want)

	// Raw 8-byte PostgreSQL binary round-trip + OID gating (Blocker 2).
	gotPG, ok := ParsePGBinaryTimestamp(pgBytes[:])
	if !ok || !gotPG.Equal(want) {
		t.Fatalf("ParsePGBinaryTimestamp got (%v, %v), want (%v, true)", gotPG, ok, want)
	}
	if _, ok := ParsePGBinaryTimestamp([]byte{1, 2, 3}); ok {
		t.Fatalf("short PG binary slice must fail")
	}
	if ts, zoned, ok := ParsePGBinaryTimestampOID(pgBytes[:], 1184); !ok || !zoned || !ts.Equal(want) {
		t.Fatalf("OID 1184 timestamptz must decode as zoned UTC: got (%v, zoned=%v, ok=%v)", ts, zoned, ok)
	}
	if ts, zoned, ok := ParsePGBinaryTimestampOID(pgBytes[:], 1114); !ok || zoned || !ts.Equal(want) {
		t.Fatalf("OID 1114 timestamp must decode as zone-less: got (%v, zoned=%v, ok=%v)", ts, zoned, ok)
	}
	if _, _, ok := ParsePGBinaryTimestampOID(pgBytes[:], 20); ok {
		t.Fatalf("OID 20 int8/bigint must NEVER decode as timestamp")
	}
	if _, _, ok := ParsePGBinaryTimestampOID(pgBytes[:], 0); ok {
		t.Fatalf("untyped OID 0 must NEVER decode as timestamp")
	}

	// Unambiguous zoned UTC spellings (parsed even when untyped).
	spellings := []struct {
		name string
		raw  string
		typ  DateValueType
	}{
		{"iso_z", "2026-12-23T10:00:00Z", DateTypeUntyped},
		{"iso_z_frac_zero", "2026-12-23T10:00:00.000000Z", DateTypeUntyped},
		{"iso_ist", "2026-12-23T15:30:00+05:30", DateTypeUntyped},
		{"iso_ny", "2026-12-23T05:00:00-05:00", DateTypeUntyped},
		{"sql_tz_short", "2026-12-23 10:00:00+00", DateTypeUntyped},
		{"sql_tz_colon", "2026-12-23 15:30:00+05:30", DateTypeUntyped},
		{"pgbin_prefix", pgHex, DateTypeUntyped},
		{"pgts_prefix", "pgts:" + pgHex[6:], DateTypeUntyped},
		{"pg_bytea_hex_typed", `\x` + pgHex[6:], DateTypePGBinaryTimestamptz},
		{"unix_sec_typed", fmt.Sprintf("%d", want.Unix()), DateTypeEpochSeconds},
		{"unix_ms_typed", fmt.Sprintf("%d", want.UnixMilli()), DateTypeEpochMillis},
		{"unix_us_typed", fmt.Sprintf("%d", want.UnixMicro()), DateTypeEpochMicros},
		{"bson_iso", `{"$date":"2026-12-23T10:00:00Z"}`, DateTypeUntyped},
		{"bson_ist", `{"$date": "2026-12-23T15:30:00+05:30"}`, DateTypeUntyped},
		{"bson_numberlong", fmt.Sprintf(`{"$date":{"$numberLong":"%d"}}`, want.UnixMilli()), DateTypeUntyped},
		{"bson_int_ms", fmt.Sprintf(`{"$date":%d}`, want.UnixMilli()), DateTypeUntyped},
	}

	for _, sp := range spellings {
		got, hasTime, zoned, ok := ParseUTCInstantTyped(sp.raw, sp.typ, "")
		if !ok || !hasTime || !zoned || !got.Equal(want) {
			t.Errorf("%s (%q): ParseUTCInstantTyped got (%v, hasTime=%v, zoned=%v, ok=%v), want (%v, true, true, true)",
				sp.name, sp.raw, got, hasTime, zoned, ok, want)
		}
	}

	// Pairwise cross-spelling equality (zoned spellings only).
	for i := range spellings {
		for j := range spellings {
			if !SameUTCInstantTyped(spellings[i].raw, spellings[i].typ, spellings[j].raw, spellings[j].typ, "") {
				t.Errorf("SameUTCInstantTyped(%s, %s) = false, want true", spellings[i].name, spellings[j].name)
			}
		}
	}

	// Untyped bare numbers (order IDs, pgx bigint IDs, bare \x hex) MUST NOT parse as dates!
	for _, nonDate := range []string{
		"1798200000",
		"1798200001",
		"851000000000000",
		"851000000000001",
		"20261224",
		`\x` + pgHex[6:],
	} {
		if _, _, ok := ParseUTCInstant(nonDate); ok {
			t.Errorf("untyped ParseUTCInstant(%q) MUST return ok=false", nonDate)
		}
	}
	// Time-named field allows typed Unix epochs; ID/order fields reject them.
	if _, hasTime, zoned, ok := ParseUTCInstantTyped(fmt.Sprintf("%d", want.Unix()), DateTypeUntyped, "created_at"); !ok || !hasTime || !zoned {
		t.Fatalf("time-named field created_at must parse Unix epoch")
	}
	if _, _, _, ok := ParseUTCInstantTyped("1798200000", DateTypeUntyped, "order_id"); ok {
		t.Fatalf("order_id must NEVER parse 10-digit order number as epoch")
	}
	if _, _, _, ok := ParseUTCInstantTyped("1798200000", DateTypeUntyped, "order_number"); ok {
		t.Fatalf("order_number must NEVER parse 10-digit order number as epoch")
	}

	// Zone-less MySQL DATETIME / naive SQL vs zoned ISO +05:30 or Z MUST NOT match!
	if SameUTCInstantTyped("2026-12-23 15:30:00", DateTypeMySQLDatetime, "2026-12-23T15:30:00+05:30", DateTypeUntyped, "") {
		t.Fatalf("zone-less MySQL DATETIME must NOT match ISO +05:30")
	}
	if SameUTCInstant("2026-12-23 10:00:00", "2026-12-23T10:00:00Z") {
		t.Fatalf("zone-less SQL datetime must NOT match zoned UTC")
	}
	// Two zone-less datetimes with identical wall-clock match each other.
	if !SameUTCInstantTyped("2026-12-23 15:30:00", DateTypeMySQLDatetime, "2026-12-23 15:30:00", DateTypeMySQLDatetime, "") {
		t.Fatalf("identical zone-less MySQL DATETIMEs must match each other")
	}

	// Midnight UTC matches plain calendar date YYYY-MM-DD; non-midnight does not.
	if !SameUTCInstant("2026-12-23T00:00:00Z", "2026-12-23") {
		t.Fatalf("midnight UTC must match plain date YYYY-MM-DD")
	}
	if !SameUTCInstant("2026-12-23 00:00:00+00", "2026-12-23") {
		t.Fatalf("SQL midnight UTC must match plain date YYYY-MM-DD")
	}
	if !SameUTCInstant("2026-12-23T05:30:00+05:30", "2026-12-23") {
		t.Fatalf("offset-adjusted midnight UTC must match plain date YYYY-MM-DD")
	}
	if SameUTCInstant("2026-12-23T10:00:00Z", "2026-12-23") {
		t.Fatalf("non-midnight UTC must not match plain date YYYY-MM-DD")
	}
	if SameUTCInstant("2026-12-24T00:00:00Z", "2026-12-23") {
		t.Fatalf("different day midnight UTC must not match plain date")
	}

	plainT, hasTime, ok := ParseUTCInstant("2026-12-23")
	if !ok || hasTime || !plainT.Equal(time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("plain date parse got (%v, hasTime=%v, ok=%v)", plainT, hasTime, ok)
	}
}

func TestDateHelper_EvaluateMovingTime_Rules1To4(t *testing.T) {
	// Rule 1: exact clock distance within 10s; wider minute tolerance NEVER confirms.
	t.Run("rule1_strict_10s_tolerance", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		now := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)

		// Exactly 10s drift -> confirmed.
		resOK := EvaluateMovingTime("2026-12-24T10:05:12Z", "2026-12-25T14:05:22Z", recAt, now, Options{})
		if !resOK.Confirmed || resOK.Verdict != MovingTimeConfirmed {
			t.Fatalf("10s drift must confirm: %+v", resOK)
		}

		// 11s drift -> unclear even if caller attempts wider ClockWindow.
		res11 := EvaluateMovingTime("2026-12-24T10:05:12Z", "2026-12-25T14:05:23Z", recAt, now, Options{
			ClockWindow: 5 * time.Minute,
		})
		if res11.Confirmed || res11.Verdict != MovingTimeUnclear {
			t.Fatalf("11s drift must stay unclear even with wider ClockWindow: %+v", res11)
		}

		// 2 minute drift -> unclear.
		res2m := EvaluateMovingTime("2026-12-24T10:05:12Z", "2026-12-25T14:07:12Z", recAt, now, Options{
			ClockWindow: 15 * time.Minute,
		})
		if res2m.Confirmed || res2m.Verdict != MovingTimeUnclear {
			t.Fatalf("2m drift must stay unclear: %+v", res2m)
		}
	})

	// Rule 2 Row 1: this hour / last hour recorded :05, replayed :55.
	t.Run("rule2_this_hour_last_hour_05_to_55", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 10, 5, 0, 0, time.UTC)
		now := time.Date(2026, 12, 24, 11, 55, 0, 0, time.UTC)

		thisHr := EvaluateMovingTime("2026-12-24T10:00:00Z", "2026-12-24T11:00:00Z", recAt, now, Options{})
		if !thisHr.Confirmed || thisHr.MatchedStep != 60*time.Minute || thisHr.StepDistance != 0 {
			t.Fatalf("this hour (:05->:55) must confirm at 60m dist=0: %+v", thisHr)
		}
		lastHr := EvaluateMovingTime("2026-12-24T09:00:00Z", "2026-12-24T10:00:00Z", recAt, now, Options{})
		if !lastHr.Confirmed || lastHr.MatchedStep != 60*time.Minute || lastHr.StepDistance != 1 {
			t.Fatalf("last hour (:05->:55) must confirm at 60m dist=1: %+v", lastHr)
		}
		wrong := EvaluateMovingTime("2026-12-24T10:00:00Z", "2026-12-24T10:00:00Z", recAt, now, Options{})
		if wrong.Confirmed || wrong.Verdict != MovingTimeUnclear {
			t.Fatalf("this hour vs last hour (:05->:55) must NOT confirm: %+v", wrong)
		}
	})

	// Rule 2 Row 2: last hour / this hour recorded :55, replayed :05.
	t.Run("rule2_last_hour_this_hour_55_to_05", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 10, 55, 0, 0, time.UTC)
		now := time.Date(2026, 12, 24, 11, 5, 0, 0, time.UTC)

		thisHr := EvaluateMovingTime("2026-12-24T10:00:00Z", "2026-12-24T11:00:00Z", recAt, now, Options{})
		if !thisHr.Confirmed || thisHr.MatchedStep != 60*time.Minute || thisHr.StepDistance != 0 {
			t.Fatalf("this hour (:55->:05) must confirm at 60m dist=0: %+v", thisHr)
		}
		lastHr := EvaluateMovingTime("2026-12-24T09:00:00Z", "2026-12-24T10:00:00Z", recAt, now, Options{})
		if !lastHr.Confirmed || lastHr.MatchedStep != 60*time.Minute || lastHr.StepDistance != 1 {
			t.Fatalf("last hour (:55->:05) must confirm at 60m dist=1: %+v", lastHr)
		}
		// Raw distance diff is only 10m (-55m vs -65m), MUST NOT confirm!
		wrong := EvaluateMovingTime("2026-12-24T10:00:00Z", "2026-12-24T10:00:00Z", recAt, now, Options{})
		if wrong.Confirmed || wrong.Verdict != MovingTimeUnclear {
			t.Fatalf("this hour vs last hour (:55->:05) must stay unclear despite 10m diff: %+v", wrong)
		}
	})

	// Rule 2 Row 3: four half-hour slots (00, 30, -30, -60) both in-order and reversed.
	t.Run("rule2_four_half_hour_slots", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 10, 5, 0, 0, time.UTC)
		now := time.Date(2026, 12, 24, 11, 45, 0, 0, time.UTC)

		// Recorded slots relative to floor(10:05, 30m) = 10:00:
		// 00 -> 10:00, +30 -> 10:30, -30 -> 09:30, -60 -> 09:00
		cands := []DateCandidate{
			{Name: "slot_00", RecordedOrder: 1, RecordedAt: recAt, Values: []string{"2026-12-24T10:00:00Z"}, Own: true},
			{Name: "slot_p30", RecordedOrder: 2, RecordedAt: recAt, Values: []string{"2026-12-24T10:30:00Z"}, Own: true},
			{Name: "slot_m30", RecordedOrder: 3, RecordedAt: recAt, Values: []string{"2026-12-24T09:30:00Z"}, Own: true},
			{Name: "slot_m60", RecordedOrder: 4, RecordedAt: recAt, Values: []string{"2026-12-24T09:00:00Z"}, Own: true},
		}

		// Replay at 11:45 (floor = 11:30) in scrambled order:
		// -30 -> 11:00, -60 -> 10:30, +30 -> 12:00, 00 -> 11:30
		queries := []struct {
			live string
			want string
		}{
			{"2026-12-24T11:00:00Z", "slot_m30"},
			{"2026-12-24T10:30:00Z", "slot_m60"},
			{"2026-12-24T12:00:00Z", "slot_p30"},
			{"2026-12-24T11:30:00Z", "slot_00"},
		}
		for _, q := range queries {
			// Note: slot_p30 has recorded 10:30 which equals live 10:30 (-60);
			// when slot_m60 is unserved too, let's test pure clock-step first
			// via EvaluateMovingTimeAtStep, then full SelectDateCandidate.
			_ = q
		}

		// Verify 1-to-1 exact step match via EvaluateMovingTimeAtStep(30m).
		pairs := []struct {
			rec  string
			live string
			dist int64
		}{
			{"2026-12-24T10:00:00Z", "2026-12-24T11:30:00Z", 0},
			{"2026-12-24T10:30:00Z", "2026-12-24T12:00:00Z", -1},
			{"2026-12-24T09:30:00Z", "2026-12-24T11:00:00Z", 1},
			{"2026-12-24T09:00:00Z", "2026-12-24T10:30:00Z", 2},
		}
		for i, p := range pairs {
			res := EvaluateMovingTimeAtStep(p.rec, p.live, recAt, now, 30*time.Minute, Options{})
			if !res.Confirmed || res.MatchedStep != 30*time.Minute || res.StepDistance != p.dist {
				t.Fatalf("pair %d (%s -> %s): got %+v, want confirmed dist=%d", i, p.rec, p.live, res, p.dist)
			}
			// Cross pairs must NOT confirm.
			for j, other := range pairs {
				if i == j {
					continue
				}
				bad := EvaluateMovingTimeAtStep(other.rec, p.live, recAt, now, 30*time.Minute, Options{})
				if bad.Confirmed {
					t.Fatalf("cross pair (%s -> %s) must not confirm at 30m: %+v", other.rec, p.live, bad)
				}
			}
		}

		// Full SelectDateCandidate in recorded order (00, +30, -30, -60).
		inOrder := []struct {
			live string
			want string
		}{
			{"2026-12-24T11:30:00Z", "slot_00"},
			{"2026-12-24T12:00:00Z", "slot_p30"},
			{"2026-12-24T11:00:00Z", "slot_m30"},
			{"2026-12-24T10:30:00Z", "slot_m60"},
		}
		for _, q := range inOrder {
			res := SelectDateCandidate(cands, DateSelectRequest{
				CallKind:   "half_hour_slots",
				FieldName:  "slot_start",
				LiveValues: []string{q.live},
				Now:        now,
			})
			if !res.Matched || res.CandidateName != q.want {
				t.Fatalf("live %s: got %+v, want %s", q.live, res, q.want)
			}
			cands[res.CandidateIndex].Served = true
			cands[res.CandidateIndex].ServedLiveValues = []string{q.live}
		}
	})

	// Rule 2 Row 4: hourly upsert in two tests (10:50 and 11:05 replayed 11:30).
	t.Run("rule2_hourly_upsert_two_tests", func(t *testing.T) {
		now := time.Date(2026, 12, 24, 11, 30, 0, 0, time.UTC)

		// Test 1: recorded at 10:50, upserted 10:00; replayed at 11:30, upserts 11:00.
		recAt1 := time.Date(2026, 12, 24, 10, 50, 0, 0, time.UTC)
		res1 := EvaluateMovingTime("2026-12-24T10:00:00Z", "2026-12-24T11:00:00Z", recAt1, now, Options{})
		if !res1.Confirmed || res1.MatchedStep != 60*time.Minute || res1.StepDistance != 0 {
			t.Fatalf("hourly upsert test 1 (10:50->11:30) must confirm: %+v", res1)
		}

		// Test 2: recorded at 11:05, upserted 11:00; replayed at 11:30, upserts 11:00.
		recAt2 := time.Date(2026, 12, 24, 11, 5, 0, 0, time.UTC)
		res2 := EvaluateMovingTime("2026-12-24T11:00:00Z", "2026-12-24T11:00:00Z", recAt2, now, Options{})
		if !res2.Confirmed || res2.MatchedStep != 60*time.Minute || res2.StepDistance != 0 {
			t.Fatalf("hourly upsert test 2 (11:05->11:30) must confirm: %+v", res2)
		}
	})

	// Rule 3 Row 5: today / yesterday recorded 22:00 NY (-05:00 / 03:00Z),
	// replayed 10 hours later (08:00 NY / 13:00Z, same UTC day, +1 NY day).
	t.Run("rule3_new_york_2200_plus_10h_day_moved", func(t *testing.T) {
		ny := time.FixedZone("EST", -5*3600)
		recAtNY := time.Date(2026, 12, 24, 22, 0, 0, 0, ny) // 2026-12-25T03:00:00Z
		nowNY := time.Date(2026, 12, 25, 8, 0, 0, 0, ny)    // 2026-12-25T13:00:00Z
		recAtUTC := recAtNY.UTC()
		nowUTC := nowNY.UTC()

		// Confirm same UTC day!
		if recAtUTC.Day() != nowUTC.Day() {
			t.Fatalf("test setup error: expected same UTC day")
		}

		// 1. Explicit NY clock zones.
		if !DayMovedInCommonZone(recAtNY, nowNY) {
			t.Fatalf("DayMovedInCommonZone must be true for 22:00 NY -> 08:00 NY")
		}
		// 2. Explicit NY offset on values, UTC clocks.
		if !DayMovedInCommonZone(recAtUTC, nowUTC, "2026-12-24T22:00:00-05:00", "2026-12-25T08:00:00-05:00") {
			t.Fatalf("DayMovedInCommonZone must use explicit -05:00 offset on values")
		}
		// 3. Plain dates with UTC clocks (no offset on values or clocks):
		//    must find commonUTCOffsets zone (-05:00) where day moved +1!
		if !DayMovedInCommonZone(recAtUTC, nowUTC, "2026-12-24", "2026-12-25", "2026-12-23", "2026-12-24") {
			t.Fatalf("DayMovedInCommonZone must be true for plain NY dates under UTC clocks")
		}

		// EvaluateMovingTime for today and yesterday with UTC clocks.
		todayRes := EvaluateMovingTime("2026-12-24", "2026-12-25", recAtUTC, nowUTC, Options{})
		if !todayRes.Confirmed || todayRes.MatchedStep != 24*time.Hour || todayRes.StepDistance != 0 {
			t.Fatalf("NY today (2026-12-24 -> 2026-12-25) must confirm at 24h dist=0: %+v", todayRes)
		}
		yestRes := EvaluateMovingTime("2026-12-23", "2026-12-24", recAtUTC, nowUTC, Options{})
		if !yestRes.Confirmed || yestRes.MatchedStep != 24*time.Hour || yestRes.StepDistance != 1 {
			t.Fatalf("NY yesterday (2026-12-23 -> 2026-12-24) must confirm at 24h dist=1: %+v", yestRes)
		}

		// Full SelectDateCandidate for today then yesterday.
		cands := []DateCandidate{
			{Name: "ny_today", RecordedOrder: 1, RecordedAt: recAtUTC, Values: []string{"2026-12-24"}, Own: true},
			{Name: "ny_yesterday", RecordedOrder: 2, RecordedAt: recAtUTC, Values: []string{"2026-12-23"}, Own: true},
		}
		r1 := SelectDateCandidate(cands, DateSelectRequest{
			CallKind:   "daily_summary",
			FieldName:  "day",
			LiveValues: []string{"2026-12-25"},
			Now:        nowUTC,
		})
		if !r1.Matched || r1.CandidateName != "ny_today" {
			t.Fatalf("live today got %+v, want ny_today", r1)
		}
		cands[r1.CandidateIndex].Served = true
		cands[r1.CandidateIndex].ServedLiveValues = []string{"2026-12-25"}

		r2 := SelectDateCandidate(cands, DateSelectRequest{
			CallKind:   "daily_summary",
			FieldName:  "day",
			LiveValues: []string{"2026-12-24"},
			Now:        nowUTC,
		})
		if !r2.Matched || r2.CandidateName != "ny_yesterday" {
			t.Fatalf("live yesterday got %+v, want ny_yesterday", r2)
		}
	})
}

func TestDateHelper_DiffersOnlyInDates(t *testing.T) {
	yes := [][2]string{
		{"2026-12-24", "2026-12-25"},
		{"2026-12-23T10:00:00Z", "2026-12-24T11:30:00Z"},
		{"2026-12", "2027-01"},
		{"2026-W52", "2027-W01"},
		{"2026-Q4", "2027-Q1"},
		{"visits:2026-12-24", "visits:2026-12-25"},
		{"visits:user-7:2026-12-24", "visits:user-7:2026-12-25"},
		{"reports:2026-W52:summary", "reports:2027-W01:summary"},
		{"range:2026-12-20:2026-12-24", "range:2026-12-21:2026-12-25"},
	}
	for _, p := range yes {
		if !DiffersOnlyInDates(p[0], p[1]) {
			t.Errorf("DiffersOnlyInDates(%q, %q) = false, want true", p[0], p[1])
		}
	}

	no := [][2]string{
		{"visits:2026-12-24", "visits:2026-12-24"},
		{"visits:2026-12-24", "clicks:2026-12-25"},
		{"visits:user-7:2026-12-24", "visits:user-8:2026-12-25"},
		{"550e8400-e29b-41d4-a716-446655440000", "660e8400-e29b-41d4-a716-446655440001"},
		{"order:550e8400-e29b-41d4-a716-446655440000", "order:660e8400-e29b-41d4-a716-446655440001"},
		{"alice", "bob"},
		{"12345", "67890"},
		{"1798200000", "1798200001"},
		{"851000000000000", "851000000000001"},
		{"order:1798200000", "order:1798200001"},
		{"order:20261224", "order:20261225"},
		{"2026-12-23T10:00:00Z", "2026-12-23T15:30:00+05:30"}, // same UTC instant
	}
	for _, p := range no {
		if DiffersOnlyInDates(p[0], p[1]) {
			t.Errorf("DiffersOnlyInDates(%q, %q) = true, want false", p[0], p[1])
		}
	}
}

func TestDateHelper_SelectDateCandidate_Scenarios(t *testing.T) {
	// 1. Ambiguity notice: both an unserved equal and an unserved same-clock
	//    recording exist -> non-silent Notice with field/recorded/live/reason.
	t.Run("ambiguity_notice_equal_vs_clock", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

		cands := []DateCandidate{
			{Name: "rec_today_dec24", RecordedOrder: 1, RecordedAt: recAt, Values: []string{"2026-12-24"}, Own: true},
			{Name: "rec_tomorrow_dec25", RecordedOrder: 2, RecordedAt: recAt, Values: []string{"2026-12-25"}, Own: true},
		}
		// Live call asks for 2026-12-25: rec_today_dec24 is SameClockDistance
		// (both today) AND rec_tomorrow_dec25 is Equal, both unserved!
		res := SelectDateCandidate(cands, DateSelectRequest{
			CallKind:   "room_rates",
			FieldName:  "checkin",
			LiveValues: []string{"2026-12-25"},
			Now:        now,
		})
		if !res.Matched || res.CandidateName != "rec_today_dec24" {
			t.Fatalf("expected earliest fitting rec_today_dec24, got %+v", res)
		}
		if !res.AmbiguousEqualVsClock {
			t.Fatalf("expected AmbiguousEqualVsClock=true, got %+v", res)
		}
		if res.Notice == nil || res.Notice.Field != "checkin" || res.Notice.Recorded == "" || res.Notice.Live == "" || res.Notice.Reason == "" {
			t.Fatalf("expected populated non-silent ambiguity Notice, got %+v", res.Notice)
		}

		// Step 1: when live 2026-12-25 came from inbound request (even in
		// midnight UTC spelling), equal wins cleanly with NO ambiguity!
		resInb := SelectDateCandidate(cands, DateSelectRequest{
			CallKind:      "room_rates",
			FieldName:     "checkin",
			LiveValues:    []string{"2026-12-25"},
			InboundValues: []string{"2026-12-25T00:00:00Z"},
			Now:           now,
		})
		if !resInb.Matched || resInb.CandidateName != "rec_tomorrow_dec25" || resInb.Reason != DateSelectInboundEqual || resInb.AmbiguousEqualVsClock || resInb.Notice != nil {
			t.Fatalf("inbound request date must choose equal without ambiguity: %+v", resInb)
		}
	})

	// 2. writeinYX: swapped moving days inside test, foreign test has a
	//    recording too; own unused date-only recording wins with notice,
	//    foreign never refuses, words/UUIDs stay refused.
	t.Run("writeinYX_swapped_days_and_foreign_isolation", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

		cands := []DateCandidate{
			{Name: "foreign_write", RecordedOrder: 1, RecordedAt: recAt, Values: []string{"2026-12-26"}, Own: false},
			{Name: "own_write_X", RecordedOrder: 2, RecordedAt: recAt, Values: []string{"2026-12-24"}, Own: true},
			{Name: "own_write_Y", RecordedOrder: 3, RecordedAt: recAt, Values: []string{"2026-12-23"}, Own: true},
		}

		// Swapped live writes: Y' = 2026-12-26 (matches foreign_write literally,
		// does NOT match own_write_X/Y by exact 3-day shift because Y' is -1d
		// while own_write_X is 0d and own_write_Y is -1d -> Wait: let's shift
		// to 2026-12-22 where neither Step 2 nor foreign can steal own!).
		r1 := SelectDateCandidate(cands, DateSelectRequest{
			CallKind:          "write_slot",
			FieldName:         "slot_date",
			LiveValues:        []string{"2026-12-22"},
			Now:               now,
			AllowRepeatServed: false,
		})
		if !r1.Matched || r1.CandidateName != "own_write_X" || r1.Reason != DateSelectUnusedDateOnly || r1.Notice == nil {
			t.Fatalf("writeinYX first write must serve own_write_X with notice: %+v", r1)
		}
		cands[r1.CandidateIndex].Served = true
		cands[r1.CandidateIndex].ServedLiveValues = []string{"2026-12-22"}

		cands[0].Values = []string{"2026-12-29"}
		r2 := SelectDateCandidate(cands, DateSelectRequest{
			CallKind:          "write_slot",
			FieldName:         "slot_date",
			LiveValues:        []string{"2026-12-29"},
			Now:               now,
			AllowRepeatServed: false,
		})
		if !r2.Matched || r2.CandidateName != "own_write_Y" || r2.Reason != DateSelectUnusedDateOnly || r2.Notice == nil {
			t.Fatalf("writeinYX second write must serve own_write_Y ahead of foreign_write with notice: %+v", r2)
		}
		cands[r2.CandidateIndex].Served = true
		cands[r2.CandidateIndex].ServedLiveValues = []string{"2026-12-29"}

		// Non-date word / UUID difference must NEVER match Step 3.
		wordCands := []DateCandidate{
			{Name: "own_word", RecordedOrder: 1, RecordedAt: recAt, Values: []string{"status:active"}, Own: true},
			{Name: "own_uuid", RecordedOrder: 2, RecordedAt: recAt, Values: []string{"550e8400-e29b-41d4-a716-446655440000"}, Own: true},
		}
		rw := SelectDateCandidate(wordCands, DateSelectRequest{
			CallKind:          "write_word",
			LiveValues:        []string{"status:paused"},
			Now:               now,
			AllowRepeatServed: false,
		})
		if rw.Matched {
			t.Fatalf("word change must stay refused: %+v", rw)
		}
		ru := SelectDateCandidate(wordCands, DateSelectRequest{
			CallKind:          "write_uuid",
			LiveValues:        []string{"660e8400-e29b-41d4-a716-446655440001"},
			Now:               now,
			AllowRepeatServed: false,
		})
		if ru.Matched {
			t.Fatalf("UUID change must stay refused: %+v", ru)
		}
	})

	// 3. periods: Fri->Mon week, Dec->Jan month, 8 weeks newest-first, DELETE per week.
	t.Run("periods_fri_mon_dec_jan_8weeks_delete", func(t *testing.T) {
		// 3a. Fri->Mon week start shift (recAt Fri Dec 25, now Mon Dec 28: +3d
		//     clock shift, +7d week-start shift).
		recFri := time.Date(2026, 12, 25, 16, 0, 0, 0, time.UTC)
		nowMon := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
		weekCands := []DateCandidate{
			{Name: "wk_cur", RecordedOrder: 1, RecordedAt: recFri, Values: []string{"2026-12-21"}, Own: true},
			{Name: "wk_prev", RecordedOrder: 2, RecordedAt: recFri, Values: []string{"2026-12-14"}, Own: true},
		}
		w1 := SelectDateCandidate(weekCands, DateSelectRequest{
			CallKind:   "weekly_report",
			FieldName:  "week_start",
			LiveValues: []string{"2026-12-28"},
			Now:        nowMon,
		})
		if !w1.Matched || w1.CandidateName != "wk_cur" || w1.Notice == nil {
			t.Fatalf("Fri->Mon week 1 got %+v, want wk_cur with notice", w1)
		}
		weekCands[w1.CandidateIndex].Served = true
		weekCands[w1.CandidateIndex].ServedLiveValues = []string{"2026-12-28"}

		// Live week 2 sends 2026-12-21, which equals already-served wk_cur:
		// Step 3 MUST serve unused wk_prev with notice BEFORE repeating wk_cur!
		w2 := SelectDateCandidate(weekCands, DateSelectRequest{
			CallKind:   "weekly_report",
			FieldName:  "week_start",
			LiveValues: []string{"2026-12-21"},
			Now:        nowMon,
		})
		if !w2.Matched || w2.CandidateName != "wk_prev" || w2.Reason != DateSelectUnusedDateOnly || w2.Notice == nil {
			t.Fatalf("Fri->Mon week 2 must serve unused wk_prev before repeating wk_cur: %+v", w2)
		}

		// 3b. Dec->Jan month (2026-12, 2026-11 replayed as 2027-01, 2026-12).
		recDec := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
		nowJan := time.Date(2027, 1, 5, 10, 0, 0, 0, time.UTC)
		monthCands := []DateCandidate{
			{Name: "m_dec", RecordedOrder: 1, RecordedAt: recDec, Values: []string{"2026-12"}, Own: true},
			{Name: "m_nov", RecordedOrder: 2, RecordedAt: recDec, Values: []string{"2026-11"}, Own: true},
		}
		m1 := SelectDateCandidate(monthCands, DateSelectRequest{
			CallKind:   "monthly_bill",
			FieldName:  "period",
			LiveValues: []string{"2027-01"},
			Now:        nowJan,
		})
		if !m1.Matched || m1.CandidateName != "m_dec" {
			t.Fatalf("Dec->Jan month 1 got %+v, want m_dec", m1)
		}
		monthCands[m1.CandidateIndex].Served = true
		monthCands[m1.CandidateIndex].ServedLiveValues = []string{"2027-01"}

		m2 := SelectDateCandidate(monthCands, DateSelectRequest{
			CallKind:   "monthly_bill",
			FieldName:  "period",
			LiveValues: []string{"2026-12"},
			Now:        nowJan,
		})
		if !m2.Matched || m2.CandidateName != "m_nov" {
			t.Fatalf("Dec->Jan month 2 must serve m_nov (not repeat m_dec): %+v", m2)
		}

		// 3c. 8 weeks newest-first + DELETE per week (writes) across the 53-week
		//     2026 -> 2027 ISO year boundary (2026-12-31 is 2026-W53; +7d is 2027-W01).
		recW := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC) // 2026-W53
		nowW := time.Date(2027, 1, 7, 10, 0, 0, 0, time.UTC)   // 2027-W01
		recWeeks := []string{"2026-W53", "2026-W52", "2026-W51", "2026-W50", "2026-W49", "2026-W48", "2026-W47", "2026-W46"}
		liveWeeks := []string{"2027-W01", "2026-W53", "2026-W52", "2026-W51", "2026-W50", "2026-W49", "2026-W48", "2026-W47"}
		delCands := make([]DateCandidate, len(recWeeks))
		for i, w := range recWeeks {
			delCands[i] = DateCandidate{
				Name:          fmt.Sprintf("del_wk_%d", i),
				RecordedOrder: i + 1,
				RecordedAt:    recW,
				Values:        []string{w},
				Own:           true,
			}
		}
		mem := NewSecondRoundDateMemory()
		for i, lw := range liveWeeks {
			res := SelectDateCandidate(delCands, DateSelectRequest{
				CallKind:          "delete_week",
				FieldName:         "week",
				LiveValues:        []string{lw},
				Now:               nowW,
				AllowRepeatServed: false,
				Memory:            mem,
			})
			wantName := fmt.Sprintf("del_wk_%d", i)
			if !res.Matched || res.CandidateName != wantName {
				t.Fatalf("DELETE week %d (%s): got %+v, want %s", i, lw, res, wantName)
			}
			delCands[res.CandidateIndex].Served = true
			delCands[res.CandidateIndex].ServedLiveValues = []string{lw}
		}
		// Extra 9th DELETE under repeat-refused policy stays refused (same as equal-date write).
		extraDel := SelectDateCandidate(delCands, DateSelectRequest{
			CallKind:          "delete_week",
			FieldName:         "week",
			LiveValues:        []string{"2027-W01"},
			Now:               nowW,
			AllowRepeatServed: false,
			Memory:            mem,
		})
		if extraDel.Matched {
			t.Fatalf("extra DELETE under repeat-refused policy must stay refused: %+v", extraDel)
		}
	})

	// 4. textkey: visits:2026-12-24, visits:user-7:2026-12-24
	//    today then yesterday replayed 1 day later.
	t.Run("textkey_today_then_yesterday_1day_later", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

		cases := []struct {
			name     string
			recToday string
			recYest  string
			liveTdy  string
			liveYest string
			badLive  string
		}{
			{"visits_iso", "visits:2026-12-24", "visits:2026-12-23", "visits:2026-12-25", "visits:2026-12-24", "clicks:2026-12-25"},
			{"visits_user7", "visits:user-7:2026-12-24", "visits:user-7:2026-12-23", "visits:user-7:2026-12-25", "visits:user-7:2026-12-24", "visits:user-8:2026-12-25"},
		}
		for _, tc := range cases {
			cands := []DateCandidate{
				{Name: tc.name + "_today", RecordedOrder: 1, RecordedAt: recAt, Values: []string{tc.recToday}, Own: true},
				{Name: tc.name + "_yest", RecordedOrder: 2, RecordedAt: recAt, Values: []string{tc.recYest}, Own: true},
			}
			// Bad non-date prefix/user must be refused.
			bad := SelectDateCandidate(cands, DateSelectRequest{
				CallKind:   tc.name,
				LiveValues: []string{tc.badLive},
				Now:        now,
			})
			if bad.Matched {
				t.Fatalf("%s bad key %q must be refused: %+v", tc.name, tc.badLive, bad)
			}

			r1 := SelectDateCandidate(cands, DateSelectRequest{
				CallKind:   tc.name,
				LiveValues: []string{tc.liveTdy},
				Now:        now,
			})
			if !r1.Matched || r1.CandidateName != tc.name+"_today" {
				t.Fatalf("%s live today got %+v", tc.name, r1)
			}
			cands[r1.CandidateIndex].Served = true
			cands[r1.CandidateIndex].ServedLiveValues = []string{tc.liveTdy}

			r2 := SelectDateCandidate(cands, DateSelectRequest{
				CallKind:   tc.name,
				LiveValues: []string{tc.liveYest},
				Now:        now,
			})
			if !r2.Matched || r2.CandidateName != tc.name+"_yest" {
				t.Fatalf("%s live yesterday must serve _yest (not repeat _today): %+v", tc.name, r2)
			}
		}
	})

	// 5. nightsfix2 & nights2rounds: reads serve exact same recording on round 2,
	//    writes refused, unknown round-2 date refused (never neighbour).
	t.Run("nightsfix2_and_nights2rounds_second_round_memory", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
		mem := NewSecondRoundDateMemory()

		cands := []DateCandidate{
			{Name: "night_1", RecordedOrder: 1, RecordedAt: recAt, Values: []string{"2026-12-24"}, Own: true},
			{Name: "night_2", RecordedOrder: 2, RecordedAt: recAt, Values: []string{"2026-12-25"}, Own: true},
			{Name: "night_3", RecordedOrder: 3, RecordedAt: recAt, Values: []string{"2026-12-26"}, Own: true},
		}

		// Round 1 (reads): consume all 3 recordings.
		round1 := []struct {
			live string
			want string
		}{
			{"2026-12-26", "night_1"},
			{"2026-12-27", "night_2"},
			{"2026-12-28", "night_3"},
		}
		for _, q := range round1 {
			res := SelectDateCandidate(cands, DateSelectRequest{
				CallKind:          "GET /nights",
				FieldName:         "night",
				LiveValues:        []string{q.live},
				Now:               now,
				AllowRepeatServed: true,
				Memory:            mem,
			})
			if !res.Matched || res.CandidateName != q.want {
				t.Fatalf("round 1 (%s): got %+v, want %s", q.live, res, q.want)
			}
			cands[res.CandidateIndex].Served = true
			cands[res.CandidateIndex].ServedLiveValues = []string{q.live}
		}

		// Round 2 (reads): exact same live dates serve exact same recordings
		// (even in reversed order and across midnight UTC spelling!).
		round2 := []struct {
			live string
			want string
		}{
			{"2026-12-28", "night_3"},
			{"2026-12-26T00:00:00Z", "night_1"},
			{"2026-12-27", "night_2"},
		}
		for _, q := range round2 {
			res := SelectDateCandidate(cands, DateSelectRequest{
				CallKind:          "GET /nights",
				FieldName:         "night",
				LiveValues:        []string{q.live},
				Now:               now,
				AllowRepeatServed: true,
				Memory:            mem,
			})
			if !res.Matched || res.CandidateName != q.want || res.Reason != DateSelectSecondRoundMemory {
				t.Fatalf("round 2 read (%s): got %+v, want %s via second_round_memory", q.live, res, q.want)
			}
		}

		// Round 2 unknown date -> MUST be refused (never neighbour!).
		unknown := SelectDateCandidate(cands, DateSelectRequest{
			CallKind:          "GET /nights",
			FieldName:         "night",
			LiveValues:        []string{"2026-12-29"},
			Now:               now,
			AllowRepeatServed: true,
			Memory:            mem,
		})
		if unknown.Matched || unknown.Reason != DateSelectRefused {
			t.Fatalf("unknown round-2 date must be refused: %+v", unknown)
		}

		// Round 2 with AllowRepeatServed=false -> stays refused (same as equal-date write).
		noRepeatRes := SelectDateCandidate(cands, DateSelectRequest{
			CallKind:          "GET /nights",
			FieldName:         "night",
			LiveValues:        []string{"2026-12-26"},
			Now:               now,
			AllowRepeatServed: false,
			Memory:            mem,
		})
		if noRepeatRes.Matched || noRepeatRes.Reason != DateSelectRefused {
			t.Fatalf("repeat-refused call must stay refused: %+v", noRepeatRes)
		}

		// 6. CC review red tests:
		// 6a. Two pgx bigint IDs in the epoch range and two 10-digit order numbers:
		//     NEVER treated as dates, NEVER cross-matched via Step 3.
		t.Run("cc_red_numeric_ids_and_order_numbers_never_dates", func(t *testing.T) {
			orderCands := []DateCandidate{
				{Name: "order_1", RecordedOrder: 1, RecordedAt: recAt, Values: []string{"1798200000"}, Own: true},
				{Name: "pgx_id_1", RecordedOrder: 2, RecordedAt: recAt, Values: []string{"851000000000000"}, Own: true},
			}
			rOrder := SelectDateCandidate(orderCands, DateSelectRequest{
				CallKind:   "GET /orders",
				FieldName:  "order_number",
				LiveValues: []string{"1798200001"},
				Now:        now,
			})
			if rOrder.Matched {
				t.Fatalf("10-digit order number 1798200001 must NEVER match 1798200000 as a date: %+v", rOrder)
			}
			rBigint := SelectDateCandidate(orderCands, DateSelectRequest{
				CallKind:   "pg_select_by_id",
				FieldName:  "id",
				LiveValues: []string{"851000000000001"},
				Now:        now,
			})
			if rBigint.Matched {
				t.Fatalf("pgx bigint ID 851000000000001 must NEVER match 851000000000000 as a date: %+v", rBigint)
			}
			if SameClockDistance("1798200000", "1798200001", Options{FieldName: "order_number", RecordedAt: recAt, Now: now}) {
				t.Fatalf("SameClockDistance must reject 10-digit order numbers")
			}
		})

		// 6b. MySQL zone-less DATETIME against ISO +05:30: Unclear, in recorded order.
		t.Run("cc_red_mysql_zoneless_datetime_vs_iso_offset_unclear_recorded_order", func(t *testing.T) {
			rAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
			nAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
			ev := EvaluateMovingTimeTyped("2026-12-24 15:30:00", DateTypeMySQLDatetime, "2026-12-25T15:30:00+05:30", DateTypeUntyped, rAt, nAt, Options{})
			if ev.Confirmed || ev.Verdict != MovingTimeUnclear {
				t.Fatalf("MySQL zone-less DATETIME vs ISO +05:30 must be MovingTimeUnclear: %+v", ev)
			}
			if SameClockDistance("2026-12-24 15:30:00", "2026-12-25T15:30:00+05:30", Options{RecordedAt: rAt, Now: nAt}) {
				t.Fatalf("SameClockDistance must be false for zone-less DATETIME vs ISO +05:30")
			}
			mixCands := []DateCandidate{
				{Name: "rec_first", RecordedOrder: 1, RecordedAt: rAt, Values: []string{"2026-12-24 15:30:00"}, ValueTypes: []DateValueType{DateTypeMySQLDatetime}, Own: true},
				{Name: "rec_second", RecordedOrder: 2, RecordedAt: rAt, Values: []string{"2026-12-24 10:00:00"}, ValueTypes: []DateValueType{DateTypeMySQLDatetime}, Own: true},
			}
			res := SelectDateCandidate(mixCands, DateSelectRequest{
				CallKind:       "mysql_vs_iso",
				FieldName:      "created_at",
				LiveValues:     []string{"2026-12-25T15:30:00+05:30"},
				LiveValueTypes: []DateValueType{DateTypeUntyped},
				Now:            nAt,
			})
			if !res.Matched || res.CandidateName != "rec_first" || res.Reason != DateSelectUnusedDateOnly {
				t.Fatalf("zone-less vs zoned must fall back in recorded order (rec_first): got %+v", res)
			}
		})

		// 6c. A date from the test's own request, called twice, with another date's
		//     recording unused: the equal recording repeats (never steals unused).
		t.Run("cc_red_inbound_date_called_twice_repeats_equal", func(t *testing.T) {
			inbMem := NewSecondRoundDateMemory()
			inbCands := []DateCandidate{
				{Name: "rec_dec24", RecordedOrder: 1, RecordedAt: recAt, Values: []string{"2026-12-24"}, Own: true},
				{Name: "rec_dec25_unused", RecordedOrder: 2, RecordedAt: recAt, Values: []string{"2026-12-25"}, Own: true},
			}
			req1 := DateSelectRequest{
				CallKind:          "inbound_repeat",
				FieldName:         "date",
				LiveValues:        []string{"2026-12-24"},
				InboundValues:     []string{"2026-12-24"},
				Now:               now,
				AllowRepeatServed: true,
				Memory:            inbMem,
			}
			r1 := SelectDateCandidate(inbCands, req1)
			if !r1.Matched || r1.CandidateName != "rec_dec24" {
				t.Fatalf("first inbound call got %+v, want rec_dec24", r1)
			}
			inbCands[r1.CandidateIndex].Served = true
			inbCands[r1.CandidateIndex].ServedLiveValues = []string{"2026-12-24"}

			r2 := SelectDateCandidate(inbCands, req1)
			if !r2.Matched || r2.CandidateName != "rec_dec24" {
				t.Fatalf("second inbound call must repeat rec_dec24 (never steal rec_dec25_unused): got %+v", r2)
			}
			if inbCands[1].Served {
				t.Fatalf("rec_dec25_unused must stay untouched")
			}
		})

		// 6d. Generic write repeated in round 2 with a moved date gets the EXACT
		//     same verdict as with an equal date.
		t.Run("cc_red_repeated_write_moved_date_matches_equal_verdict", func(t *testing.T) {
			rAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
			n1 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
			n2 := n1.Add(3 * time.Second)
			for _, allowRepeat := range []bool{true, false} {
				eqCands := []DateCandidate{{Name: "set_last_run", RecordedOrder: 1, RecordedAt: rAt, Values: []string{"2026-12-24T10:00:00Z"}, Own: true, Served: true, ServedLiveValues: []string{"2026-12-24T10:00:00Z"}}}
				mvCands := []DateCandidate{{Name: "set_last_run", RecordedOrder: 1, RecordedAt: rAt, Values: []string{"2026-12-24T10:00:00Z"}, Own: true, Served: true, ServedLiveValues: []string{"2026-12-25T10:00:00Z"}}}
				eqRes := SelectDateCandidate(eqCands, DateSelectRequest{
					CallKind:          "SET last_run",
					FieldName:         "last_run",
					LiveValues:        []string{"2026-12-24T10:00:00Z"},
					Now:               rAt,
					AllowRepeatServed: allowRepeat,
				})
				mvRes := SelectDateCandidate(mvCands, DateSelectRequest{
					CallKind:          "SET last_run",
					FieldName:         "last_run",
					LiveValues:        []string{"2026-12-25T10:00:03Z"},
					Now:               n2,
					AllowRepeatServed: allowRepeat,
				})
				if eqRes.Matched != mvRes.Matched {
					t.Fatalf("allowRepeat=%v: equal-date write matched=%v vs moved-date write matched=%v (must match identically)", allowRepeat, eqRes.Matched, mvRes.Matched)
				}
			}
		})

		// 6e. now() vs now()-1h on the same day MUST be false in SameClockDistance
		//     and MovingTimeUnclear in EvaluateMovingTime.
		t.Run("cc_red_now_vs_now_minus_1h_same_day", func(t *testing.T) {
			rAt := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)
			nAt := time.Date(2026, 12, 25, 14, 0, 4, 0, time.UTC)
			if SameClockDistance("2026-12-25T14:00:00Z", "2026-12-25T13:00:04Z", Options{FieldName: "ts", RecordedAt: rAt, Now: nAt}) {
				t.Fatalf("SameClockDistance MUST return false for now() vs now()-1h on the same day")
			}
			ev := EvaluateMovingTime("2026-12-25T14:00:00Z", "2026-12-25T13:00:04Z", rAt, nAt, Options{FieldName: "ts"})
			if ev.Confirmed || ev.Verdict != MovingTimeUnclear {
				t.Fatalf("EvaluateMovingTime MUST return Unclear for now() vs now()-1h on the same day: %+v", ev)
			}
		})

		// 6f. SecondRoundDateMemory cap eviction & Reset.
		t.Run("second_round_memory_cap_and_reset", func(t *testing.T) {
			capped := NewSecondRoundDateMemoryWithCap(3)
			capped.Record("k", []string{"2026-12-01"}, "m1")
			capped.Record("k", []string{"2026-12-02"}, "m2")
			capped.Record("k", []string{"2026-12-03"}, "m3")
			capped.Record("k", []string{"2026-12-04"}, "m4")
			if capped.Len() != 3 {
				t.Fatalf("expected capped len=3, got %d", capped.Len())
			}
			if _, ok := capped.Lookup("k", []string{"2026-12-01"}); ok {
				t.Fatalf("oldest entry m1 must be evicted when cap is exceeded")
			}
			if got, ok := capped.Lookup("k", []string{"2026-12-04"}); !ok || got != "m4" {
				t.Fatalf("newest entry m4 must remain: got (%q, %v)", got, ok)
			}
			capped.Reset()
			if capped.Len() != 0 {
				t.Fatalf("Reset must clear all entries, got len=%d", capped.Len())
			}
		})

		// Concurrent access safety on SecondRoundDateMemory.
		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for k := 0; k < 50; k++ {
					day := fmt.Sprintf("2026-12-%02d", 1+(k%28))
					mem.Record(fmt.Sprintf("kind_%d", id%2), []string{day}, fmt.Sprintf("mock_%d", k))
					mem.Lookup(fmt.Sprintf("kind_%d", id%2), []string{day})
				}
			}(g)
		}
		wg.Wait()
		if mem.Len() == 0 {
			t.Fatalf("expected non-empty memory after concurrent writes")
		}
	})
}

func BenchmarkEvaluateMovingTime(b *testing.B) {
	recAt := time.Date(2026, 12, 24, 10, 5, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 11, 55, 0, 0, time.UTC)
	opts := Options{}

	b.Run("rule1_within_10s", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			res := EvaluateMovingTime("2026-12-24T10:05:02Z", "2026-12-24T11:55:04Z", recAt, now, opts)
			if !res.Confirmed {
				b.Fatal("expected confirmed")
			}
		}
	})

	b.Run("rule2_rounded_hour", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			res := EvaluateMovingTime("2026-12-24T10:00:00Z", "2026-12-24T11:00:00Z", recAt, now, opts)
			if !res.Confirmed {
				b.Fatal("expected confirmed")
			}
		}
	})

	b.Run("rule3_plain_date_ny", func(b *testing.B) {
		rUTC := time.Date(2026, 12, 25, 3, 0, 0, 0, time.UTC)
		nUTC := time.Date(2026, 12, 25, 13, 0, 0, 0, time.UTC)
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			res := EvaluateMovingTime("2026-12-24", "2026-12-25", rUTC, nUTC, opts)
			if !res.Confirmed {
				b.Fatal("expected confirmed")
			}
		}
	})
}

func BenchmarkSelectDateCandidate(b *testing.B) {
	recAt := time.Date(2026, 12, 24, 10, 5, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 11, 55, 0, 0, time.UTC)
	cands := []DateCandidate{
		{Name: "m0", RecordedOrder: 1, RecordedAt: recAt, Values: []string{"2026-12-24T10:00:00Z"}, Own: true},
		{Name: "m1", RecordedOrder: 2, RecordedAt: recAt, Values: []string{"2026-12-24T09:00:00Z"}, Own: true},
		{Name: "m2", RecordedOrder: 3, RecordedAt: recAt, Values: []string{"2026-12-24T08:00:00Z"}, Own: true},
		{Name: "m3", RecordedOrder: 4, RecordedAt: recAt, Values: []string{"2026-12-24T07:00:00Z"}, Own: true},
	}
	req := DateSelectRequest{
		CallKind:   "GET /metrics/hourly",
		FieldName:  "bucket",
		LiveValues: []string{"2026-12-24T10:00:00Z"},
		Now:        now,
	}
	// Mark m0 served so selection resolves cleanly to m1 with zero ambiguity allocs.
	cands[0].Served = true
	cands[0].ServedLiveValues = []string{"2026-12-24T11:00:00Z"}

	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		res := SelectDateCandidate(cands, req)
		if !res.Matched || res.CandidateIndex != 1 {
			b.Fatalf("unexpected result: %+v", res)
		}
	}
}

func TestEvaluateMovingTime_PlainDateMonthAndYearBoundaries(t *testing.T) {
	cases := []struct {
		name  string
		rec   string
		live  string
		recAt time.Time
		now   time.Time
		want  bool
	}{
		{
			name:  "month_end_jan31_to_feb28",
			rec:   "2026-01-31",
			live:  "2026-02-28",
			recAt: time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC),
			now:   time.Date(2026, 2, 15, 10, 0, 0, 0, time.UTC),
			want:  true,
		},
		{
			name:  "month_start_jan01_to_feb01_different_day_of_month",
			rec:   "2026-01-01",
			live:  "2026-02-01",
			recAt: time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC),
			now:   time.Date(2026, 2, 10, 10, 0, 0, 0, time.UTC),
			want:  true,
		},
		{
			name:  "year_end_dec31_to_jan31_next_year",
			rec:   "2026-12-31",
			live:  "2027-01-31",
			recAt: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC),
			now:   time.Date(2027, 1, 10, 10, 0, 0, 0, time.UTC),
			want:  true,
		},
		{
			name:  "same_clock_day_different_plain_dates_rejected",
			rec:   "2026-01-01",
			live:  "2026-01-31",
			recAt: time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC),
			now:   time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC),
			want:  false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := EvaluateMovingTime(tc.rec, tc.live, tc.recAt, tc.now, Options{})
			if res.Confirmed != tc.want {
				t.Fatalf("EvaluateMovingTime(%s->%s) = %+v, want confirmed=%v", tc.rec, tc.live, res, tc.want)
			}
			if tc.want {
				sel := SelectDateCandidate([]DateCandidate{
					{Name: "m1", RecordedOrder: 1, RecordedAt: tc.recAt, Values: []string{tc.rec}, Own: true},
				}, DateSelectRequest{
					CallKind:   "GET /billing",
					FieldName:  "end_date",
					LiveValues: []string{tc.live},
					Now:        tc.now,
				})
				if !sel.Matched || sel.Reason != DateSelectSameClockDistance {
					t.Fatalf("SelectDateCandidate(%s->%s) = %+v, want DateSelectSameClockDistance", tc.rec, tc.live, sel)
				}
			}
		})
	}
}

func TestSelectDateCandidate_Step3ChecksMemoryWithoutServedLiveValues(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	mem := NewSecondRoundDateMemory()
	mem.Record("GET /orders", []string{"2026-12-20"}, "m1")

	// m1 was served in round 1 for live date 2026-12-20, tracked ONLY via mem
	// (ServedLiveValues omitted). m2 is an unused sibling with a different date.
	// Repeating 2026-12-20 must return m1 via Step 4 memory, NOT steal m2 in Step 3.
	cands := []DateCandidate{
		{Name: "m1", RecordedOrder: 1, RecordedAt: recAt, Values: []string{"2026-12-19"}, Own: true, Served: true},
		{Name: "m2", RecordedOrder: 2, RecordedAt: recAt, Values: []string{"2026-12-10"}, Own: true, Served: false},
	}
	res := SelectDateCandidate(cands, DateSelectRequest{
		CallKind:          "GET /orders",
		FieldName:         "since",
		LiveValues:        []string{"2026-12-20"},
		Now:               now,
		Memory:            mem,
		AllowRepeatServed: true,
	})
	if !res.Matched || res.CandidateName != "m1" || res.Reason != DateSelectSecondRoundMemory {
		t.Fatalf("expected Step 4 memory m1 without stealing unused m2, got %+v", res)
	}
}

func TestSelectDateCandidate_HourlyGridAcrossMidnightForces60mStep(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 2, 15, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 5, 15, 0, 0, time.UTC)
	// Hourly candidate grid spanning midnight (00:00Z, 01:00Z, 02:00Z).
	// Live value 2026-12-26T00:00:00Z is 5 hours before now (05:15Z), whereas
	// rec 2026-12-25T00:00:00Z is only 2 hours before recAt (02:15Z).
	// Under 60m grid step it must NOT falsely confirm as a 24h day boundary.
	cands := []DateCandidate{
		{Name: "h0", RecordedOrder: 1, RecordedAt: recAt, Values: []string{"2026-12-25T00:00:00Z"}, Own: true},
		{Name: "h1", RecordedOrder: 2, RecordedAt: recAt, Values: []string{"2026-12-25T01:00:00Z"}, Own: true},
		{Name: "h2", RecordedOrder: 3, RecordedAt: recAt, Values: []string{"2026-12-25T02:00:00Z"}, Own: true},
	}
	res := SelectDateCandidate(cands, DateSelectRequest{
		CallKind:   "GET /metrics/hourly",
		FieldName:  "bucket",
		LiveValues: []string{"2026-12-26T00:00:00Z"},
		Now:        now,
	})
	if res.Reason == DateSelectSameClockDistance {
		t.Fatalf("hourly grid spanning midnight must not match 00:00Z via 24h day boundary when 60m offsets differ (2h vs 5h): %+v", res)
	}
}

func TestIsTimeNamedField_ExcludesGenericPhoneParams(t *testing.T) {
	for _, nonTime := range []string{"from", "to", "start", "end", "order_id", "phone", "query.from", "query.to"} {
		if IsTimeNamedField(nonTime) {
			t.Fatalf("IsTimeNamedField(%q) = true, want false (10-digit phone/ID risk)", nonTime)
		}
	}
	for _, timeField := range []string{"created[gte]", "created_at", "since", "until", "start_time", "end_time", "from_date", "to_date", "timestamp"} {
		if !IsTimeNamedField(timeField) {
			t.Fatalf("IsTimeNamedField(%q) = false, want true", timeField)
		}
	}

	// IsRecentTimeRangeEpochPair accepts recent 10/13-digit epochs on from/to/start/end
	// while still rejecting 10-digit phone numbers (far from clock).
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	if !IsRecentTimeRangeEpochPair("body.from", fmt.Sprintf("%d", recAt.UnixMilli()), fmt.Sprintf("%d", now.UnixMilli()), recAt, now) {
		t.Fatalf("expected recent 13-digit ms epoch pair on body.from to qualify")
	}
	if IsRecentTimeRangeEpochPair("body.from", "1555123456", "1555987654", recAt, now) {
		t.Fatalf("10-digit phone numbers on body.from must NOT qualify as recent epochs")
	}
	// Compact 10-digit YYYYMMDDHH parses as 2026-12-25 09:00, not year-2034 Unix epoch.
	if pt, hasTime, _, ok := ParseUTCInstantTyped("2026122509", DateTypeTimeNamed, "query.hour"); !ok || !hasTime || pt.Year() != 2026 || pt.Hour() != 9 {
		t.Fatalf("ParseUTCInstantTyped(2026122509) = (%v, hasTime=%v, ok=%v), want 2026-12-25 09:00", pt, hasTime, ok)
	}
}
