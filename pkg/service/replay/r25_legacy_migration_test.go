package replay

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestR25_MaybeMigrateLegacyTestSet_SkipsMocklessOnDiskSet verifies that an
// on-disk test set with a mappings.yaml lacking s12-routing (e.g., recorded
// with --disableAutoReplay, such as enterprise freeze-two-runs) and NO mocks
// file on disk is skipped by maybeMigrateLegacyTestSet so the app is not run
// a second time.
func TestR25_MaybeMigrateLegacyTestSet_SkipsMocklessOnDiskSet(t *testing.T) {
	keployDir := t.TempDir()
	setDir := filepath.Join(keployDir, "test-set-0")
	if err := os.MkdirAll(filepath.Join(setDir, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "mappings.yaml"), []byte("version: api.keploy.io/v1beta1\nkind: Mapping\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.New()
	cfg.Path = keployDir
	db := &markerMappingDB{
		shMappingDB: &shMappingDB{
			prMappingDB: &prMappingDB{},
			mapping:     &models.Mapping{TestSetID: "test-set-0"},
		},
	}

	learnRuns := 0
	r := &Replayer{
		logger:    zap.NewNop(),
		config:    cfg,
		mappingDB: db,
		legacyLearnRunner: func(_ context.Context, _, _ string, _ bool) (models.TestSetStatus, error) {
			learnRuns++
			return models.TestSetStatusPassed, nil
		},
	}

	r.maybeMigrateLegacyTestSet(context.Background(), "test-set-0", "run-1", false)
	if learnRuns != 0 {
		t.Fatalf("mockless on-disk test set ran %d migration learn passes, want 0", learnRuns)
	}

	// Once a non-empty mocks.yaml exists on disk, migration MUST proceed.
	if err := os.WriteFile(filepath.Join(setDir, "mocks.yaml"), []byte("version: api.keploy.io/v1beta1\nkind: Http\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r2 := &Replayer{
		logger:    zap.NewNop(),
		config:    cfg,
		mappingDB: db,
		legacyLearnRunner: func(_ context.Context, _, _ string, _ bool) (models.TestSetStatus, error) {
			learnRuns++
			r.setLearnPersisted = true
			return models.TestSetStatusPassed, nil
		},
	}
	r2.maybeMigrateLegacyTestSet(context.Background(), "test-set-0", "run-2", false)
	if learnRuns != 1 {
		t.Fatalf("on-disk test set WITH mocks.yaml ran %d migration learn passes, want 1", learnRuns)
	}
}

type legacyHookSpy struct {
	prHooks
	beforeResultCalls int
	afterCaseCalls    int
}

func (s *legacyHookSpy) BeforeTestResult(_ context.Context, _, _ string, _ []models.TestResult) error {
	s.beforeResultCalls++
	return nil
}

func (s *legacyHookSpy) AfterTestCaseRun(_ context.Context, _ string, _ *models.TestCase, _ *models.TestResult) error {
	s.afterCaseCalls++
	return nil
}

// TestR25_LegacyMigratingSuppressesUserFacingReplayHooks verifies that while
// r.legacyMigrating is true during an internal migration learn pass, user-facing
// replay hooks (BeforeTestResult, TestCaseReporter.AfterTestCaseRun) are NOT
// invoked so diagnostics like obfuscated-request-auth warnings or quarantine
// are never double-emitted before the real RunTestSet.
func TestR25_LegacyMigratingSuppressesUserFacingReplayHooks(t *testing.T) {
	spy := &legacyHookSpy{}
	h := newPartialRunHarness(t, 2, 0)
	h.replayer.hookImpl = spy
	h.replayer.legacyMigrating = true

	status := h.run(t)
	if status != models.TestSetStatusPassed {
		t.Fatalf("RunTestSet during legacyMigrating status = %s, want PASSED", status)
	}
	if spy.beforeResultCalls != 0 {
		t.Fatalf("BeforeTestResult called %d times during legacyMigrating, want 0", spy.beforeResultCalls)
	}
	if spy.afterCaseCalls != 0 {
		t.Fatalf("AfterTestCaseRun called %d times during legacyMigrating, want 0", spy.afterCaseCalls)
	}

	// Normal (non-migrating) RunTestSet MUST invoke both hooks as usual.
	h.replayer.legacyMigrating = false
	_ = h.run(t)
	if spy.beforeResultCalls != 1 {
		t.Fatalf("BeforeTestResult called %d times during normal replay, want 1", spy.beforeResultCalls)
	}
	if spy.afterCaseCalls == 0 {
		t.Fatalf("AfterTestCaseRun called 0 times during normal replay, want >= 1")
	}
}
