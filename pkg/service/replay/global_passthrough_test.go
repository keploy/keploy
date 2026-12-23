package replay

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

// TestGlobalPassthroughAndNoMockingSkipUnconsumedMockAssertion verifies
// Case 37g-2: when --global-passthrough (or --mocking=false) is set on
// `keploy test`, every outgoing call goes live to upstream so zero recorded
// mocks are consumed; a test whose live response matches must PASS instead of
// failing for unconsumed mocks, whereas normal mocked replay still fails closed
// when an expected mock is not consumed.
func TestGlobalPassthroughAndNoMockingSkipUnconsumedMockAssertion(t *testing.T) {
	runWith := func(t *testing.T, mocking, globalPassthrough bool) models.TestSetStatus {
		t.Helper()
		h := newMappingRunHarness(t, 1)
		pinWindows(h)
		h.replayer.config.Test.Mocking = mocking
		h.replayer.config.Record.GlobalPassthrough = globalPassthrough
		h.mocks.filtered = []*models.Mock{mongoMockAt("mock-1", 1010)}
		mappingFile(t, h, map[string][]models.MockEntry{
			"test-1": mongoEntries("mock-1"),
		})
		// Live calls bypass mocks -> 0 consumed mocks reported by agent.
		h.replayer.hookImpl = prHooks{consumedFor: consumedByWindow(h, map[string][]models.MockState{})}
		return h.run(t)
	}

	if got := runWith(t, true, false); got != models.TestSetStatusFailed {
		t.Fatalf("normal mocked replay with unconsumed mock-1 = %s, want FAILED", got)
	}
	if got := runWith(t, true, true); got != models.TestSetStatusPassed {
		t.Fatalf("--global-passthrough replay with matching response = %s, want PASSED", got)
	}
	if got := runWith(t, false, false); got != models.TestSetStatusPassed {
		t.Fatalf("--mocking=false replay with matching response = %s, want PASSED", got)
	}
}

// TestGlobalPassthroughStreamingTestSkipsUnconsumedMockAssertion verifies B3:
// Phase 2 streaming HTTP tests (SSE/NDJSON) also gate mock assertions on
// r.mocksDependencies(), so --global-passthrough and --mocking=false pass when
// the live stream matches while normal mocked replay still fails closed.
func TestGlobalPassthroughStreamingTestSkipsUnconsumedMockAssertion(t *testing.T) {
	runWith := func(t *testing.T, mocking, globalPassthrough bool) models.TestSetStatus {
		t.Helper()
		h := newMappingRunHarness(t, 1)
		pinWindows(h)
		h.streaming("test-1")
		h.replayer.config.Test.Mocking = mocking
		h.replayer.config.Record.GlobalPassthrough = globalPassthrough
		h.mocks.filtered = []*models.Mock{mongoMockAt("mock-1", 1010)}
		mappingFile(t, h, map[string][]models.MockEntry{
			"test-1": mongoEntries("mock-1"),
		})
		h.replayer.hookImpl = prHooks{consumedFor: consumedByWindow(h, map[string][]models.MockState{})}
		return h.run(t)
	}

	if got := runWith(t, true, false); got != models.TestSetStatusFailed {
		t.Fatalf("normal mocked streaming replay with unconsumed mock-1 = %s, want FAILED", got)
	}
	if got := runWith(t, true, true); got != models.TestSetStatusPassed {
		t.Fatalf("--global-passthrough streaming replay with matching stream = %s, want PASSED", got)
	}
	if got := runWith(t, false, false); got != models.TestSetStatusPassed {
		t.Fatalf("--mocking=false streaming replay with matching stream = %s, want PASSED", got)
	}
}

// TestGlobalPassthroughSkipsWorkerScopeAssertion verifies B4: set-end worker
// scope assertions do not stall or fail --global-passthrough / --mocking=false
// runs whose outbound calls intentionally went live.
func TestGlobalPassthroughSkipsWorkerScopeAssertion(t *testing.T) {
	runWith := func(t *testing.T, mocking, globalPassthrough bool) models.TestSetStatus {
		t.Helper()
		h := newMappingRunHarness(t, 1)
		pinWindows(h)
		h.replayer.config.Test.Mocking = mocking
		h.replayer.config.Record.GlobalPassthrough = globalPassthrough
		h.mocks.filtered = []*models.Mock{mongoMockAt("mock-bg-1", 1010)}
		h.replayer.mappingDB = &shMappingDB{
			prMappingDB: h.mappings,
			mapping: &models.Mapping{
				TestCases: []models.MappedTestCase{{ID: "test-1"}},
				Worker:    []models.MockEntry{{Name: "mock-bg-1", Kind: string(models.Mongo)}},
			},
		}
		h.replayer.hookImpl = prHooks{consumedFor: consumedByWindow(h, map[string][]models.MockState{})}
		return h.run(t)
	}

	if got := runWith(t, true, true); got != models.TestSetStatusPassed {
		t.Fatalf("--global-passthrough replay with unconsumed worker mock = %s, want PASSED", got)
	}
	if got := runWith(t, false, false); got != models.TestSetStatusPassed {
		t.Fatalf("--mocking=false replay with unconsumed worker mock = %s, want PASSED", got)
	}
}
