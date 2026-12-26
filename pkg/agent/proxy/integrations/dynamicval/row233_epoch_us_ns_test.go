package dynamicval

import (
	"fmt"
	"strconv"
	"testing"
	"time"
)

// TestRow233_OutsideClockAndTimestampMicroNanoEpochs verifies ROW 233:
// 16-digit (microsecond) and 19-digit (nanosecond) bare Unix epochs are
// recognized with the same equal-shift rules as 13-digit milliseconds, ONLY
// when recorded lies within 5 minutes of recordedAt and live lies within
// 5 minutes of now, keeping Snowflake IDs (including sequential IDs one apart)
// refused as IDs.
func TestRow233_OutsideClockAndTimestampMicroNanoEpochs(t *testing.T) {
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	t.Run("ns_19digit_equal_shift_parsed_and_allowed", func(t *testing.T) {
		rec := strconv.FormatInt(recAt.Add(30*time.Second).UnixNano(), 10)
		live := strconv.FormatInt(now.Add(30*time.Second).UnixNano(), 10)

		if _, _, ok := parseOutsideClockEpochPair(rec, live, recAt, now); !ok {
			t.Fatalf("parseOutsideClockEpochPair(%s, %s) = false, want true for 19-digit ns near own clock", rec, live)
		}
		if OutsideToInsideClockMismatch(rec, recAt, live, now) {
			t.Fatalf("OutsideToInsideClockMismatch(%s, %s) = true, want false for matching 19-digit ns shift", rec, live)
		}
		recJSON := fmt.Sprintf(`{"holder":"worker-1","leaseUntil":%s}`, rec)
		liveJSON := fmt.Sprintf(`{"holder":"worker-1","leaseUntil":%s}`, live)
		if OutsideToInsideClockMismatch(recJSON, recAt, liveJSON, now) {
			t.Fatalf("OutsideToInsideClockMismatch(JSON ns) = true, want false")
		}
		opts := Options{RecordedAt: recAt, Now: now, FieldName: "leaseUntil"}
		if !MatchTimestamp(rec, live, opts) {
			t.Fatalf("MatchTimestamp(%s, %s) = false, want true", rec, live)
		}
		if v, k, _ := MatchValueVerdict(rec, live, opts); v != VerdictAppMinted || k != KindTimestamp {
			t.Fatalf("MatchValueVerdict(%s, %s) = (%v, %v), want (AppMinted, timestamp)", rec, live, v, k)
		}
	})

	t.Run("us_16digit_equal_shift_parsed_and_allowed", func(t *testing.T) {
		rec := strconv.FormatInt(recAt.Add(30*time.Second).UnixMicro(), 10)
		live := strconv.FormatInt(now.Add(30*time.Second).UnixMicro(), 10)

		if _, _, ok := parseOutsideClockEpochPair(rec, live, recAt, now); !ok {
			t.Fatalf("parseOutsideClockEpochPair(%s, %s) = false, want true for 16-digit us near own clock", rec, live)
		}
		if OutsideToInsideClockMismatch(rec, recAt, live, now) {
			t.Fatalf("OutsideToInsideClockMismatch(%s, %s) = true, want false for matching 16-digit us shift", rec, live)
		}
		opts := Options{RecordedAt: recAt, Now: now, FieldName: "updatedAt"}
		if !MatchTimestamp(rec, live, opts) {
			t.Fatalf("MatchTimestamp(%s, %s) = false, want true", rec, live)
		}
		if v, k, _ := MatchValueVerdict(rec, live, opts); v != VerdictAppMinted || k != KindTimestamp {
			t.Fatalf("MatchValueVerdict(%s, %s) = (%v, %v), want (AppMinted, timestamp)", rec, live, v, k)
		}
	})

	t.Run("ns_and_us_wrong_shift_within_5m_vetoed_by_outside_door", func(t *testing.T) {
		// Recorded is -3m from recAt, live is +4m from now: both are within 5m
		// of their own clock, but their clock shift differs by 7m (> 5m tol).
		recNS := strconv.FormatInt(recAt.Add(-3*time.Minute).UnixNano(), 10)
		liveNS := strconv.FormatInt(now.Add(4*time.Minute).UnixNano(), 10)
		if !OutsideToInsideClockMismatch(recNS, recAt, liveNS, now) {
			t.Fatalf("OutsideToInsideClockMismatch(wrong-shift ns) = false, want true")
		}
		recUS := strconv.FormatInt(recAt.Add(-3*time.Minute).UnixMicro(), 10)
		liveUS := strconv.FormatInt(now.Add(4*time.Minute).UnixMicro(), 10)
		if !OutsideToInsideClockMismatch(recUS, recAt, liveUS, now) {
			t.Fatalf("OutsideToInsideClockMismatch(wrong-shift us) = false, want true")
		}
	})

	t.Run("ns_and_us_inbound_live_date_detected", func(t *testing.T) {
		opts := Options{
			Now: now,
			HasInboundDay: func(y, m, d int) bool {
				return y == 2026 && m == 12 && d == 27
			},
		}
		if !HasInboundLiveDate(strconv.FormatInt(now.UnixNano(), 10), opts) {
			t.Fatal("HasInboundLiveDate(19-digit ns near now) = false, want true")
		}
		if !HasInboundLiveDate(strconv.FormatInt(now.UnixMicro(), 10), opts) {
			t.Fatal("HasInboundLiveDate(16-digit us near now) = false, want true")
		}
		// Far-from-now 19-digit value on same calendar day (2 hours away) must NOT count as a time.
		if HasInboundLiveDate(strconv.FormatInt(now.Add(-2*time.Hour).UnixNano(), 10), opts) {
			t.Fatal("HasInboundLiveDate(19-digit value 2h away from now) = true, want false")
		}
	})

	t.Run("snowflake_ids_one_apart_stay_refused_as_ids", func(t *testing.T) {
		cases := []struct {
			name  string
			rec   string
			live  string
			recAt time.Time
			now   time.Time
			field string
		}{
			{
				name:  "twitter_19digit_snowflake_one_apart",
				rec:   "2137010955592400896",
				live:  "2137010955592400897",
				recAt: recAt,
				now:   now,
				field: "id",
			},
			{
				name:  "epoch_range_19digit_snowflake_2h_off_one_apart_next_day",
				rec:   strconv.FormatInt(recAt.Add(-2*time.Hour).UnixNano()+1, 10),
				live:  strconv.FormatInt(now.Add(-2*time.Hour).UnixNano()+2, 10),
				recAt: recAt,
				now:   now,
				field: "created_at",
			},
			{
				name:  "epoch_range_16digit_id_2h_off_next_day",
				rec:   strconv.FormatInt(recAt.Add(-2*time.Hour).UnixMicro()+1, 10),
				live:  strconv.FormatInt(now.Add(-2*time.Hour).UnixMicro()+2, 10),
				recAt: recAt,
				now:   now,
				field: "created_at",
			},
			{
				name:  "near_clock_19digit_snowflake_one_apart_short_replay",
				rec:   strconv.FormatInt(recAt.UnixNano()+1, 10),
				live:  strconv.FormatInt(recAt.UnixNano()+2, 10),
				recAt: recAt,
				now:   recAt.Add(2 * time.Second),
				field: "order_id",
			},
			{
				name:  "near_clock_16digit_id_one_apart_short_replay",
				rec:   strconv.FormatInt(recAt.UnixMicro()+1, 10),
				live:  strconv.FormatInt(recAt.UnixMicro()+2, 10),
				recAt: recAt,
				now:   recAt.Add(2 * time.Second),
				field: "order_id",
			},
			{
				name:  "near_clock_19digit_snowflake_one_apart_next_day",
				rec:   strconv.FormatInt(recAt.UnixNano()+1, 10),
				live:  strconv.FormatInt(recAt.UnixNano()+2, 10),
				recAt: recAt,
				now:   now,
				field: "id",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if _, _, ok := parseOutsideClockEpochPair(tc.rec, tc.live, tc.recAt, tc.now); ok {
					t.Fatalf("parseOutsideClockEpochPair(%s, %s) = true, want false (must stay an ID)", tc.rec, tc.live)
				}
				opts := Options{RecordedAt: tc.recAt, Now: tc.now, FieldName: tc.field}
				if MatchTimestamp(tc.rec, tc.live, opts) {
					t.Fatalf("MatchTimestamp(%s, %s) = true, want false (Snowflake ID one apart must stay refused)", tc.rec, tc.live)
				}
				if v, k, _ := MatchValueVerdict(tc.rec, tc.live, opts); v == VerdictAppMinted {
					t.Fatalf("MatchValueVerdict(%s, %s) = (%v, %v), want refusal (must not pass as AppMinted)", tc.rec, tc.live, v, k)
				}
			})
		}
	})
}
