package models

import (
	"fmt"
	"testing"
)

func TestUncertainAnswerModelHelpers(t *testing.T) {
	if got := FormatUncertainAnswersCount(0); got != "" {
		t.Fatalf("FormatUncertainAnswersCount(0) = %q, want empty", got)
	}
	if got := FormatUncertainAnswersCount(1); got != "1 answer wasn't certain" {
		t.Fatalf("FormatUncertainAnswersCount(1) = %q", got)
	}
	if got := FormatUncertainAnswersCount(7); got != "7 answers weren't certain" {
		t.Fatalf("FormatUncertainAnswersCount(7) = %q", got)
	}

	var dst []UncertainAnswerNotice
	for i := 0; i < MaxUncertainAnswersPerTest+20; i++ {
		dst = AppendUncertainAnswerCapped(dst, UncertainAnswerNotice{
			Protocol: "http",
			Kind:     "unclear_value",
			MockName: "mock-1",
			Field:    fmt.Sprintf("body.f_%d", i),
			Reason:   "unclear changing request value",
		}, 0)
	}
	if len(dst) != MaxUncertainAnswersPerTest {
		t.Fatalf("capped len = %d, want %d", len(dst), MaxUncertainAnswersPerTest)
	}
	// Duplicate entry must not be appended.
	dedup := AppendUncertainAnswerCapped(dst[:1], dst[0], 0)
	if len(dedup) != 1 {
		t.Fatalf("duplicate notice inflated slice to %d", len(dedup))
	}

	merged := MergeUncertainAnswersCapped(dst[:2], dst[:4], 3)
	if len(merged) != 3 {
		t.Fatalf("MergeUncertainAnswersCapped len = %d, want 3", len(merged))
	}

	tr := &TestResult{
		UncertainAnswers:     dst[:2],
		UncertainAnswerCount: 120,
	}
	if got := TestUncertainAnswerCount(tr); got != 120 {
		t.Fatalf("TestUncertainAnswerCount = %d, want 120", got)
	}
	rep := &TestReport{
		Tests: []TestResult{
			*tr,
			{UncertainAnswers: dst[:3]},
		},
	}
	if got := ReportUncertainAnswerCount(rep); got != 123 {
		t.Fatalf("ReportUncertainAnswerCount = %d, want 123", got)
	}
	rep.UncertainAnswerCount = 200
	if got := ReportUncertainAnswerCount(rep); got != 200 {
		t.Fatalf("ReportUncertainAnswerCount capped = %d, want 200", got)
	}
}
