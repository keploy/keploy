package python

import (
	"regexp"
	"strings"
	"testing"

	"go.uber.org/zap"
)

// configparser, which coverage.py reads .coveragerc with, takes ":" as well as
// "=" between a name and its value and ignores the name's case. A Keploy
// setting the user already wrote either way must be replaced in place: a
// second one makes configparser refuse the file with "option ... already
// exists", and coverage run exits before the application starts.
func TestMergeCoverageConfigReplacesSettingsWrittenWithColonOrAnotherCase(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing string
		replaced string
	}{
		{"colon", "[run]\nparallel: True\nbranch: True\n", "parallel: True"},
		{"colon without spaces", "[run]\nsigterm:false\n", "sigterm:false"},
		{"upper case", "[run]\nParallel = True\n", "Parallel = True"},
		{"upper case and colon", "[run]\nDATA_FILE: .coverage.mine\n", "DATA_FILE: .coverage.mine"},
		{"colon and indented", "[run]\n  concurrency : thread\n", "  concurrency : thread"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := mergeCoverageConfig(tc.existing, zap.NewNop())

			if strings.Contains(got, tc.replaced) {
				t.Fatalf("the user's line %q was kept beside Keploy's:\n%s", tc.replaced, got)
			}
			for _, name := range []string{"sigterm", "concurrency", "parallel", "data_file"} {
				if n := countSettings(got, name); n != 1 {
					t.Fatalf("%s is set %d times, want once:\n%s", name, n, got)
				}
			}
		})
	}
}

// Guards the delimiter search: the name ends at the first "=" or ":", not
// the last, and a value holding either is left alone.
func TestMergeCoverageConfigKeepsUserSettingsWhoseValueHoldsADelimiter(t *testing.T) {
	existing := "[run]\nsource = C:/app\ninclude: src/a=b.py\nparallel = True\n"
	got := mergeCoverageConfig(existing, zap.NewNop())

	for _, line := range []string{"source = C:/app", "include: src/a=b.py", "parallel = true"} {
		if !strings.Contains(got, line+"\n") {
			t.Fatalf("want line %q in:\n%s", line, got)
		}
	}
	if n := countSettings(got, "parallel"); n != 1 {
		t.Fatalf("parallel is set %d times, want once:\n%s", n, got)
	}
}

func TestExtractSettingNameReadsNamesAsConfigparserDoes(t *testing.T) {
	for _, c := range []struct {
		line string
		want string
	}{
		{"parallel = true", "parallel"},
		{"parallel: true", "parallel"},
		{"parallel:true", "parallel"},
		{"Parallel = True", "parallel"},
		{"DATA_FILE : x", "data_file"},
		{"source: C:/app", "source"},
		{"include = a:b", "include"},
		{"include: a=b", "include"},
		{"parallel:x=y", "parallel"},
		{"parallel=x:y", "parallel"},
		{"\tParallel\t:\tTrue", "parallel"},
		{": orphan", ""},
		{"branch", "branch"},
		{"", ""},
	} {
		if got := extractSettingName(c.line); got != c.want {
			t.Errorf("extractSettingName(%q) = %q, want %q", c.line, got, c.want)
		}
	}
}

// countSettings counts the lines of merged that set name, matched as
// configparser matches it (any case, then "=" or ":"), without
// extractSettingName, which these tests check.
func countSettings(merged, name string) int {
	setting := regexp.MustCompile(`(?i)^\s*` + regexp.QuoteMeta(name) + `\s*[=:]`)
	n := 0
	for _, line := range strings.Split(merged, "\n") {
		if setting.MatchString(line) {
			n++
		}
	}
	return n
}
