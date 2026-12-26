package models

import (
	"fmt"
	"strings"
)

// MaxUncertainAnswersPerTest bounds the number of grouped UncertainAnswerNotice
// entries stored per test result so repeated calls in a single test cannot
// grow memory or YAML/JSON report size without bound. Accurate totals remain
// tracked via TestResult.UncertainAnswerCount and TestReport.UncertainAnswerCount.
const MaxUncertainAnswersPerTest = 64

// UncertainAnswerNotice records one grouped replay notice (per test, protocol,
// kind, and field) where Keploy served a fitting recording on a changed or
// uncompared request field rather than an exact match.
//
// Recorded and Live are populated ONLY for verified pure calendar dates or
// timestamps on non-birth-date fields; all other values are omitted so emails,
// phone numbers, OTPs, PINs, names, and secrets never appear in any output.
type UncertainAnswerNotice struct {
	TestName string `json:"test_name,omitempty" yaml:"test_name,omitempty" bson:"test_name,omitempty"`
	Protocol string `json:"protocol,omitempty" yaml:"protocol,omitempty" bson:"protocol,omitempty"`
	Kind     string `json:"kind,omitempty" yaml:"kind,omitempty" bson:"kind,omitempty"`
	MockName string `json:"mock_name,omitempty" yaml:"mock_name,omitempty" bson:"mock_name,omitempty"`
	Field    string `json:"field,omitempty" yaml:"field,omitempty" bson:"field,omitempty"`
	Recorded string `json:"recorded,omitempty" yaml:"recorded,omitempty" bson:"recorded,omitempty"`
	Live     string `json:"live,omitempty" yaml:"live,omitempty" bson:"live,omitempty"`
	Reason   string `json:"reason,omitempty" yaml:"reason,omitempty" bson:"reason,omitempty"`
	Count    int    `json:"count,omitempty" yaml:"count,omitempty" bson:"count,omitempty"`
}

// UncertainNoticeCount returns the effective call count represented by n
// (defaulting to 1 when Count is unset).
func UncertainNoticeCount(n UncertainAnswerNotice) int {
	if n.Count > 0 {
		return n.Count
	}
	return 1
}

// SumUncertainNoticeCounts returns the total call count represented by notices.
func SumUncertainNoticeCounts(notices []UncertainAnswerNotice) int {
	total := 0
	for i := range notices {
		total += UncertainNoticeCount(notices[i])
	}
	return total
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

// FormatUncertainNoticeSummary formats one grouped notice as a concise plain
// line (e.g. "body.ref differed in 50 calls"), including Recorded/Live ONLY
// when safe non-birth date values are present.
func FormatUncertainNoticeSummary(u UncertainAnswerNotice) string {
	label := strings.TrimSpace(u.Field)
	if label == "" {
		label = "request"
	}
	c := UncertainNoticeCount(u)
	var base string
	if c == 1 {
		base = fmt.Sprintf("%s differed in 1 call", label)
	} else {
		base = fmt.Sprintf("%s differed in %d calls", label, c)
	}
	if u.Recorded != "" && u.Live != "" {
		return fmt.Sprintf("%s (recorded %s, live %s)", base, u.Recorded, u.Live)
	}
	if u.Recorded != "" {
		return fmt.Sprintf("%s (recorded %s)", base, u.Recorded)
	}
	if u.Live != "" {
		return fmt.Sprintf("%s (live %s)", base, u.Live)
	}
	return base
}

func sameUncertainNoticeGroup(a, b UncertainAnswerNotice) bool {
	return a.TestName == b.TestName &&
		a.Protocol == b.Protocol &&
		a.Kind == b.Kind &&
		a.Field == b.Field
}

// AppendUncertainAnswerCapped groups notice into dst by (TestName, Protocol,
// Kind, Field), summing Count onto the existing entry instead of emitting one
// line per call, and caps distinct groups at maxEntries (defaulting to
// MaxUncertainAnswersPerTest when <= 0).
func AppendUncertainAnswerCapped(dst []UncertainAnswerNotice, notice UncertainAnswerNotice, maxEntries int) []UncertainAnswerNotice {
	if maxEntries <= 0 {
		maxEntries = MaxUncertainAnswersPerTest
	}
	addCnt := UncertainNoticeCount(notice)
	notice.Count = addCnt
	for i := range dst {
		if sameUncertainNoticeGroup(dst[i], notice) {
			dst[i].Count = UncertainNoticeCount(dst[i]) + addCnt
			if dst[i].Recorded == "" && notice.Recorded != "" {
				dst[i].Recorded = notice.Recorded
			}
			if dst[i].Live == "" && notice.Live != "" {
				dst[i].Live = notice.Live
			}
			if dst[i].Reason == "" && notice.Reason != "" {
				dst[i].Reason = notice.Reason
			}
			return dst
		}
	}
	if len(dst) >= maxEntries {
		return dst
	}
	return append(dst, notice)
}

// MergeUncertainAnswersCapped merges grouped entries from added into dst up to
// maxEntries distinct groups (defaulting to MaxUncertainAnswersPerTest when <= 0).
func MergeUncertainAnswersCapped(dst, added []UncertainAnswerNotice, maxEntries int) []UncertainAnswerNotice {
	if len(added) == 0 {
		return dst
	}
	if maxEntries <= 0 {
		maxEntries = MaxUncertainAnswersPerTest
	}
	// Copy dst so updating grouped Count values (including when dst and added
	// alias) never mutates the caller's existing slice elements.
	out := make([]UncertainAnswerNotice, len(dst))
	copy(out, dst)
	for _, n := range added {
		out = AppendUncertainAnswerCapped(out, n, maxEntries)
	}
	return out
}

// TestUncertainAnswerCount returns the effective uncertain-answer count for a
// single TestResult, honoring UncertainAnswerCount when events exceeded the
// per-test grouped notice cap.
func TestUncertainAnswerCount(tr *TestResult) int {
	if tr == nil {
		return 0
	}
	sum := SumUncertainNoticeCounts(tr.UncertainAnswers)
	if tr.UncertainAnswerCount > sum {
		return tr.UncertainAnswerCount
	}
	return sum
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
