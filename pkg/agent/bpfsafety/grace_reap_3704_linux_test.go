//go:build linux

package bpfsafety

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sys/unix"
)

func TestStartupSweepReapsNDeadDirsAndProtectsLocked(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()

	const numDead = 5
	deadDirs := make([]string, 0, numDead)
	for i := 0; i < numDead; i++ {
		d := filepath.Join(root, fmt.Sprintf("%sdead-%02d", GraceDirPrefix, i))
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "000001-p"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		deadDirs = append(deadDirs, d)
	}

	liveDir := filepath.Join(root, GraceDirPrefix+"live-agent")
	if err := os.Mkdir(liveDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(liveDir, "000001-p"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	liveFD, err := unix.Open(liveDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(liveFD, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = unix.Close(liveFD)
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(liveFD) })

	const key = uint64(6442555249)
	sweepDeadGraceDirsInRoot(context.Background(), root, 5*time.Second, 5*time.Millisecond, zap.NewNop(), func(r *graceReaper) {
		r.deadOwnerSettle = 10 * time.Millisecond
		r.dynamicTrampImageFn = func() bool { return true }
		r.kallsymsSysctlFn = func() bool { return true }
		r.readKallsymsFn = func() (map[uint64][]uint64, bool, error) { return map[uint64][]uint64{}, true, nil }
		r.inspectTargetsFn = func(string) (dirTargets, error) {
			return dirTargets{keyToFunc: map[uint64]string{key: "unix_dgram_sendmsg"}}, nil
		}
	})

	for _, d := range deadDirs {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Fatalf("dead dir %s was not reaped by startup sweep: err=%v", d, err)
		}
	}
	if _, err := os.Stat(liveDir); err != nil {
		t.Fatalf("locked live dir %s was wrongly reaped by startup sweep: %v", liveDir, err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(liveDir) {
		t.Fatalf("expected ONLY live dir to remain after startup sweep (no temp grace dir created), got %d entries", len(entries))
	}
	if got := DeadGraceDirCount(); got != 0 {
		t.Fatalf("DeadGraceDirCount() = %d after sweep reaped all dead dirs, want 0", got)
	}
}

func TestStartupSweepEnforcesDeadOwnerSettleBeforePass2(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()

	deadDir := filepath.Join(root, GraceDirPrefix+"sigkill-fresh")
	if err := os.Mkdir(deadDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deadDir, "000001-p"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	const key = uint64(6442555249)
	const addr = uint64(0xffffffffc031a300)

	// 1. Real default settle (DefaultDeadOwnerSettle = 5s) with 200ms poll:
	//    a 500ms sweep must NOT run Pass 2 (forced rebuild) prematurely at 200ms.
	var earlyRebuilds atomic.Int32
	sweepDeadGraceDirsInRoot(context.Background(), root, 500*time.Millisecond, defaultSweepPollInterval, zap.NewNop(), func(r *graceReaper) {
		r.dynamicTrampImageFn = func() bool { return true }
		r.kallsymsSysctlFn = func() bool { return true }
		r.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
			return map[uint64][]uint64{key: {addr}}, true, nil
		}
		r.inspectTargetsFn = func(string) (dirTargets, error) {
			return dirTargets{keyToFunc: map[uint64]string{key: "unix_dgram_sendmsg"}}, nil
		}
		r.rebuildTargetFn = func(string) error {
			earlyRebuilds.Add(1)
			return nil
		}
	})
	if got := earlyRebuilds.Load(); got != 0 {
		t.Fatalf("startup sweep ran %d pass-2 rebuild(s) within 500ms (< DefaultDeadOwnerSettle=%v), want 0", got, DefaultDeadOwnerSettle)
	}

	// 2. Deterministic fake clock: Pass 2 stays gated at +4.9s and runs at +5.0s.
	root2 := t.TempDir()
	dead2 := filepath.Join(root2, GraceDirPrefix+"sigkill-clock")
	if err := os.Mkdir(dead2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dead2, "000001-p"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := uint64(1000 * time.Second)
	var rebuilds atomic.Int32
	r := newGraceReaper(root2, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
	r.bootNowNs = func() uint64 { return now }
	r.dynamicTrampImageFn = func() bool { return true }
	r.kallsymsSysctlFn = func() bool { return true }
	r.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
		return map[uint64][]uint64{key: {addr}}, true, nil
	}
	r.inspectTargetsFn = func(string) (dirTargets, error) {
		return dirTargets{keyToFunc: map[uint64]string{key: "unix_dgram_sendmsg"}}, nil
	}
	r.rebuildTargetFn = func(string) error {
		rebuilds.Add(1)
		return nil
	}

	r.round() // Pass 1 at t=0
	now += uint64(DefaultDeadOwnerSettle - 100*time.Millisecond)
	r.round() // Still < DefaultDeadOwnerSettle -> must NOT run Pass 2
	if got := rebuilds.Load(); got != 0 {
		t.Fatalf("Pass 2 ran early before DefaultDeadOwnerSettle (%v): rebuilds=%d", DefaultDeadOwnerSettle, got)
	}
	now += uint64(100 * time.Millisecond)
	r.round() // Exactly at DefaultDeadOwnerSettle -> Pass 2 runs
	if got := rebuilds.Load(); got != 1 {
		t.Fatalf("Pass 2 did not run once DefaultDeadOwnerSettle elapsed: rebuilds=%d, want 1", got)
	}
}

func TestStartupSweepHonorsTimeoutBound(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()

	deadDir := filepath.Join(root, GraceDirPrefix+"stuck")
	if err := os.Mkdir(deadDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deadDir, "000001-p"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	const key = uint64(6442555249)
	const addr = uint64(0xffffffffc031a300)

	start := time.Now()
	sweepDeadGraceDirsInRoot(context.Background(), root, 80*time.Millisecond, 10*time.Millisecond, zap.NewNop(), func(r *graceReaper) {
		r.deadOwnerSettle = 0
		r.dynamicTrampImageFn = func() bool { return true }
		r.kallsymsSysctlFn = func() bool { return true }
		r.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
			return map[uint64][]uint64{key: {addr}}, true, nil
		}
		r.inspectTargetsFn = func(string) (dirTargets, error) {
			return dirTargets{keyToFunc: map[uint64]string{key: "unix_dgram_sendmsg"}}, nil
		}
		r.rebuildTargetFn = func(string) error { return nil }
	})
	elapsed := time.Since(start)
	if elapsed > 400*time.Millisecond {
		t.Fatalf("startup sweep ran for %v, exceeded 80ms timeout bound", elapsed)
	}
	if _, err := os.Stat(deadDir); err != nil {
		t.Fatalf("stuck dead dir was prematurely reaped during bounded sweep: %v", err)
	}
}

func TestNoRandomTagFallbackWithoutExplicitEnv(t *testing.T) {
	resetStateForTest(t)
	AllowShortGraceForTest(t)
	t.Setenv(EnvGraceTestTag, "")

	root := t.TempDir()
	owner, err := openGraceOwnerInRoot(root, zap.NewNop())
	if err != nil {
		t.Fatalf("openGraceOwnerInRoot: %v", err)
	}
	defer func() { _ = unix.Close(owner.lockFD) }()

	if strings.HasPrefix(owner.self, GraceTestDirPrefix) {
		t.Fatalf("owner.self = %q, must NOT invent a random grace2-test-* tag when %s is unset", owner.self, EnvGraceTestTag)
	}
	if !strings.HasPrefix(owner.self, GraceDirPrefix) {
		t.Fatalf("owner.self = %q, want prefix %q", owner.self, GraceDirPrefix)
	}
}

func TestOpenGraceOwnerInRootSurvivesConcurrentSweepRace(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		r := newGraceReaper(root, "", DefaultReapInterval, zap.NewNop())
		r.deadOwnerSettle = 0 // worst case: aggressive empty-dir reaping
		for {
			select {
			case <-stop:
				return
			default:
			}
			r.round()
		}
	}()

	opened, lost, openErr := 0, 0, 0
	deadline := time.Now().Add(600 * time.Millisecond)
	for time.Now().Before(deadline) {
		o, err := openGraceOwnerInRoot(root, zap.NewNop())
		if err != nil {
			openErr++
			continue
		}
		opened++
		if _, err := os.Stat(o.dir); os.IsNotExist(err) {
			lost++
		}
		_ = os.RemoveAll(o.dir)
		_ = unix.Close(o.lockFD)
	}
	close(stop)
	wg.Wait()

	if opened == 0 {
		t.Fatal("expected at least one grace owner opened")
	}
	if lost > 0 || openErr > 0 {
		t.Fatalf("concurrent reaper raced starting agent's grace dir: opened=%d lost=%d openErr=%d", opened, lost, openErr)
	}
}

func TestProductionReaperReapsDeadTestDirsAndProtectsLocked(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()

	deadTest2 := filepath.Join(root, GraceTestDirPrefix+"ci-dead1")
	deadTestLegacy := filepath.Join(root, "grace-test-old-dead2")
	liveTest := filepath.Join(root, GraceTestDirPrefix+"ci-live")
	for _, d := range []string{deadTest2, deadTestLegacy, liveTest} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "000001-p"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	liveFD, err := unix.Open(liveTest, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(liveFD, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = unix.Close(liveFD)
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(liveFD) })

	r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
	r.deadOwnerSettle = 0
	r.dynamicTrampImageFn = func() bool { return true }
	r.kallsymsSysctlFn = func() bool { return true }
	r.readKallsymsFn = func() (map[uint64][]uint64, bool, error) { return map[uint64][]uint64{}, true, nil }

	r.round() // Pass 1
	r.round() // Pass 2: no active trampoline targets -> reaps dead test dirs

	for _, d := range []string{deadTest2, deadTestLegacy} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Fatalf("dead test dir %s was not reaped by production reaper: err=%v", d, err)
		}
	}
	if _, err := os.Stat(liveTest); err != nil {
		t.Fatalf("locked live test dir %s was wrongly reaped: %v", liveTest, err)
	}
}

func TestReaperBatchesStatsFallbackIntoOneWindowPerRound(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()

	const numDirs = 6
	const key = uint64(6442555249)
	deadDirs := make([]string, 0, numDirs)
	store := autoStateStore{}
	for i := 0; i < numDirs; i++ {
		d := filepath.Join(root, fmt.Sprintf("%sbatch-%02d", GraceDirPrefix, i))
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "000001-p"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := store.writeState(d, reaperState{
			Flags:           stateDeadPass1,
			FirstSeenBootNs: 100,
		}); err != nil {
			t.Fatal(err)
		}
		deadDirs = append(deadDirs, d)
	}

	var enableStatsCalls atomic.Int32
	var rebuildCalls atomic.Int32
	r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
	r.statsProbeWait = 30 * time.Millisecond
	r.kallsymsSysctlFn = func() bool { return false } // force stats fallback
	r.inspectTargetsFn = func(string) (dirTargets, error) {
		return dirTargets{keyToFunc: map[uint64]string{key: "unix_dgram_sendmsg"}}, nil
	}
	r.rebuildTargetFn = func(string) error {
		rebuildCalls.Add(1)
		return nil
	}
	r.enableStatsFn = func() (io.Closer, error) {
		enableStatsCalls.Add(1)
		return nopCloser{}, nil
	}
	// Mark dir 0 and dir 3 as still active (run_cnt rises on second read);
	// all other 4 dirs have flat run_cnt and must be reaped in the SAME single window.
	seenDir := map[string]int{}
	r.runCntFn = func(dirPath string) (uint64, error) {
		seenDir[dirPath]++
		if (dirPath == deadDirs[0] || dirPath == deadDirs[3]) && seenDir[dirPath] > 1 {
			return 105, nil
		}
		return 100, nil
	}

	r.round()

	if got := enableStatsCalls.Load(); got != 1 {
		t.Fatalf("enableStatsCalls = %d across %d dead dirs, want 1 (one stats window per round)", got, numDirs)
	}
	if got := rebuildCalls.Load(); got != 1 {
		t.Fatalf("rebuildCalls = %d across %d dead dirs sharing one target, want 1", got, numDirs)
	}
	for i, d := range deadDirs {
		_, err := os.Stat(d)
		if i == 0 || i == 3 {
			if err != nil {
				t.Fatalf("active dir %d (%s) with rising run_cnt was wrongly reaped: %v", i, d, err)
			}
		} else {
			if !os.IsNotExist(err) {
				t.Fatalf("idle dir %d (%s) with flat run_cnt was not reaped: err=%v", i, d, err)
			}
		}
	}
	if got := DeadGraceDirCount(); got != 2 {
		t.Fatalf("DeadGraceDirCount() = %d, want 2 remaining active dirs", got)
	}
}

func TestGracefulShutdownCleanSelfReapsLeavingZeroDirs(t *testing.T) {
	t.Run("empty_dir", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()
		owner, err := openGraceOwnerInRoot(root, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		stateMu.Lock()
		activeOwner = owner
		stateMu.Unlock()

		GracefulShutdown(context.Background(), zap.NewNop())

		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("clean GracefulShutdown left %d directories under %s, want 0", len(entries), root)
		}
	})

	t.Run("images_clear_within_budget", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()
		owner, err := openGraceOwnerInRoot(root, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(owner.dir, "000001-unixconn-p"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		const key = uint64(6442555249)
		const imgAddr = uint64(0xffffffffc031a300)
		owner.attachedKeys = map[uint64]struct{}{key: {}}
		owner.selfReapTimeout = 500 * time.Millisecond
		owner.selfReapPollInterval = 5 * time.Millisecond

		var reads atomic.Int32
		owner.reaper.dynamicTrampImageFn = func() bool { return true }
		owner.reaper.kallsymsSysctlFn = func() bool { return true }
		owner.reaper.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
			// pre-detach (1), post-detach (2), initial check (3) see imgAddr;
			// subsequent poll (4+) sees imgAddr freed!
			if reads.Add(1) <= 3 {
				return map[uint64][]uint64{key: {imgAddr}}, true, nil
			}
			return map[uint64][]uint64{}, true, nil
		}

		stateMu.Lock()
		activeOwner = owner
		stateMu.Unlock()

		GracefulShutdown(context.Background(), zap.NewNop())

		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("clean GracefulShutdown left %d directories after images cleared, want 0", len(entries))
		}
	})

	t.Run("anchored_rebuild_clears_images", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()
		owner, err := openGraceOwnerInRoot(root, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(owner.dir, "000001-unixconn-p"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		const key = uint64(6442555249)
		const oldAddr = uint64(0xffffffffc031a300)
		const newAddr = uint64(0xffffffffc039f800)

		owner.attachedKeys = map[uint64]struct{}{key: {}}
		owner.attachedFuncs = map[string]bool{"unix_dgram_sendmsg": true}
		owner.keyToAttachedFunc = map[uint64]string{key: "unix_dgram_sendmsg"}
		owner.anchoredFuncs = map[string]bool{"unix_dgram_sendmsg": true}
		owner.selfReapTimeout = 500 * time.Millisecond
		owner.selfReapPollInterval = 5 * time.Millisecond

		var rebuilt atomic.Int32
		owner.reaper.dynamicTrampImageFn = func() bool { return true }
		owner.reaper.kallsymsSysctlFn = func() bool { return true }
		owner.reaper.rebuildTargetFn = func(fn string) error {
			if fn != "unix_dgram_sendmsg" {
				t.Errorf("unexpected rebuild target %q", fn)
			}
			rebuilt.Add(1)
			return nil
		}
		owner.reaper.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
			if rebuilt.Load() == 0 {
				return map[uint64][]uint64{key: {oldAddr}}, true, nil
			}
			return map[uint64][]uint64{key: {newAddr}}, true, nil
		}

		stateMu.Lock()
		activeOwner = owner
		stateMu.Unlock()

		GracefulShutdown(context.Background(), zap.NewNop())

		if got := rebuilt.Load(); got != 1 {
			t.Fatalf("rebuilt = %d, want 1 forced rebuild to replace anchored post-detach image", got)
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("clean GracefulShutdown with anchor left %d directories, want 0", len(entries))
		}
	})

	t.Run("fail_closed_when_image_persists_even_on_bpffs", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()
		owner, err := openGraceOwnerInRoot(root, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		owner.rootIsBPFFS = true // match production host bpffs
		if err := os.WriteFile(filepath.Join(owner.dir, "000001-unixconn-p"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		const key = uint64(6442555249)
		const stuckAddr = uint64(0xffffffffc031a300)

		owner.attachedKeys = map[uint64]struct{}{key: {}}
		owner.selfReapTimeout = 40 * time.Millisecond
		owner.selfReapPollInterval = 5 * time.Millisecond
		owner.reaper.dynamicTrampImageFn = func() bool { return true }
		owner.reaper.kallsymsSysctlFn = func() bool { return true }
		owner.reaper.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
			return map[uint64][]uint64{key: {stuckAddr}}, true, nil
		}
		owner.reaper.inspectTargetsFn = func(string) (dirTargets, error) {
			return dirTargets{funcs: map[string]struct{}{"unix_dgram_sendmsg": {}}}, nil
		}
		owner.reaper.rebuildTargetFn = func(string) error { return nil }
		owner.reaper.enableStatsFn = func() (io.Closer, error) { return nopCloser{}, nil }
		owner.reaper.runCntFn = func(string) (uint64, error) { return 7, nil }

		stateMu.Lock()
		activeOwner = owner
		stateMu.Unlock()

		GracefulShutdown(context.Background(), zap.NewNop())

		if _, err := os.Stat(owner.dir); err != nil {
			t.Fatalf("GracefulShutdown reaped %s while snapshotted image stayed alive in kallsyms: %v", owner.dir, err)
		}
		st, ok, err := owner.reaper.store.readState(owner.dir)
		if err != nil || !ok || st.Flags&stateCleanSnapshot == 0 {
			t.Fatalf("expected persisted stateCleanSnapshot on fail-closed fallback, got (%+v, %v, %v)", st, ok, err)
		}
	})

	t.Run("fail_closed_when_kallsyms_hidden_on_bpffs", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()
		owner, err := openGraceOwnerInRoot(root, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		owner.rootIsBPFFS = true // match container netns on real host bpffs
		if err := os.WriteFile(filepath.Join(owner.dir, "000001-unixconn-p"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		owner.reaper.kallsymsSysctlFn = func() bool { return false }
		owner.reaper.inspectTargetsFn = func(string) (dirTargets, error) {
			return dirTargets{funcs: map[string]struct{}{"unix_dgram_sendmsg": {}}}, nil
		}
		owner.reaper.rebuildTargetFn = func(string) error { return nil }
		owner.reaper.enableStatsFn = func() (io.Closer, error) { return nopCloser{}, nil }
		owner.reaper.runCntFn = func(string) (uint64, error) { return 0, nil }

		stateMu.Lock()
		activeOwner = owner
		stateMu.Unlock()

		GracefulShutdown(context.Background(), zap.NewNop())

		if _, err := os.Stat(owner.dir); err != nil {
			t.Fatalf("GracefulShutdown wrongly self-reaped %s when kallsyms was hidden: %v", owner.dir, err)
		}
	})
}

func TestGracefulShutdownSharesSingleBudgetAcrossStopAndSelfReap(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()
	owner, err := openGraceOwnerInRoot(root, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(owner.dir, "000001-unixconn-p"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	const key = uint64(6442555249)
	const stuckAddr = uint64(0xffffffffc031a300)

	// Simulate reaper taking 150ms to drain on cancel, while the caller gives
	// a 250ms total shutdown budget: self-reap MUST share the remaining ~100ms
	// rather than stacking another full 2s timeout on top.
	reaperEntered := make(chan struct{})
	reaperDone := make(chan struct{})
	owner.reaper.doneCh = reaperDone
	owner.reaper.stopWaitTimeout = 2 * time.Second
	owner.selfReapTimeout = 0 // inherit shared shutdown ctx deadline
	owner.selfReapPollInterval = 10 * time.Millisecond
	owner.attachedKeys = map[uint64]struct{}{key: {}}
	owner.reaper.dynamicTrampImageFn = func() bool { return true }
	owner.reaper.kallsymsSysctlFn = func() bool { return true }
	owner.reaper.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
		return map[uint64][]uint64{key: {stuckAddr}}, true, nil
	}

	reaperCtx, reaperCancel := context.WithCancel(context.Background())
	owner.reaperCancel = reaperCancel
	go func() {
		close(reaperEntered)
		<-reaperCtx.Done()
		time.Sleep(150 * time.Millisecond)
		owner.reaper.doneMu.Lock()
		owner.reaper.reaperExited = true
		owner.reaper.doneMu.Unlock()
		close(reaperDone)
	}()
	<-reaperEntered

	stateMu.Lock()
	activeOwner = owner
	stateMu.Unlock()

	shutCtx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	start := time.Now()
	GracefulShutdown(shutCtx, zap.NewNop())
	elapsed := time.Since(start)

	if elapsed > 600*time.Millisecond {
		t.Fatalf("GracefulShutdown took %v with 250ms shared budget (stacked stopAndWait + self-reap budgets)", elapsed)
	}
	if _, err := os.Stat(owner.dir); err != nil {
		t.Fatalf("owner.dir should stay pinned when shared budget expired while image persisted: %v", err)
	}
}

func TestDeadGraceDirLoudWarningAndCount(t *testing.T) {
	seedPermanentStale := func(t *testing.T, root string, count int, firstSeen uint64) {
		t.Helper()
		store := autoStateStore{}
		for i := 0; i < count; i++ {
			d := filepath.Join(root, fmt.Sprintf("%sbacklog-%02d", GraceDirPrefix, i))
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(d, "000001-p"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := store.writeState(d, reaperState{
				Flags:           stateStalePermanent,
				FirstSeenBootNs: firstSeen,
			}); err != nil {
				t.Fatal(err)
			}
		}
	}

	countBacklogWarns := func(logs *observer.ObservedLogs) int {
		n := 0
		for _, e := range logs.All() {
			if e.Level == zapcore.WarnLevel && strings.Contains(e.Message, "dead grace directories are accumulating") {
				n++
			}
		}
		return n
	}

	t.Run("over_16_dead_dirs_warns", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()
		now := uint64(10 * time.Minute)
		seedPermanentStale(t, root, DeadGraceDirWarnCount+1, now)

		core, logs := observer.New(zapcore.WarnLevel)
		r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.New(core))
		r.bootNowNs = func() uint64 { return now }
		r.round()

		if got := DeadGraceDirCount(); got != DeadGraceDirWarnCount+1 {
			t.Fatalf("DeadGraceDirCount() = %d, want %d", got, DeadGraceDirWarnCount+1)
		}
		if countBacklogWarns(logs) != 1 {
			t.Fatalf("expected 1 loud WARN when deadGraceDirs=%d (> %d), got %d logs=%+v", DeadGraceDirWarnCount+1, DeadGraceDirWarnCount, countBacklogWarns(logs), logs.All())
		}
	})

	t.Run("at_16_fresh_dirs_no_backlog_warn", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()
		now := uint64(10 * time.Minute)
		seedPermanentStale(t, root, DeadGraceDirWarnCount, now)

		core, logs := observer.New(zapcore.WarnLevel)
		r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.New(core))
		r.bootNowNs = func() uint64 { return now }
		r.round()

		if got := DeadGraceDirCount(); got != DeadGraceDirWarnCount {
			t.Fatalf("DeadGraceDirCount() = %d, want %d", got, DeadGraceDirWarnCount)
		}
		if countBacklogWarns(logs) != 0 {
			t.Fatalf("unexpected backlog WARN at exact threshold %d fresh dirs: %+v", DeadGraceDirWarnCount, logs.All())
		}
	})

	t.Run("oldest_over_1h_warns", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()
		firstSeen := uint64(10 * time.Minute)
		now := firstSeen + uint64(DeadGraceDirWarnAge+time.Minute)
		seedPermanentStale(t, root, 1, firstSeen)

		core, logs := observer.New(zapcore.WarnLevel)
		r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.New(core))
		r.bootNowNs = func() uint64 { return now }
		r.round()

		if got := DeadGraceDirCount(); got != 1 {
			t.Fatalf("DeadGraceDirCount() = %d, want 1", got)
		}
		if countBacklogWarns(logs) != 1 {
			t.Fatalf("expected loud WARN when oldest dead dir age > %v, got logs=%+v", DeadGraceDirWarnAge, logs.All())
		}
	})

	t.Run("old_mtime_warns_on_first_pass", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()
		oldDir := filepath.Join(root, GraceDirPrefix+"old-unseen")
		if err := os.Mkdir(oldDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(oldDir, "000001-p"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		twoHoursAgo := time.Now().Add(-2 * time.Hour)
		if err := os.Chtimes(oldDir, twoHoursAgo, twoHoursAgo); err != nil {
			t.Fatal(err)
		}

		core, logs := observer.New(zapcore.WarnLevel)
		r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.New(core))
		// Pass 1 writes FirstSeenBootNs=now, which updates oldDir's mtime on
		// regular filesystems if we don't keep mtime or if bpffs preserves it;
		// restore oldDir mtime in a wrapper store to model a pre-existing dir
		// whose mtime is 2h old while FirstSeenBootNs was just recorded.
		r.store = mtimePreservingStore{inner: autoStateStore{}, mtime: twoHoursAgo}
		r.round()

		if countBacklogWarns(logs) != 1 {
			t.Fatalf("expected immediate WARN on first pass for 2h-old dir (N1), got %d logs=%+v", countBacklogWarns(logs), logs.All())
		}
	})

	t.Run("steady_backlog_warn_is_rate_limited", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()
		now := uint64(10 * time.Minute)
		seedPermanentStale(t, root, DeadGraceDirWarnCount+1, now)

		core, logs := observer.New(zapcore.WarnLevel)
		r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.New(core))
		r.bootNowNs = func() uint64 { return now }

		// 3 consecutive rounds 15s apart with unchanged backlog -> only 1 WARN.
		r.round()
		now += uint64(15 * time.Second)
		r.round()
		now += uint64(15 * time.Second)
		r.round()
		if got := countBacklogWarns(logs); got != 1 {
			t.Fatalf("steady backlog across 3 rounds (30s) emitted %d WARNs, want 1 (rate-limited)", got)
		}

		// Advancing past DeadGraceDirWarnInterval emits a reminder WARN.
		now += uint64(DeadGraceDirWarnInterval)
		r.round()
		if got := countBacklogWarns(logs); got != 2 {
			t.Fatalf("after DeadGraceDirWarnInterval (%v) expected 2 total WARNs, got %d", DeadGraceDirWarnInterval, got)
		}

		// Adding one more dead dir (count change) warns immediately.
		seedPermanentStale(t, root, DeadGraceDirWarnCount+2, now)
		now += uint64(15 * time.Second)
		r.round()
		if got := countBacklogWarns(logs); got != 3 {
			t.Fatalf("after dead dir count change expected 3 total WARNs, got %d", got)
		}
	})
}

type mtimePreservingStore struct {
	inner stateStore
	mtime time.Time
}

func (m mtimePreservingStore) readState(dir string) (reaperState, bool, error) {
	return m.inner.readState(dir)
}

func (m mtimePreservingStore) writeState(dir string, s reaperState) error {
	err := m.inner.writeState(dir, s)
	_ = os.Chtimes(dir, m.mtime, m.mtime)
	return err
}

func (m mtimePreservingStore) readSnapshot(dir string, count uint64) ([]trampImageRef, error) {
	return m.inner.readSnapshot(dir, count)
}

func (m mtimePreservingStore) writeSnapshot(dir string, refs []trampImageRef) error {
	return m.inner.writeSnapshot(dir, refs)
}

func (m mtimePreservingStore) readTargets(dir string) ([]string, error) {
	return m.inner.readTargets(dir)
}

func (m mtimePreservingStore) writeTargets(dir string, funcs []string) error {
	return m.inner.writeTargets(dir, funcs)
}

func TestSharedRebuildNoopPinsOnceAndReusesAcrossReapers(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()

	var newProgCalls atomic.Int32
	var pinCalls atomic.Int32
	var loadHits atomic.Int32
	var attachCalls atomic.Int32

	sharedProg := &ebpf.Program{}

	wireFakeSharedNoops := func(r *graceReaper) {
		r.newNoopProgFn = func(*ebpf.ProgramSpec) (*ebpf.Program, error) {
			newProgCalls.Add(1)
			return sharedProg, nil
		}
		r.loadNoop = func(funcName string) (*ebpf.Program, error) {
			p := r.sharedNoopProgPath(funcName)
			if _, err := os.Stat(p); err != nil {
				return nil, err
			}
			loadHits.Add(1)
			return sharedProg, nil
		}
		r.pinNoop = func(_ *ebpf.Program, funcName string) error {
			pinCalls.Add(1)
			p := r.sharedNoopProgPath(funcName)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			return os.WriteFile(p, []byte("noop-pin"), 0o600)
		}
		r.attachNoopFn = func(*ebpf.Program) (io.Closer, error) {
			attachCalls.Add(1)
			return nopCloser{}, nil
		}
	}

	r1 := newGraceReaper(root, "", DefaultReapInterval, zap.NewNop())
	wireFakeSharedNoops(r1)
	if err := r1.forceRebuildTarget(context.Background(), "unix_dgram_sendmsg"); err != nil {
		t.Fatalf("r1.forceRebuildTarget: %v", err)
	}
	if err := r1.forceRebuildTarget(context.Background(), "unix_dgram_sendmsg"); err != nil {
		t.Fatalf("r1.forceRebuildTarget (second call): %v", err)
	}

	// Simulate a brand new agent/reaper process starting against the same root.
	r2 := newGraceReaper(root, "", DefaultReapInterval, zap.NewNop())
	wireFakeSharedNoops(r2)
	if err := r2.forceRebuildTarget(context.Background(), "unix_dgram_sendmsg"); err != nil {
		t.Fatalf("r2.forceRebuildTarget: %v", err)
	}

	if got := newProgCalls.Load(); got != 1 {
		t.Fatalf("newProgCalls = %d across 2 reapers / 3 rebuilds, want 1 (pin once per function)", got)
	}
	if got := pinCalls.Load(); got != 1 {
		t.Fatalf("pinCalls = %d across 2 reapers / 3 rebuilds, want 1", got)
	}
	if got := loadHits.Load(); got != 1 {
		t.Fatalf("loadHits = %d on second reaper, want 1 reuse of shared pin", got)
	}
	if got := attachCalls.Load(); got != 3 {
		t.Fatalf("attachCalls = %d, want 3", got)
	}

	// Verify pin lives in <root>/reaper-noops/ and ZERO grace2-* dirs were created.
	pinPath := filepath.Join(root, ReaperNoopsSubdir, "unix_dgram_sendmsg"+reaperNoopProgSuffix)
	if _, err := os.Stat(pinPath); err != nil {
		t.Fatalf("shared rebuild noop pin missing at %s: %v", pinPath, err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if isManagedGraceDirName(e.Name()) {
			t.Fatalf("unexpected grace directory %s created by shared rebuild noop", e.Name())
		}
	}
}

func TestForceRebuildTargetSharedNoopSerializesAndHandlesEBUSYAnd510ENOENT(t *testing.T) {
	t.Run("serializes_concurrent_attach_without_overlap", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()

		var activeAttaches atomic.Int32
		var overlapDetected atomic.Bool
		sharedProg := &ebpf.Program{}

		wire := func(r *graceReaper) {
			r.newNoopProgFn = func(*ebpf.ProgramSpec) (*ebpf.Program, error) { return sharedProg, nil }
			r.loadNoop = func(fn string) (*ebpf.Program, error) {
				if _, err := os.Stat(r.sharedNoopProgPath(fn)); err != nil {
					return nil, err
				}
				return sharedProg, nil
			}
			r.pinNoop = func(_ *ebpf.Program, fn string) error {
				p := r.sharedNoopProgPath(fn)
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					return err
				}
				return os.WriteFile(p, []byte("noop"), 0o600)
			}
			r.attachNoopFn = func(*ebpf.Program) (io.Closer, error) {
				if activeAttaches.Add(1) > 1 {
					overlapDetected.Store(true)
					activeAttaches.Add(-1)
					return nil, unix.EBUSY
				}
				return closeFunc(func() error {
					activeAttaches.Add(-1)
					return nil
				}), nil
			}
		}

		r1 := newGraceReaper(root, "", DefaultReapInterval, zap.NewNop())
		r2 := newGraceReaper(root, "", DefaultReapInterval, zap.NewNop())
		wire(r1)
		wire(r2)

		// Warm both caches so both would attach the cached shared prog.
		if err := r1.forceRebuildTarget(context.Background(), "unix_dgram_sendmsg"); err != nil {
			t.Fatalf("warm r1: %v", err)
		}
		if err := r2.forceRebuildTarget(context.Background(), "unix_dgram_sendmsg"); err != nil {
			t.Fatalf("warm r2: %v", err)
		}

		r1Holding := make(chan struct{})
		r1.onBeforeNoopClose = func() {
			close(r1Holding)
			time.Sleep(60 * time.Millisecond)
		}

		errCh := make(chan error, 1)
		go func() {
			errCh <- r1.forceRebuildTarget(context.Background(), "unix_dgram_sendmsg")
		}()
		<-r1Holding
		if err := r2.forceRebuildTarget(context.Background(), "unix_dgram_sendmsg"); err != nil {
			t.Fatalf("concurrent r2.forceRebuildTarget failed: %v", err)
		}
		if err := <-errCh; err != nil {
			t.Fatalf("r1.forceRebuildTarget failed: %v", err)
		}
		if overlapDetected.Load() {
			t.Fatal("shared no-op attach overlapped across two reapers (flock did not serialize attach+detach)")
		}
	})

	t.Run("nonblocking_lock_honors_ctx_deadline", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()
		noopsDir := filepath.Join(root, ReaperNoopsSubdir)
		if err := os.MkdirAll(noopsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		// Hold flock externally to simulate a paused/frozen peer process.
		fd, err := unix.Open(noopsDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
			_ = unix.Close(fd)
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = unix.Close(fd) })

		r := newGraceReaper(root, "", DefaultReapInterval, zap.NewNop())
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()

		start := time.Now()
		err = r.forceRebuildTarget(ctx, "unix_dgram_sendmsg")
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected deadline error when reaper-noops flock is held")
		}
		if errors.Is(err, unix.EBUSY) {
			t.Fatalf("lock timeout must NEVER be classified as unix.EBUSY: %v", err)
		}
		if elapsed > 300*time.Millisecond {
			t.Fatalf("forceRebuildTarget blocked %v past 60ms ctx deadline", elapsed)
		}
	})

	t.Run("reused_ebusy_retries_fresh_unique_noop_before_permanent", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()

		sharedProg := &ebpf.Program{}
		freshProg := &ebpf.Program{}
		r := newGraceReaper(root, "", DefaultReapInterval, zap.NewNop())
		sharedPath := r.sharedNoopProgPath("unix_dgram_sendmsg")
		if err := os.MkdirAll(filepath.Dir(sharedPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(sharedPath, []byte("shared"), 0o600); err != nil {
			t.Fatal(err)
		}

		var freshErr error
		r.loadNoop = func(string) (*ebpf.Program, error) { return sharedProg, nil }
		r.newNoopProgFn = func(*ebpf.ProgramSpec) (*ebpf.Program, error) { return freshProg, nil }
		r.closeNoopFn = func(*ebpf.Program) error { return nil }
		r.pinUniqueNoopFn = func(_ *ebpf.Program, fn string) (string, error) {
			uDir := r.uniqueNoopDirPath(fn)
			if err := os.MkdirAll(uDir, 0o755); err != nil {
				return "", err
			}
			return uDir, os.WriteFile(filepath.Join(uDir, uniqueNoopProgName), []byte("unique"), 0o600)
		}
		r.attachNoopFn = func(p *ebpf.Program) (io.Closer, error) {
			if p == sharedProg {
				return nil, unix.EBUSY // busy shared pin
			}
			if freshErr != nil {
				return nil, freshErr
			}
			return nopCloser{}, nil
		}

		// Case 1: shared pin hits EBUSY, fresh unique no-op succeeds -> NOT permanent EBUSY!
		if err := r.forceRebuildTarget(context.Background(), "unix_dgram_sendmsg"); err != nil {
			t.Fatalf("expected fresh unique fallback to succeed when only shared pin was busy: %v", err)
		}
		if _, err := os.Stat(sharedPath); err != nil {
			t.Fatalf("canonical shared pin %s must NEVER be unlinked on fallback: %v", sharedPath, err)
		}

		// Case 2: BOTH shared pin AND fresh unique no-op return EBUSY -> genuine permanent stale trampoline!
		freshErr = unix.EBUSY
		err := r.forceRebuildTarget(context.Background(), "unix_dgram_sendmsg")
		if !errors.Is(err, unix.EBUSY) {
			t.Fatalf("expected unix.EBUSY when fresh unique no-op also hit EBUSY, got: %v", err)
		}
	})

	t.Run("linux_510_enoent_falls_back_to_unique_pin_and_reaps_via_kallsyms", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()
		const key = uint64(6442555249)
		const preAddr = uint64(0xffffffffc0100000)
		const uniqueAddr = uint64(0xffffffffc0200000)

		sharedProg := &ebpf.Program{}
		freshProg := &ebpf.Program{}
		curTramps := map[uint64][]uint64{key: {preAddr}}

		var uniquePinnedPath string
		r := newGraceReaper(root, "", DefaultReapInterval, zap.NewNop())
		sharedPath := r.sharedNoopProgPath("unix_dgram_sendmsg")
		if err := os.MkdirAll(filepath.Dir(sharedPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(sharedPath, []byte("shared"), 0o600); err != nil {
			t.Fatal(err)
		}
		r.loadNoop = func(string) (*ebpf.Program, error) { return sharedProg, nil }
		r.newNoopProgFn = func(*ebpf.ProgramSpec) (*ebpf.Program, error) { return freshProg, nil }
		r.closeNoopFn = func(*ebpf.Program) error { return nil }
		r.pinUniqueNoopFn = func(_ *ebpf.Program, fn string) (string, error) {
			uDir := r.uniqueNoopDirPath(fn)
			if err := os.MkdirAll(uDir, 0o755); err != nil {
				return "", err
			}
			uniquePinnedPath = uDir
			return uDir, os.WriteFile(filepath.Join(uDir, uniqueNoopProgName), []byte("unique510"), 0o600)
		}
		r.dynamicTrampImageFn = func() bool { return true }
		r.kallsymsSysctlFn = func() bool { return true }
		r.funcKeysFn = func(string) (map[uint64]struct{}, map[uint32]struct{}) {
			return map[uint64]struct{}{key: {}}, nil
		}
		r.readKallsymsFn = func() (map[uint64][]uint64, bool, error) { return curTramps, true, nil }
		r.attachNoopFn = func(p *ebpf.Program) (io.Closer, error) {
			if p == sharedProg {
				return nil, unix.ENOENT // Linux 5.10-5.12 cannot re-attach
			}
			// Attaching fresh unique no-op creates uniqueAddr in kallsyms.
			curTramps = map[uint64][]uint64{key: {preAddr, uniqueAddr}}
			return nopCloser{}, nil
		}

		if err := r.forceRebuildTarget(context.Background(), "unix_dgram_sendmsg"); err != nil {
			t.Fatalf("5.10 ENOENT fallback failed: %v", err)
		}
		if uniquePinnedPath == "" {
			t.Fatal("expected unique fallback pin to be created")
		}
		if _, err := os.Stat(uniquePinnedPath); err != nil {
			t.Fatalf("unique fallback pin missing immediately after attach: %v", err)
		}

		// Round while uniqueAddr is STILL listed in kallsyms -> MUST NOT unlink!
		r.round()
		if _, err := os.Stat(uniquePinnedPath); err != nil {
			t.Fatalf("unique fallback pin unlinked while its snapshotted image was still in kallsyms: %v", err)
		}

		// Once uniqueAddr clears from kallsyms -> unique fallback pin is safely unlinked!
		curTramps = map[uint64][]uint64{key: {preAddr}}
		r.round()
		if _, err := os.Stat(uniquePinnedPath); !os.IsNotExist(err) {
			t.Fatalf("unique fallback pin not reaped after its image left kallsyms: err=%v", err)
		}
		// Canonical shared pin stays untouched.
		if _, err := os.Stat(sharedPath); err != nil {
			t.Fatalf("canonical shared pin wrongly removed: %v", err)
		}
	})
}

type closeFunc func() error

func (f closeFunc) Close() error { return f() }

func TestSweepDeadGraceDirsEndToEndOnFakeBPFFS(t *testing.T) {
	resetStateForTest(t)
	fakeMount := t.TempDir()
	t.Setenv(EnvHostBPFFS, fakeMount)
	t.Setenv(EnvGraceTestTag, "")

	origValidate := validateHostBPFFSPathFn
	validateHostBPFFSPathFn = func(path string, _ bool) error {
		if path != fakeMount {
			return fmt.Errorf("unexpected mount path %s", path)
		}
		return nil
	}
	t.Cleanup(func() { validateHostBPFFSPathFn = origValidate })

	// 1. When <host-bpffs>/keploy-grace does not exist, SweepDeadGraceDirs
	//    must return cleanly without creating it.
	SweepDeadGraceDirs(context.Background(), zap.NewNop(), ModeNative)
	graceRoot := filepath.Join(fakeMount, GraceRootSubdir)
	if _, err := os.Stat(graceRoot); !os.IsNotExist(err) {
		t.Fatalf("SweepDeadGraceDirs created %s when absent: err=%v", graceRoot, err)
	}

	// 2. Seed dead prod + dead test dirs (already past pass-1 settle), a locked
	//    live dir, and reaper-noops/.
	if err := os.MkdirAll(filepath.Join(graceRoot, ReaperNoopsSubdir), 0o755); err != nil {
		t.Fatal(err)
	}
	noopPin := filepath.Join(graceRoot, ReaperNoopsSubdir, "unix_dgram_sendmsg"+reaperNoopProgSuffix)
	if err := os.WriteFile(noopPin, []byte("noop"), 0o600); err != nil {
		t.Fatal(err)
	}
	deadDirs := []string{
		filepath.Join(graceRoot, GraceDirPrefix+"dead-a"),
		filepath.Join(graceRoot, GraceDirPrefix+"dead-b"),
		filepath.Join(graceRoot, GraceTestDirPrefix+"ci-dead"),
		filepath.Join(graceRoot, "grace-test-legacy-dead"),
	}
	store := autoStateStore{}
	for _, d := range deadDirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "000001-p"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := store.writeState(d, reaperState{
			Flags:           stateDeadPass1,
			FirstSeenBootNs: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	liveDir := filepath.Join(graceRoot, GraceDirPrefix+"live-agent")
	if err := os.MkdirAll(liveDir, 0o755); err != nil {
		t.Fatal(err)
	}
	liveFD, err := unix.Open(liveDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(liveFD, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = unix.Close(liveFD)
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(liveFD) })

	SweepDeadGraceDirs(context.Background(), zap.NewNop(), ModeNative)

	for _, d := range deadDirs {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Fatalf("SweepDeadGraceDirs did not reap dead dir %s: err=%v", d, err)
		}
	}
	if _, err := os.Stat(liveDir); err != nil {
		t.Fatalf("SweepDeadGraceDirs wrongly touched locked live dir %s: %v", liveDir, err)
	}
	if _, err := os.Stat(noopPin); err != nil {
		t.Fatalf("SweepDeadGraceDirs wrongly removed shared noop pin %s: %v", noopPin, err)
	}
	if got := DeadGraceDirCount(); got != 0 {
		t.Fatalf("DeadGraceDirCount() = %d after full sweep, want 0", got)
	}
}

func TestCleanupAnchorsRefusesLiveAndReapsDeadTestDirs(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()

	deadTest := filepath.Join(root, GraceTestDirPrefix+"leftover")
	deadLegacyTest := filepath.Join(root, "grace-test-leftover")
	liveTest := filepath.Join(root, GraceTestDirPrefix+"live")
	for _, d := range []string{deadTest, deadLegacyTest, liveTest} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "000001-p"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if !hasAnyDeadGraceDir(root) {
		t.Fatal("hasAnyDeadGraceDir returned false when dead test dirs exist")
	}

	liveFD, err := unix.Open(liveTest, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(liveFD, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = unix.Close(liveFD)
		t.Fatal(err)
	}

	// Live flock-held test dir must make cleanupAnchorsInRoot refuse.
	if err := cleanupAnchorsInRoot(context.Background(), zap.NewNop(), root, time.Second, nil); err == nil {
		_ = unix.Close(liveFD)
		t.Fatal("cleanupAnchorsInRoot succeeded while a live flock-held test dir existed")
	}

	// Release lock: now all three test dirs are dead and must be reaped by
	// sweepDeadGraceDirsInRoot (used by reapDeadDirsIdle / keploy agent cleanup)
	// without creating any temporary grace2-* directory.
	_ = unix.Close(liveFD)
	sweepDeadGraceDirsInRoot(context.Background(), root, 5*time.Second, 5*time.Millisecond, zap.NewNop(), func(r *graceReaper) {
		r.deadOwnerSettle = 10 * time.Millisecond
	})

	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected 0 dirs left after idle test-dir cleanup, got %d", len(entries))
	}
}

func TestReaperStatsBatchChunksAtFDBudget(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()

	const numDirs = 7
	const batchCap = 3
	const key = uint64(6442555249)
	store := autoStateStore{}
	for i := 0; i < numDirs; i++ {
		d := filepath.Join(root, fmt.Sprintf("%schunk-%02d", GraceDirPrefix, i))
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "000001-p"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := store.writeState(d, reaperState{
			Flags:           stateDeadPass1,
			FirstSeenBootNs: 100,
		}); err != nil {
			t.Fatal(err)
		}
	}

	var enableStatsCalls atomic.Int32
	r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
	r.maxStatsBatchDirs = batchCap
	r.statsProbeWait = 10 * time.Millisecond
	r.kallsymsSysctlFn = func() bool { return false }
	r.inspectTargetsFn = func(string) (dirTargets, error) {
		return dirTargets{keyToFunc: map[uint64]string{key: "unix_dgram_sendmsg"}}, nil
	}
	r.rebuildTargetFn = func(string) error { return nil }
	r.enableStatsFn = func() (io.Closer, error) {
		enableStatsCalls.Add(1)
		return nopCloser{}, nil
	}
	r.runCntFn = func(string) (uint64, error) { return 42, nil }

	r.round()

	// 7 dirs with batch cap 3 -> 3 chunks (3 + 3 + 1), never holding >3 dir FDs at once.
	if got := enableStatsCalls.Load(); got != 3 {
		t.Fatalf("enableStatsCalls = %d for %d dirs at cap %d, want 3", got, numDirs, batchCap)
	}
	if got := DeadGraceDirCount(); got != 0 {
		t.Fatalf("DeadGraceDirCount() = %d, want 0", got)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected all %d chunked dirs reaped, %d remain", numDirs, len(entries))
	}
}

// TestRoundReapUniqueNoopReadsFreshKallsymsNotPreRebuildCache proves NB1 is
// closed across all three unique-fallback triggers inside a real reaper round:
// a unique fallback no-op created during pass-2 / case-2 rebuild MUST NOT be
// unlinked at the end of that same round while its post-attach trampoline image
// is still listed in /proc/kallsyms, and IS reaped by a later round (even by a
// fresh graceReaper instance) once kallsyms proves the image is gone.
func TestRoundReapUniqueNoopReadsFreshKallsymsNotPreRebuildCache(t *testing.T) {
	const (
		fn         = "unix_dgram_sendmsg"
		key        = uint64(6442555249)
		deadAddr   = uint64(0xffffffffc0100000)
		uniqueAddr = uint64(0xffffffffc0200000)
	)
	cases := []struct {
		name      string
		cleanSnap bool
		sharedErr error
	}{
		{"sigkill_dir_510_enoent", false, unix.ENOENT},
		{"sigkill_dir_reused_ebusy", false, unix.EBUSY},
		{"clean_snapshot_510_enoent", true, unix.ENOENT},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetStateForTest(t)
			root := t.TempDir()
			deadDir := filepath.Join(root, GraceDirPrefix+"dead-nb1")
			if err := os.Mkdir(deadDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(deadDir, "000001-p"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			store := autoStateStore{}
			nowNs := uint64(100 * time.Second)
			if tc.cleanSnap {
				if err := store.writeSnapshot(deadDir, []trampImageRef{{Key: key, Addr: deadAddr}}); err != nil {
					t.Fatal(err)
				}
				if err := store.writeState(deadDir, reaperState{
					Flags:           stateCleanSnapshot,
					SnapshotCount:   1,
					FirstSeenBootNs: nowNs - uint64(10*time.Second),
				}); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := store.writeState(deadDir, reaperState{
					Flags:           stateDeadPass1,
					FirstSeenBootNs: nowNs - uint64(10*time.Second),
				}); err != nil {
					t.Fatal(err)
				}
			}

			sharedProg := &ebpf.Program{}
			freshProg := &ebpf.Program{}
			sharedPath := filepath.Join(root, ReaperNoopsSubdir, sanitizeToken(fn)+reaperNoopProgSuffix)
			if err := os.MkdirAll(filepath.Dir(sharedPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(sharedPath, []byte("shared"), 0o600); err != nil {
				t.Fatal(err)
			}

			curTramps := map[uint64][]uint64{key: {deadAddr}}
			var createdUniqueDir string
			wireReaper := func() *graceReaper {
				r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
				r.deadOwnerSettle = DefaultDeadOwnerSettle
				r.bootNowNs = func() uint64 { return nowNs }
				r.dynamicTrampImageFn = func() bool { return true }
				r.kallsymsSysctlFn = func() bool { return true }
				r.readKallsymsFn = func() (map[uint64][]uint64, bool, error) { return curTramps, true, nil }
				r.funcKeysFn = func(string) (map[uint64]struct{}, map[uint32]struct{}) {
					return map[uint64]struct{}{key: {}}, nil
				}
				r.inspectTargetsFn = func(string) (dirTargets, error) {
					return dirTargets{keyToFunc: map[uint64]string{key: fn}}, nil
				}
				r.loadNoop = func(string) (*ebpf.Program, error) { return sharedProg, nil }
				r.newNoopProgFn = func(*ebpf.ProgramSpec) (*ebpf.Program, error) { return freshProg, nil }
				r.closeNoopFn = func(*ebpf.Program) error { return nil }
				r.pinUniqueNoopFn = func(_ *ebpf.Program, target string) (string, error) {
					uDir := r.uniqueNoopDirPath(target)
					if err := os.MkdirAll(uDir, 0o755); err != nil {
						return "", err
					}
					createdUniqueDir = uDir
					return uDir, os.WriteFile(filepath.Join(uDir, uniqueNoopProgName), []byte("u"), 0o600)
				}
				r.attachNoopFn = func(p *ebpf.Program) (io.Closer, error) {
					if p == sharedProg {
						return nil, tc.sharedErr
					}
					// Attaching fresh unique no-op publishes uniqueAddr into kallsyms.
					curTramps = map[uint64][]uint64{key: {deadAddr, uniqueAddr}}
					return nopCloser{}, nil
				}
				return r
			}

			r1 := wireReaper()
			res1 := r1.roundWithContextDetailed(context.Background())
			if createdUniqueDir == "" {
				t.Fatal("expected unique fallback no-op dir to be created during round")
			}
			// NB1: uniqueAddr is STILL listed in fresh kallsyms -> MUST NOT unlink!
			if _, err := os.Stat(createdUniqueDir); err != nil {
				t.Fatalf("unique no-op dir %s was unlinked while its image %#x is still listed in kallsyms: %v", createdUniqueDir, uniqueAddr, err)
			}
			if !res1.pendingWork {
				t.Fatal("expected pendingWork=true while unique no-op image is still listed in kallsyms")
			}

			// NB2 cross-process persistence: a BRAND-NEW graceReaper instance
			// (no shared memory with r1) sees uniqueAddr gone and reaps it!
			curTramps = map[uint64][]uint64{}
			r2 := wireReaper()
			r2.round()
			if _, err := os.Stat(createdUniqueDir); !os.IsNotExist(err) {
				t.Fatalf("fresh graceReaper did not reap persisted unique no-op dir %s after image cleared: err=%v", createdUniqueDir, err)
			}
			if _, err := os.Stat(deadDir); !os.IsNotExist(err) {
				t.Fatalf("deadDir %s not reaped after kallsyms cleared: err=%v", deadDir, err)
			}
		})
	}

	// No-rebuild subtest: even when NO forced rebuild runs during the round
	// (an earlier dead grace dir reads empty kallsyms and reaps cleanly without
	// rebuilding), a detached unique no-op dir created mid-round by another
	// agent MUST be judged against a fresh kallsyms read taken after locking
	// that unique dir, never against the earlier directory's read.
	t.Run("no_rebuild_external_unique_dir_mid_round", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()
		const (
			fnA  = "tcp_sendmsg"
			keyA = uint64(6442500001)
		)
		store := autoStateStore{}
		nowNs := uint64(1000 * time.Second)
		dirA := filepath.Join(root, GraceDirPrefix+"a-dead")
		if err := os.Mkdir(dirA, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dirA, "000001-p"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := store.writeState(dirA, reaperState{
			Flags:           stateDeadPass1,
			FirstSeenBootNs: nowNs - uint64(10*time.Second),
		}); err != nil {
			t.Fatal(err)
		}

		var ksMu sync.Mutex
		ks := map[uint64][]uint64{}
		readKS := func() map[uint64][]uint64 {
			ksMu.Lock()
			defer ksMu.Unlock()
			out := make(map[uint64][]uint64, len(ks))
			for k, a := range ks {
				out[k] = append([]uint64(nil), a...)
			}
			return out
		}

		uDir := filepath.Join(root, ReaperNoopsSubdir, uniqueNoopDirPrefix+sanitizeToken(fn)+"-ext-norebuild")
		r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
		r.bootNowNs = func() uint64 { return nowNs }
		r.dynamicTrampImageFn = func() bool { return true }
		r.kallsymsSysctlFn = func() bool { return true }
		r.inspectTargetsFn = func(string) (dirTargets, error) {
			return dirTargets{
				funcs:     map[string]struct{}{fnA: {}},
				keyToFunc: map[uint64]string{keyA: fnA},
			}, nil
		}
		r.rebuildTargetFn = func(string) error {
			t.Error("unexpected rebuildTargetFn call in no-rebuild subtest")
			return nil
		}
		var reads atomic.Int32
		r.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
			out := readKS()
			if reads.Add(1) == 1 {
				ksMu.Lock()
				ks[key] = append(ks[key], uniqueAddr)
				ksMu.Unlock()
				if err := os.MkdirAll(uDir, 0o755); err != nil {
					t.Error(err)
				}
				if err := os.WriteFile(filepath.Join(uDir, uniqueNoopProgName), []byte("u"), 0o600); err != nil {
					t.Error(err)
				}
				if err := store.writeSnapshot(uDir, []trampImageRef{{Key: key, Addr: uniqueAddr}}); err != nil {
					t.Error(err)
				}
				if err := store.writeState(uDir, reaperState{
					Flags:           stateUniqueDetached,
					SnapshotCount:   1,
					FirstSeenBootNs: nowNs,
				}); err != nil {
					t.Error(err)
				}
			}
			return out, true, nil
		}

		res := r.roundWithContextDetailed(context.Background())
		if reads.Load() < 2 {
			t.Fatalf("expected unique reap to read kallsyms fresh after dirA read (reads=%d)", reads.Load())
		}
		if _, err := os.Stat(uDir); err != nil {
			t.Fatalf("detached unique dir removed while its snapshotted image is still listed in kallsyms: %v", err)
		}
		if !res.pendingWork {
			t.Fatal("expected pendingWork=true while external unique dir image is still listed")
		}

		ksMu.Lock()
		ks[key] = nil
		ksMu.Unlock()
		r.round()
		if _, err := os.Stat(uDir); !os.IsNotExist(err) {
			t.Fatalf("expected external unique dir to be reaped once its image cleared, err=%v", err)
		}
	})
}

// TestUniqueFallbackNoopPersistsAcrossReapersAndReapsBoundedOn510 proves NB2
// is closed on Linux 5.10 / hidden-kallsyms containers:
//  1. A single un-evicted unique no-op (no subsequent rebuild, e.g. failslab
//     idle -ENOMEM) is NEVER reaped on flat run_cnt alone.
//  2. Each subsequent rebuild on the same function marks older detached unique
//     dirs evicted so batched BPF_ENABLE_STATS flat run_cnt reaps them across
//     5 independent agent runs, bounding unique dirs to <= 1 forever.
//  3. Rising run_cnt on an evicted unique dir still fails closed (keeps pin).
func TestUniqueFallbackNoopPersistsAcrossReapersAndReapsBoundedOn510(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()
	const fn = "unix_dgram_sendmsg"

	sharedProg := &ebpf.Program{}
	sharedPath := filepath.Join(root, ReaperNoopsSubdir, sanitizeToken(fn)+reaperNoopProgSuffix)
	if err := os.MkdirAll(filepath.Dir(sharedPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sharedPath, []byte("shared"), 0o600); err != nil {
		t.Fatal(err)
	}

	nowNs := uint64(100 * time.Second)
	var risingDir string
	var risingCalls atomic.Int32

	makeReaper := func() *graceReaper {
		r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
		r.deadOwnerSettle = 0
		r.statsProbeWait = 5 * time.Millisecond
		r.bootNowNs = func() uint64 { return nowNs }
		r.dynamicTrampImageFn = func() bool { return false } // 5.10 static trampoline / hidden kallsyms
		r.kallsymsSysctlFn = func() bool { return false }
		r.inspectTargetsFn = func(string) (dirTargets, error) {
			return dirTargets{funcs: map[string]struct{}{fn: {}}}, nil
		}
		r.loadNoop = func(string) (*ebpf.Program, error) { return sharedProg, nil }
		r.newNoopProgFn = func(*ebpf.ProgramSpec) (*ebpf.Program, error) { return &ebpf.Program{}, nil }
		r.closeNoopFn = func(*ebpf.Program) error { return nil }
		r.pinUniqueNoopFn = func(_ *ebpf.Program, target string) (string, error) {
			uDir := r.uniqueNoopDirPath(target)
			if err := os.MkdirAll(uDir, 0o755); err != nil {
				return "", err
			}
			return uDir, os.WriteFile(filepath.Join(uDir, uniqueNoopProgName), []byte("u"), 0o600)
		}
		r.attachNoopFn = func(p *ebpf.Program) (io.Closer, error) {
			if p == sharedProg {
				return nil, unix.ENOENT
			}
			return nopCloser{}, nil
		}
		r.enableStatsFn = func() (io.Closer, error) { return nopCloser{}, nil }
		r.runCntFn = func(dirPath string) (uint64, error) {
			if risingDir != "" && dirPath == risingDir {
				return uint64(risingCalls.Add(1)), nil
			}
			return 7, nil
		}
		return r
	}

	listUniqueDirs := func() []string {
		entries, err := os.ReadDir(filepath.Join(root, ReaperNoopsSubdir))
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range entries {
			if e.IsDir() && strings.HasPrefix(e.Name(), uniqueNoopDirPrefix) {
				out = append(out, filepath.Join(root, ReaperNoopsSubdir, e.Name()))
			}
		}
		return out
	}

	addDeadDir := func(tag string) {
		d := filepath.Join(root, GraceDirPrefix+tag)
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "000001-p"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := (autoStateStore{}).writeState(d, reaperState{Flags: stateDeadPass1, FirstSeenBootNs: nowNs}); err != nil {
			t.Fatal(err)
		}
	}

	// Run 1: creates u-1; NOT evicted yet -> must stay pinned even across another idle round!
	addDeadDir("run1")
	makeReaper().round()
	u1 := listUniqueDirs()
	if len(u1) != 1 {
		t.Fatalf("after run 1 expected 1 un-evicted unique dir, got %d (%v)", len(u1), u1)
	}
	makeReaper().round()
	if got := listUniqueDirs(); len(got) != 1 {
		t.Fatalf("un-evicted unique dir must NEVER be reaped on flat run_cnt alone, got %d (%v)", len(got), got)
	}

	// Run 2 with rising run_cnt on u1: u1 is marked evicted, but rising run_cnt fails closed!
	risingDir = u1[0]
	addDeadDir("run2")
	makeReaper().round()
	if _, err := os.Stat(u1[0]); err != nil {
		t.Fatalf("evicted unique dir with rising run_cnt was wrongly removed: %v", err)
	}
	risingDir = ""

	// Runs 3..5 (brand-new reaper per run): all older evicted dirs are reaped; <= 1 remains!
	for i := 3; i <= 5; i++ {
		nowNs += uint64(5 * time.Second)
		addDeadDir(fmt.Sprintf("run%d", i))
		makeReaper().round()
		if got := listUniqueDirs(); len(got) > 1 {
			t.Fatalf("run %d leaked unique dirs: %d remain (%v), want <= 1", i, len(got), got)
		}
	}
}

// TestSelfReapFailClosedOnRebuildErrorAndCtxCancel deterministically closes
// S-R2-1 (killing B1_rebuild_err_reaps and B1_ctxdone_reaps without timing
// dependence).
func TestSelfReapFailClosedOnRebuildErrorAndCtxCancel(t *testing.T) {
	const (
		fn   = "unix_dgram_sendmsg"
		key  = uint64(6442555249)
		addr = uint64(0xffffffffc0300000)
	)
	newFixture := func(t *testing.T) (*graceOwner, string) {
		t.Helper()
		resetStateForTest(t)
		root := t.TempDir()
		owner, err := openGraceOwnerInRoot(root, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = unix.Close(owner.lockFD) })
		if err := os.WriteFile(filepath.Join(owner.dir, "000001-p"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		owner.attachedKeys = map[uint64]struct{}{key: {}}
		owner.attachedFuncs = map[string]bool{fn: true}
		owner.keyToAttachedFunc = map[uint64]string{key: fn}
		owner.reaper.dynamicTrampImageFn = func() bool { return true }
		owner.reaper.kallsymsSysctlFn = func() bool { return true }
		owner.selfReapPollInterval = 5 * time.Millisecond
		return owner, root
	}

	t.Run("rebuild_error_keeps_dir", func(t *testing.T) {
		owner, _ := newFixture(t)
		owner.anchoredFuncs = map[string]bool{fn: true}
		owner.reaper.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
			return map[uint64][]uint64{key: {addr}}, true, nil
		}
		var rebuildCalled atomic.Bool
		owner.reaper.rebuildTargetFn = func(string) error {
			rebuildCalled.Store(true)
			return errors.New("injected rebuild failure")
		}
		if owner.trySelfReap(context.Background(), []trampImageRef{{Key: key, Addr: addr}}, zap.NewNop()) {
			t.Fatal("trySelfReap returned true despite rebuild error")
		}
		if !rebuildCalled.Load() {
			t.Fatal("expected trySelfReap to invoke rebuildTarget for anchored surviving func")
		}
		if _, err := os.Stat(owner.dir); err != nil {
			t.Fatalf("grace dir removed after rebuild error: %v", err)
		}
	})

	t.Run("ctx_canceled_mid_poll_keeps_dir", func(t *testing.T) {
		owner, _ := newFixture(t)
		owner.selfReapPollInterval = 2 * time.Second
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var calls atomic.Int32
		owner.reaper.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
			if calls.Add(1) == 1 {
				// Cancel while trySelfReap is blocked inside select on <-reapCtx.Done().
				go func() {
					time.Sleep(30 * time.Millisecond)
					cancel()
				}()
			}
			return map[uint64][]uint64{key: {addr}}, true, nil
		}
		if owner.trySelfReap(ctx, []trampImageRef{{Key: key, Addr: addr}}, zap.NewNop()) {
			t.Fatal("trySelfReap returned true after ctx cancellation")
		}
		if _, err := os.Stat(owner.dir); err != nil {
			t.Fatalf("grace dir removed after ctx cancellation: %v", err)
		}
	})
}

// TestCountPinnedProgsReadDirErrorFailsClosed closes S-R2-2: a transient
// ReadDir failure (e.g. ENOMEM/EMFILE) must NEVER be misread as 0 pinned progs
// in either trySelfReap or processDeadDir.
func TestCountPinnedProgsReadDirErrorFailsClosed(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()

	owner, err := openGraceOwnerInRoot(root, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(owner.lockFD) }()
	if err := os.WriteFile(filepath.Join(owner.dir, "000001-p"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	deadDir := filepath.Join(root, GraceDirPrefix+"dead-readdir-err")
	if err := os.Mkdir(deadDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deadDir, "000001-p"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	origReadDir := readDirForCount
	t.Cleanup(func() { readDirForCount = origReadDir })
	readDirForCount = func(dir string) ([]os.DirEntry, error) {
		if dir == owner.dir || dir == deadDir {
			return nil, unix.ENOMEM
		}
		return origReadDir(dir)
	}

	if owner.trySelfReap(context.Background(), nil, zap.NewNop()) {
		t.Fatal("trySelfReap failed open on ReadDir ENOMEM")
	}
	if _, err := os.Stat(owner.dir); err != nil {
		t.Fatalf("owner.dir was removed despite ReadDir ENOMEM: %v", err)
	}

	r := newGraceReaper(root, filepath.Base(owner.dir), DefaultReapInterval, zap.NewNop())
	r.deadOwnerSettle = 0
	r.round()
	if _, err := os.Stat(deadDir); err != nil {
		t.Fatalf("deadDir was removed as empty despite ReadDir ENOMEM: %v", err)
	}
}

// TestEmptyGraceDirYoungGuardProtectsFreshEmptyDir closes S-R2-3 (killing
// mutant S1_no_young_empty_guard): an unlocked brand-new empty grace dir is
// spared until defaultEmptyDirMinAge elapses, then reaped once aged.
func TestEmptyGraceDirYoungGuardProtectsFreshEmptyDir(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()
	freshEmpty := filepath.Join(root, GraceDirPrefix+"fresh-empty")
	if err := os.Mkdir(freshEmpty, 0o755); err != nil {
		t.Fatal(err)
	}

	r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
	r.deadOwnerSettle = DefaultDeadOwnerSettle

	res := r.roundWithContextDetailed(context.Background())
	if _, err := os.Stat(freshEmpty); err != nil {
		t.Fatalf("brand-new empty grace dir was reaped prematurely before defaultEmptyDirMinAge: %v", err)
	}
	if !res.pendingWork {
		t.Fatal("expected pendingWork=true while waiting on young empty dir guard")
	}

	old := time.Now().Add(-defaultEmptyDirMinAge - 2*time.Second)
	if err := os.Chtimes(freshEmpty, old, old); err != nil {
		t.Fatal(err)
	}
	r.round()
	if _, err := os.Stat(freshEmpty); !os.IsNotExist(err) {
		t.Fatalf("aged empty grace dir was not reaped after defaultEmptyDirMinAge: err=%v", err)
	}
}

type stallUniqueInitStateStore struct {
	stateStore
	once    sync.Once
	stalled chan struct{}
	release chan struct{}
}

func (s *stallUniqueInitStateStore) writeState(dir string, st reaperState) error {
	err := s.stateStore.writeState(dir, st)
	if st.Flags == 0 && strings.Contains(dir, string(os.PathSeparator)+ReaperNoopsSubdir+string(os.PathSeparator)+uniqueNoopDirPrefix) {
		s.once.Do(func() {
			close(s.stalled)
			<-s.release
		})
	}
	return err
}

func listUniqueNoopDirsForTest(t *testing.T, root string) []string {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(root, ReaperNoopsSubdir))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		if e.IsDir() && strings.HasPrefix(e.Name(), uniqueNoopDirPrefix) {
			out = append(out, filepath.Join(root, ReaperNoopsSubdir, e.Name()))
		}
	}
	return out
}

func seedSharedNoopFileForTest(t *testing.T, root, fn string) {
	t.Helper()
	p := filepath.Join(root, ReaperNoopsSubdir, sanitizeToken(fn)+reaperNoopProgSuffix)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("shared"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestLiveCreatorUniqueDirNeverEvictedOrReapedBeforeAttach (NB5 / Probe H)
// proves that a live creator stalled > DefaultDeadOwnerSettle between creating
// its unique dir and attaching holds an exclusive flock on its u- dir so
// concurrent evictors skip it and third-agent reapers never unlink its pin.
func TestLiveCreatorUniqueDirNeverEvictedOrReapedBeforeAttach(t *testing.T) {
	const (
		fn         = "unix_dgram_sendmsg"
		key        = uint64(6442555249)
		deadAddr   = uint64(0xffffffffc0100000)
		uniqueAddr = uint64(0xffffffffc0200000)
	)
	for _, tc := range []struct {
		name       string
		visible    bool
		creatorErr error
		evictorErr error
	}{
		{"linux510_static_both_enoent", false, unix.ENOENT, unix.ENOENT},
		{"linux612_visible_reused_ebusy", true, unix.EBUSY, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetStateForTest(t)
			root := t.TempDir()
			seedSharedNoopFileForTest(t, root, fn)

			var clock atomic.Uint64
			clock.Store(uint64(100 * time.Second))
			var ksMu sync.Mutex
			ks := map[uint64][]uint64{key: {deadAddr}}
			readKS := func() (map[uint64][]uint64, bool, error) {
				ksMu.Lock()
				defer ksMu.Unlock()
				out := make(map[uint64][]uint64, len(ks))
				for k, v := range ks {
					out[k] = append([]uint64(nil), v...)
				}
				return out, true, nil
			}
			sharedProg := &ebpf.Program{}
			mkReaper := func(sharedErr error) *graceReaper {
				r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
				r.deadOwnerSettle = DefaultDeadOwnerSettle
				r.statsProbeWait = 5 * time.Millisecond
				r.bootNowNs = clock.Load
				r.dynamicTrampImageFn = func() bool { return tc.visible }
				r.kallsymsSysctlFn = func() bool { return tc.visible }
				r.readKallsymsFn = readKS
				r.funcKeysFn = func(string) (map[uint64]struct{}, map[uint32]struct{}) {
					return map[uint64]struct{}{key: {}}, nil
				}
				r.loadNoop = func(string) (*ebpf.Program, error) { return sharedProg, nil }
				r.newNoopProgFn = func(*ebpf.ProgramSpec) (*ebpf.Program, error) { return &ebpf.Program{}, nil }
				r.closeNoopFn = func(*ebpf.Program) error { return nil }
				r.pinUniqueNoopFn = func(_ *ebpf.Program, target string) (string, error) {
					uDir := r.uniqueNoopDirPath(target)
					if err := os.Mkdir(uDir, 0o755); err != nil {
						return "", err
					}
					return uDir, os.WriteFile(filepath.Join(uDir, uniqueNoopProgName), []byte("u"), 0o600)
				}
				r.attachNoopFn = func(p *ebpf.Program) (io.Closer, error) {
					if p == sharedProg && sharedErr != nil {
						return nil, sharedErr
					}
					return nopCloser{}, nil
				}
				r.enableStatsFn = func() (io.Closer, error) { return nopCloser{}, nil }
				r.runCntFn = func(string) (uint64, error) { return 7, nil }
				return r
			}

			rA := mkReaper(tc.creatorErr)
			rB := mkReaper(tc.evictorErr)
			rC := mkReaper(nil)
			st := &stallUniqueInitStateStore{stateStore: rA.store, stalled: make(chan struct{}), release: make(chan struct{})}
			rA.store = st

			var pinAtAttach atomic.Int32
			var ownDir atomic.Value
			rA.attachNoopFn = func(p *ebpf.Program) (io.Closer, error) {
				if p == sharedProg {
					return nil, tc.creatorErr
				}
				d, _ := ownDir.Load().(string)
				if _, err := os.Stat(filepath.Join(d, uniqueNoopProgName)); d == "" || err != nil {
					pinAtAttach.Store(2)
				} else {
					pinAtAttach.Store(1)
				}
				ksMu.Lock()
				ks[key] = append(ks[key], uniqueAddr)
				ksMu.Unlock()
				return nopCloser{}, nil
			}

			errA := make(chan error, 1)
			go func() { errA <- rA.forceRebuildTarget(context.Background(), fn) }()
			select {
			case <-st.stalled:
			case err := <-errA:
				t.Fatalf("creator rebuild exited before stalling: %v", err)
			}
			created := listUniqueNoopDirsForTest(t, root)
			if len(created) != 1 {
				close(st.release)
				t.Fatalf("expected 1 unique dir, got %v", created)
			}
			ownDir.Store(created[0])

			// Run two evictor rebuilds separated by > DefaultDeadOwnerSettle
			// while the live creator still holds uDir's flock. Without the
			// creator flock, the first rebuild would stamp FirstSeenBootNs and
			// the second would mark it Detached|Evicted.
			if err := rB.forceRebuildTarget(context.Background(), fn); err != nil {
				close(st.release)
				t.Fatalf("first evictor rebuild: %v", err)
			}
			clock.Add(uint64(DefaultDeadOwnerSettle + time.Second))
			if err := rB.forceRebuildTarget(context.Background(), fn); err != nil {
				close(st.release)
				t.Fatalf("second evictor rebuild: %v", err)
			}
			if s, ok, _ := (autoStateStore{}).readState(created[0]); ok && (s.Flags != 0 || s.FirstSeenBootNs != 0) {
				close(st.release)
				t.Fatalf("evictor mutated live creator's flocked u- dir state=%+v, want zero flags/FirstSeenBootNs", s)
			}
			rC.reapPendingUniqueNoops(context.Background())
			if _, err := os.Stat(created[0]); err != nil {
				close(st.release)
				t.Fatalf("third-agent reap removed live creator's flocked u- dir before attach: %v", err)
			}
			close(st.release)
			if err := <-errA; err != nil {
				t.Fatalf("creator rebuild: %v", err)
			}
			if pinAtAttach.Load() != 1 {
				t.Fatalf("creator attached without its pin present (pinAtAttach=%d)", pinAtAttach.Load())
			}
		})
	}
}

// TestDeadCreatorUndetachedUniqueDirSettleTimedFromFirstUnlockedObservation
// proves NB5's dead-creator settle rule and kills mutant NB2_mark_any_age: an
// undetached u- dir whose flock is free (creator died) is NOT marked evicted on
// first unlocked observation; settle is timed strictly from when an observer
// first sees it unlocked.
func TestDeadCreatorUndetachedUniqueDirSettleTimedFromFirstUnlockedObservation(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()
	const fn = "unix_dgram_sendmsg"

	uDir := filepath.Join(root, ReaperNoopsSubdir, uniqueNoopDirPrefix+sanitizeToken(fn)+"-deadcreator")
	if err := os.MkdirAll(uDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(uDir, uniqueNoopProgName), []byte("u"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := autoStateStore{}
	if err := store.writeTargets(uDir, []string{fn}); err != nil {
		t.Fatal(err)
	}
	if err := store.writeState(uDir, reaperState{}); err != nil {
		t.Fatal(err)
	}

	var clock atomic.Uint64
	clock.Store(uint64(100 * time.Second))
	r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
	r.deadOwnerSettle = DefaultDeadOwnerSettle
	r.bootNowNs = clock.Load

	// First unlocked observation at t=100s: stamps FirstSeenBootNs=100s, does NOT mark evicted.
	r.markOlderUniqueNoopsEvicted(fn, "", clock.Load())
	st, ok, err := store.readState(uDir)
	if err != nil || !ok {
		t.Fatalf("readState after first observation: ok=%v err=%v", ok, err)
	}
	if st.Flags != 0 {
		t.Fatalf("undetached dir marked immediately on first observation: flags=%#x, want 0", st.Flags)
	}
	if st.FirstSeenBootNs != uint64(100*time.Second) {
		t.Fatalf("FirstSeenBootNs=%d, want %d", st.FirstSeenBootNs, uint64(100*time.Second))
	}

	// At t=104s (< 5s settle): still must NOT be marked detached or evicted.
	clock.Store(uint64(104 * time.Second))
	r.markOlderUniqueNoopsEvicted(fn, "", clock.Load())
	st, _, _ = store.readState(uDir)
	if st.Flags != 0 {
		t.Fatalf("undetached dir marked before deadOwnerSettle elapsed: flags=%#x, want 0", st.Flags)
	}

	// At t=105s (>= 5s settle after first unlocked observation): now marked Detached|Evicted.
	clock.Store(uint64(105 * time.Second))
	r.markOlderUniqueNoopsEvicted(fn, "", clock.Load())
	st, _, _ = store.readState(uDir)
	if st.Flags&(stateUniqueDetached|stateUniqueEvicted) != (stateUniqueDetached | stateUniqueEvicted) {
		t.Fatalf("undetached dir not marked after deadOwnerSettle elapsed: flags=%#x", st.Flags)
	}
}

// TestUniqueReapReadsKallsymsStrictlyAfterReadingDirState (NB6 / Probe I)
// proves that reapPendingUniqueNoops locks and reads every candidate dir's
// state BEFORE calling readFreshKallsyms(), so a creator attaching and writing
// stateUniqueDetached concurrently with the kallsyms read can NEVER be judged
// against a pre-attach snapshot.
func TestUniqueReapReadsKallsymsStrictlyAfterReadingDirState(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()
	const (
		fn       = "unix_dgram_sendmsg"
		key      = uint64(6442555249)
		oldAddr  = uint64(0xffffffffc0100000)
		newAddr  = uint64(0xffffffffc0200000)
		dir1Name = "u-unix_dgram_sendmsg-0001-already"
		dir2Name = "u-unix_dgram_sendmsg-0002-race"
	)

	store := autoStateStore{}
	// uDir1 is already detached with oldAddr listed, guaranteeing Path 1 runs
	// readFreshKallsyms() during reapPendingUniqueNoops.
	uDir1 := filepath.Join(root, ReaperNoopsSubdir, dir1Name)
	uDir2 := filepath.Join(root, ReaperNoopsSubdir, dir2Name)
	for _, d := range []string{uDir1, uDir2} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, uniqueNoopProgName), []byte("u"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := store.writeTargets(d, []string{fn}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.writeSnapshot(uDir1, []trampImageRef{{Key: key, Addr: oldAddr}}); err != nil {
		t.Fatal(err)
	}
	if err := store.writeState(uDir1, reaperState{
		Flags:           stateUniqueDetached,
		FirstSeenBootNs: uint64(100 * time.Second),
		SnapshotCount:   1,
	}); err != nil {
		t.Fatal(err)
	}
	// uDir2 starts undetached (creator has not yet attached/detached when Pass 1 scans).
	if err := store.writeState(uDir2, reaperState{}); err != nil {
		t.Fatal(err)
	}

	var ksMu sync.Mutex
	ks := map[uint64][]uint64{key: {oldAddr}}
	r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
	r.bootNowNs = func() uint64 { return uint64(101 * time.Second) }
	r.dynamicTrampImageFn = func() bool { return true }
	r.kallsymsSysctlFn = func() bool { return true }
	var interleaved atomic.Bool
	r.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
		// Return the pre-attach snapshot (missing newAddr), while simulating a
		// concurrent creator finishing attach+detach on uDir2 right at this point.
		ksMu.Lock()
		snap := map[uint64][]uint64{key: append([]uint64(nil), ks[key]...)}
		ks[key] = append(ks[key], newAddr)
		ksMu.Unlock()
		if err := store.writeSnapshot(uDir2, []trampImageRef{{Key: key, Addr: newAddr}}); err != nil {
			t.Errorf("writeSnapshot uDir2: %v", err)
		}
		if err := store.writeState(uDir2, reaperState{
			Flags:           stateUniqueDetached,
			FirstSeenBootNs: uint64(101 * time.Second),
			SnapshotCount:   1,
		}); err != nil {
			t.Errorf("writeState uDir2: %v", err)
		}
		interleaved.Store(true)
		return snap, true, nil
	}

	r.reapPendingUniqueNoops(context.Background())
	if !interleaved.Load() {
		t.Fatal("expected readKallsymsFn to run for uDir1 and interleave uDir2")
	}
	if _, err := os.Stat(uDir2); err != nil {
		t.Fatalf("NB6 TOCTOU: reapPendingUniqueNoops unlinked uDir2 against a pre-attach kallsyms snapshot while newAddr is still listed: %v", err)
	}
}

// TestMarkOlderUniqueNoopsEvictedOnlyMarksMatchingFunction kills mutant
// NB2_mark_other_fn: attaching on fnA MUST NOT mark fnB's unique dir evicted.
func TestMarkOlderUniqueNoopsEvictedOnlyMarksMatchingFunction(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()
	const (
		fnA = "unix_dgram_sendmsg"
		fnB = "unix_stream_sendmsg"
	)
	store := autoStateStore{}
	mkDetached := func(fn, suffix string) string {
		d := filepath.Join(root, ReaperNoopsSubdir, uniqueNoopDirPrefix+sanitizeToken(fn)+"-"+suffix)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, uniqueNoopProgName), []byte("u"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := store.writeTargets(d, []string{fn}); err != nil {
			t.Fatal(err)
		}
		if err := store.writeState(d, reaperState{Flags: stateUniqueDetached, FirstSeenBootNs: uint64(50 * time.Second)}); err != nil {
			t.Fatal(err)
		}
		return d
	}
	uA := mkDetached(fnA, "a1")
	uB := mkDetached(fnB, "b1")

	r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
	r.bootNowNs = func() uint64 { return uint64(100 * time.Second) }
	r.dynamicTrampImageFn = func() bool { return false }
	r.enableStatsFn = func() (io.Closer, error) { return nopCloser{}, nil }
	r.runCntFn = func(string) (uint64, error) { return 0, nil }
	r.statsProbeWait = 5 * time.Millisecond

	r.markOlderUniqueNoopsEvicted(fnA, "", r.bootNowNs())

	stA, _, _ := store.readState(uA)
	stB, _, _ := store.readState(uB)
	if stA.Flags&stateUniqueEvicted == 0 {
		t.Fatalf("fnA unique dir not marked evicted: flags=%#x", stA.Flags)
	}
	if stB.Flags&stateUniqueEvicted != 0 {
		t.Fatalf("SAFETY BUG: attach on %s wrongly marked %s unique dir evicted (flags=%#x)", fnA, fnB, stB.Flags)
	}

	r.reapPendingUniqueNoops(context.Background())
	if _, err := os.Stat(uA); !os.IsNotExist(err) {
		t.Fatalf("expected evicted %s dir to be reaped, err=%v", fnA, err)
	}
	if _, err := os.Stat(uB); err != nil {
		t.Fatalf("SAFETY BUG: un-evicted %s dir was unlinked after rebuild of %s: %v", fnB, fnA, err)
	}
}

// TestUniqueReapWaitsSlotReuseWindowBeforePath2Fallback kills mutant
// NB2_no_slotreuse_wait: when a detached+evicted unique dir's snapshot image
// is STILL listed in fresh kallsyms, reapPendingUniqueNoops MUST wait >= 2s
// after LastProbeBootNs before falling through to Path 2 stats proof.
func TestUniqueReapWaitsSlotReuseWindowBeforePath2Fallback(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()
	const (
		fn   = "unix_dgram_sendmsg"
		key  = uint64(6442555249)
		addr = uint64(0xffffffffc0200000)
	)
	store := autoStateStore{}
	uDir := filepath.Join(root, ReaperNoopsSubdir, uniqueNoopDirPrefix+sanitizeToken(fn)+"-slotreuse")
	if err := os.MkdirAll(uDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(uDir, uniqueNoopProgName), []byte("u"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.writeTargets(uDir, []string{fn}); err != nil {
		t.Fatal(err)
	}
	if err := store.writeSnapshot(uDir, []trampImageRef{{Key: key, Addr: addr}}); err != nil {
		t.Fatal(err)
	}
	if err := store.writeState(uDir, reaperState{
		Flags:           stateUniqueDetached | stateUniqueEvicted,
		FirstSeenBootNs: uint64(90 * time.Second),
		LastProbeBootNs: uint64(100 * time.Second),
		SnapshotCount:   1,
	}); err != nil {
		t.Fatal(err)
	}

	var clock atomic.Uint64
	clock.Store(uint64(101 * time.Second)) // 1s < 2s slot-reuse wait
	statsCalled := 0
	r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
	r.bootNowNs = clock.Load
	r.dynamicTrampImageFn = func() bool { return true }
	r.kallsymsSysctlFn = func() bool { return true }
	r.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
		return map[uint64][]uint64{key: {addr}}, true, nil
	}
	r.enableStatsFn = func() (io.Closer, error) {
		statsCalled++
		return nopCloser{}, nil
	}
	r.runCntFn = func(string) (uint64, error) { return 3, nil }
	r.statsProbeWait = 5 * time.Millisecond

	pw := r.reapPendingUniqueNoops(context.Background())
	if !pw {
		t.Fatal("expected pendingWork=true during 2s slot-reuse wait")
	}
	if statsCalled != 0 {
		t.Fatalf("Path 2 stats ran before 2s slot-reuse wait elapsed (statsCalled=%d)", statsCalled)
	}
	if _, err := os.Stat(uDir); err != nil {
		t.Fatalf("unique dir removed before 2s slot-reuse wait elapsed: %v", err)
	}

	// At t=102s (>= 2s): now Path 2 fallback is allowed and flat run_cnt reaps uDir.
	clock.Store(uint64(102 * time.Second))
	r.reapPendingUniqueNoops(context.Background())
	if statsCalled != 1 {
		t.Fatalf("expected Path 2 stats to run after 2s slot-reuse wait (statsCalled=%d)", statsCalled)
	}
	if _, err := os.Stat(uDir); !os.IsNotExist(err) {
		t.Fatalf("expected evicted unique dir to be reaped after slot-reuse wait, err=%v", err)
	}
}

// TestSharedAttachEvictsOlderUniqueNoop kills mutant NB2_no_mark_after_shared:
// once a subsequent shared no-op attach succeeds on fn, any older detached
// unique fallback dir for fn must be marked evicted and reaped.
func TestSharedAttachEvictsOlderUniqueNoop(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()
	const fn = "unix_dgram_sendmsg"
	seedSharedNoopFileForTest(t, root, fn)

	store := autoStateStore{}
	uOld := filepath.Join(root, ReaperNoopsSubdir, uniqueNoopDirPrefix+sanitizeToken(fn)+"-old")
	if err := os.MkdirAll(uOld, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(uOld, uniqueNoopProgName), []byte("u"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.writeTargets(uOld, []string{fn}); err != nil {
		t.Fatal(err)
	}
	if err := store.writeState(uOld, reaperState{
		Flags:           stateUniqueDetached,
		FirstSeenBootNs: uint64(50 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}

	sharedProg := &ebpf.Program{}
	r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
	r.bootNowNs = func() uint64 { return uint64(100 * time.Second) }
	r.dynamicTrampImageFn = func() bool { return false }
	r.loadNoop = func(string) (*ebpf.Program, error) { return sharedProg, nil }
	r.attachNoopFn = func(p *ebpf.Program) (io.Closer, error) {
		if p != sharedProg {
			t.Fatalf("expected shared attach to succeed without unique fallback")
		}
		return nopCloser{}, nil
	}
	r.enableStatsFn = func() (io.Closer, error) { return nopCloser{}, nil }
	r.runCntFn = func(string) (uint64, error) { return 0, nil }
	r.statsProbeWait = 5 * time.Millisecond

	if err := r.forceRebuildTarget(context.Background(), fn); err != nil {
		t.Fatalf("shared rebuild failed: %v", err)
	}
	st, _, _ := store.readState(uOld)
	if st.Flags&stateUniqueEvicted == 0 {
		t.Fatalf("successful shared attach did not mark older unique dir evicted (flags=%#x)", st.Flags)
	}
	r.reapPendingUniqueNoops(context.Background())
	if _, err := os.Stat(uOld); !os.IsNotExist(err) {
		t.Fatalf("expected older unique dir to be reaped after shared attach eviction, err=%v", err)
	}
}

// TestUniqueReapSkipsFlockedUniqueDir kills mutant NB2_no_udir_flock: a unique
// dir whose flock is held by another agent must be skipped by
// reapPendingUniqueNoops and reaped only once the flock is released.
func TestUniqueReapSkipsFlockedUniqueDir(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()
	const fn = "unix_dgram_sendmsg"

	store := autoStateStore{}
	uDir := filepath.Join(root, ReaperNoopsSubdir, uniqueNoopDirPrefix+sanitizeToken(fn)+"-flocked")
	if err := os.MkdirAll(uDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(uDir, uniqueNoopProgName), []byte("u"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.writeTargets(uDir, []string{fn}); err != nil {
		t.Fatal(err)
	}
	if err := store.writeState(uDir, reaperState{
		Flags:           stateUniqueDetached | stateUniqueEvicted,
		FirstSeenBootNs: uint64(50 * time.Second),
		LastProbeBootNs: uint64(60 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}

	holdFD, err := unix.Open(uDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(holdFD, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = unix.Close(holdFD)
		t.Fatal(err)
	}

	r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
	r.bootNowNs = func() uint64 { return uint64(100 * time.Second) }
	r.dynamicTrampImageFn = func() bool { return false }
	r.enableStatsFn = func() (io.Closer, error) { return nopCloser{}, nil }
	r.runCntFn = func(string) (uint64, error) { return 0, nil }
	r.statsProbeWait = 5 * time.Millisecond

	r.reapPendingUniqueNoops(context.Background())
	if _, serr := os.Stat(uDir); serr != nil {
		_ = unix.Close(holdFD)
		t.Fatalf("reapPendingUniqueNoops removed uDir while another holder held its flock: %v", serr)
	}

	_ = unix.Close(holdFD)
	r.reapPendingUniqueNoops(context.Background())
	if _, serr := os.Stat(uDir); !os.IsNotExist(serr) {
		t.Fatalf("expected uDir to be reaped once flock was released, err=%v", serr)
	}
}

// TestMainReaperCase2NeverUnpinsOnStaleRoundKallsyms verifies that
// processDeadDir Case 2 never judges a persisted clean-exit snapshot against a
// round-cached /proc/kallsyms read taken while processing an earlier directory.
// Dir A (dead, pass 2) triggers a kallsyms read at T0 and a forced rebuild that
// builds a new trampoline image still calling live agent B's prog; B then shuts
// down mid-round, persists its clean snapshot naming that image, and releases
// its flock. When the same round reaches B, Case 2 must read kallsyms fresh
// after acquiring B's flock and keep B pinned while its image is listed, even
// when the monotonic clock does not advance between T0 and B's shutdown.
func TestMainReaperCase2NeverUnpinsOnStaleRoundKallsyms(t *testing.T) {
	const (
		fn       = "unix_dgram_sendmsg"
		key      = uint64(6442555249)
		deadAddr = uint64(0xffffffffc0100000)
		newAddr  = uint64(0xffffffffc0300000)
	)
	for _, tc := range []struct {
		name         string
		clockAdvance time.Duration
	}{
		{name: "clock_advances_mid_round", clockAdvance: 2500 * time.Millisecond},
		{name: "zero_clock_advance_mid_round", clockAdvance: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetStateForTest(t)
			root := t.TempDir()
			var clock atomic.Uint64
			clock.Store(uint64(1000 * time.Second))

			var ksMu sync.Mutex
			ksCur := map[uint64][]uint64{key: {deadAddr}}
			readKS := func() map[uint64][]uint64 {
				ksMu.Lock()
				defer ksMu.Unlock()
				out := make(map[uint64][]uint64, len(ksCur))
				for k, v := range ksCur {
					out[k] = append([]uint64(nil), v...)
				}
				return out
			}

			store := autoStateStore{}
			mkDir := func(name string) string {
				d := filepath.Join(root, name)
				if err := os.Mkdir(d, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(d, "000001-p"), []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				return d
			}
			dirA := mkDir(GraceDirPrefix + "a-dead")
			dirB := mkDir(GraceDirPrefix + "b-live")

			if err := store.writeState(dirA, reaperState{
				Flags:           stateDeadPass1,
				FirstSeenBootNs: clock.Load() - uint64(10*time.Second),
			}); err != nil {
				t.Fatal(err)
			}

			bfd, err := unix.Open(dirB, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := unix.Flock(bfd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
				_ = unix.Close(bfd)
				t.Fatal(err)
			}

			r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
			r.bootNowNs = clock.Load
			r.dynamicTrampImageFn = func() bool { return true }
			r.kallsymsSysctlFn = func() bool { return true }
			var reads atomic.Int32
			r.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
				reads.Add(1)
				return readKS(), true, nil
			}
			r.inspectTargetsFn = func(string) (dirTargets, error) {
				return dirTargets{
					funcs:     map[string]struct{}{fn: {}},
					keyToFunc: map[uint64]string{key: fn},
				}, nil
			}
			var rebuilt atomic.Bool
			r.rebuildTargetFn = func(string) error {
				ksMu.Lock()
				ksCur[key] = append(ksCur[key], newAddr)
				ksMu.Unlock()
				rebuilt.Store(true)
				if tc.clockAdvance > 0 {
					clock.Add(uint64(tc.clockAdvance))
				}
				if werr := store.writeSnapshot(dirB, []trampImageRef{{Key: key, Addr: newAddr}}); werr != nil {
					t.Errorf("writeSnapshot(dirB): %v", werr)
				}
				if werr := store.writeState(dirB, reaperState{
					Flags:           stateCleanSnapshot,
					SnapshotCount:   1,
					FirstSeenBootNs: clock.Load(),
				}); werr != nil {
					t.Errorf("writeState(dirB): %v", werr)
				}
				_ = unix.Close(bfd)
				return nil
			}

			r.round()
			if !rebuilt.Load() {
				t.Fatal("expected dirA pass-2 forced rebuild to execute")
			}
			if reads.Load() < 2 {
				t.Fatalf("expected Case 2 to perform a fresh kallsyms read after dirB flock (reads=%d)", reads.Load())
			}
			if _, serr := os.Stat(dirB); serr != nil {
				t.Fatalf("dirB was unpinned while its snapshotted image is still listed in kallsyms: %v", serr)
			}

			// Once the snapshotted image leaves kallsyms, the next round reaps dirB cleanly.
			ksMu.Lock()
			ksCur[key] = nil
			ksMu.Unlock()
			clock.Add(uint64(3 * time.Second))
			r.round()
			if _, serr := os.Stat(dirB); !os.IsNotExist(serr) {
				t.Fatalf("expected dirB to be reaped once its snapshotted image left kallsyms, err=%v", serr)
			}
		})
	}

	// Subtest 3: even when NO forced rebuild runs in this round (dir A reaps
	// cleanly with an empty kallsyms match after loading the round cache, while
	// an external agent creates newAddr and live agent B exits mid-round), Case
	// 2 must still read kallsyms fresh after acquiring B's flock so B is never
	// unpinned against A's earlier cached read.
	t.Run("external_agent_no_rebuild_mid_round", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()
		var clock atomic.Uint64
		clock.Store(uint64(1000 * time.Second))

		var ksMu sync.Mutex
		ksCur := map[uint64][]uint64{}
		readKS := func() map[uint64][]uint64 {
			ksMu.Lock()
			defer ksMu.Unlock()
			out := make(map[uint64][]uint64, len(ksCur))
			for k, v := range ksCur {
				out[k] = append([]uint64(nil), v...)
			}
			return out
		}

		store := autoStateStore{}
		mkDir := func(name string) string {
			d := filepath.Join(root, name)
			if err := os.Mkdir(d, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(d, "000001-p"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			return d
		}
		dirA := mkDir(GraceDirPrefix + "a-dead")
		dirB := mkDir(GraceDirPrefix + "b-live")

		if err := store.writeState(dirA, reaperState{
			Flags:           stateDeadPass1,
			FirstSeenBootNs: clock.Load() - uint64(10*time.Second),
		}); err != nil {
			t.Fatal(err)
		}

		bfd, err := unix.Open(dirB, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := unix.Flock(bfd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
			_ = unix.Close(bfd)
			t.Fatal(err)
		}

		r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
		r.bootNowNs = clock.Load
		r.dynamicTrampImageFn = func() bool { return true }
		r.kallsymsSysctlFn = func() bool { return true }
		var reads atomic.Int32
		r.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
			n := reads.Add(1)
			snap := readKS()
			if n == 1 {
				// Simulate an external agent building newAddr and live agent B
				// shutting down immediately after dirA's cached kallsyms read
				// (with NO rebuildTargetFn call in this round).
				ksMu.Lock()
				ksCur[key] = []uint64{newAddr}
				ksMu.Unlock()
				if werr := store.writeSnapshot(dirB, []trampImageRef{{Key: key, Addr: newAddr}}); werr != nil {
					t.Errorf("writeSnapshot(dirB): %v", werr)
				}
				if werr := store.writeState(dirB, reaperState{
					Flags:           stateCleanSnapshot,
					SnapshotCount:   1,
					FirstSeenBootNs: clock.Load(),
				}); werr != nil {
					t.Errorf("writeState(dirB): %v", werr)
				}
				_ = unix.Close(bfd)
			}
			return snap, true, nil
		}
		r.inspectTargetsFn = func(string) (dirTargets, error) {
			return dirTargets{
				funcs:     map[string]struct{}{fn: {}},
				keyToFunc: map[uint64]string{key: fn},
			}, nil
		}
		r.rebuildTargetFn = func(string) error {
			t.Error("unexpected rebuildTargetFn call in no-rebuild subtest")
			return nil
		}

		r.round()
		if reads.Load() < 2 {
			t.Fatalf("expected Case 2 to perform a fresh kallsyms read even without a round rebuild (reads=%d)", reads.Load())
		}
		if _, serr := os.Stat(dirB); serr != nil {
			t.Fatalf("dirB was unpinned against stale round cache while its snapshotted image is listed: %v", serr)
		}
	})
}

// TestUniqueReapKeepsFlockedStagingDirAndRemovesUnlocked verifies that:
//   - a staging-u-* dir whose flock is held by a live creator survives
//     reapPendingUniqueNoops (even when aged),
//   - an unlocked staging-u-* dir with a pinned prog (creator crashed after pin
//     and before rename) is removed immediately,
//   - an empty brand-new unlocked staging-u-* dir (creator between Mkdir and
//     Flock) is spared until defaultEmptyDirMinAge elapses, then removed once
//     aged.
func TestUniqueReapKeepsFlockedStagingDirAndRemovesUnlocked(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()
	noops := filepath.Join(root, ReaperNoopsSubdir)
	held := filepath.Join(noops, uniqueNoopStagePrefix+uniqueNoopDirPrefix+"fn-held")
	dead := filepath.Join(noops, uniqueNoopStagePrefix+uniqueNoopDirPrefix+"fn-dead")
	youngEmpty := filepath.Join(noops, uniqueNoopStagePrefix+uniqueNoopDirPrefix+"fn-young-empty")
	for _, d := range []string{held, dead, youngEmpty} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{held, dead} {
		if err := os.WriteFile(filepath.Join(d, uniqueNoopProgName), []byte("u"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	aged := time.Now().Add(-defaultEmptyDirMinAge - 2*time.Second)
	if err := os.Chtimes(held, aged, aged); err != nil {
		t.Fatal(err)
	}

	hfd, err := unix.Open(held, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(hfd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = unix.Close(hfd)
		t.Fatal(err)
	}

	r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
	pw := r.reapPendingUniqueNoops(context.Background())
	if !pw {
		t.Fatal("expected pendingWork=true while young empty staging dir is deferred")
	}
	if _, serr := os.Stat(held); serr != nil {
		_ = unix.Close(hfd)
		t.Fatalf("held staging dir was removed while creator held flock: %v", serr)
	}
	if _, serr := os.Stat(dead); !os.IsNotExist(serr) {
		_ = unix.Close(hfd)
		t.Fatalf("unlocked crashed staging dir with pinned prog was not removed: err=%v", serr)
	}
	if _, serr := os.Stat(youngEmpty); serr != nil {
		_ = unix.Close(hfd)
		t.Fatalf("brand-new empty staging dir was removed before defaultEmptyDirMinAge: %v", serr)
	}

	// Release held's flock and age youngEmpty past defaultEmptyDirMinAge: both
	// must now be cleaned up.
	_ = unix.Close(hfd)
	if err := os.Chtimes(youngEmpty, aged, aged); err != nil {
		t.Fatal(err)
	}
	r.reapPendingUniqueNoops(context.Background())
	if _, serr := os.Stat(held); !os.IsNotExist(serr) {
		t.Fatalf("expected released staging dir to be removed, err=%v", serr)
	}
	if _, serr := os.Stat(youngEmpty); !os.IsNotExist(serr) {
		t.Fatalf("expected aged empty staging dir to be removed, err=%v", serr)
	}
}

// TestUniqueReapCleansUnlockedProglessUniqueDir verifies that an unlocked u-*
// dir containing no pinned prog (for example a state-only leftover) does not
// keep pendingWork set forever once aged past defaultEmptyDirMinAge.
func TestUniqueReapCleansUnlockedProglessUniqueDir(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()
	uDir := filepath.Join(root, ReaperNoopsSubdir, uniqueNoopDirPrefix+"fn-orphan")
	if err := os.MkdirAll(uDir, 0o755); err != nil {
		t.Fatal(err)
	}
	store := autoStateStore{}
	if err := store.writeState(uDir, reaperState{FirstSeenBootNs: uint64(10 * time.Second)}); err != nil {
		t.Fatal(err)
	}

	r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
	// Fresh dir: deferred while younger than defaultEmptyDirMinAge.
	if pw := r.reapPendingUniqueNoops(context.Background()); !pw {
		t.Fatal("expected pendingWork=true while young progless u-* dir is spared")
	}
	if _, serr := os.Stat(uDir); serr != nil {
		t.Fatalf("young progless u-* dir removed before defaultEmptyDirMinAge: %v", serr)
	}

	aged := time.Now().Add(-defaultEmptyDirMinAge - 2*time.Second)
	if err := os.Chtimes(uDir, aged, aged); err != nil {
		t.Fatal(err)
	}
	if pw := r.reapPendingUniqueNoops(context.Background()); pw {
		t.Fatal("expected pendingWork=false once aged progless u-* dir is removed")
	}
	if _, serr := os.Stat(uDir); !os.IsNotExist(serr) {
		t.Fatalf("expected aged progless u-* dir to be removed, err=%v", serr)
	}
}

// TestMainReaperCase1SettleAndFreshKallsymsAcrossReapers verifies that Case 1
// pass 1 stamps FirstSeenBootNs at stamp time (never the stamping reaper's
// round start), Case 1 defers whenever FirstSeenBootNs is newer than this
// round's nowNs or within deadOwnerSettle, and Case 1 pass 2 reads kallsyms
// fresh after acquiring the directory's flock.
func TestMainReaperCase1SettleAndFreshKallsymsAcrossReapers(t *testing.T) {
	const (
		fnA   = "tcp_sendmsg"
		keyA  = uint64(6442500001)
		fnC   = "unix_dgram_sendmsg"
		keyC  = uint64(6442555249)
		cAddr = uint64(0xffffffffc0300000)
	)
	T := uint64(1000 * time.Second)
	seqClock := func(first, later uint64) func() func() uint64 {
		return func() func() uint64 {
			var n atomic.Int32
			return func() uint64 {
				if n.Add(1) == 1 {
					return first
				}
				return later
			}
		}
	}

	for _, tc := range []struct {
		name    string
		r2Clock func() func() uint64
	}{
		{name: "same_round_start_control", r2Clock: seqClock(T, T)},
		{name: "other_reaper_round_started_later", r2Clock: seqClock(T+uint64(500*time.Millisecond), T+uint64(600*time.Millisecond))},
		{name: "other_reaper_long_round_stamp_at_observation", r2Clock: seqClock(T-uint64(5500*time.Millisecond), T+uint64(200*time.Millisecond))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetStateForTest(t)
			root := t.TempDir()
			var ksMu sync.Mutex
			ks := map[uint64][]uint64{}
			readKS := func() map[uint64][]uint64 {
				ksMu.Lock()
				defer ksMu.Unlock()
				out := make(map[uint64][]uint64, len(ks))
				for k, a := range ks {
					out[k] = append([]uint64(nil), a...)
				}
				return out
			}
			store := autoStateStore{}
			mkDir := func(name string) string {
				d := filepath.Join(root, name)
				if err := os.Mkdir(d, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(d, "000001-p"), []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				return d
			}
			dirA := mkDir(GraceDirPrefix + "a-dead")
			dirC := mkDir(GraceDirPrefix + "c-owner")
			if err := store.writeState(dirA, reaperState{
				Flags:           stateDeadPass1,
				FirstSeenBootNs: T - uint64(10*time.Second),
			}); err != nil {
				t.Fatal(err)
			}

			cfd, err := unix.Open(dirC, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := unix.Flock(cfd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
				_ = unix.Close(cfd)
				t.Fatal(err)
			}
			targets := func(dir string) (dirTargets, error) {
				if strings.Contains(filepath.Base(dir), "a-dead") {
					return dirTargets{
						funcs:     map[string]struct{}{fnA: {}},
						keyToFunc: map[uint64]string{keyA: fnA},
					}, nil
				}
				return dirTargets{
					funcs:     map[string]struct{}{fnC: {}},
					keyToFunc: map[uint64]string{keyC: fnC},
				}, nil
			}
			newR := func(self string, clock func() uint64) *graceReaper {
				r := newGraceReaper(root, GraceDirPrefix+self, DefaultReapInterval, zap.NewNop())
				r.bootNowNs = clock
				r.dynamicTrampImageFn = func() bool { return true }
				r.kallsymsSysctlFn = func() bool { return true }
				r.inspectTargetsFn = targets
				r.rebuildTargetFn = func(string) error { return nil }
				return r
			}
			r2 := newR("self2", tc.r2Clock())
			r2.readKallsymsFn = func() (map[uint64][]uint64, bool, error) { return readKS(), true, nil }
			r1 := newR("self1", func() uint64 { return T })
			r1.rebuildTargetFn = func(fn string) error {
				if fn == fnC {
					t.Errorf("Case 1 pass 2 rebuilt %s before deadOwnerSettle elapsed", fn)
				}
				return nil
			}
			var reads atomic.Int32
			r1.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
				out := readKS()
				if reads.Add(1) == 1 {
					// After r1's first read: C attaches (publishing cAddr), is
					// killed (flock released), and another agent's reaper r2
					// stamps C's pass 1 while r1 still holds dirA's flock.
					ksMu.Lock()
					ks[keyC] = append(ks[keyC], cAddr)
					ksMu.Unlock()
					_ = unix.Close(cfd)
					r2.round()
				}
				return out, true, nil
			}

			r1.round()
			if _, serr := os.Stat(dirC); serr != nil {
				t.Fatalf("dirC was unpinned while its image is still listed in kallsyms: %v", serr)
			}
			if stC, okC, errC := store.readState(dirC); errC != nil || !okC || stC.Flags&stateDeadSnapshot != 0 {
				t.Fatalf("expected dirC to remain deferred at pass 1, got ok=%v err=%v st=%+v", okC, errC, stC)
			}
		})
	}

	t.Run("single_reaper_long_round_honors_settle_after_death", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()
		store := autoStateStore{}
		mkDir := func(name string) string {
			d := filepath.Join(root, name)
			if err := os.Mkdir(d, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(d, "000001-p"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			return d
		}
		dirA := mkDir(GraceDirPrefix + "a-dead")
		dirC := mkDir(GraceDirPrefix + "c-owner")
		if err := store.writeState(dirA, reaperState{
			Flags:           stateDeadPass1,
			FirstSeenBootNs: T - uint64(10*time.Second),
		}); err != nil {
			t.Fatal(err)
		}
		cfd, err := unix.Open(dirC, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := unix.Flock(cfd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
			_ = unix.Close(cfd)
			t.Fatal(err)
		}

		var clock atomic.Uint64
		clock.Store(T)
		var death atomic.Uint64
		var pass2At atomic.Uint64
		r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
		r.bootNowNs = clock.Load
		r.dynamicTrampImageFn = func() bool { return true }
		r.kallsymsSysctlFn = func() bool { return true }
		var reads atomic.Int32
		r.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
			if reads.Add(1) == 1 {
				clock.Add(uint64(5900 * time.Millisecond))
				death.Store(clock.Load())
				_ = unix.Close(cfd)
				clock.Add(uint64(100 * time.Millisecond))
			}
			return map[uint64][]uint64{keyC: {cAddr}}, true, nil
		}
		r.inspectTargetsFn = func(dir string) (dirTargets, error) {
			if strings.Contains(filepath.Base(dir), "a-dead") {
				return dirTargets{
					funcs:     map[string]struct{}{fnA: {}},
					keyToFunc: map[uint64]string{keyA: fnA},
				}, nil
			}
			return dirTargets{
				funcs:     map[string]struct{}{fnC: {}},
				keyToFunc: map[uint64]string{keyC: fnC},
			}, nil
		}
		r.rebuildTargetFn = func(fn string) error {
			if fn == fnC && pass2At.Load() == 0 {
				pass2At.Store(clock.Load())
			}
			return nil
		}

		r.round() // stamps C at T+6.0s (after death at T+5.9s)
		clock.Store(death.Load() + uint64(200*time.Millisecond))
		r.round() // 0.2s after death: must still defer under DefaultDeadOwnerSettle
		if pass2At.Load() != 0 {
			since := time.Duration(pass2At.Load() - death.Load())
			t.Fatalf("dead-owner pass 2 ran %v after death, under deadOwnerSettle %v", since, DefaultDeadOwnerSettle)
		}

		// Once DefaultDeadOwnerSettle elapses after the stamp, pass 2 proceeds.
		clock.Store(death.Load() + uint64(DefaultDeadOwnerSettle+500*time.Millisecond))
		r.round()
		if pass2At.Load() == 0 {
			t.Fatal("expected dead-owner pass 2 to run after deadOwnerSettle elapsed")
		}
	})

	t.Run("pass2_reads_fresh_kallsyms_after_flock", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()
		store := autoStateStore{}
		mkDir := func(name string) string {
			d := filepath.Join(root, name)
			if err := os.Mkdir(d, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(d, "000001-p"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			return d
		}
		dirA := mkDir(GraceDirPrefix + "a-dead")
		dirC := mkDir(GraceDirPrefix + "c-dead")
		for _, d := range []string{dirA, dirC} {
			if err := store.writeState(d, reaperState{
				Flags:           stateDeadPass1,
				FirstSeenBootNs: T - uint64(10*time.Second),
			}); err != nil {
				t.Fatal(err)
			}
		}

		var ksMu sync.Mutex
		ks := map[uint64][]uint64{}
		var reads atomic.Int32
		r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
		r.bootNowNs = func() uint64 { return T }
		r.dynamicTrampImageFn = func() bool { return true }
		r.kallsymsSysctlFn = func() bool { return true }
		r.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
			ksMu.Lock()
			out := make(map[uint64][]uint64, len(ks))
			for k, v := range ks {
				out[k] = append([]uint64(nil), v...)
			}
			if reads.Add(1) == 1 {
				ks[keyC] = []uint64{cAddr}
			}
			ksMu.Unlock()
			return out, true, nil
		}
		r.inspectTargetsFn = func(dir string) (dirTargets, error) {
			if strings.Contains(filepath.Base(dir), "a-dead") {
				return dirTargets{
					funcs:     map[string]struct{}{fnA: {}},
					keyToFunc: map[uint64]string{keyA: fnA},
				}, nil
			}
			return dirTargets{
				funcs:     map[string]struct{}{fnC: {}},
				keyToFunc: map[uint64]string{keyC: fnC},
			}, nil
		}
		r.rebuildTargetFn = func(string) error { return nil }

		r.round()
		if reads.Load() < 2 {
			t.Fatalf("expected Case 1 pass 2 to read kallsyms fresh per directory (reads=%d)", reads.Load())
		}
		if _, serr := os.Stat(dirC); serr != nil {
			t.Fatalf("dirC was unpinned on stale kallsyms read while cAddr is listed: %v", serr)
		}
	})
}

// TestMainReaperCase2FutureTimestampsDeferRebuildAndStats verifies that Case 2
// defers both forced rebuilds (when FirstSeenBootNs > round start nowNs) and
// the stats fallback batch (when LastProbeBootNs > round start nowNs).
func TestMainReaperCase2FutureTimestampsDeferRebuildAndStats(t *testing.T) {
	const (
		fn   = "unix_dgram_sendmsg"
		key  = uint64(6442555249)
		addr = uint64(0xffffffffc0300000)
	)
	T := uint64(1000 * time.Second)

	t.Run("clean_snapshot_first_seen_after_round_start_defers_rebuild", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()
		store := autoStateStore{}
		dir := filepath.Join(root, GraceDirPrefix+"midround-clean")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "000001-p"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := store.writeSnapshot(dir, []trampImageRef{{Key: key, Addr: addr}}); err != nil {
			t.Fatal(err)
		}
		firstSeen := T + uint64(500*time.Millisecond)
		if err := store.writeState(dir, reaperState{
			Flags:           stateCleanSnapshot,
			SnapshotCount:   1,
			FirstSeenBootNs: firstSeen,
		}); err != nil {
			t.Fatal(err)
		}

		var clock atomic.Uint64
		clock.Store(T)
		var rebuilds atomic.Int32
		r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
		r.bootNowNs = clock.Load
		r.dynamicTrampImageFn = func() bool { return true }
		r.kallsymsSysctlFn = func() bool { return true }
		r.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
			return map[uint64][]uint64{key: {addr}}, true, nil
		}
		r.inspectTargetsFn = func(string) (dirTargets, error) {
			return dirTargets{
				funcs:     map[string]struct{}{fn: {}},
				keyToFunc: map[uint64]string{key: fn},
			}, nil
		}
		r.rebuildTargetFn = func(string) error {
			rebuilds.Add(1)
			return nil
		}

		res := r.roundWithContextDetailed(context.Background())
		if rebuilds.Load() != 0 {
			t.Fatalf("expected Case 2 to defer rebuild when FirstSeenBootNs > nowNs, got %d rebuilds", rebuilds.Load())
		}
		if !res.pendingWork {
			t.Fatal("expected pendingWork=true while clean snapshot settles")
		}
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("dir unexpectedly removed while image listed: %v", err)
		}

		// Once 2s clean settle elapses past FirstSeenBootNs, forced rebuild runs.
		clock.Store(firstSeen + uint64(3*time.Second))
		r.round()
		if rebuilds.Load() != 1 {
			t.Fatalf("expected forced rebuild after clean settle elapsed, got %d", rebuilds.Load())
		}
	})

	t.Run("forced_rebuild_last_probe_after_round_start_defers_stats_batch", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()
		store := autoStateStore{}
		dir := filepath.Join(root, GraceDirPrefix+"midround-forced")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "000001-p"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := store.writeSnapshot(dir, []trampImageRef{{Key: key, Addr: addr}}); err != nil {
			t.Fatal(err)
		}
		lastProbe := T + uint64(500*time.Millisecond)
		if err := store.writeState(dir, reaperState{
			Flags:           stateCleanSnapshot | stateForcedRebuild,
			SnapshotCount:   1,
			FirstSeenBootNs: T - uint64(10*time.Second),
			LastProbeBootNs: lastProbe,
		}); err != nil {
			t.Fatal(err)
		}

		var clock atomic.Uint64
		clock.Store(T)
		var statsCalls atomic.Int32
		r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
		r.bootNowNs = clock.Load
		r.dynamicTrampImageFn = func() bool { return true }
		r.kallsymsSysctlFn = func() bool { return true }
		r.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
			return map[uint64][]uint64{key: {addr}}, true, nil
		}
		r.inspectTargetsFn = func(string) (dirTargets, error) {
			return dirTargets{
				funcs:     map[string]struct{}{fn: {}},
				keyToFunc: map[uint64]string{key: fn},
			}, nil
		}
		r.rebuildTargetFn = func(string) error { return nil }
		r.enableStatsFn = func() (io.Closer, error) {
			statsCalls.Add(1)
			return nopCloser{}, nil
		}
		r.runCntFn = func(string) (uint64, error) { return 0, nil }
		r.statsProbeWait = 5 * time.Millisecond

		res := r.roundWithContextDetailed(context.Background())
		if statsCalls.Load() != 0 {
			t.Fatalf("expected stats fallback to defer when LastProbeBootNs > nowNs, got %d stats calls", statsCalls.Load())
		}
		if !res.pendingWork {
			t.Fatal("expected pendingWork=true while forced-rebuild settle is active")
		}
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("dir removed during forced-rebuild settle window: %v", err)
		}

		// Once 2s settle elapses past LastProbeBootNs, stats fallback runs and reaps.
		clock.Store(lastProbe + uint64(3*time.Second))
		r.round()
		if statsCalls.Load() != 1 {
			t.Fatalf("expected stats fallback after forced-rebuild settle elapsed, got %d", statsCalls.Load())
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("expected dir to be reaped after forced-rebuild settle and flat run_cnt, err=%v", err)
		}
	})
}

// TestDeadCreatorUniqueDirSnapshotsAndUsesPath1BeforePath2 verifies that an
// unlocked, undetached unique no-op dir (creator killed mid-attach/detach) has
// its target function's kallsyms images snapshotted at first unlocked
// observation (whether first seen by markOlderUniqueNoopsEvicted or by
// reapPendingUniqueNoops), and that after settle + eviction Path 1 checks
// kallsyms first and defers Path 2 for the 2s slot-reuse wait while the
// lingering image is still listed.
func TestDeadCreatorUniqueDirSnapshotsAndUsesPath1BeforePath2(t *testing.T) {
	const (
		fn        = "unix_dgram_sendmsg"
		key       = uint64(6442555249)
		childAddr = uint64(0xffffffffc0400000)
	)

	newDeadUniqueDir := func(t *testing.T, root, suffix string) string {
		t.Helper()
		uDir := filepath.Join(root, ReaperNoopsSubdir, uniqueNoopDirPrefix+sanitizeToken(fn)+"-"+suffix)
		if err := os.MkdirAll(uDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(uDir, uniqueNoopProgName), []byte("u"), 0o600); err != nil {
			t.Fatal(err)
		}
		store := autoStateStore{}
		if err := store.writeTargets(uDir, []string{fn}); err != nil {
			t.Fatal(err)
		}
		if err := store.writeState(uDir, reaperState{}); err != nil {
			t.Fatal(err)
		}
		return uDir
	}

	t.Run("evictor_first_observer_keeps_lingering_image_then_path1_reaps", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()
		store := autoStateStore{}
		uDir := newDeadUniqueDir(t, root, "dead-evict-first")

		var clock atomic.Uint64
		clock.Store(uint64(100 * time.Second))
		var ksMu sync.Mutex
		ks := map[uint64][]uint64{key: {childAddr}}
		var statsCalls atomic.Int32

		r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
		r.deadOwnerSettle = DefaultDeadOwnerSettle
		r.bootNowNs = clock.Load
		r.dynamicTrampImageFn = func() bool { return true }
		r.kallsymsSysctlFn = func() bool { return true }
		r.funcKeysFn = func(string) (map[uint64]struct{}, map[uint32]struct{}) {
			return map[uint64]struct{}{key: {}}, nil
		}
		r.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
			ksMu.Lock()
			defer ksMu.Unlock()
			out := make(map[uint64][]uint64, len(ks))
			for k, v := range ks {
				out[k] = append([]uint64(nil), v...)
			}
			return out, true, nil
		}
		r.enableStatsFn = func() (io.Closer, error) {
			statsCalls.Add(1)
			return nopCloser{}, nil
		}
		r.runCntFn = func(string) (uint64, error) { return 0, nil }
		r.statsProbeWait = 5 * time.Millisecond

		// First unlocked observation via evictor: stamps FirstSeenBootNs and snapshots childAddr.
		r.markOlderUniqueNoopsEvicted(fn, "", clock.Load())
		st, ok, err := store.readState(uDir)
		if err != nil || !ok {
			t.Fatalf("readState after first observation: ok=%v err=%v", ok, err)
		}
		if st.Flags != 0 || st.SnapshotCount != 1 {
			t.Fatalf("after first observation got flags=%#x snapshotCount=%d, want flags=0 snapshotCount=1", st.Flags, st.SnapshotCount)
		}

		// After 5s settle, second evictor marks Detached|Evicted, preserving SnapshotCount.
		clock.Store(uint64(106 * time.Second))
		r.markOlderUniqueNoopsEvicted(fn, "", clock.Load())
		st, _, _ = store.readState(uDir)
		if st.Flags&(stateUniqueDetached|stateUniqueEvicted) != (stateUniqueDetached|stateUniqueEvicted) || st.SnapshotCount != 1 {
			t.Fatalf("after settle+eviction got flags=%#x snapshotCount=%d", st.Flags, st.SnapshotCount)
		}

		// While childAddr is STILL lingering (both when nowNs < LastProbeBootNs and
		// within the 2s slot-reuse wait), Path 1 MUST keep uDir pinned without
		// falling through to Path 2 stats.
		for _, ts := range []time.Duration{105*time.Second + 500*time.Millisecond, 106 * time.Second, 107 * time.Second} {
			clock.Store(uint64(ts))
			if pw := r.reapPendingUniqueNoops(context.Background()); !pw {
				t.Fatalf("at %v expected pendingWork=true while dead creator image lingers", ts)
			}
			if statsCalls.Load() != 0 {
				t.Fatalf("at %v Path 2 stats ran while dead creator image was still listed in kallsyms", ts)
			}
			if _, serr := os.Stat(uDir); serr != nil {
				t.Fatalf("at %v dead creator dir removed while its image was still listed: %v", ts, serr)
			}
		}

		// Once childAddr leaves kallsyms, Path 1 reaps uDir cleanly without stats.
		ksMu.Lock()
		ks[key] = nil
		ksMu.Unlock()
		clock.Store(uint64(107*time.Second + 500*time.Millisecond))
		r.reapPendingUniqueNoops(context.Background())
		if statsCalls.Load() != 0 {
			t.Fatalf("expected Path 1 to reap once image cleared without calling stats, got %d calls", statsCalls.Load())
		}
		if _, serr := os.Stat(uDir); !os.IsNotExist(serr) {
			t.Fatalf("expected dead creator dir to be reaped via Path 1 after image cleared, err=%v", serr)
		}
	})

	t.Run("reaper_first_observer_snapshots_then_slot_reuse_falls_back_to_path2", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()
		store := autoStateStore{}
		uDir := newDeadUniqueDir(t, root, "dead-reaper-first")

		var clock atomic.Uint64
		clock.Store(uint64(100 * time.Second))
		var statsCalls atomic.Int32

		r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
		r.deadOwnerSettle = DefaultDeadOwnerSettle
		r.bootNowNs = clock.Load
		r.dynamicTrampImageFn = func() bool { return true }
		r.kallsymsSysctlFn = func() bool { return true }
		r.funcKeysFn = func(string) (map[uint64]struct{}, map[uint32]struct{}) {
			return map[uint64]struct{}{key: {}}, nil
		}
		r.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
			return map[uint64][]uint64{key: {childAddr}}, true, nil
		}
		r.enableStatsFn = func() (io.Closer, error) {
			statsCalls.Add(1)
			return nopCloser{}, nil
		}
		r.runCntFn = func(string) (uint64, error) { return 0, nil }
		r.statsProbeWait = 5 * time.Millisecond

		// First unlocked observation via reapPendingUniqueNoops: stamps FirstSeen and snapshots childAddr.
		if pw := r.reapPendingUniqueNoops(context.Background()); !pw {
			t.Fatal("expected pendingWork=true on first unlocked observation")
		}
		st, ok, err := store.readState(uDir)
		if err != nil || !ok || st.Flags != 0 || st.FirstSeenBootNs != uint64(100*time.Second) || st.SnapshotCount != 1 {
			t.Fatalf("unexpected state after reaper first observation: ok=%v err=%v st=%+v", ok, err, st)
		}

		// After settle, evictor marks Detached|Evicted while keeping the snapshot.
		clock.Store(uint64(106 * time.Second))
		r.markOlderUniqueNoopsEvicted(fn, "", clock.Load())

		// Within 2s slot-reuse wait: lingering image blocks Path 2.
		clock.Store(uint64(107 * time.Second))
		if pw := r.reapPendingUniqueNoops(context.Background()); !pw {
			t.Fatal("expected pendingWork=true during slot-reuse wait")
		}
		if statsCalls.Load() != 0 {
			t.Fatalf("Path 2 stats ran before 2s slot-reuse wait elapsed (calls=%d)", statsCalls.Load())
		}
		if _, serr := os.Stat(uDir); serr != nil {
			t.Fatalf("dir removed during slot-reuse wait: %v", serr)
		}

		// Past 2s slot-reuse wait with image address still listed: Path 2 breaks
		// slot-reuse livelock via flat run_cnt.
		clock.Store(uint64(108*time.Second + 500*time.Millisecond))
		r.reapPendingUniqueNoops(context.Background())
		if statsCalls.Load() != 1 {
			t.Fatalf("expected Path 2 stats after 2s slot-reuse wait, got %d calls", statsCalls.Load())
		}
		if _, serr := os.Stat(uDir); !os.IsNotExist(serr) {
			t.Fatalf("expected dir to be reaped via Path 2 after slot-reuse wait, err=%v", serr)
		}
	})
}
