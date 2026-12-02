//go:build linux && integration

package bpfsafety

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/cilium/ebpf/rlimit"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

const (
	env3704HelperMode = "KEPLOY_TEST_3704_HELPER_MODE"
	env3704SkipSweep  = "KEPLOY_TEST_3704_SKIP_SWEEP"
)

// TestOnKernel3704SubprocessHelper is the child process entrypoint invoked by
// TestOnKernel3704FiveRunsGracefulPlainKilled. It runs inside an isolated host
// bpffs mount (via EnvHostBPFFS) in one of three real modes:
//   - "graceful": startup sweep + proven-mode Init + AttachTracing(fexit) +
//     wait for SIGTERM -> GracefulShutdown (self-reap) -> exit 0.
//   - "plain":    non-proven agent startup sweep ONLY (never calls Init) ->
//     exit 0.
//   - "killed":   startup sweep + proven-mode Init + AttachTracing(fexit) +
//     signal READY on stdout and block until parent sends SIGKILL.
func TestOnKernel3704SubprocessHelper(t *testing.T) {
	mode := os.Getenv(env3704HelperMode)
	if mode == "" {
		t.Skip("helper entrypoint invoked only via TestOnKernel3704FiveRunsGracefulPlainKilled")
	}
	if err := rlimit.RemoveMemlock(); err != nil {
		t.Fatalf("RemoveMemlock: %v", err)
	}
	logger, _ := zap.NewDevelopment()
	defer func() { _ = logger.Sync() }()

	// Fix 1: every agent start sweeps dead directories regardless of proven mode.
	if os.Getenv(env3704SkipSweep) != "1" {
		SweepDeadGraceDirs(context.Background(), logger, ModeNative)
	}

	if mode == "plain" {
		fmt.Println("PLAIN_DONE")
		return
	}

	if err := Init(context.Background(), logger, ModeNative); err != nil {
		t.Fatalf("bpfsafety.Init: %v", err)
	}
	if !Armed() {
		t.Fatalf("expected Armed()=true on bpffs, graceMode=%q", ActiveGraceMode())
	}

	prog, err := ebpf.NewProgram(&ebpf.ProgramSpec{
		Name:       "kp_3704_fexit",
		Type:       ebpf.Tracing,
		AttachType: ebpf.AttachTraceFExit,
		AttachTo:   "bpf_fentry_test1",
		License:    "GPL",
		Instructions: asm.Instructions{
			asm.Mov.Imm(asm.R0, 0),
			asm.Return(),
		},
	})
	if err != nil {
		t.Fatalf("load fexit/bpf_fentry_test1: %v", err)
	}
	defer func() { _ = prog.Close() }()

	l, err := AttachTracing(prog, "test3704", "bpf_fentry_test1", "p")
	if err != nil {
		t.Fatalf("AttachTracing: %v", err)
	}
	RegisterDetachHook(func() {
		_ = l.Close()
	})

	fmt.Printf("READY %s\n", ActiveGraceDir())

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	<-sigCh

	GracefulShutdown(context.Background(), logger)
	fmt.Println("GRACEFUL_DONE")
}

func countManagedGraceDirsIn(t *testing.T, graceRoot string) (int, []string) {
	t.Helper()
	entries, err := os.ReadDir(graceRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		t.Fatalf("ReadDir(%s): %v", graceRoot, err)
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() && isManagedGraceDirName(e.Name()) {
			names = append(names, e.Name())
		}
	}
	return len(names), names
}

func countSharedNoopsIn(t *testing.T, graceRoot string) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(graceRoot, ReaperNoopsSubdir))
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatalf("ReadDir(reaper-noops): %v", err)
	}
	return len(entries)
}

func run3704Child(t *testing.T, bpffsRoot, helperMode string, killSig syscall.Signal, extraEnv ...string) string {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestOnKernel3704SubprocessHelper$", "-test.v")
	cmd.Env = append(os.Environ(),
		EnvHostBPFFS+"="+bpffsRoot,
		EnvGraceTestTag+"=",
		env3704HelperMode+"="+helperMode,
	)
	cmd.Env = append(cmd.Env, extraEnv...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper (%s): %v", helperMode, err)
	}

	if helperMode == "plain" {
		sc := bufio.NewScanner(stdout)
		var outLines []string
		for sc.Scan() {
			outLines = append(outLines, sc.Text())
		}
		if err := cmd.Wait(); err != nil {
			t.Fatalf("plain helper failed: %v\nstdout:\n%s\nstderr:\n%s", err, strings.Join(outLines, "\n"), stderr.String())
		}
		return ""
	}

	// Wait for READY <graceDir> line from child.
	readyCh := make(chan string, 1)
	drainDone := make(chan struct{})
	var outMu sync.Mutex
	var outLines []string
	snapshotOut := func() string {
		outMu.Lock()
		defer outMu.Unlock()
		return strings.Join(outLines, "\n")
	}
	go func() {
		defer close(drainDone)
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			line := sc.Text()
			outMu.Lock()
			outLines = append(outLines, line)
			outMu.Unlock()
			if strings.HasPrefix(line, "READY ") {
				select {
				case readyCh <- strings.TrimSpace(strings.TrimPrefix(line, "READY ")):
				default:
				}
			}
		}
		close(readyCh)
	}()

	var graceDir string
	select {
	case gd, ok := <-readyCh:
		if !ok || gd == "" {
			_ = cmd.Wait()
			<-drainDone
			t.Fatalf("helper (%s) exited before READY\nstdout:\n%s\nstderr:\n%s", helperMode, snapshotOut(), stderr.String())
		}
		graceDir = gd
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		<-drainDone
		t.Fatalf("helper (%s) timed out waiting for READY\nstderr:\n%s", helperMode, stderr.String())
	}

	if err := cmd.Process.Signal(killSig); err != nil {
		t.Fatalf("signal %v to helper (%s): %v", killSig, helperMode, err)
	}
	waitErr := cmd.Wait()
	<-drainDone
	if killSig == syscall.SIGTERM {
		if waitErr != nil {
			t.Fatalf("graceful helper exited with error: %v\nstdout:\n%s\nstderr:\n%s", waitErr, snapshotOut(), stderr.String())
		}
		if stderr.Len() > 0 {
			t.Logf("graceful helper stderr:\n%s", stderr.String())
		}
	} else {
		if waitErr == nil {
			t.Fatalf("killed helper (%s) unexpectedly exited 0 after %v", helperMode, killSig)
		}
	}
	return graceDir
}

// TestOnKernel3704FiveRunsGracefulPlainKilled verifies on a real host bpffs
// mount with real BPF fexit trampolines and real subprocesses that:
//  1. 5 runs of graceful (SIGTERM) proven agents each self-reap and leave 0
//     grace directories behind.
//  2. 5 runs of plain (non-proven) agents create 0 grace directories and sweep
//     any dead directories left by earlier runs down to 0.
//  3. 5 runs of killed (SIGKILL) proven agents each leave a dead grace
//     directory (kernel safety: pins outlive the dead process), which the next
//     agent start safely reaps back down to 0 (and a 5-run SIGKILL burst is
//     safely reaped from 5 down to 0 in one plain startup sweep), with shared
//     reaper-noops bounded to <= 1 pin per function.
func TestOnKernel3704FiveRunsGracefulPlainKilled(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root/CAP_BPF")
	}
	var stfs unix.Statfs_t
	if err := unix.Statfs(DefaultNativeBPFFSPath, &stfs); err != nil || stfs.Type != unix.BPF_FS_MAGIC {
		t.Skipf("%s is not a bpffs mount", DefaultNativeBPFFSPath)
	}

	bpffsRoot := filepath.Join(DefaultNativeBPFFSPath, "keploy-3704-5x5x5-"+randomNonce())
	if err := os.MkdirAll(bpffsRoot, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", bpffsRoot, err)
	}
	graceRoot := filepath.Join(bpffsRoot, GraceRootSubdir)
	t.Cleanup(func() {
		// Only remove bpffsRoot after confirming 0 grace dirs remain; never
		// blindly unlink live/unresolved grace pins.
		sweepDeadGraceDirsInRoot(context.Background(), graceRoot, 10*time.Second, 100*time.Millisecond, zap.NewNop(), nil)
		if n, _ := countManagedGraceDirsIn(t, graceRoot); n == 0 {
			_ = os.RemoveAll(bpffsRoot)
		}
	})

	// Phase 1: 5 graceful (SIGTERM) proven-mode agent runs -> 0 leftover dirs after every run.
	for i := 1; i <= 5; i++ {
		gd := run3704Child(t, bpffsRoot, "graceful", syscall.SIGTERM)
		n, names := countManagedGraceDirsIn(t, graceRoot)
		t.Logf("graceful run %d/5: graceDir=%s remainingDirs=%d %v sharedNoops=%d",
			i, filepath.Base(gd), n, names, countSharedNoopsIn(t, graceRoot))
		if n != 0 {
			t.Fatalf("graceful run %d/5 left %d grace dirs %v, want 0", i, n, names)
		}
	}

	// Phase 2: 5 killed (SIGKILL) proven-mode agent runs (each leaves 1 dead dir;
	// followed by a plain run that sweeps it back to 0).
	for i := 1; i <= 5; i++ {
		gd := run3704Child(t, bpffsRoot, "killed", syscall.SIGKILL)
		afterKill, killNames := countManagedGraceDirsIn(t, graceRoot)
		t.Logf("killed run %d/5: graceDir=%s afterSIGKILL=%d %v", i, filepath.Base(gd), afterKill, killNames)
		if afterKill != 1 {
			t.Fatalf("killed run %d/5 expected 1 pinned dead grace dir right after SIGKILL, got %d (%v)", i, afterKill, killNames)
		}

		// Plain (non-proven) agent start sweeps the dead dir down to 0.
		run3704Child(t, bpffsRoot, "plain", 0)
		afterPlain, plainNames := countManagedGraceDirsIn(t, graceRoot)
		t.Logf("plain run %d/5 (sweeping killed run %d): remainingDirs=%d %v sharedNoops=%d",
			i, i, afterPlain, plainNames, countSharedNoopsIn(t, graceRoot))
		if afterPlain != 0 {
			t.Fatalf("plain run %d/5 failed to sweep dead dir from killed run %d: %d remain (%v)", i, i, afterPlain, plainNames)
		}
	}

	// Phase 3: 5 back-to-back SIGKILL runs (simulating 5 crashed agents before
	// restart) leaving 5 dead dirs, then 1 plain startup sweep reaps all 5
	// safely down to 0, with shared reaper-noops <= 1.
	for i := 1; i <= 5; i++ {
		_ = run3704Child(t, bpffsRoot, "killed", syscall.SIGKILL, env3704SkipSweep+"=1")
	}
	burstCount, burstNames := countManagedGraceDirsIn(t, graceRoot)
	t.Logf("after 5-run SIGKILL burst: deadDirs=%d %v", burstCount, burstNames)
	if burstCount != 5 {
		t.Fatalf("after 5 back-to-back SIGKILL runs expected 5 dead dirs, got %d (%v)", burstCount, burstNames)
	}

	run3704Child(t, bpffsRoot, "plain", 0)
	finalCount, finalNames := countManagedGraceDirsIn(t, graceRoot)
	finalNoops := countSharedNoopsIn(t, graceRoot)
	t.Logf("after post-burst plain sweep: remainingDirs=%d %v sharedNoops=%d", finalCount, finalNames, finalNoops)
	if finalCount != 0 {
		t.Fatalf("post-burst plain sweep left %d dead dirs %v, want 0", finalCount, finalNames)
	}
	if finalNoops > 1 {
		t.Fatalf("shared reaper-noops grew to %d pins for 1 function, want <= 1", finalNoops)
	}
}
