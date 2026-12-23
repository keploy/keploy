package http

import (
	"context"
	"fmt"
	"hash/fnv"
	"math/rand"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func refPlainPrint(body []byte) (uint64, bool) {
	v, isJSON := decodeJSONDoc(body)
	h := fnv.New64a()
	if !isJSON {
		_, _ = h.Write([]byte{'R'})
		_, _ = h.Write(body)
		return h.Sum64(), true
	}
	_, _ = h.Write([]byte{'J'})
	if !printJSON(h, v, nil) {
		return 0, false
	}
	return h.Sum64(), true
}

func refMaskedPrint(body []byte, mask *bodyNoiseMask) (uint64, bool) {
	v, isJSON := decodeJSONDoc(body)
	if !isJSON {
		return 0, false
	}
	switch v.(type) {
	case map[string]interface{}, []interface{}:
	default:
		return 0, false
	}
	h := newFNV64a()
	h.writeByte('J')
	if !printMaskedJSON(&h, v, "body", "", false, mask, nil) {
		return 0, false
	}
	return uint64(h), true
}

// fastPrintJSON must produce the EXACT same uint64 hash as decodeJSONDoc +
// printJSON (when mask == nil) and decodeJSONDoc + printMaskedJSON (when
// mask != nil), and fall back cleanly on escapes, non-ASCII, duplicate keys,
// dot/bracket keys under a mask, and invalid JSON.
func TestMaskedBodyBucket_FastPrintJSONMatchesReference(t *testing.T) {
	plainCases := []string{
		`{}`,
		`[]`,
		`{"a":1,"b":"hello","c":true,"d":false,"e":null}`,
		`{"e":null,"d":false,"c":true,"b":"hello","a":1}`,
		`{"n":-0,"m":0.0,"k":1.50,"sci":1e2,"huge":1e400}`,
		`{"nested":{"z":[1,2,{"x":"y"}],"a":[]}}`,
		`  { "sp" : [ true , false , null , -42.5 ] }  `,
		`[1, "two", {"three": 3}, [4, 5]]`,
		`"plain string"`,
		`12345`,
		`true`,
		`false`,
		`null`,
		`{"escaped":"a\"b\nc","unicode":"\u0061"}`,
		`{"utf8":"héllo"}`,
		`{"dup":1,"dup":2}`,
		`{"a.b":1,"c[0]":2}`,
		`not json`,
		`{"bad":01}`,
		`{"bad":1.}`,
		`{"a":1} trailing`,
		``,
	}
	for _, s := range plainCases {
		got, gotOK := bodyPrint([]byte(s), nil)
		want, wantOK := refPlainPrint([]byte(s))
		if gotOK != wantOK || got != want {
			t.Errorf("plain bodyPrint(%q) = (%d, %v); want (%d, %v)", s, got, gotOK, want, wantOK)
		}
	}

	// Masked equivalence across top-level, nested, container, and array masks.
	masks := []map[string][]string{
		{"body.ts": nil},
		{"body.ts": nil, "body.req_id": nil},
		{"body.user.updated_at": nil},
		{"body.meta": nil},
		{"body.items[0].id": nil},
		{"body.items[].id": nil},
		{"body.flag": nil},
	}
	maskedCases := []string{
		`{"order_id":42,"ts":"2026-01-01","req_id":"r1","flag":true}`,
		`{"req_id":"r2","flag":false,"ts":"2026-12-31","order_id":42}`,
		`{"user":{"name":"alice","updated_at":"t1"},"meta":{"k1":1,"k2":"v1"}}`,
		`{"meta":{"k2":"v999","k1":999},"user":{"updated_at":"t2","name":"alice"}}`,
		`{"items":[{"id":"a1","qty":2},{"id":"b1","qty":3}]}`,
		`{"items":[{"id":"z9","qty":2},{"id":"y8","qty":3}]}`,
		`{"ts":"esc\"quote","order_id":1}`,
		`{"a.b":{"c":1},"ts":"x"}`,
		`{"dup":1,"dup":2,"ts":"x"}`,
		`not json`,
		`123`,
	}
	for _, mcfg := range masks {
		mask, ok := extractBodyNoiseMask(mcfg)
		if !ok || mask == nil {
			t.Fatalf("extractBodyNoiseMask(%v) failed", mcfg)
		}
		for _, s := range maskedCases {
			got, gotOK := maskedLiveBodyPrint([]byte(s), mask)
			want, wantOK := refMaskedPrint([]byte(s), mask)
			if gotOK != wantOK || got != want {
				t.Errorf("maskedLiveBodyPrint(%q, %v) = (%d, %v); want (%d, %v)", s, mcfg, got, gotOK, want, wantOK)
			}
		}
	}
}

func makeJSONOrderMock(name, body string, at time.Duration, reqBodyNoise map[string][]string) *models.Mock {
	m := postItem(name, "application/json", body, at)
	m.Spec.ReqBodyNoise = reqBodyNoise
	return m
}

type noSourcesKeyedDb struct {
	*keyedLearnDb
}

func (noSourcesKeyedDb) DeclaresSources() bool { return false }

func newNoSourcesKeyedDb(perTest, session []*models.Mock) *noSourcesKeyedDb {
	return &noSourcesKeyedDb{keyedLearnDb: newKeyedLearnDb(perTest, session)}
}

func runBothStrictPaths(t *testing.T, mocks []*models.Mock, call *req, bodyNoise map[string][]string, check func(t *testing.T, mode string, served *models.Mock)) {
	t.Helper()
	t.Run("keyedStrictRead", func(t *testing.T) {
		h := newHTTP()
		perTest := make([]*models.Mock, len(mocks))
		for i, m := range mocks {
			cp := *m
			perTest[i] = &cp
		}
		db := newNoSourcesKeyedDb(perTest, nil)
		ok, served, _, err := h.matchOf(context.Background(), call, db, nil, nil, bodyNoise, nil, true)
		if err != nil {
			t.Fatalf("matchOf err: %v", err)
		}
		if !ok {
			served = nil
		}
		check(t, "keyedStrictRead", served)
	})
	for _, view := range []bool{false, true} {
		mode := fmt.Sprintf("strictIndexed/view=%v", view)
		t.Run(mode, func(t *testing.T) {
			h := verifyOf(newHTTP(), true)
			perTest := make([]*models.Mock, len(mocks))
			for i, m := range mocks {
				cp := *m
				perTest[i] = &cp
			}
			// Pre-seed two unrelated warmup calls on a different path so the
			// staging generation index is built before our probe call.
			warm := []*models.Mock{
				onHost("warm-0", "/warm/0", strictIxHost),
				onHost("warm-1", "/warm/1", strictIxHost),
			}
			for i, w := range warm {
				w.TestModeInfo.Lifetime = models.LifetimePerTest
				answered(w, time.Duration(i)*time.Millisecond, 200, `{}`)
			}
			db := postStore(view, false, append(warm, perTest...))
			strictMatchOf(t, h, getTo("/warm/0", strictIxHost), db, db, nil)
			strictMatchOf(t, h, getTo("/warm/1", strictIxHost), db, db, nil)
			ok, served, _, err := h.matchOf(context.Background(), call, db, db, nil, bodyNoise, nil, true)
			if err != nil {
				t.Fatalf("matchOf err: %v", err)
			}
			if !ok {
				served = nil
			}
			check(t, mode, served)
		})
	}
}

// Red-first safety test ([plg-87] 15:50): a masked field that decides between
// two mocks MUST serve the exact right mock in pool order, NEVER serve the
// wrong mock, and MUST fail closed on pattern mismatch, type change, or
// missing field.
func TestMaskedBodyBucket_NoisyFieldDecidesBetweenTwoMocks(t *testing.T) {
	t.Run("noisy_mockA_first_beats_literal_mockB", func(t *testing.T) {
		mockA := makeJSONOrderMock("mockA", `{"token":"rec-a","id":1}`, 10*time.Millisecond, map[string][]string{"body.token": nil})
		mockB := makeJSONOrderMock("mockB", `{"token":"live-x","id":1}`, 20*time.Millisecond, nil)
		runBothStrictPaths(t, []*models.Mock{mockA, mockB}, postCall("application/json", `{"token":"live-x","id":1}`), nil, func(t *testing.T, mode string, served *models.Mock) {
			if served == nil || served.Name != "mockA" {
				t.Fatalf("%s: served %v; want mockA (first in pool)", mode, served)
			}
		})
	})

	t.Run("literal_mockB_first_beats_noisy_mockA_on_exact_match", func(t *testing.T) {
		mockB := makeJSONOrderMock("mockB", `{"token":"live-x","id":1}`, 10*time.Millisecond, nil)
		mockA := makeJSONOrderMock("mockA", `{"token":"rec-a","id":1}`, 20*time.Millisecond, map[string][]string{"body.token": nil})
		runBothStrictPaths(t, []*models.Mock{mockB, mockA}, postCall("application/json", `{"token":"live-x","id":1}`), nil, func(t *testing.T, mode string, served *models.Mock) {
			if served == nil || served.Name != "mockB" {
				t.Fatalf("%s: served %v; want mockB (first in pool)", mode, served)
			}
		})
		runBothStrictPaths(t, []*models.Mock{mockB, mockA}, postCall("application/json", `{"token":"live-other","id":1}`), nil, func(t *testing.T, mode string, served *models.Mock) {
			if served == nil || served.Name != "mockA" {
				t.Fatalf("%s: served %v; want mockA (only noisy match)", mode, served)
			}
		})
	})

	t.Run("pattern_on_token_decides_between_mocks_and_fails_closed", func(t *testing.T) {
		mockA := makeJSONOrderMock("mockA", `{"token":"alpha-1","id":1}`, 10*time.Millisecond, map[string][]string{"body.token": nil})
		mockB := makeJSONOrderMock("mockB", `{"token":"beta-1","id":1}`, 20*time.Millisecond, nil)
		userNoise := map[string][]string{"token": {"^alpha-"}}
		// Matches alpha-* pattern -> serves mockA.
		runBothStrictPaths(t, []*models.Mock{mockA, mockB}, postCall("application/json", `{"token":"alpha-99","id":1}`), userNoise, func(t *testing.T, mode string, served *models.Mock) {
			if served == nil || served.Name != "mockA" {
				t.Fatalf("%s: alpha-99 served %v; want mockA", mode, served)
			}
		})
		// Exact literal match on mockB -> serves mockB even though outside pattern.
		runBothStrictPaths(t, []*models.Mock{mockA, mockB}, postCall("application/json", `{"token":"beta-1","id":1}`), userNoise, func(t *testing.T, mode string, served *models.Mock) {
			if served == nil || served.Name != "mockB" {
				t.Fatalf("%s: beta-1 served %v; want mockB", mode, served)
			}
		})
		// Outside pattern and not literal -> MUST fail closed (nil), even though
		// mockA had learned ReqBodyNoise on body.token!
		runBothStrictPaths(t, []*models.Mock{mockA, mockB}, postCall("application/json", `{"token":"gamma-1","id":1}`), userNoise, func(t *testing.T, mode string, served *models.Mock) {
			if served != nil {
				t.Fatalf("%s: gamma-1 served %s; want nil (fail closed on pattern mismatch)", mode, served.Name)
			}
		})
	})

	t.Run("type_change_or_missing_noisy_field_fails_closed", func(t *testing.T) {
		mockA := makeJSONOrderMock("mockA", `{"token":"rec-a","id":1}`, 10*time.Millisecond, map[string][]string{"body.token": nil})
		// String -> number type change on noisy field must fail closed.
		runBothStrictPaths(t, []*models.Mock{mockA}, postCall("application/json", `{"token":123,"id":1}`), nil, func(t *testing.T, mode string, served *models.Mock) {
			if served != nil {
				t.Fatalf("%s: type-changed token served %s; want nil", mode, served.Name)
			}
		})
		// Missing noisy field must fail closed.
		runBothStrictPaths(t, []*models.Mock{mockA}, postCall("application/json", `{"id":1}`), nil, func(t *testing.T, mode string, served *models.Mock) {
			if served != nil {
				t.Fatalf("%s: missing token served %s; want nil", mode, served.Name)
			}
		})
	})
}

// 500 mocks sharing the same ReqBodyNoise path (body.ts, body.req_id) differing
// on a non-noisy sibling field (order_id): masked bucketing must compare O(1)
// candidates instead of scanning all 500, and serve the exact right mock.
func TestMaskedBodyBucket_SharedNoisePathNarrowsToO1(t *testing.T) {
	verifyOff(t)
	const n = 500
	buildMocks := func() []*models.Mock {
		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			body := fmt.Sprintf(`{"order_id":%d,"sku":"item-%05d","ts":"rec-ts-%d","req_id":"rec-req-%d"}`, i, i, i, i)
			mocks[i] = makeJSONOrderMock(fmt.Sprintf("ord-%d", i), body, time.Duration(i+1)*time.Millisecond, map[string][]string{
				"body.ts":     nil,
				"body.req_id": nil,
			})
		}
		return mocks
	}
	targetIdx := 375
	targetCall := postCall("application/json", fmt.Sprintf(`{"req_id":"live-req-999","order_id":%d,"ts":"live-ts-999","sku":"item-%05d"}`, targetIdx, targetIdx))

	t.Run("keyedStrictRead", func(t *testing.T) {
		h := newHTTP()
		db := newNoSourcesKeyedDb(buildMocks(), nil)
		before := strictDiffs.Load()
		ok, served, _, err := h.matchOf(context.Background(), targetCall, db, nil, nil, nil, nil, true)
		diffs := strictDiffs.Load() - before
		if err != nil || !ok || served == nil || served.Name != fmt.Sprintf("ord-%d", targetIdx) {
			t.Fatalf("served %v (ok=%v err=%v); want ord-%d", served, ok, err, targetIdx)
		}
		if diffs != 1 {
			t.Fatalf("keyedStrictRead compared %d recordings of %d; want 1", diffs, n)
		}
	})

	for _, view := range []bool{false, true} {
		t.Run(fmt.Sprintf("strictIndexed/view=%v", view), func(t *testing.T) {
			h := newHTTP()
			db := postStore(view, false, buildMocks())
			// First two calls warm and build the index.
			for i := 0; i < 2; i++ {
				c := postCall("application/json", fmt.Sprintf(`{"order_id":%d,"sku":"item-%05d","ts":"w-%d","req_id":"r-%d"}`, i, i, i, i))
				if s := strictMatchOf(t, h, c, db, db, nil); s == nil || s.Name != fmt.Sprintf("ord-%d", i) {
					t.Fatalf("warmup %d served %v", i, s)
				}
			}
			var served *models.Mock
			visits := strictVisitsOf(func() {
				served = strictMatchOf(t, h, targetCall, db, db, nil)
			})
			if served == nil || served.Name != fmt.Sprintf("ord-%d", targetIdx) {
				t.Fatalf("served %v; want ord-%d", served, targetIdx)
			}
			want := int64(1)
			if view {
				want = 2
			}
			if visits != want {
				t.Fatalf("strictIndexed(view=%v) visited %d of %d; want %d", view, visits, n, want)
			}
		})
	}
}

// Mixed noise-path sets on the same path: mockA noises body.a, mockB noises
// body.b, mockC has no noise, mockD noises both body.a and body.b, mockE has
// only header noise. Zero cross-contamination, exact pool order, zero misses.
func TestMaskedBodyBucket_MixedNoisePathSetsNoCrossContamination(t *testing.T) {
	mocks := []*models.Mock{
		makeJSONOrderMock("mockA", `{"a":"ra","b":"fb","k":1}`, 1*time.Millisecond, map[string][]string{"body.a": nil}),
		makeJSONOrderMock("mockB", `{"a":"fa","b":"rb","k":1}`, 2*time.Millisecond, map[string][]string{"body.b": nil}),
		makeJSONOrderMock("mockC", `{"a":"exactA","b":"exactB","k":1}`, 3*time.Millisecond, nil),
		makeJSONOrderMock("mockD", `{"a":"da","b":"db","k":1}`, 4*time.Millisecond, map[string][]string{"body.a": nil, "body.b": nil}),
		makeJSONOrderMock("mockE", `{"a":"onlyHeaderA","b":"onlyHeaderB","k":2}`, 5*time.Millisecond, map[string][]string{"header.x-trace": nil}),
	}
	cases := []struct {
		name string
		body string
		want string
	}{
		{"matches mockA only (b fixed=fb)", `{"a":"changed","b":"fb","k":1}`, "mockA"},
		{"matches mockB only (a fixed=fa)", `{"a":"fa","b":"changed","k":1}`, "mockB"},
		{"matches mockC before mockD (pool order)", `{"a":"exactA","b":"exactB","k":1}`, "mockC"},
		{"matches mockD when both a and b differ", `{"a":"otherA","b":"otherB","k":1}`, "mockD"},
		{"matches mockE with header-only ReqBodyNoise", `{"k":2,"b":"onlyHeaderB","a":"onlyHeaderA"}`, "mockE"},
		{"non-noisy sibling k=99 misses all", `{"a":"ra","b":"fb","k":99}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runBothStrictPaths(t, mocks, postCall("application/json", tc.body), nil, func(t *testing.T, mode string, served *models.Mock) {
				got := ""
				if served != nil {
					got = served.Name
				}
				if got != tc.want {
					t.Fatalf("%s: served %q; want %q", mode, got, tc.want)
				}
			})
		})
	}
}

// Nested objects, container noise, exact & wildcard array noise, key
// reordering, numeric equivalence, and noisy boolean flips.
func TestMaskedBodyBucket_NestedObjectsArraysKeyReorderAndNumbers(t *testing.T) {
	t.Run("nested_leaf_and_key_reorder_and_number_equiv", func(t *testing.T) {
		m := makeJSONOrderMock("nested", `{"amount":1.50,"zero":-0,"user":{"id":10,"updated_at":"t0"},"flag":true}`, 1*time.Millisecond, map[string][]string{
			"body.user.updated_at": nil,
			"body.flag":            nil,
		})
		live := `{"flag":false,"user":{"updated_at":"t999","id":10.0},"zero":0,"amount":1.5}`
		runBothStrictPaths(t, []*models.Mock{m}, postCall("application/json", live), nil, func(t *testing.T, mode string, served *models.Mock) {
			if served == nil || served.Name != "nested" {
				t.Fatalf("%s: served %v; want nested", mode, served)
			}
		})
	})

	t.Run("container_noise_allows_leaf_values_but_checks_keys_and_types", func(t *testing.T) {
		m := makeJSONOrderMock("container", `{"id":1,"meta":{"trace":"a","seq":1}}`, 1*time.Millisecond, map[string][]string{
			"body.meta": nil,
		})
		runBothStrictPaths(t, []*models.Mock{m}, postCall("application/json", `{"meta":{"seq":99,"trace":"z"},"id":1}`), nil, func(t *testing.T, mode string, served *models.Mock) {
			if served == nil || served.Name != "container" {
				t.Fatalf("%s: served %v; want container", mode, served)
			}
		})
		// Type change inside noisy container fails closed.
		runBothStrictPaths(t, []*models.Mock{m}, postCall("application/json", `{"id":1,"meta":{"trace":"z","seq":"not-a-num"}}`), nil, func(t *testing.T, mode string, served *models.Mock) {
			if served != nil {
				t.Fatalf("%s: type change inside noisy container served %s; want nil", mode, served.Name)
			}
		})
		// Missing key inside noisy container fails closed.
		runBothStrictPaths(t, []*models.Mock{m}, postCall("application/json", `{"id":1,"meta":{"trace":"z"}}`), nil, func(t *testing.T, mode string, served *models.Mock) {
			if served != nil {
				t.Fatalf("%s: missing key inside noisy container served %s; want nil", mode, served.Name)
			}
		})
	})

	t.Run("array_exact_index_vs_wildcard", func(t *testing.T) {
		exactIdx := makeJSONOrderMock("exact0", `{"items":[{"id":"r0","qty":1},{"id":"r1","qty":2}]}`, 1*time.Millisecond, map[string][]string{
			"body.items[0].id": nil,
		})
		// Index 0 varies -> matches.
		runBothStrictPaths(t, []*models.Mock{exactIdx}, postCall("application/json", `{"items":[{"id":"live0","qty":1},{"id":"r1","qty":2}]}`), nil, func(t *testing.T, mode string, served *models.Mock) {
			if served == nil || served.Name != "exact0" {
				t.Fatalf("%s: served %v; want exact0", mode, served)
			}
		})
		// Index 1 varies -> must NOT match!
		runBothStrictPaths(t, []*models.Mock{exactIdx}, postCall("application/json", `{"items":[{"id":"live0","qty":1},{"id":"live1","qty":2}]}`), nil, func(t *testing.T, mode string, served *models.Mock) {
			if served != nil {
				t.Fatalf("%s: index 1 change served %s; want nil", mode, served.Name)
			}
		})

		wildcard := makeJSONOrderMock("wild", `{"items":[{"id":"r0","qty":1},{"id":"r1","qty":2}]}`, 1*time.Millisecond, map[string][]string{
			"body.items[].id": nil,
		})
		// Both indices vary -> matches.
		runBothStrictPaths(t, []*models.Mock{wildcard}, postCall("application/json", `{"items":[{"id":"live0","qty":1},{"id":"live1","qty":2}]}`), nil, func(t *testing.T, mode string, served *models.Mock) {
			if served == nil || served.Name != "wild" {
				t.Fatalf("%s: served %v; want wild", mode, served)
			}
		})
		// Non-noisy sibling qty varies -> must NOT match!
		runBothStrictPaths(t, []*models.Mock{wildcard}, postCall("application/json", `{"items":[{"id":"live0","qty":1},{"id":"live1","qty":99}]}`), nil, func(t *testing.T, mode string, served *models.Mock) {
			if served != nil {
				t.Fatalf("%s: qty change served %s; want nil", mode, served.Name)
			}
		})
	})
}

// Edge cases that must fall back to unbucketed / rest fail-closed:
// Spec.Clocks, userBodyNoise CoversAdded, BodyUndecoded / non-JSON,
// Mock.Noise redaction (including redacted field missing in live), whole-body
// noise "body", Spec.Variables, and > maxMasksPerBucket distinct masks.
func TestMaskedBodyBucket_EdgeCasesFallBackFailClosed(t *testing.T) {
	t.Run("body_clock_falls_back", func(t *testing.T) {
		m := makeJSONOrderMock("clocked", `{"ts":1700000000,"id":1}`, 1*time.Millisecond, map[string][]string{"body.id": nil})
		m.Spec.Clocks = map[string]models.ClockOffset{"body.ts": {}}
		if _, _, ok := maskedPrint(m); ok {
			t.Fatal("maskedPrint returned ok=true for mock with body clock; want false")
		}
	})

	t.Run("userBodyNoise_CoversAdded_bypasses_narrowing", func(t *testing.T) {
		m := makeJSONOrderMock("added", `{"ts":"r1","id":1}`, 1*time.Millisecond, map[string][]string{"body.ts": nil})
		runBothStrictPaths(t, []*models.Mock{m}, postCall("application/json", `{"ts":"live","id":1,"extra":42}`), map[string][]string{"extra": {}}, func(t *testing.T, mode string, served *models.Mock) {
			if served == nil || served.Name != "added" {
				t.Fatalf("%s: served %v; want added", mode, served)
			}
		})
	})

	t.Run("redacted_field_on_noisy_mock_missing_in_live", func(t *testing.T) {
		// Recorded has a redacted field "secret" AND learned noise on "body.ts".
		// Live omits "secret" (excused by redaction in jsonDiffs!) and changes "ts".
		// maskedPrint MUST detect the redacted scalar and fall back to unbucketed!
		m := makeJSONOrderMock("redacted", `{"ts":"r1","secret":"REDACTED_xyz","id":1}`, 1*time.Millisecond, map[string][]string{"body.ts": nil})
		m.Noise = []string{`^REDACTED_xyz$`}
		if _, _, ok := maskedPrint(m); ok {
			t.Fatal("maskedPrint returned ok=true for mock with redacted scalar; want false")
		}
		runBothStrictPaths(t, []*models.Mock{m}, postCall("application/json", `{"ts":"live","id":1}`), nil, func(t *testing.T, mode string, served *models.Mock) {
			if served == nil || served.Name != "redacted" {
				t.Fatalf("%s: served %v; want redacted", mode, served)
			}
		})
	})

	t.Run("non_json_and_body_undecoded_and_whole_body_noise", func(t *testing.T) {
		nonJSON := makeJSONOrderMock("txt", "plain text payload", 1*time.Millisecond, map[string][]string{"body.ts": nil})
		nonJSON.Spec.HTTPReq.Header["Content-Type"] = "text/plain"
		if _, _, ok := maskedPrint(nonJSON); ok {
			t.Fatal("maskedPrint returned ok=true for non-JSON body")
		}
		runBothStrictPaths(t, []*models.Mock{nonJSON}, postCall("text/plain", "plain text payload"), nil, func(t *testing.T, mode string, served *models.Mock) {
			if served == nil || served.Name != "txt" {
				t.Fatalf("%s: served %v; want txt", mode, served)
			}
		})

		raw := makeJSONOrderMock("raw", "", 1*time.Millisecond, map[string][]string{"body.ts": nil})
		raw.Spec.HTTPReq.BodyUndecoded = true
		raw.Spec.HTTPReq.BodyRaw = []byte{0x01, 0x02, 0x03}
		if _, _, ok := maskedPrint(raw); ok {
			t.Fatal("maskedPrint returned ok=true for BodyUndecoded mock")
		}

		whole := makeJSONOrderMock("whole", `{"a":1}`, 1*time.Millisecond, map[string][]string{"body": nil})
		if _, _, ok := maskedPrint(whole); ok {
			t.Fatal("maskedPrint returned ok=true for whole-body noise")
		}
		runBothStrictPaths(t, []*models.Mock{whole}, postCall("application/json", `{"a":999}`), nil, func(t *testing.T, mode string, served *models.Mock) {
			if served == nil || served.Name != "whole" {
				t.Fatalf("%s: served %v; want whole", mode, served)
			}
		})
	})

	t.Run("variables_mock_still_served_ahead_of_masked_strict", func(t *testing.T) {
		vMock := makeJSONOrderMock("var-mock", `{"id":"rec"}`, 1*time.Millisecond, map[string][]string{"body.ts": nil})
		vMock.Spec.Variables = models.MockVariables{"id": {Recorded: "rec", Bind: "body.id"}}
		if keys := strictKeys(vMock, strictNoise{}); len(keys) != 1 || keys[0] != strictVarsKey {
			t.Fatalf("variables mock keys = %v; want [%q]", keys, strictVarsKey)
		}
	})

	t.Run("overflow_past_maxMasksPerBucket_still_matches", func(t *testing.T) {
		const total = maxMasksPerBucket + 6
		mocks := make([]*models.Mock, total)
		for i := 0; i < total; i++ {
			field := fmt.Sprintf("f%03d", i)
			body := fmt.Sprintf(`{"id":%d,"%s":"rec-%d"}`, i, field, i)
			mocks[i] = makeJSONOrderMock(fmt.Sprintf("ov-%d", i), body, time.Duration(i+1)*time.Millisecond, map[string][]string{
				"body." + field: nil,
			})
		}
		last := total - 1
		lastField := fmt.Sprintf("f%03d", last)
		call := postCall("application/json", fmt.Sprintf(`{"id":%d,"%s":"live-changed"}`, last, lastField))
		runBothStrictPaths(t, mocks, call, nil, func(t *testing.T, mode string, served *models.Mock) {
			if served == nil || served.Name != fmt.Sprintf("ov-%d", last) {
				t.Fatalf("%s: overflow mock served %v; want ov-%d", mode, served, last)
			}
		})
	})
}

// Random pool parity test under ExactViewVerify=true: mixes plain JSON,
// multiple ReqBodyNoise masks (top-level, nested, array), redacted mocks, and
// non-JSON mocks across both strictIndexed and keyedStrictRead, asserting
// exact agreement with whole-pool linear strictCompare on every call.
func TestMaskedBodyBucket_RandomPoolExactViewVerifyParity(t *testing.T) {
	maskSets := []map[string][]string{
		nil,
		{"body.ts": nil},
		{"body.req": nil},
		{"body.ts": nil, "body.req": nil},
		{"body.nested.x": nil},
		{"body.items[].tag": nil},
		{"body.items[0].tag": nil},
	}
	buildPool := func(seed int64, size int) []*models.Mock {
		rnd := rand.New(rand.NewSource(seed))
		out := make([]*models.Mock, size)
		for i := 0; i < size; i++ {
			path := fmt.Sprintf("/api/v1/p%d", rnd.Intn(3))
			id := rnd.Intn(12)
			ts := fmt.Sprintf("ts-%d", rnd.Intn(4))
			rq := fmt.Sprintf("rq-%d", rnd.Intn(4))
			nx := rnd.Intn(4)
			t0 := fmt.Sprintf("t0-%d", rnd.Intn(3))
			t1 := fmt.Sprintf("t1-%d", rnd.Intn(3))
			body := fmt.Sprintf(`{"id":%d,"ts":%q,"req":%q,"nested":{"x":%d,"k":1},"items":[{"tag":%q,"v":1},{"tag":%q,"v":2}]}`, id, ts, rq, nx, t0, t1)
			m := httpMock("m-"+strconv.Itoa(i), "POST", path)
			m.Spec.HTTPReq.Header = map[string]string{"Host": strictIxHost, "Content-Type": "application/json"}
			m.Spec.HTTPReq.Body = body
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.Spec.ReqBodyNoise = maskSets[rnd.Intn(len(maskSets))]
			if rnd.Intn(15) == 0 {
				m.Noise = []string{`^` + ts + `$`}
			}
			answered(m, time.Duration(i)*time.Millisecond, 200, `{"i":`+strconv.Itoa(i)+`}`)
			out[i] = m
		}
		return out
	}

	const seed = 42
	pool1 := buildPool(seed, 200)
	pool2 := buildPool(seed, 200)
	pool3 := buildPool(seed, 200)

	ixH := verifyOf(newHTTP(), true)
	keyedH := verifyOf(newHTTP(), true)
	readH := verifyOf(newHTTP(), false)

	ixDb := &exactGenDb{newOwnGenDb(nil, pool1)}
	keyedDb := newNoSourcesKeyedDb(nil, pool2)
	keyedDb.updateUnFilteredReturn = true
	readDb := &exactGenDb{newOwnGenDb(nil, pool3)}

	rnd := rand.New(rand.NewSource(seed * 13))
	for c := 0; c < 150; c++ {
		path := fmt.Sprintf("/api/v1/p%d", rnd.Intn(3))
		body := fmt.Sprintf(`{"items":[{"v":1,"tag":"t0-%d"},{"v":2,"tag":"t1-%d"}],"nested":{"k":1,"x":%d},"req":"rq-%d","ts":"ts-%d","id":%d}`,
			rnd.Intn(4), rnd.Intn(4), rnd.Intn(5), rnd.Intn(5), rnd.Intn(5), rnd.Intn(14))
		hd := http.Header{"Host": {strictIxHost}, "Content-Type": {"application/json"}}
		makeCall := func() *req {
			return &req{method: "POST", url: &url.URL{Path: path}, header: hd, body: []byte(body)}
		}
		gotIx := strictMatchOf(t, ixH, makeCall(), ixDb, ixDb, nil)
		gotKeyed := strictMatchOf(t, keyedH, makeCall(), keyedDb, nil, nil)
		want := strictMatchOf(t, readH, makeCall(), readDb, nil, nil)
		nameOf := func(m *models.Mock) string {
			if m == nil {
				return ""
			}
			return m.Name
		}
		if nameOf(gotIx) != nameOf(want) {
			t.Fatalf("call %d %s: strictIndexed=%q, read=%q", c, path, nameOf(gotIx), nameOf(want))
		}
		if nameOf(gotKeyed) != nameOf(want) {
			t.Fatalf("call %d %s: keyedStrictRead=%q, read=%q", c, path, nameOf(gotKeyed), nameOf(want))
		}
	}
	if !ixH.strictIx.has {
		t.Fatal("strictIndexed did not build index")
	}
}
