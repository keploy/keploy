//go:build !windows

package main

import (
	"bytes"
	"math"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"go.keploy.io/server/v3/utils"
)

// TestStartPreservesInheritedUmask verifies that a freshly started keploy
// process preserves the inherited process umask rather than zeroing it to 0.
func TestStartPreservesInheritedUmask(t *testing.T) {
	if code := runCLI(t, "--help"); code != 0 {
		t.Skipf("keploy --help exited %d; CLI startup is unusable in this environment", code)
	}

	old := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(old) })

	outDir := t.TempDir()
	tmp := t.TempDir()
	cmd := exec.Command(os.Args[0])
	cmd.Args = []string{"keploy", "config", "--generate", "--disable-tele", "--path", outDir}
	cmd.Env = append(os.Environ(), subprocessEnv+"=1", "TMPDIR="+tmp, "HOME="+tmp, "SUDO_UID=")
	cmd.Dir = outDir
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("keploy config --generate failed: %v\n%s", err, out.String())
	}

	cfgPath := filepath.Join(outDir, "keploy.yml")
	st, err := os.Lstat(cfgPath)
	if err != nil {
		t.Fatalf("lstat %s: %v", cfgPath, err)
	}
	if got := st.Mode().Perm(); got != 0o600 {
		t.Fatalf("keploy.yml mode under inherited umask 0077 = %#o, want 0600 (process umask was cleared)", got)
	}
}

// TestStartProfileFilesArePrivateUnderZeroUmask verifies that CPU_PROFILE and
// HEAP_PROFILE files are created with mode 0600 even when the caller invokes
// keploy with umask 0, and hand ownership back to SUDO_USER under sudo.
func TestStartProfileFilesArePrivateUnderZeroUmask(t *testing.T) {
	if code := runCLI(t, "--help"); code != 0 {
		t.Skipf("keploy --help exited %d; CLI startup is unusable in this environment", code)
	}

	old := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(old) })

	dir := t.TempDir()
	tmp := t.TempDir()
	cpuPath := filepath.Join(dir, "cpu.prof")
	heapPath := filepath.Join(dir, "heap.prof")

	cmd := exec.Command(os.Args[0])
	cmd.Args = []string{"keploy", "--help"}
	cmd.Env = append(os.Environ(),
		subprocessEnv+"=1",
		"TMPDIR="+tmp,
		"HOME="+tmp,
		"SUDO_USER=",
		"SUDO_UID=",
		"SUDO_GID=",
		"CPU_PROFILE="+cpuPath,
		"HEAP_PROFILE="+heapPath,
	)
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("keploy --help with profiles failed: %v\n%s", err, out.String())
	}

	for name, p := range map[string]string{"CPU_PROFILE": cpuPath, "HEAP_PROFILE": heapPath} {
		st, err := os.Lstat(p)
		if err != nil {
			t.Fatalf("lstat %s (%s): %v", name, p, err)
		}
		if got := st.Mode().Perm(); got != 0o600 {
			t.Fatalf("%s mode under umask 0 = %#o, want 0600", name, got)
		}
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

		sudoDir := t.TempDir()
		sudoTmp := t.TempDir()
		sudoCPU := filepath.Join(sudoDir, "cpu.prof")
		sudoHeap := filepath.Join(sudoDir, "heap.prof")
		// Pre-create heap.prof owned by root so only the newly created cpu.prof
		// receives SUDO_USER ownership handback.
		if err := os.WriteFile(sudoHeap, []byte("preexisting"), 0o600); err != nil {
			t.Fatalf("precreate %s: %v", sudoHeap, err)
		}

		scmd := exec.Command(os.Args[0])
		scmd.Args = []string{"keploy", "--help"}
		scmd.Env = append(os.Environ(),
			subprocessEnv+"=1",
			"TMPDIR="+sudoTmp,
			"HOME="+sudoTmp,
			"SUDO_USER="+nobody.Username,
			"SUDO_UID="+nobody.Uid,
			"SUDO_GID="+nobody.Gid,
			"CPU_PROFILE="+sudoCPU,
			"HEAP_PROFILE="+sudoHeap,
		)
		scmd.Dir = sudoDir
		var sout bytes.Buffer
		scmd.Stdout, scmd.Stderr = &sout, &sout
		if err := scmd.Run(); err != nil {
			t.Fatalf("keploy --help with profiles under sudo env failed: %v\n%s", err, sout.String())
		}
		// Newly created CPU_PROFILE must be handed back to SUDO_USER.
		cpuSt, err := os.Lstat(sudoCPU)
		if err != nil {
			t.Fatalf("lstat CPU_PROFILE (%s): %v", sudoCPU, err)
		}
		if got := cpuSt.Mode().Perm(); got != 0o600 {
			t.Fatalf("CPU_PROFILE mode = %#o, want 0600", got)
		}
		cpuSys, ok := cpuSt.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatal("stat.Sys() is not *syscall.Stat_t")
		}
		if cpuSys.Uid != uint32(uid64) || cpuSys.Gid != uint32(gid64) {
			t.Fatalf("CPU_PROFILE owner = %d:%d, want %d:%d", cpuSys.Uid, cpuSys.Gid, uid64, gid64)
		}
		// Pre-existing HEAP_PROFILE must retain its original root ownership.
		heapSt, err := os.Lstat(sudoHeap)
		if err != nil {
			t.Fatalf("lstat HEAP_PROFILE (%s): %v", sudoHeap, err)
		}
		if got := heapSt.Mode().Perm(); got != 0o600 {
			t.Fatalf("HEAP_PROFILE mode = %#o, want 0600", got)
		}
		heapSys, ok := heapSt.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatal("stat.Sys() is not *syscall.Stat_t")
		}
		if heapSys.Uid != 0 || heapSys.Gid != 0 {
			t.Fatalf("pre-existing HEAP_PROFILE owner changed to %d:%d, want 0:0 preserved", heapSys.Uid, heapSys.Gid)
		}
	})

	t.Run("container_sudo_uid_without_sudo_user", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("requires root to verify container SUDO_UID/SUDO_GID profile lifecycle")
		}
		nobody, err := user.Lookup("nobody")
		if err != nil {
			t.Skipf("user nobody not found: %v", err)
		}
		uid64, err := strconv.ParseUint(nobody.Uid, 10, 32)
		if err != nil {
			t.Fatalf("parse nobody uid %q: %v", nobody.Uid, err)
		}
		gid64, err := strconv.ParseUint(nobody.Gid, 10, 32)
		if err != nil {
			t.Fatalf("parse nobody gid %q: %v", nobody.Gid, err)
		}
		otherUID := uint64(1)
		if uid64 == otherUID {
			otherUID = 2
		}
		otherUIDStr := strconv.FormatUint(otherUID, 10)

		profDir := t.TempDir()
		cpuFile := filepath.Join(profDir, "docker-cpu.prof")
		heapFile := filepath.Join(profDir, "docker-heap.prof")

		runAgent := func(sudoUID, sudoGID string) {
			t.Helper()
			subTmp := t.TempDir()
			scmd := exec.Command(os.Args[0])
			scmd.Args = []string{"keploy", "--help"}
			scmd.Env = append(os.Environ(),
				subprocessEnv+"=1",
				"TMPDIR="+subTmp,
				"HOME="+subTmp,
				"SUDO_USER=",
				"SUDO_UID="+sudoUID,
				"SUDO_GID="+sudoGID,
				"CPU_PROFILE="+cpuFile,
				"HEAP_PROFILE="+heapFile,
			)
			scmd.Dir = profDir
			var sout bytes.Buffer
			scmd.Stdout, scmd.Stderr = &sout, &sout
			if err := scmd.Run(); err != nil {
				t.Fatalf("keploy --help subprocess (SUDO_UID=%q SUDO_GID=%q) failed: %v\n%s", sudoUID, sudoGID, err, sout.String())
			}
		}

		// Run 1: container receives only SUDO_UID and SUDO_GID (no SUDO_USER).
		// Both newly created profiles must be 0600 owned by nobody:nobody.
		runAgent(nobody.Uid, nobody.Gid)
		for name, p := range map[string]string{"CPU_PROFILE": cpuFile, "HEAP_PROFILE": heapFile} {
			st, err := os.Lstat(p)
			if err != nil {
				t.Fatalf("run1 lstat %s (%s): %v", name, p, err)
			}
			if got := st.Mode().Perm(); got != 0o600 {
				t.Fatalf("run1 %s mode = %#o, want 0600", name, got)
			}
			sys, ok := st.Sys().(*syscall.Stat_t)
			if !ok {
				t.Fatal("stat.Sys() is not *syscall.Stat_t")
			}
			if sys.Uid != uint32(uid64) || sys.Gid != uint32(gid64) {
				t.Fatalf("run1 %s owner = %d:%d, want %d:%d", name, sys.Uid, sys.Gid, uid64, gid64)
			}
		}

		// Run 2: reopening existing caller-owned 0600 files must pass
		// verifyExistingProfileFile, truncate/overwrite them, and preserve 0600 + owner.
		const sentinel = "preexisting-caller-profile-sentinel\n"
		for _, p := range []string{cpuFile, heapFile} {
			if err := os.WriteFile(p, []byte(sentinel), 0o600); err != nil {
				t.Fatalf("seed %s: %v", p, err)
			}
			if err := os.Chown(p, int(uid64), int(gid64)); err != nil {
				t.Fatalf("chown %s: %v", p, err)
			}
		}
		runAgent(nobody.Uid, nobody.Gid)
		for name, p := range map[string]string{"CPU_PROFILE": cpuFile, "HEAP_PROFILE": heapFile} {
			got, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("run2 read %s: %v", name, err)
			}
			if string(got) == sentinel {
				t.Fatalf("run2 did not reopen/overwrite caller-owned %s", name)
			}
			st, err := os.Lstat(p)
			if err != nil {
				t.Fatalf("run2 lstat %s: %v", name, err)
			}
			if gotPerm := st.Mode().Perm(); gotPerm != 0o600 {
				t.Fatalf("run2 %s mode = %#o, want 0600", name, gotPerm)
			}
			sys, ok := st.Sys().(*syscall.Stat_t)
			if !ok {
				t.Fatal("stat.Sys() is not *syscall.Stat_t")
			}
			if sys.Uid != uint32(uid64) || sys.Gid != uint32(gid64) {
				t.Fatalf("run2 %s owner = %d:%d, want %d:%d", name, sys.Uid, sys.Gid, uid64, gid64)
			}
		}

		// Run 3: a different non-root SUDO_UID must still be refused from
		// overwriting nobody's profile files.
		for _, p := range []string{cpuFile, heapFile} {
			if err := os.WriteFile(p, []byte(sentinel), 0o600); err != nil {
				t.Fatalf("re-seed %s: %v", p, err)
			}
			if err := os.Chown(p, int(uid64), int(gid64)); err != nil {
				t.Fatalf("re-chown %s: %v", p, err)
			}
		}
		runAgent(otherUIDStr, otherUIDStr)
		for name, p := range map[string]string{"CPU_PROFILE": cpuFile, "HEAP_PROFILE": heapFile} {
			got, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("run3 read %s: %v", name, err)
			}
			if string(got) != sentinel {
				t.Fatalf("run3 overwrote foreign %s under mismatched SUDO_UID=%s", name, otherUIDStr)
			}
		}
	})

	t.Run("refuses_links_and_fifo", func(t *testing.T) {
		const wantBody = "profile-sentinel-content\n"
		testDir := t.TempDir()
		sentinel := filepath.Join(testDir, "sentinel")
		if err := os.WriteFile(sentinel, []byte(wantBody), 0o600); err != nil {
			t.Fatalf("write sentinel: %v", err)
		}

		sym := filepath.Join(testDir, "sym.prof")
		if err := os.Symlink(sentinel, sym); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if f, err := utils.OpenProfileFile(nil, sym); err == nil {
			_ = f.Close()
			t.Fatal("OpenProfileFile succeeded on symlink, want refusal")
		}

		hard := filepath.Join(testDir, "hard.prof")
		if err := os.Link(sentinel, hard); err != nil {
			t.Fatalf("hardlink: %v", err)
		}
		if f, err := utils.OpenProfileFile(nil, hard); err == nil {
			_ = f.Close()
			t.Fatal("OpenProfileFile succeeded on hardlink, want refusal")
		}
		if got, err := os.ReadFile(sentinel); err != nil || string(got) != wantBody {
			t.Fatalf("sentinel content = %q (err=%v), want unchanged %q", got, err, wantBody)
		}

		fifoPath := filepath.Join(testDir, "pipe.prof")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		errCh := make(chan error, 1)
		go func() {
			f, err := utils.OpenProfileFile(nil, fifoPath)
			if err == nil {
				_ = f.Close()
			}
			errCh <- err
		}()
		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("OpenProfileFile succeeded on FIFO with no reader, want refusal")
			}
		case <-time.After(1 * time.Second):
			t.Fatal("OpenProfileFile blocked for >1s on FIFO with no reader (missing O_NONBLOCK)")
		}

		// Reusing an existing own profile file must truncate it and tighten
		// overly permissive mode bits to 0600 on the open descriptor.
		loosePath := filepath.Join(testDir, "loose.prof")
		if err := os.WriteFile(loosePath, []byte(wantBody), 0o666); err != nil {
			t.Fatalf("write loose profile: %v", err)
		}
		if err := os.Chmod(loosePath, 0o666); err != nil {
			t.Fatalf("chmod loose profile: %v", err)
		}
		f, err := utils.OpenProfileFile(nil, loosePath)
		if err != nil {
			t.Fatalf("OpenProfileFile on own 0666 file failed: %v", err)
		}
		_ = f.Close()
		st, err := os.Lstat(loosePath)
		if err != nil {
			t.Fatalf("lstat loose profile: %v", err)
		}
		if got := st.Mode().Perm(); got != 0o600 {
			t.Fatalf("reused own profile mode = %#o, want tightened 0600", got)
		}
		if st.Size() != 0 {
			t.Fatalf("reused own profile size = %d, want 0 (truncated)", st.Size())
		}
	})

	t.Run("refuses_foreign_file_in_sticky_dir_and_links", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("requires root to verify foreign-owner and SUDO_UID profile handling")
		}
		nobody, err := user.Lookup("nobody")
		if err != nil {
			t.Skipf("user 'nobody' not found: %v", err)
		}
		uid64, err := strconv.ParseUint(nobody.Uid, 10, 32)
		if err != nil {
			t.Fatalf("parse nobody uid %q: %v", nobody.Uid, err)
		}
		gid64, err := strconv.ParseUint(nobody.Gid, 10, 32)
		if err != nil {
			t.Fatalf("parse nobody gid %q: %v", nobody.Gid, err)
		}
		// Pick a non-zero UID distinct from nobody to exercise SUDO_UID mismatch.
		otherUID := uint64(1)
		if uid64 == otherUID {
			otherUID = 2
		}
		otherUIDStr := strconv.FormatUint(otherUID, 10)

		stickyDir := t.TempDir()
		if err := os.Chmod(stickyDir, os.ModeSticky|0o777); err != nil {
			t.Fatalf("chmod sticky dir: %v", err)
		}
		foreignPath := filepath.Join(stickyDir, "foreign.prof")
		const wantBody = "foreign-profile-sentinel\n"
		if err := os.WriteFile(foreignPath, []byte(wantBody), 0o666); err != nil {
			t.Fatalf("write foreign file: %v", err)
		}
		if err := os.Chmod(foreignPath, 0o666); err != nil {
			t.Fatalf("chmod foreign file: %v", err)
		}
		if err := os.Chown(foreignPath, int(uid64), int(gid64)); err != nil {
			t.Fatalf("chown foreign file: %v", err)
		}

		nonSticky := t.TempDir()
		foreignNonSticky := filepath.Join(nonSticky, "foreign-nonsticky.prof")
		foreignNonStickyHeap := filepath.Join(nonSticky, "foreign-nonsticky-heap.prof")
		for _, p := range []string{foreignNonSticky, foreignNonStickyHeap} {
			if err := os.WriteFile(p, []byte(wantBody), 0o666); err != nil {
				t.Fatalf("write foreign non-sticky %s: %v", p, err)
			}
			if err := os.Chmod(p, 0o666); err != nil {
				t.Fatalf("chmod foreign non-sticky %s: %v", p, err)
			}
			if err := os.Chown(p, int(uid64), int(gid64)); err != nil {
				t.Fatalf("chown foreign non-sticky %s: %v", p, err)
			}
		}

		// Refuse foreign-owned files both with SUDO_UID cleared and with SUDO_UID
		// set to a different non-root user.
		for _, sudoVal := range []string{"", otherUIDStr} {
			t.Setenv("SUDO_UID", sudoVal)
			for _, p := range []string{foreignPath, foreignNonSticky} {
				if f, err := utils.OpenProfileFile(nil, p); err == nil {
					_ = f.Close()
					t.Fatalf("OpenProfileFile(%s) succeeded with SUDO_UID=%q, want refusal", p, sudoVal)
				}
				if got, err := os.ReadFile(p); err != nil || string(got) != wantBody {
					t.Fatalf("foreign file %s content = %q (err=%v), want unchanged %q", p, got, err, wantBody)
				}
				st, err := os.Lstat(p)
				if err != nil {
					t.Fatalf("lstat foreign file %s: %v", p, err)
				}
				if st.Mode().Perm() != 0o666 {
					t.Fatalf("foreign file %s mode = %#o, want unchanged 0666", p, st.Mode().Perm())
				}
			}
		}

		// Drive refusals through the real CPU_PROFILE and HEAP_PROFILE startup
		// wiring under sudo with a mismatched SUDO_UID: both foreign 0666 files
		// and symlinks to sentinels must remain untouched.
		runSubprocess := func(cpuTarget, heapTarget string) {
			t.Helper()
			subTmp := t.TempDir()
			scmd := exec.Command(os.Args[0])
			scmd.Args = []string{"keploy", "--help"}
			scmd.Env = append(os.Environ(),
				subprocessEnv+"=1",
				"TMPDIR="+subTmp,
				"HOME="+subTmp,
				"SUDO_USER=other",
				"SUDO_UID="+otherUIDStr,
				"SUDO_GID="+otherUIDStr,
				"CPU_PROFILE="+cpuTarget,
				"HEAP_PROFILE="+heapTarget,
			)
			scmd.Dir = nonSticky
			var sout bytes.Buffer
			scmd.Stdout, scmd.Stderr = &sout, &sout
			if err := scmd.Run(); err != nil {
				t.Fatalf("keploy --help subprocess failed: %v\n%s", err, sout.String())
			}
		}
		runSubprocess(foreignNonSticky, foreignNonStickyHeap)
		for _, p := range []string{foreignNonSticky, foreignNonStickyHeap} {
			if got, err := os.ReadFile(p); err != nil || string(got) != wantBody {
				t.Fatalf("subprocess modified foreign file %s: got %q (err=%v), want %q", p, got, err, wantBody)
			}
		}

		cpuSentinel := filepath.Join(nonSticky, "cpu-sentinel")
		heapSentinel := filepath.Join(nonSticky, "heap-sentinel")
		for _, s := range []string{cpuSentinel, heapSentinel} {
			if err := os.WriteFile(s, []byte(wantBody), 0o600); err != nil {
				t.Fatalf("write sentinel %s: %v", s, err)
			}
		}
		cpuLink := filepath.Join(nonSticky, "cpu-link.prof")
		heapLink := filepath.Join(nonSticky, "heap-link.prof")
		if err := os.Symlink(cpuSentinel, cpuLink); err != nil {
			t.Fatalf("symlink cpu: %v", err)
		}
		if err := os.Symlink(heapSentinel, heapLink); err != nil {
			t.Fatalf("symlink heap: %v", err)
		}
		runSubprocess(cpuLink, heapLink)
		for _, s := range []string{cpuSentinel, heapSentinel} {
			if got, err := os.ReadFile(s); err != nil || string(got) != wantBody {
				t.Fatalf("subprocess followed profile symlink %s: got %q (err=%v), want %q", s, got, err, wantBody)
			}
		}

		// When SUDO_UID matches the file owner, reopening a single-link regular
		// file succeeds in both non-sticky and sticky directories, truncates it,
		// and tightens overly permissive mode bits to 0600.
		t.Setenv("SUDO_UID", nobody.Uid)
		for _, p := range []string{foreignPath, foreignNonSticky} {
			f, err := utils.OpenProfileFile(nil, p)
			if err != nil {
				t.Fatalf("OpenProfileFile(%s) with matching SUDO_UID=%s failed: %v", p, nobody.Uid, err)
			}
			_ = f.Close()
			st, err := os.Lstat(p)
			if err != nil {
				t.Fatalf("lstat %s: %v", p, err)
			}
			if st.Size() != 0 {
				t.Fatalf("reopened profile %s size = %d, want 0 (truncated)", p, st.Size())
			}
			if got := st.Mode().Perm(); got != 0o600 {
				t.Fatalf("reopened profile %s mode = %#o, want tightened 0600", p, got)
			}
		}
	})
}
