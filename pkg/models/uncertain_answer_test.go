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

	// Grouping: 50 calls on the same (TestName, Protocol, Kind, Field) collapse
	// into ONE grouped entry with Count=50 and render "body.ref differed in 50 calls".
	var grouped []UncertainAnswerNotice
	for i := 0; i < 50; i++ {
		grouped = AppendUncertainAnswerCapped(grouped, UncertainAnswerNotice{
			TestName: "test-1",
			Protocol: "http",
			Kind:     "changed_value",
			MockName: fmt.Sprintf("mock-%d", i),
			Field:    "body.ref",
			Reason:   "Request value changed from the recording and matched a fitting recording. Check this field; mark it as noise if it may differ, or record again.",
		}, 0)
	}
	if len(grouped) != 1 {
		t.Fatalf("50 calls on body.ref must collapse into 1 grouped entry, got %d", len(grouped))
	}
	if grouped[0].Count != 50 {
		t.Fatalf("grouped[0].Count = %d, want 50", grouped[0].Count)
	}
	if got := FormatUncertainNoticeSummary(grouped[0]); got != "body.ref differed in 50 calls" {
		t.Fatalf("FormatUncertainNoticeSummary = %q, want %q", got, "body.ref differed in 50 calls")
	}

	// Pure date values appear when present; non-date values are never set.
	dateNotice := UncertainAnswerNotice{
		Field:    "query.date",
		Recorded: "2026-12-24",
		Live:     "2026-12-25",
		Count:    2,
	}
	if got := FormatUncertainNoticeSummary(dateNotice); got != "query.date differed in 2 calls (recorded 2026-12-24, live 2026-12-25)" {
		t.Fatalf("date summary = %q", got)
	}

	// Distinct groups are capped at MaxUncertainAnswersPerTest.
	var dst []UncertainAnswerNotice
	for i := 0; i < MaxUncertainAnswersPerTest+20; i++ {
		dst = AppendUncertainAnswerCapped(dst, UncertainAnswerNotice{
			Protocol: "http",
			Kind:     "changed_value",
			MockName: "mock-1",
			Field:    fmt.Sprintf("body.f_%d", i),
			Reason:   "plain reason",
		}, 0)
	}
	if len(dst) != MaxUncertainAnswersPerTest {
		t.Fatalf("capped len = %d, want %d", len(dst), MaxUncertainAnswersPerTest)
	}

	merged := MergeUncertainAnswersCapped(grouped, grouped, 0)
	if len(merged) != 1 || merged[0].Count != 100 {
		t.Fatalf("MergeUncertainAnswersCapped = %+v, want 1 entry with Count=100", merged)
	}

	tr := &TestResult{
		UncertainAnswers:     grouped,
		UncertainAnswerCount: 120,
	}
	if got := TestUncertainAnswerCount(tr); got != 120 {
		t.Fatalf("TestUncertainAnswerCount = %d, want 120", got)
	}
	trGroupedOnly := &TestResult{UncertainAnswers: grouped}
	if got := TestUncertainAnswerCount(trGroupedOnly); got != 50 {
		t.Fatalf("TestUncertainAnswerCount(grouped) = %d, want 50", got)
	}
	rep := &TestReport{
		Tests: []TestResult{
			*tr,
			*trGroupedOnly,
		},
	}
	if got := ReportUncertainAnswerCount(rep); got != 170 {
		t.Fatalf("ReportUncertainAnswerCount = %d, want 170", got)
	}
	rep.UncertainAnswerCount = 200
	if got := ReportUncertainAnswerCount(rep); got != 200 {
		t.Fatalf("ReportUncertainAnswerCount capped = %d, want 200", got)
	}
}
