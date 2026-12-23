//go:build !windows

package python

import (
	"bytes"
	"errors"
	"math"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// TestCreatePyCoverageConfig_ModesAndOwnership verifies that newly created
// .coveragerc files get exact mode 0644 under both umask 0000 and 0077 (with
// SUDO_USER ownership handback when root), and that pre-existing regular files
// keep their mode and owner untouched.
func TestCreatePyCoverageConfig_ModesAndOwnership(t *testing.T) {
	for _, tc := range []struct {
		name  string
		umask int
	}{
		{name: "umask_0000", umask: 0o000},
		{name: "umask_0077", umask: 0o077},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := syscall.Umask(tc.umask)
			t.Cleanup(func() { syscall.Umask(old) })

			dir := t.TempDir()
			t.Chdir(dir)

			if err := createPyCoverageConfig(zap.NewNop()); err != nil {
				t.Fatalf("createPyCoverageConfig under umask %#o: %v", tc.umask, err)
			}

			cfgPath := filepath.Join(dir, ".coveragerc")
			st, err := os.Lstat(cfgPath)
			if err != nil {
				t.Fatalf("lstat .coveragerc: %v", err)
			}
			if got := st.Mode().Perm(); got != 0o644 {
				t.Fatalf(".coveragerc mode under umask %#o = %#o, want 0644", tc.umask, got)
			}
		})
	}

	t.Run("existing_regular_file_preserves_mode_and_owner", func(t *testing.T) {
		old := syscall.Umask(0o022)
		t.Cleanup(func() { syscall.Umask(old) })

		dir := t.TempDir()
		t.Chdir(dir)

		cfgPath := filepath.Join(dir, ".coveragerc")
		if err := os.WriteFile(cfgPath, []byte("[run]\nbranch = True\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		beforeSt, err := os.Lstat(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		beforeSys, ok := beforeSt.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatal("stat.Sys() is not *syscall.Stat_t")
		}

		if os.Geteuid() == 0 {
			if nobody, err := user.Lookup("nobody"); err == nil {
				t.Setenv("SUDO_USER", nobody.Username)
				t.Setenv("SUDO_UID", nobody.Uid)
				t.Setenv("SUDO_GID", nobody.Gid)
			}
		}

		if err := createPyCoverageConfig(zap.NewNop()); err != nil {
			t.Fatalf("createPyCoverageConfig on existing regular file: %v", err)
		}

		afterSt, err := os.Lstat(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if got := afterSt.Mode().Perm(); got != 0o600 {
			t.Fatalf("existing .coveragerc mode changed to %#o, want 0600 preserved", got)
		}
		afterSys, ok := afterSt.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatal("stat.Sys() is not *syscall.Stat_t")
		}
		if afterSys.Uid != beforeSys.Uid || afterSys.Gid != beforeSys.Gid {
			t.Fatalf("existing .coveragerc owner changed from %d:%d to %d:%d", beforeSys.Uid, beforeSys.Gid, afterSys.Uid, afterSys.Gid)
		}
		data, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), "branch = True") || !strings.Contains(string(data), "data_file = .coverage.keploy") {
			t.Fatalf("existing .coveragerc content was not merged as expected:\n%s", data)
		}
	})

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

		dir := t.TempDir()
		t.Chdir(dir)

		if err := createPyCoverageConfig(zap.NewNop()); err != nil {
			t.Fatalf("createPyCoverageConfig under sudo env: %v", err)
		}

		st, err := os.Lstat(filepath.Join(dir, ".coveragerc"))
		if err != nil {
			t.Fatalf("lstat .coveragerc: %v", err)
		}
		sys, ok := st.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatal("stat.Sys() is not *syscall.Stat_t")
		}
		if sys.Uid != uint32(uid64) || sys.Gid != uint32(gid64) {
			t.Fatalf(".coveragerc owner = %d:%d, want %d:%d", sys.Uid, sys.Gid, uid64, gid64)
		}
	})
}

// TestCreatePyCoverageConfig_RefusesNonRegularAndLinkedPaths verifies that
// symlinks, FIFOs, directories, and multi-link files at .coveragerc are
// refused without blocking, modifying targets, or emitting duplicate errors.
func TestCreatePyCoverageConfig_RefusesNonRegularAndLinkedPaths(t *testing.T) {
	t.Run("symlink", func(t *testing.T) {
		old := syscall.Umask(0o022)
		t.Cleanup(func() { syscall.Umask(old) })

		dir := t.TempDir()
		t.Chdir(dir)

		target := filepath.Join(t.TempDir(), "private-target")
		const sentinel = "private-target-contents\n"
		if err := os.WriteFile(target, []byte(sentinel), 0o600); err != nil {
			t.Fatal(err)
		}
		beforeSt, err := os.Lstat(target)
		if err != nil {
			t.Fatal(err)
		}
		beforeSys, ok := beforeSt.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatal("stat.Sys() is not *syscall.Stat_t")
		}

		if os.Geteuid() == 0 {
			if nobody, err := user.Lookup("nobody"); err == nil {
				t.Setenv("SUDO_USER", nobody.Username)
				t.Setenv("SUDO_UID", nobody.Uid)
				t.Setenv("SUDO_GID", nobody.Gid)
			}
		}

		if err := os.Symlink(target, filepath.Join(dir, ".coveragerc")); err != nil {
			t.Fatal(err)
		}

		core, recorded := observer.New(zap.WarnLevel)
		err = createPyCoverageConfig(zap.New(core))
		if err == nil {
			t.Fatal("createPyCoverageConfig succeeded on symlinked .coveragerc; want error")
		}
		if !errors.Is(err, errNonStandaloneCoverageRC) {
			t.Fatalf("symlink error = %v, want wrapping errNonStandaloneCoverageRC", err)
		}
		if recorded.Len() != 0 {
			t.Fatalf("createPyCoverageConfig logged %d error/warn entries on symlink; want caller to emit one clear warning", recorded.Len())
		}

		afterSt, err := os.Lstat(target)
		if err != nil {
			t.Fatalf("lstat target: %v", err)
		}
		if got := afterSt.Mode().Perm(); got != 0o600 {
			t.Fatalf("symlink target mode changed to %#o, want 0600 unchanged", got)
		}
		afterSys, ok := afterSt.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatal("stat.Sys() is not *syscall.Stat_t")
		}
		if afterSys.Uid != beforeSys.Uid || afterSys.Gid != beforeSys.Gid {
			t.Fatalf("symlink target owner changed from %d:%d to %d:%d", beforeSys.Uid, beforeSys.Gid, afterSys.Uid, afterSys.Gid)
		}
		gotData, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("read target: %v", err)
		}
		if string(gotData) != sentinel {
			t.Fatalf("symlink target contents modified: got %q, want %q", gotData, sentinel)
		}
	})

	t.Run("fifo", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)

		fifoPath := filepath.Join(dir, ".coveragerc")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}

		errCh := make(chan error, 1)
		go func() {
			errCh <- createPyCoverageConfig(zap.NewNop())
		}()

		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("createPyCoverageConfig succeeded on FIFO .coveragerc; want error")
			}
			if !errors.Is(err, errNonStandaloneCoverageRC) {
				t.Fatalf("FIFO error = %v, want wrapping errNonStandaloneCoverageRC", err)
			}
		case <-time.After(time.Second):
			t.Fatal("createPyCoverageConfig blocked >1s on FIFO .coveragerc")
		}
	})

	t.Run("directory", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)

		if err := os.Mkdir(filepath.Join(dir, ".coveragerc"), 0o700); err != nil {
			t.Fatal(err)
		}
		err := createPyCoverageConfig(zap.NewNop())
		if err == nil {
			t.Fatal("createPyCoverageConfig succeeded on directory .coveragerc; want error")
		}
		if !errors.Is(err, errNonStandaloneCoverageRC) {
			t.Fatalf("directory error = %v, want wrapping errNonStandaloneCoverageRC", err)
		}
	})

	t.Run("hardlink", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)

		peer := filepath.Join(dir, "private-peer")
		const sentinel = "peer-contents-must-not-change\n"
		if err := os.WriteFile(peer, []byte(sentinel), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(peer, filepath.Join(dir, ".coveragerc")); err != nil {
			t.Fatalf("link: %v", err)
		}

		err := createPyCoverageConfig(zap.NewNop())
		if err == nil {
			t.Fatal("createPyCoverageConfig succeeded on hardlinked .coveragerc; want error")
		}
		if !errors.Is(err, errNonStandaloneCoverageRC) {
			t.Fatalf("hardlink error = %v, want wrapping errNonStandaloneCoverageRC", err)
		}

		gotData, err := os.ReadFile(peer)
		if err != nil {
			t.Fatalf("read peer: %v", err)
		}
		if string(gotData) != sentinel {
			t.Fatalf("hardlink peer contents modified: got %q, want %q", gotData, sentinel)
		}
		st, err := os.Lstat(peer)
		if err != nil {
			t.Fatalf("lstat peer: %v", err)
		}
		if got := st.Mode().Perm(); got != 0o600 {
			t.Fatalf("hardlink peer mode changed to %#o, want 0600", got)
		}
	})
}

// TestCreatePyCoverageConfig_SingleDescriptorAndSizeLimit verifies that
// createPyCoverageConfig reads and writes through the originally opened file
// descriptor even if the path is replaced after open, truncates stale trailing
// bytes on shrinking merges without NUL prefixes, and refuses files over 1 MiB.
func TestCreatePyCoverageConfig_SingleDescriptorAndSizeLimit(t *testing.T) {
	t.Run("writes_opened_descriptor_after_path_swap", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)

		const initial = "[run]\nbranch = True\nsigterm = false_placeholder_long_value\nconcurrency = multiprocessing, thread, gevent, eventlet\nparallel = false_placeholder_long_value\ndata_file = .coverage.very_long_custom_filename_placeholder_1234567890\n"
		cfgPath := filepath.Join(dir, ".coveragerc")
		if err := os.WriteFile(cfgPath, []byte(initial), 0o644); err != nil {
			t.Fatal(err)
		}

		sentinelPath := filepath.Join(t.TempDir(), "sentinel-0600")
		const sentinelBody = "sentinel-unchanged-body\n"
		if err := os.WriteFile(sentinelPath, []byte(sentinelBody), 0o600); err != nil {
			t.Fatal(err)
		}
		beforeSt, err := os.Lstat(sentinelPath)
		if err != nil {
			t.Fatal(err)
		}
		beforeSys, ok := beforeSt.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatal("stat.Sys() is not *syscall.Stat_t")
		}

		movedPath := filepath.Join(dir, ".coveragerc.opened")
		var swapErr error
		prevHook := afterVerifyPyCoverageHook
		t.Cleanup(func() { afterVerifyPyCoverageHook = prevHook })
		afterVerifyPyCoverageHook = func() {
			if err := os.Rename(cfgPath, movedPath); err != nil {
				swapErr = err
				return
			}
			swapErr = os.Symlink(sentinelPath, cfgPath)
		}

		if err := createPyCoverageConfig(zap.NewNop()); err != nil {
			t.Fatalf("createPyCoverageConfig: %v", err)
		}
		if swapErr != nil {
			t.Fatalf("path swap hook failed: %v", swapErr)
		}

		// Sentinel target must remain byte-identical with mode and owner intact.
		gotSentinel, err := os.ReadFile(sentinelPath)
		if err != nil {
			t.Fatalf("read sentinel: %v", err)
		}
		if string(gotSentinel) != sentinelBody {
			t.Fatalf("sentinel modified: got %q, want %q", gotSentinel, sentinelBody)
		}
		afterSt, err := os.Lstat(sentinelPath)
		if err != nil {
			t.Fatalf("lstat sentinel: %v", err)
		}
		if got := afterSt.Mode().Perm(); got != 0o600 {
			t.Fatalf("sentinel mode changed to %#o, want 0600", got)
		}
		afterSys, ok := afterSt.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatal("stat.Sys() is not *syscall.Stat_t")
		}
		if afterSys.Uid != beforeSys.Uid || afterSys.Gid != beforeSys.Gid {
			t.Fatalf("sentinel owner changed from %d:%d to %d:%d", beforeSys.Uid, beforeSys.Gid, afterSys.Uid, afterSys.Gid)
		}

		// Merged output must land in the originally opened inode with exact
		// content (no trailing stale bytes and no leading NUL bytes).
		want := mergeCoverageConfig(initial, zap.NewNop())
		gotOpened, err := os.ReadFile(movedPath)
		if err != nil {
			t.Fatalf("read moved opened file: %v", err)
		}
		if string(gotOpened) != want {
			t.Fatalf("opened inode content mismatch:\ngot:  %q\nwant: %q", string(gotOpened), want)
		}
	})

	t.Run("shrinking_merge_truncates_old_tail_bytes", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)

		const initial = "[run]\nsigterm = false_with_long_padding_0123456789\nconcurrency = multiprocessing, thread, gevent, eventlet, greenlet\nparallel = false_with_long_padding_0123456789\ndata_file = .coverage.very_long_original_name_0123456789\n"
		cfgPath := filepath.Join(dir, ".coveragerc")
		if err := os.WriteFile(cfgPath, []byte(initial), 0o644); err != nil {
			t.Fatal(err)
		}

		if err := createPyCoverageConfig(zap.NewNop()); err != nil {
			t.Fatalf("createPyCoverageConfig: %v", err)
		}

		want := mergeCoverageConfig(initial, zap.NewNop())
		if len(want) >= len(initial) {
			t.Fatalf("test setup expected shrinking merge: len(want)=%d >= len(initial)=%d", len(want), len(initial))
		}
		got, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatalf("read .coveragerc: %v", err)
		}
		if string(got) != want {
			t.Fatalf("shrinking merge content mismatch:\ngot:  %q\nwant: %q", string(got), want)
		}
	})

	t.Run("refuses_oversized_file_without_modifying_it", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)

		oversized := bytes.Repeat([]byte("a"), (1<<20)+1)
		cfgPath := filepath.Join(dir, ".coveragerc")
		if err := os.WriteFile(cfgPath, oversized, 0o644); err != nil {
			t.Fatal(err)
		}

		err := createPyCoverageConfig(zap.NewNop())
		if err == nil {
			t.Fatal("createPyCoverageConfig succeeded on oversized .coveragerc; want error")
		}
		if !strings.Contains(err.Error(), ".coveragerc exceeds 1048576 bytes") {
			t.Fatalf("oversized error = %v, want substring %q", err, ".coveragerc exceeds 1048576 bytes")
		}
		got, readErr := os.ReadFile(cfgPath)
		if readErr != nil {
			t.Fatalf("read oversized .coveragerc: %v", readErr)
		}
		if !bytes.Equal(got, oversized) {
			t.Fatalf("oversized .coveragerc was modified (len=%d, want %d)", len(got), len(oversized))
		}
	})
}
