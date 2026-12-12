//go:build unix

package user

import (
	"errors"
	"fmt"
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

// withSudo makes keploy look like it runs as root (euid) under sudo for one
// test, with SUDO_UID and SUDO_GID set to uid and gid (possibly ""), and
// records every hand-back fchown instead of doing it.
func withSudo(t *testing.T, euid int, uid, gid string) *[]string {
	t.Helper()
	oldEuid, oldChown := geteuid, fchownFile
	t.Cleanup(func() { geteuid, fchownFile = oldEuid, oldChown })
	geteuid = func() int { return euid }
	var got []string
	fchownFile = func(f *os.File, u, g int) error {
		got = append(got, fmt.Sprintf("%s %d:%d", f.Name(), u, g))
		return nil
	}
	t.Setenv("SUDO_UID", uid)
	t.Setenv("SUDO_GID", gid)
	return &got
}

func TestEnsureHomeDir_SudoHandsBackWhatItMakes(t *testing.T) {
	t.Run("fresh-dir-and-file-handed-back-once", func(t *testing.T) {
		withTempHome(t)
		got := withSudo(t, 0, "4242", "4343")
		dir := HomeDir()
		if err := New(zap.NewNop(), nil).WriteKeployConfig(&KeployConfig{InstallationID: "abc"}); err != nil {
			t.Fatalf("WriteKeployConfig: %v", err)
		}
		want := []string{dir + " 4242:4343", filepath.Join(dir, "keploy.yaml") + " 4242:4343"}
		if strings.Join(*got, "|") != strings.Join(want, "|") {
			t.Fatalf("hand-backs = %q, want %q", *got, want)
		}
		*got = nil
		if err := New(zap.NewNop(), nil).WriteKeployConfig(&KeployConfig{InstallationID: "def"}); err != nil {
			t.Fatalf("second WriteKeployConfig: %v", err)
		}
		if len(*got) != 0 {
			t.Fatalf("second write handed back %q, want nothing (it made nothing)", *got)
		}
	})

	t.Run("nested-fresh-dirs-handed-back-existing-parent-not", func(t *testing.T) {
		withTempHome(t)
		dir := HomeDir()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		got := withSudo(t, 0, "4242", "4343")
		nested := filepath.Join(dir, "a", "b")
		if err := EnsureHomeDir(nested); err != nil {
			t.Fatalf("EnsureHomeDir: %v", err)
		}
		want := []string{filepath.Join(dir, "a") + " 4242:4343", nested + " 4242:4343"}
		if strings.Join(*got, "|") != strings.Join(want, "|") {
			t.Fatalf("hand-backs = %q, want %q", *got, want)
		}
		fi, err := os.Lstat(dir)
		if err != nil {
			t.Fatalf("lstat: %v", err)
		}
		if fi.Mode().Perm() != 0o700 {
			t.Fatalf("existing ~/.keploy mode = %04o, want tightened to 0700", fi.Mode().Perm())
		}
	})

	for _, tc := range []struct {
		name     string
		euid     int
		uid, gid string
	}{
		{name: "never-to-root-SUDO_UID-0", euid: 0, uid: "0", gid: "0"},
		{name: "not-root", euid: 1000, uid: "4242", gid: "4343"},
		{name: "root-without-sudo", euid: 0, uid: "", gid: ""},
		{name: "unparseable-SUDO_UID", euid: 0, uid: "x", gid: "4343"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withTempHome(t)
			got := withSudo(t, tc.euid, tc.uid, tc.gid)
			if err := New(zap.NewNop(), nil).WriteKeployConfig(&KeployConfig{InstallationID: "abc"}); err != nil {
				t.Fatalf("WriteKeployConfig: %v", err)
			}
			if len(*got) != 0 {
				t.Fatalf("hand-backs = %q, want none", *got)
			}
		})
	}
}

func TestWriteKeployConfig_RootRefusesHardLinkAndDifferentMount(t *testing.T) {
	setupDir := func(t *testing.T) (dir, cfgPath string) {
		t.Helper()
		withTempHome(t)
		dir = HomeDir()
		cfgPath = filepath.Join(dir, "keploy.yaml")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		return dir, cfgPath
	}

	for _, tc := range []struct {
		name     string
		uid, gid string
	}{
		{name: "hard-link-refused-under-sudo", uid: "4242", gid: "4343"},
		{name: "hard-link-refused-as-plain-root", uid: "", gid: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, cfgPath := setupDir(t)
			const orig = "root ALL=(ALL) ALL\n"
			target := filepath.Join(t.TempDir(), "sudoers")
			if err := os.WriteFile(target, []byte(orig), 0o640); err != nil {
				t.Fatalf("write target: %v", err)
			}
			if err := os.Chmod(target, 0o640); err != nil {
				t.Fatalf("chmod target: %v", err)
			}
			if err := os.Link(target, cfgPath); err != nil {
				t.Skipf("hard link not supported: %v", err)
			}

			got := withSudo(t, 0, tc.uid, tc.gid)
			err := New(zap.NewNop(), nil).WriteKeployConfig(&KeployConfig{InstallationID: "abc"})
			if err == nil || !strings.Contains(err.Error(), "hard link") {
				t.Fatalf("WriteKeployConfig err = %v, want hard link refusal", err)
			}
			if len(*got) != 0 {
				t.Fatalf("hand-backs = %q, want none", *got)
			}
			fi, err := os.Lstat(target)
			if err != nil {
				t.Fatalf("lstat target: %v", err)
			}
			if fi.Mode().Perm() != 0o640 {
				t.Fatalf("target mode = %04o, want untouched 0640", fi.Mode().Perm())
			}
			data, err := os.ReadFile(target)
			if err != nil {
				t.Fatalf("read target: %v", err)
			}
			if string(data) != orig {
				t.Fatalf("target content = %q, want untouched %q", string(data), orig)
			}
		})
	}

	t.Run("different-mount-refused-as-root", func(t *testing.T) {
		_, cfgPath := setupDir(t)
		const orig = "installationID: original\n"
		if err := os.WriteFile(cfgPath, []byte(orig), 0o640); err != nil {
			t.Fatalf("write keploy.yaml: %v", err)
		}
		if err := os.Chmod(cfgPath, 0o640); err != nil {
			t.Fatalf("chmod keploy.yaml: %v", err)
		}

		oldSameMount := isSameMount
		t.Cleanup(func() { isSameMount = oldSameMount })
		isSameMount = func(_, _ int) bool { return false }

		got := withSudo(t, 0, "4242", "4343")
		err := New(zap.NewNop(), nil).WriteKeployConfig(&KeployConfig{InstallationID: "abc"})
		if err == nil || !strings.Contains(err.Error(), "different mount") {
			t.Fatalf("WriteKeployConfig err = %v, want different mount refusal", err)
		}
		if len(*got) != 0 {
			t.Fatalf("hand-backs = %q, want none", *got)
		}
		fi, err := os.Lstat(cfgPath)
		if err != nil {
			t.Fatalf("lstat cfgPath: %v", err)
		}
		if fi.Mode().Perm() != 0o640 {
			t.Fatalf("cfgPath mode = %04o, want untouched 0640", fi.Mode().Perm())
		}
		data, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatalf("read cfgPath: %v", err)
		}
		if string(data) != orig {
			t.Fatalf("cfgPath content = %q, want untouched %q", string(data), orig)
		}
	})
}
