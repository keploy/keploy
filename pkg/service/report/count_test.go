package report

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

// countTestOutcomes is the one verdict-aware counting rule every
// machine format shares (JUnit failures/errors/skipped, the GitHub
// summary, the --json blob's filtered counters). Pin the partition,
// above all the not-judged carve-out: a row keploy could not judge
// counts in NONE of the four outcome counters, whatever status it
// carries — the persisted counters' not-judged-PASSED-in-Success
// behaviour is exactly what the recount exists to avoid.
func TestCountTestOutcomes(t *testing.T) {
	row := func(status models.TestStatus) models.TestResult {
		return models.TestResult{Status: status}
	}
	notJudgedPassed := models.TestResult{
		Status:      models.TestStatusPassed,
		FailureInfo: models.FailureInfo{StreamHeldOpen: "stream held open"},
	}
	stalledFailed := models.TestResult{
		Status:      models.TestStatusFailed,
		FailureInfo: models.FailureInfo{AnswerStalled: "answer stalled"},
	}
	// VerdictUnknown is nil on an IGNORED row by definition (skipped
	// says it has no verdict), so even a not-judged-flavoured
	// FailureInfo still counts as ignored here.
	ignoredWithInfo := models.TestResult{
		Status:      models.TestStatusIgnored,
		FailureInfo: models.FailureInfo{StreamHeldOpen: "stream held open"},
	}

	for _, tc := range []struct {
		name                              string
		tests                             []models.TestResult
		passed, failed, obsolete, ignored int
		notJudged                         int
		uncounted                         int // judged rows with an unrecognized status
	}{
		{
			name: "one of each judged outcome",
			tests: []models.TestResult{
				row(models.TestStatusPassed),
				row(models.TestStatusFailed),
				row(models.TestStatusObsolete),
				row(models.TestStatusIgnored),
			},
			passed: 1, failed: 1, obsolete: 1, ignored: 1,
		},
		{
			name:      "not-judged PASSED counts nowhere but notJudged",
			tests:     []models.TestResult{notJudgedPassed},
			notJudged: 1,
		},
		{
			name:      "stalled FAILED (nothing compared) is not-judged, not failed",
			tests:     []models.TestResult{stalledFailed},
			notJudged: 1,
		},
		{
			name:    "ignored stays ignored even with not-judged info",
			tests:   []models.TestResult{ignoredWithInfo},
			ignored: 1,
		},
		{
			name:      "empty status judged row counts nowhere",
			tests:     []models.TestResult{row("")},
			uncounted: 1,
		},
		{name: "no tests", tests: nil},
		{
			name: "mixed suite partitions every row exactly once",
			tests: []models.TestResult{
				row(models.TestStatusPassed),
				row(models.TestStatusPassed),
				notJudgedPassed,
				stalledFailed,
				row(models.TestStatusFailed),
				row(models.TestStatusObsolete),
				ignoredWithInfo,
			},
			passed: 2, failed: 1, obsolete: 1, ignored: 1, notJudged: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			passed, failed, obsolete, ignored, notJudged := countTestOutcomes(tc.tests)
			if passed != tc.passed || failed != tc.failed || obsolete != tc.obsolete ||
				ignored != tc.ignored || notJudged != tc.notJudged {
				t.Fatalf("countTestOutcomes = (passed %d, failed %d, obsolete %d, ignored %d, notJudged %d), want (%d, %d, %d, %d, %d)",
					passed, failed, obsolete, ignored, notJudged,
					tc.passed, tc.failed, tc.obsolete, tc.ignored, tc.notJudged)
			}
			if got := passed + failed + obsolete + ignored + notJudged + tc.uncounted; got != len(tc.tests) {
				t.Fatalf("counters + uncounted sum to %d, want len(tests) = %d (every judged row partitioned exactly once)", got, len(tc.tests))
			}
		})
	}
}
