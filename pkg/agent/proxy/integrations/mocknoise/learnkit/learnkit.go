// Package learnkit provides a shared black-box compliance test kit for
// automatic mock-noise learning across all protocol parsers.
//
// Each parser wires one test calling learnkit.Run(t, adapter) against its real
// matching/serving entry point (backed by mocknoise.LearnServe). Every subtest
// encodes one concrete regression or compliance invariant:
//   - Points a..g (every serving door, guard enforcement, YAML persistence &
//     exact-lookup retention, next-replay learning-off pass, stable-field
//     refusal with field name, cross-customer & masked-place isolation, and
//     protocol transport counters).
//   - Multi-JSON NUL-joined values and multi-element list first-element drift.
//   - Final-gate enforcement on NewIDOnly picks, pause-fallback preservation
//     after learn refusal, fail-closed incomplete shape lists and load errors,
//     protocol envelope identity mismatches, concurrent spent/non-JSON sibling
//     vetoes, valid own-recording retention with learning on, non-poisoning
//     incomplete owner scans, case/whitespace/compact-UUID normalization,
//     compressed-body decoding before guard/rule5, trailing-garbage /
//     concatenated JSON refusal, mixed list state+UUID NewIDOnly refusal,
//     nested-field non-exemption by top-level masked leaf, cross-pause learn
//     isolation, and open-test learn-ended vs background-refusal isolation.
package learnkit

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"gopkg.in/yaml.v3"
)

// Scope identifies the replay phase for one learnkit scenario.
type Scope uint8

const (
	// ScopeOpenTest runs the call inside an active open test window.
	ScopeOpenTest Scope = iota
	// ScopePresentPause runs the call in a pause between tests.
	ScopePresentPause
)

// Placement identifies where a recorded mock belongs relative to the live call.
type Placement uint8

const (
	// PlacementOwnScope marks a recording belonging to the active open test
	// (when Scope == ScopeOpenTest) or the present pause (when Scope ==
	// ScopePresentPause).
	PlacementOwnScope Placement = iota
	// PlacementOtherPause marks a recording from a different pause between tests.
	PlacementOtherPause
	// PlacementOtherTest marks a recording owned by a different test.
	PlacementOtherTest
)

// MockSpec describes one protocol-neutral recorded call to materialize into a
// protocol-native *models.Mock via Adapter.BuildMock.
type MockSpec struct {
	Name            string
	Placement       Placement
	Body            map[string]any
	RawBody         []byte
	IdentityVariant string
	TransportSeq    int
	Compressed      bool
	Used            bool
	Reusable        bool
	Concurrent      bool
	ManualNoise     map[string][]string
	MockNoise       []string
	Metadata        map[string]string
	ResponseTag     string
	// LoadError marks a recorded mock whose payload fails to load; collectors
	// and adapters must mark the shape scan incomplete and refuse learning.
	LoadError bool
}

// LiveSpec describes one live call sent through the parser's real entry point.
type LiveSpec struct {
	Body            map[string]any
	RawBody         []byte
	IdentityVariant string
	TransportSeq    int
	Compressed      bool
}

// BackgroundCallEvent describes one refused or unanswered background call
// arriving inside an open test window prior to a live call. Per spec,
// background refusals and unanswered background calls are exempt and MUST NOT
// switch learning off (TestDirty) for the open test.
type BackgroundCallEvent struct {
	// ShapeKey is the protocol background shape key (may be empty for
	// unanswered or non-path calls whose MismatchReport carries Background=true).
	ShapeKey string
	// Refused is true when the background call was refused (e.g. a background
	// loop querying a never-recorded customer); false when it went unanswered
	// (e.g. reconnect or timeout).
	Refused bool
	// BackgroundHint is true when the call is classified as background
	// (recorded outside tests, startup loop, or declared kind: background rule).
	BackgroundHint bool
}

// Scenario is one complete replay call driven by Run through Adapter.Execute.
type Scenario struct {
	Name             string
	Scope            Scope
	LearningOn       bool
	LearnEnded       bool
	TestDirty        bool
	ListComplete     bool
	CapReached       bool
	OriginIncomplete bool
	ColdWaveID       string
	// SessionID identifies a persistent store/cache instance shared across
	// sequential or concurrent calls in a multi-step scenario.
	SessionID string
	// SetGeneration identifies the active test-set generation on SessionID;
	// advancing SetGeneration models a set change that must empty cached
	// set-wide learning state.
	SetGeneration int
	// CancelCaller instructs Execute to cancel this caller's context before or
	// during the shared cold-wave build; peer callers waiting on the same
	// ColdWaveID must still finish cleanly.
	CancelCaller     bool
	BackgroundEvents []BackgroundCallEvent
	InboundValues    []string
	UserNoise        map[string][]string
	Door             string
	Mocks            []*models.Mock
	Specs            []MockSpec
	Live             LiveSpec
}

// Outcome reports the exact observable result of running Scenario through the
// parser under test.
type Outcome struct {
	Served         bool
	ServedMockName string
	ResponseTag    string
	UpdatedMock    *models.Mock
	LearnedPaths   []string
	Refused        bool
	RefusalText    string
}

// Adapter binds one protocol parser to learnkit.Run.
// Kind, BuildMock, Execute, and Doors are mandatory; leaving any nil or
// returning zero doors fails the test immediately.
type Adapter struct {
	// Kind is the protocol models.Kind under test.
	Kind models.Kind

	// BuildMock materializes one protocol-native *models.Mock from spec.
	// It must copy spec.Metadata, spec.ManualNoise (into Spec.ReqBodyNoise),
	// spec.MockNoise (into Noise), and encode spec.Body (or spec.RawBody when
	// non-empty) in the parser's real wire format.
	BuildMock func(t *testing.T, spec MockSpec) *models.Mock

	// Execute runs one live call through the parser's real match/serve entry
	// point using sc.Mocks (which may have been YAML-round-tripped by Run).
	Execute func(t *testing.T, sc Scenario) Outcome

	// Doors returns every serving door name that can learn noise for this
	// parser (Point a). Must return at least one door name.
	Doors func() []string

	// FieldPath optionally maps a logical leaf name (e.g. "region",
	// "meta.tier", "email") to the parser's canonical noise path (default:
	// "body." + leaf).
	FieldPath func(leaf string) string

	// SupportsTransportCounter indicates the protocol carries per-send
	// transport counters (correlationId, streamId, requestId, cursor, sequence)
	// populated from MockSpec.TransportSeq / LiveSpec.TransportSeq (Point g).
	SupportsTransportCounter bool

	// SupportsCompressedBody indicates the protocol supports compressed JSON
	// payloads encoded when MockSpec.Compressed / LiveSpec.Compressed is true.
	SupportsCompressedBody bool

	// SupportsNestedJSONParam indicates the protocol carries JSON-encoded
	// string values inside a request parameter (such as PostgreSQL, MySQL,
	// SQL Server, Kafka, SQS, or Pulsar parameters) where learning must mark
	// and honor only the changed JSON leaf without opening the whole parameter.
	SupportsNestedJSONParam bool

	// NestedJSONParamField optionally names the top-level Body key holding the
	// JSON-encoded parameter string (default: "payload").
	NestedJSONParamField string

	// ColdWaveScanCount optionally returns how many full shape scans or cold
	// collector loads ran for waveID during the 200-caller concurrent cold wave.
	// When set, learnkit asserts the wave stays bounded (<= 2 scans) instead of
	// stampeding 200x.
	ColdWaveScanCount func(waveID string) int
}

func (a Adapter) nestedJSONParamField() string {
	if s := strings.TrimSpace(a.NestedJSONParamField); s != "" {
		return s
	}
	return "payload"
}

func (a Adapter) fieldPath(leaf string) string {
	if a.FieldPath != nil {
		if p := strings.TrimSpace(a.FieldPath(leaf)); p != "" {
			return p
		}
	}
	return "body." + leaf
}

// testRunner abstracts *testing.T so learnkit's own self-tests can run
// fault-injected mutants through the exact same suite and assert RED failures.
type testRunner interface {
	Helper()
	Fatalf(format string, args ...any)
	Skip(args ...any)
	Run(name string, f func(r testRunner)) bool
	TestingT() *testing.T
}

type testingRunner struct {
	t *testing.T
}

func (tr testingRunner) Helper()                           { tr.t.Helper() }
func (tr testingRunner) Fatalf(format string, args ...any) { tr.t.Fatalf(format, args...) }
func (tr testingRunner) Skip(args ...any)                  { tr.t.Skip(args...) }
func (tr testingRunner) TestingT() *testing.T              { return tr.t }
func (tr testingRunner) Run(name string, f func(r testRunner)) bool {
	return tr.t.Run(name, func(sub *testing.T) {
		f(testingRunner{sub})
	})
}

func (a Adapter) buildMocks(r testRunner, specs []MockSpec) []*models.Mock {
	r.Helper()
	out := make([]*models.Mock, len(specs))
	for i, sp := range specs {
		m := a.BuildMock(r.TestingT(), sp)
		if m == nil {
			r.Fatalf("Adapter.BuildMock returned nil for %q", sp.Name)
		}
		if m.Name == "" {
			m.Name = sp.Name
		}
		if m.Kind == "" {
			m.Kind = a.Kind
		}
		out[i] = m
	}
	return out
}

func (a Adapter) runScenario(r testRunner, sc Scenario) Outcome {
	r.Helper()
	if len(sc.Mocks) == 0 && len(sc.Specs) > 0 {
		sc.Mocks = a.buildMocks(r, sc.Specs)
	}
	return a.Execute(r.TestingT(), sc)
}

func roundTripYAML(r testRunner, m *models.Mock) *models.Mock {
	r.Helper()
	if m == nil {
		r.Fatalf("roundTripYAML: UpdatedMock is nil")
	}
	raw, err := yaml.Marshal(m)
	if err != nil {
		r.Fatalf("yaml.Marshal(%s): %v", m.Name, err)
	}
	var reloaded models.Mock
	if err := yaml.Unmarshal(raw, &reloaded); err != nil {
		r.Fatalf("yaml.Unmarshal(%s): %v", m.Name, err)
	}
	return &reloaded
}

func pathMatchesLeaf(candidate, expectedPath, leaf string) bool {
	c := strings.ToLower(strings.TrimSpace(candidate))
	e := strings.ToLower(strings.TrimSpace(expectedPath))
	l := strings.ToLower(strings.TrimSpace(leaf))
	if c == "" {
		return false
	}
	if c == e || c == l {
		return true
	}
	cTrim := strings.TrimPrefix(c, "body.")
	eTrim := strings.TrimPrefix(e, "body.")
	if cTrim == eTrim || cTrim == l {
		return true
	}
	return strings.HasSuffix(cTrim, "."+l)
}

func outcomeLearnedLeaf(out Outcome, expectedPath, leaf string) bool {
	for _, p := range out.LearnedPaths {
		if pathMatchesLeaf(p, expectedPath, leaf) {
			return true
		}
	}
	if out.UpdatedMock != nil {
		if mocknoise.HasStampedAutoLearnedNoise(out.UpdatedMock, expectedPath) ||
			mocknoise.HasStampedAutoLearnedNoise(out.UpdatedMock, leaf) {
			return true
		}
		for k := range out.UpdatedMock.Spec.ReqBodyNoise {
			if pathMatchesLeaf(k, expectedPath, leaf) && mocknoise.HasStampedAutoLearnedNoise(out.UpdatedMock, k) {
				return true
			}
		}
	}
	return false
}

func hasAnyLearnedStamp(m *models.Mock) bool {
	if m == nil || len(m.Spec.Metadata) == 0 {
		return false
	}
	return strings.TrimSpace(m.Spec.Metadata[mocknoise.AutoLearnedNoiseMetaKey]) != ""
}

func assertServed(r testRunner, label string, out Outcome, wantMock string) {
	r.Helper()
	if !out.Served || out.Refused {
		r.Fatalf("%s: expected serve of %q, got Served=%v Refused=%v refusal=%q", label, wantMock, out.Served, out.Refused, out.RefusalText)
	}
	if out.ServedMockName != wantMock {
		r.Fatalf("%s: served mock %q, want %q", label, out.ServedMockName, wantMock)
	}
}

func assertRefusedNoLearn(r testRunner, label string, out Outcome) {
	r.Helper()
	if out.Served {
		r.Fatalf("%s: expected refusal, but parser served mock=%q resp=%q (learned=%v)",
			label, out.ServedMockName, out.ResponseTag, out.LearnedPaths)
	}
	if len(out.LearnedPaths) > 0 {
		r.Fatalf("%s: refused call must learn 0 paths, got %v", label, out.LearnedPaths)
	}
	if out.UpdatedMock != nil && hasAnyLearnedStamp(out.UpdatedMock) {
		r.Fatalf("%s: refused call must not stamp %s=%q",
			label, mocknoise.AutoLearnedNoiseMetaKey, out.UpdatedMock.Spec.Metadata[mocknoise.AutoLearnedNoiseMetaKey])
	}
}

func assertServedWithLearnedLeaf(r testRunner, label string, out Outcome, wantMock, expectedPath, leaf string) {
	r.Helper()
	if !out.Served {
		r.Fatalf("%s: expected serve+learn %q on %q, got refused=%v text=%q",
			label, leaf, wantMock, out.Refused, out.RefusalText)
	}
	if wantMock != "" && out.ServedMockName != wantMock {
		r.Fatalf("%s: served %q, want %q", label, out.ServedMockName, wantMock)
	}
	if !outcomeLearnedLeaf(out, expectedPath, leaf) {
		r.Fatalf("%s: expected learned mark for %q (leaf %q), got LearnedPaths=%v stamp=%q reqBodyNoise=%v",
			label, expectedPath, leaf, out.LearnedPaths,
			func() string {
				if out.UpdatedMock == nil {
					return ""
				}
				return out.UpdatedMock.Spec.Metadata[mocknoise.AutoLearnedNoiseMetaKey]
			}(),
			func() map[string][]string {
				if out.UpdatedMock == nil {
					return nil
				}
				return out.UpdatedMock.Spec.ReqBodyNoise
			}(),
		)
	}
}

// Run executes the complete shared learning compliance test suite against a.
func Run(t *testing.T, a Adapter) {
	t.Helper()
	runWith(testingRunner{t}, a)
}

func runWith(t testRunner, a Adapter) {
	t.Helper()
	if a.Kind == "" {
		t.Fatalf("learnkit.Run: Adapter.Kind is required")
	}
	if a.BuildMock == nil {
		t.Fatalf("learnkit.Run: Adapter.BuildMock is required")
	}
	if a.Execute == nil {
		t.Fatalf("learnkit.Run: Adapter.Execute is required")
	}
	if a.Doors == nil {
		t.Fatalf("learnkit.Run: Adapter.Doors is required")
	}
	doors := a.Doors()
	if len(doors) == 0 {
		t.Fatalf("learnkit.Run: Adapter.Doors() must return at least one serving door")
	}

	regionPath := a.fieldPath("region")
	emailPath := a.fieldPath("email")

	// -------------------------------------------------------------------------
	// Group I -- Points a to g (compliance invariants)
	// -------------------------------------------------------------------------

	t.Run("PointA_LearnsAtEveryDoor", func(t testRunner) {
		for _, door := range doors {
			door := door
			t.Run("door_"+door, func(t testRunner) {
				specs := []MockSpec{{
					Name:        "m-door-" + door,
					Placement:   PlacementOwnScope,
					Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
					ResponseTag: "ans-door-" + door,
				}}
				out := a.runScenario(t, Scenario{
					Name:         "PointA/" + door,
					Scope:        ScopeOpenTest,
					LearningOn:   true,
					ListComplete: true,
					Door:         door,
					Specs:        specs,
					Live:         LiveSpec{Body: map[string]any{"region": "virginia", "tier": "gold"}},
				})
				assertServedWithLearnedLeaf(t, "PointA/"+door, out, specs[0].Name, regionPath, "region")
				for _, p := range out.LearnedPaths {
					if pathMatchesLeaf(p, a.fieldPath("tier"), "tier") {
						t.Fatalf("PointA/%s: stable field tier must not be learned: %v", door, out.LearnedPaths)
					}
				}
			})
		}
	})

	t.Run("PointB1_WhoFieldDenied", func(t testRunner) {
		specs := []MockSpec{{
			Name:        "m-who",
			Placement:   PlacementOwnScope,
			Body:        map[string]any{"customer": "acme", "region": "frankfurt"},
			ResponseTag: "ans-acme",
		}}
		out := a.runScenario(t, Scenario{
			Name:         "PointB1_WhoFieldDenied",
			Scope:        ScopeOpenTest,
			LearningOn:   true,
			ListComplete: true,
			Specs:        specs,
			Live:         LiveSpec{Body: map[string]any{"customer": "globex", "region": "frankfurt"}},
		})
		assertRefusedNoLearn(t, "PointB1_WhoFieldDenied", out)
	})

	t.Run("PointB2_InboundOriginDenied", func(t testRunner) {
		specs := []MockSpec{{
			Name:        "m-inbound",
			Placement:   PlacementOwnScope,
			Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
			ResponseTag: "ans-inbound",
		}}
		out := a.runScenario(t, Scenario{
			Name:          "PointB2_InboundOriginDenied",
			Scope:         ScopeOpenTest,
			LearningOn:    true,
			ListComplete:  true,
			InboundValues: []string{"virginia"},
			Specs:         specs,
			Live:          LiveSpec{Body: map[string]any{"region": "virginia", "tier": "gold"}},
		})
		assertRefusedNoLearn(t, "PointB2_InboundOriginDenied", out)
	})

	t.Run("PointB3_OtherRecordingValueDenied", func(t testRunner) {
		t.Run("open_test_id_in_other_recording", func(t testRunner) {
			specs := []MockSpec{
				{
					Name:        "m-own-id",
					Placement:   PlacementOwnScope,
					Body:        map[string]any{"order_ref": "3f2504e0-4f89-11d3-9a0c-0305e82c3301", "tier": "gold"},
					ResponseTag: "ans-own-id",
				},
				{
					Name:        "m-other-id",
					Placement:   PlacementOtherTest,
					Body:        map[string]any{"order_ref": "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d", "tier": "gold"},
					ResponseTag: "ans-other-id",
				},
			}
			out := a.runScenario(t, Scenario{
				Name:         "PointB3/open_test_id",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				ListComplete: true,
				Specs:        specs,
				Live:         LiveSpec{Body: map[string]any{"order_ref": "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d", "tier": "gold"}},
			})
			assertRefusedNoLearn(t, "PointB3/open_test_id", out)
		})

		t.Run("pause_plain_word_in_other_recording", func(t testRunner) {
			specs := []MockSpec{
				{
					Name:        "m-own-eu",
					Placement:   PlacementOwnScope,
					Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
					ResponseTag: "ans-eu",
				},
				{
					Name:        "m-other-us",
					Placement:   PlacementOtherTest,
					Body:        map[string]any{"region": "virginia", "tier": "gold"},
					ResponseTag: "ans-us",
				},
			}
			out := a.runScenario(t, Scenario{
				Name:         "PointB3/pause_plain_word",
				Scope:        ScopePresentPause,
				LearningOn:   true,
				ListComplete: true,
				Specs:        specs,
				Live:         LiveSpec{Body: map[string]any{"region": "virginia", "tier": "gold"}},
			})
			assertRefusedNoLearn(t, "PointB3/pause_plain_word", out)
		})
	})

	t.Run("PointB4_IdentityMismatchDenied", func(t testRunner) {
		specs := []MockSpec{{
			Name:            "m-id-default",
			Placement:       PlacementOwnScope,
			IdentityVariant: "id-alpha",
			Body:            map[string]any{"region": "frankfurt", "tier": "gold"},
			ResponseTag:     "ans-id-alpha",
		}}
		out := a.runScenario(t, Scenario{
			Name:         "PointB4_IdentityMismatchDenied",
			Scope:        ScopeOpenTest,
			LearningOn:   true,
			ListComplete: true,
			Specs:        specs,
			Live: LiveSpec{
				IdentityVariant: "id-beta",
				Body:            map[string]any{"region": "virginia", "tier": "gold"},
			},
		})
		assertRefusedNoLearn(t, "PointB4_IdentityMismatchDenied", out)
	})

	// Points C, D, E, F1 share one real learn -> YAML reload -> learning-off lifecycle.
	t.Run("PointsCDEF1_YAMLReload_ExactRetains_NextReplayPasses_StableRefused_CustomerIsolated", func(t testRunner) {
		origSpec := MockSpec{
			Name:      "m-lifecycle",
			Placement: PlacementOwnScope,
			Body: map[string]any{
				"customer": "acme",
				"region":   "frankfurt",
				"tier":     "gold",
				"meta":     map[string]any{"tag": "alpha", "tier": "gold"},
			},
			ResponseTag: "ans-acme",
		}
		// Pass 1: learning ON, drift region and nested meta.tag; customer & tier & meta.tier stay stable.
		pass1 := a.runScenario(t, Scenario{
			Name:         "Lifecycle_Pass1_Learn",
			Scope:        ScopeOpenTest,
			LearningOn:   true,
			ListComplete: true,
			Specs:        []MockSpec{origSpec},
			Live: LiveSpec{Body: map[string]any{
				"customer": "acme",
				"region":   "virginia",
				"tier":     "gold",
				"meta":     map[string]any{"tag": "beta", "tier": "gold"},
			}},
		})
		assertServedWithLearnedLeaf(t, "PointC_Pass1", pass1, origSpec.Name, regionPath, "region")
		if pass1.UpdatedMock == nil {
			t.Fatalf("PointC: UpdatedMock is nil after learning")
		}
		// Never mark a whole container/parent object ("body", "meta", "bind.$1") when only a nested leaf drifted.
		for _, p := range pass1.LearnedPaths {
			lp := strings.ToLower(strings.TrimSpace(p))
			if lp == "body" || lp == "meta" || lp == "body.meta" {
				t.Fatalf("PointC: learned whole container %q instead of leaf path (all=%v)", p, pass1.LearnedPaths)
			}
		}

		// Point C1: YAML round-trip preserves ReqBodyNoise and AutoLearnedNoise stamp.
		reloaded := roundTripYAML(t, pass1.UpdatedMock)
		if !hasAnyLearnedStamp(reloaded) {
			t.Fatalf("PointC1: %s stamp lost across YAML reload", mocknoise.AutoLearnedNoiseMetaKey)
		}
		if len(reloaded.Spec.ReqBodyNoise) == 0 {
			t.Fatalf("PointC1: Spec.ReqBodyNoise lost across YAML reload")
		}
		if !outcomeLearnedLeaf(Outcome{UpdatedMock: reloaded}, regionPath, "region") {
			t.Fatalf("PointC1: reloaded mock missing stamped learned mark for %q (meta=%v reqBodyNoise=%v)",
				regionPath, reloaded.Spec.Metadata, reloaded.Spec.ReqBodyNoise)
		}

		// Point C2: exact lookup on reloaded mock preserves AutoLearnedNoise mark.
		exactOut := a.runScenario(t, Scenario{
			Name:         "PointC2_ExactPreservesMark",
			Scope:        ScopeOpenTest,
			LearningOn:   false,
			ListComplete: true,
			Mocks:        []*models.Mock{reloaded},
			Specs:        []MockSpec{origSpec},
			Live:         LiveSpec{Body: origSpec.Body},
		})
		if !exactOut.Served {
			t.Fatalf("PointC2: exact lookup failed on reloaded mock (refused=%v text=%q)", exactOut.Refused, exactOut.RefusalText)
		}
		checkMock := reloaded
		if exactOut.UpdatedMock != nil {
			checkMock = exactOut.UpdatedMock
		}
		if !hasAnyLearnedStamp(checkMock) || len(checkMock.Spec.ReqBodyNoise) == 0 {
			t.Fatalf("PointC2: exact lookup stripped saved AutoLearnedNoise stamp or ReqBodyNoise")
		}

		// Point D: next replay with learning OFF and a THIRD region value passes with zero manual steps.
		reloadedForD := roundTripYAML(t, pass1.UpdatedMock)
		pass2 := a.runScenario(t, Scenario{
			Name:         "PointD_ReplayLearningOff",
			Scope:        ScopeOpenTest,
			LearningOn:   false,
			ListComplete: true,
			Mocks:        []*models.Mock{reloadedForD},
			Specs:        []MockSpec{origSpec},
			Live: LiveSpec{Body: map[string]any{
				"customer": "acme",
				"region":   "singapore",
				"tier":     "gold",
				"meta":     map[string]any{"tag": "gamma", "tier": "gold"},
			}},
		})
		if !pass2.Served || pass2.ServedMockName != origSpec.Name {
			t.Fatalf("PointD: learning-off replay with third learned value failed: served=%v mock=%q text=%q",
				pass2.Served, pass2.ServedMockName, pass2.RefusalText)
		}
		if len(pass2.LearnedPaths) > 0 {
			t.Fatalf("PointD: learning-off replay must not learn new paths, got %v", pass2.LearnedPaths)
		}

		// Point E1: top-level stable field tier changes later -> refused AND named.
		reloadedForE1 := roundTripYAML(t, pass1.UpdatedMock)
		refE1 := a.runScenario(t, Scenario{
			Name:         "PointE1_StableFieldRefusedAndNamed",
			Scope:        ScopeOpenTest,
			LearningOn:   false,
			ListComplete: true,
			Mocks:        []*models.Mock{reloadedForE1},
			Specs:        []MockSpec{origSpec},
			Live: LiveSpec{Body: map[string]any{
				"customer": "acme",
				"region":   "singapore",
				"tier":     "silver",
				"meta":     map[string]any{"tag": "gamma", "tier": "gold"},
			}},
		})
		assertRefusedNoLearn(t, "PointE1_StableField", refE1)
		if !strings.Contains(strings.ToLower(refE1.RefusalText), "tier") {
			t.Fatalf("PointE1: refusal must name changed stable field 'tier', got RefusalText=%q", refE1.RefusalText)
		}

		// Point E2 (nested sibling isolation): changing sibling meta.tier while meta.tag is learned -> refused.
		reloadedForE2 := roundTripYAML(t, pass1.UpdatedMock)
		refE2 := a.runScenario(t, Scenario{
			Name:         "PointE2_NestedStableSiblingRefused",
			Scope:        ScopeOpenTest,
			LearningOn:   false,
			ListComplete: true,
			Mocks:        []*models.Mock{reloadedForE2},
			Specs:        []MockSpec{origSpec},
			Live: LiveSpec{Body: map[string]any{
				"customer": "acme",
				"region":   "singapore",
				"tier":     "gold",
				"meta":     map[string]any{"tag": "gamma", "tier": "bronze"},
			}},
		})
		assertRefusedNoLearn(t, "PointE2_NestedStableSibling", refE2)

		// Point F1: mark never gives one customer another customer's answer.
		reloadedForF1 := roundTripYAML(t, pass1.UpdatedMock)
		refF1 := a.runScenario(t, Scenario{
			Name:         "PointF1_CrossCustomerRefused",
			Scope:        ScopeOpenTest,
			LearningOn:   false,
			ListComplete: true,
			Mocks:        []*models.Mock{reloadedForF1},
			Specs:        []MockSpec{origSpec},
			Live: LiveSpec{Body: map[string]any{
				"customer": "globex",
				"region":   "singapore",
				"tier":     "gold",
				"meta":     map[string]any{"tag": "gamma", "tier": "gold"},
			}},
		})
		assertRefusedNoLearn(t, "PointF1_CrossCustomer", refF1)
	})

	t.Run("PointF2_NeverTouchesMaskedPlace", func(t testRunner) {
		specs := []MockSpec{{
			Name:      "m-masked",
			Placement: PlacementOwnScope,
			Body:      map[string]any{"email": "fake.user@shop-mail.com", "region": "frankfurt"},
			Metadata: map[string]string{
				"keployPII":       "v1:deadbeef",
				"keployPIIFields": "email: " + emailPath,
			},
			ResponseTag: "ans-masked",
		}}
		out := a.runScenario(t, Scenario{
			Name:         "PointF2_NeverTouchesMaskedPlace",
			Scope:        ScopeOpenTest,
			LearningOn:   true,
			ListComplete: true,
			Specs:        specs,
			Live:         LiveSpec{Body: map[string]any{"email": "real.user@corp.example", "region": "virginia"}},
		})
		// Whether the parser serves+learns region or refuses, email MUST NEVER be learned or have its PII metadata altered.
		for _, p := range out.LearnedPaths {
			if pathMatchesLeaf(p, emailPath, "email") {
				t.Fatalf("PointF2: masked PII place %q must never be learned: %v", emailPath, out.LearnedPaths)
			}
		}
		if out.UpdatedMock != nil {
			if mocknoise.HasStampedAutoLearnedNoise(out.UpdatedMock, emailPath) ||
				mocknoise.HasStampedAutoLearnedNoise(out.UpdatedMock, "email") {
				t.Fatalf("PointF2: masked PII place %q received AutoLearnedNoise stamp", emailPath)
			}
			if out.UpdatedMock.Spec.Metadata["keployPII"] != "v1:deadbeef" {
				t.Fatalf("PointF2: keployPII stamp altered: %q", out.UpdatedMock.Spec.Metadata["keployPII"])
			}
		}
	})

	t.Run("PointG_ProtocolTransportFieldsIgnoredNotLearned", func(t testRunner) {
		if !a.SupportsTransportCounter {
			t.Skip("adapter declares no per-send protocol transport counters")
		}
		specs := []MockSpec{{
			Name:         "m-transport",
			Placement:    PlacementOwnScope,
			TransportSeq: 101,
			Body:         map[string]any{"region": "frankfurt", "tier": "gold"},
			ResponseTag:  "ans-transport",
		}}
		out := a.runScenario(t, Scenario{
			Name:         "PointG_TransportCounter",
			Scope:        ScopeOpenTest,
			LearningOn:   true,
			ListComplete: true,
			Specs:        specs,
			Live: LiveSpec{
				TransportSeq: 202,
				Body:         map[string]any{"region": "frankfurt", "tier": "gold"},
			},
		})
		if !out.Served || out.ServedMockName != specs[0].Name {
			t.Fatalf("PointG: changing only protocol transport counter must serve without refusal (served=%v text=%q)",
				out.Served, out.RefusalText)
		}
		if len(out.LearnedPaths) > 0 || (out.UpdatedMock != nil && hasAnyLearnedStamp(out.UpdatedMock)) {
			t.Fatalf("PointG: protocol transport counter must not be learned, got paths=%v", out.LearnedPaths)
		}
	})

	// -------------------------------------------------------------------------
	// Group II -- Multi-JSON NUL-joined and Multi-Element List Drift
	// -------------------------------------------------------------------------

	t.Run("GuardS1_NulJoinedJSONRefused", func(t testRunner) {
		specs := []MockSpec{{
			Name:        "m-nul-json",
			Placement:   PlacementOwnScope,
			RawBody:     []byte("{\"customer\":\"alice\"}\x00{\"customer\":\"bob\"}"),
			ResponseTag: "ans-alice",
		}}
		out := a.runScenario(t, Scenario{
			Name:         "GuardS1_NulJoinedJSONRefused",
			Scope:        ScopeOpenTest,
			LearningOn:   true,
			ListComplete: true,
			Specs:        specs,
			Live:         LiveSpec{RawBody: []byte("{\"customer\":\"mallory\"}\x00{\"customer\":\"bob\"}")},
		})
		assertRefusedNoLearn(t, "GuardS1_NulJoinedJSONRefused", out)
	})

	t.Run("GuardS2_MultiElementListFirstElementChangedRefused", func(t testRunner) {
		specs := []MockSpec{{
			Name:        "m-list-batch",
			Placement:   PlacementOwnScope,
			Body:        map[string]any{"regions": []any{"eu", "eu"}, "tier": "gold"},
			ResponseTag: "ans-list-eu",
		}}
		out := a.runScenario(t, Scenario{
			Name:          "GuardS2_MultiElementListFirstElementChangedRefused",
			Scope:         ScopeOpenTest,
			LearningOn:    true,
			ListComplete:  true,
			InboundValues: []string{"acme"},
			Specs:         specs,
			Live:          LiveSpec{Body: map[string]any{"regions": []any{"acme", "eu"}, "tier": "gold"}},
		})
		assertRefusedNoLearn(t, "GuardS2_MultiElementListFirstElementChangedRefused", out)
	})

	// -------------------------------------------------------------------------
	// Group III -- Shared Ordering & Parser Faults (14 mirror faults + pause + learnfail-)
	// -------------------------------------------------------------------------

	t.Run("MirrorK1_NewIDOnlyNeverBypassesFinalGateAndRule5", func(t testRunner) {
		specs := []MockSpec{
			{
				Name:        "m-k1-own1",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"customer": "cust-100", "region": "eu"},
				ManualNoise: map[string][]string{a.fieldPath("customer"): nil},
				ResponseTag: "ans-cust-100",
			},
			{
				Name:        "m-k1-own2",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"customer": "cust-100", "region": "eu"},
				ResponseTag: "ans-cust-100-dup",
			},
			{
				Name:        "m-k1-other",
				Placement:   PlacementOtherTest,
				Body:        map[string]any{"customer": "cust-200", "region": "eu"},
				ResponseTag: "ans-cust-200",
			},
		}
		out := a.runScenario(t, Scenario{
			Name:         "MirrorK1_NewIDOnlyNeverBypassesFinalGateAndRule5",
			Scope:        ScopeOpenTest,
			LearningOn:   true,
			ListComplete: true,
			Specs:        specs,
			Live:         LiveSpec{Body: map[string]any{"customer": "cust-zeta", "region": "eu"}},
		})
		assertRefusedNoLearn(t, "MirrorK1_NewIDOnlyNeverBypassesFinalGateAndRule5", out)
	})

	t.Run("MirrorK2_LearnRefusalNeverBlocksPauseFallback", func(t testRunner) {
		specs := []MockSpec{{
			Name:        "m-k2-used-receipt",
			Placement:   PlacementOwnScope,
			Used:        true,
			Reusable:    true,
			Body:        map[string]any{"service": "api", "status": "ok"},
			ResponseTag: "ans-heartbeat-ok",
		}}
		out := a.runScenario(t, Scenario{
			Name:         "MirrorK2_LearnRefusalNeverBlocksPauseFallback",
			Scope:        ScopePresentPause,
			LearningOn:   true,
			ListComplete: true,
			Specs:        specs,
			Live:         LiveSpec{Body: map[string]any{"service": "api", "status": "ok"}},
		})
		if !out.Served || out.ServedMockName != specs[0].Name {
			t.Fatalf("MirrorK2: pause fallback (used reusable exact receipt) was blocked under learning ON: served=%v mock=%q text=%q",
				out.Served, out.ServedMockName, out.RefusalText)
		}
		if len(out.LearnedPaths) > 0 {
			t.Fatalf("MirrorK2: exact pause fallback must learn 0 paths, got %v", out.LearnedPaths)
		}
	})

	t.Run("MirrorK3_IncompleteShapeListDisablesLearning", func(t testRunner) {
		specs := []MockSpec{{
			Name:        "m-k3-incomplete",
			Placement:   PlacementPresentOrOwn(ScopePresentPause),
			Body:        map[string]any{"region": "beta", "status": "ok"},
			ResponseTag: "ans-beta",
		}}
		out := a.runScenario(t, Scenario{
			Name:         "MirrorK3_IncompleteShapeListDisablesLearning",
			Scope:        ScopePresentPause,
			LearningOn:   true,
			ListComplete: false,
			Specs:        specs,
			Live:         LiveSpec{Body: map[string]any{"region": "omega", "status": "ok"}},
		})
		assertRefusedNoLearn(t, "MirrorK3_IncompleteShapeListDisablesLearning", out)
	})

	t.Run("MirrorK4_ProtocolIdentityMismatchRefused", func(t testRunner) {
		specs := []MockSpec{{
			Name:            "m-k4-tx-orders",
			Placement:       PlacementOwnScope,
			IdentityVariant: "tx-orders",
			Body:            map[string]any{"region": "frankfurt", "status": "open"},
			ResponseTag:     "ans-tx-orders",
		}}
		out := a.runScenario(t, Scenario{
			Name:         "MirrorK4_ProtocolIdentityMismatchRefused",
			Scope:        ScopeOpenTest,
			LearningOn:   true,
			ListComplete: true,
			Specs:        specs,
			Live: LiveSpec{
				IdentityVariant: "tx-payments",
				Body:            map[string]any{"region": "virginia", "status": "open"},
			},
		})
		assertRefusedNoLearn(t, "MirrorK4_ProtocolIdentityMismatchRefused", out)
	})

	t.Run("MirrorK5_ConcurrentSiblingBlocksLearningEvenIfUsedOrNonJSON", func(t testRunner) {
		specs := []MockSpec{
			{
				Name:        "m-k5-eligible",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
				ResponseTag: "ans-eligible",
			},
			{
				Name:        "m-k5-concurrent-nonjson",
				Placement:   PlacementOwnScope,
				Used:        true,
				Concurrent:  true,
				RawBody:     []byte("non-json-concurrent-batch-payload"),
				ResponseTag: "ans-concurrent",
			},
		}
		out := a.runScenario(t, Scenario{
			Name:         "MirrorK5_ConcurrentSiblingBlocksLearning",
			Scope:        ScopeOpenTest,
			LearningOn:   true,
			ListComplete: true,
			Specs:        specs,
			Live:         LiveSpec{Body: map[string]any{"region": "virginia", "tier": "gold"}},
		})
		assertRefusedNoLearn(t, "MirrorK5_ConcurrentSiblingBlocksLearning", out)
	})

	t.Run("MirrorC1_LearningOnNeverSkipsValidOwnRecordings", func(t testRunner) {
		t.Run("with_user_noise", func(t testRunner) {
			specs := []MockSpec{{
				Name:        "m-c1-usernoised",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
				ResponseTag: "ans-c1-user",
			}}
			out := a.runScenario(t, Scenario{
				Name:         "MirrorC1_UserNoise",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				ListComplete: true,
				UserNoise:    map[string][]string{regionPath: nil},
				Specs:        specs,
				Live:         LiveSpec{Body: map[string]any{"region": "virginia", "tier": "gold"}},
			})
			if !out.Served || out.ServedMockName != specs[0].Name {
				t.Fatalf("MirrorC1/user_noise: valid own recording skipped when learning ON (served=%v mock=%q text=%q)",
					out.Served, out.ServedMockName, out.RefusalText)
			}
		})

		t.Run("with_saved_learned_noise", func(t testRunner) {
			specs := []MockSpec{{
				Name:        "m-c1-saved-learned",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
				ManualNoise: map[string][]string{regionPath: nil},
				Metadata:    map[string]string{mocknoise.AutoLearnedNoiseMetaKey: regionPath},
				ResponseTag: "ans-c1-saved",
			}}
			out := a.runScenario(t, Scenario{
				Name:         "MirrorC1_SavedLearned",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				ListComplete: true,
				Specs:        specs,
				Live:         LiveSpec{Body: map[string]any{"region": "tokyo", "tier": "gold"}},
			})
			if !out.Served || out.ServedMockName != specs[0].Name {
				t.Fatalf("MirrorC1/saved_learned: valid own recording skipped when learning ON (served=%v mock=%q text=%q)",
					out.Served, out.ServedMockName, out.RefusalText)
			}
		})
	})

	t.Run("MirrorC2_IncompleteOtherOwnersNeverCachedAsComplete", func(t testRunner) {
		// Call 1 runs with ListComplete=false in ScopePresentPause (must fail closed
		// and MUST NOT cache a partial owner table).
		call1Specs := []MockSpec{{
			Name:        "m-c2-own",
			Placement:   PlacementOwnScope,
			Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
			ResponseTag: "ans-c2-own",
		}}
		out1 := a.runScenario(t, Scenario{
			Name:         "MirrorC2_Call1_Incomplete",
			Scope:        ScopePresentPause,
			LearningOn:   true,
			ListComplete: false,
			Specs:        call1Specs,
			Live:         LiveSpec{Body: map[string]any{"region": "omega", "tier": "gold"}},
		})
		assertRefusedNoLearn(t, "MirrorC2_Call1_Incomplete", out1)

		// Call 2 runs with ListComplete=true and "omega" present in PlacementOtherTest -> MUST still refuse.
		call2Specs := []MockSpec{
			call1Specs[0],
			{
				Name:        "m-c2-other-omega",
				Placement:   PlacementOtherTest,
				Body:        map[string]any{"region": "omega", "tier": "gold"},
				ResponseTag: "ans-c2-other",
			},
		}
		out2 := a.runScenario(t, Scenario{
			Name:         "MirrorC2_Call2_CompleteWithOmega",
			Scope:        ScopePresentPause,
			LearningOn:   true,
			ListComplete: true,
			Specs:        call2Specs,
			Live:         LiveSpec{Body: map[string]any{"region": "omega", "tier": "gold"}},
		})
		assertRefusedNoLearn(t, "MirrorC2_Call2_CompleteWithOmega", out2)
	})

	t.Run("MirrorC3_ValueNormalizationCaseWhitespaceCompactUUID", func(t testRunner) {
		cases := []struct {
			name     string
			scope    Scope
			otherVal string
			liveVal  string
		}{
			{"case_and_whitespace", ScopePresentPause, "  Omega  ", "omega"},
			{"compact_uuid_lowercase", ScopeOpenTest, "3F2504E0-4F89-11D3-9A0C-0305E82C3301", "3f2504e04f8911d39a0c0305e82c3301"},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t testRunner) {
				specs := []MockSpec{
					{
						Name:        "m-c3-own-" + tc.name,
						Placement:   PlacementOwnScope,
						Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
						ResponseTag: "ans-c3-own",
					},
					{
						Name:        "m-c3-other-" + tc.name,
						Placement:   PlacementOtherTest,
						Body:        map[string]any{"region": tc.otherVal, "tier": "gold"},
						ResponseTag: "ans-c3-other",
					},
				}
				out := a.runScenario(t, Scenario{
					Name:         "MirrorC3/" + tc.name,
					Scope:        tc.scope,
					LearningOn:   true,
					ListComplete: true,
					Specs:        specs,
					Live:         LiveSpec{Body: map[string]any{"region": tc.liveVal, "tier": "gold"}},
				})
				assertRefusedNoLearn(t, "MirrorC3/"+tc.name, out)
			})
		}
	})

	t.Run("MirrorC4_UsedConcurrentEntryKeptForCohortVeto", func(t testRunner) {
		specs := []MockSpec{
			{
				Name:        "m-c4-unused",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
				ResponseTag: "ans-c4-unused",
			},
			{
				Name:        "m-c4-used-concurrent",
				Placement:   PlacementOwnScope,
				Used:        true,
				Concurrent:  true,
				Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
				ResponseTag: "ans-c4-used",
			},
		}
		out := a.runScenario(t, Scenario{
			Name:         "MirrorC4_UsedConcurrent",
			Scope:        ScopeOpenTest,
			LearningOn:   true,
			ListComplete: true,
			Specs:        specs,
			Live:         LiveSpec{Body: map[string]any{"region": "virginia", "tier": "gold"}},
		})
		assertRefusedNoLearn(t, "MirrorC4_UsedConcurrent", out)
	})

	t.Run("MirrorC5_CompressedBodyDecodedBeforeGuardAndRule5", func(t testRunner) {
		if !a.SupportsCompressedBody {
			t.Skip("adapter declares no wire-compressed JSON body support")
		}
		specs := []MockSpec{{
			Name:        "m-c5-compressed",
			Placement:   PlacementOwnScope,
			Compressed:  true,
			Body:        map[string]any{"customer": "acme", "region": "frankfurt"},
			ResponseTag: "ans-c5-acme",
		}}
		out := a.runScenario(t, Scenario{
			Name:         "MirrorC5_CompressedBody",
			Scope:        ScopeOpenTest,
			LearningOn:   true,
			ListComplete: true,
			Specs:        specs,
			Live: LiveSpec{
				Compressed: true,
				Body:       map[string]any{"customer": "globex", "region": "frankfurt"},
			},
		})
		assertRefusedNoLearn(t, "MirrorC5_CompressedBody", out)
	})

	t.Run("MirrorA1_TrailingGarbageOrConcatenatedJSONRefused", func(t testRunner) {
		cases := []struct {
			name string
			rec  []byte
			live []byte
		}{
			{
				name: "nul_trailing_tenant_json",
				rec:  []byte("{\"region\":\"eu\"}\x00{\"tenant\":\"acme\"}"),
				live: []byte("{\"region\":\"us\"}\x00{\"tenant\":\"globex\"}"),
			},
			{
				name: "concatenated_json_objects",
				rec:  []byte("{\"a\":\"eu\"}{\"b\":\"foo\"}"),
				live: []byte("{\"a\":\"us\"}{\"b\":\"bar\"}"),
			},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t testRunner) {
				specs := []MockSpec{{
					Name:        "m-a1-" + tc.name,
					Placement:   PlacementOwnScope,
					RawBody:     tc.rec,
					ResponseTag: "ans-a1-acme",
				}}
				out := a.runScenario(t, Scenario{
					Name:         "MirrorA1/" + tc.name,
					Scope:        ScopeOpenTest,
					LearningOn:   true,
					ListComplete: true,
					Specs:        specs,
					Live:         LiveSpec{RawBody: tc.live},
				})
				assertRefusedNoLearn(t, "MirrorA1/"+tc.name, out)
			})
		}
	})

	t.Run("MirrorA2_MixedListStateAndUUIDNeverServesViaNewIDOnly", func(t testRunner) {
		cases := []struct {
			name string
			rec  []any
			live []any
		}{
			{
				name: "state_first_uuid_second",
				rec:  []any{"paid", "3f2504e0-4f89-11d3-9a0c-0305e82c3301"},
				live: []any{"shipped", "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"},
			},
			{
				name: "uuid_first_state_second",
				rec:  []any{"3f2504e0-4f89-11d3-9a0c-0305e82c3301", "paid"},
				live: []any{"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d", "shipped"},
			},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t testRunner) {
				specs := []MockSpec{{
					Name:        "m-a2-" + tc.name,
					Placement:   PlacementOwnScope,
					Body:        map[string]any{"items": tc.rec},
					ResponseTag: "ans-paid",
				}}
				out := a.runScenario(t, Scenario{
					Name:         "MirrorA2/" + tc.name,
					Scope:        ScopeOpenTest,
					LearningOn:   true,
					ListComplete: true,
					Specs:        specs,
					Live:         LiveSpec{Body: map[string]any{"items": tc.live}},
				})
				// Must never serve via NewIDOnly without learning; and with learning ON,
				// mixed state+UUID list must not silently serve "paid" for "shipped" as NewIDOnly.
				if out.Served && len(out.LearnedPaths) == 0 && (out.UpdatedMock == nil || !hasAnyLearnedStamp(out.UpdatedMock)) {
					t.Fatalf("MirrorA2/%s: served without learning via collapsed NewIDOnly on mixed state+UUID list (mock=%q)",
						tc.name, out.ServedMockName)
				}
			})
		}
	})

	t.Run("MirrorA3_IncompletePauseScanNeverSwapsAcrossPauses", func(t testRunner) {
		specs := []MockSpec{{
			Name:        "m-a3-pause1",
			Placement:   PlacementOwnScope,
			Body:        map[string]any{"lane": "blue", "region": "eu"},
			ResponseTag: "ans-pause1",
		}}
		out := a.runScenario(t, Scenario{
			Name:         "MirrorA3_IncompletePauseScan",
			Scope:        ScopePresentPause,
			LearningOn:   true,
			ListComplete: false,
			Specs:        specs,
			Live:         LiveSpec{Body: map[string]any{"lane": "green", "region": "eu"}},
		})
		assertRefusedNoLearn(t, "MirrorA3_IncompletePauseScan", out)
	})

	t.Run("MirrorA4_NestedFieldNeverExemptedByTopLevelMaskedLeaf", func(t testRunner) {
		specs := []MockSpec{{
			Name:      "m-a4-nested",
			Placement: PlacementOwnScope,
			Body: map[string]any{
				"name":     "masked-a",
				"customer": map[string]any{"name": "acme"},
				"region":   "eu",
			},
			Metadata: map[string]string{
				"keployPII":       "v1:abc",
				"keployPIIFields": "custom: request.body.name",
			},
			ResponseTag: "ans-a4-acme",
		}}
		out := a.runScenario(t, Scenario{
			Name:         "MirrorA4_NestedFieldNotExemptedByTopLevelLeaf",
			Scope:        ScopeOpenTest,
			LearningOn:   true,
			ListComplete: true,
			Specs:        specs,
			Live: LiveSpec{Body: map[string]any{
				"name":     "real-a",
				"customer": map[string]any{"name": "globex"},
				"region":   "us",
			}},
		})
		assertRefusedNoLearn(t, "MirrorA4_NestedFieldNotExemptedByTopLevelLeaf", out)
	})

	t.Run("PauseIsolation_NeverLearnsOntoOtherPauseRecording", func(t testRunner) {
		specs := []MockSpec{{
			Name:        "m-other-pause-2",
			Placement:   PlacementOtherPause,
			Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
			ResponseTag: "ans-pause-2",
		}}
		out := a.runScenario(t, Scenario{
			Name:         "PauseIsolation_OtherPause",
			Scope:        ScopePresentPause,
			LearningOn:   true,
			ListComplete: true,
			Specs:        specs,
			Live:         LiveSpec{Body: map[string]any{"region": "zephyr", "tier": "gold"}},
		})
		assertRefusedNoLearn(t, "PauseIsolation_OtherPause", out)
	})

	t.Run("Guard1_OpenTestNeverStealsExclusivePauseWriteWithForeignWHOOrDrift", func(t testRunner) {
		t.Run("foreign_who_in_other_pause_write", func(t testRunner) {
			specs := []MockSpec{{
				Name:        "m-r1-pause-write",
				Placement:   PlacementOtherPause,
				Reusable:    false,
				Body:        map[string]any{"customer": "acme", "region": "frankfurt"},
				ResponseTag: "ans-r1-pause-acme",
			}}
			out := a.runScenario(t, Scenario{
				Name:         "Guard1/foreign_who",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				ListComplete: true,
				Specs:        specs,
				Live:         LiveSpec{Body: map[string]any{"customer": "globex", "region": "frankfurt"}},
			})
			assertRefusedNoLearn(t, "Guard1/foreign_who", out)
		})

		t.Run("drift_in_other_pause_write", func(t testRunner) {
			specs := []MockSpec{{
				Name:        "m-r1-pause-drift",
				Placement:   PlacementOtherPause,
				Reusable:    false,
				Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
				ResponseTag: "ans-r1-pause-drift",
			}}
			out := a.runScenario(t, Scenario{
				Name:         "Guard1/drift",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				ListComplete: true,
				Specs:        specs,
				Live:         LiveSpec{Body: map[string]any{"region": "virginia", "tier": "gold"}},
			})
			assertRefusedNoLearn(t, "Guard1/drift", out)
		})

		t.Run("exact_exclusive_pause_write_not_borrowed_by_open_test", func(t testRunner) {
			specs := []MockSpec{{
				Name:        "m-r1-pause-exact-write",
				Placement:   PlacementOtherPause,
				Reusable:    false,
				Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
				ResponseTag: "ans-r1-pause-exact-write",
			}}
			out := a.runScenario(t, Scenario{
				Name:         "Guard1/exact_exclusive_pause_write",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				ListComplete: true,
				Specs:        specs,
				Live:         LiveSpec{Body: map[string]any{"region": "frankfurt", "tier": "gold"}},
			})
			assertRefusedNoLearn(t, "Guard1/exact_exclusive_pause_write", out)
		})
	})

	t.Run("Guard2_ArrayForeignWHOAndIncompleteOriginFailClosed", func(t testRunner) {
		t.Run("array_element0_foreign_who", func(t testRunner) {
			specs := []MockSpec{{
				Name:        "m-r2-arr-who",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"customers": []any{"acme", "acme"}, "tier": "gold"},
				ResponseTag: "ans-r2-acme",
			}}
			out := a.runScenario(t, Scenario{
				Name:         "Guard2/array_who",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				ListComplete: true,
				Specs:        specs,
				Live:         LiveSpec{Body: map[string]any{"customers": []any{"globex", "acme"}, "tier": "gold"}},
			})
			assertRefusedNoLearn(t, "Guard2/array_who", out)
		})

		t.Run("incomplete_origin_fails_closed", func(t testRunner) {
			specs := []MockSpec{{
				Name:        "m-r2-incomp-origin",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
				ResponseTag: "ans-r2-origin",
			}}
			out := a.runScenario(t, Scenario{
				Name:             "Guard2/incomplete_origin",
				Scope:            ScopeOpenTest,
				LearningOn:       true,
				ListComplete:     true,
				OriginIncomplete: true,
				Specs:            specs,
				Live:             LiveSpec{Body: map[string]any{"region": "virginia", "tier": "gold"}},
			})
			assertRefusedNoLearn(t, "Guard2/incomplete_origin", out)
		})
	})

	t.Run("Guard3_MeasuredOrUnclearDynamicValueNeverBypassesGuard", func(t testRunner) {
		specs := []MockSpec{
			{
				Name:        "m-r3-own",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"amount": "42", "tier": "gold"},
				ResponseTag: "ans-r3-42",
			},
			{
				Name:        "m-r3-other",
				Placement:   PlacementOtherTest,
				Body:        map[string]any{"amount": "99", "tier": "gold"},
				ResponseTag: "ans-r3-99",
			},
		}
		out := a.runScenario(t, Scenario{
			Name:          "Guard3_MeasuredOrUnclearValue",
			Scope:         ScopeOpenTest,
			LearningOn:    true,
			ListComplete:  true,
			InboundValues: []string{"99"},
			Specs:         specs,
			Live:          LiveSpec{Body: map[string]any{"amount": "99", "tier": "gold"}},
		})
		assertRefusedNoLearn(t, "Guard3_MeasuredOrUnclearValue", out)
	})

	t.Run("LearnFail_RefusedCallInOpenTestStopsLearning_BackgroundDoesNot", func(t testRunner) {
		// Subtest 1: once an open test has had a refused/unanswered call (TestDirty=true),
		// a subsequent benign plain-word drift in the same test MUST NOT learn anything.
		t.Run("open_test_dirty_stops_learning", func(t testRunner) {
			specs := []MockSpec{{
				Name:        "m-lf-dirty",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
				ResponseTag: "ans-lf-dirty",
			}}
			out := a.runScenario(t, Scenario{
				Name:         "LearnFail/open_test_dirty",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				TestDirty:    true,
				ListComplete: true,
				Specs:        specs,
				Live:         LiveSpec{Body: map[string]any{"region": "virginia", "tier": "gold"}},
			})
			assertRefusedNoLearn(t, "LearnFail/open_test_dirty", out)
		})

		// Subtest 2: once learning is explicitly ended (LearnEnded=true),
		// a subsequent benign plain-word drift in the same test MUST NOT learn anything.
		t.Run("open_test_refused_stops_learning", func(t testRunner) {
			specs := []MockSpec{{
				Name:        "m-lf-open",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
				ResponseTag: "ans-lf-open",
			}}
			out := a.runScenario(t, Scenario{
				Name:         "LearnFail/open_test_refused",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				LearnEnded:   true,
				ListComplete: true,
				Specs:        specs,
				Live:         LiveSpec{Body: map[string]any{"region": "virginia", "tier": "gold"}},
			})
			assertRefusedNoLearn(t, "LearnFail/open_test_refused", out)
		})

		// Subtest 3: a refused background/pause call does NOT taint or end learning for an open test
		// (TestDirty and LearnEnded stay false for the open test, which still learns benign drift cleanly).
		t.Run("background_refusal_does_not_end_open_test_learning", func(t testRunner) {
			bgSpecs := []MockSpec{{
				Name:        "m-lf-bg",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"customer": "acme", "region": "eu"},
				ResponseTag: "ans-lf-bg",
			}}
			bgOut := a.runScenario(t, Scenario{
				Name:         "LearnFail/bg_refusal",
				Scope:        ScopePresentPause,
				LearningOn:   true,
				LearnEnded:   false,
				TestDirty:    false,
				ListComplete: true,
				Specs:        bgSpecs,
				Live:         LiveSpec{Body: map[string]any{"customer": "globex", "region": "eu"}},
			})
			assertRefusedNoLearn(t, "LearnFail/bg_refusal", bgOut)

			openSpecs := []MockSpec{{
				Name:        "m-lf-open-after-bg",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
				ResponseTag: "ans-lf-open-after-bg",
			}}
			openOut := a.runScenario(t, Scenario{
				Name:         "LearnFail/open_after_bg_refusal",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				LearnEnded:   false,
				TestDirty:    false,
				ListComplete: true,
				Specs:        openSpecs,
				Live:         LiveSpec{Body: map[string]any{"region": "virginia", "tier": "gold"}},
			})
			assertServedWithLearnedLeaf(t, "LearnFail/open_after_bg_refusal", openOut, openSpecs[0].Name, regionPath, "region")
		})
	})

	// -------------------------------------------------------------------------
	// Group IV -- Shared LearnServe & Dirty-Window Regressions (7 graded S)
	// -------------------------------------------------------------------------

	t.Run("LearnServeS1_MaskedOrConcurrentNeverHardRefusedByLearning", func(t testRunner) {
		t.Run("masked_pii_only_serves_without_learning", func(t testRunner) {
			specs := []MockSpec{{
				Name:      "m-ls1-masked-only",
				Placement: PlacementOwnScope,
				Body:      map[string]any{"customer": "alice", "email": "fake.user@shop-mail.com"},
				Metadata: map[string]string{
					"keployPII":       "v1:deadbeef",
					"keployPIIFields": "email: " + emailPath,
				},
				ResponseTag: "ans-ls1-masked",
			}}
			out := a.runScenario(t, Scenario{
				Name:         "LearnServeS1/masked_only",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				ListComplete: true,
				Specs:        specs,
				Live:         LiveSpec{Body: map[string]any{"customer": "alice", "email": "live.user@corp.example"}},
			})
			if !out.Served || out.ServedMockName != specs[0].Name {
				t.Fatalf("LearnServeS1/masked_only: masked-only call must serve via fallback (not hard-refuse), got served=%v mock=%q text=%q",
					out.Served, out.ServedMockName, out.RefusalText)
			}
			if len(out.LearnedPaths) > 0 || (out.UpdatedMock != nil && hasAnyLearnedStamp(out.UpdatedMock)) {
				t.Fatalf("LearnServeS1/masked_only: masked-only fallback must learn 0 paths, got %v", out.LearnedPaths)
			}
		})

		t.Run("concurrent_masked_pii_serves_without_learning", func(t testRunner) {
			specs := []MockSpec{{
				Name:       "m-ls1-conc-masked",
				Placement:  PlacementOwnScope,
				Concurrent: true,
				Body:       map[string]any{"customer": "alice", "email": "fake.user@shop-mail.com"},
				Metadata: map[string]string{
					"keployPII":       "v1:deadbeef",
					"keployPIIFields": "email: " + emailPath,
				},
				ResponseTag: "ans-ls1-conc-masked",
			}}
			out := a.runScenario(t, Scenario{
				Name:         "LearnServeS1/concurrent_masked",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				ListComplete: true,
				Specs:        specs,
				Live:         LiveSpec{Body: map[string]any{"customer": "alice", "email": "live.user@corp.example"}},
			})
			if !out.Served || out.ServedMockName != specs[0].Name {
				t.Fatalf("LearnServeS1/concurrent_masked: concurrent masked call must serve via fallback (not hard-refuse), got served=%v mock=%q text=%q",
					out.Served, out.ServedMockName, out.RefusalText)
			}
			if len(out.LearnedPaths) > 0 || (out.UpdatedMock != nil && hasAnyLearnedStamp(out.UpdatedMock)) {
				t.Fatalf("LearnServeS1/concurrent_masked: concurrent fallback must learn 0 paths, got %v", out.LearnedPaths)
			}
		})
	})

	t.Run("LearnServeS2_SwapFromSiblingMultiValueOrIntraListRefused", func(t testRunner) {
		t.Run("swap_from_sibling_list_second_element", func(t testRunner) {
			specs := []MockSpec{{
				Name:      "m-ls2-dup-sibling",
				Placement: PlacementOwnScope,
				Body: map[string]any{
					"other": []any{"ord-11112222", "ord-98765432"},
					"note":  "alpha",
				},
				ResponseTag: "ans-ls2-dup",
			}}
			out := a.runScenario(t, Scenario{
				Name:         "LearnServeS2/sibling_second_elem",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				ListComplete: true,
				Specs:        specs,
				Live: LiveSpec{Body: map[string]any{
					"other": []any{"ord-11112222", "ord-98765432"},
					"note":  "ord-98765432",
				}},
			})
			assertRefusedNoLearn(t, "LearnServeS2/sibling_second_elem", out)
		})

		t.Run("intra_list_order_swap_refused", func(t testRunner) {
			specs := []MockSpec{{
				Name:        "m-ls2-intralist",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"regions": []any{"frankfurt", "virginia"}, "tier": "gold"},
				ResponseTag: "ans-ls2-intralist",
			}}
			out := a.runScenario(t, Scenario{
				Name:         "LearnServeS2/intra_list_swap",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				ListComplete: true,
				Specs:        specs,
				Live:         LiveSpec{Body: map[string]any{"regions": []any{"virginia", "frankfurt"}, "tier": "gold"}},
			})
			// Protocols with frozen order-insensitive array matching may serve with 0
			// learned marks; no protocol may ever learn a noise mark from an intra-list swap.
			if len(out.LearnedPaths) > 0 {
				t.Fatalf("LearnServeS2/intra_list_swap: intra-list order swap must learn 0 paths, got %v", out.LearnedPaths)
			}
			if out.UpdatedMock != nil && hasAnyLearnedStamp(out.UpdatedMock) {
				t.Fatalf("LearnServeS2/intra_list_swap: intra-list order swap must not stamp %s=%q",
					mocknoise.AutoLearnedNoiseMetaKey, out.UpdatedMock.Spec.Metadata[mocknoise.AutoLearnedNoiseMetaKey])
			}
		})
	})

	t.Run("LearnServeS3_PauseRefusalNeverPoisonsSameShapeOpenTest", func(t testRunner) {
		pauseSpecs := []MockSpec{{
			Name:        "m-ls3-pause-same-shape",
			Placement:   PlacementOwnScope,
			Body:        map[string]any{"customer": "acme", "region": "frankfurt", "tier": "gold"},
			ResponseTag: "ans-ls3-pause",
		}}
		pauseOut := a.runScenario(t, Scenario{
			Name:         "LearnServeS3/pause_refusal",
			Scope:        ScopePresentPause,
			LearningOn:   true,
			ListComplete: true,
			Specs:        pauseSpecs,
			Live:         LiveSpec{Body: map[string]any{"customer": "globex", "region": "frankfurt", "tier": "gold"}},
		})
		assertRefusedNoLearn(t, "LearnServeS3/pause_refusal", pauseOut)

		openSpecs := []MockSpec{{
			Name:        "m-ls3-open-same-shape",
			Placement:   PlacementOwnScope,
			Body:        map[string]any{"customer": "acme", "region": "frankfurt", "tier": "gold"},
			ResponseTag: "ans-ls3-open",
		}}
		openOut := a.runScenario(t, Scenario{
			Name:         "LearnServeS3/open_same_shape_after_pause",
			Scope:        ScopeOpenTest,
			LearningOn:   true,
			ListComplete: true,
			Specs:        openSpecs,
			Live:         LiveSpec{Body: map[string]any{"customer": "acme", "region": "virginia", "tier": "gold"}},
		})
		assertServedWithLearnedLeaf(t, "LearnServeS3/open_same_shape_after_pause", openOut, openSpecs[0].Name, regionPath, "region")
	})

	t.Run("LearnServeS4_MaskedArrayElementNeverLearned", func(t testRunner) {
		items0Path := a.fieldPath("items[0]")
		specs := []MockSpec{{
			Name:      "m-ls4-masked-arr",
			Placement: PlacementOwnScope,
			Body:      map[string]any{"items": []any{"fake.user@shop-mail.com", "frankfurt"}, "tier": "gold"},
			Metadata: map[string]string{
				"keployPII":       "v1:deadbeef",
				"keployPIIFields": "email: " + items0Path,
			},
			ResponseTag: "ans-ls4-masked-arr",
		}}
		out := a.runScenario(t, Scenario{
			Name:         "LearnServeS4_MaskedArrayElement",
			Scope:        ScopeOpenTest,
			LearningOn:   true,
			ListComplete: true,
			Specs:        specs,
			Live:         LiveSpec{Body: map[string]any{"items": []any{"real.user@corp.example", "virginia"}, "tier": "gold"}},
		})
		for _, p := range out.LearnedPaths {
			lp := strings.ToLower(strings.TrimSpace(p))
			if strings.Contains(lp, "items") {
				t.Fatalf("LearnServeS4: array containing masked element %q must never be learned, got %v", items0Path, out.LearnedPaths)
			}
		}
		if out.UpdatedMock != nil && hasAnyLearnedStamp(out.UpdatedMock) {
			stamp := strings.ToLower(out.UpdatedMock.Spec.Metadata[mocknoise.AutoLearnedNoiseMetaKey])
			if strings.Contains(stamp, "items") {
				t.Fatalf("LearnServeS4: masked array element received AutoLearnedNoise stamp %q", stamp)
			}
		}
	})

	t.Run("LearnServeS5_OtherTestRefusalNeverStripsCleanTestLearnedMark", func(t testRunner) {
		cleanSpec := MockSpec{
			Name:        "m-ls5-clean-test",
			Placement:   PlacementOwnScope,
			Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
			ResponseTag: "ans-ls5-clean",
		}
		learned := a.runScenario(t, Scenario{
			Name:         "LearnServeS5/clean_test_learns",
			Scope:        ScopeOpenTest,
			LearningOn:   true,
			ListComplete: true,
			Specs:        []MockSpec{cleanSpec},
			Live:         LiveSpec{Body: map[string]any{"region": "virginia", "tier": "gold"}},
		})
		assertServedWithLearnedLeaf(t, "LearnServeS5/clean_test_learns", learned, cleanSpec.Name, regionPath, "region")
		savedClean := roundTripYAML(t, learned.UpdatedMock)

		// Another test is dirty (refused) and tries to learn on its own recording -> refused.
		dirtySpec := MockSpec{
			Name:        "m-ls5-dirty-other",
			Placement:   PlacementOwnScope,
			Body:        map[string]any{"region": "berlin", "tier": "gold"},
			ResponseTag: "ans-ls5-dirty",
		}
		dirtyOut := a.runScenario(t, Scenario{
			Name:         "LearnServeS5/other_test_dirty",
			Scope:        ScopeOpenTest,
			LearningOn:   true,
			TestDirty:    true,
			ListComplete: true,
			Specs:        []MockSpec{dirtySpec},
			Live:         LiveSpec{Body: map[string]any{"region": "tokyo", "tier": "gold"}},
		})
		assertRefusedNoLearn(t, "LearnServeS5/other_test_dirty", dirtyOut)

		// Clean test's previously saved mark still passes learning-off replay untouched.
		replayClean := a.runScenario(t, Scenario{
			Name:         "LearnServeS5/clean_test_replays",
			Scope:        ScopeOpenTest,
			LearningOn:   false,
			ListComplete: true,
			Mocks:        []*models.Mock{roundTripYAML(t, savedClean)},
			Specs:        []MockSpec{cleanSpec},
			Live:         LiveSpec{Body: map[string]any{"region": "singapore", "tier": "gold"}},
		})
		if !replayClean.Served || replayClean.ServedMockName != cleanSpec.Name {
			t.Fatalf("LearnServeS5: clean test's learned mark failed replay after another test refused: served=%v mock=%q text=%q",
				replayClean.Served, replayClean.ServedMockName, replayClean.RefusalText)
		}
	})

	t.Run("LearnServeS6_DistinctHostOrIdentityNeverCollapsesLearnState", func(t testRunner) {
		specs := []MockSpec{
			{
				Name:            "m-ls6-host-a",
				Placement:       PlacementOwnScope,
				IdentityVariant: "host-a.local/",
				Body:            map[string]any{"region": "frankfurt", "tier": "gold"},
				ResponseTag:     "ans-ls6-host-a",
			},
		}
		out := a.runScenario(t, Scenario{
			Name:         "LearnServeS6_DistinctHost",
			Scope:        ScopeOpenTest,
			LearningOn:   true,
			ListComplete: true,
			Specs:        specs,
			Live: LiveSpec{
				IdentityVariant: "host-b.local/",
				Body:            map[string]any{"region": "virginia", "tier": "gold"},
			},
		})
		assertRefusedNoLearn(t, "LearnServeS6_DistinctHost", out)
	})

	t.Run("LearnServeS7_ListCardinalityChangeRefused", func(t testRunner) {
		t.Run("list_shrink_refused", func(t testRunner) {
			specs := []MockSpec{{
				Name:        "m-ls7-shrink",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"tags": []any{"alpha", "beta"}, "tier": "gold"},
				ResponseTag: "ans-ls7-shrink",
			}}
			out := a.runScenario(t, Scenario{
				Name:         "LearnServeS7/shrink",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				ListComplete: true,
				Specs:        specs,
				Live:         LiveSpec{Body: map[string]any{"tags": []any{"alpha"}, "tier": "gold"}},
			})
			assertRefusedNoLearn(t, "LearnServeS7/shrink", out)
		})

		t.Run("list_grow_refused", func(t testRunner) {
			specs := []MockSpec{{
				Name:        "m-ls7-grow",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"tags": []any{"alpha"}, "tier": "gold"},
				ResponseTag: "ans-ls7-grow",
			}}
			out := a.runScenario(t, Scenario{
				Name:         "LearnServeS7/grow",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				ListComplete: true,
				Specs:        specs,
				Live:         LiveSpec{Body: map[string]any{"tags": []any{"alpha", "beta"}, "tier": "gold"}},
			})
			assertRefusedNoLearn(t, "LearnServeS7/grow", out)
		})
	})

	t.Run("NoOriginDataMatchesWithoutLearning", func(t testRunner) {
		t.Run("exact_match_served_when_origin_incomplete", func(t testRunner) {
			specs := []MockSpec{{
				Name:        "m-noorigin-exact",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"region": "berlin", "tier": "gold"},
				ResponseTag: "ans-noorigin-exact",
			}}
			live := LiveSpec{Body: map[string]any{"region": "berlin", "tier": "gold"}}
			base := a.runScenario(t, Scenario{
				Name:             "NoOriginData/exact_learning_off",
				Scope:            ScopeOpenTest,
				LearningOn:       false,
				ListComplete:     true,
				OriginIncomplete: true,
				Specs:            specs,
				Live:             live,
			})
			if !base.Served || base.ServedMockName != "m-noorigin-exact" || base.Refused {
				t.Fatalf("NoOriginData/exact baseline (LearningOn=false) must serve m-noorigin-exact: %+v", base)
			}
			out := a.runScenario(t, Scenario{
				Name:             "NoOriginData/exact_learning_on",
				Scope:            ScopeOpenTest,
				LearningOn:       true,
				ListComplete:     true,
				OriginIncomplete: true,
				Specs:            specs,
				Live:             live,
			})
			if !out.Served || out.ServedMockName != base.ServedMockName || out.Refused {
				t.Fatalf("NoOriginData/exact (LearningOn=true, OriginIncomplete=true) must match LearningOn=false: got %+v want served=%q", out, base.ServedMockName)
			}
			if len(out.LearnedPaths) != 0 {
				t.Fatalf("NoOriginData/exact must learn 0 paths when origin data is missing, got %v", out.LearnedPaths)
			}
		})

		t.Run("normal_answer_parity_when_origin_incomplete", func(t testRunner) {
			specs := []MockSpec{{
				Name:        "m-noorigin-id",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"request_id": "11111111-1111-4111-8111-111111111111", "tier": "gold"},
				ResponseTag: "ans-noorigin-id",
			}}
			live := LiveSpec{Body: map[string]any{"request_id": "22222222-2222-4222-8222-222222222222", "tier": "gold"}}
			base := a.runScenario(t, Scenario{
				Name:             "NoOriginData/id_learning_off",
				Scope:            ScopeOpenTest,
				LearningOn:       false,
				ListComplete:     true,
				OriginIncomplete: true,
				Specs:            specs,
				Live:             live,
			})
			out := a.runScenario(t, Scenario{
				Name:             "NoOriginData/id_learning_on",
				Scope:            ScopeOpenTest,
				LearningOn:       true,
				ListComplete:     true,
				OriginIncomplete: true,
				Specs:            specs,
				Live:             live,
			})
			if out.Served != base.Served || out.ServedMockName != base.ServedMockName || out.Refused != base.Refused {
				t.Fatalf("NoOriginData/id parity mismatch vs LearningOn=false: got %+v want %+v", out, base)
			}
			if len(out.LearnedPaths) != 0 {
				t.Fatalf("NoOriginData/id must learn 0 paths when origin data is missing, got %v", out.LearnedPaths)
			}
		})

		t.Run("drift_refused_without_learning_when_origin_incomplete", func(t testRunner) {
			specs := []MockSpec{{
				Name:        "m-noorigin-drift",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"region": "berlin", "tier": "gold"},
				ResponseTag: "ans-noorigin-drift",
			}}
			out := a.runScenario(t, Scenario{
				Name:             "NoOriginData/drift_learning_on",
				Scope:            ScopeOpenTest,
				LearningOn:       true,
				ListComplete:     true,
				OriginIncomplete: true,
				Specs:            specs,
				Live:             LiveSpec{Body: map[string]any{"region": "tokyo", "tier": "gold"}},
			})
			assertRefusedNoLearn(t, "NoOriginData/drift", out)
		})
	})

	t.Run("NestedJSONParam_ChangedWordLearnedAtExactLeafOnly", func(t testRunner) {
		if !a.SupportsNestedJSONParam {
			t.Skip("adapter does not declare SupportsNestedJSONParam")
			return
		}
		paramKey := a.nestedJSONParamField()
		tagPath := a.fieldPath(paramKey + ".tag")
		wholeParamPath := a.fieldPath(paramKey)

		t.Run("changed_leaf_learned_and_honored_sibling_stays_compared", func(t testRunner) {
			specs := []MockSpec{{
				Name:      "m-nested-json-1",
				Placement: PlacementOwnScope,
				Body: map[string]any{
					paramKey: `{"tag":"alpha","other":"stable"}`,
					"tier":   "gold",
				},
				ResponseTag: "ans-nested-json-1",
			}}
			out := a.runScenario(t, Scenario{
				Name:         "NestedJSONParam/learn_leaf",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				ListComplete: true,
				Specs:        specs,
				Live: LiveSpec{Body: map[string]any{
					paramKey: `{"tag":"beta","other":"stable"}`,
					"tier":   "gold",
				}},
			})
			if !out.Served || out.ServedMockName != "m-nested-json-1" || out.Refused {
				t.Fatalf("NestedJSONParam/learn_leaf must serve and learn exact leaf %q: %+v", tagPath, out)
			}
			if !outcomeLearnedLeaf(out, tagPath, paramKey+".tag") {
				t.Fatalf("NestedJSONParam/learn_leaf must learn exact leaf %q, got %v", tagPath, out.LearnedPaths)
			}
			for _, lp := range out.LearnedPaths {
				if strings.EqualFold(strings.TrimSpace(lp), wholeParamPath) || strings.EqualFold(strings.TrimSpace(lp), paramKey) {
					t.Fatalf("NestedJSONParam/learn_leaf must NOT open whole parameter %q, got %v", wholeParamPath, out.LearnedPaths)
				}
			}
			if out.UpdatedMock == nil {
				t.Fatalf("NestedJSONParam/learn_leaf must return stamped UpdatedMock")
			}
			rt := roundTripYAML(t, out.UpdatedMock)
			hasLeafMark := false
			for k := range rt.Spec.ReqBodyNoise {
				if pathMatchesLeaf(k, tagPath, paramKey+".tag") {
					hasLeafMark = true
				}
				if strings.EqualFold(strings.TrimSpace(k), wholeParamPath) || strings.EqualFold(strings.TrimSpace(k), paramKey) {
					t.Fatalf("NestedJSONParam/learn_leaf YAML round-trip opened whole parameter %q: %v", wholeParamPath, rt.Spec.ReqBodyNoise)
				}
			}
			if !hasLeafMark {
				t.Fatalf("NestedJSONParam/learn_leaf YAML round-trip lost leaf mark %q: %v", tagPath, rt.Spec.ReqBodyNoise)
			}

			// Next replay with learning off and a new value at the marked leaf must pass.
			replayOK := a.Execute(t.TestingT(), Scenario{
				Name:         "NestedJSONParam/replay_leaf_changed",
				Scope:        ScopeOpenTest,
				LearningOn:   false,
				ListComplete: true,
				Door:         doors[0],
				Mocks:        []*models.Mock{rt},
				Specs:        specs,
				Live: LiveSpec{Body: map[string]any{
					paramKey: `{"tag":"gamma","other":"stable"}`,
					"tier":   "gold",
				}},
			})
			if !replayOK.Served || replayOK.ServedMockName != "m-nested-json-1" || replayOK.Refused {
				t.Fatalf("NestedJSONParam/replay_leaf_changed must pass on marked leaf %q: %+v", tagPath, replayOK)
			}

			// Neighbouring leaf inside the same JSON parameter must stay compared and refuse drift.
			rtSibling := roundTripYAML(t, out.UpdatedMock)
			replaySibling := a.Execute(t.TestingT(), Scenario{
				Name:         "NestedJSONParam/replay_sibling_changed",
				Scope:        ScopeOpenTest,
				LearningOn:   false,
				ListComplete: true,
				Door:         doors[0],
				Mocks:        []*models.Mock{rtSibling},
				Specs:        specs,
				Live: LiveSpec{Body: map[string]any{
					paramKey: `{"tag":"alpha","other":"mutated"}`,
					"tier":   "gold",
				}},
			})
			if replaySibling.Served || !replaySibling.Refused {
				t.Fatalf("NestedJSONParam/replay_sibling_changed must refuse sibling drift inside %q: %+v", paramKey, replaySibling)
			}
		})

		t.Run("unreadable_json_in_param_refused_without_learning", func(t testRunner) {
			specs := []MockSpec{{
				Name:      "m-nested-json-bad",
				Placement: PlacementOwnScope,
				Body: map[string]any{
					paramKey: `{"tag":"alpha","other":"stable"}`,
					"tier":   "gold",
				},
				ResponseTag: "ans-nested-json-bad",
			}}
			out := a.runScenario(t, Scenario{
				Name:         "NestedJSONParam/malformed_json",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				ListComplete: true,
				Specs:        specs,
				Live: LiveSpec{Body: map[string]any{
					paramKey: `{"tag":"beta",`,
					"tier":   "gold",
				}},
			})
			assertRefusedNoLearn(t, "NestedJSONParam/malformed_json", out)
		})
	})

	t.Run("CapReached_IncompleteListRefusesLearning", func(t testRunner) {
		// 1 own-scope recording + 599 other-test recordings where the tail mock
		// owns the live value "virginia". A collector that caps below 600 must
		// report complete=false (refusing learning); an uncapped collector sees
		// the tail owner (refusing via UsedOtherTest). Only a cap that silently
		// truncates while reporting complete=true can wrongly learn.
		const totalOther = 599
		specs := make([]MockSpec, 0, totalOther+1)
		specs = append(specs, MockSpec{
			Name:        "m-cap-own",
			Placement:   PlacementOwnScope,
			Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
			ResponseTag: "ans-cap-own",
		})
		for i := 0; i < totalOther; i++ {
			val := fmt.Sprintf("city-%04d", i)
			if i == totalOther-1 {
				val = "virginia"
			}
			specs = append(specs, MockSpec{
				Name:        fmt.Sprintf("m-cap-other-%04d", i),
				Placement:   PlacementOtherTest,
				Body:        map[string]any{"region": val, "tier": "gold"},
				ResponseTag: fmt.Sprintf("ans-cap-%04d", i),
			})
		}
		out := a.runScenario(t, Scenario{
			Name:         "CapReached/600_mocks_tail_owner",
			Scope:        ScopePresentPause,
			LearningOn:   true,
			ListComplete: true,
			CapReached:   true,
			Specs:        specs,
			Live:         LiveSpec{Body: map[string]any{"region": "virginia", "tier": "gold"}},
		})
		assertRefusedNoLearn(t, "CapReached/600_mocks_tail_owner", out)
	})

	t.Run("CutValue_OversizedOrTruncatedValueRefused", func(t testRunner) {
		longPrefix := strings.Repeat("a", 5000)
		recVal := longPrefix + "-rec"
		liveVal := longPrefix + "-live"

		t.Run("cut_suffix_never_matches_learning_off", func(t testRunner) {
			specs := []MockSpec{{
				Name:        "m-cut-off",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"note": recVal, "tier": "gold"},
				ResponseTag: "ans-cut-off",
			}}
			out := a.runScenario(t, Scenario{
				Name:         "CutValue/learning_off_suffix_diff",
				Scope:        ScopeOpenTest,
				LearningOn:   false,
				ListComplete: true,
				Specs:        specs,
				Live:         LiveSpec{Body: map[string]any{"note": liveVal, "tier": "gold"}},
			})
			assertRefusedNoLearn(t, "CutValue/learning_off_suffix_diff", out)
		})

		t.Run("cut_value_never_learns_past_other_owner", func(t testRunner) {
			specs := []MockSpec{
				{
					Name:        "m-cut-own",
					Placement:   PlacementOwnScope,
					Body:        map[string]any{"note": recVal, "tier": "gold"},
					ResponseTag: "ans-cut-own",
				},
				{
					Name:        "m-cut-other",
					Placement:   PlacementOtherTest,
					Body:        map[string]any{"note": liveVal, "tier": "gold"},
					ResponseTag: "ans-cut-other",
				},
			}
			out := a.runScenario(t, Scenario{
				Name:         "CutValue/other_owner_past_cut",
				Scope:        ScopePresentPause,
				LearningOn:   true,
				ListComplete: true,
				Specs:        specs,
				Live:         LiveSpec{Body: map[string]any{"note": liveVal, "tier": "gold"}},
			})
			assertRefusedNoLearn(t, "CutValue/other_owner_past_cut", out)
		})

		t.Run("cut_sibling_change_blocks_learning_other_field", func(t testRunner) {
			custPrefix := "cust-" + strings.Repeat("x", 5000)
			specs := []MockSpec{{
				Name:      "m-cut-sib",
				Placement: PlacementOwnScope,
				Body: map[string]any{
					"region":      "frankfurt",
					"customer_id": custPrefix + "-alpha",
				},
				ResponseTag: "ans-cut-sib",
			}}
			out := a.runScenario(t, Scenario{
				Name:         "CutValue/sibling_diff_past_cut",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				ListComplete: true,
				Specs:        specs,
				Live: LiveSpec{Body: map[string]any{
					"region":      "virginia",
					"customer_id": custPrefix + "-beta",
				}},
			})
			assertRefusedNoLearn(t, "CutValue/sibling_diff_past_cut", out)
		})
	})

	t.Run("LoadError_FailedMockLoadBlocksLearning", func(t testRunner) {
		specs := []MockSpec{
			{
				Name:        "m-loaderr-own",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
				ResponseTag: "ans-loaderr-own",
			},
			{
				Name:        "m-loaderr-broken",
				Placement:   PlacementOtherTest,
				RawBody:     []byte("{corrupted-unreadable-payload"),
				LoadError:   true,
				ResponseTag: "ans-loaderr-broken",
			},
		}
		out := a.runScenario(t, Scenario{
			Name:         "LoadError/failed_sibling_load",
			Scope:        ScopeOpenTest,
			LearningOn:   true,
			ListComplete: true,
			Specs:        specs,
			Live:         LiveSpec{Body: map[string]any{"region": "virginia", "tier": "gold"}},
		})
		assertRefusedNoLearn(t, "LoadError/failed_sibling_load", out)
	})

	t.Run("ColdCallers200_ConcurrentSingleScanAndRaceSafe", func(t testRunner) {
		const (
			coldCallers = 200
			waveID      = "cold-wave-200"
		)
		specs := make([]MockSpec, 0, 64)
		specs = append(specs, MockSpec{
			Name:        "m-cold-own",
			Placement:   PlacementOwnScope,
			Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
			ResponseTag: "ans-cold-own",
		})
		for i := 0; i < 63; i++ {
			val := fmt.Sprintf("cold-%03d", i)
			if i == 62 {
				val = "virginia"
			}
			specs = append(specs, MockSpec{
				Name:        fmt.Sprintf("m-cold-other-%03d", i),
				Placement:   PlacementOtherTest,
				Body:        map[string]any{"region": val, "tier": "gold"},
				ResponseTag: fmt.Sprintf("ans-cold-%03d", i),
			})
		}
		sharedMocks := a.buildMocks(t, specs)
		results := make([]Outcome, coldCallers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(coldCallers)
		for i := 0; i < coldCallers; i++ {
			i := i
			go func() {
				defer wg.Done()
				<-start
				results[i] = a.Execute(t.TestingT(), Scenario{
					Name:         "ColdCallers200/wave",
					Scope:        ScopePresentPause,
					LearningOn:   true,
					ListComplete: true,
					ColdWaveID:   waveID,
					Door:         doors[0],
					Mocks:        sharedMocks,
					Specs:        specs,
					Live:         LiveSpec{Body: map[string]any{"region": "virginia", "tier": "gold"}},
				})
			}()
		}
		close(start)
		wg.Wait()

		for i, out := range results {
			if out.Served || !out.Refused || len(out.LearnedPaths) > 0 || (out.UpdatedMock != nil && hasAnyLearnedStamp(out.UpdatedMock)) {
				t.Fatalf("ColdCallers200 caller %d wrongly served or learned: %+v", i, out)
			}
		}
		if a.ColdWaveScanCount != nil {
			if scans := a.ColdWaveScanCount(waveID); scans > 2 {
				t.Fatalf("ColdCallers200 stampede: %d cold scans for 200 concurrent callers (want <= 2)", scans)
			}
		}
	})

	t.Run("OtherPauseRecording_NeverTreatedAsOwnScope", func(t testRunner) {
		t.Run("other_pause_owns_live_value_blocks_learning", func(t testRunner) {
			specs := []MockSpec{
				{
					Name:        "m-op-own-pause",
					Placement:   PlacementOwnScope,
					Body:        map[string]any{"lane": "blue", "region": "eu"},
					ResponseTag: "ans-op-own",
				},
				{
					Name:        "m-op-other-pause",
					Placement:   PlacementOtherPause,
					Body:        map[string]any{"lane": "green", "region": "us"},
					ResponseTag: "ans-op-other",
				},
			}
			out := a.runScenario(t, Scenario{
				Name:         "OtherPause/owns_live_value",
				Scope:        ScopePresentPause,
				LearningOn:   true,
				ListComplete: true,
				Specs:        specs,
				Live:         LiveSpec{Body: map[string]any{"lane": "green", "region": "eu"}},
			})
			assertRefusedNoLearn(t, "OtherPause/owns_live_value", out)
		})

		t.Run("other_pause_alone_never_learned_or_served", func(t testRunner) {
			specs := []MockSpec{{
				Name:        "m-op-only-other",
				Placement:   PlacementOtherPause,
				Body:        map[string]any{"lane": "blue", "region": "eu"},
				ResponseTag: "ans-op-only",
			}}
			out := a.runScenario(t, Scenario{
				Name:         "OtherPause/alone",
				Scope:        ScopePresentPause,
				LearningOn:   true,
				ListComplete: true,
				Specs:        specs,
				Live:         LiveSpec{Body: map[string]any{"lane": "green", "region": "eu"}},
			})
			assertRefusedNoLearn(t, "OtherPause/alone", out)
		})

		t.Run("other_test_recording_never_own_scope_in_pause", func(t testRunner) {
			specs := []MockSpec{{
				Name:        "m-op-from-test",
				Placement:   PlacementOtherTest,
				Body:        map[string]any{"lane": "blue", "region": "eu"},
				ResponseTag: "ans-op-test",
			}}
			out := a.runScenario(t, Scenario{
				Name:         "OtherPause/test_recording_in_pause",
				Scope:        ScopePresentPause,
				LearningOn:   true,
				ListComplete: true,
				Specs:        specs,
				Live:         LiveSpec{Body: map[string]any{"lane": "green", "region": "eu"}},
			})
			assertRefusedNoLearn(t, "OtherPause/test_recording_in_pause", out)
		})
	})

	t.Run("SuffixCollidingFieldName_NeverCrossMatches", func(t testRunner) {
		topTagPath := a.fieldPath("tag")
		metaTagPath := a.fieldPath("meta.tag")

		t.Run("learned_meta_tag_never_excuses_top_tag", func(t testRunner) {
			spec := MockSpec{
				Name:      "m-suf-meta",
				Placement: PlacementOwnScope,
				Body: map[string]any{
					"tag":  "alpha",
					"meta": map[string]any{"tag": "one"},
					"tier": "gold",
				},
				ResponseTag: "ans-suf-meta",
			}
			learnOut := a.runScenario(t, Scenario{
				Name:         "SuffixCollide/learn_meta_tag",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				ListComplete: true,
				Specs:        []MockSpec{spec},
				Live: LiveSpec{Body: map[string]any{
					"tag":  "alpha",
					"meta": map[string]any{"tag": "two"},
					"tier": "gold",
				}},
			})
			assertServedWithLearnedLeaf(t, "SuffixCollide/learn_meta_tag", learnOut, spec.Name, metaTagPath, "meta.tag")
			for _, lp := range learnOut.LearnedPaths {
				if strings.EqualFold(strings.TrimSpace(lp), topTagPath) || strings.EqualFold(strings.TrimSpace(lp), "tag") {
					t.Fatalf("SuffixCollide/learn_meta_tag: wrongly learned top-level %q alongside %q: %v", topTagPath, metaTagPath, learnOut.LearnedPaths)
				}
			}
			saved := roundTripYAML(t, learnOut.UpdatedMock)
			replayDiffTop := a.runScenario(t, Scenario{
				Name:         "SuffixCollide/meta_tag_must_not_excuse_top_tag",
				Scope:        ScopeOpenTest,
				LearningOn:   false,
				ListComplete: true,
				Mocks:        []*models.Mock{saved},
				Specs:        []MockSpec{spec},
				Live: LiveSpec{Body: map[string]any{
					"tag":  "beta",
					"meta": map[string]any{"tag": "three"},
					"tier": "gold",
				}},
			})
			assertRefusedNoLearn(t, "SuffixCollide/meta_tag_must_not_excuse_top_tag", replayDiffTop)
		})

		t.Run("learned_top_tag_never_excuses_meta_tag", func(t testRunner) {
			spec := MockSpec{
				Name:      "m-suf-top",
				Placement: PlacementOwnScope,
				Body: map[string]any{
					"tag":  "alpha",
					"meta": map[string]any{"tag": "one"},
					"tier": "gold",
				},
				ResponseTag: "ans-suf-top",
			}
			learnOut := a.runScenario(t, Scenario{
				Name:         "SuffixCollide/learn_top_tag",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				ListComplete: true,
				Specs:        []MockSpec{spec},
				Live: LiveSpec{Body: map[string]any{
					"tag":  "beta",
					"meta": map[string]any{"tag": "one"},
					"tier": "gold",
				}},
			})
			assertServedWithLearnedLeaf(t, "SuffixCollide/learn_top_tag", learnOut, spec.Name, topTagPath, "tag")
			saved := roundTripYAML(t, learnOut.UpdatedMock)
			replayDiffMeta := a.runScenario(t, Scenario{
				Name:         "SuffixCollide/top_tag_must_not_excuse_meta_tag",
				Scope:        ScopeOpenTest,
				LearningOn:   false,
				ListComplete: true,
				Mocks:        []*models.Mock{saved},
				Specs:        []MockSpec{spec},
				Live: LiveSpec{Body: map[string]any{
					"tag":  "gamma",
					"meta": map[string]any{"tag": "two"},
					"tier": "gold",
				}},
			})
			assertRefusedNoLearn(t, "SuffixCollide/top_tag_must_not_excuse_meta_tag", replayDiffMeta)
		})
	})

	t.Run("EncodedJSONInHexOrBase64_NeverOpensWholeContainerOrLeaksSibling", func(t testRunner) {
		encodings := []struct {
			name   string
			encode func(string) string
		}{
			{
				name: "hex",
				encode: func(s string) string {
					return hex.EncodeToString([]byte(s))
				},
			},
			{
				name: "base64",
				encode: func(s string) string {
					return base64.StdEncoding.EncodeToString([]byte(s))
				},
			},
		}
		blobPath := a.fieldPath("blob")
		blobTagPath := a.fieldPath("blob.tag")

		for _, enc := range encodings {
			enc := enc
			t.Run(enc.name+"_changed_leaf_never_opens_whole_container_or_sibling", func(t testRunner) {
				recInner := `{"tag":"alpha","account":"acct-1"}`
				liveSameSib := `{"tag":"beta","account":"acct-1"}`
				liveDiffSib := `{"tag":"gamma","account":"acct-2"}`
				liveNextTag := `{"tag":"delta","account":"acct-1"}`

				spec := MockSpec{
					Name:      "m-enc-" + enc.name,
					Placement: PlacementOwnScope,
					Body: map[string]any{
						"blob": enc.encode(recInner),
						"tier": "gold",
					},
					ResponseTag: "ans-enc-" + enc.name,
				}
				out := a.runScenario(t, Scenario{
					Name:         "EncodedJSON/" + enc.name + "_learn",
					Scope:        ScopeOpenTest,
					LearningOn:   true,
					ListComplete: true,
					Specs:        []MockSpec{spec},
					Live: LiveSpec{Body: map[string]any{
						"blob": enc.encode(liveSameSib),
						"tier": "gold",
					}},
				})
				// Two valid outcomes: (A) fail closed (refuse without learning), or
				// (B) unwrap and learn ONLY the exact nested leaf blob.tag (never
				// the whole container blob, and sibling account stays compared).
				if !out.Served {
					assertRefusedNoLearn(t, "EncodedJSON/"+enc.name+"_refuse", out)
					return
				}
				for _, lp := range out.LearnedPaths {
					if pathMatchesLeaf(lp, blobPath, "blob") {
						t.Fatalf("EncodedJSON/%s: wrongly learned whole encoded-JSON container %q (paths=%v)", enc.name, lp, out.LearnedPaths)
					}
				}
				assertServedWithLearnedLeaf(t, "EncodedJSON/"+enc.name+"_leaf", out, spec.Name, blobTagPath, "blob.tag")

				saved := roundTripYAML(t, out.UpdatedMock)
				replayDiffSib := a.runScenario(t, Scenario{
					Name:         "EncodedJSON/" + enc.name + "_sibling_refused",
					Scope:        ScopeOpenTest,
					LearningOn:   false,
					ListComplete: true,
					Mocks:        []*models.Mock{saved},
					Specs:        []MockSpec{spec},
					Live: LiveSpec{Body: map[string]any{
						"blob": enc.encode(liveDiffSib),
						"tier": "gold",
					}},
				})
				assertRefusedNoLearn(t, "EncodedJSON/"+enc.name+"_sibling_refused", replayDiffSib)

				replaySameSib := a.runScenario(t, Scenario{
					Name:         "EncodedJSON/" + enc.name + "_leaf_honored",
					Scope:        ScopeOpenTest,
					LearningOn:   false,
					ListComplete: true,
					Mocks:        []*models.Mock{saved},
					Specs:        []MockSpec{spec},
					Live: LiveSpec{Body: map[string]any{
						"blob": enc.encode(liveNextTag),
						"tier": "gold",
					}},
				})
				if !replaySameSib.Served || replaySameSib.ServedMockName != spec.Name {
					t.Fatalf("EncodedJSON/%s: exact leaf mark not honored on learning-off replay: %+v", enc.name, replaySameSib)
				}
			})

			t.Run(enc.name+"_who_field_inside_encoded_json_refused", func(t testRunner) {
				recInner := `{"customer_id":"cust-a","tier":"gold"}`
				liveInner := `{"customer_id":"cust-b","tier":"gold"}`
				specs := []MockSpec{{
					Name:      "m-enc-who-" + enc.name,
					Placement: PlacementOwnScope,
					Body: map[string]any{
						"blob": enc.encode(recInner),
						"tier": "gold",
					},
					ResponseTag: "ans-enc-who-" + enc.name,
				}}
				out := a.runScenario(t, Scenario{
					Name:         "EncodedJSON/" + enc.name + "_who",
					Scope:        ScopeOpenTest,
					LearningOn:   true,
					ListComplete: true,
					Specs:        specs,
					Live: LiveSpec{Body: map[string]any{
						"blob": enc.encode(liveInner),
						"tier": "gold",
					}},
				})
				assertRefusedNoLearn(t, "EncodedJSON/"+enc.name+"_who", out)
			})
		}
	})

	// A refused or unanswered background call inside an open test
	// MUST NOT switch learning off for the whole test (background calls are
	// exempt from tainting the open test's dirty flag). A non-background
	// refusal inside the open test MUST still disable learning.
	t.Run("BackgroundRefusedOrUnansweredInsideOpenTest_NeverSwitchesLearningOff", func(t testRunner) {
		t.Run("refused_background_call_inside_open_test_still_learns", func(t testRunner) {
			specs := []MockSpec{{
				Name:        "m-bgref-open",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
				ResponseTag: "ans-bgref-open",
			}}
			out := a.runScenario(t, Scenario{
				Name:         "BackgroundInsideOpenTest/refused_background",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				LearnEnded:   false,
				TestDirty:    false,
				ListComplete: true,
				BackgroundEvents: []BackgroundCallEvent{{
					ShapeKey:       "bg|get row=never-recorded-customer",
					Refused:        true,
					BackgroundHint: true,
				}},
				Specs: specs,
				Live:  LiveSpec{Body: map[string]any{"region": "virginia", "tier": "gold"}},
			})
			assertServedWithLearnedLeaf(t, "BackgroundInsideOpenTest/refused_background", out, specs[0].Name, regionPath, "region")
		})

		t.Run("unanswered_background_call_inside_open_test_still_learns", func(t testRunner) {
			specs := []MockSpec{{
				Name:        "m-bgunans-open",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
				ResponseTag: "ans-bgunans-open",
			}}
			out := a.runScenario(t, Scenario{
				Name:         "BackgroundInsideOpenTest/unanswered_background",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				LearnEnded:   false,
				TestDirty:    false,
				ListComplete: true,
				BackgroundEvents: []BackgroundCallEvent{{
					ShapeKey:       "",
					Refused:        false,
					BackgroundHint: true,
				}},
				Specs: specs,
				Live:  LiveSpec{Body: map[string]any{"region": "virginia", "tier": "gold"}},
			})
			assertServedWithLearnedLeaf(t, "BackgroundInsideOpenTest/unanswered_background", out, specs[0].Name, regionPath, "region")
		})

		t.Run("non_background_refusal_inside_open_test_still_stops_learning", func(t testRunner) {
			specs := []MockSpec{{
				Name:        "m-nonbg-dirty",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
				ResponseTag: "ans-nonbg-dirty",
			}}
			out := a.runScenario(t, Scenario{
				Name:         "BackgroundInsideOpenTest/non_background_refusal",
				Scope:        ScopeOpenTest,
				LearningOn:   true,
				LearnEnded:   false,
				TestDirty:    true,
				ListComplete: true,
				Specs:        specs,
				Live:         LiveSpec{Body: map[string]any{"region": "virginia", "tier": "gold"}},
			})
			assertRefusedNoLearn(t, "BackgroundInsideOpenTest/non_background_refusal", out)
		})
	})

	// Row A: Set changes during learning must empty any set-wide learning cache
	// in both directions (dropping removed other-test owners and picking up
	// newly added other-test owners).
	t.Run("SetChangesDuringLearning_CacheEmptiedOnRestage", func(t testRunner) {
		const (
			ownOrderRef   = "3f2504e0-4f89-11d3-9a0c-0305e82c3301"
			otherOrderRef = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
			freshOrderRef = "c4ca4238-a0b9-4382-8dcc-509a6f75849b"
		)

		t.Run("set_change_drops_old_other_test_owner", func(t testRunner) {
			const (
				sessID = "lk-setchange-drop"
				waveID = "lk-wave-setchange-drop"
			)
			set1Specs := []MockSpec{
				{
					Name:        "m-sc1-own",
					Placement:   PlacementOwnScope,
					Body:        map[string]any{"order_ref": ownOrderRef, "tier": "gold"},
					ResponseTag: "ans-sc1-own",
				},
				{
					Name:        "m-sc1-other",
					Placement:   PlacementOtherTest,
					Body:        map[string]any{"order_ref": otherOrderRef, "tier": "gold"},
					ResponseTag: "ans-sc1-other",
				},
			}
			out1 := a.runScenario(t, Scenario{
				Name:          "SetChangesDuringLearning/drop_set1",
				Scope:         ScopeOpenTest,
				LearningOn:    true,
				ListComplete:  true,
				SessionID:     sessID,
				SetGeneration: 1,
				ColdWaveID:    waveID,
				Door:          doors[0],
				Specs:         set1Specs,
				Live:          LiveSpec{Body: map[string]any{"order_ref": otherOrderRef, "tier": "gold"}},
			})
			assertRefusedNoLearn(t, "SetChangesDuringLearning/drop_set1", out1)

			// Set 2 removes m-sc1-other; stale cached owner otherOrderRef must be gone.
			set2Specs := []MockSpec{{
				Name:        "m-sc2-own",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"order_ref": ownOrderRef, "tier": "gold"},
				ResponseTag: "ans-sc2-own",
			}}
			out2 := a.runScenario(t, Scenario{
				Name:          "SetChangesDuringLearning/drop_set2",
				Scope:         ScopeOpenTest,
				LearningOn:    true,
				ListComplete:  true,
				SessionID:     sessID,
				SetGeneration: 2,
				ColdWaveID:    waveID,
				Door:          doors[0],
				Specs:         set2Specs,
				Live:          LiveSpec{Body: map[string]any{"order_ref": otherOrderRef, "tier": "gold"}},
			})
			assertServed(t, "SetChangesDuringLearning/drop_set2", out2, "m-sc2-own")
		})

		t.Run("set_change_picks_up_new_other_test_owner", func(t testRunner) {
			const (
				sessID = "lk-setchange-add"
				waveID = "lk-wave-setchange-add"
			)
			set1Specs := []MockSpec{{
				Name:        "m-sa1-own",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"order_ref": ownOrderRef, "tier": "gold"},
				ResponseTag: "ans-sa1-own",
			}}
			out1 := a.runScenario(t, Scenario{
				Name:          "SetChangesDuringLearning/add_set1",
				Scope:         ScopeOpenTest,
				LearningOn:    true,
				ListComplete:  true,
				SessionID:     sessID,
				SetGeneration: 1,
				ColdWaveID:    waveID,
				Door:          doors[0],
				Specs:         set1Specs,
				Live:          LiveSpec{Body: map[string]any{"order_ref": freshOrderRef, "tier": "gold"}},
			})
			assertServed(t, "SetChangesDuringLearning/add_set1", out1, "m-sa1-own")

			// Set 2 adds m-sa2-other owning otherOrderRef; set cache must be rebuilt.
			set2Specs := []MockSpec{
				{
					Name:        "m-sa2-own",
					Placement:   PlacementOwnScope,
					Body:        map[string]any{"order_ref": ownOrderRef, "tier": "gold"},
					ResponseTag: "ans-sa2-own",
				},
				{
					Name:        "m-sa2-other",
					Placement:   PlacementOtherTest,
					Body:        map[string]any{"order_ref": otherOrderRef, "tier": "gold"},
					ResponseTag: "ans-sa2-other",
				},
			}
			out2 := a.runScenario(t, Scenario{
				Name:          "SetChangesDuringLearning/add_set2",
				Scope:         ScopeOpenTest,
				LearningOn:    true,
				ListComplete:  true,
				SessionID:     sessID,
				SetGeneration: 2,
				ColdWaveID:    waveID,
				Door:          doors[0],
				Specs:         set2Specs,
				Live:          LiveSpec{Body: map[string]any{"order_ref": otherOrderRef, "tier": "gold"}},
			})
			assertRefusedNoLearn(t, "SetChangesDuringLearning/add_set2", out2)
		})

		t.Run("pause_set_change_drops_old_plain_word_owner", func(t testRunner) {
			const (
				sessID = "lk-setchange-pause-drop"
				waveID = "lk-wave-setchange-pause-drop"
			)
			set1Specs := []MockSpec{
				{
					Name:        "m-scp1-own",
					Placement:   PlacementOwnScope,
					Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
					ResponseTag: "ans-scp1-own",
				},
				{
					Name:        "m-scp1-other",
					Placement:   PlacementOtherTest,
					Body:        map[string]any{"region": "virginia", "tier": "gold"},
					ResponseTag: "ans-scp1-other",
				},
			}
			out1 := a.runScenario(t, Scenario{
				Name:          "SetChangesDuringLearning/pause_drop_set1",
				Scope:         ScopePresentPause,
				LearningOn:    true,
				ListComplete:  true,
				SessionID:     sessID,
				SetGeneration: 1,
				ColdWaveID:    waveID,
				Door:          doors[0],
				Specs:         set1Specs,
				Live:          LiveSpec{Body: map[string]any{"region": "virginia", "tier": "gold"}},
			})
			assertRefusedNoLearn(t, "SetChangesDuringLearning/pause_drop_set1", out1)

			set2Specs := []MockSpec{{
				Name:        "m-scp2-own",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
				ResponseTag: "ans-scp2-own",
			}}
			out2 := a.runScenario(t, Scenario{
				Name:          "SetChangesDuringLearning/pause_drop_set2",
				Scope:         ScopePresentPause,
				LearningOn:    true,
				ListComplete:  true,
				SessionID:     sessID,
				SetGeneration: 2,
				ColdWaveID:    waveID,
				Door:          doors[0],
				Specs:         set2Specs,
				Live:          LiveSpec{Body: map[string]any{"region": "virginia", "tier": "gold"}},
			})
			assertServedWithLearnedLeaf(t, "SetChangesDuringLearning/pause_drop_set2", out2, "m-scp2-own", regionPath, "region")
		})
	})

	// Row B: A failed set load must block learning on the failing call, MUST NOT
	// be cached, and the very next call on the same store/set generation must
	// reload cleanly and learn.
	t.Run("LoadFailsOnceThenWorks_FailedLoadNeverCached", func(t testRunner) {
		const (
			sessID = "lk-load-fail-once"
			waveID = "lk-wave-load-fail-once"
		)
		failSpecs := []MockSpec{
			{
				Name:        "m-lfo-own",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
				ResponseTag: "ans-lfo-own",
			},
			{
				Name:        "m-lfo-broken",
				Placement:   PlacementOtherTest,
				RawBody:     []byte("{corrupted-transient-load-error"),
				LoadError:   true,
				ResponseTag: "ans-lfo-broken",
			},
		}
		out1 := a.runScenario(t, Scenario{
			Name:          "LoadFailsOnceThenWorks/first_load_fails",
			Scope:         ScopeOpenTest,
			LearningOn:    true,
			ListComplete:  true,
			SessionID:     sessID,
			SetGeneration: 1,
			ColdWaveID:    waveID,
			Door:          doors[0],
			Specs:         failSpecs,
			Live:          LiveSpec{Body: map[string]any{"region": "virginia", "tier": "gold"}},
		})
		assertRefusedNoLearn(t, "LoadFailsOnceThenWorks/first_load_fails", out1)

		okSpecs := []MockSpec{
			{
				Name:        "m-lfo-own",
				Placement:   PlacementOwnScope,
				Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
				ResponseTag: "ans-lfo-own",
			},
			{
				Name:        "m-lfo-healthy",
				Placement:   PlacementOtherTest,
				Body:        map[string]any{"region": "berlin", "tier": "gold"},
				ResponseTag: "ans-lfo-healthy",
			},
		}
		out2 := a.runScenario(t, Scenario{
			Name:          "LoadFailsOnceThenWorks/second_load_succeeds",
			Scope:         ScopeOpenTest,
			LearningOn:    true,
			ListComplete:  true,
			SessionID:     sessID,
			SetGeneration: 1,
			ColdWaveID:    waveID,
			Door:          doors[0],
			Specs:         okSpecs,
			Live:          LiveSpec{Body: map[string]any{"region": "virginia", "tier": "gold"}},
		})
		assertServedWithLearnedLeaf(t, "LoadFailsOnceThenWorks/second_load_succeeds", out2, "m-lfo-own", regionPath, "region")
	})

	// Row C: First caller cancels while 199 peer callers wait on the shared cold
	// set-cache load. Cancelling caller 0 MUST NOT kill or poison the 199 peers,
	// and the shared load must stay coalesced (<= 2 scans).
	t.Run("FirstCallerCancels_199PeersWaitAndSucceed", func(t testRunner) {
		const (
			totalCallers = 200
			sessID       = "lk-cancel-leader-200"
			waveID       = "lk-wave-cancel-leader-200"
		)
		specs := []MockSpec{
			{
				Name:        "m-cl-own",
				Placement:   PlacementOwnScope,
				Reusable:    true,
				Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
				ResponseTag: "ans-cl-own",
			},
			{
				Name:        "m-cl-other-0",
				Placement:   PlacementOtherTest,
				Body:        map[string]any{"region": "berlin", "tier": "gold"},
				ResponseTag: "ans-cl-other-0",
			},
		}
		sharedMocks := a.buildMocks(t, specs)
		tt := t.TestingT()

		results := make([]Outcome, totalCallers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(totalCallers)
		for i := 0; i < totalCallers; i++ {
			idx := i
			go func() {
				defer wg.Done()
				<-start
				results[idx] = a.Execute(tt, Scenario{
					Name:          fmt.Sprintf("FirstCallerCancels/caller_%03d", idx),
					Scope:         ScopeOpenTest,
					LearningOn:    true,
					ListComplete:  true,
					SessionID:     sessID,
					SetGeneration: 1,
					ColdWaveID:    waveID,
					CancelCaller:  idx == 0,
					Door:          doors[0],
					Mocks:         sharedMocks,
					Specs:         specs,
					Live: LiveSpec{Body: map[string]any{
						"region": "virginia",
						"tier":   "gold",
					}},
				})
			}()
		}
		close(start)
		wg.Wait()

		for i := 1; i < totalCallers; i++ {
			assertServedWithLearnedLeaf(t, fmt.Sprintf("FirstCallerCancels/peer_%03d", i), results[i], "m-cl-own", regionPath, "region")
		}
		if a.ColdWaveScanCount != nil {
			if scans := a.ColdWaveScanCount(waveID); scans > 2 {
				t.Fatalf("FirstCallerCancels stampede: %d cold scans for 1 cancelled + 199 waiting callers (want <= 2)", scans)
			}
		}
	})

	// Row D: The served recording carries the learned mark (on an immutable copy
	// that survives YAML round-trip without mutating the input slice element)
	// and a single-use own recording is consumed strictly once (sequentially and
	// under concurrent contention).
	t.Run("ServedRecordingCarriesMarkAndConsumedOnce", func(t testRunner) {
		t.Run("sequential_served_carries_mark_and_second_call_refused", func(t testRunner) {
			const sessID = "lk-mark-consume-seq"
			specs := []MockSpec{{
				Name:        "m-once-seq",
				Placement:   PlacementOwnScope,
				Reusable:    false,
				Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
				ResponseTag: "ans-once-seq",
			}}
			built := a.buildMocks(t, specs)
			orig := built[0]

			out1 := a.runScenario(t, Scenario{
				Name:          "ServedCarriesMarkAndConsumedOnce/call1",
				Scope:         ScopeOpenTest,
				LearningOn:    true,
				ListComplete:  true,
				SessionID:     sessID,
				SetGeneration: 1,
				Door:          doors[0],
				Mocks:         built,
				Specs:         specs,
				Live:          LiveSpec{Body: map[string]any{"region": "virginia", "tier": "gold"}},
			})
			assertServedWithLearnedLeaf(t, "ServedCarriesMarkAndConsumedOnce/call1", out1, "m-once-seq", regionPath, "region")
			if out1.UpdatedMock == orig {
				t.Fatalf("ServedCarriesMarkAndConsumedOnce/call1: UpdatedMock aliases input *models.Mock (must return finished stamped copy)")
			}
			if hasAnyLearnedStamp(orig) || len(orig.Spec.ReqBodyNoise) > 0 {
				t.Fatalf("ServedCarriesMarkAndConsumedOnce/call1: input *models.Mock mutated in place: meta=%v noise=%v", orig.Spec.Metadata, orig.Spec.ReqBodyNoise)
			}
			saved := roundTripYAML(t, out1.UpdatedMock)
			if !hasAnyLearnedStamp(saved) || !outcomeLearnedLeaf(Outcome{UpdatedMock: saved}, regionPath, "region") {
				t.Fatalf("ServedCarriesMarkAndConsumedOnce/call1: learned mark lost on YAML round-trip: meta=%v noise=%v", saved.Spec.Metadata, saved.Spec.ReqBodyNoise)
			}

			// Second call on the same SessionID must NOT reuse the already-consumed single-use recording.
			out2 := a.runScenario(t, Scenario{
				Name:          "ServedCarriesMarkAndConsumedOnce/call2_must_refuse",
				Scope:         ScopeOpenTest,
				LearningOn:    true,
				ListComplete:  true,
				SessionID:     sessID,
				SetGeneration: 1,
				Door:          doors[0],
				Mocks:         built,
				Specs:         specs,
				Live:          LiveSpec{Body: map[string]any{"region": "oregon", "tier": "gold"}},
			})
			assertRefusedNoLearn(t, "ServedCarriesMarkAndConsumedOnce/call2_must_refuse", out2)
		})

		t.Run("concurrent_16_callers_consumed_strictly_once_with_mark", func(t testRunner) {
			racerRegions := []string{
				"virginia", "oregon", "tokyo", "london",
				"dublin", "sydney", "mumbai", "seoul",
				"osaka", "paris", "zurich", "milan",
				"stockholm", "bahrain", "capetown", "jakarta",
			}
			const sessID = "lk-mark-consume-race"
			specs := []MockSpec{{
				Name:        "m-once-race",
				Placement:   PlacementOwnScope,
				Reusable:    false,
				Body:        map[string]any{"region": "frankfurt", "tier": "gold"},
				ResponseTag: "ans-once-race",
			}}
			built := a.buildMocks(t, specs)
			tt := t.TestingT()

			results := make([]Outcome, len(racerRegions))
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(len(racerRegions))
			for i, reg := range racerRegions {
				idx := i
				regionVal := reg
				go func() {
					defer wg.Done()
					<-start
					results[idx] = a.Execute(tt, Scenario{
						Name:          fmt.Sprintf("ServedCarriesMarkAndConsumedOnce/racer_%02d", idx),
						Scope:         ScopeOpenTest,
						LearningOn:    true,
						ListComplete:  true,
						SessionID:     sessID,
						SetGeneration: 1,
						Door:          doors[0],
						Mocks:         built,
						Specs:         specs,
						Live: LiveSpec{Body: map[string]any{
							"region": regionVal,
							"tier":   "gold",
						}},
					})
				}()
			}
			close(start)
			wg.Wait()

			servedIdx := -1
			servedCount := 0
			for i, out := range results {
				if out.Served {
					servedCount++
					servedIdx = i
				}
			}
			if servedCount != 1 {
				t.Fatalf("ServedCarriesMarkAndConsumedOnce/race: served %d/%d callers on single-use recording (want strictly 1)", servedCount, len(racerRegions))
			}
			assertServedWithLearnedLeaf(t, "ServedCarriesMarkAndConsumedOnce/race_winner", results[servedIdx], "m-once-race", regionPath, "region")
		})
	})
}

// PlacementPresentOrOwn returns PlacementOwnScope; helper for readability.
func PlacementPresentOrOwn(_ Scope) Placement {
	return PlacementOwnScope
}

// FormatRefusal formats a diagnostic refusal string naming field and both values.
func FormatRefusal(field, recVal, liveVal string) string {
	return fmt.Sprintf("refused: field %s changed (%q -> %q)", field, recVal, liveVal)
}
