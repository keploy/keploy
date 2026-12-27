package fastpathtest

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// fakeTB captures Fatalf/Errorf calls without failing the outer test, letting
// self-tests assert that Compare catches injected fast-path bugs and shrinks
// them to the smallest counterexample.
type fakeTB struct {
	testing.TB
	failed bool
	msg    string
}

func (f *fakeTB) Helper() {}

func (f *fakeTB) Logf(_ string, _ ...any) {}

func (f *fakeTB) Fatalf(format string, args ...any) {
	f.failed = true
	f.msg = fmt.Sprintf(format, args...)
}

func (f *fakeTB) Errorf(format string, args ...any) {
	f.failed = true
	f.msg = fmt.Sprintf(format, args...)
}

type sampleRec struct {
	name      string
	used      bool
	group     int
	owner     Phase
	testID    string
	rawJSON   string
	canonJSON string
	fields    []KV
}

type sampleCall struct {
	phase     Phase
	testID    string
	group     int
	rawJSON   string
	canonJSON string
	fields    []KV
}

func canonicalJSON(fields []KV) string {
	raw := FieldsJSON(fields)
	var v any
	_ = json.Unmarshal(raw, &v)
	b, _ := json.Marshal(v)
	return string(b)
}

func newSampleGenerator() Generator[*sampleRec, sampleCall] {
	return GeneratorFunc[*sampleRec, sampleCall]{
		Record: func(spec RecordSpec) *sampleRec {
			return &sampleRec{
				name:      spec.Name,
				used:      spec.Used,
				group:     spec.Group,
				owner:     spec.Owner,
				testID:    spec.TestID,
				rawJSON:   string(FieldsJSON(spec.Fields)),
				canonJSON: canonicalJSON(spec.Fields),
				fields:    cloneKVs(spec.Fields),
			}
		},
		Call: func(spec CallSpec) sampleCall {
			return sampleCall{
				phase:     spec.Phase,
				testID:    spec.TestID,
				group:     spec.Group,
				rawJSON:   string(FieldsJSON(spec.Fields)),
				canonJSON: canonicalJSON(spec.Fields),
				fields:    cloneKVs(spec.Fields),
			}
		},
	}
}

// referenceMatcher is a clean full-path matcher: prefers unused exact canonical
// JSON matches within the same group; outside a test (start / between_tests)
// falls back to the last used exact match; marks matched recordings used.
func referenceMatcher(recs []*sampleRec) Runner[sampleCall] {
	return RunnerFunc[sampleCall](func(phase Phase, _ string, call sampleCall) Outcome {
		var fallbackUsed *sampleRec
		for _, r := range recs {
			if r.group != call.group || r.canonJSON != call.canonJSON {
				continue
			}
			if !r.used {
				r.used = true
				return Outcome{Name: r.name, Refused: false, MarkedUsed: []string{r.name}}
			}
			if phase == PhaseStart || phase == PhaseBetweenTests {
				fallbackUsed = r
			}
		}
		if fallbackUsed != nil {
			return Outcome{Name: fallbackUsed.name, Refused: false}
		}
		return Outcome{Refused: true}
	})
}

// indexedMatcher is an equivalent fast-path matcher that indexes recordings by
// (group, canonJSON) once per set and matches referenceMatcher identically.
func indexedMatcher(recs []*sampleRec) Runner[sampleCall] {
	type key struct {
		group int
		canon string
	}
	byKey := make(map[key][]*sampleRec, len(recs))
	for _, r := range recs {
		k := key{group: r.group, canon: r.canonJSON}
		byKey[k] = append(byKey[k], r)
	}
	return RunnerFunc[sampleCall](func(phase Phase, _ string, call sampleCall) Outcome {
		bucket := byKey[key{group: call.group, canon: call.canonJSON}]
		var fallbackUsed *sampleRec
		for _, r := range bucket {
			if !r.used {
				r.used = true
				return Outcome{Name: r.name, Refused: false, MarkedUsed: []string{r.name}}
			}
			if phase == PhaseStart || phase == PhaseBetweenTests {
				fallbackUsed = r
			}
		}
		if fallbackUsed != nil {
			return Outcome{Name: fallbackUsed.name, Refused: false}
		}
		return Outcome{Refused: true}
	})
}

func TestCompare_EquivalentFastAndFullPassAll20000Calls(t *testing.T) {
	seenSizes := map[int]bool{}
	seenPhases := map[Phase]bool{}
	seenKinds := map[ValueKind]bool{}
	totalCalls := 0

	gen := newSampleGenerator()
	wrappedGen := GeneratorFunc[*sampleRec, sampleCall]{
		Record: func(spec RecordSpec) *sampleRec {
			for _, kv := range spec.Fields {
				seenKinds[kv.Value.Kind] = true
			}
			return gen.BuildRecord(spec)
		},
		Call: func(spec CallSpec) sampleCall {
			return gen.BuildCall(spec)
		},
	}

	fast := func(recs []*sampleRec) Runner[sampleCall] {
		seenSizes[len(recs)] = true
		r := indexedMatcher(recs)
		return RunnerFunc[sampleCall](func(phase Phase, testID string, call sampleCall) Outcome {
			seenPhases[phase] = true
			totalCalls++
			return r.Match(phase, testID, call)
		})
	}

	Compare(t, fast, referenceMatcher, wrappedGen)

	for _, sz := range DefaultSizes {
		if !seenSizes[sz] {
			t.Errorf("Compare did not exercise size %d", sz)
		}
	}
	for _, ph := range AllPhases {
		if !seenPhases[ph] {
			t.Errorf("Compare did not exercise phase %s", ph)
		}
	}
	for _, vk := range AllValueKinds {
		if !seenKinds[vk] {
			t.Errorf("Compare did not generate value kind %s", vk)
		}
	}
	if totalCalls != DefaultTotalCalls {
		t.Errorf("totalCalls = %d, want %d", totalCalls, DefaultTotalCalls)
	}
}

func TestCompare_CatchesAndShrinksInjectedDivergences(t *testing.T) {
	gen := newSampleGenerator()

	t.Run("null_vs_text_confusion_shrinks_to_1_record_1_call", func(t *testing.T) {
		buggyFast := func(recs []*sampleRec) Runner[sampleCall] {
			full := referenceMatcher(recs)
			return RunnerFunc[sampleCall](func(phase Phase, testID string, call sampleCall) Outcome {
				// Bug: fast path stringifies null as "null" and matches text "null".
				if len(call.fields) > 0 && call.fields[0].Value.Kind == ValueNull {
					for _, r := range recs {
						if r.group == call.group && len(r.fields) > 0 && r.fields[0].Value.Kind == ValueText && r.fields[0].Value.Text == "null" {
							return Outcome{Name: r.name, Refused: false, MarkedUsed: []string{r.name}}
						}
					}
				}
				return full.Match(phase, testID, call)
			})
		}

		ft := &fakeTB{TB: t}
		CompareWithOptions(ft, buggyFast, referenceMatcher, gen, Options{
			Sizes:      []int{64, 300},
			TotalCalls: 4000,
		})
		if !ft.failed {
			t.Fatal("Compare did not catch null-vs-text divergence")
		}
		if !strings.Contains(ft.msg, "shrunk=(records=1 calls=1)") {
			t.Fatalf("expected counterexample shrunk to 1 record and 1 call, got:\n%s", ft.msg)
		}
	})

	t.Run("uuid_without_dashes_confusion_shrinks_to_1_record_1_call", func(t *testing.T) {
		buggyFast := func(recs []*sampleRec) Runner[sampleCall] {
			full := referenceMatcher(recs)
			return RunnerFunc[sampleCall](func(phase Phase, testID string, call sampleCall) Outcome {
				// Bug: fast path strips hyphens from UUIDs before lookup.
				strippedCall := strings.ReplaceAll(call.canonJSON, "-", "")
				for _, r := range recs {
					if r.group == call.group && r.canonJSON != call.canonJSON && strings.ReplaceAll(r.canonJSON, "-", "") == strippedCall {
						return Outcome{Name: r.name, Refused: false, MarkedUsed: []string{r.name}}
					}
				}
				return full.Match(phase, testID, call)
			})
		}

		ft := &fakeTB{TB: t}
		CompareWithOptions(ft, buggyFast, referenceMatcher, gen, Options{
			Sizes:      []int{64},
			TotalCalls: 2000,
		})
		if !ft.failed {
			t.Fatal("Compare did not catch dashed-vs-undashed UUID divergence")
		}
		if !strings.Contains(ft.msg, "shrunk=(records=1 calls=1)") {
			t.Fatalf("expected counterexample shrunk to 1 record and 1 call, got:\n%s", ft.msg)
		}
	})

	t.Run("nested_map_key_order_divergence_shrinks_to_1_record_1_call", func(t *testing.T) {
		buggyFast := func(recs []*sampleRec) Runner[sampleCall] {
			// Bug: fast path compares raw serialized JSON bytes instead of
			// key-order-independent canonical JSON.
			return RunnerFunc[sampleCall](func(phase Phase, _ string, call sampleCall) Outcome {
				for _, r := range recs {
					if r.group == call.group && r.rawJSON == call.rawJSON && !r.used {
						r.used = true
						return Outcome{Name: r.name, Refused: false, MarkedUsed: []string{r.name}}
					}
				}
				return Outcome{Refused: true}
			})
		}

		ft := &fakeTB{TB: t}
		CompareWithOptions(ft, buggyFast, referenceMatcher, gen, Options{
			Sizes:       []int{2, 64},
			UsageStates: []UsageState{UsageUnused},
			Phases:      []Phase{PhaseInsideTest},
			TotalCalls:  1000,
		})
		if !ft.failed {
			t.Fatal("Compare did not catch nested map key-order divergence")
		}
		if !strings.Contains(ft.msg, "shrunk=(records=1 calls=1)") {
			t.Fatalf("expected counterexample shrunk to 1 record and 1 call, got:\n%s", ft.msg)
		}
	})

	t.Run("stop_after_first_64_chunk_caught_at_size_65", func(t *testing.T) {
		buggyFast := func(recs []*sampleRec) Runner[sampleCall] {
			limit := len(recs)
			if limit > 64 {
				limit = 64
			}
			// Bug: fast path only indexes the first 64 recordings.
			return indexedMatcher(recs[:limit])
		}

		ft := &fakeTB{TB: t}
		CompareWithOptions(ft, buggyFast, referenceMatcher, gen, Options{
			Sizes:       []int{1, 2, 64, 65},
			UsageStates: []UsageState{UsageUnused},
			Phases:      []Phase{PhaseInsideTest},
			TotalCalls:  2000,
		})
		if !ft.failed {
			t.Fatal("Compare did not catch stop-after-64-chunk bug")
		}
		if !strings.Contains(ft.msg, "size=65") {
			t.Fatalf("expected failure at size=65, got:\n%s", ft.msg)
		}
		if !strings.Contains(ft.msg, "shrunk=(records=65 calls=1)") && !strings.Contains(ft.msg, "shrunk=(records=65 calls=2)") {
			t.Fatalf("expected minimal 65-record (1- or 2-call) witness, got:\n%s", ft.msg)
		}
	})

	t.Run("used_recording_order_and_marked_used_mismatch", func(t *testing.T) {
		buggyFast := func(recs []*sampleRec) Runner[sampleCall] {
			// Bug: takes the first matching recording even if it is already used,
			// instead of preferring an unused recording.
			return RunnerFunc[sampleCall](func(phase Phase, _ string, call sampleCall) Outcome {
				for _, r := range recs {
					if r.group == call.group && r.canonJSON == call.canonJSON {
						if r.used {
							return Outcome{Name: r.name, Refused: false}
						}
						r.used = true
						return Outcome{Name: r.name, Refused: false, MarkedUsed: []string{r.name}}
					}
				}
				return Outcome{Refused: true}
			})
		}

		ft := &fakeTB{TB: t}
		CompareWithOptions(ft, buggyFast, referenceMatcher, gen, Options{
			Sizes:       []int{64},
			UsageStates: []UsageState{UsageHalfUsed},
			Phases:      []Phase{PhaseBetweenTests},
			TotalCalls:  1000,
		})
		if !ft.failed {
			t.Fatal("Compare did not catch used-vs-unused ordering divergence")
		}
		if !strings.Contains(ft.msg, "marked_used mismatch") && !strings.Contains(ft.msg, "name mismatch") {
			t.Fatalf("expected name or marked_used mismatch, got:\n%s", ft.msg)
		}
		if !strings.Contains(ft.msg, "calls=1)") {
			t.Fatalf("expected 1-call shrunk witness, got:\n%s", ft.msg)
		}
	})

	t.Run("phase_specific_refusal_and_stateful_two_call_shrink", func(t *testing.T) {
		buggyFast := func(recs []*sampleRec) Runner[sampleCall] {
			// Bug: in PhaseNextTestOpen, forgets to mark a matched recording used,
			// so a repeated call matches it a second time instead of refusing.
			return RunnerFunc[sampleCall](func(phase Phase, _ string, call sampleCall) Outcome {
				for _, r := range recs {
					if r.group == call.group && r.canonJSON == call.canonJSON && !r.used {
						if phase != PhaseNextTestOpen {
							r.used = true
							return Outcome{Name: r.name, Refused: false, MarkedUsed: []string{r.name}}
						}
						return Outcome{Name: r.name, Refused: false, MarkedUsed: []string{r.name}}
					}
				}
				return Outcome{Refused: true}
			})
		}

		ft := &fakeTB{TB: t}
		CompareWithOptions(ft, buggyFast, referenceMatcher, gen, Options{
			Sizes:       []int{64},
			UsageStates: []UsageState{UsageUnused},
			Phases:      []Phase{PhaseNextTestOpen},
			TotalCalls:  2000,
		})
		if !ft.failed {
			t.Fatal("Compare did not catch stateful PhaseNextTestOpen bug")
		}
		if !strings.Contains(ft.msg, "shrunk=(records=1 calls=2)") {
			t.Fatalf("expected 1-record 2-call shrunk witness, got:\n%s", ft.msg)
		}
	})

	t.Run("stale_refusal_cache_across_phase_change_caught_and_shrunk", func(t *testing.T) {
		// Full path refuses in PhaseStart and serves in PhaseInsideTest.
		phaseAwareFull := func(recs []*sampleRec) Runner[sampleCall] {
			return RunnerFunc[sampleCall](func(phase Phase, _ string, call sampleCall) Outcome {
				if phase == PhaseStart {
					return Outcome{Refused: true}
				}
				for _, r := range recs {
					if r.group == call.group && r.canonJSON == call.canonJSON && !r.used {
						r.used = true
						return Outcome{Name: r.name, Refused: false, MarkedUsed: []string{r.name}}
					}
				}
				return Outcome{Refused: true}
			})
		}
		// Buggy fast path caches a refusal from PhaseStart and keeps refusing
		// the same call even after PhaseInsideTest opens.
		staleFast := func(recs []*sampleRec) Runner[sampleCall] {
			cachedMiss := make(map[string]bool)
			return RunnerFunc[sampleCall](func(phase Phase, _ string, call sampleCall) Outcome {
				key := fmt.Sprintf("%d|%s", call.group, call.canonJSON)
				if cachedMiss[key] {
					return Outcome{Refused: true}
				}
				if phase == PhaseStart {
					cachedMiss[key] = true
					return Outcome{Refused: true}
				}
				for _, r := range recs {
					if r.group == call.group && r.canonJSON == call.canonJSON && !r.used {
						r.used = true
						return Outcome{Name: r.name, Refused: false, MarkedUsed: []string{r.name}}
					}
				}
				return Outcome{Refused: true}
			})
		}

		ft := &fakeTB{TB: t}
		CompareWithOptions(ft, staleFast, phaseAwareFull, gen, Options{
			Sizes:       []int{2},
			UsageStates: []UsageState{UsageUnused},
			Phases:      AllPhases,
			TotalCalls:  400,
		})
		if !ft.failed {
			t.Fatal("Compare did not catch stale refusal cached across phase transition")
		}
		if !strings.Contains(ft.msg, "shrunk=(records=1 calls=2)") {
			t.Fatalf("expected 1-record 2-call cross-phase witness, got:\n%s", ft.msg)
		}
	})

	t.Run("vacuous_all_refused_comparison_fails_loudly", func(t *testing.T) {
		alwaysRefuse := func(_ []*sampleRec) Runner[sampleCall] {
			return RunnerFunc[sampleCall](func(_ Phase, _ string, _ sampleCall) Outcome {
				return Outcome{Refused: true}
			})
		}
		ft := &fakeTB{TB: t}
		CompareWithOptions(ft, alwaysRefuse, alwaysRefuse, gen, Options{
			Sizes:       []int{2},
			UsageStates: []UsageState{UsageUnused},
			Phases:      []Phase{PhaseInsideTest},
			TotalCalls:  40,
		})
		if !ft.failed || !strings.Contains(ft.msg, "vacuous comparison") {
			t.Fatalf("expected vacuous comparison failure when all calls refused, got failed=%v msg=%q", ft.failed, ft.msg)
		}
	})
}

func TestValueReorderMapPreservesLogicalEquality(t *testing.T) {
	v := Value{
		Kind: ValueNestedMapReorder,
		Map: []KV{
			{Key: "a", Value: Value{Kind: ValueNumber, Int: 1, Number: 1, IsInt: true}},
			{Key: "b", Value: Value{
				Kind: ValueNestedMapReorder,
				Map: []KV{
					{Key: "x", Value: Value{Kind: ValueText, Text: "one"}},
					{Key: "y", Value: Value{Kind: ValueNull}},
				},
			}},
		},
	}
	reordered := v.ReorderMap(nil)
	if string(v.JSON()) == string(reordered.JSON()) {
		t.Fatalf("expected different JSON key order, both were %s", string(v.JSON()))
	}
	if !reflect.DeepEqual(v.Any(), reordered.Any()) {
		t.Fatalf("reordered map changed logical value: %#v vs %#v", v.Any(), reordered.Any())
	}
}
