// Package reportdb provides functionality for managing test reports in a database.
package reportdb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

type TestReport struct {
	tests        map[string]map[string]*resultBucket
	spillEnabled map[string]map[string]bool
	m            sync.Mutex
	Logger       *zap.Logger
	// Path is the reports folder, <keploy>/reports. Its files are read and
	// written inside the recording, the folder Path is in (recording), not
	// inside Path: a reports folder that a cloned repository carries as a link
	// out of the recording is then a link out, and refused with why.
	Path   string
	Name   string
	Format yaml.Format
	// MaxItemBytes optionally overrides the per-item byte cap when streaming a
	// report from disk. Zero falls back to DefaultMaxItemBytes (128 MiB).
	// Env var KEPLOY_REPORT_MAX_ITEM_BYTES takes precedence when set.
	MaxItemBytes int64
	// SpillThresholdBytes optionally overrides the per-set unique body-byte
	// threshold above which TestResult bodies offload to an unlinked temp file
	// in os.TempDir() ($TMPDIR). Zero falls back to DefaultSpillThresholdBytes
	// (64 MiB); negative disables spilling.
	SpillThresholdBytes int64

	// Unexported test hooks for deterministic spill write-failure testing.
	maxSpillFileBytes int64
	writeSpillHook    func(off int64, n int) error
}

func New(logger *zap.Logger, reportPath string) *TestReport {
	return NewWithFormat(logger, reportPath, yaml.FormatYAML)
}

func NewWithFormat(logger *zap.Logger, reportPath string, format yaml.Format) *TestReport {
	return &TestReport{
		tests:  make(map[string]map[string]*resultBucket),
		m:      sync.Mutex{},
		Logger: logger,
		Path:   reportPath,
		Format: format,
	}
}

func (fe *TestReport) ClearTestCaseResults(_ context.Context, testRunID string, testSetID string) {
	fe.m.Lock()
	defer fe.m.Unlock()

	if testRunID == "" && testSetID == "" {
		for runID, sets := range fe.tests {
			for _, bucket := range sets {
				_ = bucket.close(fe.Logger)
			}
			delete(fe.tests, runID)
		}
		clear(fe.spillEnabled)
		return
	}
	if testSetID == "" {
		if sets, ok := fe.tests[testRunID]; ok {
			for _, bucket := range sets {
				_ = bucket.close(fe.Logger)
			}
			delete(fe.tests, testRunID)
		}
		delete(fe.spillEnabled, testRunID)
		return
	}
	if sets, ok := fe.tests[testRunID]; ok {
		if bucket, exists := sets[testSetID]; exists {
			_ = bucket.close(fe.Logger)
			delete(sets, testSetID)
		}
		if len(sets) == 0 {
			delete(fe.tests, testRunID)
		}
	}
	if sets, ok := fe.spillEnabled[testRunID]; ok {
		delete(sets, testSetID)
		if len(sets) == 0 {
			delete(fe.spillEnabled, testRunID)
		}
	}
}

// recording is the recording the reports folder is in: the root its files are
// read and written inside (see Path).
func (fe *TestReport) recording() string {
	return filepath.Dir(fe.Path)
}

// GetAllTestRunIDs lists the test runs in the reports folder, once the folder
// is known to lie inside the recording: one that links out is refused, with
// why, rather than listed.
func (fe *TestReport) GetAllTestRunIDs(ctx context.Context) ([]string, error) {
	if _, err := yaml.StatInRecording(fe.recording(), fe.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return yaml.ReadSessionIndices(ctx, fe.Path, fe.Logger, yaml.ModeDir)
}

func (fe *TestReport) InsertTestCaseResult(_ context.Context, testRunID string, testSetID string, result *models.TestResult) error {
	fe.m.Lock()
	allowStartSpill := fe.isResultSpillEnabledLocked(testRunID, testSetID)
	bucket := fe.ensureBucketLocked(testRunID, testSetID)
	freedLargeSpill := bucket.append(result, fe.effectiveSpillThresholdBytes(), allowStartSpill, fe.Path, fe.spillWriteOptions(), fe.Logger)
	fe.m.Unlock()
	if freedLargeSpill {
		debug.FreeOSMemory()
	}
	return nil
}

func (fe *TestReport) GetTestCaseResults(ctx context.Context, testRunID string, testSetID string) ([]models.TestResult, error) {
	fe.m.Lock()
	testRun, ok := fe.tests[testRunID]
	if !ok {
		fe.m.Unlock()
		return []models.TestResult{}, fmt.Errorf("%s found no test results for test report with id: %s", utils.Emoji, testRunID)
	}
	bucket, ok := testRun[testSetID]
	if !ok {
		fe.m.Unlock()
		return []models.TestResult{}, fmt.Errorf("%s found no test results for test set with id: %s", utils.Emoji, testSetID)
	}
	if !bucket.spilled() {
		res := bucket.mem
		fe.m.Unlock()
		return res, nil
	}
	snap := bucket.snapshot(fe.Logger)
	fe.m.Unlock()
	defer snap.release()

	out := make([]models.TestResult, 0, len(snap.mem))
	if err := snap.rangeRows(context.WithoutCancel(ctx), false, func(r *models.TestResult) error {
		out = append(out, *r)
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// GetReport reads a test-set report from disk by streaming it item-by-item,
// with no 512 MiB whole-file size cap. Regular-file, recording-containment,
// size-stability, and per-item bounds are still enforced.
func (fe *TestReport) GetReport(ctx context.Context, testRunID string, testSetID string) (*models.TestReport, error) {
	return fe.readReport(ctx, testRunID, testSetID, 0)
}

// readReport is GetReport, optionally bounded to at most limit bytes when
// limit > 0. When limit <= 0, the report is streamed item-by-item with no
// whole-file size cap.
func (fe *TestReport) readReport(ctx context.Context, testRunID string, testSetID string, limit int64) (*models.TestReport, error) {
	var tests []models.TestResult
	head, meta, err := fe.streamReportWithLimit(ctx, testRunID, testSetID, limit, fe.effectiveMaxItemBytes(), func(tc *models.TestResult) error {
		tests = append(tests, *tc)
		return nil
	})
	if err != nil {
		if head == nil {
			return nil, err
		}
		return head, err
	}
	if len(tests) > 0 {
		head.Tests = tests
	} else if meta.nonNilEmpty {
		head.Tests = []models.TestResult{}
	}
	return head, nil
}

func (fe *TestReport) InsertReport(ctx context.Context, testRunID string, testSetID string, testReport *models.TestReport) error {
	reportPath := filepath.Join(fe.Path, testRunID)

	if testReport.Name == "" {
		testReport.Name = testSetID + "-report"
	}

	testReport.CreatedAt = time.Now().Unix()

	// Stream the report head and each TestResult one at a time through
	// WriteRecordingFileStreamF so a large set never materializes the full
	// YAML node tree or full marshaled byte buffer in memory at once.
	// When testReport.Tests is nil and this store holds results for the set
	// (including spilled sets), stream directly from the bucket one row at a
	// time without materializing []models.TestResult.
	err := yaml.WriteRecordingFileStreamF(ctx, fe.Logger, fe.recording(), reportPath, testReport.Name, fe.Format, func(w io.Writer) error {
		if testReport.Tests == nil && testReport.Status != string(models.TestStatusRunning) {
			if snap, ok := fe.snapshotNonEmptyBucket(testRunID, testSetID); ok {
				defer snap.release()
				return writeReportStreamFromBucket(ctx, w, fe.Format, testReport, snap)
			}
		} else if lease := spillLeaseFromContext(ctx); lease != nil {
			return writeReportStreamWithLease(ctx, w, fe.Format, testReport, lease)
		}
		return writeReportStream(ctx, w, fe.Format, testReport)
	})
	if err != nil {
		utils.LogError(fe.Logger, err, "failed to write the report", zap.String("session", filepath.Base(reportPath)))
		return err
	}
	if testReport.Tests != nil {
		fe.syncBucketVerdicts(testRunID, testSetID, testReport.Tests)
	}
	return nil
}

// singleTestYAML wraps one TestResult under the top-level `tests` key so
// yaml.v3 marshals it at the exact indentation and 80-column wrapping depth
// that yaml.Marshal(&models.TestReport{...}) uses.
type singleTestYAML struct {
	Tests [1]models.TestResult `yaml:"tests"`
}

func writeReportStream(ctx context.Context, w io.Writer, format yaml.Format, testReport *models.TestReport) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	head := *testReport
	head.Tests = nil
	sanitizeHeadForYAML(&head)

	if format == yaml.FormatJSON {
		return writeReportStreamJSON(ctx, w, &head, testReport.Tests)
	}
	return writeReportStreamYAML(ctx, w, format == yaml.FormatYAML, &head, testReport.Tests)
}

func writeReportStreamYAML(ctx context.Context, w io.Writer, withVersionComment bool, head *models.TestReport, tests []models.TestResult) error {
	headBytes, err := yamlLib.Marshal(head)
	if err != nil {
		return fmt.Errorf("%s failed to marshal report document. error: %s", utils.Emoji, err.Error())
	}
	before, after := splitReportYAMLAtTestSet(headBytes)

	if withVersionComment {
		if _, err := io.WriteString(w, utils.GetVersionAsComment()); err != nil {
			return err
		}
	}
	if len(before) > 0 {
		if _, err := w.Write(before); err != nil {
			return err
		}
	}
	if len(tests) > 0 {
		if _, err := io.WriteString(w, "tests:\n"); err != nil {
			return err
		}
		var itemWrap singleTestYAML
		const testsPrefix = "tests:\n"
		for i := range tests {
			if err := ctx.Err(); err != nil {
				return err
			}
			itemWrap.Tests[0] = sanitizeTestForYAML(tests[i])
			one, merr := yamlLib.Marshal(&itemWrap)
			if merr != nil {
				return fmt.Errorf("%s failed to marshal report document. error: %s", utils.Emoji, merr.Error())
			}
			if !bytes.HasPrefix(one, []byte(testsPrefix)) {
				return fmt.Errorf("%s failed to marshal report test item: unexpected YAML header", utils.Emoji)
			}
			if _, werr := w.Write(one[len(testsPrefix):]); werr != nil {
				return werr
			}
		}
	}
	if len(after) > 0 {
		if _, err := w.Write(after); err != nil {
			return err
		}
	}
	return nil
}

// splitReportYAMLAtTestSet splits a marshaled TestReport YAML document (with
// Tests == nil) right before the top-level `test_set:` key, which sits
// immediately after `tests:` in models.TestReport (and has no omitempty).
func splitReportYAMLAtTestSet(b []byte) (before, after []byte) {
	if bytes.HasPrefix(b, []byte("test_set:")) {
		return nil, b
	}
	if idx := bytes.Index(b, []byte("\ntest_set:")); idx >= 0 {
		return b[:idx+1], b[idx+1:]
	}
	return b, nil
}

func writeReportStreamJSON(ctx context.Context, w io.Writer, head *models.TestReport, tests []models.TestResult) error {
	headBytes, err := json.MarshalIndent(head, "", "  ")
	if err != nil {
		return fmt.Errorf("%s failed to marshal report document. error: %s", utils.Emoji, err.Error())
	}
	const testsNullMarker = "\n  \"tests\": null,\n"
	idx := bytes.Index(headBytes, []byte(testsNullMarker))
	if idx < 0 {
		return fmt.Errorf("%s failed to locate tests field in marshaled JSON report head", utils.Emoji)
	}
	if tests == nil {
		_, err = w.Write(headBytes)
		return err
	}
	before := headBytes[:idx+1]
	after := headBytes[idx+len(testsNullMarker):]
	if len(tests) == 0 {
		if _, err := w.Write(before); err != nil {
			return err
		}
		if _, err := io.WriteString(w, "  \"tests\": [],\n"); err != nil {
			return err
		}
		_, err = w.Write(after)
		return err
	}
	if _, err := w.Write(before); err != nil {
		return err
	}
	if _, err := io.WriteString(w, "  \"tests\": [\n"); err != nil {
		return err
	}
	var compactBuf bytes.Buffer
	enc := json.NewEncoder(&compactBuf)
	var outBuf []byte
	const maxRetainedJSONBuf = 1 << 20
	for i := range tests {
		if err := ctx.Err(); err != nil {
			return err
		}
		item := sanitizeTestForYAML(tests[i])
		compactBuf.Reset()
		if merr := enc.Encode(&item); merr != nil {
			return fmt.Errorf("%s failed to marshal report document. error: %s", utils.Emoji, merr.Error())
		}
		raw := compactBuf.Bytes()
		if len(raw) > 0 && raw[len(raw)-1] == '\n' {
			raw = raw[:len(raw)-1]
		}
		outBuf = appendIndentedJSON(outBuf[:0], raw, "    ", "  ")
		if i+1 < len(tests) {
			outBuf = append(outBuf, ',', '\n')
		} else {
			outBuf = append(outBuf, '\n')
		}
		if _, werr := w.Write(outBuf); werr != nil {
			return werr
		}
		if compactBuf.Cap() > maxRetainedJSONBuf {
			compactBuf = bytes.Buffer{}
			enc = json.NewEncoder(&compactBuf)
		}
		if cap(outBuf) > maxRetainedJSONBuf {
			outBuf = nil
		}
	}
	if _, err := io.WriteString(w, "  ],\n"); err != nil {
		return err
	}
	_, err = w.Write(after)
	return err
}

func sanitizeHeadForYAML(report *models.TestReport) {
	report.AppLogs = normalizeReportYAMLText(report.AppLogs)
	report.FailureReason = normalizeReportYAMLText(report.FailureReason)
	report.CmdUsed = normalizeReportYAMLText(report.CmdUsed)
	// Each call's process as a file holds it (models.PersistedCalls): why
	// keploy named none, and the kernel pid, travel to the replay and are
	// never written, so the report is the same, whatever pid the process had.
	report.UnclaimedCalls, _ = models.PersistedCalls(report.UnclaimedCalls)
	report.SetAnswers, _ = models.PersistedCalls(report.SetAnswers)
}

func sanitizeTestForYAML(tc models.TestResult) models.TestResult {
	answers, a := models.PersistedCalls(tc.Answers)
	misses, m := models.PersistedCalls(tc.FailureInfo.UnmatchedCalls)
	if a {
		tc.Answers = answers
	}
	if m {
		tc.FailureInfo.UnmatchedCalls = misses
	}
	return tc
}

func normalizeReportYAMLText(value string) string {
	if value == "" {
		return ""
	}

	value = strings.ToValidUTF8(value, "")
	value = strings.ReplaceAll(value, "\r\n", "\n")
	value = strings.ReplaceAll(value, "\r", "\n")
	value = strings.ReplaceAll(value, "\t", "  ")

	var builder strings.Builder
	builder.Grow(len(value))
	for _, r := range value {
		if r == '\n' {
			builder.WriteRune(r)
			continue
		}
		if r == utf8.RuneError || unicode.IsControl(r) {
			continue
		}
		builder.WriteRune(r)
	}

	return builder.String()
}

func (fe *TestReport) UpdateReport(ctx context.Context, testRunID string, coverageReport any) error {
	reportPath := filepath.Join(fe.Path, testRunID)

	data, err := yaml.MarshalGeneric(fe.Format, &coverageReport)
	if err != nil {
		return fmt.Errorf("%s failed to marshal coverage document. error: %s", utils.Emoji, err.Error())
	}

	err = yaml.WriteRecordingFileF(ctx, fe.Logger, fe.recording(), reportPath, "coverage", data, false, fe.Format)
	if err != nil {
		utils.LogError(fe.Logger, err, "failed to write the coverage report", zap.String("session", filepath.Base(reportPath)))
		return err
	}
	return nil
}
