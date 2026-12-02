//go:build linux

package bpfsafety

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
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

	t.Run("fail_closed_when_image_persists", func(t *testing.T) {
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

		owner.attachedKeys = map[uint64]struct{}{key: {}}
		owner.selfReapTimeout = 25 * time.Millisecond
		owner.selfReapPollInterval = 5 * time.Millisecond
		owner.reaper.dynamicTrampImageFn = func() bool { return true }
		owner.reaper.kallsymsSysctlFn = func() bool { return true }
		owner.reaper.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
			return map[uint64][]uint64{key: {stuckAddr}}, true, nil
		}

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

	t.Run("container_hidden_kallsyms_zero_links_flat_runcnt_self_reaps", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()
		owner, err := openGraceOwnerInRoot(root, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(owner.dir, "000001-unixconn-p"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		var rebuilt atomic.Int32
		var statsCalls atomic.Int32
		owner.selfReapTimeout = 500 * time.Millisecond
		owner.selfReapStatsWait = 20 * time.Millisecond
		owner.checkNoLiveLinksFn = func(string) (bool, error) { return true, nil }
		owner.reaper.kallsymsSysctlFn = func() bool { return false } // container netns
		owner.reaper.inspectTargetsFn = func(string) (dirTargets, error) {
			return dirTargets{funcs: map[string]struct{}{"unix_dgram_sendmsg": {}}}, nil
		}
		owner.reaper.rebuildTargetFn = func(string) error {
			rebuilt.Add(1)
			return nil
		}
		owner.reaper.enableStatsFn = func() (io.Closer, error) {
			statsCalls.Add(1)
			return nopCloser{}, nil
		}
		owner.reaper.runCntFn = func(string) (uint64, error) { return 7, nil }

		stateMu.Lock()
		activeOwner = owner
		stateMu.Unlock()

		GracefulShutdown(context.Background(), zap.NewNop())

		if got := rebuilt.Load(); got != 1 {
			t.Fatalf("rebuilt = %d, want 1", got)
		}
		if got := statsCalls.Load(); got != 1 {
			t.Fatalf("statsCalls = %d, want 1", got)
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("container hidden-kallsyms clean GracefulShutdown left %d dirs, want 0", len(entries))
		}
	})

	t.Run("container_hidden_kallsyms_live_link_fails_closed", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()
		owner, err := openGraceOwnerInRoot(root, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(owner.dir, "000001-unixconn-p"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		owner.selfReapTimeout = 500 * time.Millisecond
		owner.selfReapStatsWait = 20 * time.Millisecond
		owner.checkNoLiveLinksFn = func(string) (bool, error) { return false, nil } // live link still attached!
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
			t.Fatalf("GracefulShutdown wrongly self-reaped %s while a live link remained attached: %v", owner.dir, err)
		}
	})

	t.Run("container_hidden_kallsyms_rising_runcnt_fails_closed", func(t *testing.T) {
		resetStateForTest(t)
		root := t.TempDir()
		owner, err := openGraceOwnerInRoot(root, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(owner.dir, "000001-unixconn-p"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		var reads atomic.Int32
		owner.selfReapTimeout = 500 * time.Millisecond
		owner.selfReapStatsWait = 20 * time.Millisecond
		owner.checkNoLiveLinksFn = func(string) (bool, error) { return true, nil }
		owner.reaper.kallsymsSysctlFn = func() bool { return false }
		owner.reaper.inspectTargetsFn = func(string) (dirTargets, error) {
			return dirTargets{funcs: map[string]struct{}{"unix_dgram_sendmsg": {}}}, nil
		}
		owner.reaper.rebuildTargetFn = func(string) error { return nil }
		owner.reaper.enableStatsFn = func() (io.Closer, error) { return nopCloser{}, nil }
		owner.reaper.runCntFn = func(string) (uint64, error) {
			if reads.Add(1) == 1 {
				return 10, nil
			}
			return 11, nil
		}

		stateMu.Lock()
		activeOwner = owner
		stateMu.Unlock()

		GracefulShutdown(context.Background(), zap.NewNop())

		if _, err := os.Stat(owner.dir); err != nil {
			t.Fatalf("GracefulShutdown wrongly self-reaped %s while run_cnt rose: %v", owner.dir, err)
		}
	})
}

func TestDeadGraceDirLoudWarningAndCount(t *testing.T) {
	seedPermanentStale := func(t *testing.T, root string, count int, firstSeen uint64) {
		t.Helper()
		store := autoStateStore{}
		for i := 0; i < count; i++ {
			d := filepath.Join(root, fmt.Sprintf("%sbacklog-%02d", GraceDirPrefix, i))
			if err := os.Mkdir(d, 0o755); err != nil {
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

	hasBacklogWarn := func(logs *observer.ObservedLogs) bool {
		for _, e := range logs.All() {
			if e.Level == zapcore.WarnLevel && strings.Contains(e.Message, "dead grace directories are accumulating") {
				return true
			}
		}
		return false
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
		if !hasBacklogWarn(logs) {
			t.Fatalf("expected loud WARN when deadGraceDirs=%d (> %d), got logs=%+v", DeadGraceDirWarnCount+1, DeadGraceDirWarnCount, logs.All())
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
		if hasBacklogWarn(logs) {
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
		if !hasBacklogWarn(logs) {
			t.Fatalf("expected loud WARN when oldest dead dir age > %v, got logs=%+v", DeadGraceDirWarnAge, logs.All())
		}
	})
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
	if err := r1.forceRebuildTarget("unix_dgram_sendmsg"); err != nil {
		t.Fatalf("r1.forceRebuildTarget: %v", err)
	}
	if err := r1.forceRebuildTarget("unix_dgram_sendmsg"); err != nil {
		t.Fatalf("r1.forceRebuildTarget (second call): %v", err)
	}

	// Simulate a brand new agent/reaper process starting against the same root.
	r2 := newGraceReaper(root, "", DefaultReapInterval, zap.NewNop())
	wireFakeSharedNoops(r2)
	if err := r2.forceRebuildTarget("unix_dgram_sendmsg"); err != nil {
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

	// 2. Seed dead prod + dead test dirs, a locked live dir, and reaper-noops/.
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
	for _, d := range deadDirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "000001-p"), []byte("x"), 0o600); err != nil {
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
	sweepDeadGraceDirsInRoot(context.Background(), root, 5*time.Second, 5*time.Millisecond, zap.NewNop(), nil)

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
