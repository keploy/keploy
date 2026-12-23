package cli

import (
	"bytes"
	"strings"
	"testing"
)

// TestCompletionCommandHiddenButAvailable pins the #1116/#1117 compromise:
// cobra's default completion command was disabled outright because it
// headed the help listing, but `keploy completion <shell>` should still
// work — hidden from help, not removed.
func TestCompletionCommandHiddenButAvailable(t *testing.T) {
	root := newRealRoot()
	if root.CompletionOptions.DisableDefaultCmd {
		t.Fatal("completion command must not be disabled")
	}
	if !root.CompletionOptions.HiddenDefaultCmd {
		t.Fatal("completion command must be hidden from help")
	}

	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"completion", "bash"})
	if err := root.Execute(); err != nil {
		t.Fatalf("keploy completion bash: %v", err)
	}
	if !strings.Contains(out.String(), "bash completion") {
		t.Fatalf("completion bash output does not look like a bash script: %.200q", out.String())
	}

	for _, c := range root.Commands() {
		if c.Name() == "completion" && !c.Hidden {
			t.Fatal("completion command must be hidden from the help listing")
		}
	}
}
