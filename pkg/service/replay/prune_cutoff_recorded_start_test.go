package replay

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// In proven mode, RemoveUnusedMocks is ignored and RunTestSet does not prune
// mocks (all recorded mocks stay untouched).
func TestRunTestSetRemoveUnusedMocksIsIgnoredInProvenMode(t *testing.T) {
	h := newPartialRunHarness(t, 2, 0)
	h.replayer.config.Test.RemoveUnusedMocks = true
	core, logs := observer.New(zap.WarnLevel)
	h.replayer.logger = zap.New(core)
	if status := h.run(t); status != models.TestSetStatusPassed {
		t.Fatalf("status = %s, want PASSED", status)
	}
	if got := h.mocks.pruneCalls(); got != 0 {
		t.Fatalf("UpdateMocks called %d times, want 0 in proven mode", got)
	}
	if logs.FilterMessageSnippet("removeUnusedMocks").Len() == 0 {
		t.Fatalf("expected warning that removeUnusedMocks is ignored, got %+v", logs.All())
	}
	// Verify RecordedStartReader error fallback helper directly.
	tdb := &recordedStartDB{
		prTestDB: prTestDB{cases: h.cases},
		at:       time.Now().Add(-time.Hour),
		err:      errors.New("first-test-start unreadable"),
	}
	if _, err := tdb.RecordedFirstTestStart(context.Background(), "test-set-0"); err == nil {
		t.Fatal("expected recordedStartDB to return configured error")
	}
}
