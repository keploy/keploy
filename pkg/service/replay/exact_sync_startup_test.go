package replay

import (
	"slices"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestSyncRecordingPromotesStartupRecordingsAndServesOncePerTest verifies that
// a test set recorded with explicit per-test mappings (such as --sync, with no
// worker: section and no background routing mark) promotes unowned start-up
// recordings made before the first test into the optional worker scope so that
// every test can answer boot calls (e.g. POST /oauth/token, GET /config) once
// per test instead of refusing them with 502, while leaving post-first-test
// unowned recordings in the pool and never failing set end for an uncalled
// optional boot mock.
func TestSyncRecordingPromotesStartupRecordingsAndServesOncePerTest(t *testing.T) {
	t.Cleanup(func() { models.SetSessionCalls(nil) })
	models.SetSessionCalls([]models.SessionCallRule{{
		Host:   "auth.internal",
		Method: "POST",
		Path:   "/oauth/declared-token",
	}})

	h := newPartialRunHarness(t, 3, 0)
	pinWindows(h)
	// Boot calls recorded at 500ms-750ms (before test-1 window at 1000ms).
	bootToken := httpAt("mock-boot-token", 500)
	bootToken.Spec.HTTPReq = &models.HTTPReq{
		Method: models.Method("POST"),
		URL:    "http://auth.internal/oauth/token",
		Body:   "grant_type=client_credentials",
	}

	bootDeclared := httpAt("mock-boot-declared", 550)
	bootDeclared.Spec.Metadata = map[string]string{
		"type":                     string(models.HTTPClient),
		models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
	}
	bootDeclared.Spec.HTTPReq = &models.HTTPReq{
		Method: models.Method("POST"),
		URL:    "http://auth.internal/oauth/declared-token",
		Header: map[string]string{"Host": "auth.internal"},
		Body:   "grant_type=client_credentials",
	}
	if !bootDeclared.DeclaredSessionCall() {
		t.Fatal("precondition: bootDeclared must satisfy DeclaredSessionCall()")
	}

	bootConfig := httpAt("mock-boot-config", 600)
	bootConfig.Spec.HTTPReq = &models.HTTPReq{
		Method: models.Method("GET"),
		URL:    "http://cfg.internal/config",
	}

	bootUncalled := httpAt("mock-boot-uncalled", 700)
	bootUncalled.Spec.HTTPReq = &models.HTTPReq{
		Method: models.Method("GET"),
		URL:    "http://cfg.internal/unused",
	}

	// Post-first-test unowned mock (1500ms, after test-1 start at 1000ms): must
	// remain in the pool, not promoted as a boot recording.
	postUnowned := httpAt("mock-post-unowned", 1500)

	own1 := httpAt("mock-own-1", 1010)
	own2 := httpAt("mock-own-2", 2010)
	own3 := httpAt("mock-own-3", 3010)

	h.mocks.filtered = []*models.Mock{bootToken, bootDeclared, bootConfig, bootUncalled, own1, postUnowned, own2, own3}
	// Explicit --sync mappings.yaml: tests: populated, no worker:, no s12 mark.
	mappingFile(t, h, map[string][]models.MockEntry{
		"test-1": {{Name: "mock-own-1", Kind: string(models.HTTP), ReqTimestampMock: models.FormatMockTimestamp(attrAt(1010))}},
		"test-2": {{Name: "mock-own-2", Kind: string(models.HTTP), ReqTimestampMock: models.FormatMockTimestamp(attrAt(2010))}},
		"test-3": {{Name: "mock-own-3", Kind: string(models.HTTP), ReqTimestampMock: models.FormatMockTimestamp(attrAt(3010))}},
	})
	h.replayer.hookImpl = prHooks{consumedFor: consumedByWindow(h, map[string][]models.MockState{
		"test-1": {mongoAt("mock-own-1", 1010)},
		"test-2": {mongoAt("mock-own-2", 2010)},
		"test-3": {mongoAt("mock-own-3", 3010)},
	})}

	if status := h.run(t); status != models.TestSetStatusPassed {
		t.Fatalf("sync set status = %q; want PASSED (uncalled optional boot mock must not fail set end)", status)
	}

	pool, worker := stagedPoolAndWorker(h)
	for _, want := range []string{"mock-boot-token@", "mock-boot-config@", "mock-boot-uncalled@"} {
		if !slices.Contains(worker, want) {
			t.Fatalf("staged worker = %v; missing promoted boot mock %q", worker, want)
		}
	}
	if slices.Contains(worker, "mock-boot-declared@") {
		t.Fatalf("staged worker = %v; declared sessionCall must stay in pool, not worker", worker)
	}
	if !slices.Equal(pool, []string{"mock-boot-declared", "mock-post-unowned"}) {
		t.Fatalf("staged pool = %v; want [mock-boot-declared mock-post-unowned]", pool)
	}

	// Drive the real MockManager store with the exact staged worker + pool
	// names that Replayer sent to the agent.
	staged, ok := stagedExact(h)
	if !ok {
		t.Fatal("missing exact staging call")
	}
	workerNames := make([]string, 0, len(staged.Worker))
	for _, w := range staged.Worker {
		workerNames = append(workerNames, w.Name)
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetMocksWithWindow(h.mocks.filtered, nil, models.BaseTime, time.Now())
	mm.ServeExactWorker(workerNames)
	mm.ServeExactPool("sync-key", staged.Pool)

	// App boot consumes POST /oauth/token, declared POST, and GET /config between tests.
	if !mm.DeleteFilteredMock(*bootToken) {
		t.Fatal("app-start POST /oauth/token refused")
	}
	if !mm.MarkMockAsUsed(*bootDeclared) {
		t.Fatal("app-start declared POST refused")
	}
	if !mm.MarkMockAsUsed(*bootConfig) {
		t.Fatal("app-start GET /config refused")
	}

	// Each test gets one fresh undeclared POST /oauth/token (2nd equal POST in
	// same test refused), repeated declared POST /oauth/declared-token calls
	// (both answered via declaredInPool), and repeated GET /config reads.
	for idx, tc := range []struct {
		id  string
		own *models.Mock
	}{
		{"test-1", own1},
		{"test-2", own2},
		{"test-3", own3},
	} {
		mm.ServeExactTest(tc.id, []*models.Mock{tc.own})
		if !mm.DeleteFilteredMock(*bootToken) {
			t.Fatalf("%s (idx %d): first POST /oauth/token refused", tc.id, idx)
		}
		if mm.DeleteFilteredMock(*bootToken) {
			t.Fatalf("%s (idx %d): second equal POST /oauth/token in same test must be refused", tc.id, idx)
		}
		if !mm.MarkMockAsUsed(*bootDeclared) || !mm.MarkMockAsUsed(*bootDeclared) {
			t.Fatalf("%s (idx %d): declared POST /oauth/declared-token must answer repeatedly in one test", tc.id, idx)
		}
		if !mm.MarkMockAsUsed(*bootConfig) || !mm.MarkMockAsUsed(*bootConfig) {
			t.Fatalf("%s (idx %d): repeated GET /config in same test refused", tc.id, idx)
		}
	}
}
