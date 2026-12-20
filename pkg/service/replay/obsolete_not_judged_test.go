package replay

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

// In proven mode, exact serving is always on: a test that answers wrong or
// leaves a mapped dependency unconsumed is FAILED, never demoted to OBSOLETE.
func TestProvenModeNeverDemotesToObsolete(t *testing.T) {
	h := newPartialRunHarness(t, 2, 0)
	pinWindows(h)
	h.mocks.filtered = []*models.Mock{httpAt("own-1", 1050), httpAt("own-2", 2050), httpAt("own-2b", 2060)}
	h.mappings.exists = true
	h.mappings.onDisk = map[string][]models.MockEntry{
		"test-1": mongoEntries("own-1"),
		"test-2": mongoEntries("own-2", "own-2b"),
	}
	h.replayer.hookImpl = prHooks{
		wrongBody: map[string]bool{"test-2": true},
		consumedFor: consumedByWindow(h, map[string][]models.MockState{
			"test-1": {mongoAt("own-1", 1050)},
			"test-2": {mongoAt("own-2", 2050)},
		}),
	}
	if status := h.run(t); status != models.TestSetStatusFailed {
		t.Fatalf("the set is %s; want FAILED", status)
	}
	if got := resultOf(t, h, "test-2"); got.Status != models.TestStatusFailed || got.FailureInfo.MappingStale != "" {
		t.Fatalf("test-2 is %s (MappingStale=%q); want FAILED with no OBSOLETE demotion", got.Status, got.FailureInfo.MappingStale)
	}
}
