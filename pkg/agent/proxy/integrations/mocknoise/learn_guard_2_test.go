package mocknoise

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestLearnGuard_1653_3_2 pins both mirror blockers on 4d8083755a03:
//   - B1 (Rule b): two distinct array-bearing JSON structural templates colliding
//     on the same wildPath (e.g. literal "k[]" array vs 2D array "k" -> "k[][]",
//     "a":[{"b":[...]}] vs "a[]":{"b":[...]} -> "a[].b[]", and array elements
//     mixing literal dotted key "a.b" with nested {"a":{"b":...}}) must fail
//     closed deterministically rather than learning an ambiguous wildcard path
//     or swapping leaves across branches in randomized Go map order.
//   - B2 (Rule b/d): lookupLeafEntries must not fall back to normPath when
//     rawPath itself is ambiguous.
func TestLearnGuard_1653_3_2(t *testing.T) {
	eng := New(testJSONAdapter{}, true, false)
	ts := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	t.Run("B1a_WildWild_LiteralBracketArrayVs2DArray_Swap", func(t *testing.T) {
		rec := `{"k[]":["run-1"],"k":[["run-2"]],"region":"eu"}`
		live := `{"k[]":["run-2"],"k":[["run-1"]],"region":"us"}`
		for iter := 0; iter < 30; iter++ {
			m := newTestMock("b1a-swap", rec, ts)
			req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
			req.Origin.IsKnownRecordedValue = func(string) bool { return false }
			req.Step2RefusesIDField = func(_ *models.Mock, _, _, _ string) bool { return false }
			dec := EvaluateLearnGuard(req)
			if dec.Allowed {
				t.Fatalf("iter %d: colliding wildPath k[][] (k[] array vs 2D k) must fail closed on swap, got allowed=true drift=%v", iter, dec.Drift)
			}
		}
	})

	t.Run("B1b_WildWild_LiteralBracketArrayVs2DArray_PlainWord", func(t *testing.T) {
		rec := `{"k[]":["alpha"],"k":[["secret"]],"region":"eu"}`
		live := `{"k[]":["beta"],"k":[["secret"]],"region":"us"}`
		for iter := 0; iter < 20; iter++ {
			m := newTestMock("b1b-plain", rec, ts)
			req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
			dec := EvaluateLearnGuard(req)
			if dec.Allowed {
				t.Fatalf("iter %d: colliding wildPath k[][] must fail closed instead of learning body.k[][], got allowed=true drift=%v", iter, dec.Drift)
			}
		}
	})

	t.Run("B1c_WildWild_LiteralBracketArrayVs2DArray_KnownOriginDeterministic", func(t *testing.T) {
		rec := `{"k[]":["alpha"],"k":[["silver"]],"region":"eu"}`
		live := `{"k[]":["beta"],"k":[["silver"]],"region":"us"}`
		for iter := 0; iter < 20; iter++ {
			m := newTestMock("b1c-origin", rec, ts)
			req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
			req.Origin.IsKnownValueAt = func(v string, _ time.Time) bool { return v == "silver" }
			dec := EvaluateLearnGuard(req)
			if dec.Allowed {
				t.Fatalf("iter %d: colliding wildPath k[][] must deterministically fail closed (never flip Allowed=true by map order), got allowed=true drift=%v", iter, dec.Drift)
			}
		}
	})

	t.Run("B1d_WildWild_NestedArrayVsLiteralBracketObjArray", func(t *testing.T) {
		rec := `{"a":[{"b":["secret"]}],"a[]":{"b":["eu"]}}`
		live := `{"a":[{"b":["secret"]}],"a[]":{"b":["us"]}}`
		for iter := 0; iter < 20; iter++ {
			m := newTestMock("b1d-nested", rec, ts)
			req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
			dec := EvaluateLearnGuard(req)
			if dec.Allowed {
				t.Fatalf("iter %d: colliding wildPath a[].b[] (a[0].b[0] vs a[].b[0]) must fail closed, got allowed=true drift=%v", iter, dec.Drift)
			}
		}
	})

	t.Run("B1e_WildWild_ArrayElemsDottedKeyVsNestedObj", func(t *testing.T) {
		rec := `{"items":[{"a.b":"alpha"},{"a":{"b":"beta"}}]}`
		live := `{"items":[{"a.b":"gamma"},{"a":{"b":"beta"}}]}`
		for iter := 0; iter < 10; iter++ {
			m := newTestMock("b1e-arr-dot", rec, ts)
			req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
			dec := EvaluateLearnGuard(req)
			if dec.Allowed {
				t.Fatalf("iter %d: array elements mixing literal a.b and nested a:{b} under items[].a.b must fail closed, got allowed=true drift=%v", iter, dec.Drift)
			}
		}
	})

	t.Run("B2_AmbiguousRawPath_NormalizePathMustNotBypass", func(t *testing.T) {
		rec := `{"k[]":"same","k":["run-1"],"k_alias":"ok","region":"eu"}`
		live := `{"k[]":"same","k":["silver"],"k_alias":"ok","region":"us"}`
		m := newTestMock("b2-norm-bypass", rec, ts)
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		req.Origin.IsKnownValueAt = func(v string, _ time.Time) bool { return v == "silver" }
		req.NormalizePath = func(p string) (string, bool) {
			if p == "body.k[]" {
				return "body.k_alias", true
			}
			return p, true
		}
		dec := EvaluateLearnGuard(req)
		if dec.Allowed {
			t.Fatalf("ambiguous rawPath body.k[] must fail closed and never fall back to normPath body.k_alias; got allowed=true reason=%s drift=%v", dec.Reason, dec.Drift)
		}
	})

	t.Run("StillLearned_Clean2DArray", func(t *testing.T) {
		rec := `{"grid":[["alpha"],["beta"]],"region":"eu"}`
		live := `{"grid":[["gamma"],["beta"]],"region":"us"}`
		m := newTestMock("ctrl-2d", rec, ts)
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		dec := EvaluateLearnGuard(req)
		if !dec.Allowed {
			t.Fatalf("clean non-colliding 2D array must stay learnable, got reason=%s", dec.Reason)
		}
		if _, ok := dec.Drift["body.grid[][]"]; !ok {
			t.Fatalf("expected body.grid[][] in Drift, got %v", dec.Drift)
		}
	})

	t.Run("StillLearned_UnambiguousNormalizedPath", func(t *testing.T) {
		rec := `{"env":"eu"}`
		live := `{"env":"us"}`
		m := newTestMock("ctrl-norm", rec, ts)
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		req.NormalizePath = func(p string) (string, bool) {
			if p == "body.env" {
				return "body.env_norm", true
			}
			return p, true
		}
		dec := EvaluateLearnGuard(req)
		if !dec.Allowed {
			t.Fatalf("unambiguous normalized path must stay learnable, got reason=%s", dec.Reason)
		}
		if _, ok := dec.Drift["body.env_norm"]; !ok {
			t.Fatalf("expected body.env_norm in Drift, got %v", dec.Drift)
		}
	})
}
