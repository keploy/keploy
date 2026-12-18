package report

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// maxGitHubAnnotations caps emitted workflow-command annotations: the
// runner drops annotations past its per-step limit, so emit the first
// few in deterministic order; the job summary always carries the
// complete failed list.
const maxGitHubAnnotations = 10

// maxGitHubReasonChars bounds one annotation/summary reason.
const maxGitHubReasonChars = 200

var (
	gitHubDataEscaper      = strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")
	gitHubPropertyEscaper  = strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A", ":", "%3A", ",", "%2C")
	githubMarkdownEscaper  = strings.NewReplacer("|", "\\|", "\r", " ", "\n", " ")
)

// generateGitHub renders the --format github projection of a whole run:
// workflow-command annotations through r.out (the runner log) and the
// Markdown summary appended to $GITHUB_STEP_SUMMARY when the CLI layer
// threaded one through config, else to r.out as well. It never changes
// the report command's exit status: `keploy test` owns the failing exit.
func (r *Report) generateGitHub(runID string, reports map[string]*models.TestReport) error {
	for _, line := range buildGitHubAnnotations(reports) {
		if _, err := r.out.WriteString(line + "\n"); err != nil {
			return err
		}
	}
	summary := buildGitHubSummary(runID, reports)
	if path := r.config.Report.GitHubSummaryPath; path != "" {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return fmt.Errorf("open GitHub step summary file %q: %w", path, err)
		}
		if _, err := f.WriteString(summary); err != nil {
			_ = f.Close()
			return fmt.Errorf("write GitHub step summary file %q: %w", path, err)
		}
		if err := f.Close(); err != nil {
			return fmt.Errorf("close GitHub step summary file %q: %w", path, err)
		}
	} else if _, err := r.out.WriteString(summary); err != nil {
		return err
	}
	return r.out.Flush()
}

func gitHubSuiteNames(reports map[string]*models.TestReport) []string {
	names := make([]string, 0, len(reports))
	for name := range reports {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func gitHubTestID(t models.TestResult) string {
	if t.TestCaseID != "" {
		return t.TestCaseID
	}
	return t.Name
}

// gitHubFailureReason is the one-line reason a FAILED case carries into
// the summary and its annotation: the JUnit failure message buildFailure
// already composes, cut to one bounded line.
func gitHubFailureReason(t models.TestResult) string {
	if f := buildFailure(t); f != nil {
		// Text's first line is the specific part (e.g. "body mismatch
		// (JSON)"); Message is the generic junit headline.
		if line, _, _ := strings.Cut(f.Text, "\n"); line != "" {
			return capBytes(line, maxGitHubReasonChars)
		}
		if f.Message != "" {
			return capBytes(f.Message, maxGitHubReasonChars)
		}
	}
	return "test failed"
}

// buildGitHubSummary renders the Markdown job summary: one row per suite,
// a totals line with the success rate, and every red case by name.
func buildGitHubSummary(runID string, reports map[string]*models.TestReport) string {
	var b strings.Builder
	total, passed, failed, obsolete, ignored := 0, 0, 0, 0, 0
	var totalDur time.Duration
	anyFailed := false
	var failedLines []string

	for _, name := range gitHubSuiteNames(reports) {
		rep := reports[name]
		total += rep.Total
		passed += rep.Success
		failed += rep.Failure
		obsolete += rep.Obsolete
		ignored += rep.Ignored
		if dur, err := parseTimeString(rep.TimeTaken); err == nil {
			totalDur += dur
		}
		for _, t := range rep.Tests {
			if len(t.VerdictUnknown()) > 0 {
				anyFailed = true
				failedLines = append(failedLines, fmt.Sprintf("- %s/%s — NOT JUDGED: %s",
					name, gitHubTestID(t), capBytes(strings.Join(t.VerdictUnknown(), "; "), maxGitHubReasonChars)))
			} else if t.Status == models.TestStatusFailed {
				anyFailed = true
				failedLines = append(failedLines, fmt.Sprintf("- %s/%s — FAILED: %s",
					name, gitHubTestID(t), gitHubFailureReason(t)))
			}
		}
		if rep.Failure > 0 {
			anyFailed = true
		}
	}

	verdict := "PASSED"
	if anyFailed {
		verdict = "FAILED"
	}
	fmt.Fprintf(&b, "## Keploy test report — %s (%s)\n\n", runID, verdict)
	if total == 0 {
		b.WriteString("_No test results in this run._\n")
		return b.String()
	}

	b.WriteString("| Test suite | Total | Passed | Failed | Obsolete | Ignored | Time |\n")
	b.WriteString("|---|---|---|---|---|---|---|\n")
	for _, name := range gitHubSuiteNames(reports) {
		rep := reports[name]
		fmt.Fprintf(&b, "| %s | %d | %d | %d | %d | %d | %s |\n",
			githubMarkdownEscaper.Replace(name), rep.Total, rep.Success, rep.Failure,
			rep.Obsolete, rep.Ignored, rep.TimeTaken)
	}

	successPct := 0.0
	if total > 0 {
		successPct = 100 * float64(passed) / float64(total)
	}
	fmt.Fprintf(&b, "\n**Total:** %d tests · %d passed (%.1f%%) · %d failed · %d obsolete · %d ignored",
		total, passed, successPct, failed, obsolete, ignored)
	if totalDur > 0 {
		fmt.Fprintf(&b, " · took %s", totalDur.Round(time.Millisecond))
	}
	b.WriteString("\n")

	if len(failedLines) > 0 {
		b.WriteString("\n### Failed tests\n\n")
		for _, line := range failedLines {
			b.WriteString(line + "\n")
		}
	}
	return b.String()
}

// buildGitHubAnnotations renders the capped ::error/::warning lines in
// deterministic (suite, then test) order: FAILED and not-judged cases
// are errors (the JUnit mapping in junit.go), OBSOLETE cases warnings.
func buildGitHubAnnotations(reports map[string]*models.TestReport) []string {
	var lines []string
	for _, name := range gitHubSuiteNames(reports) {
		for _, t := range reports[name].Tests {
			var level, label, reason string
			switch {
			case len(t.VerdictUnknown()) > 0:
				level, label = "error", "NOT JUDGED"
				reason = capBytes(strings.Join(t.VerdictUnknown(), "; "), maxGitHubReasonChars)
			case t.Status == models.TestStatusFailed:
				level, label = "error", "FAILED"
				reason = gitHubFailureReason(t)
			case t.Status == models.TestStatusObsolete:
				level, label = "warning", "OBSOLETE"
				reason = obsoleteSkipMessage
			default:
				continue
			}
			if len(lines) >= maxGitHubAnnotations {
				return lines
			}
			id := gitHubTestID(t)
			title := fmt.Sprintf("%s/%s %s", name, id, label)
			var props []string
			if t.TestCasePath != "" {
				file := filepath.ToSlash(filepath.Join(t.TestCasePath, "tests", id+".yaml"))
				props = append(props, "file="+gitHubPropertyEscaper.Replace(file))
			}
			props = append(props, "title="+gitHubPropertyEscaper.Replace(title))
			lines = append(lines, "::"+level+" "+strings.Join(props, ",")+"::"+gitHubDataEscaper.Replace(reason))
		}
	}
	return lines
}
