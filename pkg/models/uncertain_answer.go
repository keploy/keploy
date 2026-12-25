package models

import (
	"fmt"
)

// MaxUncertainAnswersPerTest bounds the number of unique UncertainAnswerNotice
// entries stored per test result so repeated calls in a single test cannot
// grow memory or YAML/JSON report size without bound. Accurate totals remain
// tracked via TestReport.UncertainAnswerCount.
const MaxUncertainAnswersPerTest = 64

// UncertainAnswerNotice records one replay answer where Keploy served a
// recording on an unclear dynamic value or a date/clock choice rather than an
// exact match. Stored fields are always secret-redacted and length-bounded.
type UncertainAnswerNotice struct {
	TestName string `json:"test_name,omitempty" yaml:"test_name,omitempty" bson:"test_name,omitempty"`
	Protocol string `json:"protocol,omitempty" yaml:"protocol,omitempty" bson:"protocol,omitempty"`
	Kind     string `json:"kind,omitempty" yaml:"kind,omitempty" bson:"kind,omitempty"`
	MockName string `json:"mock_name,omitempty" yaml:"mock_name,omitempty" bson:"mock_name,omitempty"`
	Field    string `json:"field,omitempty" yaml:"field,omitempty" bson:"field,omitempty"`
	Recorded string `json:"recorded,omitempty" yaml:"recorded,omitempty" bson:"recorded,omitempty"`
	Live     string `json:"live,omitempty" yaml:"live,omitempty" bson:"live,omitempty"`
	Reason   string `json:"reason,omitempty" yaml:"reason,omitempty" bson:"reason,omitempty"`
}

// FormatUncertainAnswersCount formats a positive uncertain-answer count for
// console, text, and HTML summaries. Returns "" when n <= 0.
func FormatUncertainAnswersCount(n int) string {
	switch {
	case n <= 0:
		return ""
	case n == 1:
		return "1 answer wasn't certain"
	default:
		return fmt.Sprintf("%d answers weren't certain", n)
	}
}

// AppendUncertainAnswerCapped appends notice to dst if it is not already
// present and len(dst) < maxEntries. When maxEntries <= 0,
// MaxUncertainAnswersPerTest is used.
func AppendUncertainAnswerCapped(dst []UncertainAnswerNotice, notice UncertainAnswerNotice, maxEntries int) []UncertainAnswerNotice {
	if maxEntries <= 0 {
		maxEntries = MaxUncertainAnswersPerTest
	}
	for _, existing := range dst {
		if existing == notice {
			return dst
		}
	}
	if len(dst) >= maxEntries {
		return dst
	}
	return append(dst, notice)
}

// MergeUncertainAnswersCapped merges unique entries from added into dst up to
// maxEntries (defaulting to MaxUncertainAnswersPerTest when <= 0).
func MergeUncertainAnswersCapped(dst, added []UncertainAnswerNotice, maxEntries int) []UncertainAnswerNotice {
	if len(added) == 0 {
		return dst
	}
	if maxEntries <= 0 {
		maxEntries = MaxUncertainAnswersPerTest
	}
	out := dst
	for _, n := range added {
		out = AppendUncertainAnswerCapped(out, n, maxEntries)
	}
	return out
}

// TestUncertainAnswerCount returns the effective uncertain-answer count for a
// single TestResult, honoring UncertainAnswerCount when events exceeded the
// per-test UncertainAnswers slice cap.
func TestUncertainAnswerCount(tr *TestResult) int {
	if tr == nil {
		return 0
	}
	if tr.UncertainAnswerCount > len(tr.UncertainAnswers) {
		return tr.UncertainAnswerCount
	}
	return len(tr.UncertainAnswers)
}

// ReportUncertainAnswerCount returns the effective total uncertain-answer
// count for rep, honoring rep.UncertainAnswerCount when it tracks capped
// overflows beyond the per-test slices and falling back to summing per-test
// entries when UncertainAnswerCount was left unset.
func ReportUncertainAnswerCount(rep *TestReport) int {
	if rep == nil {
		return 0
	}
	sumTests := 0
	for i := range rep.Tests {
		sumTests += TestUncertainAnswerCount(&rep.Tests[i])
	}
	if rep.UncertainAnswerCount > sumTests {
		return rep.UncertainAnswerCount
	}
	return sumTests
}
