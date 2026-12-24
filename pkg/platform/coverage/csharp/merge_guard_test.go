package csharp

import (
	"context"
	"os"
	"strings"
	"testing"

	"go.uber.org/zap"
)

// These two tests pin the refusal path that runs BEFORE any
// dotnet-coverage exec: with no per-testset .cobertura files under
// target/, merging must fail with the named error — and
// MergeAndGenerateDotnetReport must stop there instead of going on
// to generate a report (whose first act is creating
// target/site/keployE2E). They need no dotnet toolchain, so they
// run everywhere; the exec paths themselves stay untested here
// because they shell out to a real dotnet-coverage binary.
func TestMergeCoverageFilesRefusesWhenNoCoberturaFiles(t *testing.T) {
	t.Chdir(t.TempDir())

	err := MergeCoverageFiles(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no coverage files found") {
		t.Fatalf("MergeCoverageFiles() error = %v, want %q", err, "no coverage files found")
	}
}

func TestMergeAndGenerateDotnetReportStopsAtMergeFailure(t *testing.T) {
	t.Chdir(t.TempDir())

	err := MergeAndGenerateDotnetReport(context.Background(), zap.NewNop())
	if err == nil || !strings.Contains(err.Error(), "no coverage files found") {
		t.Fatalf("MergeAndGenerateDotnetReport() error = %v, want the merge refusal", err)
	}
	if _, statErr := os.Stat("target/site/keployE2E"); !os.IsNotExist(statErr) {
		t.Fatalf("report generation ran after a failed merge (stat err = %v)", statErr)
	}
}
