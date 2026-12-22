package utils

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

func TestChildOutputSuppressedContext(t *testing.T) {
	if ChildOutputSuppressed(context.Background()) {
		t.Fatal("background context must not suppress child output")
	}
	ctx := WithSuppressChildOutput(context.Background())
	if !ChildOutputSuppressed(ctx) {
		t.Fatal("WithSuppressChildOutput context must report suppressed=true")
	}
}

func TestSetChildConsoleSuppressedFeedsTeeWithoutConsole(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell echo test is unix-only")
	}
	var teeBuf bytes.Buffer
	cmd := exec.Command("sh", "-c", "echo suppressed-stdout-line; echo suppressed-stderr-line >&2")
	cc, err := SetChildConsoleSuppressed(cmd, func() io.Writer { return &teeBuf })
	if err != nil {
		t.Fatalf("SetChildConsoleSuppressed: %v", err)
	}
	if err := cmd.Start(); err != nil {
		cc.Started()
		t.Fatalf("cmd.Start: %v", err)
	}
	cc.Started()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("cmd.Wait: %v", err)
	}
	cc.Exited()

	got := teeBuf.String()
	if !strings.Contains(got, "suppressed-stdout-line") || !strings.Contains(got, "suppressed-stderr-line") {
		t.Fatalf("tee did not receive suppressed child output: %q", got)
	}

	// Without a tee, suppressed mode attaches os.DevNull cleanly and exits 0.
	cmd2 := exec.Command("sh", "-c", "echo quiet-line")
	cc2, err := SetChildConsoleSuppressed(cmd2, nil)
	if err != nil {
		t.Fatalf("SetChildConsoleSuppressed(nil): %v", err)
	}
	if err := cmd2.Start(); err != nil {
		cc2.Started()
		t.Fatalf("cmd2.Start: %v", err)
	}
	cc2.Started()
	if err := cmd2.Wait(); err != nil {
		t.Fatalf("cmd2.Wait: %v", err)
	}
	cc2.Exited()
}
