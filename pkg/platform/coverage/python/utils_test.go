package python

import (
	"strings"
	"testing"

	"go.uber.org/zap"
)

// The merge helpers in utils.go rewrite a user's .coveragerc so
// coverage.py collects the data Keploy needs (sigterm, multiprocessing
// concurrency, parallel data file) without discarding the user's own
// settings. Until now they were only exercised incidentally, through
// the unix-only file-permission tests, so on Windows CI they had no
// coverage at all. These table tests pin the merge semantics on every
// platform. Note addMissingKeploySettings ranges over a map, so any
// block of lines it appends has no guaranteed order: assertions on
// appended blocks compare them as sets, while lines the merge keeps
// or replaces in place stay position-exact.

func countExactLine(content, line string) int {
	n := 0
	for _, l := range strings.Split(content, "\n") {
		if l == line {
			n++
		}
	}
	return n
}

func lineIndex(lines []string, want string) int {
	for i, l := range lines {
		if l == want {
			return i
		}
	}
	return -1
}

func assertLineSet(t *testing.T, got []string, want map[string]bool) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("appended block = %v, want set %v", got, want)
	}
	for _, l := range got {
		if !want[l] {
			t.Fatalf("appended block = %v, unexpected line %q (want set %v)", got, l, want)
		}
	}
}

var keployRunSettings = map[string]bool{
	"sigterm = true":                        true,
	"concurrency = multiprocessing, thread": true,
	"parallel = true":                       true,
	"data_file = .coverage.keploy":          true,
}

func TestMergeCoverageConfigEmptyExistingCreatesDefaults(t *testing.T) {
	got := mergeCoverageConfig("", zap.NewNop())

	if !strings.HasPrefix(got, "[run]\nomit =\n    /usr/*\n") {
		t.Fatalf("default config = %q, want [run] + default omit prefix", got)
	}
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	assertLineSet(t, lines[3:], keployRunSettings)
}

func TestParseAndMergeConfigOverridesKeploySettingsInPlace(t *testing.T) {
	got := parseAndMergeConfig(
		"[run]\nsigterm = false\nsource = .\n[report]\nshow_missing = true",
		map[string]string{
			"sigterm":     "true",
			"concurrency": "multiprocessing, thread",
			"parallel":    "true",
			"data_file":   ".coverage.keploy",
		},
		zap.NewNop(),
	)
	lines := strings.Split(got, "\n")

	// Keploy settings are rewritten in place; user settings and other
	// sections pass through untouched.
	wantHead := []string{"[run]", "sigterm = true", "source = ."}
	for i, want := range wantHead {
		if lines[i] != want {
			t.Fatalf("line %d = %q, want %q (full result %q)", i, lines[i], want, got)
		}
	}
	if countExactLine(got, "sigterm = false") != 0 {
		t.Fatalf("user sigterm value survived the merge: %q", got)
	}

	// Settings missing from [run] are appended before the next
	// section header, not at the end of the file.
	assertLineSet(t, lines[3:6], map[string]bool{
		"concurrency = multiprocessing, thread": true,
		"parallel = true":                       true,
		"data_file = .coverage.keploy":          true,
	})
	if lines[6] != "[report]" || lines[7] != "show_missing = true" {
		t.Fatalf("trailing section moved: %q", got)
	}
}

func TestParseAndMergeConfigAppendsMissingAtEOF(t *testing.T) {
	got := parseAndMergeConfig("[run]\nsource = .", map[string]string{
		"sigterm":     "true",
		"concurrency": "multiprocessing, thread",
		"parallel":    "true",
		"data_file":   ".coverage.keploy",
	}, zap.NewNop())
	lines := strings.Split(got, "\n")

	if lines[0] != "[run]" || lines[1] != "source = ." {
		t.Fatalf("head = %v, want [run] + preserved source", lines[:2])
	}
	assertLineSet(t, lines[2:], keployRunSettings)
}

func TestParseAndMergeConfigWithoutRunSectionPrependsIt(t *testing.T) {
	got := parseAndMergeConfig("[report]\nshow_missing = true", map[string]string{
		"sigterm":     "true",
		"concurrency": "multiprocessing, thread",
		"parallel":    "true",
		"data_file":   ".coverage.keploy",
	}, zap.NewNop())
	lines := strings.Split(got, "\n")

	if lines[0] != "[run]" {
		t.Fatalf("first line = %q, want [run] prepended: %q", lines[0], got)
	}
	assertLineSet(t, lines[1:5], keployRunSettings)
	if lines[5] != "[report]" || lines[6] != "show_missing = true" {
		t.Fatalf("existing section not preserved after prepend: %q", got)
	}
}

func TestParseAndMergeConfigPreservesCommentsAndBlankLines(t *testing.T) {
	got := parseAndMergeConfig("[run]\n# sigterm = false\n\nbranch = true", map[string]string{
		"sigterm":     "true",
		"concurrency": "multiprocessing, thread",
		"parallel":    "true",
		"data_file":   ".coverage.keploy",
	}, zap.NewNop())
	lines := strings.Split(got, "\n")

	// A commented-out setting is not a setting: the comment passes
	// through verbatim and sigterm arrives via the appended block.
	wantHead := []string{"[run]", "# sigterm = false", "", "branch = true"}
	for i, want := range wantHead {
		if lines[i] != want {
			t.Fatalf("line %d = %q, want %q (full result %q)", i, lines[i], want, got)
		}
	}
	assertLineSet(t, lines[4:], keployRunSettings)
}

func TestParseAndMergeConfigLeavesOtherSectionsAlone(t *testing.T) {
	got := parseAndMergeConfig("[run]\nsource = .\n[report]\ndata_file = custom", map[string]string{
		"sigterm":     "true",
		"concurrency": "multiprocessing, thread",
		"parallel":    "true",
		"data_file":   ".coverage.keploy",
	}, zap.NewNop())
	lines := strings.Split(got, "\n")

	// Keploy's data_file lands inside [run]; the same-named key in
	// [report] is not rewritten or counted as processed.
	keployLine := lineIndex(lines, "data_file = .coverage.keploy")
	reportLine := lineIndex(lines, "[report]")
	customLine := lineIndex(lines, "data_file = custom")
	if keployLine < 0 || reportLine < 0 || customLine < 0 {
		t.Fatalf("missing expected line in %v", lines)
	}
	if !(keployLine < reportLine && reportLine < customLine) {
		t.Fatalf("keploy data_file must precede [report], custom must follow it: %v", lines)
	}
}

func TestMergeCoverageConfigPreservesUserOmit(t *testing.T) {
	got := mergeCoverageConfig("[run]\nomit =\n    /mine/*\nsource = .", zap.NewNop())

	if countExactLine(got, "omit =") != 1 || countExactLine(got, "    /mine/*") != 1 {
		t.Fatalf("user omit must survive exactly once: %q", got)
	}
	if strings.Contains(got, "/usr/*") {
		t.Fatalf("default omit must not be added beside a user omit: %q", got)
	}
}

func TestParseAndMergeConfigDuplicateKeploySettingBothOverridden(t *testing.T) {
	got := parseAndMergeConfig("[run]\nsigterm = false\nsigterm = false", map[string]string{
		"sigterm":     "true",
		"concurrency": "multiprocessing, thread",
		"parallel":    "true",
		"data_file":   ".coverage.keploy",
	}, zap.NewNop())

	if countExactLine(got, "sigterm = true") != 2 {
		t.Fatalf("both duplicates must be overridden in place: %q", got)
	}
	if countExactLine(got, "sigterm = false") != 0 {
		t.Fatalf("no user sigterm value may survive: %q", got)
	}
}

func TestParseAndMergeConfigSectionHeaderWithTrailingSpace(t *testing.T) {
	got := parseAndMergeConfig("[run] \nsigterm = false", map[string]string{
		"sigterm": "true",
	}, zap.NewNop())

	if countExactLine(got, "sigterm = true") != 1 || countExactLine(got, "sigterm = false") != 0 {
		t.Fatalf("trimmed [run] header must still select the run section: %q", got)
	}
}

func TestMergeCoverageConfigOverridesConcurrencyValue(t *testing.T) {
	got := mergeCoverageConfig("[run]\nconcurrency = thread\n", zap.NewNop())

	if countExactLine(got, "concurrency = multiprocessing, thread") != 1 {
		t.Fatalf("concurrency must be overridden with Keploy's value: %q", got)
	}
	if countExactLine(got, "sigterm = true") != 1 || countExactLine(got, "parallel = true") != 1 ||
		countExactLine(got, "data_file = .coverage.keploy") != 1 {
		t.Fatalf("remaining Keploy settings must be appended once: %q", got)
	}
}

func TestCreateDefaultKeployConfig(t *testing.T) {
	t.Run("no settings is exactly the default skeleton", func(t *testing.T) {
		got := createDefaultKeployConfig(map[string]string{})
		want := "[run]\nomit =\n    /usr/*\n"
		if got != want {
			t.Fatalf("createDefaultKeployConfig(empty) = %q, want %q", got, want)
		}
	})

	t.Run("single setting appended after omit", func(t *testing.T) {
		got := createDefaultKeployConfig(map[string]string{"sigterm": "true"})
		want := "[run]\nomit =\n    /usr/*\nsigterm = true\n"
		if got != want {
			t.Fatalf("createDefaultKeployConfig = %q, want %q", got, want)
		}
	})
}

func TestExtractSettingName(t *testing.T) {
	for _, c := range []struct {
		line string
		want string
	}{
		{"sigterm = true", "sigterm"},
		{"sigterm=true", "sigterm"},
		{"  data_file   = .coverage.keploy", "data_file"},
		{"branch", "branch"},
		{"a = b = c", "a"},
		{"= orphan value", ""},
		{"", ""},
		{"   ", ""},
	} {
		if got := extractSettingName(c.line); got != c.want {
			t.Errorf("extractSettingName(%q) = %q, want %q", c.line, got, c.want)
		}
	}
}

func TestAddMissingKeploySettings(t *testing.T) {
	t.Run("only unprocessed settings are emitted", func(t *testing.T) {
		processed := map[string]bool{"a": true}
		got := addMissingKeploySettings(map[string]string{"a": "1", "b": "2"}, processed)
		if len(got) != 1 || got[0] != "b = 2" {
			t.Fatalf("addMissingKeploySettings = %v, want [b = 2]", got)
		}
		if len(processed) != 1 || !processed["a"] {
			t.Fatalf("processed map mutated: %v", processed)
		}
	})

	t.Run("everything processed emits nothing", func(t *testing.T) {
		got := addMissingKeploySettings(
			map[string]string{"a": "1"},
			map[string]bool{"a": true},
		)
		if len(got) != 0 {
			t.Fatalf("addMissingKeploySettings = %v, want empty", got)
		}
	})

	t.Run("no settings emits nothing", func(t *testing.T) {
		if got := addMissingKeploySettings(map[string]string{}, map[string]bool{}); len(got) != 0 {
			t.Fatalf("addMissingKeploySettings = %v, want empty", got)
		}
	})
}
