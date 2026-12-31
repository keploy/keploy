package mocknoise

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestLearnGuard_1653_3 guards all 4 edge cases:
//   - B1: unreportedJSONLeafDiffs skips top-level "body" key (and literal "[]" keys)
//     and canonicalNoiseFieldKey double-strips "body." colliding body.region vs body.body.region.
//   - B2: walkJSONLeaves recurses twice per array level (O(2^depth) blowup on nested arrays).
//   - B3: filterUnmaskedPairs retains unchanged array elements when !rpm.hasAnyMaskMeta,
//     triggering false DenySwappedPosition / DenyKnownStep1Origin refusals.
//   - B4: filterUnmaskedPairs queries rpm.IsPlaceMasked only with wildcard path ("body.items[].v"),
//     missing concrete-index keployPIIFields ("request.body.items[0].v") and learning masked places.
func TestLearnGuard_1653_3(t *testing.T) {
	eng := New(testJSONAdapter{}, true, false)
	ts := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	t.Run("B1a_TopLevelBodyKey_ScalarTypeChangeRefused", func(t *testing.T) {
		rec := `{"body":{"code":"5"},"region":"eu"}`
		live := `{"body":{"code":5},"region":"us"}`
		m := newTestMock("b1a", rec, ts)
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		dec := EvaluateLearnGuard(req)
		if dec.Allowed || dec.Reason != DenyIdentityOrStructure {
			t.Fatalf("B1a: top-level \"body\" scalar type flip \"5\"->5 must return DenyIdentityOrStructure, got allowed=%v reason=%s drift=%v", dec.Allowed, dec.Reason, dec.Drift)
		}
	})

	t.Run("B1b_TopLevelBodyKey_ArrayFirstElemDiffWithEqualTailRefused", func(t *testing.T) {
		// Element 0 differs with known-origin value while tail element 1 is equal;
		// unreportedJSONLeafDiffs skips "body.items[0].v" because of HasPrefix("body.").
		rec := `{"body":{"items":[{"v":"gold"},{"v":"tail"}]},"region":"eu"}`
		live := `{"body":{"items":[{"v":"silver"},{"v":"tail"}]},"region":"us"}`
		m := newTestMock("b1b", rec, ts)
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		req.Origin.IsKnownValueAt = func(v string, _ time.Time) bool { return v == "silver" }
		dec := EvaluateLearnGuard(req)
		if dec.Allowed || dec.Reason != DenyKnownStep1Origin {
			t.Fatalf("B1b: top-level \"body\" array sibling with known origin must return DenyKnownStep1Origin, got allowed=%v reason=%s drift=%v", dec.Allowed, dec.Reason, dec.Drift)
		}
	})

	t.Run("B1c_TopLevelBodyKey_RemovedFieldRefused", func(t *testing.T) {
		rec := `{"body":{"extra":"x"},"region":"eu"}`
		live := `{"body":{},"region":"us"}`
		m := newTestMock("b1c", rec, ts)
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		dec := EvaluateLearnGuard(req)
		if dec.Allowed || dec.Reason != DenyIdentityOrStructure {
			t.Fatalf("B1c: removed field under top-level \"body\" must return DenyIdentityOrStructure, got allowed=%v reason=%s drift=%v", dec.Allowed, dec.Reason, dec.Drift)
		}
	})

	t.Run("B1d_DoubleBodyPrefix_NoStampCollision", func(t *testing.T) {
		// Stamping "body.body.region" (JSON {"body":{"region":...}}) must NOT match "body.region" (top-level {"region":...}).
		m := newTestMock("b1d-stamp", `{"body":{"region":"eu"},"region":"us"}`, ts)
		stamped := CloneWithLearnedNoise(m, map[string][]string{"body.body.region": {}})
		if HasStampedAutoLearnedNoise(stamped, "body.region") {
			t.Fatalf("B1d: stamp for body.body.region must NOT collide with body.region")
		}
		if !HasStampedAutoLearnedNoise(stamped, "body.body.region") {
			t.Fatalf("B1d: stamp for body.body.region must still match itself")
		}
	})

	t.Run("B1e_DoubleBodyPrefix_NoSwapCollision", func(t *testing.T) {
		// Swap between top-level "tag" and nested {"body":{"tag":...}} must be caught as DenySwappedPosition.
		rec := `{"body":{"tag":"run-1"},"tag":"run-2"}`
		live := `{"body":{"tag":"run-1"},"tag":"run-1"}`
		mSwap := newTestMock("b1e-swap", rec, ts)
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: mSwap, RecordedBody: []byte(rec)})
		req.Step2RefusesIDField = func(*models.Mock, string, string, string) bool { return false }
		dec := EvaluateLearnGuard(req)
		if dec.Allowed || dec.Reason != DenySwappedPosition {
			t.Fatalf("B1e: swap from body.body.tag into body.tag must return DenySwappedPosition, got allowed=%v reason=%s drift=%v", dec.Allowed, dec.Reason, dec.Drift)
		}
	})

	t.Run("B1f_LiteralBracketKey_TypeChangeRefused", func(t *testing.T) {
		rec := `{"k[]":"5","region":"eu"}`
		live := `{"k[]":5,"region":"us"}`
		m := newTestMock("b1f", rec, ts)
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		dec := EvaluateLearnGuard(req)
		if dec.Allowed || dec.Reason != DenyIdentityOrStructure {
			t.Fatalf("B1f: literal \"k[]\" key scalar type flip must return DenyIdentityOrStructure, got allowed=%v reason=%s drift=%v", dec.Allowed, dec.Reason, dec.Drift)
		}
	})

	t.Run("B2_NestedJSONArrays_NoExponentialWalkBlowup", func(t *testing.T) {
		nested := func(depth int, leaf string) string {
			return `{"a":` + strings.Repeat("[", depth) + leaf + strings.Repeat("]", depth) + `,"region":"eu"}`
		}
		// Depth 16: O(2^depth) produces >1M mallocs; O(depth) produces <500 mallocs.
		rec16 := nested(16, `"x"`)
		live16 := strings.Replace(nested(16, `"x"`), `"eu"`, `"us"`, 1)
		m16 := newTestMock("b2-16", rec16, ts)
		req16 := baseGuardReq(eng, ScopeOpenTest, live16, LearnCandidate{Mock: m16, RecordedBody: []byte(rec16)})

		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		dec16 := EvaluateLearnGuard(req16)
		runtime.ReadMemStats(&after)
		mallocs := after.Mallocs - before.Mallocs
		t.Logf("B2 depth=16 mallocs=%d allowed=%v reason=%s", mallocs, dec16.Allowed, dec16.Reason)
		if mallocs > 10000 {
			t.Fatalf("B2: depth-16 nested array triggered %d heap allocs (exponential 2^depth walk blowup; want <= 10000)", mallocs)
		}
		if !dec16.Allowed {
			t.Fatalf("B2: depth-16 unchanged nested array with drifted region should allow, got reason=%s", dec16.Reason)
		}

		// Only run depth-30 once depth-16 is linear so RED run never hangs/OOMs.
		rec30 := nested(30, `1`)
		live30 := strings.Replace(nested(30, `1`), `"eu"`, `"us"`, 1)
		m30 := newTestMock("b2-30", rec30, ts)
		req30 := baseGuardReq(eng, ScopeOpenTest, live30, LearnCandidate{Mock: m30, RecordedBody: []byte(rec30)})
		runtime.ReadMemStats(&before)
		dec30 := EvaluateLearnGuard(req30)
		runtime.ReadMemStats(&after)
		if after.Mallocs-before.Mallocs > 20000 {
			t.Fatalf("B2: depth-30 nested array triggered %d heap allocs (want <= 20000)", after.Mallocs-before.Mallocs)
		}
		if !dec30.Allowed {
			t.Fatalf("B2: depth-30 unchanged nested array with drifted region should allow, got reason=%s", dec30.Reason)
		}
	})

	t.Run("B3a_UnmaskedArray_EqualSiblingIDDoesNotTriggerFalseSwap", func(t *testing.T) {
		rec := `{"items":[{"tag":"run-1"},{"tag":"run-2"}]}`
		live := `{"items":[{"tag":"run-99"},{"tag":"run-2"}]}`
		m := newTestMock("b3a", rec, ts)
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		req.Step2RefusesIDField = func(*models.Mock, string, string, string) bool { return false }
		dec := EvaluateLearnGuard(req)
		if !dec.Allowed {
			t.Fatalf("B3a: unchanged sibling ID \"run-2\" in plain unmasked array must not trigger false %s", dec.Reason)
		}
	})

	t.Run("B3b_UnmaskedArray_EqualSiblingWordDoesNotTriggerFalseKnownOrigin", func(t *testing.T) {
		rec := `{"items":[{"label":"alpha"},{"label":"same"}]}`
		live := `{"items":[{"label":"beta"},{"label":"same"}]}`
		m := newTestMock("b3b", rec, ts)
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		req.Origin.IsKnownValueAt = func(v string, _ time.Time) bool { return v == "same" }
		dec := EvaluateLearnGuard(req)
		if !dec.Allowed {
			t.Fatalf("B3b: unchanged sibling word \"same\" in plain unmasked array must not trigger false %s", dec.Reason)
		}
	})

	t.Run("B4_ConcreteIndexedKeployPIIFields_NotLearnedIntoReqBodyNoise", func(t *testing.T) {
		rec := `{"items":[{"v":"jane doe"},{"v":"gold"}],"region":"eu"}`
		live := `{"items":[{"v":"alice smith"},{"v":"gold"}],"region":"us"}`
		m := newTestMock("b4", rec, ts)
		m.Spec.Metadata["keployPIIFields"] = "request.body.items[0].v"
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		dec := EvaluateLearnGuard(req)
		if !dec.Allowed {
			t.Fatalf("B4: drifted unmasked region beside masked items[0].v should still allow learning region, got reason=%s", dec.Reason)
		}
		if _, learnedMasked := dec.Drift["body.items[].v"]; learnedMasked {
			t.Fatalf("B4: concrete-index keployPIIFields place request.body.items[0].v must NEVER be learned into ReqBodyNoise (drift=%v)", dec.Drift)
		}
		if _, learnedRegion := dec.Drift["body.region"]; !learnedRegion {
			t.Fatalf("B4: expected body.region in drift, got %v", dec.Drift)
		}
	})
}
