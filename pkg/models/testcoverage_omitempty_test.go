package models

import (
	"encoding/json"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// A report from a collector that has no branch or function numbers (Go has no
// branch coverage, some tools report no functions) must not carry empty
// total_branch_coverage: "" style fields. The collectors still hand over empty
// maps, so both the zero value and that shape are checked. Values that were
// measured are written as before.
func TestTestCoverageOmitsEmptyBranchAndFunctionFields(t *testing.T) {
	encoders := map[string]func(any) ([]byte, error){
		"json": json.Marshal,
		"yaml": yaml.Marshal,
	}
	keys := []string{"fileBranchCoverage", "totalBranchCoverage", "fileFunctionCoverage", "totalFunctionCoverage"}
	yamlKeys := []string{"file_branch_coverage", "total_branch_coverage", "file_function_coverage", "total_function_coverage"}
	for name, encode := range encoders {
		for _, tc := range []struct {
			what  string
			value TestCoverage
			want  bool // whether the branch and function keys are expected in the output
		}{
			{"zero value", TestCoverage{}, false},
			{
				"collector's empty maps",
				TestCoverage{
					FileCov:         map[string]string{"a.go": "50.00%"},
					TotalCov:        "50.00%",
					FileBranchCov:   map[string]string{},
					FileFunctionCov: map[string]string{},
				},
				false,
			},
			{
				"measured",
				TestCoverage{
					FileBranchCov:    map[string]string{"a.go": "25.00%"},
					TotalBranchCov:   "25.00%",
					FileFunctionCov:  map[string]string{"a.go": "50.00%"},
					TotalFunctionCov: "50.00%",
				},
				true,
			},
		} {
			b, err := encode(tc.value)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			out := string(b)
			names := keys
			if name == "yaml" {
				names = yamlKeys
			}
			for _, key := range names {
				if present := strings.Contains(out, key); present != tc.want {
					t.Fatalf("%s, %s: %s present=%v, want %v:\n%s", name, tc.what, key, present, tc.want, out)
				}
			}
		}
	}
}
