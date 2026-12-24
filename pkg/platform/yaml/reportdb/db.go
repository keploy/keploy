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
	tests  map[string]map[string][]models.TestResult
	m      sync.Mutex
	Logger *zap.Logger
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
}

func New(logger *zap.Logger, reportPath string) *TestReport {
	return NewWithFormat(logger, reportPath, yaml.FormatYAML)
}

func NewWithFormat(logger *zap.Logger, reportPath string, format yaml.Format) *TestReport {
	return &TestReport{
		tests:  make(map[string]map[string][]models.TestResult),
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
		clear(fe.tests)
		return
	}
	if testSetID == "" {
		delete(fe.tests, testRunID)
		return
	}
	if sets, ok := fe.tests[testRunID]; ok {
		delete(sets, testSetID)
		if len(sets) == 0 {
			delete(fe.tests, testRunID)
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
	defer fe.m.Unlock()

	testSet := fe.tests[testRunID]
	if testSet == nil {
		testSet = make(map[string][]models.TestResult)
		testSet[testSetID] = []models.TestResult{*result}
	} else {
		testSet[testSetID] = append(testSet[testSetID], *result)
	}
	fe.tests[testRunID] = testSet
	return nil
}

func (fe *TestReport) GetTestCaseResults(_ context.Context, testRunID string, testSetID string) ([]models.TestResult, error) {
	fe.m.Lock()
	defer fe.m.Unlock()

	testRun, ok := fe.tests[testRunID]
	if !ok {
		return []models.TestResult{}, fmt.Errorf("%s found no test results for test report with id: %s", utils.Emoji, testRunID)
	}
	testSetResults, ok := testRun[testSetID]
	if !ok {
		return []models.TestResult{}, fmt.Errorf("%s found no test results for test set with id: %s", utils.Emoji, testSetID)
	}
	return testSetResults, nil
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
	err := yaml.WriteRecordingFileStreamF(ctx, fe.Logger, fe.recording(), reportPath, testReport.Name, fe.Format, func(w io.Writer) error {
		return writeReportStream(ctx, w, fe.Format, testReport)
	})
	if err != nil {
		utils.LogError(fe.Logger, err, "failed to write the report", zap.String("session", filepath.Base(reportPath)))
		return err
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
			item, rerr := withBodies(tests[i])
			if rerr != nil {
				return rerr
			}
			itemWrap.Tests[0] = sanitizeTestForYAML(item)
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
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("    ", "  ")
	const maxRetainedJSONBuf = 1 << 20
	for i := range tests {
		if err := ctx.Err(); err != nil {
			return err
		}
		item, rerr := withBodies(tests[i])
		if rerr != nil {
			return rerr
		}
		item = sanitizeTestForYAML(item)
		buf.Reset()
		buf.WriteString("    ")
		if merr := enc.Encode(&item); merr != nil {
			return fmt.Errorf("%s failed to marshal report document. error: %s", utils.Emoji, merr.Error())
		}
		b := buf.Bytes()
		if len(b) > 0 && b[len(b)-1] == '\n' {
			b = b[:len(b)-1]
		}
		if _, werr := w.Write(b); werr != nil {
			return werr
		}
		if i+1 < len(tests) {
			if _, werr := io.WriteString(w, ",\n"); werr != nil {
				return werr
			}
		} else {
			if _, werr := io.WriteString(w, "\n"); werr != nil {
				return werr
			}
		}
		if buf.Cap() > maxRetainedJSONBuf {
			buf = bytes.Buffer{}
			enc = json.NewEncoder(&buf)
			enc.SetIndent("    ", "  ")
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

// withBodies is tc with the bodies a replay kept off the heap while its set
// ran put back (models.TestResult.RestoreBodies), for this one item's write:
// the report holds every result whole, as one kept whole in memory writes.
// tc itself, which the caller holds, gets none back.
func withBodies(tc models.TestResult) (models.TestResult, error) {
	if err := tc.RestoreBodies(); err != nil {
		return tc, fmt.Errorf("%s failed to write the report: %w", utils.Emoji, err)
	}
	return tc, nil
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
