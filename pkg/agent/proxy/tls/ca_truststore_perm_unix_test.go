//go:build !windows

package tls

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.uber.org/zap"
)

// TestGenerateTrustStore_NeverWorldWritableUnderZeroUmask verifies that even
// under a worst-case process umask of 0, generateTrustStore stages the JKS via
// a private 0600 temp file, chmods it to 0644 on the open descriptor, and
// atomically renames it into place so neither the target nor any temp file ever
// carries group/other write bits.
func TestGenerateTrustStore_NeverWorldWritableUnderZeroUmask(t *testing.T) {
	old := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(old) })

	dir := t.TempDir()
	// Control: confirm os.Create produces 0666 under umask 0 so this test
	// would catch a regression back to os.Create(jksPath).
	control := filepath.Join(dir, "control")
	cf, err := os.Create(control)
	if err != nil {
		t.Fatalf("create control file: %v", err)
	}
	_ = cf.Close()
	if st, err := os.Lstat(control); err != nil {
		t.Fatalf("lstat control: %v", err)
	} else if st.Mode().Perm() != 0o666 {
		t.Fatalf("control: os.Create under umask 0 gave %#o, want 0666", st.Mode().Perm())
	}
	_ = os.Remove(control)

	bundlePath := filepath.Join(dir, "bundle.pem")
	if err := os.WriteFile(bundlePath, testCACertPEM(), 0o644); err != nil {
		t.Fatalf("write bundle: %v", err)
	}
	outDir := filepath.Join(dir, "out")
	if err := os.Mkdir(outDir, 0o755); err != nil {
		t.Fatalf("mkdir outDir: %v", err)
	}
	jksPath := filepath.Join(outDir, "truststore.jks")

	dirWatch := newTrustStoreDirWatch(t, outDir)

	var (
		curIter    int
		stages     []string
		stagedPath string
	)
	checkNoWorldWritable := func(stage string) {
		entries, err := os.ReadDir(outDir)
		if err != nil {
			t.Fatalf("iteration %d stage %s: readdir outDir: %v", curIter, stage, err)
		}
		for _, e := range entries {
			st, err := os.Lstat(filepath.Join(outDir, e.Name()))
			if err != nil {
				t.Fatalf("iteration %d stage %s: lstat %s: %v", curIter, stage, e.Name(), err)
			}
			if perm := st.Mode().Perm(); perm&0o022 != 0 {
				t.Fatalf("iteration %d stage %s: observed group/world-writable file %s=%#o under umask 0", curIter, stage, e.Name(), perm)
			}
		}
	}

	prevHook := trustStoreStageHook
	t.Cleanup(func() { trustStoreStageHook = prevHook })
	trustStoreStageHook = func(stage, path string) {
		stages = append(stages, stage)
		st, err := os.Lstat(path)
		if err != nil {
			t.Fatalf("iteration %d stage %s: lstat %s: %v", curIter, stage, path, err)
		}
		perm := st.Mode().Perm()
		if perm&0o022 != 0 {
			t.Fatalf("iteration %d stage %s: observed group/world-writable file %s=%#o under umask 0", curIter, stage, filepath.Base(path), perm)
		}
		switch stage {
		case "created":
			if path == jksPath || filepath.Dir(path) != outDir {
				t.Fatalf("iteration %d stage created: path=%q, want temp file inside %q distinct from %q", curIter, path, outDir, jksPath)
			}
			if perm != 0o600 {
				t.Fatalf("iteration %d stage created: staging mode = %#o, want 0600", curIter, perm)
			}
			stagedPath = path
		case "stored":
			if path != stagedPath {
				t.Fatalf("iteration %d stage stored: path=%q, want %q", curIter, path, stagedPath)
			}
			if perm != 0o600 {
				t.Fatalf("iteration %d stage stored: staging mode = %#o, want 0600", curIter, perm)
			}
		case "chmod":
			if path != stagedPath {
				t.Fatalf("iteration %d stage chmod: path=%q, want %q", curIter, path, stagedPath)
			}
			if perm != 0o644 {
				t.Fatalf("iteration %d stage chmod: mode = %#o, want 0644", curIter, perm)
			}
		case "renamed":
			if path != jksPath {
				t.Fatalf("iteration %d stage renamed: path=%q, want %q", curIter, path, jksPath)
			}
			if perm != 0o644 {
				t.Fatalf("iteration %d stage renamed: mode = %#o, want 0644", curIter, perm)
			}
			if _, err := os.Lstat(stagedPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("iteration %d stage renamed: staging file %q still exists (err=%v)", curIter, stagedPath, err)
			}
		default:
			t.Fatalf("iteration %d: unexpected trustStoreStageHook stage %q", curIter, stage)
		}
		checkNoWorldWritable(stage)
	}

	wantStages := []string{"created", "stored", "chmod", "renamed"}
	for i := 0; i < 30; i++ {
		curIter = i
		stages = stages[:0]
		stagedPath = ""
		if i%2 == 0 {
			_ = os.Remove(jksPath)
		}
		dirWatch.clear(t)
		if err := generateTrustStore(bundlePath, jksPath, testCADER()); err != nil {
			t.Fatalf("generateTrustStore iteration %d: %v", i, err)
		}
		if len(stages) != len(wantStages) {
			t.Fatalf("iteration %d: stages=%v, want %v", i, stages, wantStages)
		}
		for idx, want := range wantStages {
			if stages[idx] != want {
				t.Fatalf("iteration %d: stages=%v, want %v", i, stages, wantStages)
			}
		}
		dirWatch.drainAndAssert(t, i, filepath.Base(jksPath))
	}

	st, err := os.Lstat(jksPath)
	if err != nil {
		t.Fatalf("lstat final jks: %v", err)
	}
	if got := st.Mode().Perm(); got != 0o644 {
		t.Fatalf("final truststore mode = %#o, want 0644", got)
	}

	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatalf("readdir outDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "truststore.jks" {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("unexpected files left in output dir: %v", names)
	}
}

// TestGenerateTrustStore_AtomicOverwriteAndErrorCleanup verifies that
// generateTrustStore replaces a pre-existing symlink without following it, and
// leaves neither a partial JKS nor staging temp files behind on errors.
func TestGenerateTrustStore_AtomicOverwriteAndErrorCleanup(t *testing.T) {
	old := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(old) })

	dir := t.TempDir()
	bundlePath := filepath.Join(dir, "bundle.pem")
	if err := os.WriteFile(bundlePath, testCACertPEM(), 0o644); err != nil {
		t.Fatalf("write bundle: %v", err)
	}

	t.Run("replaces symlink without modifying target", func(t *testing.T) {
		sub := filepath.Join(dir, "symlink-case")
		if err := os.Mkdir(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(dir, "target.txt")
		const sentinel = "do-not-overwrite"
		if err := os.WriteFile(target, []byte(sentinel), 0o600); err != nil {
			t.Fatal(err)
		}
		jksPath := filepath.Join(sub, "truststore.jks")
		if err := os.Symlink(target, jksPath); err != nil {
			t.Fatal(err)
		}
		if err := generateTrustStore(bundlePath, jksPath, testCADER()); err != nil {
			t.Fatalf("generateTrustStore over symlink: %v", err)
		}
		gotTarget, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("read target: %v", err)
		}
		if string(gotTarget) != sentinel {
			t.Fatalf("symlink target was modified: got %q, want %q", gotTarget, sentinel)
		}
		st, err := os.Lstat(jksPath)
		if err != nil {
			t.Fatalf("lstat jksPath: %v", err)
		}
		if st.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("jksPath is still a symlink after atomic rename")
		}
		if st.Mode().Perm() != 0o644 {
			t.Fatalf("jksPath mode = %#o, want 0644", st.Mode().Perm())
		}
	})

	t.Run("empty PEM leaves no jks or temp file", func(t *testing.T) {
		sub := filepath.Join(dir, "empty-pem")
		if err := os.Mkdir(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		emptyPEM := filepath.Join(dir, "empty.pem")
		if err := os.WriteFile(emptyPEM, []byte("not a cert"), 0o644); err != nil {
			t.Fatal(err)
		}
		jksPath := filepath.Join(sub, "truststore.jks")
		if err := generateTrustStore(emptyPEM, jksPath, nil); err == nil {
			t.Fatal("expected error for empty PEM, got nil")
		}
		entries, err := os.ReadDir(sub)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected empty dir after error, found %d entries", len(entries))
		}
	})

	t.Run("rename failure cleans up staging temp file", func(t *testing.T) {
		sub := filepath.Join(dir, "rename-fail")
		if err := os.Mkdir(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		// Place a non-empty directory at jksPath so os.Rename fails after
		// CreateTemp, ks.Store, Chmod, and Close all succeed.
		jksDir := filepath.Join(sub, "truststore.jks")
		if err := os.Mkdir(jksDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(jksDir, "blocker"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := generateTrustStore(bundlePath, jksDir, testCADER()); err == nil {
			t.Fatal("expected rename error when destination is a non-empty directory")
		}
		entries, err := os.ReadDir(sub)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "truststore.jks" {
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Fatalf("staging temp file leaked after rename error: %v", names)
		}
	})
}

// TestSetupCaCertEnv_NeverExposesWritableTrustStoreUnderZeroUmask checks both
// that newRunTrustDir starts owner-only (0700) until publish() and that
// SetupCaCertEnv never exposes any group/world-writable file under umask 0.
func TestSetupCaCertEnv_NeverExposesWritableTrustStoreUnderZeroUmask(t *testing.T) {
	old := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(old) })

	isolateCertEnv(t)
	tmp := useTempDir(t)
	withSystemSearch(t, nil, nil)
	t.Setenv(EnvJavaToolOptions, "")

	// Verify runTrustDir starts 0700 until publish() is called.
	r, err := newRunTrustDir()
	if err != nil {
		t.Fatalf("newRunTrustDir: %v", err)
	}
	if st, err := os.Lstat(r.dir); err != nil {
		_ = r.remove()
		t.Fatalf("lstat newRunTrustDir: %v", err)
	} else if got := st.Mode().Perm(); got != 0o700 {
		_ = r.remove()
		t.Fatalf("newRunTrustDir initial mode = %#o, want 0700 before publish", got)
	}
	if err := r.publish(); err != nil {
		_ = r.remove()
		t.Fatalf("publish: %v", err)
	}
	if st, err := os.Lstat(r.dir); err != nil {
		_ = r.remove()
		t.Fatalf("lstat published dir: %v", err)
	} else if got := st.Mode().Perm(); got != 0o755 {
		_ = r.remove()
		t.Fatalf("published dir mode = %#o, want 0755", got)
	}
	if err := r.remove(); err != nil {
		t.Fatalf("remove runTrustDir: %v", err)
	}

	var (
		stop     atomic.Bool
		mu       sync.Mutex
		badModes []string
		wg       sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			dirs, err := os.ReadDir(tmp)
			if err != nil {
				continue
			}
			for _, d := range dirs {
				if !strings.HasPrefix(d.Name(), runDirPrefix) {
					continue
				}
				fullDir := filepath.Join(tmp, d.Name())
				if st, err := os.Lstat(fullDir); err == nil {
					if perm := st.Mode().Perm(); perm&0o022 != 0 {
						mu.Lock()
						badModes = append(badModes, fmt.Sprintf("dir:%s=%#o", d.Name(), perm))
						mu.Unlock()
					}
				}
				files, err := os.ReadDir(fullDir)
				if err != nil {
					continue
				}
				for _, f := range files {
					if st, err := os.Lstat(filepath.Join(fullDir, f.Name())); err == nil {
						if perm := st.Mode().Perm(); perm&0o022 != 0 {
							mu.Lock()
							badModes = append(badModes, fmt.Sprintf("file:%s=%#o", f.Name(), perm))
							mu.Unlock()
						}
					}
				}
			}
		}
	}()

	for i := 0; i < 5; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		if err := SetupCaCertEnv(ctx, zap.NewNop(), testCACertPEM()); err != nil {
			cancel()
			stop.Store(true)
			wg.Wait()
			t.Fatalf("SetupCaCertEnv iteration %d: %v", i, err)
		}
		dir := filepath.Dir(os.Getenv("NODE_EXTRA_CA_CERTS"))
		run := liveRunOf(t, dir)
		for p, want := range map[string]os.FileMode{
			dir:                               0o755,
			filepath.Join(dir, runCAFile):     0o644,
			filepath.Join(dir, runBundleFile): 0o644,
			filepath.Join(dir, runJavaTrustStoreFile): 0o644,
		} {
			st, err := os.Lstat(p)
			if err != nil {
				cancel()
				waitRunGone(t, run)
				stop.Store(true)
				wg.Wait()
				t.Fatalf("lstat %s: %v", p, err)
			}
			if got := st.Mode().Perm(); got != want {
				cancel()
				waitRunGone(t, run)
				stop.Store(true)
				wg.Wait()
				t.Fatalf("%s mode = %#o under umask 0, want %#o", p, got, want)
			}
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			cancel()
			waitRunGone(t, run)
			stop.Store(true)
			wg.Wait()
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.Contains(e.Name(), ".tmp-") {
				cancel()
				waitRunGone(t, run)
				stop.Store(true)
				wg.Wait()
				t.Fatalf("staging temp file left in run dir: %s", e.Name())
			}
		}
		cancel()
		waitRunGone(t, run)
	}

	stop.Store(true)
	wg.Wait()

	if len(badModes) > 0 {
		t.Fatalf("observed group/world-writable run dir or file under umask 0: %v", badModes[:min(len(badModes), 5)])
	}
}

const (
	envJKSNonOwnerMode   = "KEPLOY_TEST_JKS_NONOWNER_MODE"
	envJKSNonOwnerDir    = "KEPLOY_TEST_JKS_NONOWNER_DIR"
	envJKSNonOwnerTarget = "KEPLOY_TEST_JKS_NONOWNER_TARGET"
)

// TestGenerateTrustStore_NeverOpenableForWriteByOthers verifies as root that a
// concurrent unprivileged writer (nobody) trying O_WRONLY against
// generateTrustStore under umask 0 never succeeds in opening the JKS or any
// staging file for write and receives EACCES once the JKS exists.
func TestGenerateTrustStore_NeverOpenableForWriteByOthers(t *testing.T) {
	switch os.Getenv(envJKSNonOwnerMode) {
	case "control":
		target := os.Getenv(envJKSNonOwnerTarget)
		f, err := os.OpenFile(target, os.O_WRONLY, 0)
		if err != nil {
			fmt.Fprintf(os.Stderr, "control open failed: %v\n", err)
			os.Exit(1)
		}
		_ = f.Close()
		os.Exit(0)
	case "check":
		dir := os.Getenv(envJKSNonOwnerDir)
		target := os.Getenv(envJKSNonOwnerTarget)
		var done atomic.Bool
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			done.Store(true)
		}()
		var loopAttempts, attempts, eacces, writeOpens int64
		tryWrite := func(path string) {
			attempts++
			f, err := os.OpenFile(path, os.O_WRONLY, 0)
			if err == nil {
				_ = f.Close()
				writeOpens++
				return
			}
			if errors.Is(err, os.ErrPermission) {
				eacces++
			}
		}
		fmt.Println("checker-ready")
		for !done.Load() {
			loopAttempts++
			tryWrite(target)
			if entries, err := os.ReadDir(dir); err == nil {
				for _, e := range entries {
					name := e.Name()
					if strings.HasSuffix(name, ".jks") || strings.Contains(name, ".tmp-") {
						tryWrite(filepath.Join(dir, name))
					}
				}
			}
		}
		// One final check after parent finished to guarantee EACCES is seen on
		// the published file even on a slow scheduler.
		tryWrite(target)
		fmt.Printf("checker-result loop_attempts=%d attempts=%d eacces=%d write_opens=%d\n", loopAttempts, attempts, eacces, writeOpens)
		os.Exit(0)
	}

	if os.Geteuid() != 0 {
		t.Skip("requires root to drop privileges to nobody for concurrent unprivileged writer check")
	}

	nobody, err := user.Lookup("nobody")
	if err != nil {
		t.Skipf("user nobody not found: %v", err)
	}
	uid64, err := strconv.ParseInt(nobody.Uid, 10, 64)
	if err != nil {
		t.Fatalf("parse nobody uid %q: %v", nobody.Uid, err)
	}
	gid64, err := strconv.ParseInt(nobody.Gid, 10, 64)
	if err != nil {
		t.Fatalf("parse nobody gid %q: %v", nobody.Gid, err)
	}
	if uid64 < 0 || gid64 < 0 || uid64 > math.MaxUint32 || gid64 > math.MaxUint32 {
		t.Skipf("nobody uid/gid (%d/%d) is not a positive 32-bit Unix ID on %s", uid64, gid64, runtime.GOOS)
	}
	cred := &syscall.Credential{Uid: uint32(uid64), Gid: uint32(gid64)}

	old := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(old) })

	// Create a traversable workspace under /tmp so nobody can access it and
	// execute a copy of this test binary even if go test's build dir is 0700.
	workDir, err := os.MkdirTemp("/tmp", "keploy-jks-nobody-*")
	if err != nil {
		t.Fatalf("mkdir temp in /tmp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(workDir) })
	if err := os.Chmod(workDir, 0o755); err != nil {
		t.Fatalf("chmod workDir: %v", err)
	}

	helperBin := filepath.Join(workDir, "helper.test")
	if err := copyExecutableForNonOwner(os.Args[0], helperBin); err != nil {
		t.Fatalf("copy test binary for nobody: %v", err)
	}

	outDir := filepath.Join(workDir, "out")
	if err := os.Mkdir(outDir, 0o755); err != nil {
		t.Fatalf("mkdir outDir: %v", err)
	}

	// Control: verify nobody CAN open a 0666 file in outDir for writing.
	controlFile := filepath.Join(outDir, "control-0666")
	cf, err := os.OpenFile(controlFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		t.Fatalf("create control file: %v", err)
	}
	_ = cf.Close()
	ctrlCmd := exec.Command(helperBin, "-test.run=^TestGenerateTrustStore_NeverOpenableForWriteByOthers$", "-test.count=1")
	ctrlCmd.Env = append(os.Environ(), envJKSNonOwnerMode+"=control", envJKSNonOwnerTarget+"="+controlFile)
	ctrlCmd.SysProcAttr = &syscall.SysProcAttr{Credential: cred}
	if out, err := ctrlCmd.CombinedOutput(); err != nil {
		t.Fatalf("control failed (nobody could not write 0666 file in %s): %v\n%s", outDir, err, out)
	}
	_ = os.Remove(controlFile)

	bundlePath := filepath.Join(workDir, "bundle.pem")
	if err := os.WriteFile(bundlePath, testCACertPEM(), 0o644); err != nil {
		t.Fatalf("write bundle: %v", err)
	}
	jksPath := filepath.Join(outDir, "truststore.jks")

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, helperBin, "-test.run=^TestGenerateTrustStore_NeverOpenableForWriteByOthers$", "-test.count=1")
	cmd.Env = append(os.Environ(),
		envJKSNonOwnerMode+"=check",
		envJKSNonOwnerDir+"="+outDir,
		envJKSNonOwnerTarget+"="+jksPath,
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: cred}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start concurrent unprivileged writer check: %v", err)
	}

	ready := make(chan struct{})
	scanDone := make(chan struct{})
	var (
		resultLine string
		readyOnce  sync.Once
	)
	go func() {
		defer close(scanDone)
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			line := sc.Text()
			if line == "checker-ready" {
				readyOnce.Do(func() { close(ready) })
			} else if strings.HasPrefix(line, "checker-result ") {
				resultLine = line
			}
		}
	}()

	select {
	case <-ready:
	case <-scanDone:
		_ = stdin.Close()
		err := cmd.Wait()
		t.Fatalf("concurrent unprivileged writer exited before signaling ready: %v (output=%q)", err, resultLine)
	case <-time.After(30 * time.Second):
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		<-scanDone
		_ = cmd.Wait()
		t.Fatal("timed out waiting for concurrent unprivileged writer to signal ready")
	}

	for i := 0; i < 50; i++ {
		if i%2 == 0 {
			_ = os.Remove(jksPath)
		}
		if err := generateTrustStore(bundlePath, jksPath, testCADER()); err != nil {
			_ = stdin.Close()
			<-scanDone
			_ = cmd.Wait()
			t.Fatalf("generateTrustStore iteration %d: %v", i, err)
		}
	}
	_ = stdin.Close()
	<-scanDone

	if err := cmd.Wait(); err != nil {
		t.Fatalf("concurrent unprivileged writer exited with error: %v (output=%q)", err, resultLine)
	}
	var loopAttempts, attempts, eacces, writeOpens int64
	if _, err := fmt.Sscanf(resultLine, "checker-result loop_attempts=%d attempts=%d eacces=%d write_opens=%d", &loopAttempts, &attempts, &eacces, &writeOpens); err != nil {
		t.Fatalf("could not parse checker result %q: %v", resultLine, err)
	}
	if loopAttempts == 0 {
		t.Fatalf("concurrent unprivileged writer executed 0 loop iterations (attempts=%d eacces=%d)", attempts, eacces)
	}
	if writeOpens != 0 {
		t.Fatalf("concurrent non-owner opened truststore for write %d/%d times (loop_attempts=%d eacces=%d)", writeOpens, attempts, loopAttempts, eacces)
	}
	if eacces == 0 {
		t.Fatalf("concurrent non-owner recorded 0 EACCES results across %d attempts; did not observe published JKS", attempts)
	}
}

func copyExecutableForNonOwner(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Chmod(0o755); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// TestSetupSharedVolume_ModesHoldUnderStrictAndZeroUmask verifies that the
// shared-volume directory and exported certificate files (ca.crt,
// keploy-ca.crt, truststore.jks) have exact 0755/0644 modes under both a
// restrictive umask (0077, so non-root app containers mounting :ro can still
// read them) and a zero umask (0000, never world-writable), and that atomic
// cert staging never follows a pre-existing symlink.
func TestSetupSharedVolume_ModesHoldUnderStrictAndZeroUmask(t *testing.T) {
	for _, tc := range []struct {
		name  string
		umask int
	}{
		{name: "umask_0077", umask: 0o077},
		{name: "umask_0000", umask: 0o000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := syscall.Umask(tc.umask)
			t.Cleanup(func() { syscall.Umask(old) })
			isolateCertEnv(t)
			withSystemSearch(t, nil, nil)
			t.Cleanup(ResetCAReadyForTest)

			exportPath := filepath.Join(t.TempDir(), "keploy-tls")
			if err := setupSharedVolume(context.Background(), zap.NewNop(), exportPath, testCA); err != nil {
				t.Fatalf("setupSharedVolume under umask %#o: %v", tc.umask, err)
			}

			for p, want := range map[string]os.FileMode{
				exportPath:                                  0o755,
				filepath.Join(exportPath, "ca.crt"):         0o644,
				filepath.Join(exportPath, "keploy-ca.crt"):  0o644,
				filepath.Join(exportPath, "truststore.jks"): 0o644,
			} {
				st, err := os.Lstat(p)
				if err != nil {
					t.Fatalf("lstat %s: %v", p, err)
				}
				if got := st.Mode().Perm(); got != want {
					t.Fatalf("%s mode under umask %#o = %#o, want %#o", p, tc.umask, got, want)
				}
			}

			entries, err := os.ReadDir(exportPath)
			if err != nil {
				t.Fatalf("readdir %s: %v", exportPath, err)
			}
			for _, e := range entries {
				if strings.Contains(e.Name(), ".tmp-") {
					t.Fatalf("staging temp file left in shared volume: %s", e.Name())
				}
			}
		})
	}

	t.Run("atomic_cert_write_replaces_symlink", func(t *testing.T) {
		old := syscall.Umask(0o077)
		t.Cleanup(func() { syscall.Umask(old) })

		dir := t.TempDir()
		target := filepath.Join(dir, "target.txt")
		const sentinel = "keep-unchanged"
		if err := os.WriteFile(target, []byte(sentinel), 0o600); err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(dir, "ca.crt")
		if err := os.Symlink(target, dest); err != nil {
			t.Fatal(err)
		}
		if err := writePublicCertFileAtomically(dest, testCACertPEM()); err != nil {
			t.Fatalf("writePublicCertFileAtomically over symlink: %v", err)
		}
		gotTarget, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("read target: %v", err)
		}
		if string(gotTarget) != sentinel {
			t.Fatalf("symlink target modified: got %q, want %q", gotTarget, sentinel)
		}
		st, err := os.Lstat(dest)
		if err != nil {
			t.Fatalf("lstat dest: %v", err)
		}
		if st.Mode()&os.ModeSymlink != 0 {
			t.Fatal("dest is still a symlink after atomic rename")
		}
		if got := st.Mode().Perm(); got != 0o644 {
			t.Fatalf("dest mode = %#o, want 0644", got)
		}
	})
	t.Run("chmodDirNoFollow_refuses_symlink", func(t *testing.T) {
		dir := t.TempDir()
		realDir := filepath.Join(dir, "real")
		if err := os.Mkdir(realDir, 0o700); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(dir, "link")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatal(err)
		}
		if err := chmodDirNoFollow(linkDir, 0o755); err == nil {
			t.Fatal("chmodDirNoFollow succeeded on symlink; want error")
		}
		st, err := os.Lstat(realDir)
		if err != nil {
			t.Fatal(err)
		}
		if got := st.Mode().Perm(); got != 0o700 {
			t.Fatalf("symlink target dir mode changed to %#o, want 0700 unchanged", got)
		}
	})
	t.Run("setupSharedVolume_same_owner_symlink_export_dir", func(t *testing.T) {
		old := syscall.Umask(0o077)
		t.Cleanup(func() { syscall.Umask(old) })
		isolateCertEnv(t)
		withSystemSearch(t, nil, nil)
		t.Cleanup(ResetCAReadyForTest)

		base := t.TempDir()
		realDir := filepath.Join(base, "shared")
		if err := os.Mkdir(realDir, 0o700); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(base, "keploy-tls")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatal(err)
		}
		if err := setupSharedVolume(context.Background(), zap.NewNop(), linkDir, testCA); err != nil {
			t.Fatalf("setupSharedVolume via same-owner symlink: %v", err)
		}
		for p, want := range map[string]os.FileMode{
			realDir:                                 0o755,
			filepath.Join(realDir, "ca.crt"):        0o644,
			filepath.Join(realDir, "keploy-ca.crt"): 0o644,
		} {
			st, err := os.Lstat(p)
			if err != nil {
				t.Fatalf("lstat %s: %v", p, err)
			}
			if got := st.Mode().Perm(); got != want {
				t.Fatalf("%s mode = %#o, want %#o", p, got, want)
			}
		}
	})
	t.Run("runTrustDir_publish_refuses_symlink_swap", func(t *testing.T) {
		run, err := newRunTrustDir()
		if err != nil {
			t.Fatalf("newRunTrustDir: %v", err)
		}
		targetDir := filepath.Join(t.TempDir(), "target")
		if err := os.Mkdir(targetDir, 0o700); err != nil {
			t.Fatal(err)
		}
		savedDir := run.dir
		if err := run.remove(); err != nil {
			t.Fatalf("remove original run dir: %v", err)
		}
		if err := os.Symlink(targetDir, savedDir); err != nil {
			t.Fatalf("symlink swapped run dir: %v", err)
		}
		t.Cleanup(func() { _ = os.Remove(savedDir) })
		run.dir = savedDir

		if err := run.publish(); err == nil {
			t.Fatal("run.publish() succeeded after dir replaced with symlink; want error")
		}
		st, err := os.Lstat(targetDir)
		if err != nil {
			t.Fatalf("lstat targetDir: %v", err)
		}
		if got := st.Mode().Perm(); got != 0o700 {
			t.Fatalf("symlink target dir mode changed to %#o, want 0700 unchanged", got)
		}
	})
	t.Run("chmod_helpers_refuse_foreign_owner_as_root", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("requires root to chown test paths to another UID")
		}
		const foreignUID = 65534
		base := t.TempDir()

		foreignDir := filepath.Join(base, "foreign-dir")
		if err := os.Mkdir(foreignDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(foreignDir, foreignUID, foreignUID); err != nil {
			t.Fatalf("chown foreignDir: %v", err)
		}
		if err := chmodDirNoFollow(foreignDir, 0o755); err == nil {
			t.Fatal("chmodDirNoFollow succeeded on foreign-owned directory; want error")
		}
		if st, err := os.Lstat(foreignDir); err != nil {
			t.Fatal(err)
		} else if got := st.Mode().Perm(); got != 0o700 {
			t.Fatalf("foreignDir mode changed to %#o, want 0700 unchanged", got)
		}

		ownTarget := filepath.Join(base, "own-target")
		if err := os.Mkdir(ownTarget, 0o700); err != nil {
			t.Fatal(err)
		}
		foreignLink := filepath.Join(base, "foreign-link")
		if err := os.Symlink(ownTarget, foreignLink); err != nil {
			t.Fatal(err)
		}
		if err := os.Lchown(foreignLink, foreignUID, foreignUID); err != nil {
			t.Fatalf("lchown foreignLink: %v", err)
		}
		if err := chmodExportDir(foreignLink, 0o755); err == nil {
			t.Fatal("chmodExportDir succeeded on foreign-owned symlink; want error")
		}
		if st, err := os.Lstat(ownTarget); err != nil {
			t.Fatal(err)
		} else if got := st.Mode().Perm(); got != 0o700 {
			t.Fatalf("ownTarget mode changed to %#o via foreign symlink, want 0700 unchanged", got)
		}

		ownLinkToForeign := filepath.Join(base, "own-link-to-foreign")
		if err := os.Symlink(foreignDir, ownLinkToForeign); err != nil {
			t.Fatal(err)
		}
		if err := chmodExportDir(ownLinkToForeign, 0o755); err == nil {
			t.Fatal("chmodExportDir succeeded on own symlink pointing at foreign-owned directory; want error")
		}
		if st, err := os.Lstat(foreignDir); err != nil {
			t.Fatal(err)
		} else if got := st.Mode().Perm(); got != 0o700 {
			t.Fatalf("foreignDir mode changed to %#o via own symlink, want 0700 unchanged", got)
		}
	})
	t.Run("chmodExportDir_refuses_symlink_chain", func(t *testing.T) {
		base := t.TempDir()
		realDir := filepath.Join(base, "real-dir")
		if err := os.Mkdir(realDir, 0o700); err != nil {
			t.Fatal(err)
		}
		link1 := filepath.Join(base, "link-1")
		if err := os.Symlink(realDir, link1); err != nil {
			t.Fatal(err)
		}
		link2 := filepath.Join(base, "link-2")
		if err := os.Symlink(link1, link2); err != nil {
			t.Fatal(err)
		}
		if err := chmodExportDir(link2, 0o755); err == nil {
			t.Fatal("chmodExportDir succeeded on multi-hop symlink chain; want error")
		}
		if st, err := os.Lstat(realDir); err != nil {
			t.Fatal(err)
		} else if got := st.Mode().Perm(); got != 0o700 {
			t.Fatalf("realDir mode changed to %#o via symlink chain, want 0700 unchanged", got)
		}
	})
}

// TestSetupNativeForApp_AnchorModeUnderStrictAndZeroUmask verifies that the
// Linux system trust-store anchor written by setupNativeForApp has exact mode
// 0644 under both a restrictive umask (0077) and a zero umask (0000).
func TestSetupNativeForApp_AnchorModeUnderStrictAndZeroUmask(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the trust-store anchors are Linux's")
	}
	for _, tc := range []struct {
		name  string
		umask int
	}{
		{name: "umask_0077", umask: 0o077},
		{name: "umask_0000", umask: 0o000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := syscall.Umask(tc.umask)
			t.Cleanup(func() { syscall.Umask(old) })
			useRunsDir(t)
			stores := nativeLinuxForLockRows(t, 1, "exit 0\n")
			t.Cleanup(func() { TeardownNativeCA(zap.NewNop()) })

			ca, err := generateRunCA()
			if err != nil {
				t.Fatalf("generateRunCA: %v", err)
			}
			if err := setupNativeForApp(installCtx(t), zap.NewNop(), ca, nil, 0, ""); err != nil {
				t.Fatalf("setupNativeForApp under umask %#o: %v", tc.umask, err)
			}
			anchor := filepath.Join(stores[0], runCertFileName(ca))
			st, err := os.Lstat(anchor)
			if err != nil {
				t.Fatalf("lstat anchor %s: %v", anchor, err)
			}
			if got := st.Mode().Perm(); got != 0o644 {
				t.Fatalf("native anchor %s mode under umask %#o = %#o, want 0644", anchor, tc.umask, got)
			}
		})
	}
}
