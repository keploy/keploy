package report

import (
	"bufio"
	"regexp"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

var sgrRegexp = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// stripSGR drops ANSI SGR colour codes so a coloured diff can be compared
// with the plain diff it came from.
func stripSGR(s string) string {
	return sgrRegexp.ReplaceAllString(s, "")
}

// A diff line carries a whole value, and a body field can be far longer than
// bufio.Scanner's default 64 KiB token limit. The colouring must keep every
// line, wherever the long one sits, and still colour it.
func TestApplyCliColorsToDiffKeepsLongLines(t *testing.T) {
	ansiWas := models.IsAnsiDisabled
	models.IsAnsiDisabled = false
	t.Cleanup(func() { models.IsAnsiDisabled = ansiWas })

	// The issue's diff was 140,126 bytes.
	long := strings.Repeat("A", 140126)
	// Exactly the scanner's default token limit.
	atLimit := strings.Repeat("b", bufio.MaxScanTokenSize)

	cases := []struct {
		name string
		// lines of the diff; a "  Expected:" one holding a long value must
		// come out fully inside the red span.
		lines []string
	}{
		{"long value first", []string{"  Expected: " + long, "Path: after", "  Actual: x"}},
		{"long value in the middle", []string{"Path: before", "  Expected: " + long, "Path: after"}},
		{"long value last", []string{"Path: before", "  Actual: " + long}},
		{"line of exactly 64 KiB", []string{"Path: before", atLimit, "Path: after"}},
		{"line of exactly 64 KiB last", []string{"Path: before", atLimit}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			diff := strings.Join(tc.lines, "\n")
			got := applyCliColorsToDiff(diff)

			if plain := stripSGR(got); plain != diff {
				t.Fatalf("the coloured diff does not keep the whole diff: got %d lines / %d bytes, want %d lines / %d bytes",
					strings.Count(plain, "\n")+1, len(plain), strings.Count(diff, "\n")+1, len(diff))
			}
			for _, line := range tc.lines {
				var want string
				switch {
				case strings.HasPrefix(line, "Path: "):
					want = "Path: \x1b[33m" + strings.TrimPrefix(line, "Path: ") + "\x1b[0m"
				case strings.HasPrefix(line, "  Expected: "):
					want = "  Expected: \x1b[31m" + strings.TrimPrefix(line, "  Expected: ") + "\x1b[0m"
				case strings.HasPrefix(line, "  Actual: "):
					want = "  Actual: \x1b[32m" + strings.TrimPrefix(line, "  Actual: ") + "\x1b[0m"
				default:
					continue
				}
				if !strings.Contains(got, want) {
					t.Fatalf("line %q (%d bytes) is not coloured whole", line[:min(len(line), 20)], len(line))
				}
			}
		})
	}
}
