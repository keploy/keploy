package dynamicval

import (
	"testing"
	"time"
)

func TestMatchValue_JSONRPCRootID_ClockDays_RemainingLifetime(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	nextDay := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	threeDaysLater := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	sameDay := time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)

	t.Run("JSONRPCRootID accepts numeric id and refuses non-JSON-RPC or known swap", func(t *testing.T) {
		v, _, _ := MatchFieldValueVerdict("body.id", "482913377", "719402856", Options{
			RecordedAt:    recAt,
			Now:           nextDay,
			JSONRPCRootID: true,
		})
		if v != VerdictUnclear {
			t.Fatalf("JSON-RPC root numeric id = %v, want VerdictUnclear", v)
		}

		// Non-JSON-RPC plain id stays VerdictDifferent.
		v, _, _ = MatchFieldValueVerdict("body.id", "482913377", "719402856", Options{
			RecordedAt:    recAt,
			Now:           nextDay,
			JSONRPCRootID: false,
		})
		if v != VerdictDifferent {
			t.Fatalf("non-JSON-RPC numeric id = %v, want VerdictDifferent", v)
		}

		// MockReplay stays VerdictDifferent even with JSONRPCRootID=true.
		v, _, _ = MatchFieldValueVerdict("body.id", "482913377", "719402856", Options{
			RecordedAt:    recAt,
			Now:           nextDay,
			JSONRPCRootID: true,
			MockReplay:    true,
		})
		if v != VerdictDifferent {
			t.Fatalf("MockReplay JSON-RPC id = %v, want VerdictDifferent", v)
		}

		// Known-value swap stays VerdictDifferent.
		v, _, _ = MatchFieldValueVerdict("body.id", "482913377", "719402856", Options{
			RecordedAt:    recAt,
			Now:           nextDay,
			JSONRPCRootID: true,
			IsKnownValue:  func(s string) bool { return s == "719402856" },
		})
		if v != VerdictDifferent {
			t.Fatalf("known-value JSON-RPC id = %v, want VerdictDifferent", v)
		}
	})

	t.Run("clock-relative day counters require exact calendar delta and right sign", func(t *testing.T) {
		good := []struct {
			field, rec, live string
			now              time.Time
		}{
			{"body.vars.days_overdue", "12", "13", nextDay},
			{"body.days_since_signup", "10", "13", threeDaysLater},
			{"body.days_left", "30", "29", nextDay},
			{"body.days_until_expiry", "10", "7", threeDaysLater},
			{"body.remaining_days", "5", "4", nextDay},
			{"body.vars.days_until_due", "-3", "-4", nextDay},
			{"body.vars.days_overdue", "-3", "-2", nextDay},
		}
		for _, tc := range good {
			v, _, reason := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, Options{
				RecordedAt: recAt,
				Now:        tc.now,
			})
			if v != VerdictUnclear {
				t.Errorf("%s (%s->%s) = (%v, %q), want VerdictUnclear", tc.field, tc.rec, tc.live, v, reason)
			}
		}

		bad := []struct {
			name, field, rec, live string
			now                    time.Time
		}{
			{"same_day_change", "body.days_overdue", "12", "13", sameDay},
			{"wrong_delta", "body.days_overdue", "12", "14", nextDay},
			{"wrong_sign_overdue", "body.days_overdue", "12", "11", nextDay},
			{"wrong_sign_left", "body.days_left", "10", "11", nextDay},
			{"negative_wrong_sign_left", "body.days_left", "-5", "-4", nextDay},
			{"config_disqualifier", "body.max_days_overdue", "12", "13", nextDay},
			{"unrelated_count", "body.items_count", "12", "13", nextDay},
		}
		for _, tc := range bad {
			v, _, reason := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, Options{
				RecordedAt: recAt,
				Now:        tc.now,
			})
			if v != VerdictDifferent {
				t.Errorf("%s: %s (%s->%s) = (%v, %q), want VerdictDifferent", tc.name, tc.field, tc.rec, tc.live, v, reason)
			}
		}

		// MockReplay and IsKnownValue guards stay enforced on clock-relative day counts.
		if v, _, _ := MatchFieldValueVerdict("body.vars.days_overdue", "12", "13", Options{
			RecordedAt: recAt,
			Now:        nextDay,
			MockReplay: true,
		}); v != VerdictDifferent {
			t.Errorf("MockReplay days_overdue = %v, want VerdictDifferent", v)
		}
		if v, _, _ := MatchFieldValueVerdict("body.vars.days_overdue", "12", "13", Options{
			RecordedAt:   recAt,
			Now:          nextDay,
			IsKnownValue: func(s string) bool { return s == "13" },
		}); v != VerdictDifferent {
			t.Errorf("IsKnownValue days_overdue = %v, want VerdictDifferent", v)
		}
	})

	t.Run("numeric remaining countdown accepts non-round drift within 60s and refuses jumps/config", func(t *testing.T) {
		// Decided by baseline (PN267) live run: inside a test, PN267 answers
		// both expires_in 3600->3589 and 59->58; keep the single unified
		// countdown-seconds rule (<=60s, <=20%, non-round 15s multiples).
		good := []struct{ field, rec, live string }{
			{"body.expires_in", "3599", "3598"},
			{"body.expires_in", "3600", "3589"},
			{"body.expires_in", "59", "58"},
			{"body.ttl", "3600", "3592"},
			{"body.session_ttl_seconds", "600", "599"},
			{"body.ttl_seconds", "60", "65"},
		}
		for _, tc := range good {
			v, _, reason := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, Options{
				RecordedAt: recAt,
				Now:        recAt.Add(time.Second),
			})
			if v != VerdictUnclear {
				t.Errorf("%s (%s->%s) = (%v, %q), want VerdictUnclear", tc.field, tc.rec, tc.live, v, reason)
			}
		}

		bad := []struct{ name, field, rec, live string }{
			{"large_jump", "body.expires_in", "3600", "7200"},
			{"over_60s", "body.expires_in", "3600", "3500"},
			{"round_15s_config", "body.expires_in", "60", "120"},
			{"zero_end", "body.expires_in", "1", "0"},
			{"config_max", "body.max_ttl_seconds", "3599", "3598"},
			{"config_default", "body.default_ttl_seconds", "3599", "3598"},
			{"unrelated_field", "body.price", "3599", "3598"},
		}
		for _, tc := range bad {
			v, _, reason := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, Options{
				RecordedAt: recAt,
				Now:        recAt.Add(time.Second),
			})
			if v != VerdictDifferent {
				t.Errorf("%s: %s (%s->%s) = (%v, %q), want VerdictDifferent", tc.name, tc.field, tc.rec, tc.live, v, reason)
			}
		}

		// MockReplay and IsKnownValue guards stay enforced on remaining lifetime seconds.
		if v, _, _ := MatchFieldValueVerdict("body.expires_in", "3599", "3598", Options{
			RecordedAt: recAt,
			Now:        recAt.Add(time.Second),
			MockReplay: true,
		}); v != VerdictDifferent {
			t.Errorf("MockReplay expires_in = %v, want VerdictDifferent", v)
		}
		if v, _, _ := MatchFieldValueVerdict("body.expires_in", "3599", "3598", Options{
			RecordedAt:   recAt,
			Now:          recAt.Add(time.Second),
			IsKnownValue: func(s string) bool { return s == "3598" },
		}); v != VerdictDifferent {
			t.Errorf("IsKnownValue expires_in = %v, want VerdictDifferent", v)
		}
	})
}
