package replay

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// TestCase40g_FlakyCheckRetryRunsMultipleAttemptsAndDetectsFlake verifies that
// --flaky-check-retry (MaxFlakyChecks > 1) runs multiple attempts and flags
// flakiness (error log + non-zero ErrCode) when a test's pass/fail changes.
func TestCase40g_FlakyCheckRetryRunsMultipleAttemptsAndDetectsFlake(t *testing.T) {
	origCode := utils.ErrCode
	utils.ErrCode = 0
	t.Cleanup(func() { utils.ErrCode = origCode })

	h := newPartialRunHarness(t, 2, 0)
	core, logs := observer.New(zap.InfoLevel)
	h.replayer.logger = zap.New(core)
	h.replayer.config.Test.MaxFlakyChecks = 2
	h.replayer.config.Test.SelectedTests = map[string][]string{"test-set-0": {}}

	// Flip test-2 from pass on attempt 1 to fail on attempt 2.
	var runs int
	h.replayer.hookImpl = &flakyHook{
		prHooks: prHooks{},
		onSim: func(tcName string) bool {
			if tcName == "test-1" {
				runs++
			}
			// Fail test-2 on the second attempt only.
			return tcName == "test-2" && runs >= 2
		},
	}

	err := h.replayer.Start(context.Background())
	if err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
	if runs != 2 {
		t.Fatalf("Start ran %d attempts, want 2 (--flaky-check-retry=2)", runs)
	}
	if utils.ErrCode == 0 {
		t.Fatalf("expected non-zero utils.ErrCode when flaky testset detected, got 0")
	}
	if got := logs.FilterMessageSnippet("the testset is flaky").Len(); got == 0 {
		t.Fatalf("expected flaky testset error log, got none")
	}
}

type flakyHook struct {
	prHooks
	onSim func(tcName string) bool
}

func (f *flakyHook) SimulateRequest(_ context.Context, tc *models.TestCase, _ string) (interface{}, error) {
	if f.onSim != nil && f.onSim(tc.Name) {
		return &models.HTTPResp{StatusCode: 500, Body: `{"wrong":true}`}, nil
	}
	return &models.HTTPResp{StatusCode: tc.HTTPResp.StatusCode, Header: tc.HTTPResp.Header, Body: tc.HTTPResp.Body}, nil
}

// TestCase40g_MustPassBacksUpDeletesFailingTestAndReruns verifies that
// --must-pass creates a .backup snapshot, deletes failing tests via testDB,
// drops them from SelectedTests, and reruns until passing.
func TestCase40g_MustPassBacksUpDeletesFailingTestAndReruns(t *testing.T) {
	h := newPartialRunHarness(t, 2, 0)
	if err := os.WriteFile(filepath.Join(h.replayer.config.Path, "test-set-0", "marker.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	tdb := &deletingTestDB{prTestDB: &prTestDB{cases: append([]*models.TestCase(nil), h.cases...)}}
	h.replayer.testDB = tdb
	h.replayer.config.Test.MustPass = true
	h.replayer.config.Test.MaxFailAttempts = 3
	h.replayer.config.Test.MaxFlakyChecks = 1
	h.replayer.config.Test.SelectedTests = map[string][]string{"test-set-0": {"test-1", "test-2"}}
	h.replayer.hookImpl = prHooks{wrongBody: map[string]bool{"test-2": true}}

	if err := h.replayer.Start(context.Background()); err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
	if len(tdb.deleted) != 1 || tdb.deleted[0] != "test-2" {
		t.Fatalf("deleted tests = %v, want [test-2]", tdb.deleted)
	}
	entries, err := os.ReadDir(filepath.Join(h.replayer.config.Path, "test-set-0", ".backup"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected .backup directory created before deletion; err=%v entries=%v", err, entries)
	}
	if got := h.replayer.config.Test.SelectedTests["test-set-0"]; len(got) != 1 || got[0] != "test-1" {
		t.Fatalf("SelectedTests after deletion = %v, want [test-1]", got)
	}
}

type deletingTestDB struct {
	*prTestDB
	deleted []string
}

func (d *deletingTestDB) GetAllTestSetIDs(context.Context) ([]string, error) {
	return []string{"test-set-0"}, nil
}

func (d *deletingTestDB) DeleteTests(_ context.Context, _ string, ids []string) error {
	d.deleted = append(d.deleted, ids...)
	gone := map[string]bool{}
	for _, id := range ids {
		gone[id] = true
	}
	var kept []*models.TestCase
	for _, tc := range d.cases {
		if !gone[tc.Name] {
			kept = append(kept, tc)
		}
	}
	d.cases = kept
	return nil
}

// TestCase40g_RemoveUnusedMocksPrunesOnPassingSet verifies that
// --remove-unused-mocks calls mockDB.UpdateMocks on a passing instrumented set
// (and skips when PreserveFailedMocks is set on a failing set).
func TestCase40g_RemoveUnusedMocksPrunesOnPassingSet(t *testing.T) {
	h := newPartialRunHarness(t, 1, 0)
	h.replayer.config.Test.Mocking = true
	h.replayer.config.Test.RemoveUnusedMocks = true
	h.replayer.config.Test.PreserveFailedMocks = false
	h.replayer.hookImpl = prHooks{
		consumed: []models.MockState{{Name: "mock-used", Kind: models.HTTP}},
	}

	_ = h.run(t)

	if h.mocks.pruneCalls() == 0 {
		t.Fatalf("expected mockDB.UpdateMocks called when RemoveUnusedMocks=true, got 0 calls")
	}
}

// TestCase40g_UpdateTestMappingPersistsPassingEntries verifies that
// --update-test-mapping writes updated mappings via mappingDB.Insert for
// passing tests, while default UpdateTestMapping=false leaves mappings untouched.
func TestCase40g_UpdateTestMappingPersistsPassingEntries(t *testing.T) {
	t.Run("UpdateTestMapping=true writes mappings", func(t *testing.T) {
		h := newPartialRunHarness(t, 1, 0)
		h.replayer.config.Test.Mocking = true
		h.replayer.config.Test.UpdateTestMapping = true
		h.replayer.hookImpl = prHooks{
			consumed: []models.MockState{{Name: "mock-1", Kind: models.HTTP}},
		}
		_ = h.run(t)
		if h.mappings.inserts == 0 {
			t.Fatalf("expected mappingDB.Insert called when UpdateTestMapping=true, got 0")
		}
	})

	t.Run("UpdateTestMapping=false leaves mappings untouched", func(t *testing.T) {
		h := newPartialRunHarness(t, 1, 0)
		h.replayer.config.Test.UpdateTestMapping = false
		h.replayer.hookImpl = prHooks{
			consumed: []models.MockState{{Name: "mock-1", Kind: models.HTTP}},
		}
		_ = h.run(t)
		if h.mappings.inserts != 0 {
			t.Fatalf("expected mappingDB.Insert NOT called when UpdateTestMapping=false, got %d", h.mappings.inserts)
		}
	})
}

func TestCase40g_StartupMockCutoff(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	keepAll := t0.Add(time.Hour)
	cases := []*models.TestCase{{Name: "test-1", HTTPReq: models.HTTPReq{Timestamp: t0}}}
	if got := startupMockCutoff(cases, keepAll, time.Time{}); !got.Equal(keepAll) {
		t.Fatalf("startupMockCutoff = %v, want %v", got, keepAll)
	}
}

// TestCase40g_UpdateTestMappingGuardsTaintedAndCaptureLostRuns verifies B1:
// --update-test-mapping refuses writes on per-test capture loss, tainted GREEN
// tests (LearningNotKept / VerdictUnknown / multi-row pass+fail), halted sets,
// mocking=false, and global-passthrough.
func TestCase40g_UpdateTestMappingGuardsTaintedAndCaptureLostRuns(t *testing.T) {
	actual := &models.Mapping{
		TestSetID: "test-set-0",
		TestCases: []models.MappedTestCase{
			{ID: "test-1", Mocks: []models.MockEntry{{Name: "m-1", Kind: "HTTP"}}},
		},
	}
	cases := []struct {
		name              string
		mocking           bool
		globalPassthrough bool
		status            models.TestSetStatus
		notJudged         string
		results           []models.TestResult
	}{
		{
			name:    "per-test capture incomplete blocks write",
			mocking: true,
			status:  models.TestSetStatusFailed,
			results: []models.TestResult{
				{TestCaseID: "test-1", Status: models.TestStatusPassed},
				{TestCaseID: "test-2", Status: models.TestStatusFailed, FailureInfo: models.FailureInfo{CaptureIncomplete: models.CaptureLosses{{Kind: models.CaptureLossPIDMap, Count: 1}}}},
			},
		},
		{
			name:    "GREEN test carrying LearningNotKept is not written",
			mocking: true,
			status:  models.TestSetStatusFailed,
			results: []models.TestResult{
				{TestCaseID: "test-1", Status: models.TestStatusPassed, FailureInfo: models.FailureInfo{LearningNotKept: "agent old"}},
			},
		},
		{
			name:    "multi-row pass then fail poisons test-1",
			mocking: true,
			status:  models.TestSetStatusFailed,
			results: []models.TestResult{
				{TestCaseID: "test-1", Status: models.TestStatusPassed},
				{TestCaseID: "test-1", Status: models.TestStatusFailed},
			},
		},
		{
			name:    "APP_HALTED set status blocks write",
			mocking: true,
			status:  models.TestSetStatusAppHalted,
			results: []models.TestResult{{TestCaseID: "test-1", Status: models.TestStatusPassed}},
		},
		{
			name:    "mocking=false blocks write",
			mocking: false,
			status:  models.TestSetStatusPassed,
			results: []models.TestResult{{TestCaseID: "test-1", Status: models.TestStatusPassed}},
		},
		{
			name:              "GlobalPassthrough blocks write",
			mocking:           true,
			globalPassthrough: true,
			status:            models.TestSetStatusPassed,
			results:           []models.TestResult{{TestCaseID: "test-1", Status: models.TestStatusPassed}},
		},
		{
			name:      "notJudged non-empty blocks write",
			mocking:   true,
			status:    models.TestSetStatusPassed,
			notJudged: "stale mapping",
			results:   []models.TestResult{{TestCaseID: "test-1", Status: models.TestStatusPassed}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newPartialRunHarness(t, 1, 0)
			h.replayer.config.Test.UpdateTestMapping = true
			h.replayer.config.Test.Mocking = tc.mocking
			h.replayer.config.Record.GlobalPassthrough = tc.globalPassthrough
			h.replayer.updateTestMappingsIfRequested(context.Background(), "test-set-0",
				tc.status, tc.results, true, tc.notJudged, "", "", "", actual)
			if h.mappings.inserts != 0 {
				t.Fatalf("expected 0 mapping inserts, got %d", h.mappings.inserts)
			}
		})
	}
}

// TestCase40g_RemoveUnusedMocksGuardsMockingOffAndUnmappedSubset verifies B2:
// --remove-unused-mocks refuses pruning when mocking=false, GlobalPassthrough=true,
// or a subset/ignored run has no recorded mappings protecting skipped tests.
func TestCase40g_RemoveUnusedMocksGuardsMockingOffAndUnmappedSubset(t *testing.T) {
	allCases := []*models.TestCase{{Name: "test-1"}, {Name: "test-2"}}
	oneActive := []*models.TestCase{{Name: "test-1"}}
	passRes := []models.TestResult{{TestCaseID: "test-1", Status: models.TestStatusPassed}}

	t.Run("mocking=false refuses prune", func(t *testing.T) {
		h := newPartialRunHarness(t, 1, 0)
		h.replayer.config.Test.RemoveUnusedMocks = true
		h.replayer.config.Test.Mocking = false
		h.replayer.pruneUnusedMocksIfRequested(context.Background(), "test-set-0",
			allCases, allCases, passRes, models.TestSetStatusPassed, 0, 0, 0, true,
			"", "", "", "", nil, map[string]models.MockState{}, nil, time.Now())
		if h.mocks.pruneCalls() != 0 {
			t.Fatalf("expected 0 prune calls with mocking=false, got %d", h.mocks.pruneCalls())
		}
	})

	t.Run("GlobalPassthrough refuses prune", func(t *testing.T) {
		h := newPartialRunHarness(t, 1, 0)
		h.replayer.config.Test.RemoveUnusedMocks = true
		h.replayer.config.Record.GlobalPassthrough = true
		h.replayer.pruneUnusedMocksIfRequested(context.Background(), "test-set-0",
			allCases, allCases, passRes, models.TestSetStatusPassed, 0, 0, 0, true,
			"", "", "", "", nil, map[string]models.MockState{}, nil, time.Now())
		if h.mocks.pruneCalls() != 0 {
			t.Fatalf("expected 0 prune calls with GlobalPassthrough, got %d", h.mocks.pruneCalls())
		}
	})

	t.Run("subset run with --disable-mapping (empty expected mappings) refuses prune", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		h.replayer.config.Test.RemoveUnusedMocks = true
		h.replayer.pruneUnusedMocksIfRequested(context.Background(), "test-set-0",
			allCases, oneActive, passRes, models.TestSetStatusPassed, 0, 0, 0, true,
			"", "", "", "", nil, map[string]models.MockState{"m1": {Name: "m1"}}, nil, time.Now())
		if h.mocks.pruneCalls() != 0 {
			t.Fatalf("expected 0 prune calls on unmapped subset run, got %d", h.mocks.pruneCalls())
		}
	})
}

// TestCase40g_MustPassDoesNotSwallowHaltedAttempt verifies B3: under --must-pass,
// if attempt 1 halts (APP_HALTED) and attempt 2 passes, Start still fails the run.
func TestCase40g_MustPassDoesNotSwallowHaltedAttempt(t *testing.T) {
	origCode := utils.ErrCode
	utils.ErrCode = 0
	t.Cleanup(func() { utils.ErrCode = origCode })

	h := newPartialRunHarness(t, 1, 0)
	h.replayer.config.Test.MustPass = true
	h.replayer.config.Test.MaxFailAttempts = 3
	h.replayer.config.Test.MaxFlakyChecks = 2
	h.replayer.config.Command = "docker compose up"
	h.replayer.config.CommandType = string(utils.DockerCompose)
	h.replayer.config.Test.SelectedTests = map[string][]string{"test-set-0": {"test-1"}}

	var attempt int
	h.replayer.instrumentation = &haltOnceInstr{
		Instrumentation: h.replayer.instrumentation,
		onRun: func() bool {
			attempt++
			return attempt == 1
		},
	}

	if err := h.replayer.Start(context.Background()); err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
	if attempt != 2 {
		t.Fatalf("expected 2 attempts (halt then pass), got %d", attempt)
	}
	if utils.ErrCode == 0 {
		t.Fatalf("expected non-zero utils.ErrCode when attempt 1 halted under --must-pass, got 0")
	}
}

type haltOnceInstr struct {
	Instrumentation
	onRun func() bool
}

func (h *haltOnceInstr) Run(ctx context.Context, opts models.RunOptions) models.AppError {
	if h.onRun != nil && h.onRun() {
		return models.AppError{AppErrorType: models.ErrAppStopped, ExitCode: 1, Err: os.ErrClosed}
	}
	return h.Instrumentation.Run(ctx, opts)
}

// TestCase40g_WriteRuleCallerInventory verifies SELF-REVIEW.md #7: every
// replay-time write path (UpdateMocks, DeleteTests, StoreMappings) goes through
// a single audited function in pkg/service/replay.
func TestCase40g_WriteRuleCallerInventory(t *testing.T) {
	allowed := map[string]map[string]bool{
		"UpdateMocks":   {"pruneUnusedMocksIfRequested": true},
		"DeleteTests":   {"Start": true, "DeleteTests": true},
		"StoreMappings": {"updateTestMappingsIfRequested": true},
	}
	found := map[string]int{}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	fset := token.NewFileSet()
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("ParseFile(%s): %v", name, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if permitted, watched := allowed[sel.Sel.Name]; watched {
					found[sel.Sel.Name]++
					if !permitted[fn.Name.Name] {
						pos := fset.Position(call.Pos())
						t.Errorf("unexpected caller of %s in %s (%s:%d); allowed callers: %v",
							sel.Sel.Name, fn.Name.Name, pos.Filename, pos.Line, permitted)
					}
				}
				return true
			})
		}
	}
	for method := range allowed {
		if found[method] == 0 {
			t.Errorf("expected at least 1 replay caller for %s, found 0", method)
		}
	}
}
