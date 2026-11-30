package replay

import (
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// logFaultsServed names each fault mock the set's replay served, one line
// each in the order it first served them ("mock-12: upstream reset after 0
// bytes, as recorded"): the application's error handling met that fault, as
// the upstream gave it at record, not an answer. A fault mock no call
// consumed is not named: it was not served.
func logFaultsServed(logger *zap.Logger, testSetID string, consumed map[string]models.MockState, lookup map[string]mockDisplayInfo) {
	states := make([]models.MockState, 0, len(consumed))
	for _, st := range consumed {
		states = append(states, st)
	}
	for _, line := range models.FaultsServed(states, func(name string) string { return lookup[name].fault }) {
		logger.Info("served a mock's fault", zap.String("testSet", testSetID), zap.String("fault", line))
	}
}

// mergeFaultConsumed combines boot-time per-test mocks served before the first
// test (withheld from totalConsumedMocks to keep them re-armed, e.g. a startup
// watch held open across all tests) with mocks consumed during the test cycles.
// Later test-cycle states win on duplicate names so each fault mock is named
// once.
func mergeFaultConsumed(rearmed []models.MockState, acrossCycles map[string]models.MockState) map[string]models.MockState {
	out := make(map[string]models.MockState, len(acrossCycles)+len(rearmed))
	for _, m := range rearmed {
		out[m.Name] = m
	}
	for k, v := range acrossCycles {
		out[k] = v
	}
	return out
}
