//go:build unix

package user

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
)

func TestEnsureHomeDir_UnixEdgeCases(t *testing.T) {
	t.Run("refuses-when-chmod-fails", func(t *testing.T) {
		home := withTempHome(t)
		dir := filepath.Join(home, ".keploy")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatalf("chmod 0755: %v", err)
		}
		old := fchmodFile
		fchmodFile = func(*os.File, os.FileMode) error { return errors.New("chmod denied") }
		t.Cleanup(func() { fchmodFile = old })

		err := New(zap.NewNop(), nil).WriteKeployConfig(&KeployConfig{InstallationID: "abc"})
		if err == nil {
			t.Fatal("WriteKeployConfig succeeded when fchmod failed, want refusal")
		}
		if !strings.Contains(err.Error(), "failed to tighten permissions") {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(dir, "keploy.yaml")); !os.IsNotExist(statErr) {
			t.Fatalf("keploy.yaml must not be written when ~/.keploy cannot be tightened (stat err=%v)", statErr)
		}
	})

	t.Run("nested-dir-creates-0700-and-tightens-parent-without-touching-home", func(t *testing.T) {
		home := withTempHome(t)
		if err := os.Chmod(home, 0o755); err != nil {
			t.Fatalf("chmod home 0755: %v", err)
		}
		keployDir := HomeDir()
		if err := os.MkdirAll(keployDir, 0o755); err != nil {
			t.Fatalf("mkdir ~/.keploy: %v", err)
		}
		if err := os.Chmod(keployDir, 0o755); err != nil {
			t.Fatalf("chmod ~/.keploy 0755: %v", err)
		}

		nested := filepath.Join(keployDir, "nested", "sub")
		if err := EnsureHomeDir(nested); err != nil {
			t.Fatalf("EnsureHomeDir(%q): %v", nested, err)
		}

		for _, p := range []string{keployDir, filepath.Join(keployDir, "nested"), nested} {
			fi, err := os.Lstat(p)
			if err != nil {
				t.Fatalf("lstat %s: %v", p, err)
			}
			if got := fi.Mode().Perm(); got != 0o700 {
				t.Fatalf("%s mode = %04o, want 0700", p, got)
			}
		}
		homeInfo, err := os.Lstat(home)
		if err != nil {
			t.Fatalf("lstat home: %v", err)
		}
		if got := homeInfo.Mode().Perm(); got != 0o755 {
			t.Fatalf("HOME mode changed to %04o, want 0755 untouched", got)
		}
	})

	t.Run("refuses-symlinked-intermediate-dir-under-keploy-home", func(t *testing.T) {
		withTempHome(t)
		keployDir := HomeDir()
		if err := os.MkdirAll(keployDir, 0o700); err != nil {
			t.Fatalf("mkdir ~/.keploy: %v", err)
		}
		target := t.TempDir()
		if err := os.Chmod(target, 0o755); err != nil {
			t.Fatalf("chmod target 0755: %v", err)
		}
		if err := os.Symlink(target, filepath.Join(keployDir, "sub")); err != nil {
			t.Fatalf("symlink: %v", err)
		}

		err := EnsureHomeDir(filepath.Join(keployDir, "sub", "child"))
		if err == nil {
			t.Fatal("EnsureHomeDir succeeded through symlinked subdir, want refusal")
		}
		targetInfo, statErr := os.Lstat(target)
		if statErr != nil {
			t.Fatalf("lstat target: %v", statErr)
		}
		if got := targetInfo.Mode().Perm(); got != 0o755 {
			t.Fatalf("symlink target mode changed to %04o, want 0755 untouched", got)
		}
		if _, statErr := os.Lstat(filepath.Join(target, "child")); !os.IsNotExist(statErr) {
			t.Fatalf("EnsureHomeDir created child dir inside symlink target (stat err=%v)", statErr)
		}
	})
}
