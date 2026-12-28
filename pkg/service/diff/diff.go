package diff

import (
	"context"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/service/report"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

type Diff struct {
	logger   *zap.Logger
	reportDB ReportDB
	testDB   TestDB
}

type StatusChange struct {
	TestSet    string
	TestCaseID string
	Before     models.TestStatus
	After      models.TestStatus
}

type DiffResult struct {
	Regressions       []StatusChange
	Fixes             []StatusChange
	StatusTransitions []StatusChange
	// Added holds test cases present in the second run only.
	Added []StatusChange
	// Removed holds test cases present in the first run only.
	Removed   []StatusChange
	Unchanged []StatusChange
}

// StatusAbsent represents the status of a test case that does not exist in a run.
const StatusAbsent models.TestStatus = ""

func New(logger *zap.Logger, reportDB ReportDB, testDB TestDB) *Diff {
	return &Diff{
		logger:   logger,
		reportDB: reportDB,
		testDB:   testDB,
	}
}

func ComputeDiff(report1, report2 *models.TestReport) *DiffResult {
	result := &DiffResult{
		Regressions:       make([]StatusChange, 0),
		Fixes:             make([]StatusChange, 0),
		StatusTransitions: make([]StatusChange, 0),
		Added:             make([]StatusChange, 0),
		Removed:           make([]StatusChange, 0),
		Unchanged:         make([]StatusChange, 0),
	}
	left := make(map[string]models.TestStatus)
	if report1 != nil {
		left = make(map[string]models.TestStatus, len(report1.Tests))
		for _, test := range report1.Tests {
			id := strings.TrimSpace(test.TestCaseID)
			if id == "" {
				continue
			}
			left[id] = test.Status
		}
	}

	right := make(map[string]models.TestStatus)
	if report2 != nil {
		right = make(map[string]models.TestStatus, len(report2.Tests))
		for _, test := range report2.Tests {
			id := strings.TrimSpace(test.TestCaseID)
			if id == "" {
				continue
			}
			right[id] = test.Status
		}
	}

	commonIDs := make([]string, 0, len(left))
	removedIDs := make([]string, 0)
	for id := range left {
		if _, ok := right[id]; ok {
			commonIDs = append(commonIDs, id)
			continue
		}
		removedIDs = append(removedIDs, id)
	}
	sort.Strings(commonIDs)
	sort.Strings(removedIDs)

	addedIDs := make([]string, 0)
	for id := range right {
		if _, ok := left[id]; !ok {
			addedIDs = append(addedIDs, id)
		}
	}
	sort.Strings(addedIDs)

	for _, id := range commonIDs {
		before := left[id]
		after := right[id]
		change := StatusChange{
			TestCaseID: id,
			Before:     before,
			After:      after,
		}
		switch {
		case before == after:
			result.Unchanged = append(result.Unchanged, change)
		case before == models.TestStatusPassed && after == models.TestStatusFailed:
			result.Regressions = append(result.Regressions, change)
		case before == models.TestStatusFailed && after == models.TestStatusPassed:
			result.Fixes = append(result.Fixes, change)
		default:
			// Non-binary transitions such as IGNORED->PASSED, PASSED->OBSOLETE, etc.
			result.StatusTransitions = append(result.StatusTransitions, change)
		}
	}

	for _, id := range addedIDs {
		result.Added = append(result.Added, StatusChange{
			TestCaseID: id,
			Before:     StatusAbsent,
			After:      right[id],
		})
	}

	for _, id := range removedIDs {
		result.Removed = append(result.Removed, StatusChange{
			TestCaseID: id,
			Before:     left[id],
			After:      StatusAbsent,
		})
	}

	return result
}

type reportStreamer interface {
	StreamReport(ctx context.Context, testRunID string, testSetID string, onTest func(*models.TestResult) error) (*models.TestReport, error)
}

func (d *Diff) loadReportStatuses(ctx context.Context, runID string, testSetID string) (*models.TestReport, error) {
	if sr, ok := d.reportDB.(reportStreamer); ok {
		var tests []models.TestResult
		head, err := sr.StreamReport(ctx, runID, testSetID, func(tc *models.TestResult) error {
			tests = append(tests, models.TestResult{
				TestCaseID: tc.TestCaseID,
				Status:     tc.Status,
			})
			return nil
		})
		if err != nil {
			return nil, err
		}
		if head == nil {
			head = &models.TestReport{}
		}
		head.Tests = tests
		return head, nil
	}
	return d.reportDB.GetReport(ctx, runID, testSetID)
}

// Compare computes and prints status changes, additions, and removals across
// the selected test sets (or test sets common to both runs when testSets is
// empty).
func (d *Diff) Compare(ctx context.Context, run1 string, run2 string, testSets []string) error {
	selectedTestSets, err := d.resolveTestSets(ctx, run1, run2, testSets)
	if err != nil {
		return err
	}

	aggregate := &DiffResult{
		Regressions:       make([]StatusChange, 0),
		Fixes:             make([]StatusChange, 0),
		StatusTransitions: make([]StatusChange, 0),
		Added:             make([]StatusChange, 0),
		Removed:           make([]StatusChange, 0),
		Unchanged:         make([]StatusChange, 0),
	}

	for _, testSetID := range selectedTestSets {
		report1, err := d.loadReportStatuses(ctx, run1, testSetID)
		if err != nil {
			return fmt.Errorf("%s failed to load report for run %q and test-set %q: %w", utils.Emoji, run1, testSetID, err)
		}

		report2, err := d.loadReportStatuses(ctx, run2, testSetID)
		if err != nil {
			return fmt.Errorf("%s failed to load report for run %q and test-set %q: %w", utils.Emoji, run2, testSetID, err)
		}

		diff := ComputeDiff(report1, report2)
		aggregate.Regressions = append(aggregate.Regressions, withTestSet(testSetID, diff.Regressions)...)
		aggregate.Fixes = append(aggregate.Fixes, withTestSet(testSetID, diff.Fixes)...)
		aggregate.StatusTransitions = append(aggregate.StatusTransitions, withTestSet(testSetID, diff.StatusTransitions)...)
		aggregate.Added = append(aggregate.Added, withTestSet(testSetID, diff.Added)...)
		aggregate.Removed = append(aggregate.Removed, withTestSet(testSetID, diff.Removed)...)
		aggregate.Unchanged = append(aggregate.Unchanged, withTestSet(testSetID, diff.Unchanged)...)
	}

	printDiff(run1, run2, aggregate)
	return nil
}

func (d *Diff) resolveTestSets(ctx context.Context, run1 string, run2 string, testSets []string) ([]string, error) {
	if len(testSets) > 0 {
		normalized := normalizeTestSets(testSets)
		if len(normalized) == 0 {
			return nil, fmt.Errorf("%s no valid test-sets were provided", utils.Emoji)
		}
		return normalized, nil
	}

	run1Sets, err := d.testDB.GetReportTestSets(ctx, run1)
	if err != nil {
		return nil, fmt.Errorf("%s failed to get test-sets for run %q: %w", utils.Emoji, run1, err)
	}
	run2Sets, err := d.testDB.GetReportTestSets(ctx, run2)
	if err != nil {
		return nil, fmt.Errorf("%s failed to get test-sets for run %q: %w", utils.Emoji, run2, err)
	}

	run1SetMap := make(map[string]struct{})
	for _, setID := range normalizeTestSets(run1Sets) {
		run1SetMap[setID] = struct{}{}
	}
	common := make([]string, 0)
	for _, setID := range normalizeTestSets(run2Sets) {
		if _, ok := run1SetMap[setID]; ok {
			common = append(common, setID)
		}
	}
	sort.Strings(common)
	if len(common) == 0 {
		return nil, fmt.Errorf("%s no common test-sets found between %q and %q", utils.Emoji, run1, run2)
	}
	return common, nil
}

func normalizeTestSets(testSets []string) []string {
	seen := make(map[string]struct{})
	out := make([]string, 0, len(testSets))
	for _, setID := range testSets {
		trimmed := strings.TrimSpace(setID)
		trimmed = strings.TrimSuffix(trimmed, report.ReportSuffix)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	sort.Strings(out)
	return out
}

func withTestSet(testSetID string, changes []StatusChange) []StatusChange {
	out := make([]StatusChange, len(changes))
	for i, change := range changes {
		change.TestSet = testSetID
		out[i] = change
	}
	return out
}

func printDiff(run1 string, run2 string, result *DiffResult) {
	writeDiff(os.Stdout, run1, run2, result)
}

func writeDiff(w io.Writer, run1 string, run2 string, result *DiffResult) {
	printf := func(format string, args ...any) {
		_, _ = fmt.Fprintf(w, format, args...)
	}
	println := func(args ...any) {
		_, _ = fmt.Fprintln(w, args...)
	}

	printf("Test Run Comparison: %s vs %s\n\n", run1, run2)

	println("Regressions (newly failing):")
	if len(result.Regressions) == 0 {
		println("  none")
	} else {
		for _, change := range result.Regressions {
			printf("  %s: %s -> %s\n", formatTestCaseLabel(change), change.Before, change.After)
		}
	}

	println()
	println("Fixes (newly passing):")
	if len(result.Fixes) == 0 {
		println("  none")
	} else {
		for _, change := range result.Fixes {
			printf("  %s: %s -> %s\n", formatTestCaseLabel(change), change.Before, change.After)
		}
	}

	println()
	println("Status transitions (other changes):")
	if len(result.StatusTransitions) == 0 {
		println("  none")
	} else {
		for _, change := range result.StatusTransitions {
			printf("  %s: %s -> %s\n", formatTestCaseLabel(change), change.Before, change.After)
		}
	}

	println()
	println("Added (only in the second run):")
	if len(result.Added) == 0 {
		println("  none")
	} else {
		for _, change := range result.Added {
			printf("  %s: %s\n", formatTestCaseLabel(change), change.After)
		}
	}

	println()
	println("Removed (only in the first run):")
	if len(result.Removed) == 0 {
		println("  none")
	} else {
		for _, change := range result.Removed {
			printf("  %s: was %s\n", formatTestCaseLabel(change), change.Before)
		}
	}

	printf("\nSummary: %d regressions, %d fixes, %d status transitions, %d added, %d removed, %d unchanged\n", len(result.Regressions), len(result.Fixes), len(result.StatusTransitions), len(result.Added), len(result.Removed), len(result.Unchanged))
}

func formatTestCaseLabel(change StatusChange) string {
	if change.TestSet == "" {
		return change.TestCaseID
	}
	return fmt.Sprintf("%s/%s", change.TestSet, change.TestCaseID)
}
