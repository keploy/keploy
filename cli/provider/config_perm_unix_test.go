//go:build !windows

package provider

import (
	"context"
	"math"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.uber.org/zap"
)

// TestCreateConfigFile_DirModeUnderZeroUmask verifies that CreateConfigFile
// creates a missing config directory with 0755 (never 0777) even under umask 0,
// and hands directory ownership back to SUDO_USER when run as root under sudo.
func TestCreateConfigFile_DirModeUnderZeroUmask(t *testing.T) {
	old := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(old) })

	t.Setenv("SUDO_UID", "")
	base := t.TempDir()
	cfgDir := filepath.Join(base, "cfg-sub")

	cfg := config.New()
	cfg.ConfigPath = cfgDir
	c := NewCmdConfigurator(zap.NewNop(), cfg)
	if err := c.CreateConfigFile(context.Background(), *config.New()); err != nil {
		t.Fatalf("CreateConfigFile: %v", err)
	}
	st, err := os.Lstat(cfgDir)
	if err != nil {
		t.Fatalf("lstat %s: %v", cfgDir, err)
	}
	if got := st.Mode().Perm(); got != 0o755 {
		t.Fatalf("config dir mode under umask 0 = %#o, want 0755", got)
	}

	t.Run("sudo_ownership_handback", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("requires root to verify SUDO_USER ownership handback")
		}
		nobody, err := user.Lookup("nobody")
		if err != nil {
			t.Skipf("user nobody not found: %v", err)
		}
		uid64, err := strconv.ParseInt(nobody.Uid, 10, 64)
		if err != nil || uid64 < 0 || uid64 > math.MaxUint32 {
			t.Skipf("nobody uid %q is not a positive 32-bit Unix ID", nobody.Uid)
		}
		gid64, err := strconv.ParseInt(nobody.Gid, 10, 64)
		if err != nil || gid64 < 0 || gid64 > math.MaxUint32 {
			t.Skipf("nobody gid %q is not a positive 32-bit Unix ID", nobody.Gid)
		}

		t.Setenv("SUDO_USER", nobody.Username)
		t.Setenv("SUDO_UID", nobody.Uid)
		t.Setenv("SUDO_GID", nobody.Gid)

		sudoBase := t.TempDir()
		sudoCfgDir := filepath.Join(sudoBase, "owned-cfg")
		sudoCfg := config.New()
		sudoCfg.ConfigPath = sudoCfgDir
		sc := NewCmdConfigurator(zap.NewNop(), sudoCfg)
		if err := sc.CreateConfigFile(context.Background(), *config.New()); err != nil {
			t.Fatalf("CreateConfigFile under sudo env: %v", err)
		}
		dirStat, err := os.Lstat(sudoCfgDir)
		if err != nil {
			t.Fatalf("lstat %s: %v", sudoCfgDir, err)
		}
		sys, ok := dirStat.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatal("stat.Sys() is not *syscall.Stat_t")
		}
		if sys.Uid != uint32(uid64) || sys.Gid != uint32(gid64) {
			t.Fatalf("config dir owner = %d:%d, want %d:%d", sys.Uid, sys.Gid, uid64, gid64)
		}
	})
}
