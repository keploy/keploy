package models

import (
	"encoding/json"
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

	// Populated stamp round-trips cleanly across JSON and YAML.
	stamped := Mapping{
		Version:   "api.keploy.io/v1beta1",
		Kind:      "Mapping",
		TestSetID: "test-set-0",
		PropagatedHeaderStamp: &PropagatedHeaderStamp{
			Status:      PropagatedHeaderStampStatusStamped,
			StampedAt:   "2026-11-30T14:00:00Z",
			MarkedMocks: 12,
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
	if fromJSON.PropagatedHeaderStamp == nil || *fromJSON.PropagatedHeaderStamp != *stamped.PropagatedHeaderStamp {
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
	if fromYAML.PropagatedHeaderStamp == nil || *fromYAML.PropagatedHeaderStamp != *stamped.PropagatedHeaderStamp {
		t.Fatalf("YAML round-trip = %+v, want %+v", fromYAML.PropagatedHeaderStamp, stamped.PropagatedHeaderStamp)
	}
}
