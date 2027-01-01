//go:build !windows

package yaml

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
)

// A target that cannot even be stat'ed after the refused rename
// (here: its parent path is a regular file, so the stat error is
// ENOTDIR, not IsNotExist — on Windows the same setup stats as
// not-exist and takes the plain rename-error path instead) fails
// with both errors named, never silently.
func TestReplaceFile_UnstattableTargetNamesBothErrors(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "new.tmp")
	if err := os.WriteFile(src, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	rename := func(from, to string) error {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: errRefused}
	}
	err := ReplaceFileWith(zap.NewNop(), rename, src, filepath.Join(blocker, "mocks.yaml"))
	if err == nil || !strings.Contains(err.Error(), "failed to stat target after rename error") {
		t.Fatalf("want the stat-failure error, got %v", err)
	}
	if !errors.Is(err, errRefused) {
		t.Fatalf("want the rename error wrapped, got %v", err)
	}
}
