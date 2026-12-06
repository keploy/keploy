package models

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestPropagatedHeaderStampRoundTripAndOmitEmpty(t *testing.T) {
	// Omitted when nil so pre-feature mappings files stay unchanged.
	plain := Mapping{Version: "api.keploy.io/v1beta1", Kind: "Mapping", TestSetID: "test-set-0"}
	rawJSON, err := json.Marshal(plain)
	if err != nil {
		t.Fatalf("json.Marshal plain: %v", err)
	}
	if strings.Contains(string(rawJSON), "propagatedHeaderStamp") {
		t.Fatalf("expected omitted propagatedHeaderStamp in JSON, got %s", rawJSON)
	}
	rawYAML, err := yaml.Marshal(plain)
	if err != nil {
		t.Fatalf("yaml.Marshal plain: %v", err)
	}
	if strings.Contains(string(rawYAML), "propagatedHeaderStamp") {
		t.Fatalf("expected omitted propagatedHeaderStamp in YAML, got %s", rawYAML)
	}

	// Populated stamp (including UniversalAgentHeaders) round-trips cleanly across JSON and YAML.
	stamped := Mapping{
		Version:   "api.keploy.io/v1beta1",
		Kind:      "Mapping",
		TestSetID: "test-set-0",
		PropagatedHeaderStamp: &PropagatedHeaderStamp{
			Status:                PropagatedHeaderStampStatusStamped,
			StampedAt:             "2026-11-30T14:00:00Z",
			MarkedMocks:           12,
			UniversalAgentHeaders: []string{"elastic-apm-traceparent", "x-sampled"},
		},
	}
	bJSON, err := json.Marshal(stamped)
	if err != nil {
		t.Fatalf("json.Marshal stamped: %v", err)
	}
	var fromJSON Mapping
	if err := json.Unmarshal(bJSON, &fromJSON); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if !reflect.DeepEqual(fromJSON.PropagatedHeaderStamp, stamped.PropagatedHeaderStamp) {
		t.Fatalf("JSON round-trip = %+v, want %+v", fromJSON.PropagatedHeaderStamp, stamped.PropagatedHeaderStamp)
	}

	bYAML, err := yaml.Marshal(stamped)
	if err != nil {
		t.Fatalf("yaml.Marshal stamped: %v", err)
	}
	var fromYAML Mapping
	if err := yaml.Unmarshal(bYAML, &fromYAML); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	if !reflect.DeepEqual(fromYAML.PropagatedHeaderStamp, stamped.PropagatedHeaderStamp) {
		t.Fatalf("YAML round-trip = %+v, want %+v", fromYAML.PropagatedHeaderStamp, stamped.PropagatedHeaderStamp)
	}

	// Clone deep-copies UniversalAgentHeaders without aliasing the backing array.
	cloned := stamped.PropagatedHeaderStamp.Clone()
	cloned.UniversalAgentHeaders[0] = "mutated"
	if stamped.PropagatedHeaderStamp.UniversalAgentHeaders[0] != "elastic-apm-traceparent" {
		t.Fatal("PropagatedHeaderStamp.Clone aliased UniversalAgentHeaders slice")
	}
	if (*PropagatedHeaderStamp)(nil).Clone() != nil {
		t.Fatal("nil Clone should return nil")
	}
}

func TestExcusedAbsentHeaderSummaryRuleReasonAndFilterParams(t *testing.T) {
	// Legacy summary without Rule/Reason omits both keys.
	legacy := ExcusedAbsentHeaderSummary{Name: "x-tenant-id", Calls: 2}
	bLegacy, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("json.Marshal legacy: %v", err)
	}
	if strings.Contains(string(bLegacy), "rule") || strings.Contains(string(bLegacy), "reason") {
		t.Fatalf("expected legacy summary to omit rule/reason, got %s", bLegacy)
	}

	// Populated Rule/Reason round-trips across JSON and YAML.
	rich := ExcusedAbsentHeaderSummary{
		Name:   "x-route-chain",
		Calls:  3,
		Rule:   "agent_headers_hop_minted",
		Reason: "hop-minted from test response",
	}
	bJSON, err := json.Marshal(rich)
	if err != nil {
		t.Fatalf("json.Marshal rich: %v", err)
	}
	var gotJSON ExcusedAbsentHeaderSummary
	if err := json.Unmarshal(bJSON, &gotJSON); err != nil {
		t.Fatalf("json.Unmarshal rich: %v", err)
	}
	if gotJSON != rich {
		t.Fatalf("JSON round-trip = %+v, want %+v", gotJSON, rich)
	}

	bYAML, err := yaml.Marshal(rich)
	if err != nil {
		t.Fatalf("yaml.Marshal rich: %v", err)
	}
	var gotYAML ExcusedAbsentHeaderSummary
	if err := yaml.Unmarshal(bYAML, &gotYAML); err != nil {
		t.Fatalf("yaml.Unmarshal rich: %v", err)
	}
	if gotYAML != rich {
		t.Fatalf("YAML round-trip = %+v, want %+v", gotYAML, rich)
	}

	// HasAbsentAgentHeaders checks all three fields.
	if (MockFilterParams{}).HasAbsentAgentHeaders() {
		t.Fatal("empty MockFilterParams should report HasAbsentAgentHeaders() == false")
	}
	if !(MockFilterParams{AbsentPropagatedHeaders: map[string]string{"x-a": "1"}}).HasAbsentAgentHeaders() {
		t.Fatal("expected HasAbsentAgentHeaders() == true for AbsentPropagatedHeaders")
	}
	if !(MockFilterParams{AbsentHopMintedHeaders: map[string]string{"x-route-chain": "r1"}}).HasAbsentAgentHeaders() {
		t.Fatal("expected HasAbsentAgentHeaders() == true for AbsentHopMintedHeaders")
	}
	if !(MockFilterParams{AbsentMintedAgentKeys: []string{"x-sampled"}}).HasAbsentAgentHeaders() {
		t.Fatal("expected HasAbsentAgentHeaders() == true for AbsentMintedAgentKeys")
	}
}
