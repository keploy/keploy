//go:build linux && integration

package bpfsafety

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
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
	"github.com/cilium/ebpf/link"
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
//     wait for SIGTERM -> GracefulShutdown -> exit 0.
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

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	// Announce readiness ONLY after the signal handler is installed so a fast
	// parent SIGTERM on a slower debug kernel never hits Go's default action.
	fmt.Printf("READY %s\n", ActiveGraceDir())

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
	case <-time.After(35 * time.Second):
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

// TestOnKernel3704SharedNoopConcurrentRebuildNoEBUSY verifies on a real bpffs
// mount that overlapping forceRebuildTarget calls from two reapers targeting
// the same function serialize cleanly under the reaper-noops flock and NEVER
// collide with kernel EBUSY ("prog already linked").
func TestOnKernel3704SharedNoopConcurrentRebuildNoEBUSY(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root/CAP_BPF")
	}
	if err := rlimit.RemoveMemlock(); err != nil {
		t.Fatalf("RemoveMemlock: %v", err)
	}
	var stfs unix.Statfs_t
	if err := unix.Statfs(DefaultNativeBPFFSPath, &stfs); err != nil || stfs.Type != unix.BPF_FS_MAGIC {
		t.Skipf("%s is not a bpffs mount", DefaultNativeBPFFSPath)
	}
	resetStateForTest(t)

	root := filepath.Join(DefaultNativeBPFFSPath, "keploy-3704-noop-conc-"+randomNonce(), GraceRootSubdir)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", root, err)
	}
	t.Cleanup(func() {
		time.Sleep(2 * time.Second)
		_ = os.RemoveAll(filepath.Dir(root))
	})

	const fn = "bpf_fentry_test1"
	r1 := newGraceReaper(root, "", DefaultReapInterval, zap.NewNop())
	r2 := newGraceReaper(root, "", DefaultReapInterval, zap.NewNop())
	t.Cleanup(func() { r1.closeNoopCache(); r2.closeNoopCache() })

	// Warm both reapers so both hold cached FDs to the same shared pinned prog.
	if err := r1.forceRebuildTarget(context.Background(), fn); err != nil {
		t.Fatalf("warm r1: %v", err)
	}
	if err := r2.forceRebuildTarget(context.Background(), fn); err != nil {
		t.Fatalf("warm r2: %v", err)
	}

	// 1. Concurrent overlap across two goroutines: r1 holds its shared-noop link
	//    open for 80ms while r2 attempts forceRebuildTarget on the same function.
	//    The reaper-noops flock must serialize r2 until r1 closes its link so
	//    BOTH succeed with nil error and ZERO EBUSY.
	r1Holding := make(chan struct{})
	r1.onBeforeNoopClose = func() {
		close(r1Holding)
		time.Sleep(80 * time.Millisecond)
	}
	r1ErrCh := make(chan error, 1)
	go func() {
		r1ErrCh <- r1.forceRebuildTarget(context.Background(), fn)
	}()
	<-r1Holding
	if err := r2.forceRebuildTarget(context.Background(), fn); err != nil {
		t.Fatalf("concurrent r2.forceRebuildTarget failed (EBUSY=%v): %v", errors.Is(err, unix.EBUSY), err)
	}
	if err := <-r1ErrCh; err != nil {
		t.Fatalf("r1.forceRebuildTarget failed: %v", err)
	}

	// 2. Same-goroutine re-entrant overlap with bounded ctx: must time out on
	//    non-blocking flock (never deadlock, never return unix.EBUSY).
	var innerErr error
	r1.onBeforeNoopClose = func() {
		innerCtx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		innerErr = r2.forceRebuildTarget(innerCtx, fn)
	}
	if err := r1.forceRebuildTarget(context.Background(), fn); err != nil {
		t.Fatalf("r1 re-entrant: %v", err)
	}
	if innerErr == nil {
		t.Fatal("expected inner bounded call while r1 holds flock to fail with timeout")
	}
	if errors.Is(innerErr, unix.EBUSY) {
		t.Fatalf("inner overlapping rebuild wrongly returned unix.EBUSY (would misclassify as permanent stale trampoline): %v", innerErr)
	}
}

// TestOnKernel3704SelfReapFailsClosedOnRealBPFFSWhenImageListed verifies on a
// real bpffs mount with a real pinned tracing program that clean-shutdown
// self-reap NEVER unpins owner.dir while its snapshotted trampoline image is
// still listed in /proc/kallsyms.
func TestOnKernel3704SelfReapFailsClosedOnRealBPFFSWhenImageListed(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root/CAP_BPF")
	}
	if err := rlimit.RemoveMemlock(); err != nil {
		t.Fatalf("RemoveMemlock: %v", err)
	}
	var stfs unix.Statfs_t
	if err := unix.Statfs(DefaultNativeBPFFSPath, &stfs); err != nil || stfs.Type != unix.BPF_FS_MAGIC {
		t.Skipf("%s is not a bpffs mount", DefaultNativeBPFFSPath)
	}
	resetStateForTest(t)

	root := filepath.Join(DefaultNativeBPFFSPath, "keploy-3704-selfreap-fc-"+randomNonce(), GraceRootSubdir)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", root, err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(filepath.Dir(root))
	})

	owner, err := openGraceOwnerInRoot(root, zap.NewNop())
	if err != nil {
		t.Fatalf("openGraceOwnerInRoot: %v", err)
	}
	t.Cleanup(func() {
		owner.reaper.closeNoopCache()
		_ = unix.Close(owner.lockFD)
	})

	p, err := ebpf.NewProgram(&ebpf.ProgramSpec{
		Name:       "kp_3704_fc",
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
		t.Fatalf("load fexit: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	if err := owner.pinProgram(p, "test3704", "bpf_fentry_test1", "p"); err != nil {
		t.Fatalf("pinProgram: %v", err)
	}

	const key, addr = uint64(6442555249), uint64(0xffffffffc031a300)
	owner.keysMu.Lock()
	owner.attachedKeys = map[uint64]struct{}{key: {}}
	owner.keysMu.Unlock()
	owner.selfReapTimeout = 150 * time.Millisecond
	owner.selfReapPollInterval = 10 * time.Millisecond
	owner.reaper.dynamicTrampImageFn = func() bool { return true }
	owner.reaper.kallsymsSysctlFn = func() bool { return true }
	owner.reaper.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
		return map[uint64][]uint64{key: {addr}}, true, nil // never clears
	}

	ok := owner.trySelfReap(context.Background(), []trampImageRef{{Key: key, Addr: addr}}, zap.NewNop())
	if ok {
		t.Fatalf("trySelfReap returned true on real bpffs while snapshotted image stayed listed in kallsyms")
	}
	if _, statErr := os.Stat(owner.dir); statErr != nil {
		t.Fatalf("owner.dir %s was removed despite persistent snapshotted image: %v", owner.dir, statErr)
	}
}

// TestOnKernel3704FiveRunsGracefulPlainKilled verifies on a real host bpffs
// mount with real BPF fexit trampolines and real subprocesses that:
//  1. 5 runs of graceful (SIGTERM) proven agents stay bounded to <= 1 dir per
//     run (0 when kallsyms is visible and clears in budget; at most 1 when
//     kallsyms is hidden in a container netns, with each run's startup sweep
//     reaping the prior run's dir) and end at 0 after a plain sweep.
//  2. 5 runs of killed (SIGKILL) proven agents each leave 1 pinned dead dir
//     (kernel safety: pins outlive the dead process), which the next plain
//     (non-proven) agent start safely reaps back down to 0 after honoring
//     DefaultDeadOwnerSettle.
//  3. A 5-run SIGKILL burst leaves 5 dead dirs, which 1 plain startup sweep
//     reaps safely down to 0 with shared reaper-noops bounded to <= 1 pin.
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
		sweepDeadGraceDirsInRoot(context.Background(), graceRoot, 15*time.Second, 200*time.Millisecond, zap.NewNop(), nil)
		if n, _ := countManagedGraceDirsIn(t, graceRoot); n == 0 {
			_ = os.RemoveAll(bpffsRoot)
		}
	})

	// Phase 1: 5 graceful (SIGTERM) proven-mode agent runs.
	// When kallsyms is visible and clears in budget -> 0 dirs immediately.
	// Inside a non-init-net container (no net.core.bpf_jit_kallsyms) -> each
	// run fails closed leaving its own dir (1), and the NEXT run's startup
	// sweep reaps the previous run's dir so count stays <= 1 (never leaks).
	for i := 1; i <= 5; i++ {
		gd := run3704Child(t, bpffsRoot, "graceful", syscall.SIGTERM)
		n, names := countManagedGraceDirsIn(t, graceRoot)
		t.Logf("graceful run %d/5: graceDir=%s remainingDirs=%d %v sharedNoops=%d",
			i, filepath.Base(gd), n, names, countSharedNoopsIn(t, graceRoot))
		if n > 1 {
			t.Fatalf("graceful run %d/5 accumulated %d grace dirs %v, want <= 1", i, n, names)
		}
	}
	// Plain sweep clears any fail-closed graceful dir down to 0.
	run3704Child(t, bpffsRoot, "plain", 0)
	if n, names := countManagedGraceDirsIn(t, graceRoot); n != 0 {
		t.Fatalf("after 5 graceful runs + plain sweep: %d dirs remain (%v), want 0", n, names)
	}

	// Phase 2: 5 killed (SIGKILL) proven-mode agent runs interleaved with 5
	// plain (non-proven) agent runs. Each SIGKILL leaves 1 pinned dead dir;
	// each plain run honors DefaultDeadOwnerSettle and sweeps it down to 0.
	for i := 1; i <= 5; i++ {
		gd := run3704Child(t, bpffsRoot, "killed", syscall.SIGKILL)
		afterKill, killNames := countManagedGraceDirsIn(t, graceRoot)
		t.Logf("killed run %d/5: graceDir=%s afterSIGKILL=%d %v", i, filepath.Base(gd), afterKill, killNames)
		if afterKill != 1 {
			t.Fatalf("killed run %d/5 expected 1 pinned dead grace dir right after SIGKILL, got %d (%v)", i, afterKill, killNames)
		}

		run3704Child(t, bpffsRoot, "plain", 0)
		afterPlain, plainNames := countManagedGraceDirsIn(t, graceRoot)
		t.Logf("plain run %d/5 (sweeping killed run %d): remainingDirs=%d %v sharedNoops=%d",
			i, i, afterPlain, plainNames, countSharedNoopsIn(t, graceRoot))
		if afterPlain != 0 {
			t.Fatalf("plain run %d/5 failed to sweep dead dir from killed run %d: %d remain (%v)", i, i, afterPlain, plainNames)
		}
	}

	// Phase 3: 5 back-to-back SIGKILL runs leaving 5 dead dirs, then 1 plain
	// startup sweep reaps all 5 safely down to 0, with shared reaper-noops <= 1.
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
	uniqueDirs := 0
	if entries, err := os.ReadDir(filepath.Join(graceRoot, ReaperNoopsSubdir)); err == nil {
		for _, e := range entries {
			if e.IsDir() && strings.HasPrefix(e.Name(), uniqueNoopDirPrefix) {
				uniqueDirs++
			}
		}
	}
	t.Logf("after post-burst plain sweep: remainingDirs=%d %v totalNoops=%d uniqueDirs=%d", finalCount, finalNames, finalNoops, uniqueDirs)
	if finalCount != 0 {
		t.Fatalf("post-burst plain sweep left %d dead dirs %v, want 0", finalCount, finalNames)
	}
	// On Linux >= 5.13 the single shared pin is reused in place (<= 1 total, 0
	// unique). On Linux < 5.13 (e.g. 5.10 static trampoline), re-attaching a
	// tracing prog returns ENOENT so each rebuild uses a persisted unique dir
	// and evicts all older unique dirs (bounded to <= 1 unique dir + 1 shared
	// pin = <= 2 total per function, never growing with run count).
	maxNoops := 1
	maxUnique := 0
	if !kernelHasDynamicTrampImage() {
		maxNoops = 2
		maxUnique = 1
	}
	if uniqueDirs > maxUnique {
		t.Fatalf("unique fallback noops grew to %d dirs for 1 function, want <= %d", uniqueDirs, maxUnique)
	}
	if finalNoops > maxNoops {
		t.Fatalf("shared reaper-noops grew to %d entries for 1 function, want <= %d", finalNoops, maxNoops)
	}
}

type stallInitialUniqueStateStore struct {
	stateStore
	once    sync.Once
	stalled chan struct{}
	release chan struct{}
}

func (s *stallInitialUniqueStateStore) writeState(dir string, st reaperState) error {
	err := s.stateStore.writeState(dir, st)
	if st.Flags == 0 && strings.Contains(dir, string(os.PathSeparator)+ReaperNoopsSubdir+string(os.PathSeparator)+uniqueNoopDirPrefix) {
		s.once.Do(func() {
			close(s.stalled)
			<-s.release
		})
	}
	return err
}

// TestOnKernel3704StalledLiveCreatorNotEvictedOrUnlinked proves on real Linux
// kernels (both static-trampoline 5.10 VM and dynamic-trampoline 6.12 host)
// using a private bpffs mount that a LIVE creator stalled > DefaultDeadOwnerSettle
// between creating its unique no-op dir and attaching holds an exclusive flock
// on its u- dir so concurrent evictors and reapers NEVER mark it evicted or
// unlink its pin before attach/detach finish (NB5).
func TestOnKernel3704StalledLiveCreatorNotEvictedOrUnlinked(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root/CAP_BPF")
	}
	if err := rlimit.RemoveMemlock(); err != nil {
		t.Fatal(err)
	}
	bpffsDir := t.TempDir()
	if err := unix.Mount("bpf", bpffsDir, "bpf", 0, "mode=0700"); err != nil {
		t.Skipf("mount private bpffs: %v", err)
	}
	t.Cleanup(func() {
		time.Sleep(3 * time.Second)
		_ = unix.Unmount(bpffsDir, unix.MNT_DETACH)
	})
	root := filepath.Join(bpffsDir, GraceRootSubdir)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	resetStateForTest(t)

	const fn = "bpf_fentry_test1"
	r0 := newGraceReaper(root, "", DefaultReapInterval, zap.NewNop())
	if err := r0.forceRebuildTarget(context.Background(), fn); err != nil {
		t.Fatalf("seed shared noop: %v", err)
	}
	r0.closeNoopCache()

	var held link.Link
	if sp, err := ebpf.LoadPinnedProgram(r0.sharedNoopProgPath(fn), nil); err == nil {
		hl, aerr := link.AttachTracing(link.TracingOptions{Program: sp})
		_ = sp.Close()
		if aerr == nil {
			held = hl
		} else if !errors.Is(aerr, unix.ENOENT) {
			t.Fatalf("hold shared link: %v", aerr)
		}
	}

	rA := newGraceReaper(root, "", DefaultReapInterval, zap.NewNop())
	rB := newGraceReaper(root, "", DefaultReapInterval, zap.NewNop())
	rC := newGraceReaper(root, "", DefaultReapInterval, zap.NewNop())
	t.Cleanup(func() { rA.closeNoopCache(); rB.closeNoopCache(); rC.closeNoopCache() })
	rA.kallsymsSysctlFn = func() bool { return true }
	rC.kallsymsSysctlFn = func() bool { return true }

	st := &stallInitialUniqueStateStore{stateStore: rA.store, stalled: make(chan struct{}), release: make(chan struct{})}
	rA.store = st

	var (
		ownDir      string
		fresh       *ebpf.Program
		xID         ebpf.ProgramID
		pinAtAttach = -1
	)
	rA.newNoopProgFn = func(spec *ebpf.ProgramSpec) (*ebpf.Program, error) {
		p, err := ebpf.NewProgram(spec)
		fresh = p
		return p, err
	}
	rA.attachNoopFn = func(p *ebpf.Program) (io.Closer, error) {
		l, err := attachPinnedReaperNoop(p)
		if err != nil || p != fresh {
			return l, err
		}
		if info, ierr := p.Info(); ierr == nil {
			xID, _ = info.ID()
		}
		if _, serr := os.Stat(filepath.Join(ownDir, uniqueNoopProgName)); serr == nil {
			pinAtAttach = 1
		} else {
			pinAtAttach = 0
		}
		return l, nil
	}

	listUnique := func() []string {
		ents, _ := os.ReadDir(filepath.Join(root, ReaperNoopsSubdir))
		var out []string
		for _, e := range ents {
			if e.IsDir() && strings.HasPrefix(e.Name(), uniqueNoopDirPrefix) {
				out = append(out, filepath.Join(root, ReaperNoopsSubdir, e.Name()))
			}
		}
		return out
	}

	errA := make(chan error, 1)
	go func() { errA <- rA.forceRebuildTarget(context.Background(), fn) }()
	select {
	case <-st.stalled:
	case err := <-errA:
		t.Fatalf("creator rebuild exited before stalling: %v", err)
	}
	uDirs := listUnique()
	if len(uDirs) != 1 {
		close(st.release)
		t.Fatalf("expected 1 unique dir from stalled creator, got %v", uDirs)
	}
	ownDir = uDirs[0]
	if held != nil {
		_ = held.Close()
	}

	// Run one evictor rebuild before the settle window and a second one past
	// DefaultDeadOwnerSettle while the creator still holds uDir's flock.
	if err := rB.forceRebuildTarget(context.Background(), fn); err != nil {
		close(st.release)
		t.Fatalf("first evictor rebuild: %v", err)
	}
	time.Sleep(DefaultDeadOwnerSettle + time.Second)
	if err := rB.forceRebuildTarget(context.Background(), fn); err != nil {
		close(st.release)
		t.Fatalf("second evictor rebuild: %v", err)
	}
	var flags uint64
	if s, ok, _ := (autoStateStore{}).readState(ownDir); ok {
		flags = s.Flags
	}
	rC.reapPendingUniqueNoops(context.Background())
	_, goneErr := os.Stat(ownDir)

	close(st.release)
	if err := <-errA; err != nil {
		t.Fatalf("creator rebuild: %v", err)
	}
	t.Logf("NB5(kernel): flags=%#x removedBeforeAttach=%v pinAtAttach=%d progID=%d", flags, os.IsNotExist(goneErr), pinAtAttach, xID)
	if flags != 0 {
		t.Fatalf("evictor mutated live creator's flocked u- dir state: flags=%#x, want 0", flags)
	}
	if os.IsNotExist(goneErr) {
		t.Fatalf("third-agent reap removed live creator's flocked u- dir %s before attach", ownDir)
	}
	if pinAtAttach != 1 {
		t.Fatalf("creator's unique no-op pin was absent at attach (pinAtAttach=%d)", pinAtAttach)
	}
	if xID != 0 {
		p, err := ebpf.NewProgramFromID(xID)
		if err != nil {
			t.Fatalf("unique no-op prog id %d disappeared immediately after close (pin missing): %v", xID, err)
		}
		_ = p.Close()
	}
}
