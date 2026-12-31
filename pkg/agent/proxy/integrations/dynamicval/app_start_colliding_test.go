package dynamicval_test

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
)

func TestMatchFieldValueVerdict_AppStartCollidingCounter(t *testing.T) {
	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	recSet := map[string]bool{
		"req-603000001":                        true,
		"req-603000002":                        true,
		"prefix-req-603000002":                 true,
		"679ca37c-dcf8-4c78-a3e0-fb675dad0b83": true,
		"59e711d1-52de-4bec-a304-a8c2ecaf9f0f": true,
		"cust-1002":                            true,
		"usr-2002":                             true,
		"closed":                               true,
		"/v1/users":                            true,
	}
	baseOpts := dynamicval.Options{
		RecordedAt:           base,
		Now:                  base,
		BeforeFirstTest:      true,
		IsWHOField:           mocknoise.IsWHOField,
		IsWHOValuePrefix:     mocknoise.IsWHOValuePrefix,
		IsKnownRecordedValue: func(v string) bool { return recSet[v] },
	}

	t.Run("colliding_counter_and_uuid_allowed_before_first_test", func(t *testing.T) {
		for _, tc := range []struct {
			field, rec, live string
		}{
			{"call_no", "req-603000001", "req-603000002"},
			{"request_id", "req-603000001", "req-603000002"},
			{"request_id", "679ca37c-dcf8-4c78-a3e0-fb675dad0b83", "59e711d1-52de-4bec-a304-a8c2ecaf9f0f"},
			{"call_no", "prefix-req-603000001", "prefix-req-603000002"},
		} {
			v, _, reason := dynamicval.MatchFieldValueVerdict(tc.field, tc.rec, tc.live, baseOpts)
			if v != dynamicval.VerdictUnclear || reason != dynamicval.ReasonAppStartCollidingValue {
				t.Fatalf("field=%q (%q->%q): got (%v, %q), want (VerdictUnclear, %q)",
					tc.field, tc.rec, tc.live, v, reason, dynamicval.ReasonAppStartCollidingValue)
			}
		}
	})

	t.Run("who_key_table_path_word_and_entity_fields_refused_before_first_test", func(t *testing.T) {
		for _, tc := range []struct {
			field, rec, live string
		}{
			{"customer", "679ca37c-dcf8-4c78-a3e0-fb675dad0b83", "59e711d1-52de-4bec-a304-a8c2ecaf9f0f"},
			{"customer_id", "679ca37c-dcf8-4c78-a3e0-fb675dad0b83", "59e711d1-52de-4bec-a304-a8c2ecaf9f0f"},
			{"user_id", "req-603000001", "req-603000002"},
			{"account_id", "req-603000001", "req-603000002"},
			{"tenant", "req-603000001", "req-603000002"},
			{"email", "req-603000001", "req-603000002"},
			{"token", "req-603000001", "req-603000002"},
			{"id", "req-603000001", "req-603000002"},
			{"", "req-603000001", "req-603000002"},
			{"key", "req-603000001", "req-603000002"},
			{"table", "req-603000001", "req-603000002"},
			{"path", "/v1/orders", "/v1/users"},
			{"order_id", "req-603000001", "req-603000002"},
			{"call_no", "cust-1001", "cust-1002"},
			{"call_no", "usr-2001", "usr-2002"},
			{"call_no", "open", "closed"},
			{"status", "open", "closed"},
		} {
			v, _, reason := dynamicval.MatchFieldValueVerdict(tc.field, tc.rec, tc.live, baseOpts)
			if v != dynamicval.VerdictDifferent {
				t.Fatalf("field=%q (%q->%q): got (%v, %q), want VerdictDifferent", tc.field, tc.rec, tc.live, v, reason)
			}
		}
	})

	t.Run("after_first_test_and_guard_fail_closed", func(t *testing.T) {
		afterFirst := baseOpts
		afterFirst.BeforeFirstTest = false
		if v, _, _ := dynamicval.MatchFieldValueVerdict("call_no", "req-603000001", "req-603000002", afterFirst); v != dynamicval.VerdictDifferent {
			t.Fatalf("after first test: got %v, want VerdictDifferent", v)
		}

		fromAnswer := baseOpts
		fromAnswer.IsKnownValue = func(v string) bool { return v == "req-603000002" }
		if v, _, _ := dynamicval.MatchFieldValueVerdict("call_no", "req-603000001", "req-603000002", fromAnswer); v != dynamicval.VerdictDifferent {
			t.Fatalf("known from earlier answer: got %v, want VerdictDifferent", v)
		}

		nilWHO := baseOpts
		nilWHO.IsWHOField = nil
		if v, _, _ := dynamicval.MatchFieldValueVerdict("call_no", "req-603000001", "req-603000002", nilWHO); v != dynamicval.VerdictDifferent {
			t.Fatalf("nil IsWHOField must fail closed, got %v", v)
		}

		mockRep := baseOpts
		mockRep.MockReplay = true
		if v, _, _ := dynamicval.MatchFieldValueVerdict("call_no", "req-603000001", "req-603000002", mockRep); v != dynamicval.VerdictDifferent {
			t.Fatalf("MockReplay must stay VerdictDifferent, got %v", v)
		}

		// JSON container strings must never bypass per-leaf WHO inspection.
		jsonRec := `{"customer":"679ca37c-dcf8-4c78-a3e0-fb675dad0b83","call_no":"req-603000001"}`
		jsonLive := `{"customer":"59e711d1-52de-4bec-a304-a8c2ecaf9f0f","call_no":"req-603000001"}`
		jsonOpts := baseOpts
		jsonOpts.IsKnownRecordedValue = func(v string) bool { return recSet[v] || v == jsonLive }
		if v, _, _ := dynamicval.MatchFieldValueVerdict("payload", jsonRec, jsonLive, jsonOpts); v != dynamicval.VerdictDifferent {
			t.Fatalf("JSON container differing in WHO customer must stay VerdictDifferent, got %v", v)
		}
	})
}
