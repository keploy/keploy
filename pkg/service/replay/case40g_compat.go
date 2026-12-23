package replay

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// setAttempt records one attempt of a test set in Start() for --flaky-check-retry
// and --must-pass (Case 40g, restored from v3.8.9).
type setAttempt struct {
	n      int
	status models.TestSetStatus
	why    string
}

// mustPassDeletions splits failed test results into those eligible for deletion
// by --must-pass and those refused before sending (template refusal or missing
// from disk), which are never deleted.
func mustPassDeletions(results []models.TestResult) (deletable, refused []string) {
	for _, res := range results {
		if res.Status != models.TestStatusFailed {
			continue
		}
		if mustPassRefusedUnsent(res) || mustPassNotFoundUnsent(res) {
			refused = append(refused, res.TestCaseID)
			continue
		}
		deletable = append(deletable, res.TestCaseID)
	}
	return deletable, refused
}

func mustPassRefusedUnsent(res models.TestResult) bool {
	if len(res.TemplateFailures) == 0 {
		return false
	}
	for _, f := range res.TemplateFailures {
		if !f.Refused {
			return false
		}
	}
	return true
}

func mustPassNotFoundUnsent(res models.TestResult) bool {
	return res.FailureInfo.NotFound != ""
}

// dropDeletedFromSelection removes test cases deleted by --must-pass from the
// set's selection so the next attempt runs only the remaining selected tests.
// Returns false when every selected test was removed (leaving the map entry
// non-empty so the run does not widen to every test on disk).
func (r *Replayer) dropDeletedFromSelection(testSetID string, deleted []string) bool {
	selected := r.config.Test.SelectedTests[testSetID]
	if len(selected) == 0 {
		return true
	}
	gone := make(map[string]bool, len(deleted))
	for _, name := range deleted {
		gone[name] = true
	}
	left := make([]string, 0, len(selected))
	for _, name := range selected {
		if !gone[name] {
			left = append(left, name)
		}
	}
	if len(left) == 0 {
		return false
	}
	r.config.Test.SelectedTests[testSetID] = left
	return true
}

// createBackup snapshots keploy/<testSetID> into keploy/<testSetID>/.backup/<ts>
// before --must-pass deletes any failing test case (restored from v3.8.9).
func (r *Replayer) createBackup(testSetID string) error {
	srcPath := filepath.Join(r.config.Path, testSetID)
	timestamp := time.Now().Format("20060102T150405")
	backupDestPath := filepath.Join(srcPath, ".backup", timestamp)

	if _, err := os.Stat(srcPath); os.IsNotExist(err) {
		return fmt.Errorf("source directory for backup does not exist: %s", srcPath)
	}
	if err := yaml.MkdirAllInRecording(r.config.Path, backupDestPath, 0o755); err != nil {
		return fmt.Errorf("failed to create backup directory: %w", err)
	}
	if err := r.copyDirContents(srcPath, backupDestPath); err != nil {
		_ = yaml.RemoveAllInRecording(r.config.Path, backupDestPath)
		return fmt.Errorf("failed to copy contents for backup: %w", err)
	}
	r.logger.Info("Successfully created a backup of the test set before modification.",
		zap.String("testSet", testSetID), zap.String("location", backupDestPath))
	return nil
}

func (r *Replayer) copyDirContents(src, dst string) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		srcPath := filepath.Join(src, entry.Name())
		dstPath := filepath.Join(dst, entry.Name())
		if entry.Name() == ".backup" {
			continue
		}
		fileInfo, err := yaml.StatInRecording(r.config.Path, srcPath)
		if err != nil {
			return err
		}
		if fileInfo.IsDir() {
			if err := yaml.MkdirAllInRecording(r.config.Path, dstPath, fileInfo.Mode().Perm()); err != nil {
				return err
			}
			if err := r.copyDirContents(srcPath, dstPath); err != nil {
				return err
			}
		} else {
			if err := r.copyFile(srcPath, dstPath, fileInfo.Mode()); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *Replayer) copyFile(srcPath, dstPath string, mode os.FileMode) error {
	srcFile, err := yaml.OpenInRecording(r.config.Path, srcPath)
	if err != nil {
		return err
	}
	dstFile, err := yaml.OpenFileInRecording(r.config.Path, dstPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		_ = srcFile.Close()
		return err
	}
	if _, err := io.Copy(dstFile, srcFile); err != nil {
		_ = srcFile.Close()
		_ = dstFile.Close()
		return err
	}
	if err := dstFile.Chmod(mode); err != nil {
		_ = srcFile.Close()
		_ = dstFile.Close()
		return err
	}
	if err := dstFile.Close(); err != nil {
		_ = srcFile.Close()
		return err
	}
	return srcFile.Close()
}

// startupMockCutoff computes the earliest timestamp boundary protecting startup
// mocks from --remove-unused-mocks pruning (restored from v3.8.9).
func startupMockCutoff(testCases []*models.TestCase, keepAll, recordedFirst time.Time) time.Time {
	tcTimes := make([]time.Time, 0, len(testCases))
	for _, tc := range testCases {
		if tc == nil {
			continue
		}
		var candidate time.Time
		if !tc.HTTPReq.Timestamp.IsZero() {
			candidate = tc.HTTPReq.Timestamp
		} else if !tc.GrpcReq.Timestamp.IsZero() {
			candidate = tc.GrpcReq.Timestamp
		} else if tc.Created > 0 {
			candidate = time.Unix(tc.Created, 0)
		}
		if !candidate.IsZero() {
			tcTimes = append(tcTimes, candidate)
		}
	}
	sort.Slice(tcTimes, func(i, j int) bool { return tcTimes[i].Before(tcTimes[j]) })
	if !recordedFirst.IsZero() && (len(tcTimes) == 0 || recordedFirst.Before(tcTimes[0])) {
		return recordedFirst
	}
	if len(tcTimes) > models.StartupMockTestCaseWindow {
		return tcTimes[models.StartupMockTestCaseWindow]
	}
	if len(tcTimes) > 0 {
		return keepAll
	}
	return time.Time{}
}

func retainNoisyTestCaseMocks(noisyTestCaseNames []string, mapping *models.Mapping, consumed map[string]models.MockState) int {
	if len(noisyTestCaseNames) == 0 || mapping == nil || len(mapping.TestCases) == 0 || consumed == nil {
		return 0
	}
	noisySet := make(map[string]struct{}, len(noisyTestCaseNames))
	for _, name := range noisyTestCaseNames {
		if name != "" {
			noisySet[name] = struct{}{}
		}
	}
	if len(noisySet) == 0 {
		return 0
	}
	added := 0
	for _, tc := range mapping.TestCases {
		if _, ok := noisySet[tc.ID]; !ok {
			continue
		}
		for _, mk := range tc.Mocks {
			if mk.Name == "" {
				continue
			}
			if _, exists := consumed[mk.Name]; !exists {
				consumed[mk.Name] = models.MockState{Name: mk.Name, Kind: models.Kind(mk.Kind)}
				added++
			}
		}
	}
	return added
}

// pruneUnusedMocksIfRequested restores v3.8.9 --remove-unused-mocks behaviour
// (Case 40g): when explicitly enabled and the run's consumed-mock set is
// complete, mocked, and cleanly passing (respecting PreserveFailedMocks),
// prune unconsumed mocks while retaining background mocks, noisy-test mocks,
// and startup mocks.
func (r *Replayer) pruneUnusedMocksIfRequested(
	ctx context.Context,
	testSetID string,
	testCases, activeTestCases []*models.TestCase,
	testCaseResults []models.TestResult,
	testSetStatus models.TestSetStatus,
	failure, obsolete, ignored int,
	resultsComplete bool,
	notJudged, unchecked, captureIncomplete, captureUnverified string,
	expectedTestMockMappings map[string][]models.MockEntry,
	passingTotalConsumedMocks map[string]models.MockState,
	actualTestMockMappings *models.Mapping,
	pruneBefore time.Time,
) {
	if !r.config.Test.RemoveUnusedMocks || !r.instrument || r.mockDB == nil {
		return
	}
	if !r.config.Test.Mocking || r.config.Record.GlobalPassthrough {
		r.logger.Info("skipping mock pruning: mocking is disabled or global passthrough is active",
			zap.String("testSetID", testSetID))
		return
	}
	if r.config.Test.PreserveFailedMocks && (failure > 0 || obsolete > 0 || testSetStatus != models.TestSetStatusPassed) {
		r.logger.Info("skipping mock pruning: preserving mocks for failed tests",
			zap.String("testSetID", testSetID), zap.String("reason", "preserve_failed_mocks"))
		return
	}
	if !resultsComplete || testSetStatus != models.TestSetStatusPassed || failure > 0 || obsolete > 0 ||
		notJudged != "" || unchecked != "" || captureIncomplete != "" || captureUnverified != "" {
		r.logger.Warn("skipping mock pruning: this run's consumed-mock set is not complete and passing, so recorded mocks are preserved",
			zap.String("testSetID", testSetID), zap.String("status", string(testSetStatus)))
		return
	}
	for _, res := range testCaseResults {
		if len(res.FailureInfo.CaptureIncomplete) > 0 || len(res.VerdictUnknown()) > 0 ||
			len(res.FailureInfo.NotJudged()) > 0 || res.FailureInfo.MissesUnattributed {
			r.logger.Warn("skipping mock pruning: a test verdict is incomplete or carries capture loss",
				zap.String("testSetID", testSetID), zap.String("testCaseID", res.TestCaseID))
			return
		}
	}
	// On subset or ignored-test runs, only prune if expectedTestMockMappings
	// covers every skipped test (otherwise e.g. --disable-mapping subset runs
	// would delete mocks belonging to unexecuted tests).
	if len(activeTestCases) < len(testCases) || ignored > 0 {
		if len(expectedTestMockMappings) == 0 {
			r.logger.Warn("skipping mock pruning: subset or ignored tests ran without recorded test-mock mappings to protect skipped tests' mocks",
				zap.String("testSetID", testSetID))
			return
		}
		executed := make(map[string]bool, len(activeTestCases))
		for _, tc := range activeTestCases {
			executed[tc.Name] = true
		}
		for _, tc := range testCases {
			if executed[tc.Name] {
				continue
			}
			if _, ok := expectedTestMockMappings[tc.Name]; !ok {
				r.logger.Warn("skipping mock pruning: skipped test has no recorded mapping entry to protect its mocks",
					zap.String("testSetID", testSetID), zap.String("testCaseID", tc.Name))
				return
			}
		}
	}
	for _, name := range r.backgroundMockNames(ctx, testSetID) {
		if _, exists := passingTotalConsumedMocks[name]; !exists {
			passingTotalConsumedMocks[name] = models.MockState{Name: name}
		}
	}
	if r.hookImpl != nil {
		noisyTestCases := r.hookImpl.GetNoisyTestCaseNames(testSetID)
		if len(noisyTestCases) > 0 {
			retainNoisyTestCaseMocks(noisyTestCases, actualTestMockMappings, passingTotalConsumedMocks)
		}
	}
	startupCutoffTime := startupMockCutoff(testCases, pruneBefore, r.recordedFirstTestStart(ctx, testSetID))
	if err := r.mockDB.UpdateMocks(ctx, testSetID, passingTotalConsumedMocks, pruneBefore, startupCutoffTime); err != nil {
		utils.LogError(r.logger, err, "failed to delete unused mocks")
	}
}

// updateTestMappingsIfRequested restores v3.8.9 --update-test-mapping
// behaviour (Case 40g): when explicitly enabled on a mocked, instrumented set
// with complete evidence, persists updated mappings ONLY for cleanly passing
// test cases via StoreMappings (leaving failing or unjudged tests untouched).
// Default runs with UpdateTestMapping=false do not mutate mappings.yaml.
func (r *Replayer) updateTestMappingsIfRequested(
	ctx context.Context,
	testSetID string,
	testSetStatus models.TestSetStatus,
	testCaseResults []models.TestResult,
	resultsComplete bool,
	notJudged, unchecked, captureIncomplete, captureUnverified string,
	actualTestMockMappings *models.Mapping,
) {
	if !r.config.Test.UpdateTestMapping || r.mappingDB == nil || actualTestMockMappings == nil {
		return
	}
	if !r.instrument || !r.config.Test.Mocking || r.config.Record.GlobalPassthrough {
		return
	}
	if (testSetStatus != models.TestSetStatusPassed && testSetStatus != models.TestSetStatusFailed) ||
		notJudged != "" || !resultsComplete || unchecked != "" || captureIncomplete != "" || captureUnverified != "" {
		r.logger.Warn("not writing mappings.yaml: run evidence is incomplete or set did not finish cleanly",
			zap.String("testSetID", testSetID), zap.String("status", string(testSetStatus)))
		return
	}
	for _, res := range testCaseResults {
		if len(res.FailureInfo.CaptureIncomplete) > 0 {
			r.logger.Warn("not writing mappings.yaml: a test in the set lost captured traffic",
				zap.String("testSetID", testSetID), zap.String("testCaseID", res.TestCaseID))
			return
		}
	}
	// Require EVERY row for a TestCaseID to be cleanly PASSED with no unknown/
	// unjudged warning signs; a failing or tainted row poisons that TestCaseID.
	passing := make(map[string]bool, len(testCaseResults))
	tainted := make(map[string]bool)
	for _, res := range testCaseResults {
		cleanPass := res.Status == models.TestStatusPassed &&
			!res.FailureInfo.UnmatchedCallsUnread &&
			!res.FailureInfo.MissesUnattributed &&
			len(res.FailureInfo.CaptureIncomplete) == 0 &&
			len(res.VerdictUnknown()) == 0 &&
			len(res.FailureInfo.NotJudged()) == 0
		if !cleanPass {
			tainted[res.TestCaseID] = true
			delete(passing, res.TestCaseID)
			continue
		}
		if !tainted[res.TestCaseID] {
			passing[res.TestCaseID] = true
		}
	}
	doc := &models.Mapping{
		Version:   string(models.GetVersion()),
		Kind:      models.MappingKind,
		TestSetID: testSetID,
	}
	if len(passing) > 0 && len(actualTestMockMappings.Startup) > 0 {
		doc.Startup = append([]models.MockEntry(nil), actualTestMockMappings.Startup...)
	}
	for _, tc := range actualTestMockMappings.TestCases {
		if passing[tc.ID] {
			doc.TestCases = append(doc.TestCases, tc)
		}
	}
	if len(doc.TestCases) == 0 && len(doc.Startup) == 0 {
		return
	}
	if err := r.StoreMappings(ctx, doc); err != nil {
		r.logger.Error("Error saving test-mock mappings to YAML file", zap.Error(err))
	}
}
