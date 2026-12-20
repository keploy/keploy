package replay

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

// TestRunTestSetSkipsPruningUnderProvenSwitch pins that keploy test is
// non-destructive: mocks are never pruned even when tests fail and
// PreserveFailedMocks is false.
func TestRunTestSetSkipsPruningUnderProvenSwitch(t *testing.T) {
	h, set, _, _ := noAnswerHoldRun(t, "yaml")
	h.replayer.config.Test.PreserveFailedMocks = false
	h.replayer.instrumentation = sayingInstr{
		prInstr: h.instr,
		said:    models.MockWindowsSaid{Strict: true, Lookahead: true},
		ok:      true,
	}
	hooks := h.replayer.hookImpl.(prHooks)
	hooks.wrongBody = map[string]bool{"test-7": true}
	h.replayer.hookImpl = hooks

	_ = h.run(t)

	left := storedMockNames(t, h)
	if !left[set.orphan.Name] {
		t.Fatalf("proven replay must never prune recorded mocks; %s was deleted", set.orphan.Name)
	}
}
