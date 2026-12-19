package javascript

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/zap"
)

func TestGetCoverage_MissingProcessInfoDirectory(t *testing.T) {
	t.Chdir(t.TempDir())

	j := New(t.Context(), zap.NewNop(), nil, "node index.js")
	if _, err := j.GetCoverage(); err == nil {
		t.Fatal("GetCoverage() = nil error, want an error when .nyc_output/processinfo is missing")
	}
}

func TestGetCoverage_ReadsProcessInfoCoverage(t *testing.T) {
	dir := t.TempDir()

	coveragePath := filepath.Join(dir, "coverage.json")
	coverage := `{
		"/app/index.js": {
			"path": "/app/index.js",
			"statementMap": {
				"0": {"start": {"line": 1, "column": 0}, "end": {"line": 1, "column": 10}}
			},
			"s": {"0": 1},
			"fnMap": {
				"0": {"name": "add", "decl": {"start": {"line": 1, "column": 0}, "end": {"line": 1, "column": 10}}, "loc": {"start": {"line": 1, "column": 0}, "end": {"line": 1, "column": 10}}, "line": 1},
				"1": {"name": "unused", "decl": {"start": {"line": 2, "column": 0}, "end": {"line": 2, "column": 10}}, "loc": {"start": {"line": 2, "column": 0}, "end": {"line": 2, "column": 10}}, "line": 2}
			},
			"f": {"0": 1, "1": 0},
			"branchMap": {
				"0": {"loc": {"start": {"line": 1, "column": 0}, "end": {"line": 1, "column": 10}}, "type": "if", "locations": [{"start": {"line": 1, "column": 0}, "end": {"line": 1, "column": 10}}, {"start": {"line": 1, "column": 10}, "end": {"line": 1, "column": 20}}], "line": 1}
			},
			"b": {"0": [1, 0]}
		}
	}`
	if err := os.WriteFile(coveragePath, []byte(coverage), 0o644); err != nil {
		t.Fatalf("write coverage: %v", err)
	}

	processInfoDir := filepath.Join(dir, ".nyc_output", "processinfo")
	if err := os.MkdirAll(processInfoDir, 0o755); err != nil {
		t.Fatalf("mkdir processinfo: %v", err)
	}
	processInfo := fmt.Sprintf(`{"coverageFilename":%q,"files":["/app/index.js"]}`, coveragePath)
	if err := os.WriteFile(filepath.Join(processInfoDir, "1.json"), []byte(processInfo), 0o644); err != nil {
		t.Fatalf("write processinfo: %v", err)
	}

	t.Chdir(dir)

	j := New(t.Context(), zap.NewNop(), nil, "node index.js")
	got, err := j.GetCoverage()
	if err != nil {
		t.Fatalf("GetCoverage(): %v", err)
	}
	if got.Loc.Total != 1 || got.Loc.Covered != 1 {
		t.Fatalf("Loc = %+v, want {Total:1 Covered:1}", got.Loc)
	}
	if got.TotalCov != "100.00%" {
		t.Fatalf("TotalCov = %q, want %q", got.TotalCov, "100.00%")
	}
	if got.FileCov["/app/index.js"] != "100.00%" {
		t.Fatalf("FileCov[/app/index.js] = %q, want %q", got.FileCov["/app/index.js"], "100.00%")
	}
	if got.TotalFunctionCov != "50.00%" {
		t.Fatalf("TotalFunctionCov = %q, want %q", got.TotalFunctionCov, "50.00%")
	}
	if got.FileFunctionCov["/app/index.js"] != "50.00%" {
		t.Fatalf("FileFunctionCov[/app/index.js] = %q, want %q", got.FileFunctionCov["/app/index.js"], "50.00%")
	}
	if got.TotalBranchCov != "50.00%" {
		t.Fatalf("TotalBranchCov = %q, want %q", got.TotalBranchCov, "50.00%")
	}
	if got.FileBranchCov["/app/index.js"] != "50.00%" {
		t.Fatalf("FileBranchCov[/app/index.js] = %q, want %q", got.FileBranchCov["/app/index.js"], "50.00%")
	}
}

func TestGetCoverage_MergesFunctionAndBranchHitsAcrossFiles(t *testing.T) {
	dir := t.TempDir()

	coverageA := `{
		"/app/index.js": {
			"statementMap": {"0": {"start": {"line": 1, "column": 0}, "end": {"line": 1, "column": 10}}},
			"s": {"0": 0},
			"f": {"0": 0, "1": 1},
			"b": {"0": [0, 1]}
		}
	}`
	coverageB := `{
		"/app/index.js": {
			"statementMap": {"0": {"start": {"line": 1, "column": 0}, "end": {"line": 1, "column": 10}}},
			"s": {"0": 1},
			"f": {"0": 2, "1": 0},
			"b": {"0": [1, 0]}
		}
	}`
	coveragePathA := filepath.Join(dir, "coverage-a.json")
	coveragePathB := filepath.Join(dir, "coverage-b.json")
	if err := os.WriteFile(coveragePathA, []byte(coverageA), 0o644); err != nil {
		t.Fatalf("write coverage a: %v", err)
	}
	if err := os.WriteFile(coveragePathB, []byte(coverageB), 0o644); err != nil {
		t.Fatalf("write coverage b: %v", err)
	}

	processInfoDir := filepath.Join(dir, ".nyc_output", "processinfo")
	if err := os.MkdirAll(processInfoDir, 0o755); err != nil {
		t.Fatalf("mkdir processinfo: %v", err)
	}
	for i, coveragePath := range []string{coveragePathA, coveragePathB} {
		processInfo := fmt.Sprintf(`{"coverageFilename":%q,"files":["/app/index.js"]}`, coveragePath)
		if err := os.WriteFile(filepath.Join(processInfoDir, fmt.Sprintf("%d.json", i+1)), []byte(processInfo), 0o644); err != nil {
			t.Fatalf("write processinfo: %v", err)
		}
	}

	t.Chdir(dir)

	j := New(t.Context(), zap.NewNop(), nil, "node index.js")
	got, err := j.GetCoverage()
	if err != nil {
		t.Fatalf("GetCoverage(): %v", err)
	}
	if got.TotalCov != "100.00%" {
		t.Fatalf("TotalCov = %q, want %q", got.TotalCov, "100.00%")
	}
	if got.TotalFunctionCov != "100.00%" {
		t.Fatalf("TotalFunctionCov = %q, want %q: a function hit by either coverage file is covered", got.TotalFunctionCov, "100.00%")
	}
	if got.TotalBranchCov != "100.00%" {
		t.Fatalf("TotalBranchCov = %q, want %q: a branch path hit by either coverage file is covered", got.TotalBranchCov, "100.00%")
	}
}
