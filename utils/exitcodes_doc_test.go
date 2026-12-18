package utils

import (
	"os"
	"strconv"
	"strings"
	"testing"
)

// TestExitCodesDocumented guards docs/reference/exit-codes.md against
// the constants in exitcodes.go: every Keploy-assigned code must have
// a table row, and every numeric row must be a code Keploy assigns.
// Adding a constant without documenting it (or documenting a code
// that no longer exists) fails here. The non-numeric rows (the
// propagated runner code and 128+N signal stops) are checked by
// token, since they are ranges, not constants.
func TestExitCodesDocumented(t *testing.T) {
	raw, err := os.ReadFile("../docs/reference/exit-codes.md")
	if err != nil {
		t.Fatalf("read exit-codes doc: %v", err)
	}
	doc := string(raw)

	documented := map[int]bool{}
	for _, line := range strings.Split(doc, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") {
			continue
		}
		cells := strings.Split(line, "|")
		if len(cells) < 3 {
			continue
		}
		first := strings.Trim(strings.TrimSpace(cells[1]), "` ")
		if code, err := strconv.Atoi(first); err == nil {
			documented[code] = true
		}
	}

	assigned := map[int]string{
		0:                          "success",
		ExitKeployError:            "ExitKeployError",
		ExitPrivilegeRequired:      "ExitPrivilegeRequired",
		ExitUnsupportedPlatform:    "ExitUnsupportedPlatform",
		ExitEnvironmentUnsupported: "ExitEnvironmentUnsupported",
		ExitUsageError:             "ExitUsageError",
	}
	for code, name := range assigned {
		if !documented[code] {
			t.Errorf("exit code %d (%s) has no row in docs/reference/exit-codes.md", code, name)
		}
	}
	for code := range documented {
		if _, ok := assigned[code]; !ok {
			t.Errorf("docs/reference/exit-codes.md documents code %d, which keploy does not assign", code)
		}
	}

	for _, token := range []string{"`<runner>`", "`128+N`"} {
		if !strings.Contains(doc, token) {
			t.Errorf("exit-codes doc must document the %s row", token)
		}
	}
}
