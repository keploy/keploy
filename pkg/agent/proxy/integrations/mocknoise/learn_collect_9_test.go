package mocknoise

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestCollectForLearn_R5 locks in all 5 [S] findings from
// mirror prior revision and the three plain rules in (a)-(c):
//   - S1 (rule a): no proof from empty/whitespace Mock.Noise with keployPIINoise,
//     and no proof from keployRedaction with insufficient or unanchored Noise.
//   - S2 (rule a): masked place inside an unsplit value forces complete=false
//     even when !isMyShape || shapeKey == "" or the recording belongs to another
//     shape in the same set.
//   - S3 (rule b): identical [Start, End] windows with empty CurrentTestCase,
//     missing test name in recording, or edge placement must fail closed
//     (complete=false).
//   - S4 (rule a): wildcard child masks under array parent paths
//     (body.items[].blob vs body.items.blob.* and body.items[0].blob vs
//     body.items.blob.*) must fail closed (complete=false).
//   - S5 (rule c): no parsed mutable *JSONBody shared across callers (concurrent
//     MatchLive race-free) and json.Number bytes charged to MaxTotalBytes.
func TestCollectForLearn_R5(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	schedSingle := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
	})

	t.Run("S1_EmptyNoiseAndUnproofedRedaction_NoProof", func(t *testing.T) {
		cases := []struct {
			name   string
			body   string
			meta   map[string]string
			noise  []string
			leaked string
		}{
			{
				name: "keployPIINoise_nil_noise",
				body: `{"email":"fake@example.com","cust":"cust-1"}`,
				meta: map[string]string{
					"keployPII":          "v1:k",
					PIIFieldsMetadataKey: "email: body.email",
					PIINoiseMetadataKey:  "v1",
				},
				noise:  nil,
				leaked: "fake@example.com",
			},
			{
				name: "keployPIINoise_whitespace_noise",
				body: `{"email":"fake-ws@example.com","cust":"cust-1"}`,
				meta: map[string]string{
					"keployPII":          "v1:k",
					PIIFieldsMetadataKey: "email: body.email",
					PIINoiseMetadataKey:  "v1",
				},
				noise:  []string{"   "},
				leaked: "fake-ws@example.com",
			},
			{
				name: "keployPIINoise_truncated_empty_noise",
				body: `{"email":"fake-trunc@example.com","cust":"cust-1"}`,
				meta: map[string]string{
					"keployPII":          "v1:k",
					PIIFieldsMetadataKey: "email: body.email, and more",
					PIINoiseMetadataKey:  "v1",
				},
				noise:  nil,
				leaked: "fake-trunc@example.com",
			},
			{
				name: "keployPIINoise_bare_kind_empty_noise",
				body: `{"phone":"555-0199","cust":"cust-1"}`,
				meta: map[string]string{
					"keployPII":          "v1:k",
					PIIFieldsMetadataKey: "phone: zookeeper",
					PIINoiseMetadataKey:  "v1",
				},
				noise:  nil,
				leaked: "555-0199",
			},
			{
				name: "keployRedaction_missing_secret_noise",
				body: `{"phone":"555-0100","secret":"sk-fake-1","customer":"cust-1"}`,
				meta: map[string]string{
					"keployPII":          "v1:k",
					PIIFieldsMetadataKey: "phone: body.phone",
					PIINoiseMetadataKey:  "v1",
					"keployRedaction":    "v1",
				},
				noise:  []string{"^555-0100$"},
				leaked: "sk-fake-1",
			},
			{
				name: "keployRedaction_unanchored_noise",
				body: `{"phone":"555-0100","secret":"sk-fake-2","customer":"cust-1"}`,
				meta: map[string]string{
					"keployPII":          "v1:k",
					PIIFieldsMetadataKey: "phone: body.phone",
					PIINoiseMetadataKey:  "v1",
					"keployRedaction":    "v1",
				},
				noise:  []string{"tok_.*"},
				leaked: "sk-fake-2",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m := makeCollectTestMock("m-"+tc.name, tc.body, t0.Add(12*time.Second), models.LifetimePerTest)
				meta := map[string]string{"test_case": "t1"}
				for k, v := range tc.meta {
					meta[k] = v
				}
				m.Spec.Metadata = meta
				m.Noise = tc.noise

				recs, known, ok := CollectForLearnWithKnown(LearnCollectRequest{
					Kind:            models.HTTP,
					Scope:           ScopeOpenTest,
					ShapeKey:        "POST:/items",
					WindowSchedule:  schedSingle,
					CurrentTestCase: "t1",
					CurrentStart:    t0.Add(10 * time.Second),
					CurrentEnd:      t0.Add(20 * time.Second),
					FirstTestStart:  t0.Add(10 * time.Second),
					Source:          sliceCollectSource([]*models.Mock{m}, true, nil),
					ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
					Fields:          simpleJSONCollectFields,
				})
				if ok || len(recs) != 0 {
					t.Fatalf("S1 %s: must fail closed (complete=false), got ok=%v len=%d", tc.name, ok, len(recs))
				}
				if k, comp := known("other", tc.leaked); k || comp {
					t.Fatalf("S1 %s: masked/redacted value %q must not be indexed as complete; got k=%v comp=%v", tc.name, tc.leaked, k, comp)
				}
			})
		}
	})

	t.Run("S2_MaskedInsideOnNonMatchingOrOtherShape_FailsClosed", func(t *testing.T) {
		b64 := "base64:" + base64.StdEncoding.EncodeToString([]byte(`{"email":"alice@fake.example"}`))

		t.Run("non_matching_shape_with_masked_inside", func(t *testing.T) {
			mMine := makeCollectTestMock("m-mine", `{"k":"clear-1"}`, t0.Add(12*time.Second), models.LifetimePerTest)
			mMine.Spec.Metadata = map[string]string{"test_case": "t1"}
			mNonMatch := makeCollectTestMock("m-nonmatch", `{"blob":"`+b64+`"}`, t0.Add(13*time.Second), models.LifetimePerTest)
			mNonMatch.Spec.Metadata = map[string]string{"test_case": "t1"}
			mNonMatch.Spec.ReqBodyNoise = map[string][]string{"body.blob.email": {}}

			recs, known, ok := CollectForLearnWithKnown(LearnCollectRequest{
				Kind:            models.HTTP,
				Scope:           ScopeOpenTest,
				ShapeKey:        "POST:/items",
				WindowSchedule:  schedSingle,
				CurrentTestCase: "t1",
				CurrentStart:    t0.Add(10 * time.Second),
				CurrentEnd:      t0.Add(20 * time.Second),
				FirstTestStart:  t0.Add(10 * time.Second),
				Source:          sliceCollectSource([]*models.Mock{mMine, mNonMatch}, true, nil),
				ShapeOf: func(m *models.Mock) (string, bool) {
					if m.Name == "m-mine" {
						return "POST:/items", true
					}
					return "", false
				},
				Fields: simpleJSONCollectFields,
			})
			if ok || len(recs) != 0 {
				t.Fatalf("S2 non-matching shape with masked-inside unsplit value must force complete=false; got ok=%v len=%d", ok, len(recs))
			}
			if _, comp := known("m-mine", b64); comp {
				t.Fatalf("S2 non-matching shape: KnownInOther must report complete=false")
			}
		})

		t.Run("other_shape_in_same_set_with_masked_inside", func(t *testing.T) {
			mShapeA := makeCollectTestMock("m-shape-a", `{"k":"clear-a"}`, t0.Add(12*time.Second), models.LifetimePerTest)
			mShapeA.Spec.Metadata = map[string]string{"test_case": "t1"}
			mShapeB := makeCollectTestMock("m-shape-b", `{"blob":"`+b64+`"}`, t0.Add(13*time.Second), models.LifetimePerTest)
			mShapeB.Spec.Metadata = map[string]string{"test_case": "t1", PIIFieldsMetadataKey: "email: body.blob.email"}

			recs, known, ok := CollectForLearnWithKnown(LearnCollectRequest{
				Kind:            models.HTTP,
				Scope:           ScopeOpenTest,
				ShapeKey:        "POST:/items",
				WindowSchedule:  schedSingle,
				CurrentTestCase: "t1",
				CurrentStart:    t0.Add(10 * time.Second),
				CurrentEnd:      t0.Add(20 * time.Second),
				FirstTestStart:  t0.Add(10 * time.Second),
				Source:          sliceCollectSource([]*models.Mock{mShapeA, mShapeB}, true, nil),
				ShapeOf: func(m *models.Mock) (string, bool) {
					if m.Name == "m-shape-a" {
						return "POST:/items", true
					}
					return "POST:/other", true
				},
				Fields: simpleJSONCollectFields,
			})
			if ok || len(recs) != 0 {
				t.Fatalf("S2 other shape in same set with masked-inside unsplit value must force complete=false; got ok=%v len=%d", ok, len(recs))
			}
			if _, comp := known("m-shape-a", b64); comp {
				t.Fatalf("S2 other shape in same set: KnownInOther must report complete=false")
			}
		})
	})

	t.Run("S3_IdenticalWindowOrEdgeOrNoName_FailsClosed", func(t *testing.T) {
		schedIdentical := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "t1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
			{TestCase: "t2", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		})

		t.Run("identical_start_end_empty_CurrentTestCase_edge_mock", func(t *testing.T) {
			mEdge := makeCollectTestMock("m-edge-t1", `{"k":"t1"}`, t0.Add(20*time.Second+50*time.Microsecond), models.LifetimePerTest)
			mEdge.Spec.ResTimestampMock = t0.Add(20*time.Second + 60*time.Microsecond)
			mEdge.TestModeInfo.LifetimeDerived = true

			recs, ok := CollectForLearn(LearnCollectRequest{
				Kind:           models.HTTP,
				Scope:          ScopeOpenTest,
				ShapeKey:       "POST:/items",
				WindowSchedule: schedIdentical,
				CurrentStart:   t0.Add(10 * time.Second),
				CurrentEnd:     t0.Add(20 * time.Second),
				FirstTestStart: t0.Add(10 * time.Second),
				Source:         sliceCollectSource([]*models.Mock{mEdge}, true, nil),
				ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
				Fields:         simpleJSONCollectFields,
			})
			if ok || len(recs) != 0 {
				t.Fatalf("S3 identical [Start,End] with empty CurrentTestCase and edge mock must fail closed (complete=false); got ok=%v recs=%+v", ok, recs)
			}
		})

		t.Run("identical_start_end_recording_without_test_name", func(t *testing.T) {
			mNoName := makeCollectTestMock("m-noname", `{"k":"ambig"}`, t0.Add(15*time.Second), models.LifetimePerTest)
			mNoName.TestModeInfo.LifetimeDerived = true

			recs, ok := CollectForLearn(LearnCollectRequest{
				Kind:            models.HTTP,
				Scope:           ScopeOpenTest,
				ShapeKey:        "POST:/items",
				WindowSchedule:  schedIdentical,
				CurrentTestCase: "t2",
				CurrentStart:    t0.Add(10 * time.Second),
				CurrentEnd:      t0.Add(20 * time.Second),
				FirstTestStart:  t0.Add(10 * time.Second),
				Source:          sliceCollectSource([]*models.Mock{mNoName}, true, nil),
				ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
				Fields:          simpleJSONCollectFields,
			})
			if ok || len(recs) != 0 {
				t.Fatalf("S3 identical [Start,End] recording without test name must fail closed (complete=false); got ok=%v recs=%+v", ok, recs)
			}
		})
	})

	t.Run("S4_WildcardChildUnderArrayParent_FailsClosed", func(t *testing.T) {
		b64 := "base64:" + base64.StdEncoding.EncodeToString([]byte(`{"email":"alice@fake.example"}`))
		cases := []struct {
			name         string
			emitPath     string
			reqBodyNoise map[string][]string
			piiMeta      map[string]string
			noise        []string
		}{
			{
				name:         "array_bracket_parent_vs_star_child_reqbodynoise",
				emitPath:     "body.items[].blob",
				reqBodyNoise: map[string][]string{"body.items.blob.*": {}},
			},
			{
				name:     "array_bracket_parent_vs_star_child_pii",
				emitPath: "body.items[].blob",
				piiMeta: map[string]string{
					PIIFieldsMetadataKey: "email: body.items.blob.*",
					PIINoiseMetadataKey:  "v1",
				},
				noise: []string{"^alice@fake.example$"},
			},
			{
				name:         "indexed_array_parent_vs_star_child_reqbodynoise",
				emitPath:     "body.items[0].blob",
				reqBodyNoise: map[string][]string{"body.items.blob.*": {}},
			},
			{
				name:         "array_bracket_parent_vs_bracket_child_reqbodynoise",
				emitPath:     "body.items[].blob",
				reqBodyNoise: map[string][]string{"body.items.blob[]": {}},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m := makeCollectTestMock("m-"+tc.name, `{"items":[{"blob":"`+b64+`"}]}`, t0.Add(12*time.Second), models.LifetimePerTest)
				m.Spec.ReqBodyNoise = tc.reqBodyNoise
				meta := map[string]string{"test_case": "t1"}
				for k, v := range tc.piiMeta {
					meta[k] = v
				}
				m.Spec.Metadata = meta
				m.Noise = tc.noise

				recs, _, ok := CollectForLearnWithKnown(LearnCollectRequest{
					Kind:            models.HTTP,
					Scope:           ScopeOpenTest,
					ShapeKey:        "POST:/items",
					WindowSchedule:  schedSingle,
					CurrentTestCase: "t1",
					CurrentStart:    t0.Add(10 * time.Second),
					CurrentEnd:      t0.Add(20 * time.Second),
					FirstTestStart:  t0.Add(10 * time.Second),
					Source:          sliceCollectSource([]*models.Mock{m}, true, nil),
					ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
					Fields: func(_ *models.Mock, emit func(path, val string)) ([]byte, *JSONBody, bool, bool) {
						emit(tc.emitPath, b64)
						return []byte(`{"items":[{"blob":"opaque"}]}`), nil, false, true
					},
				})
				if ok || len(recs) != 0 {
					t.Fatalf("S4 %s: wildcard child mask under unsplit %q must force complete=false; got ok=%v len=%d", tc.name, tc.emitPath, ok, len(recs))
				}
			})
		}
	})

	t.Run("S5_CachedJSONBody_NoSharedParsedState_And_JSONNumberBudget", func(t *testing.T) {
		t.Run("no_shared_mutable_JSONBody_across_callers", func(t *testing.T) {
			raw := []byte(`{"k":"val-1","nested":{"a":1,"b":2}}`)
			m := makeCollectTestMock("m-jb-share", string(raw), t0.Add(12*time.Second), models.LifetimePerTest)
			m.Spec.Metadata = map[string]string{"test_case": "t1"}
			cache := NewLearnCollectCache()

			var ptrs []*JSONBody
			var mu sync.Mutex
			req := LearnCollectRequest{
				Cache:           cache,
				SetGen:          95,
				Kind:            models.HTTP,
				Scope:           ScopeOpenTest,
				ShapeKey:        "POST:/items",
				WindowSchedule:  schedSingle,
				CurrentTestCase: "t1",
				CurrentStart:    t0.Add(10 * time.Second),
				CurrentEnd:      t0.Add(20 * time.Second),
				FirstTestStart:  t0.Add(10 * time.Second),
				Source:          sliceCollectSource([]*models.Mock{m}, true, nil),
				ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
				Fields: func(m *models.Mock, emit func(path, val string)) ([]byte, *JSONBody, bool, bool) {
					emit("body.k", "val-1")
					return raw, NewJSONBody(raw), false, true
				},
				MatchLive: func(_ *models.Mock, _ []byte, recJSON *JSONBody) (bool, bool, map[string]string) {
					if recJSON != nil {
						_, _ = recJSON.decodedValue()
					}
					mu.Lock()
					ptrs = append(ptrs, recJSON)
					mu.Unlock()
					return false, false, nil
				},
			}

			if _, ok := CollectForLearn(req); !ok {
				t.Fatalf("S5a: first call unexpectedly failed")
			}
			if _, ok := CollectForLearn(req); !ok {
				t.Fatalf("S5a: second call unexpectedly failed")
			}
			if len(ptrs) == 2 && ptrs[0] != nil && ptrs[1] != nil && ptrs[0] == ptrs[1] {
				t.Fatalf("S5a: cached mutable *JSONBody pointer %p was shared across callers (violates (c))", ptrs[0])
			}
		})

		t.Run("concurrent_MatchLive_JSONBody_race_free", func(t *testing.T) {
			raw := []byte(`{"k":"val-race","nested":{"x":"y"}}`)
			m := makeCollectTestMock("m-jb-race", string(raw), t0.Add(12*time.Second), models.LifetimePerTest)
			m.Spec.Metadata = map[string]string{"test_case": "t1"}
			cache := NewLearnCollectCache()

			const callers = 16
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(callers)
			for i := 0; i < callers; i++ {
				go func() {
					defer wg.Done()
					<-start
					_, _ = CollectForLearn(LearnCollectRequest{
						Cache:           cache,
						SetGen:          96,
						Kind:            models.HTTP,
						Scope:           ScopeOpenTest,
						ShapeKey:        "POST:/items",
						WindowSchedule:  schedSingle,
						CurrentTestCase: "t1",
						CurrentStart:    t0.Add(10 * time.Second),
						CurrentEnd:      t0.Add(20 * time.Second),
						FirstTestStart:  t0.Add(10 * time.Second),
						Source:          sliceCollectSource([]*models.Mock{m}, true, nil),
						ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
						Fields: func(_ *models.Mock, emit func(path, val string)) ([]byte, *JSONBody, bool, bool) {
							emit("body.k", "val-race")
							return raw, NewJSONBody(raw), false, true
						},
						MatchLive: func(_ *models.Mock, _ []byte, recJSON *JSONBody) (bool, bool, map[string]string) {
							if recJSON != nil {
								_ = recJSON.Raw()
								_, _ = recJSON.decodedValue()
							}
							return false, false, nil
						},
					})
				}()
			}
			close(start)
			wg.Wait()
		})

		t.Run("json_Number_charged_to_unified_budget", func(t *testing.T) {
			m := makeCollectTestMock("m-jb-num", `{"n":1}`, t0.Add(12*time.Second), models.LifetimePerTest)
			m.Spec.Metadata = map[string]string{"test_case": "t1"}
			bigNum := json.Number(strings.Repeat("1", 4096))

			recs, ok := CollectForLearn(LearnCollectRequest{
				Kind:            models.HTTP,
				Scope:           ScopeOpenTest,
				ShapeKey:        "POST:/items",
				WindowSchedule:  schedSingle,
				CurrentTestCase: "t1",
				CurrentStart:    t0.Add(10 * time.Second),
				CurrentEnd:      t0.Add(20 * time.Second),
				FirstTestStart:  t0.Add(10 * time.Second),
				MaxTotalBytes:   2048,
				Source:          sliceCollectSource([]*models.Mock{m}, true, nil),
				ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
				Fields: func(_ *models.Mock, emit func(path, val string)) ([]byte, *JSONBody, bool, bool) {
					emit("body.k", "small")
					jb := NewDecodedJSONBody(map[string]any{"n": bigNum}, nil)
					return nil, jb, false, true
				},
			})
			if ok || len(recs) != 0 {
				t.Fatalf("S5c: 4096B json.Number inside NewDecodedJSONBody must exceed MaxTotalBytes=2048 and return complete=false; got ok=%v len=%d", ok, len(recs))
			}
		})
	})
}
