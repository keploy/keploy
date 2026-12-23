package replay

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type markerMappingDB struct {
	*shMappingDB
	markedSet     string
	markedFeature string
	markCalls     int
}

func (m *markerMappingDB) MarkRecordedWith(_ context.Context, testSetID, feature string) error {
	m.markCalls++
	m.markedSet = testSetID
	m.markedFeature = feature
	return nil
}

func TestMaybeMigrateLegacyTestSet_InvokesHookForUnmarkedOnly(t *testing.T) {
	var called []string
	unreg := RegisterLegacyMigrationHook(func(_ context.Context, testSetID string) error {
		called = append(called, testSetID)
		return nil
	})
	defer unreg()

	t.Run("unmarked_triggers_hook_once", func(t *testing.T) {
		called = nil
		db := &shMappingDB{prMappingDB: &prMappingDB{}, mapping: &models.Mapping{}}
		r := &Replayer{logger: zap.NewNop(), config: config.New(), mappingDB: db}
		r.maybeMigrateLegacyTestSet(context.Background(), "test-set-0", "run-1", false)
		r.maybeMigrateLegacyTestSet(context.Background(), "test-set-0", "run-1", false)
		if len(called) != 1 || called[0] != "test-set-0" {
			t.Fatalf("called = %v, want [test-set-0] once", called)
		}
	})

	t.Run("marked_s12_or_proven_migrated_skips_hook", func(t *testing.T) {
		for _, mark := range []string{models.RecordedWithS12Routing, models.RecordedWithProvenMigrated} {
			called = nil
			db := &shMappingDB{prMappingDB: &prMappingDB{}, mapping: &models.Mapping{
				RecordedWith: []string{mark},
			}}
			r := &Replayer{logger: zap.NewNop(), config: config.New(), mappingDB: db}
			r.maybeMigrateLegacyTestSet(context.Background(), "test-set-1", "run-1", false)
			if len(called) != 0 {
				t.Fatalf("set marked %q must not invoke migration hook, got %v", mark, called)
			}
		}
	})

	t.Run("already_learning_skips_hook", func(t *testing.T) {
		called = nil
		cfg := config.New()
		cfg.Test.Learn = true
		db := &shMappingDB{prMappingDB: &prMappingDB{}, mapping: &models.Mapping{}}
		r := &Replayer{logger: zap.NewNop(), config: cfg, mappingDB: db}
		r.maybeMigrateLegacyTestSet(context.Background(), "test-set-2", "run-1", false)
		if len(called) != 0 {
			t.Fatalf("learn round must not invoke migration hook, got %v", called)
		}
	})

	t.Run("auto_replay_skips_nested_migration", func(t *testing.T) {
		called = nil
		cfg := config.New()
		cfg.Test.AutoReplay = true
		db := &shMappingDB{prMappingDB: &prMappingDB{}, mapping: &models.Mapping{}}
		r := &Replayer{logger: zap.NewNop(), config: cfg, mappingDB: db}
		r.maybeMigrateLegacyTestSet(context.Background(), "test-set-3", "run-1", false)
		if len(called) != 0 {
			t.Fatalf("auto-replay orchestrates its own migration and must not trigger nested OSS migration, got %v", called)
		}
	})

	t.Run("nil_mapping_skips_migration", func(t *testing.T) {
		called = nil
		db := &shMappingDB{prMappingDB: &prMappingDB{}, mapping: nil}
		r := &Replayer{logger: zap.NewNop(), config: config.New(), mappingDB: db}
		r.maybeMigrateLegacyTestSet(context.Background(), "test-set-4", "run-1", false)
		if len(called) != 0 {
			t.Fatalf("missing mappings.yaml must not trigger nested migration, got %v", called)
		}
	})

	t.Run("nil_mapping_with_on_disk_mocks_migrates_when_instrumented", func(t *testing.T) {
		keployDir := t.TempDir()
		setDir := filepath.Join(keployDir, "test-set-5")
		if err := os.MkdirAll(setDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(setDir, "mocks.yaml"), []byte("version: api.keploy.io/v1beta1\nkind: Http\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg := config.New()
		cfg.Path = keployDir
		db := &shMappingDB{prMappingDB: &prMappingDB{}, mapping: nil}

		// Failing hook must NOT write .proven-migrated marker.
		failCalled := 0
		unregFail := RegisterLegacyMigrationHook(func(_ context.Context, _ string) error {
			failCalled++
			return os.ErrPermission
		})
		rFail := &Replayer{logger: zap.NewNop(), config: cfg, mappingDB: db, instrument: true}
		rFail.maybeMigrateLegacyTestSet(context.Background(), "test-set-5", "run-0", false)
		unregFail()
		if failCalled != 1 {
			t.Fatalf("failing hook calls = %d, want 1", failCalled)
		}
		if hasLegacyMigrationMarker(keployDir, "test-set-5") {
			t.Fatal("failing hook must not write .proven-migrated marker")
		}

		// Succeeding hook on a still-mappingless set writes .proven-migrated.
		called = nil
		unregOK := RegisterLegacyMigrationHook(func(_ context.Context, testSetID string) error {
			called = append(called, testSetID)
			return nil
		})
		defer unregOK()
		r1 := &Replayer{logger: zap.NewNop(), config: cfg, mappingDB: db, instrument: true}
		r1.maybeMigrateLegacyTestSet(context.Background(), "test-set-5", "run-1", false)
		if len(called) != 1 || called[0] != "test-set-5" {
			t.Fatalf("instrumented on-disk set without mappings.yaml must trigger migration once, got %v", called)
		}
		if !hasLegacyMigrationMarker(keployDir, "test-set-5") {
			t.Fatal("succeeding hook on mappingless set must write .proven-migrated marker")
		}

		// Second Replayer process sees the marker and never re-invokes hook.
		r2 := &Replayer{logger: zap.NewNop(), config: cfg, mappingDB: db, instrument: true}
		r2.maybeMigrateLegacyTestSet(context.Background(), "test-set-5", "run-2", false)
		if len(called) != 1 {
			t.Fatalf("second Replayer process re-invoked migration hook: got %v, want 1 call total", called)
		}
	})
}

func TestMaybeMigrateLegacyTestSet_StampingGatedOnCleanLearnStatus(t *testing.T) {
	cases := []struct {
		name           string
		status         models.TestSetStatus
		persisted      bool
		learnErr       error
		setInternalErr error
		wantStamped    bool
	}{
		{name: "passed_and_persisted_stamps_proven_migrated", status: models.TestSetStatusPassed, persisted: true, wantStamped: true},
		{name: "passed_without_persist_does_not_stamp", status: models.TestSetStatusPassed, persisted: false, wantStamped: false},
		{name: "failed_does_not_stamp", status: models.TestSetStatusFailed, persisted: true, wantStamped: false},
		{name: "failed_without_persist_does_not_stamp", status: models.TestSetStatusFailed, persisted: false, wantStamped: false},
		{name: "app_halted_does_not_stamp", status: models.TestSetStatusAppHalted, persisted: false, wantStamped: false},
		{name: "fault_user_app_does_not_stamp", status: models.TestSetStatusFaultUserApp, persisted: false, wantStamped: false},
		{name: "internal_err_status_does_not_stamp", status: models.TestSetStatusInternalErr, persisted: false, wantStamped: false},
		{name: "user_abort_does_not_stamp", status: models.TestSetStatusUserAbort, persisted: false, wantStamped: false},
		{name: "ignored_does_not_stamp", status: models.TestSetStatusIgnored, persisted: false, wantStamped: false},
		{name: "learn_err_does_not_stamp", status: models.TestSetStatusPassed, persisted: true, learnErr: errors.New("boom"), wantStamped: false},
		{name: "set_internal_err_does_not_stamp", status: models.TestSetStatusPassed, persisted: true, setInternalErr: errors.New("internal"), wantStamped: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := &markerMappingDB{
				shMappingDB: &shMappingDB{
					prMappingDB: &prMappingDB{},
					mapping:     &models.Mapping{TestSetID: "test-set-0"},
				},
			}
			r := &Replayer{
				logger:    zap.NewNop(),
				config:    config.New(),
				mappingDB: db,
			}
			r.legacyLearnRunner = func(_ context.Context, _, _ string, _ bool) (models.TestSetStatus, error) {
				r.setInternalErr = tc.setInternalErr
				r.setLearnPersisted = tc.persisted
				return tc.status, tc.learnErr
			}

			r.maybeMigrateLegacyTestSet(context.Background(), "test-set-0", "test-run-0", false)

			if tc.wantStamped {
				if db.markCalls != 1 || db.markedSet != "test-set-0" || db.markedFeature != models.RecordedWithProvenMigrated {
					t.Fatalf("MarkRecordedWith = (%d, %q, %q), want (1, %q, %q)", db.markCalls, db.markedSet, db.markedFeature, "test-set-0", models.RecordedWithProvenMigrated)
				}
				if db.markedFeature == models.RecordedWithS12Routing {
					t.Fatalf("legacy migration must NOT stamp RecordedWithS12Routing (would silently enable S12 background serving)")
				}
				if db.insertCalls() != 0 {
					t.Fatalf("expected MarkRecordedWith to avoid Insert fallback, got %d Insert calls", db.insertCalls())
				}
			} else {
				if db.markCalls != 0 || db.insertCalls() != 0 {
					t.Fatalf("non-clean/unpersisted learn pass must not stamp RecordedWith: markCalls=%d insertCalls=%d", db.markCalls, db.insertCalls())
				}
			}
			if r.setInternalErr != nil || r.setLearnPersisted {
				t.Fatalf("per-set state leaked after migration: setInternalErr=%v setLearnPersisted=%v", r.setInternalErr, r.setLearnPersisted)
			}
		})
	}

	t.Run("insert_fallback_when_mark_recorded_with_unavailable", func(t *testing.T) {
		db := &shMappingDB{
			prMappingDB: &prMappingDB{},
			mapping:     &models.Mapping{},
		}
		r := &Replayer{
			logger:    zap.NewNop(),
			config:    config.New(),
			mappingDB: db,
		}
		r.legacyLearnRunner = func(_ context.Context, _, _ string, _ bool) (models.TestSetStatus, error) {
			r.setLearnPersisted = true
			return models.TestSetStatusPassed, nil
		}
		r.maybeMigrateLegacyTestSet(context.Background(), "test-set-fallback", "test-run-0", false)
		if db.insertCalls() != 1 || db.last == nil || !slices.Contains(db.last.RecordedWith, models.RecordedWithProvenMigrated) {
			t.Fatalf("Insert fallback did not stamp RecordedWithProvenMigrated: inserts=%d last=%+v", db.insertCalls(), db.last)
		}
		if slices.Contains(db.last.RecordedWith, models.RecordedWithS12Routing) {
			t.Fatalf("Insert fallback must not stamp RecordedWithS12Routing: last=%+v", db.last)
		}
	})
}

func TestMaybeMigrateLegacyTestSet_PreservesFinalAttemptAndResetsState(t *testing.T) {
	keployDir := t.TempDir()
	cfg := config.New()
	cfg.Path = keployDir

	repDB := &prReportDB{}
	db := &markerMappingDB{
		shMappingDB: &shMappingDB{
			prMappingDB: &prMappingDB{},
			mapping:     &models.Mapping{TestSetID: "test-set-0"},
		},
	}

	r := &Replayer{
		logger:            zap.NewNop(),
		config:            cfg,
		mappingDB:         db,
		reportDB:          repDB,
		finalAttempt:      true,
		totalTests:        2,
		totalTestPassed:   2,
		consumedMockNames: map[string]struct{}{"mock-prior": {}},
	}

	var observedFinalAttempt bool
	var observedLearn, observedPool bool
	var observedRunID string

	r.legacyLearnRunner = func(ctx context.Context, testSetID, testRunID string, _ bool) (models.TestSetStatus, error) {
		observedFinalAttempt = r.finalAttempt
		observedLearn = r.config.Test.Learn
		observedPool = r.config.Test.LearnPool
		observedRunID = testRunID

		// Simulate state mutated during RunTestSet, including an on-disk
		// ephemeral report directory and in-memory test results.
		r.exact = &exactPlan{}
		r.setEnd = &models.SetEnd{Status: models.TestSetStatusPassed}
		r.setEndCalls = []models.UnmatchedCall{{Protocol: "HTTP"}}
		r.setEndAnswers = []models.UnmatchedCall{{Protocol: "HTTP"}}
		r.setAppExit = models.AppError{AppErrorType: models.ErrAppStopped}
		r.consumedMockNames["mock-learn-only"] = struct{}{}
		r.totalTests += 5
		r.totalTestPassed += 5
		_ = repDB.InsertTestCaseResult(ctx, testRunID, testSetID, &models.TestResult{TestCaseID: "test-1"})
		ephemeralDir := filepath.Join(keployDir, "reports", testRunID)
		if err := os.MkdirAll(ephemeralDir, 0o755); err != nil {
			t.Fatalf("mkdir ephemeral report dir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(ephemeralDir, "test-set-0-report.yaml"), []byte("status: PASSED\n"), 0o644); err != nil {
			t.Fatalf("write ephemeral report: %v", err)
		}
		r.setLearnPersisted = true
		return models.TestSetStatusPassed, nil
	}

	r.maybeMigrateLegacyTestSet(context.Background(), "test-set-0", "test-run-0", true)

	if observedFinalAttempt {
		t.Fatal("r.finalAttempt must be false during the learn pass so --keep-app-alive does not stop the app prematurely")
	}
	if !r.finalAttempt {
		t.Fatal("r.finalAttempt must be restored to true after the learn pass")
	}
	if !observedLearn || !observedPool {
		t.Fatalf("learn flags during learn pass = (%v, %v), want (true, true)", observedLearn, observedPool)
	}
	if r.config.Test.Learn || r.config.Test.LearnPool || r.config.Test.LearnsNoise || r.config.Test.SkipCoverage || r.config.Test.DisableLineCoverage {
		t.Fatalf("learn/coverage flags after learn pass = (learn=%v, pool=%v, learnsNoise=%v, skipCov=%v, disableLineCov=%v), want all false",
			r.config.Test.Learn, r.config.Test.LearnPool, r.config.Test.LearnsNoise, r.config.Test.SkipCoverage, r.config.Test.DisableLineCoverage)
	}
	if observedRunID != "test-run-0-migrate-learn" {
		t.Fatalf("learn pass run ID = %q, want %q", observedRunID, "test-run-0-migrate-learn")
	}
	if r.exact != nil || r.setEnd != nil || len(r.setEndCalls) != 0 || len(r.setEndAnswers) != 0 || r.setAppExit != (models.AppError{}) || r.setInternalErr != nil {
		t.Fatalf("per-set mutable state not reset after migration: exact=%v setEnd=%v setAppExit=%+v setInternalErr=%v", r.exact, r.setEnd, r.setAppExit, r.setInternalErr)
	}
	if _, leaked := r.consumedMockNames["mock-learn-only"]; leaked {
		t.Fatalf("learn-pass consumed mock leaked into r.consumedMockNames: %+v", r.consumedMockNames)
	}
	if _, kept := r.consumedMockNames["mock-prior"]; !kept {
		t.Fatalf("prior consumed mock lost from r.consumedMockNames: %+v", r.consumedMockNames)
	}
	if r.totalTests != 2 || r.totalTestPassed != 2 {
		t.Fatalf("totals after migration = (%d, %d), want (2, 2)", r.totalTests, r.totalTestPassed)
	}
	if _, err := os.Stat(filepath.Join(keployDir, "reports", observedRunID)); !os.IsNotExist(err) {
		t.Fatalf("ephemeral migration report dir should be removed, stat err = %v", err)
	}
	if res, _ := repDB.GetTestCaseResults(context.Background(), observedRunID, "test-set-0"); len(res) != 0 {
		t.Fatalf("in-memory learn-pass test results should be cleared, got %d", len(res))
	}
}

func TestMaybeMigrateLegacyTestSet_MappinglessMigratesAtMostOnceAcrossProcesses(t *testing.T) {
	keployDir := t.TempDir()
	setDir := filepath.Join(keployDir, "test-set-0")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "mocks.yaml"), []byte("version: api.keploy.io/v1beta1\nkind: Http\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Failed/aborted learn pass must NOT write the migration marker.
	cfg0 := config.New()
	cfg0.Path = keployDir
	r0 := &Replayer{
		logger:     zap.NewNop(),
		config:     cfg0,
		mappingDB:  &shMappingDB{prMappingDB: &prMappingDB{}, mapping: nil},
		instrument: true,
	}
	r0Calls := 0
	r0.legacyLearnRunner = func(context.Context, string, string, bool) (models.TestSetStatus, error) {
		r0Calls++
		return models.TestSetStatusAppHalted, nil
	}
	r0.maybeMigrateLegacyTestSet(context.Background(), "test-set-0", "run-0", false)
	if r0Calls != 1 {
		t.Fatalf("r0 learn calls = %d, want 1", r0Calls)
	}
	if hasLegacyMigrationMarker(keployDir, "test-set-0") {
		t.Fatal("failed learn pass must not write .proven-migrated marker")
	}

	// Clean learn pass on Replayer 1 runs once and writes the durable marker.
	cfg1 := config.New()
	cfg1.Path = keployDir
	r1 := &Replayer{
		logger:     zap.NewNop(),
		config:     cfg1,
		mappingDB:  &shMappingDB{prMappingDB: &prMappingDB{}, mapping: nil},
		instrument: true,
	}
	r1Calls := 0
	r1.legacyLearnRunner = func(context.Context, string, string, bool) (models.TestSetStatus, error) {
		r1Calls++
		r1.setLearnPersisted = true
		return models.TestSetStatusPassed, nil
	}
	r1.maybeMigrateLegacyTestSet(context.Background(), "test-set-0", "run-1", false)
	if r1Calls != 1 {
		t.Fatalf("r1 learn calls = %d, want 1", r1Calls)
	}
	if !hasLegacyMigrationMarker(keployDir, "test-set-0") {
		t.Fatal("clean learn pass must write .proven-migrated marker for mappingless set")
	}

	// Subsequent process (brand-new Replayer 2) sees the durable marker and
	// never re-runs Learn mode.
	cfg2 := config.New()
	cfg2.Path = keployDir
	r2 := &Replayer{
		logger:     zap.NewNop(),
		config:     cfg2,
		mappingDB:  &shMappingDB{prMappingDB: &prMappingDB{}, mapping: nil},
		instrument: true,
	}
	r2Calls := 0
	r2.legacyLearnRunner = func(context.Context, string, string, bool) (models.TestSetStatus, error) {
		r2Calls++
		return models.TestSetStatusPassed, nil
	}
	r2.maybeMigrateLegacyTestSet(context.Background(), "test-set-0", "run-2", false)
	if r2Calls != 0 {
		t.Fatalf("second Replayer process re-ran learn migration (%d calls), want 0", r2Calls)
	}
}

func TestPersistLearned_WritesBackfilledHostToDiskAndLogsNoticeNamingTestSet(t *testing.T) {
	keployDir := t.TempDir()
	setDir := filepath.Join(keployDir, "test-set-legacy-hostless")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	legacyYAML := `version: api.keploy.io/v1beta1
kind: Http
name: mock-0
spec:
    metadata:
        name: Http
        operation: GET
        type: HTTP_CLIENT
    req:
        method: GET
        proto_major: 1
        proto_minor: 1
        url: /api/v2/pokemon/pikachu
        header:
            Accept-Encoding: gzip
            User-Agent: Go-http-client/1.1
        body: ""
        timestamp: 2024-02-01T00:00:00Z
    resp:
        status_code: 200
        header:
            Content-Type: application/json
        body: '{"name":"pikachu"}'
        timestamp: 2024-02-01T00:00:01Z
`
	if err := os.WriteFile(filepath.Join(setDir, "mocks.yaml"), []byte(legacyYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	obsCore, obsLogs := observer.New(zap.InfoLevel)
	logger := zap.New(obsCore)
	mdb := mockdb.New(logger, keployDir, "mocks")
	r := &Replayer{
		logger: logger,
		mockDB: mdb,
	}

	consumed := map[string]models.MockState{
		"mock-0": {
			Name:        "mock-0",
			LearnedHost: "pokeapi.co",
		},
	}
	if err := r.persistLearned(context.Background(), "test-set-legacy-hostless", consumed, nil, nil, nil); err != nil {
		t.Fatalf("persistLearned failed: %v", err)
	}

	// Verify Host was persisted onto disk in mocks.yaml.
	reloaded, err := mdb.GetTestSetMocks(context.Background(), "test-set-legacy-hostless", time.Time{}, time.Now().Add(24*time.Hour), nil, nil)
	if err != nil {
		t.Fatalf("reload mocks.yaml: %v", err)
	}
	all := append(append([]*models.Mock{}, reloaded.Filtered...), reloaded.Unfiltered...)
	if len(all) != 1 || all[0].Spec.HTTPReq == nil {
		t.Fatalf("expected 1 reloaded HTTP mock, got %d", len(all))
	}
	if got := all[0].Spec.HTTPReq.Header["Host"]; got != "pokeapi.co" {
		t.Fatalf("persisted Header[Host] = %q, want %q", got, "pokeapi.co")
	}

	// Verify the one-line INFO notice names the test set and migrated mock count.
	foundNotice := false
	for _, entry := range obsLogs.All() {
		if strings.Contains(entry.Message, "migrated pre-2025 host-less HTTP/1.1 recording") {
			ctxMap := entry.ContextMap()
			if ctxMap["testSetID"] == "test-set-legacy-hostless" && ctxMap["mocks"] == int64(1) {
				foundNotice = true
			}
		}
	}
	if !foundNotice {
		t.Fatalf("expected one-line INFO notice naming testSetID=test-set-legacy-hostless and mocks=1; got logs=%v", obsLogs.All())
	}
}

func TestPersistLearned_WritesBackfilledPostgresLiteralsToDiskAndLogsNotice(t *testing.T) {
	keployDir := t.TempDir()
	setDir := filepath.Join(keployDir, "test-set-legacy-pg-lits")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	legacyYAML := `version: api.keploy.io/v1beta1
kind: PostgresV3
name: mock-pg-0
spec:
    metadata:
        type: mocks
    postgresV3:
        type: query
        query:
            sqlAstHash: sha256:abc
            sqlNormalized: SELECT id FROM users WHERE name = $1
            invocationId: "0:1"
            lifetime: perTest
            class: APP
            precedingTxState: idle
            response:
                commandComplete: SELECT 1
`
	if err := os.WriteFile(filepath.Join(setDir, "mocks.yaml"), []byte(legacyYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	obsCore, obsLogs := observer.New(zap.InfoLevel)
	logger := zap.New(obsCore)
	mdb := mockdb.New(logger, keployDir, "mocks")
	r := &Replayer{
		logger: logger,
		mockDB: mdb,
	}

	consumed := map[string]models.MockState{
		"mock-pg-0": {
			Name:            "mock-pg-0",
			LearnedLiterals: models.PostgresV3Cells{models.NewValueCell("alice")},
		},
	}
	if err := r.persistLearned(context.Background(), "test-set-legacy-pg-lits", consumed, nil, nil, nil); err != nil {
		t.Fatalf("persistLearned failed: %v", err)
	}

	reloaded, err := mdb.GetTestSetMocks(context.Background(), "test-set-legacy-pg-lits", time.Time{}, time.Now().Add(24*time.Hour), nil, nil)
	if err != nil {
		t.Fatalf("reload mocks.yaml: %v", err)
	}
	all := append(append([]*models.Mock{}, reloaded.Filtered...), reloaded.Unfiltered...)
	if len(all) != 1 || all[0].Spec.PostgresV3 == nil || all[0].Spec.PostgresV3.Query == nil {
		t.Fatalf("expected 1 reloaded PostgresV3 mock, got %d", len(all))
	}
	gotLits := all[0].Spec.PostgresV3.Query.Literals
	if len(gotLits) != 1 || gotLits[0].IsNull() || gotLits[0].Value != "alice" {
		t.Fatalf("persisted PostgresV3.Query.Literals = %+v, want [alice]", gotLits)
	}

	foundNotice := false
	for _, entry := range obsLogs.All() {
		if strings.Contains(entry.Message, "migrated pre-literals Postgres v3 recording") {
			ctxMap := entry.ContextMap()
			if ctxMap["testSetID"] == "test-set-legacy-pg-lits" && ctxMap["mocks"] == int64(1) {
				foundNotice = true
			}
		}
	}
	if !foundNotice {
		t.Fatalf("expected one-line INFO notice naming testSetID=test-set-legacy-pg-lits and mocks=1; got logs=%v", obsLogs.All())
	}
}

// Ctrl+C during the automatic learn pass of an unmarked legacy recording must
// report USER_ABORT ("stopped by user") instead of falling through to RunTestSet
// on a cancelled context and leaving NO_REPORT, and must not stamp the set as
// migrated.
func TestMaybeMigrateLegacyTestSet_UserAbortReturnsTrueAndDoesNotStamp(t *testing.T) {
	keployDir := t.TempDir()
	setDir := filepath.Join(keployDir, "test-set-0")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "mocks.yaml"), []byte("version: api.keploy.io/v1beta1\nkind: Http\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cfg := config.New()
	cfg.Path = keployDir
	r := &Replayer{
		logger:             zap.NewNop(),
		config:             cfg,
		mappingDB:          &shMappingDB{prMappingDB: &prMappingDB{}, mapping: nil},
		instrument:         true,
		completeTestReport: map[string]TestReportVerdict{},
	}
	r.legacyLearnRunner = func(context.Context, string, string, bool) (models.TestSetStatus, error) {
		r.completeTestReportMu.Lock()
		r.completeTestReport["test-set-0"] = TestReportVerdict{total: 1, failed: 1}
		r.completeTestReportMu.Unlock()
		cancel()
		return models.TestSetStatusUserAbort, context.Canceled
	}
	aborted := r.maybeMigrateLegacyTestSet(ctx, "test-set-0", "run-abort", false)
	if !aborted {
		t.Fatal("maybeMigrateLegacyTestSet returned aborted=false on Ctrl+C, want true")
	}
	if hasLegacyMigrationMarker(keployDir, "test-set-0") {
		t.Fatal("interrupted learn pass must not write .proven-migrated marker")
	}
	if r.migratedSets["test-set-0"] {
		t.Fatal("interrupted learn pass must clear in-memory migratedSets entry")
	}
	if _, leaked := r.completeTestReport["test-set-0"]; leaked {
		t.Fatal("interrupted learn pass must restore completeTestReport map")
	}

	// Recording the abort writes a real USER_ABORT ("stopped by user") report
	// even though ctx is already cancelled (never NO_REPORT) and records
	// r.setEnd for tellSetEnd.
	var inserted *models.TestReport
	r.reportDB = &stubAbortReportDB{onInsert: func(rep *models.TestReport) { inserted = rep }}
	status := r.recordInterruptedLegacyMigrationAbort(ctx, "test-set-0", "run-abort")
	if status != models.TestSetStatusUserAbort {
		t.Fatalf("status = %s, want %s", status, models.TestSetStatusUserAbort)
	}
	if inserted == nil {
		t.Fatal("expected USER_ABORT report to be inserted, got nil (NO_REPORT)")
	}
	if inserted.Status != string(models.TestSetStatusUserAbort) {
		t.Fatalf("report.Status = %q, want %q", inserted.Status, models.TestSetStatusUserAbort)
	}
	if inserted.FailureReason != "stopped by user" {
		t.Fatalf("report.FailureReason = %q, want %q", inserted.FailureReason, "stopped by user")
	}
	if inserted.TestSet != "test-set-0" {
		t.Fatalf("report.TestSet = %q, want test-set-0", inserted.TestSet)
	}
	if r.setEnd == nil || r.setEnd.Status != models.TestSetStatusUserAbort || r.setEnd.Why != "stopped by user" {
		t.Fatalf("r.setEnd = %+v, want Status=USER_ABORT Why=\"stopped by user\"", r.setEnd)
	}
}

// Non-user cancellations (deadline exceeded, kept-app exit cause, or a live
// context whose inner RunTestSet returned USER_ABORT after a container exit)
// must NOT be misclassified as a user Ctrl+C abort.
func TestMaybeMigrateLegacyTestSet_NonUserAbortCausesReturnFalse(t *testing.T) {
	cases := []struct {
		name  string
		setup func() (context.Context, func(), models.TestSetStatus, error)
	}{
		{
			name: "deadline_exceeded",
			setup: func() (context.Context, func(), models.TestSetStatus, error) {
				ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				return ctx, cancel, models.TestSetStatusFailed, context.DeadlineExceeded
			},
		},
		{
			name: "kept_app_exit",
			setup: func() (context.Context, func(), models.TestSetStatus, error) {
				ctx, cancel := context.WithCancelCause(context.Background())
				cancel(models.AppError{AppErrorType: models.ErrAppStopped, Err: errors.New("app crashed")})
				return ctx, func() {}, models.TestSetStatusFailed, context.Canceled
			},
		},
		{
			name: "live_ctx_inner_user_abort",
			setup: func() (context.Context, func(), models.TestSetStatus, error) {
				return context.Background(), func() {}, models.TestSetStatusUserAbort, nil
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			keployDir := t.TempDir()
			setDir := filepath.Join(keployDir, "test-set-0")
			if err := os.MkdirAll(setDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(setDir, "mocks.yaml"), []byte("version: api.keploy.io/v1beta1\nkind: Generic\nname: mock-0\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			ctx, cleanup, st, runErr := tc.setup()
			defer cleanup()
			cfg := config.New()
			cfg.Path = keployDir
			r := &Replayer{
				logger:     zap.NewNop(),
				config:     cfg,
				mappingDB:  &shMappingDB{prMappingDB: &prMappingDB{}, mapping: nil},
				instrument: true,
			}
			r.legacyLearnRunner = func(context.Context, string, string, bool) (models.TestSetStatus, error) {
				return st, runErr
			}
			if aborted := r.maybeMigrateLegacyTestSet(ctx, "test-set-0", "run-"+tc.name, false); aborted {
				t.Fatalf("%s: maybeMigrateLegacyTestSet returned aborted=true, want false", tc.name)
			}
		})
	}
}

// A registered LegacyMigrationHook interrupted by Ctrl+C must return
// aborted=true and never write .proven-migrated — even when the hook returns
// nil after cancellation.
func TestMaybeMigrateLegacyTestSet_HookUserAbortNilAndErr(t *testing.T) {
	for _, hookErr := range []error{nil, context.Canceled} {
		name := "nil_err"
		if hookErr != nil {
			name = "canceled_err"
		}
		t.Run(name, func(t *testing.T) {
			keployDir := t.TempDir()
			setDir := filepath.Join(keployDir, "test-set-0")
			if err := os.MkdirAll(setDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(setDir, "mocks.yaml"), []byte("version: api.keploy.io/v1beta1\nkind: Generic\nname: mock-0\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			unreg := RegisterLegacyMigrationHook(func(context.Context, string) error {
				cancel()
				return hookErr
			})
			t.Cleanup(unreg)

			cfg := config.New()
			cfg.Path = keployDir
			r := &Replayer{
				logger:     zap.NewNop(),
				config:     cfg,
				mappingDB:  &shMappingDB{prMappingDB: &prMappingDB{}, mapping: nil},
				instrument: true,
			}
			if aborted := r.maybeMigrateLegacyTestSet(ctx, "test-set-0", "run-hook", false); !aborted {
				t.Fatalf("hook (%s): aborted=false, want true", name)
			}
			if hasLegacyMigrationMarker(keployDir, "test-set-0") {
				t.Fatalf("hook (%s): must not write .proven-migrated marker on Ctrl+C", name)
			}
			if r.migratedSets["test-set-0"] {
				t.Fatalf("hook (%s): must clear in-memory migratedSets entry on Ctrl+C", name)
			}
		})
	}
}

type stubAbortReportDB struct {
	ReportDB
	onInsert func(*models.TestReport)
}

func (s *stubAbortReportDB) InsertReport(ctx context.Context, _, _ string, rep *models.TestReport) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.onInsert != nil {
		s.onInsert(rep)
	}
	return nil
}
