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
	gitHubDataEscaper     = strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")
	gitHubPropertyEscaper = strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A", ":", "%3A", ",", "%2C")
	githubMarkdownEscaper = strings.NewReplacer("|", "\\|", "\r", " ", "\n", " ")
)

// generateGitHub renders the --format github projection of a whole run:
// workflow-command annotations through r.out (the runner log) and the
// Markdown summary appended to $GITHUB_STEP_SUMMARY when the CLI layer
// threaded one through config, else to r.out as well. It never changes
// the report command's exit status: `keploy test` owns the failing exit.
func (r *Report) generateGitHub(runID string, reports map[string]*models.TestReport) error {
	for _, line := range buildGitHubAnnotations(reports, r.resolveTestCaseFile) {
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

// resolveTestCaseFile returns the test case's on-disk path the way
// testdb discovery finds it: .yaml or .json (mixed directories are
// supported), preferring the configured storage format when both
// exist. It falls back to the .yaml spelling when neither exists on
// disk (a report for a recording that has since moved), so the
// annotation still names the conventional location.
func (r *Report) resolveTestCaseFile(t models.TestResult) string {
	if t.TestCasePath == "" {
		return ""
	}
	id := gitHubTestID(t)
	exts := []string{".yaml", ".json"}
	if r.config != nil && r.config.StorageFormat == "json" {
		exts = []string{".json", ".yaml"}
	}
	for _, ext := range exts {
		p := filepath.Join(t.TestCasePath, "tests", id+ext)
		if _, err := os.Stat(p); err == nil {
			return filepath.ToSlash(p)
		}
	}
	return filepath.ToSlash(filepath.Join(t.TestCasePath, "tests", id+".yaml"))
}

// gitHubSuiteCounts recounts a suite verdict-aware from its tests
// when they are present: a not-judged row (VerdictUnknown) counts in
// NONE of passed/failed/obsolete/ignored, however its status reads —
// the persisted counters include a not-judged PASSED row in Success,
// which would report a success rate the run never earned. Suites
// without inline tests keep their persisted counters.
func gitHubSuiteCounts(rep *models.TestReport) (passed, failed, obsolete, ignored, notJudged int) {
	if len(rep.Tests) == 0 {
		return rep.Success, rep.Failure, rep.Obsolete, rep.Ignored, 0
	}
	for _, t := range rep.Tests {
		if len(t.VerdictUnknown()) > 0 {
			notJudged++
			continue
		}
		switch t.Status {
		case models.TestStatusPassed:
			passed++
		case models.TestStatusFailed:
			failed++
		case models.TestStatusObsolete:
			obsolete++
		case models.TestStatusIgnored:
			ignored++
		}
	}
	return passed, failed, obsolete, ignored, notJudged
}

func gitHubFirstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(line)
}

// gitHubSuiteFailure is one suite-level failure JUnit would carry as
// a case of its own (buildJUnitSuite): capture loss, an unread
// provenance verdict, an unreached mock.real destination, unclaimed
// calls, or a set status that fails the run with no failed case to
// explain it. Label is FAILED or NOT JUDGED, as JUnit types them.
type gitHubSuiteFailure struct {
	label  string
	reason string
}

func gitHubSuiteFailures(rep *models.TestReport) []gitHubSuiteFailure {
	var out []gitHubSuiteFailure
	if cv := rep.CaptureVerification; cv != nil && cv.Status == models.CaptureIncompleteStatus {
		out = append(out, gitHubSuiteFailure{"FAILED",
			capBytes("capture incomplete: "+gitHubFirstLine(cv.Reason), maxGitHubReasonChars)})
	}
	if rep.Proven && rep.Status == string(models.TestSetStatusInternalErr) {
		reason := notJudgedSetMessage
		if line := gitHubFirstLine(rep.FailureReason); line != "" {
			reason += ": " + line
		}
		out = append(out, gitHubSuiteFailure{"NOT JUDGED", capBytes(reason, maxGitHubReasonChars)})
	}
	if rep.RealFailure != "" {
		out = append(out, gitHubSuiteFailure{"FAILED",
			capBytes("mock.real destination not reached: "+gitHubFirstLine(rep.RealFailure), maxGitHubReasonChars)})
	}
	calls, held := splitHeld(rep.UnclaimedCalls)
	if len(calls) > 0 {
		message := "a call after the last test got no recorded answer"
		for _, c := range calls {
			if c.BeforeSet {
				message = "a call outside every test got no recorded answer"
				break
			}
		}
		out = append(out, gitHubSuiteFailure{"FAILED",
			capBytes(fmt.Sprintf("%s (%d call(s))", message, len(calls)), maxGitHubReasonChars)})
	}
	if len(held) > 0 {
		out = append(out, gitHubSuiteFailure{"FAILED",
			capBytes(fmt.Sprintf("a call held for a later test's recording got no recorded answer by the set's end (%d call(s))", len(held)), maxGitHubReasonChars)})
	}
	if len(out) == 0 && setFailsRun(rep.Status) {
		explained := false
		for _, t := range rep.Tests {
			if redCase(t) {
				explained = true
				break
			}
		}
		if !explained {
			reason := notPassedSetMessage(rep.Status)
			if line := gitHubFirstLine(rep.FailureReason); line != "" {
				reason += ": " + line
			}
			out = append(out, gitHubSuiteFailure{"FAILED", capBytes(reason, maxGitHubReasonChars)})
		}
	}
	return out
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
	total, passed, failed, obsolete, ignored, notJudged := 0, 0, 0, 0, 0, 0
	var totalDur time.Duration
	anyFailed := false
	var failedLines []string

	for _, name := range gitHubSuiteNames(reports) {
		rep := reports[name]
		total += rep.Total
		p, f, o, i, nj := gitHubSuiteCounts(rep)
		passed += p
		failed += f
		obsolete += o
		ignored += i
		notJudged += nj
		if dur, err := parseTimeString(rep.TimeTaken); err == nil {
			totalDur += dur
		}
		for _, sf := range gitHubSuiteFailures(rep) {
			anyFailed = true
			failedLines = append(failedLines, fmt.Sprintf("- %s — %s: %s", name, sf.label, sf.reason))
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
		p, f, o, i, _ := gitHubSuiteCounts(rep)
		fmt.Fprintf(&b, "| %s | %d | %d | %d | %d | %d | %s |\n",
			githubMarkdownEscaper.Replace(name), rep.Total, p, f, o, i, rep.TimeTaken)
	}

	// The success rate is over judged tests only: a not-judged row is
	// neither a pass nor a failure, and counting it in the denominator
	// (or numerator, via the persisted Success counter) misstates both.
	successPct := 0.0
	if judged := total - notJudged; judged > 0 {
		successPct = 100 * float64(passed) / float64(judged)
	}
	fmt.Fprintf(&b, "\n**Total:** %d tests · %d passed (%.1f%%) · %d failed · %d obsolete · %d ignored",
		total, passed, successPct, failed, obsolete, ignored)
	if notJudged > 0 {
		fmt.Fprintf(&b, " · %d not judged", notJudged)
	}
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
// deterministic (suite, then test) order: suite-level failures first
// (the JUnit suite cases), then FAILED and not-judged cases as errors
// (the JUnit mapping in junit.go), OBSOLETE cases as warnings.
// resolveFile maps a test result to its on-disk testcase path (empty
// omits the file property).
func buildGitHubAnnotations(reports map[string]*models.TestReport, resolveFile func(models.TestResult) string) []string {
	var lines []string
	for _, name := range gitHubSuiteNames(reports) {
		for _, sf := range gitHubSuiteFailures(reports[name]) {
			if len(lines) >= maxGitHubAnnotations {
				return lines
			}
			title := fmt.Sprintf("%s %s", name, sf.label)
			lines = append(lines, "::error title="+gitHubPropertyEscaper.Replace(title)+"::"+gitHubDataEscaper.Replace(sf.reason))
		}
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
			if file := resolveFile(t); file != "" {
				props = append(props, "file="+gitHubPropertyEscaper.Replace(file))
			}
			props = append(props, "title="+gitHubPropertyEscaper.Replace(title))
			lines = append(lines, "::"+level+" "+strings.Join(props, ",")+"::"+gitHubDataEscaper.Replace(reason))
		}
	}
	return lines
}
