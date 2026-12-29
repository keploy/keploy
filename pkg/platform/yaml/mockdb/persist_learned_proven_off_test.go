package mockdb

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

func TestMergedOntoOffWithoutProvenSwitch(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	m := &models.Mock{Name: "mock-1"}
	st := models.MockState{
		ReqBodyNoise: map[string][]string{"body.ts": {"2026-12-24T00:00:00Z"}},
		Clocks:       map[string]models.ClockOffset{"body.ts": {Res: time.Second, Layout: "rfc3339"}},
		Variables:    models.MockVariables{"id": {Recorded: "u1", Use: []string{"body.id"}}},
	}
	binds := models.MockVariables{"id": {Recorded: "u1", Bind: "body.id"}}

	added, changed := mergedOnto(m, st, binds)
	if !changed || len(added) != 1 || added[0] != "body.ts (noise)" {
		t.Fatalf("KEPLOY_PROVEN unset: expected only noise key body.ts (noise) added, got added=%v changed=%v", added, changed)
	}
	if len(m.Spec.ReqBodyNoise["body.ts"]) != 1 || m.Spec.ReqBodyNoise["body.ts"][0] != "2026-12-24T00:00:00Z" {
		t.Fatalf("KEPLOY_PROVEN unset: expected body.ts noise populated, got %+v", m.Spec.ReqBodyNoise)
	}
	if len(m.Spec.Variables) != 0 || len(m.Spec.Clocks) != 0 {
		t.Fatalf("KEPLOY_PROVEN unset: mergedOnto must not persist variables or clocks, got vars=%+v clocks=%+v",
			m.Spec.Variables, m.Spec.Clocks)
	}
}
