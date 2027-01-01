package python

import (
	"strings"
	"testing"

	"go.uber.org/zap"
)

// configparser reads a line indented deeper than the option above it as more
// of that option's value. When Keploy replaces a setting the user wrote over
// several lines, the rest of the user's value has to go too, or configparser
// appends it to Keploy's value: "parallel = true" followed by "    false"
// reads as "true\nfalse", which coverage.py rejects as not a boolean.
func TestMergeCoverageConfigDropsTheRestOfAReplacedMultiLineValue(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing string
		dropped  string
		kept     string
	}{
		{"boolean on the next line", "[run]\nparallel =\n    false\nbranch = true\n", "    false", "branch = true"},
		{"value on both lines", "[run]\ndata_file = .coverage.mine\n    .coverage.other\nbranch = true\n", "    .coverage.other", "branch = true"},
		{"list entry", "[run]\nconcurrency =\n    gevent\nbranch = true\n", "    gevent", "branch = true"},
		{"tab indent", "[run]\nparallel =\n\tfalse\nbranch = true\n", "\tfalse", "branch = true"},
		{"blank line inside the value", "[run]\nparallel =\n\n    false\nbranch = true\n", "    false", "branch = true"},
		{"comment inside the value", "[run]\nparallel =\n    # off for now\n    false\nbranch = true\n", "    false", "branch = true"},
		// Keploy's line keeps the user's indent, or the indented option after
		// it would read as more of Keploy's value.
		{"setting itself indented", "[run]\n  parallel =\n    false\n  branch = true\n", "    false", "  parallel = true\n  branch = true"},
		{"continuation that looks like a setting", "[run]\nsigterm =\n    branch = true\n", "branch", "sigterm = true"},
		// The settings Keploy adds go before the next section; an indented
		// header after them would read as more of the last one's value.
		{"indented section header after [run]", "[run]\n  [report]\nshow_missing = true\n", "  [report]", "\n[report]\nshow_missing = true"},
		{"CRLF line endings", "[run]\r\nparallel =\r\n    false\r\nbranch = true\r\n", "    false", "branch = true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := mergeCoverageConfig(tc.existing, zap.NewNop())

			if strings.Contains(got, tc.dropped) {
				t.Fatalf("continuation %q of a replaced setting was kept:\n%s", tc.dropped, got)
			}
			if !strings.Contains(got, tc.kept) {
				t.Fatalf("want %q kept in:\n%s", tc.kept, got)
			}
			for _, name := range []string{"sigterm", "concurrency", "parallel", "data_file"} {
				if n := countSettings(got, name); n != 1 {
					t.Fatalf("%s is set %d times, want once:\n%s", name, n, got)
				}
			}
		})
	}
}

// Continuation lines of a setting Keploy does not replace are the user's value
// and stay. One that looks like a Keploy setting, such as an omit pattern
// "parallel:*.py", is part of that value and is not replaced either.
func TestMergeCoverageConfigKeepsTheUsersOwnMultiLineValues(t *testing.T) {
	existing := "[run]\nsource =\n    src\n    lib\nomit =\n    parallel:*.py\n    tests/*\nparallel = True\n"
	got := mergeCoverageConfig(existing, zap.NewNop())

	for _, line := range []string{"source =", "    src", "    lib", "omit =", "    parallel:*.py", "    tests/*", "parallel = true"} {
		if !strings.Contains(got, line+"\n") {
			t.Fatalf("want line %q in:\n%s", line, got)
		}
	}
	// countSettings would also count the indented omit entry, so count
	// Keploy's line and check the user's own one is gone.
	if n := strings.Count(got, "\nparallel = true\n"); n != 1 || strings.Contains(got, "parallel = True") {
		t.Fatalf("want the user's parallel replaced by one Keploy line:\n%s", got)
	}
}
