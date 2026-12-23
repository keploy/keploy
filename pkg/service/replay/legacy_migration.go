package replay

import (
	"context"
	"os"
	"path/filepath"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// mappingRecordedWithMarker is implemented by mapdb.MappingDb so stamping
// RecordedWith preserves existing YAML comments and formatting.
type mappingRecordedWithMarker interface {
	MarkRecordedWith(ctx context.Context, testSetID, feature string) error
}

const legacyMigrationMarkerName = ".proven-migrated"

// hasLegacyMigrationMarker reports whether a mappingless on-disk test set has
// already completed its one-time automatic learn migration in a prior process.
func hasLegacyMigrationMarker(basePath, testSetID string) bool {
	if basePath == "" || testSetID == "" {
		return false
	}
	st, err := os.Stat(filepath.Join(basePath, testSetID, legacyMigrationMarkerName))
	return err == nil && !st.IsDir()
}

// writeLegacyMigrationMarker atomically records that a mappingless on-disk
// legacy test set has completed its automatic learn migration so subsequent
// processes never re-run Learn mode and mask future regressions.
func writeLegacyMigrationMarker(basePath, testSetID string) error {
	if basePath == "" || testSetID == "" {
		return nil
	}
	dir := filepath.Join(basePath, testSetID)
	tmp, err := os.CreateTemp(dir, legacyMigrationMarkerName+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.WriteString(models.RecordedWithProvenMigrated + "\n"); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, filepath.Join(dir, legacyMigrationMarkerName)); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// hasOnDiskMocksFile reports whether testSetID has a non-empty recorded mocks
// file on disk under basePath. Pre-flip `keploy record` runs did not write
// mappings.yaml, so an instrumented replay of an on-disk legacy recording sees
// m == nil from GetMapping while mocks.yaml/json/gob exists on disk.
func hasOnDiskMocksFile(basePath, testSetID string) bool {
	if basePath == "" || testSetID == "" {
		return false
	}
	dir := filepath.Join(basePath, testSetID)
	for _, name := range []string{"mocks.yaml", "mocks.json", "mocks.gob"} {
		if st, err := os.Stat(filepath.Join(dir, name)); err == nil && !st.IsDir() && st.Size() > 0 {
			return true
		}
	}
	return false
}

func hasOnDiskTestSetDir(basePath, testSetID string) bool {
	if basePath == "" || testSetID == "" {
		return false
	}
	st, err := os.Stat(filepath.Join(basePath, testSetID))
	return err == nil && st.IsDir()
}

// maybeMigrateLegacyTestSet checks whether testSetID is an unmarked legacy
// recording (its mappings.yaml lacks models.RecordedWithS12Routing, or it is
// an instrumented on-disk recording with no mappings.yaml at all) and, when
// not already running a learn round, triggers either the registered
// LegacyMigrationHook or an automatic in-place learn pass so existing
// recordings upgrade cleanly without a manual re-record.
//
// Returns true when the user stopped the automatic learn pass (e.g. Ctrl+C /
// context cancellation not caused by a kept app exit) so the caller can write
// a USER_ABORT ("stopped by user") report instead of falling through to
// RunTestSet on an already-cancelled context (which leaves NO_REPORT).
func (r *Replayer) maybeMigrateLegacyTestSet(ctx context.Context, testSetID, testRunID string, effectiveKeepAlive bool) (abortedByUser bool) {
	if r == nil || r.config == nil || r.config.Test.Learn || r.config.Test.AutoReplay || r.mappingDB == nil {
		return false
	}
	if r.migratedSets == nil {
		r.migratedSets = make(map[string]bool)
	}
	if r.migratedSets[testSetID] {
		return false
	}
	mr, ok := r.mappingDB.(mappingReader)
	if !ok {
		return false
	}
	m, err := mr.GetMapping(ctx, testSetID)
	if err != nil {
		return false
	}
	if m == nil {
		if !r.instrument || !hasOnDiskMocksFile(r.config.Path, testSetID) || hasLegacyMigrationMarker(r.config.Path, testSetID) {
			return false
		}
	} else {
		if (m.WasRecordedWith(models.RecordedWithS12Routing) || m.WasRecordedWith(models.RecordedWithProvenMigrated)) && !hasUnsettledConcurrentGroups(m) {
			return false
		}
		// A mockless on-disk test set (e.g. recorded with --disableAutoReplay
		// so mappings.yaml exists without s12-routing, and no mocks file exists
		// on disk) has no mocks to learn or migrate; running a second pass of
		// the app would only duplicate side-effects such as clock reads.
		if hasOnDiskTestSetDir(r.config.Path, testSetID) && !hasOnDiskMocksFile(r.config.Path, testSetID) {
			return false
		}
	}
	r.migratedSets[testSetID] = true

	if hook := registeredLegacyMigrationHook(); hook != nil {
		r.logger.Info("migrating legacy test-set via registered auto-learn migration hook",
			zap.String("test-set", testSetID))
		err := hook(ctx, testSetID)
		if stoppedByItsUser(ctx) {
			delete(r.migratedSets, testSetID)
			return true
		}
		if err != nil {
			r.logger.Warn("legacy test-set migration hook failed; continuing with exact replay",
				zap.String("test-set", testSetID),
				zap.Error(err))
			return false
		}
		if m == nil {
			if after, afterErr := mr.GetMapping(ctx, testSetID); afterErr == nil && after == nil {
				if err := writeLegacyMigrationMarker(r.config.Path, testSetID); err != nil {
					r.logger.Debug("failed to write legacy migration marker after hook",
						zap.String("test-set", testSetID),
						zap.Error(err))
				}
			}
		}
		return false
	}

	r.logger.Info("upgrading unmarked legacy test-set via automatic learn pass",
		zap.String("test-set", testSetID))

	// Save replay config, finalAttempt, and run-level counters/mocks so the
	// migration learn pass cannot stop a --keep-app-alive app prematurely or
	// leak metrics/state into the real RunTestSet that immediately follows.
	prevLearn, prevPool, prevLearnsNoise, prevShareConcurrent := r.config.Test.Learn, r.config.Test.LearnPool, r.config.Test.LearnsNoise, r.config.Test.ShareConcurrent
	prevSkipCov, prevDisableLineCov := r.config.Test.SkipCoverage, r.config.Test.DisableLineCoverage
	prevFinalAttempt := r.finalAttempt
	prevLegacyMigrating := r.legacyMigrating

	r.completeTestReportMu.RLock()
	prevTotal := r.totalTests
	prevPassed := r.totalTestPassed
	prevFailed := r.totalTestFailed
	prevObsolete := r.totalTestObsolete
	prevIgnored := r.totalTestIgnored
	prevTimeTaken := r.totalTestTimeTaken
	prevSetRefusal := r.setRefusal
	prevCompleteReport, hadCompleteReport := r.completeTestReport[testSetID]
	prevConsumed := map[string]struct{}(nil)
	if r.consumedMockNames != nil {
		prevConsumed = make(map[string]struct{}, len(r.consumedMockNames))
		for k := range r.consumedMockNames {
			prevConsumed[k] = struct{}{}
		}
	}
	r.completeTestReportMu.RUnlock()
	prevFailures := r.mockMismatchFailures.snapshot()
	prevKept := r.keptInside.save()

	learnRunID := "migrate-learn"
	if testRunID != "" {
		learnRunID = testRunID + "-migrate-learn"
	}

	defer func() {
		r.config.Test.Learn = prevLearn
		r.config.Test.LearnPool = prevPool
		r.config.Test.LearnsNoise = prevLearnsNoise
		r.config.Test.ShareConcurrent = prevShareConcurrent
		r.config.Test.SkipCoverage = prevSkipCov
		r.config.Test.DisableLineCoverage = prevDisableLineCov
		r.finalAttempt = prevFinalAttempt
		r.legacyMigrating = prevLegacyMigrating

		// Reset per-set mutable state populated by the learn pass.
		r.exact = nil
		r.setEnd, r.setEndCalls, r.setEndAnswers = nil, nil, nil
		r.setAppExit = models.AppError{}
		r.setInternalErr = nil
		r.setLearnPersisted = false
		r.setSharesWrittenToDisk = false
		r.setRunID = ""

		r.completeTestReportMu.Lock()
		r.totalTests = prevTotal
		r.totalTestPassed = prevPassed
		r.totalTestFailed = prevFailed
		r.totalTestObsolete = prevObsolete
		r.totalTestIgnored = prevIgnored
		r.totalTestTimeTaken = prevTimeTaken
		r.setRefusal = prevSetRefusal
		if hadCompleteReport {
			if r.completeTestReport == nil {
				r.completeTestReport = make(map[string]TestReportVerdict)
			}
			r.completeTestReport[testSetID] = prevCompleteReport
		} else if r.completeTestReport != nil {
			delete(r.completeTestReport, testSetID)
		}
		r.consumedMockNames = prevConsumed
		r.completeTestReportMu.Unlock()
		r.mockMismatchFailures.restore(prevFailures)
		r.keptInside.restore(prevKept)

		if r.reportDB != nil {
			r.reportDB.ClearTestCaseResults(context.WithoutCancel(ctx), learnRunID, testSetID)
		}
		if r.config.Path != "" && filepath.Base(learnRunID) == learnRunID {
			_ = os.RemoveAll(filepath.Join(r.config.Path, "reports", learnRunID))
		}
	}()

	r.config.Test.Learn = true
	r.config.Test.LearnPool = true
	r.config.Test.LearnsNoise = true
	r.config.Test.ShareConcurrent = true
	r.config.Test.SkipCoverage = true
	r.config.Test.DisableLineCoverage = true
	r.finalAttempt = false
	r.legacyMigrating = true
	r.setEnd, r.setEndCalls, r.setEndAnswers = nil, nil, nil
	r.setAppExit = models.AppError{}
	r.setInternalErr = nil
	r.setLearnPersisted = false
	r.setSharesWrittenToDisk = false
	r.exact = nil

	runSet := r.RunTestSet
	if r.legacyLearnRunner != nil {
		runSet = r.legacyLearnRunner
	}
	migrateOut := utils.NewChildOutputTail(16 << 10)
	migrateCtx := utils.WithChildOutputCapture(utils.WithSuppressChildOutput(ctx), migrateOut)
	learnStatus, learnErr := runSet(migrateCtx, testSetID, learnRunID, effectiveKeepAlive)
	if stoppedByItsUser(ctx) {
		delete(r.migratedSets, testSetID)
		r.logger.Info("automatic legacy learn pass stopped by user; skipping proven-migrated stamp",
			zap.String("test-set", testSetID),
			zap.String("status", string(learnStatus)))
		return true
	}
	if learnErr != nil || r.setInternalErr != nil || learnStatus != models.TestSetStatusPassed || !r.setLearnPersisted {
		fields := []zap.Field{
			zap.String("test-set", testSetID),
			zap.String("status", string(learnStatus)),
			zap.Bool("persisted", r.setLearnPersisted),
			zap.Error(learnErr),
			zap.NamedError("set_internal_err", r.setInternalErr),
		}
		if tail := migrateOut.String(); tail != "" {
			fields = append(fields, zap.String("app_output", tail))
		}
		r.logger.Warn("automatic legacy learn pass did not pass and persist cleanly; skipping proven-migrated stamp and continuing with replay", fields...)
		return false
	}

	// For a legacy recording without mappings.yaml: if settled concurrent
	// shares already wrote mappings.yaml (carrying RecordedWithProvenMigrated),
	// no separate marker file is needed. Otherwise do NOT create an empty
	// mappings.yaml (which would alter background/worker derivation when
	// m == nil); write the durable one-time migration marker instead so
	// subsequent `keploy test` processes never re-run Learn mode.
	if m == nil {
		if r.setSharesWrittenToDisk {
			return false
		}
		markerPath := filepath.Join(r.config.Path, testSetID, legacyMigrationMarkerName)
		if err := writeLegacyMigrationMarker(r.config.Path, testSetID); err != nil {
			if isReadOnlyFSError(err) {
				r.logger.Info("could not write legacy migration marker (read-only filesystem); continuing with replay",
					zap.String("test-set", testSetID),
					zap.String("file", markerPath))
				return false
			}
			r.logger.Debug("failed to write legacy migration marker for mappingless test-set",
				zap.String("test-set", testSetID),
				zap.Error(err))
			return false
		}
		if r.config.Path != "" {
			r.logger.Info("wrote legacy migration marker on disk",
				zap.String("test-set", testSetID),
				zap.String("file", markerPath))
		}
		return false
	}

	// If m already carried RecordedWithS12Routing or RecordedWithProvenMigrated
	// (we ran only to settle unsettled concurrent groups), keep its existing
	// recordedWith mark intact.
	if m.WasRecordedWith(models.RecordedWithS12Routing) || m.WasRecordedWith(models.RecordedWithProvenMigrated) {
		return false
	}

	mapPath := filepath.Join(r.config.Path, testSetID, "mappings.yaml")
	// Mark mappings.yaml with RecordedWithProvenMigrated (NOT
	// RecordedWithS12Routing, which would falsely enable looser S12
	// background serving on pre-flip sets). Prefer MarkRecordedWith to
	// preserve existing YAML comments and formatting.
	if marker, ok := r.mappingDB.(mappingRecordedWithMarker); ok {
		if err := marker.MarkRecordedWith(ctx, testSetID, models.RecordedWithProvenMigrated); err != nil {
			if isReadOnlyFSError(err) {
				r.logger.Info("could not stamp mappings.yaml with proven-migrated (read-only filesystem); continuing with replay",
					zap.String("test-set", testSetID),
					zap.String("file", mapPath))
				return false
			}
			r.logger.Debug("failed to stamp migrated test-set mappings.yaml via MarkRecordedWith",
				zap.String("test-set", testSetID),
				zap.Error(err))
			return false
		}
		r.logger.Info("updated mappings.yaml on disk with proven-migrated stamp",
			zap.String("test-set", testSetID),
			zap.String("file", mapPath))
		return false
	}
	if cur, curErr := mr.GetMapping(ctx, testSetID); curErr == nil && cur != nil {
		m = cur
	}
	if m.TestSetID == "" {
		m.TestSetID = testSetID
	}
	if !m.WasRecordedWith(models.RecordedWithProvenMigrated) {
		m.RecordedWith = append(m.RecordedWith, models.RecordedWithProvenMigrated)
	}
	if err := r.mappingDB.Insert(ctx, m); err != nil {
		if isReadOnlyFSError(err) {
			r.logger.Info("could not stamp mappings.yaml with proven-migrated (read-only filesystem); continuing with replay",
				zap.String("test-set", testSetID),
				zap.String("file", mapPath))
			return false
		}
		r.logger.Debug("failed to stamp migrated test-set mappings.yaml",
			zap.String("test-set", testSetID),
			zap.Error(err))
		return false
	}
	r.logger.Info("updated mappings.yaml on disk with proven-migrated stamp",
		zap.String("test-set", testSetID),
		zap.String("file", mapPath))
	return false
}

// recordInterruptedLegacyMigrationAbort writes a USER_ABORT ("stopped by user")
// test report for testSetID when the user stops an unmarked legacy recording's
// automatic learn pass (e.g. via Ctrl+C), instead of falling through to
// RunTestSet on an already-cancelled context and leaving NO_REPORT.
func (r *Replayer) recordInterruptedLegacyMigrationAbort(ctx context.Context, testSetID, testRunID string) models.TestSetStatus {
	if r != nil {
		cmdUsed := ""
		if r.config != nil {
			cmdUsed = r.config.Test.CmdUsed
		}
		abortReport := &models.TestReport{
			Version:       models.GetVersion(),
			TestSet:       testSetID,
			Status:        string(models.TestSetStatusUserAbort),
			FailureReason: "stopped by user",
			CmdUsed:       cmdUsed,
			Proven:        true,
		}
		r.noteSetEnd(abortReport)
		if r.reportDB != nil {
			if repErr := r.reportDB.InsertReport(context.WithoutCancel(ctx), testRunID, testSetID, abortReport); repErr != nil {
				utils.LogError(r.logger, repErr, "failed to insert user-abort report after interrupted legacy learn pass")
			}
		}
	}
	return models.TestSetStatusUserAbort
}
