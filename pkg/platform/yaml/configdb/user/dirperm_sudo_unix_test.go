//go:build unix

package user

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"go.uber.org/zap"
)

// TestWriteKeployConfig_RealSudoHandsBackToInvokingUser runs only as root
// under sudo (SUDO_UID > 0): the box job runs it with `sudo -n`. A home the
// invoking user owns must get a ~/.keploy and keploy.yaml that user owns, as
// enterprise's EnsureKeployHomeDir leaves them, not root-owned 0700/0600 ones
// the user cannot open.
func TestWriteKeployConfig_RealSudoHandsBackToInvokingUser(t *testing.T) {
	uid, uerr := strconv.Atoi(os.Getenv("SUDO_UID"))
	gid, gerr := strconv.Atoi(os.Getenv("SUDO_GID"))
	if os.Geteuid() != 0 || uerr != nil || gerr != nil || uid <= 0 {
		t.Skip("needs root under sudo (SUDO_UID > 0)")
	}
	home := withTempHome(t)
	if err := os.Chown(home, uid, gid); err != nil {
		t.Fatalf("chown home: %v", err)
	}
	if err := New(zap.NewNop(), nil).WriteKeployConfig(&KeployConfig{InstallationID: "abc"}); err != nil {
		t.Fatalf("WriteKeployConfig: %v", err)
	}
	for _, c := range []struct {
		path string
		mode os.FileMode
	}{
		{filepath.Join(home, ".keploy"), 0o700},
		{filepath.Join(home, ".keploy", "keploy.yaml"), 0o600},
	} {
		fi, err := os.Lstat(c.path)
		if err != nil {
			t.Fatalf("lstat %s: %v", c.path, err)
		}
		st := fi.Sys().(*syscall.Stat_t)
		if int(st.Uid) != uid || int(st.Gid) != gid || fi.Mode().Perm() != c.mode {
			t.Errorf("%s = %d:%d %04o, want %d:%d %04o", c.path, st.Uid, st.Gid, fi.Mode().Perm(), uid, gid, c.mode)
		}
	}
}
