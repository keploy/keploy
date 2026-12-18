//go:build linux

package user

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

// TestWriteKeployConfig_RealSudoRefusesBindMountedConfig verifies that as root,
// a file bind-mounted onto ~/.keploy/keploy.yaml (even on the same filesystem,
// where st_dev matches) is refused with an error and left untouched (no chown,
// no chmod, no write). It runs in a private mount namespace on a locked,
// never-unlocked thread so no mount is ever visible outside this test.
func TestWriteKeployConfig_RealSudoRefusesBindMountedConfig(t *testing.T) {
	uid, uerr := strconv.Atoi(os.Getenv("SUDO_UID"))
	gid, gerr := strconv.Atoi(os.Getenv("SUDO_GID"))
	if os.Geteuid() != 0 || uerr != nil || gerr != nil || uid <= 0 {
		t.Skip("needs root under sudo (SUDO_UID > 0)")
	}

	// Never unlocked: the runtime terminates this OS thread (and its mount
	// namespace) when the test goroutine exits.
	runtime.LockOSThread()
	if err := unix.Unshare(unix.CLONE_NEWNS); err != nil {
		t.Skipf("unshare(CLONE_NEWNS): %v", err)
	}
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		t.Skipf("make / private: %v", err)
	}

	home := withTempHome(t)
	if err := os.Chown(home, uid, gid); err != nil {
		t.Fatalf("chown home: %v", err)
	}
	dir := filepath.Join(home, ".keploy")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir ~/.keploy: %v", err)
	}
	if err := os.Chown(dir, uid, gid); err != nil {
		t.Fatalf("chown ~/.keploy: %v", err)
	}
	cfgPath := filepath.Join(dir, "keploy.yaml")
	if err := os.WriteFile(cfgPath, []byte("placeholder\n"), 0o600); err != nil {
		t.Fatalf("write mountpoint: %v", err)
	}

	const orig = "root ALL=(ALL) ALL\n"
	src := filepath.Join(t.TempDir(), "sudoers")
	if err := os.WriteFile(src, []byte(orig), 0o440); err != nil {
		t.Fatalf("write src: %v", err)
	}
	if err := os.Chmod(src, 0o440); err != nil {
		t.Fatalf("chmod src: %v", err)
	}
	if err := unix.Mount(src, cfgPath, "", unix.MS_BIND, ""); err != nil {
		t.Fatalf("bind mount %s -> %s: %v", src, cfgPath, err)
	}
	t.Cleanup(func() { _ = unix.Unmount(cfgPath, unix.MNT_DETACH) })

	err := New(zap.NewNop(), nil).WriteKeployConfig(&KeployConfig{InstallationID: "abc"})
	if err == nil || !strings.Contains(err.Error(), "different mount") {
		t.Fatalf("WriteKeployConfig err = %v, want different mount refusal", err)
	}

	fi, err := os.Lstat(src)
	if err != nil {
		t.Fatalf("lstat src: %v", err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	if st.Uid != 0 || fi.Mode().Perm() != 0o440 {
		t.Errorf("src = %d:%d %04o, want untouched 0:* 0440", st.Uid, st.Gid, fi.Mode().Perm())
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read src: %v", err)
	}
	if string(data) != orig {
		t.Errorf("src content = %q, want untouched %q", string(data), orig)
	}
}
