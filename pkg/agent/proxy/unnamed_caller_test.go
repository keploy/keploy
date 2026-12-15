package proxy

import (
	"strings"
	"testing"
)

// TestUnnamedCallerGuidancePerOS ensures each OS gets accurate unnamed-caller
// warning and next_step advice: Linux keeps PID-namespace / --pid=host advice,
// while Windows and macOS never advise Linux PID namespaces or --pid=host.
func TestUnnamedCallerGuidancePerOS(t *testing.T) {
	linuxWarn, linuxSummary, linuxNext := unnamedCallerGuidance("linux")
	if !strings.Contains(linuxWarn, "PID namespace") || !strings.Contains(linuxSummary, "PID namespace") {
		t.Fatalf("linux warnings lost PID namespace wording: warn=%q summary=%q", linuxWarn, linuxSummary)
	}
	if !strings.Contains(linuxNext, "--pid=host") || !strings.Contains(linuxNext, "hostPID") {
		t.Fatalf("linux next_step = %q, want --pid=host and hostPID", linuxNext)
	}

	for _, tc := range []struct {
		goos      string
		wantSub   string
		wantNext2 string
	}{
		{goos: "windows", wantSub: "Windows", wantNext2: "control pipe"},
		{goos: "darwin", wantSub: "macOS", wantNext2: "native hooks"},
	} {
		t.Run(tc.goos, func(t *testing.T) {
			warn, summary, next := unnamedCallerGuidance(tc.goos)
			for label, txt := range map[string]string{"warning": warn, "summary": summary, "next_step": next} {
				for _, forbidden := range []string{"PID namespace", "--pid=host", "hostPID"} {
					if strings.Contains(txt, forbidden) {
						t.Fatalf("%s %s must not mention %q: %q", tc.goos, label, forbidden, txt)
					}
				}
			}
			if !strings.Contains(next, tc.wantSub) || !strings.Contains(next, tc.wantNext2) {
				t.Fatalf("%s next_step = %q, want %q and %q", tc.goos, next, tc.wantSub, tc.wantNext2)
			}
		})
	}
}
