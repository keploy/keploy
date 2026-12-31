package mocknoise

import (
	"bytes"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

type fixedDiffAdapter struct {
	testJSONAdapter
	path string
}

func (a fixedDiffAdapter) Diff(_ *models.Mock, _, _ []byte, _ map[string][]string, _ map[string]struct{}, _ bool, _ func(string) bool) (map[string][]string, bool) {
	return map[string][]string{a.path: {}}, true
}

// TestLearnGuard_IndexlessPIIMaskMatching verifies that MaybeSamePlace PII-mask
// comparison catches nested multi-dimensional wildcards, root 2D arrays,
// repeated gRPC wire tags (including non-zero indices), NUL-split multi-dim
// wildcards, single-element wildcards masking index >= 1, and mixed
// wildcard/concrete paths so a mark never leaks into Spec.ReqBodyNoise.
func TestLearnGuard_IndexlessPIIMaskMatching(t *testing.T) {
	ts := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	runBlocked := func(t *testing.T, name string, kind models.Kind, piiFields, rec, live, emitPath, recVal, liveVal string) {
		t.Helper()
		eng := New(fixedDiffAdapter{path: emitPath}, true, false)
		m := newTestMock(name, rec, ts)
		m.Kind = kind
		m.Spec.Metadata = map[string]string{
			PIIFieldsMetadataKey: piiFields,
		}
		req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
		req.Kind = kind
		req.ExtractLeafVals = func(body []byte, _ []string, add func(string, string)) bool {
			if bytes.Equal(body, []byte(live)) {
				add(emitPath, liveVal)
			} else {
				add(emitPath, recVal)
			}
			return true
		}
		dec := EvaluateLearnGuard(req)
		if dec.Allowed {
			t.Fatalf("%s: emit=%q with keployPIIFields=%q must NEVER learn; got allowed=%v drift=%v", name, emitPath, piiFields, dec.Allowed, dec.Drift)
		}
		if len(dec.Drift) != 0 {
			t.Fatalf("%s: emit=%q must not produce Drift; got %v", name, emitPath, dec.Drift)
		}
	}

	t.Run("NestedMultiDimWildcard_ItemsNote_SingleElem", func(t *testing.T) {
		runBlocked(t, "nested-multidim", models.HTTP,
			"body.items[0].note[0]",
			`{"items":[{"note":["REDACTED"]}]}`,
			`{"items":[{"note":["NEWTOK"]}]}`,
			"body.items[].note[]", "REDACTED", "NEWTOK")
	})

	t.Run("Nested2DWildcard_ItemsMatrix_SingleElem", func(t *testing.T) {
		runBlocked(t, "nested-2d-items", models.HTTP,
			"body.items[0][0]",
			`{"items":[["REDACTED"]]}`,
			`{"items":[["NEWTOK"]]}`,
			"body.items[][]", "REDACTED", "NEWTOK")
	})

	t.Run("Root2DWildcard_Matrix_SingleElem", func(t *testing.T) {
		runBlocked(t, "root-2d-matrix", models.HTTP,
			"body[0][0]",
			`[["REDACTED"]]`,
			`[["NEWTOK"]]`,
			"body.[][]", "REDACTED", "NEWTOK")
	})

	t.Run("GRPCMultiDimWildcard_RepeatedNestedTags_SingleElem", func(t *testing.T) {
		runBlocked(t, "grpc-multidim", models.GRPC_EXPORT,
			"body.1[0].2[0]",
			`{"1":[{"2":["REDACTED"]}]}`,
			`{"1":[{"2":["NEWTOK"]}]}`,
			"body.1[].2[]", "REDACTED", "NEWTOK")
	})

	t.Run("GRPCMultiDimWildcard_NonZeroIndices_SingleElem", func(t *testing.T) {
		runBlocked(t, "grpc-multidim-nonzero", models.GRPC_EXPORT,
			"body.1[1].2[3]",
			`{"1":[{},{"2":["a","b","c","REDACTED"]}]}`,
			`{"1":[{},{"2":["a","b","c","NEWTOK"]}]}`,
			"body.1[].2[]", "REDACTED", "NEWTOK")
	})

	t.Run("NestedMultiDimWildcard_ItemsNote_NULSplit", func(t *testing.T) {
		runBlocked(t, "nested-multidim-nul", models.HTTP,
			"body.items[0].note[0]",
			`{"items":[{"note":["REDACTED","gold"]}]}`,
			`{"items":[{"note":["NEWTOK","gold"]}]}`,
			"body.items[].note[]", "REDACTED\x00gold", "NEWTOK\x00gold")
	})

	t.Run("SingleElemWildcard_MaskedIndexOne", func(t *testing.T) {
		runBlocked(t, "single-elem-idx1", models.HTTP,
			"body.items[1].v",
			`{"items":[{},{"v":"REDACTED"}]}`,
			`{"items":[{},{"v":"NEWTOK"}]}`,
			"body.items[].v", "REDACTED", "NEWTOK")
	})

	t.Run("MixedWildcardConcrete_MaskedIndexOne", func(t *testing.T) {
		runBlocked(t, "mixed-wild-concrete-idx1", models.HTTP,
			"body.items[1][0]",
			`{"items":[[],["REDACTED"]]}`,
			`{"items":[[],["NEWTOK"]]}`,
			"body.items[][0]", "REDACTED", "NEWTOK")
	})

	t.Run("WildcardEmit_MaskedIndexZero_BlocksWildcardLeak", func(t *testing.T) {
		runBlocked(t, "wild-emit-vs-idx0", models.HTTP,
			"body.items[0].v",
			`{"items":[{"v":"REDACTED"},{"v":"alpha"}]}`,
			`{"items":[{"v":"REDACTED"},{"v":"beta"}]}`,
			"body.items[].v", "alpha", "beta")
	})
}

func TestLearnGuard_IndexlessClearSiblingsAndWHO(t *testing.T) {
	ts := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	t.Run("MaybeSamePlace_CoreRules", func(t *testing.T) {
		cases := []struct {
			mark  string
			place string
			want  bool
		}{
			{"body.items[3].note[0]", "body.items[].note[]", true},
			{"grpc.body.1[0].2[0]", "body.1[].2[]", true},
			{"grpc.body.2", "body.2.3", true},
			{"body.1", "body.2.1", true}, // MaybeSamePlace: subsequence over-match is safe
			{"body.1", "body.2.3", false},
			{"body.1.2", "body.1.3", false},
			{"body.items[0].v", "body.items[1].v", false},
			{"body.body", "body.body[]", true},
			{"body[0][0]", "body.body[]", true}, // MaybeSamePlace: whole-body envelope mark covers body fields
			{"body.items[0][0]", "body.note[]", false},
		}
		for _, tc := range cases {
			if got := MaybeSamePlace(tc.mark, tc.place); got != tc.want {
				t.Fatalf("MaybeSamePlace(%q, %q) = %v, want %v", tc.mark, tc.place, got, tc.want)
			}
		}
	})

	t.Run("IsWHOField_IndexlessAndCamelCase", func(t *testing.T) {
		for _, whoPath := range []string{
			"body.items[3].sub[0]",
			"body.items[].customerName[]",
			"body.items.3.uid.0",
			"body.api[0].key",
			"body.api.0.key",
		} {
			if !IsWHOField(whoPath) {
				t.Fatalf("IsWHOField(%q) = false, want true", whoPath)
			}
		}
		for _, nonWHO := range []string{
			"body.items[3].note[0]",
			"body.items[].note[]",
			"body.1[].2[]",
		} {
			if IsWHOField(nonWHO) {
				t.Fatalf("IsWHOField(%q) = true, want false", nonWHO)
			}
		}
	})

	t.Run("UnrelatedClearSibling_StillLearnable", func(t *testing.T) {
		runAllowed := func(t *testing.T, kind models.Kind, piiFields, rec, live, emitPath, recVal, liveVal string) {
			t.Helper()
			eng := New(fixedDiffAdapter{path: emitPath}, true, false)
			m := newTestMock("clear-sib", rec, ts)
			m.Kind = kind
			m.Spec.Metadata = map[string]string{PIIFieldsMetadataKey: piiFields}
			req := baseGuardReq(eng, ScopeOpenTest, live, LearnCandidate{Mock: m, RecordedBody: []byte(rec)})
			req.Kind = kind
			req.ExtractLeafVals = func(body []byte, _ []string, add func(string, string)) bool {
				if bytes.Equal(body, []byte(live)) {
					add(emitPath, liveVal)
				} else {
					add(emitPath, recVal)
				}
				return true
			}
			dec := EvaluateLearnGuard(req)
			if !dec.Allowed {
				t.Fatalf("clear sibling emit=%q beside keployPIIFields=%q should remain learnable; got reason=%s", emitPath, piiFields, dec.Reason)
			}
		}

		runAllowed(t, models.HTTP, "body.items[1].v", `{"items":[{"other":"old"}]}`, `{"items":[{"other":"new"}]}`, "body.items[].other", "old", "new")
		runAllowed(t, models.GRPC_EXPORT, "body.1[0].2[0]", `{"1":[{"3":["old"]}]}`, `{"1":[{"3":["new"]}]}`, "body.1[].3[]", "old", "new")
		runAllowed(t, models.GRPC_EXPORT, "body.1", `{"2":{"3":"old"}}`, `{"2":{"3":"new"}}`, "body.2.3", "old", "new")
		runAllowed(t, models.HTTP, "body.items[0][0]", `{"note":"old"}`, `{"note":"new"}`, "body.note", "old", "new")
		runAllowed(t, models.HTTP, "body.items[0][0]", `{"note":["old"]}`, `{"note":["new"]}`, "body.note[]", "old", "new")
	})
}
