package mocknoise

import (
	"strings"
	"testing"
	"time"
)

// TestLearnGuard_ArrayMaskCollisionAndDepthBounds verifies that:
//   - a masked concrete array element never leaks a wildcard ReqBodyNoise path
//     when an unmasked sibling element differs (both keployPIIFields and
//     Mock.Noise + keployPIINoise, whether the masked element changed or not);
//   - literal object keys containing "[]", "[0]", or "." never shadow or
//     collide with array/nested paths in the JSON leaf index; and
//   - JSON structures nested deeper than the leaf-walk depth bound fail closed
//     rather than silently dropping deeper leaves.
func TestLearnGuard_ArrayMaskCollisionAndDepthBounds(t *testing.T) {
	eng := New(testJSONAdapter{}, true, false)
	ts := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	t.Run("MaskedArrayElemPIIFields_DiffSibling_NoWildcardLeak", func(t *testing.T) {
		rec := `{"items":[{"v":"jane doe"},{"v":"alpha"}],"region":"eu"}`
		live := `{"items":[{"v":"alice smith"},{"v":"beta"}],"region":"us"}`
		m := newTestMock("mask-arr-pii-diff", rec, ts)
		m.Spec.Metadata = map[string]string{
			PIIFieldsMetadataKey: "request.body.items[0].v",
		}
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		dec := EvaluateLearnGuard(req)
		if _, leaked := dec.Drift["body.items[].v"]; leaked {
			t.Fatalf("masked items[0].v must not leak wildcard body.items[].v into Drift; got allowed=%v reason=%s drift=%v", dec.Allowed, dec.Reason, dec.Drift)
		}
		if dec.Allowed {
			cloned := CloneWithLearnedNoise(m, dec.Drift)
			if _, leaked := cloned.Spec.ReqBodyNoise["body.items[].v"]; leaked {
				t.Fatalf("masked items[0].v must not persist wildcard body.items[].v into ReqBodyNoise; got %v", cloned.Spec.ReqBodyNoise)
			}
		}
	})

	t.Run("MaskedArrayElemPIIFields_UnchangedMasked_DiffSibling_NoWildcardLeak", func(t *testing.T) {
		rec := `{"items":[{"v":"jane doe"},{"v":"alpha"}],"region":"eu"}`
		live := `{"items":[{"v":"jane doe"},{"v":"beta"}],"region":"us"}`
		m := newTestMock("mask-arr-pii-same", rec, ts)
		m.Spec.Metadata = map[string]string{
			PIIFieldsMetadataKey: "request.body.items[0].v",
		}
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		dec := EvaluateLearnGuard(req)
		if _, leaked := dec.Drift["body.items[].v"]; leaked {
			t.Fatalf("unchanged masked items[0].v must not leak wildcard body.items[].v into Drift; got allowed=%v reason=%s drift=%v", dec.Allowed, dec.Reason, dec.Drift)
		}
	})

	t.Run("MaskedArrayElemMockNoise_DiffSibling_NoWildcardLeak", func(t *testing.T) {
		rec := `{"items":[{"v":"keploy_masked_tok"},{"v":"alpha"}],"region":"eu"}`
		live := `{"items":[{"v":"real_user_val"},{"v":"beta"}],"region":"us"}`
		m := newTestMock("mask-arr-noise", rec, ts)
		m.Noise = []string{"^keploy_masked_tok$"}
		m.Spec.Metadata = map[string]string{
			PIINoiseMetadataKey: "1",
		}
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		dec := EvaluateLearnGuard(req)
		if _, leaked := dec.Drift["body.items[].v"]; leaked {
			t.Fatalf("Mock.Noise-masked items[0].v must not leak wildcard body.items[].v into Drift; got allowed=%v reason=%s drift=%v", dec.Allowed, dec.Reason, dec.Drift)
		}
	})

	t.Run("MaskedArrayElemPIIFields_KnownOriginSibling_StillDenied", func(t *testing.T) {
		rec := `{"items":[{"v":"jane doe"},{"v":"alpha"}],"region":"eu"}`
		live := `{"items":[{"v":"alice smith"},{"v":"silver"}],"region":"us"}`
		m := newTestMock("mask-arr-known-sib", rec, ts)
		m.Spec.Metadata = map[string]string{
			PIIFieldsMetadataKey: "request.body.items[0].v",
		}
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		req.Origin.IsKnownValueAt = func(v string, _ time.Time) bool { return v == "silver" }
		dec := EvaluateLearnGuard(req)
		if dec.Allowed || dec.Reason != DenyKnownStep1Origin {
			t.Fatalf("known-origin unmasked sibling beside masked items[0].v must still return DenyKnownStep1Origin, got allowed=%v reason=%s drift=%v", dec.Allowed, dec.Reason, dec.Drift)
		}
	})

	t.Run("LiteralBracketKey_ShadowsArrayKnownOrigin_Refused", func(t *testing.T) {
		rec := `{"k[]":{"v":"same"},"k":[{"v":"run-1"}],"region":"eu"}`
		live := `{"k[]":{"v":"same"},"k":[{"v":"silver"}],"region":"us"}`
		m := newTestMock("lit-bracket-origin", rec, ts)
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		req.Origin.IsKnownValueAt = func(v string, _ time.Time) bool { return v == "silver" }
		dec := EvaluateLearnGuard(req)
		if dec.Allowed {
			t.Fatalf("literal k[] key must not shadow array k[0].v known-origin check; got allowed=%v reason=%s drift=%v", dec.Allowed, dec.Reason, dec.Drift)
		}
	})

	t.Run("LiteralBracketKey_FlatShadowsArrayJWT_Refused", func(t *testing.T) {
		rec := `{"k[]":"same","k":["run-1"],"region":"eu"}`
		live := `{"k[]":"same","k":["eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjMifQ.sig"],"region":"us"}`
		m := newTestMock("lit-bracket-jwt", rec, ts)
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		dec := EvaluateLearnGuard(req)
		if dec.Allowed {
			t.Fatalf("flat literal k[] key must not shadow array k[0] JWT check; got allowed=%v reason=%s drift=%v", dec.Allowed, dec.Reason, dec.Drift)
		}
	})

	t.Run("LiteralBracketKey_ShadowsArrayConcretePII_NoWildcardLeak", func(t *testing.T) {
		rec := `{"k[]":{"v":"same"},"k":[{"v":"jane doe"}],"region":"eu"}`
		live := `{"k[]":{"v":"same"},"k":[{"v":"alice smith"}],"region":"us"}`
		m := newTestMock("lit-bracket-pii", rec, ts)
		m.Spec.Metadata = map[string]string{
			PIIFieldsMetadataKey: "request.body.k[0].v",
		}
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		dec := EvaluateLearnGuard(req)
		if _, leaked := dec.Drift["body.k[].v"]; leaked {
			t.Fatalf("literal k[] key must not shadow concrete PII k[0].v and leak wildcard body.k[].v; got allowed=%v reason=%s drift=%v", dec.Allowed, dec.Reason, dec.Drift)
		}
	})

	t.Run("ConcreteKeyCollision_IndexKey_NotLearned", func(t *testing.T) {
		rec := `{"k[0]":"same","k":["alpha"],"region":"eu"}`
		live := `{"k[0]":"same","k":["beta"],"region":"us"}`
		for iter := 0; iter < 32; iter++ {
			m := newTestMock("index-key-collision", rec, ts)
			req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
			dec := EvaluateLearnGuard(req)
			if _, leaked := dec.Drift["body.k[]"]; leaked {
				t.Fatalf("index_key_collision iter=%d: ambiguous k[0] vs array k must not learn body.k[]; allowed=%v reason=%s drift=%v", iter, dec.Allowed, dec.Reason, dec.Drift)
			}
			if _, leaked := dec.Drift["body.k[0]"]; leaked {
				t.Fatalf("index_key_collision iter=%d: ambiguous k[0] vs array k must not learn body.k[0]; allowed=%v reason=%s drift=%v", iter, dec.Allowed, dec.Reason, dec.Drift)
			}
		}
	})

	t.Run("ConcreteKeyCollision_DotKey_NotLearned", func(t *testing.T) {
		rec := `{"a.b":"same","a":{"b":"alpha"},"region":"eu"}`
		live := `{"a.b":"same","a":{"b":"beta"},"region":"us"}`
		for iter := 0; iter < 32; iter++ {
			m := newTestMock("dot-key-collision", rec, ts)
			req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
			dec := EvaluateLearnGuard(req)
			if _, leaked := dec.Drift["body.a.b"]; leaked {
				t.Fatalf("dot_key_collision iter=%d: ambiguous literal a.b vs nested a.b must not learn body.a.b; allowed=%v reason=%s drift=%v", iter, dec.Allowed, dec.Reason, dec.Drift)
			}
		}
	})

	t.Run("DepthAboveLimit_TypeFlip_FailsClosed", func(t *testing.T) {
		rec := `{"a":` + strings.Repeat("[", 32) + `"5"` + strings.Repeat("]", 32) + `,"region":"eu"}`
		live := `{"a":` + strings.Repeat("[", 32) + `5` + strings.Repeat("]", 32) + `,"region":"us"}`
		m := newTestMock("depth-33-typeflip", rec, ts)
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		dec := EvaluateLearnGuard(req)
		if dec.Allowed {
			t.Fatalf("scalar type flip at depth 33 must fail closed, got allowed=%v reason=%s drift=%v", dec.Allowed, dec.Reason, dec.Drift)
		}
	})

	t.Run("DepthAboveLimit_EqualTailKnownOrigin_FailsClosed", func(t *testing.T) {
		rec := `{"a":` + strings.Repeat("[", 31) + `["run-1","tail"]` + strings.Repeat("]", 31) + `,"region":"eu"}`
		live := `{"a":` + strings.Repeat("[", 31) + `["silver","tail"]` + strings.Repeat("]", 31) + `,"region":"us"}`
		m := newTestMock("depth-33-eqtail", rec, ts)
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		req.Origin.IsKnownValueAt = func(v string, _ time.Time) bool { return v == "silver" }
		dec := EvaluateLearnGuard(req)
		if dec.Allowed {
			t.Fatalf("equal-tail known-origin diff at depth 33 must fail closed, got allowed=%v reason=%s drift=%v", dec.Allowed, dec.Reason, dec.Drift)
		}
	})

	// Three positive control rows that must STILL be learned:
	// unmasked list, dotted key without a collision, and depth 31.
	t.Run("StillLearned_UnmaskedList", func(t *testing.T) {
		rec := `{"items":[{"v":"alpha"},{"v":"beta"}],"region":"eu"}`
		live := `{"items":[{"v":"gamma"},{"v":"delta"}],"region":"us"}`
		m := newTestMock("still-unmasked-list", rec, ts)
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		dec := EvaluateLearnGuard(req)
		if !dec.Allowed {
			t.Fatalf("unmasked list with plain learnable diffs must still be learned, got reason=%s", dec.Reason)
		}
		if _, ok := dec.Drift["body.items[].v"]; !ok {
			t.Fatalf("expected body.items[].v in Drift for unmasked list, got %v", dec.Drift)
		}
		if _, ok := dec.Drift["body.region"]; !ok {
			t.Fatalf("expected body.region in Drift for unmasked list, got %v", dec.Drift)
		}
	})

	t.Run("StillLearned_DottedKeyWithoutCollision", func(t *testing.T) {
		rec := `{"app.kubernetes.io/name":"svc-alpha","region":"eu"}`
		live := `{"app.kubernetes.io/name":"svc-beta","region":"us"}`
		m := newTestMock("still-dotted-key", rec, ts)
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		dec := EvaluateLearnGuard(req)
		if !dec.Allowed {
			t.Fatalf("dotted key without collision must still be learned, got reason=%s", dec.Reason)
		}
		if _, ok := dec.Drift["body.app.kubernetes.io/name"]; !ok {
			t.Fatalf("expected body.app.kubernetes.io/name in Drift, got %v", dec.Drift)
		}
		if _, ok := dec.Drift["body.region"]; !ok {
			t.Fatalf("expected body.region in Drift, got %v", dec.Drift)
		}
	})

	t.Run("StillLearned_Depth31", func(t *testing.T) {
		rec := `{"a":` + strings.Repeat("[", 30) + `"alpha"` + strings.Repeat("]", 30) + `,"region":"eu"}`
		live := `{"a":` + strings.Repeat("[", 30) + `"beta"` + strings.Repeat("]", 30) + `,"region":"us"}`
		m := newTestMock("still-depth-31", rec, ts)
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		dec := EvaluateLearnGuard(req)
		if !dec.Allowed {
			t.Fatalf("depth-31 leaf within depth bound must still be learned, got reason=%s", dec.Reason)
		}
		wantPath := "body.a" + strings.Repeat("[]", 30)
		if _, ok := dec.Drift[wantPath]; !ok {
			t.Fatalf("expected %s in Drift at depth 31, got %v", wantPath, dec.Drift)
		}
		if _, ok := dec.Drift["body.region"]; !ok {
			t.Fatalf("expected body.region in Drift at depth 31, got %v", dec.Drift)
		}
	})

	// R6 follow-ups: wildcard-vs-wildcard structural collisions and cross-doc
	// structural impersonation must fail closed deterministically across runs.
	t.Run("WildWildCollision_LiteralBracketArrayVs2DArray", func(t *testing.T) {
		rec := `{"k[]":["alpha"],"k":[["secret"]]}`
		live := `{"k[]":["beta"],"k":[["secret"]]}`
		for iter := 0; iter < 16; iter++ {
			m := newTestMock("wild-wild-k-bracket", rec, ts)
			req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
			dec := EvaluateLearnGuard(req)
			if dec.Allowed {
				t.Fatalf("iter %d: wild-vs-wild collision k[][0] vs k[0][0] must fail closed, got drift=%v", iter, dec.Drift)
			}
		}
	})

	t.Run("WildWildCollision_NestedArrayVsLiteralBracketObjArray", func(t *testing.T) {
		rec := `{"a":[{"b":["secret"]}],"a[]":{"b":["eu"]}}`
		live := `{"a":[{"b":["secret"]}],"a[]":{"b":["us"]}}`
		for iter := 0; iter < 16; iter++ {
			m := newTestMock("wild-wild-nested-ab", rec, ts)
			req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
			dec := EvaluateLearnGuard(req)
			if dec.Allowed {
				t.Fatalf("iter %d: wild-vs-wild collision a[0].b[0] vs a[].b[0] must fail closed, got drift=%v", iter, dec.Drift)
			}
		}
	})

	t.Run("WildWildCollision_DottedKeyVsNestedObjAcrossArrayElements", func(t *testing.T) {
		rec := `{"items":[{"a.b":"alpha"},{"a":{"b":"beta"}}]}`
		live := `{"items":[{"a.b":"gamma"},{"a":{"b":"beta"}}]}`
		for iter := 0; iter < 16; iter++ {
			m := newTestMock("wild-wild-dotted-array", rec, ts)
			req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
			dec := EvaluateLearnGuard(req)
			if dec.Allowed {
				t.Fatalf("iter %d: wild-vs-wild dotted vs nested key across array elements must fail closed, got drift=%v", iter, dec.Drift)
			}
		}
	})

	t.Run("CrossDocStructuralMismatch_DottedVsNestedKey", func(t *testing.T) {
		rec := `{"a.b":"alpha"}`
		live := `{"a":{"b":"beta"}}`
		m := newTestMock("cross-doc-dotted-vs-nested", rec, ts)
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		dec := EvaluateLearnGuard(req)
		if dec.Allowed {
			t.Fatalf("cross-doc literal dotted key vs nested object must fail closed, got drift=%v", dec.Drift)
		}
	})

	// ExtractLeafVals add(path, value)
	// callbacks keyed with either "body.region" or unprefixed "region" must both
	// resolve cleanly, while conflicting values under both keys fail closed.
	t.Run("ExtractLeafVals_BothBodyPrefixedAndUnprefixedKeysSucceed", func(t *testing.T) {
		rec := `{"region":"eu","kind":"order"}`
		live := `{"region":"us","kind":"order"}`
		for _, keyedWithPrefix := range []bool{true, false} {
			name := "unprefixed"
			if keyedWithPrefix {
				name = "body_prefixed"
			}
			t.Run(name, func(t *testing.T) {
				m := newTestMock("extract-leaf-"+name, rec, ts)
				req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
				req.ExtractLeafVals = func(body []byte, _ []string, add func(string, string)) bool {
					val := "eu"
					if strings.Contains(string(body), `"us"`) {
						val = "us"
					}
					if keyedWithPrefix {
						add("body.region", val)
					} else {
						add("region", val)
					}
					return true
				}
				dec := EvaluateLearnGuard(req)
				if !dec.Allowed {
					t.Fatalf("%s: expected ExtractLeafVals lookup to allow learning body.region, got reason=%s", name, dec.Reason)
				}
				if _, ok := dec.Drift["body.region"]; !ok {
					t.Fatalf("%s: expected body.region in Drift, got %v", name, dec.Drift)
				}
			})
		}

		// Conflicting values under "region" and "body.region" must fail closed.
		mConflict := newTestMock("extract-leaf-conflict", rec, ts)
		reqConflict := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: mConflict, RecordedBody: []byte(rec)})
		reqConflict.ExtractLeafVals = func(body []byte, _ []string, add func(string, string)) bool {
			if strings.Contains(string(body), `"us"`) {
				add("region", "us")
				add("body.region", "secret")
			} else {
				add("region", "eu")
				add("body.region", "secret")
			}
			return true
		}
		if dec := EvaluateLearnGuard(reqConflict); dec.Allowed {
			t.Fatalf("conflicting ExtractLeafVals keys (region vs body.region) must fail closed, got drift=%v", dec.Drift)
		}
	})

	// 32 #2 (T1): if a leaf value itself parses as a JSON
	// object or JSON array, the guard refuses to learn it by itself. Subtest 1
	// uses unprefixed key "note" so it proves the JSON rule
	// directly rather than missing key lookup.
	t.Run("JSONContainerStringValue_RefusedByGuard", func(t *testing.T) {
		// 1. JSON object string passed via ExtractLeafVals keyed as "note" (T1).
		recObj := `{"note":"{\"customer\":\"alice\",\"region\":\"eu\"}"}`
		liveObj := `{"note":"{\"customer\":\"alice\",\"region\":\"us\"}"}`
		mObj := newTestMock("json-obj-leaf-grpc", recObj, ts)
		reqObj := baseGuardReq(eng, ScopeOpenTest, liveObj, LearnCandidate{Mock: mObj, RecordedBody: []byte(recObj)})
		reqObj.ExtractLeafVals = func(body []byte, _ []string, add func(string, string)) bool {
			if strings.Contains(string(body), `\"us\"`) {
				add("note", `{"customer":"alice","region":"us"}`)
			} else {
				add("note", `{"customer":"alice","region":"eu"}`)
			}
			return true
		}
		if dec := EvaluateLearnGuard(reqObj); dec.Allowed || dec.Reason != DenyUnsafePathOrValue {
			t.Fatalf("JSON object leaf via ExtractLeafVals must be refused with DenyUnsafePathOrValue, got allowed=%v reason=%s drift=%v", dec.Allowed, dec.Reason, dec.Drift)
		}

		// 2. JSON object string embedded directly in a JSON body leaf.
		mEmbedded := newTestMock("json-obj-leaf-embedded", recObj, ts)
		reqEmbedded := baseGuardReq(eng, ScopeOpenTest, liveObj, LearnCandidate{Mock: mEmbedded, RecordedBody: []byte(recObj)})
		if dec := EvaluateLearnGuard(reqEmbedded); dec.Allowed || dec.Reason != DenyUnsafePathOrValue {
			t.Fatalf("embedded JSON object string leaf must be refused with DenyUnsafePathOrValue, got allowed=%v reason=%s drift=%v", dec.Allowed, dec.Reason, dec.Drift)
		}

		// 3. JSON array string leaf.
		recArr := `{"note":"[\"eu\",\"alpha\"]"}`
		liveArr := `{"note":"[\"us\",\"alpha\"]"}`
		mArr := newTestMock("json-arr-leaf", recArr, ts)
		reqArr := baseGuardReq(eng, ScopeOpenTest, liveArr, LearnCandidate{Mock: mArr, RecordedBody: []byte(recArr)})
		if dec := EvaluateLearnGuard(reqArr); dec.Allowed || dec.Reason != DenyUnsafePathOrValue {
			t.Fatalf("JSON array string leaf must be refused with DenyUnsafePathOrValue, got allowed=%v reason=%s drift=%v", dec.Allowed, dec.Reason, dec.Drift)
		}

		// 4. Positive control: non-JSON string with braces/brackets still allowed.
		recPlain := `{"note":"{not-json-alpha"}`
		livePlain := `{"note":"{not-json-beta"}`
		mPlain := newTestMock("non-json-brace-plain", recPlain, ts)
		reqPlain := baseGuardReq(eng, ScopeOpenTest, livePlain, LearnCandidate{Mock: mPlain, RecordedBody: []byte(recPlain)})
		if dec := EvaluateLearnGuard(reqPlain); !dec.Allowed {
			t.Fatalf("non-JSON plain string must still be learnable, got reason=%s", dec.Reason)
		}
	})

	// add(path, value) callback enforces duplicate-path
	// ambiguity, NUL-byte splitting into ordered parts, JSON object/array part
	// refusal, and equal-on-drifted-path fail-closed backstop.
	t.Run("ExtractLeafVals_AddCallback_NULSplitAndDuplicateAmbiguity_1832", func(t *testing.T) {
		// 1. Repeated gRPC JSON joined with NUL byte.
		t.Run("claude_s1_repeated_grpc_json_nul_joined_refused", func(t *testing.T) {
			rec := `{"note":"rec-sentinel"}`
			live := `{"note":"live-sentinel"}`
			m := newTestMock("s1-grpc-nul-json", rec, ts)
			req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
			req.ExtractLeafVals = func(body []byte, _ []string, add func(string, string)) bool {
				val := "{\"customer\":\"alice\"}\x00{\"customer\":\"bob\"}"
				if strings.Contains(string(body), "live-sentinel") {
					val = "{\"customer\":\"mallory\"}\x00{\"customer\":\"bob\"}"
				}
				add("body.note", val)
				add("note", val)
				return true
			}
			if dec := EvaluateLearnGuard(req); dec.Allowed || dec.Reason != DenyUnsafePathOrValue {
				t.Fatalf("NUL-joined JSON containers must be refused with DenyUnsafePathOrValue, got allowed=%v reason=%s drift=%v", dec.Allowed, dec.Reason, dec.Drift)
			}
		})

		// 2. NUL-joined value where equal part 0 is JSON and part 1 is plain text.
		t.Run("partial_equal_json_part_in_nul_joined_refused", func(t *testing.T) {
			rec := `{"note":"rec-sentinel"}`
			live := `{"note":"live-sentinel"}`
			m := newTestMock("s1-partial-equal-json", rec, ts)
			req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
			req.ExtractLeafVals = func(body []byte, _ []string, add func(string, string)) bool {
				val := "{\"customer\":\"alice\"}\x00foo"
				if strings.Contains(string(body), "live-sentinel") {
					val = "{\"customer\":\"alice\"}\x00bar"
				}
				add("body.note", val)
				return true
			}
			if dec := EvaluateLearnGuard(req); dec.Allowed || dec.Reason != DenyUnsafePathOrValue {
				t.Fatalf("equal JSON sibling part in NUL-joined value must still refuse with DenyUnsafePathOrValue, got allowed=%v reason=%s", dec.Allowed, dec.Reason)
			}
		})

		// 3. Embedded JSON body leaf containing NUL-joined JSON objects (no ExtractLeafVals).
		t.Run("embedded_json_leaf_nul_joined_refused", func(t *testing.T) {
			rec := `{"note":"{\"customer\":\"alice\"}\u0000{\"customer\":\"bob\"}"}`
			live := `{"note":"{\"customer\":\"mallory\"}\u0000{\"customer\":\"bob\"}"}`
			m := newTestMock("s1-embedded-nul-json", rec, ts)
			req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
			if dec := EvaluateLearnGuard(req); dec.Allowed || dec.Reason != DenyUnsafePathOrValue {
				t.Fatalf("embedded NUL-joined JSON leaf must be refused with DenyUnsafePathOrValue, got allowed=%v reason=%s", dec.Allowed, dec.Reason)
			}
		})

		// 4. NUL-joined plain words: every part checked and compared individually in order.
		t.Run("nul_joined_plain_words_checked_in_order", func(t *testing.T) {
			rec := `{"note":"rec-sentinel"}`
			live := `{"note":"live-sentinel"}`

			// 4a. Step-1 known origin in part 0 refused.
			mOrigin := newTestMock("nul-plain-origin", rec, ts)
			reqOrigin := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: mOrigin, RecordedBody: []byte(rec)})
			reqOrigin.Origin.IsKnownValueAt = func(v string, _ time.Time) bool { return v == "mallory" }
			reqOrigin.ExtractLeafVals = func(body []byte, _ []string, add func(string, string)) bool {
				if strings.Contains(string(body), "live-sentinel") {
					add("body.note", "mallory\x00beta")
				} else {
					add("body.note", "alpha\x00beta")
				}
				return true
			}
			if dec := EvaluateLearnGuard(reqOrigin); dec.Allowed || dec.Reason != DenyKnownStep1Origin {
				t.Fatalf("NUL-joined part 0 known origin must be refused with DenyKnownStep1Origin, got allowed=%v reason=%s", dec.Allowed, dec.Reason)
			}

			// 4b. Reordered/swapped parts (alpha\x00beta -> beta\x00alpha) refused.
			mSwap := newTestMock("nul-plain-swap", rec, ts)
			reqSwap := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: mSwap, RecordedBody: []byte(rec)})
			reqSwap.ExtractLeafVals = func(body []byte, _ []string, add func(string, string)) bool {
				if strings.Contains(string(body), "live-sentinel") {
					add("body.note", "beta\x00alpha")
				} else {
					add("body.note", "alpha\x00beta")
				}
				return true
			}
			if dec := EvaluateLearnGuard(reqSwap); dec.Allowed || dec.Reason != DenySwappedPosition {
				t.Fatalf("NUL-joined swapped parts must be refused with DenySwappedPosition, got allowed=%v reason=%s", dec.Allowed, dec.Reason)
			}

			// 4c. Positive control: fresh plain word in part 0 (alpha\x00beta -> gamma\x00beta) allowed.
			mOK := newTestMock("nul-plain-ok", rec, ts)
			reqOK := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: mOK, RecordedBody: []byte(rec)})
			reqOK.ExtractLeafVals = func(body []byte, _ []string, add func(string, string)) bool {
				if strings.Contains(string(body), "live-sentinel") {
					add("body.note", "gamma\x00beta")
				} else {
					add("body.note", "alpha\x00beta")
				}
				return true
			}
			if dec := EvaluateLearnGuard(reqOK); !dec.Allowed {
				t.Fatalf("NUL-joined fresh plain word in part 0 must be allowed, got reason=%s", dec.Reason)
			}
		})

		// 5. SQS batch eu/eu -> acme/eu (same path with different values -> ambiguous).
		t.Run("claude_s2_dup_path_different_value_ambiguous", func(t *testing.T) {
			rec := `{"region":"eu"}`
			live := `{"region":"us"}`

			// 5a. Live calls add("body.region", "acme") then add("body.region", "eu").
			mLiveDiff := newTestMock("s2-sqs-live-diff", rec, ts)
			reqLiveDiff := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: mLiveDiff, RecordedBody: []byte(rec)})
			reqLiveDiff.Origin.IsKnownValueAt = func(v string, _ time.Time) bool { return v == "acme" }
			reqLiveDiff.ExtractLeafVals = func(body []byte, _ []string, add func(string, string)) bool {
				// Unrelated batch entry IDs differ across elements; must not interfere with other paths.
				add("body.Entries[].Id", "e1")
				add("body.Entries[].Id", "e2")
				if strings.Contains(string(body), `"us"`) {
					add("body.region", "acme")
					add("body.region", "eu")
				} else {
					add("body.region", "eu")
					add("body.region", "eu")
				}
				return true
			}
			if dec := EvaluateLearnGuard(reqLiveDiff); dec.Allowed || dec.Reason != DenyUnsafePathOrValue {
				t.Fatalf("same path with different values (acme vs eu) must fail closed with DenyUnsafePathOrValue, got allowed=%v reason=%s", dec.Allowed, dec.Reason)
			}

			// 5b. Recorded side differs (eu vs ap) -> also ambiguous.
			mRecDiff := newTestMock("s2-sqs-rec-diff", rec, ts)
			reqRecDiff := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: mRecDiff, RecordedBody: []byte(rec)})
			reqRecDiff.ExtractLeafVals = func(body []byte, _ []string, add func(string, string)) bool {
				if strings.Contains(string(body), `"us"`) {
					add("body.region", "ca")
					add("body.region", "ca")
				} else {
					add("body.region", "eu")
					add("body.region", "ap")
				}
				return true
			}
			if dec := EvaluateLearnGuard(reqRecDiff); dec.Allowed || dec.Reason != DenyUnsafePathOrValue {
				t.Fatalf("recorded-side duplicate path with different values must fail closed, got allowed=%v reason=%s", dec.Allowed, dec.Reason)
			}

			// 5c. Positive control: identical batch values eu/eu -> ca/ca (while unrelated Entries[].Id differs) allowed.
			mSame := newTestMock("s2-sqs-all-same", rec, ts)
			reqSame := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: mSame, RecordedBody: []byte(rec)})
			reqSame.ExtractLeafVals = func(body []byte, _ []string, add func(string, string)) bool {
				add("body.Entries[].Id", "e1")
				add("body.Entries[].Id", "e2")
				if strings.Contains(string(body), `"us"`) {
					add("body.region", "ca")
					add("body.region", "ca")
				} else {
					add("body.region", "eu")
					add("body.region", "eu")
				}
				return true
			}
			if dec := EvaluateLearnGuard(reqSame); !dec.Allowed {
				t.Fatalf("identical repeated values eu/eu -> ca/ca with unrelated Entries[].Id must be allowed, got reason=%s", dec.Reason)
			}
		})

		// 6. Defense-in-depth backstop: drifted path where extractor reports equal values on both sides.
		t.Run("drifted_path_equal_extracted_values_backstop_refused", func(t *testing.T) {
			rec := `{"region":"eu"}`
			live := `{"region":"us"}`
			mEq := newTestMock("s2-equal-backstop", rec, ts)
			reqEq := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: mEq, RecordedBody: []byte(rec)})
			reqEq.ExtractLeafVals = func(_ []byte, _ []string, add func(string, string)) bool {
				add("body.region", "eu")
				return true
			}
			if dec := EvaluateLearnGuard(reqEq); dec.Allowed || dec.Reason != DenyUnsafePathOrValue {
				t.Fatalf("drifted path with equal extracted rec/live values must fail closed with DenyUnsafePathOrValue, got allowed=%v reason=%s", dec.Allowed, dec.Reason)
			}
		})
	})
}

func TestLearnGuard_R2_DupAddSwapAndPIIMaskAndCardinality(t *testing.T) {
	eng := New(testJSONAdapter{}, true, false)
	ts := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	t.Run("duplicate_add_retains_values_for_swap_check", func(t *testing.T) {
		rec := `{"note":"alpha","tenant":"acme"}`
		live := `{"note":"globex","tenant":"acme"}`
		m := newTestMock("r2-dup-add-swap", rec, ts)
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		req.ExtractLeafVals = func(body []byte, _ []string, add func(string, string)) bool {
			add("body.tenant", "acme")
			add("body.tenant", "globex")
			if strings.Contains(string(body), `"globex"`) {
				add("body.note", "globex")
			} else {
				add("body.note", "alpha")
			}
			return true
		}
		if dec := EvaluateLearnGuard(req); dec.Allowed || dec.Reason != DenySwappedPosition {
			t.Fatalf("drifted note matching second duplicate-add value on tenant must refuse with DenySwappedPosition; got allowed=%v reason=%s", dec.Allowed, dec.Reason)
		}
	})

	t.Run("nul_split_wildcard_respects_per_element_pii_mask", func(t *testing.T) {
		rec := `{"items":["REDACTED","gold"]}`
		live := `{"items":["REDACTED","silver"]}`
		m := newTestMock("r2-nul-pii-mask", rec, ts)
		m.Spec.Metadata = map[string]string{"keployPIIFields": "body.items[0]"}
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		req.ExtractLeafVals = func(body []byte, _ []string, add func(string, string)) bool {
			if strings.Contains(string(body), `"silver"`) {
				add("body.items[]", "REDACTED\x00silver")
			} else {
				add("body.items[]", "REDACTED\x00gold")
			}
			return true
		}
		if dec := EvaluateLearnGuard(req); dec.Allowed || dec.Reason != DenyUnsafePathOrValue {
			t.Fatalf("NUL-split body.items[] with keployPIIFields=body.items[0] must fail closed with DenyUnsafePathOrValue; got allowed=%v reason=%s", dec.Allowed, dec.Reason)
		}

		// Nested wildcard path: body.items[].v with keployPIIFields=body.items[0].v.
		recNest := `{"items":[{"v":"REDACTED"},{"v":"gold"}]}`
		liveNest := `{"items":[{"v":"REDACTED"},{"v":"silver"}]}`
		mNest := newTestMock("r2-nul-pii-nested", recNest, ts)
		mNest.Spec.Metadata = map[string]string{"keployPIIFields": "body.items[0].v"}
		reqNest := baseGuardReq(eng, ScopeOpenTest, liveNest, LearnCandidate{Mock: mNest, RecordedBody: []byte(recNest)})
		reqNest.ExtractLeafVals = func(body []byte, _ []string, add func(string, string)) bool {
			if strings.Contains(string(body), `"silver"`) {
				add("body.items[].v", "REDACTED\x00silver")
			} else {
				add("body.items[].v", "REDACTED\x00gold")
			}
			return true
		}
		if dec := EvaluateLearnGuard(reqNest); dec.Allowed || dec.Reason != DenyUnsafePathOrValue {
			t.Fatalf("NUL-split body.items[].v with keployPIIFields=body.items[0].v must fail closed; got allowed=%v reason=%s", dec.Allowed, dec.Reason)
		}
	})

	t.Run("cardinality_drop_and_repeated_equal_add_refused", func(t *testing.T) {
		// 5a: NUL-split list cardinality drop ("eu\x00us" -> "us").
		rec := `{"items":"eu"}`
		live := `{"items":"us"}`
		mDrop := newTestMock("r2-card-drop", rec, ts)
		reqDrop := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: mDrop, RecordedBody: []byte(rec)})
		reqDrop.ExtractLeafVals = func(body []byte, _ []string, add func(string, string)) bool {
			if strings.Contains(string(body), `"us"`) {
				add("body.items", "us")
			} else {
				add("body.items", "eu\x00us")
			}
			return true
		}
		if dec := EvaluateLearnGuard(reqDrop); dec.Allowed || dec.Reason != DenyUnsafePathOrValue {
			t.Fatalf("NUL-split cardinality drop (len 2 -> len 1) must fail closed; got allowed=%v reason=%s", dec.Allowed, dec.Reason)
		}

		// 5b: Repeated equal add("body.items", "eu") x2 on rec vs x1 on live.
		mRep := newTestMock("r2-card-rep", rec, ts)
		reqRep := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: mRep, RecordedBody: []byte(rec)})
		reqRep.ExtractLeafVals = func(body []byte, _ []string, add func(string, string)) bool {
			if strings.Contains(string(body), `"us"`) {
				add("body.items", "ca")
			} else {
				add("body.items", "eu")
				add("body.items", "eu")
			}
			return true
		}
		if dec := EvaluateLearnGuard(reqRep); dec.Allowed || dec.Reason != DenyUnsafePathOrValue {
			t.Fatalf("repeated equal add (len 2 -> len 1) must fail closed; got allowed=%v reason=%s", dec.Allowed, dec.Reason)
		}
	})

	t.Run("single_element_wildcard_add_respects_per_element_pii_mask", func(t *testing.T) {
		rec := `{"items":["REDACTED"]}`
		live := `{"items":["NEWTOK"]}`
		m := newTestMock("r3-single-elem-wild-pii", rec, ts)
		m.Spec.Metadata = map[string]string{"keployPIIFields": "body.items[0]"}
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		req.ExtractLeafVals = func(body []byte, _ []string, add func(string, string)) bool {
			if strings.Contains(string(body), `"NEWTOK"`) {
				add("body.items[]", "NEWTOK")
			} else {
				add("body.items[]", "REDACTED")
			}
			return true
		}
		if dec := EvaluateLearnGuard(req); dec.Allowed {
			t.Fatalf("single-element add(body.items[]) with keployPIIFields=body.items[0] must NEVER learn; got allowed=%v drift=%v", dec.Allowed, dec.Drift)
		}

		recNest := `{"items":[{"v":"REDACTED"}]}`
		liveNest := `{"items":[{"v":"NEWTOK"}]}`
		mNest := newTestMock("r3-single-elem-wild-nested-pii", recNest, ts)
		mNest.Spec.Metadata = map[string]string{"keployPIIFields": "body.items[0].v"}
		reqNest := baseGuardReq(eng, ScopeOpenTest, liveNest, LearnCandidate{Mock: mNest, RecordedBody: []byte(recNest)})
		reqNest.ExtractLeafVals = func(body []byte, _ []string, add func(string, string)) bool {
			if strings.Contains(string(body), `"NEWTOK"`) {
				add("body.items[].v", "NEWTOK")
			} else {
				add("body.items[].v", "REDACTED")
			}
			return true
		}
		if dec := EvaluateLearnGuard(reqNest); dec.Allowed {
			t.Fatalf("single-element add(body.items[].v) with keployPIIFields=body.items[0].v must NEVER learn; got allowed=%v drift=%v", dec.Allowed, dec.Drift)
		}
	})
}
