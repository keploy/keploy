package python

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"go.uber.org/zap"
)

func TestGetCoverage_ReadsBranchCoverage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}

	dir := t.TempDir()
	coverageJSON := `{
		"meta": {"version": "7.16.1", "branch_coverage": true},
		"files": {
			"calc.py": {
				"summary": {
					"covered_lines": 2, "num_statements": 4, "percent_covered": 50.0,
					"percent_covered_display": "50", "num_branches": 4, "covered_branches": 3,
					"num_partial_branches": 1
				}
			},
			"unused.py": {
				"summary": {
					"covered_lines": 0, "num_statements": 2, "percent_covered": 0,
					"percent_covered_display": "0", "num_branches": 2, "covered_branches": 0
				}
			}
		},
		"totals": {
			"covered_lines": 2, "num_statements": 6, "percent_covered": 33.33,
			"percent_covered_display": "33", "num_branches": 6, "covered_branches": 3,
			"num_partial_branches": 1
		}
	}`
	script := fmt.Sprintf(`#!/bin/sh
if [ "$3" = "json" ]; then
cat > coverage.json <<'EOF'
%s
EOF
fi
exit 0
`, coverageJSON)

	fakeCoverage := filepath.Join(dir, "fake-coverage")
	if err := os.WriteFile(fakeCoverage, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".coverage.keploy.123"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COVERAGE_FILE", "")
	t.Chdir(dir)

	p := New(t.Context(), zap.NewNop(), nil, "python app.py", fakeCoverage)
	got, err := p.GetCoverage()
	if err != nil {
		t.Fatalf("GetCoverage(): %v", err)
	}

	if got.FileBranchCov["calc.py"] != "75.00%" {
		t.Fatalf("FileBranchCov[calc.py] = %q, want 75.00%%", got.FileBranchCov["calc.py"])
	}
	if got.FileBranchCov["unused.py"] != "0.00%" {
		t.Fatalf("FileBranchCov[unused.py] = %q, want 0.00%%", got.FileBranchCov["unused.py"])
	}
	if got.TotalBranchCov != "50.00%" {
		t.Fatalf("TotalBranchCov = %q, want 50.00%%", got.TotalBranchCov)
	}
	if got.FileFunctionCov == nil {
		t.Fatal("FileFunctionCov is nil, want an empty map")
	}
}
