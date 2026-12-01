//go:build linux

package bpfsafety

import (
	"context"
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
	"github.com/cilium/ebpf/link"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sys/unix"
)

type trackingCloser struct {
	closed atomic.Bool
}

func (c *trackingCloser) Close() error {
	c.closed.Store(true)
	return nil
}

func seedPass1DeadGraceDirs(t *testing.T, root string, count int) []string {
	t.Helper()
	store := autoStateStore{}
	dirs := make([]string, 0, count)
	for i := 0; i < count; i++ {
		dir := filepath.Join(root, fmt.Sprintf("%sdead-%02d", GraceDirPrefix, i))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "000001-p"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := store.writeState(dir, reaperState{
			Flags:           stateDeadPass1,
			FirstSeenBootNs: 1,
		}); err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, dir)
	}
	return dirs
}

func filterDeferredLogs(logs *observer.ObservedLogs) []observer.LoggedEntry {
	var out []observer.LoggedEntry
	for _, entry := range logs.All() {
		if strings.Contains(entry.Message, "leaving remaining grace directories on disk for the next agent") {
			out = append(out, entry)
		}
	}
	return out
}

func TestGraceReaper_ShutdownCancelsBetweenDirs(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()

	const numDirs = 15
	const probeDur = 150 * time.Millisecond
	deadDirs := seedPass1DeadGraceDirs(t, root, numDirs)

	core, logs := observer.New(zapcore.InfoLevel)
	logger := zap.New(core)

	owner, err := openGraceOwnerInRoot(root, logger)
	if err != nil {
		t.Fatal(err)
	}

	var probeCalls atomic.Int32
	var completedCalls atomic.Int32
	firstStarted := make(chan struct{})
	var startOnce sync.Once

	r := newGraceReaper(root, owner.self, DefaultReapInterval, logger)
	r.statsProbeWait = time.Millisecond
	r.kallsymsSysctlFn = func() bool { return false } // force stats fallback
	r.inspectTargetsFn = func(string) (dirTargets, error) {
		return dirTargets{keyToFunc: map[uint64]string{6442555249: "unix_dgram_sendmsg"}}, nil
	}
	r.rebuildTargetFn = func(string) error {
		probeCalls.Add(1)
		startOnce.Do(func() { close(firstStarted) })
		time.Sleep(probeDur)
		return nil
	}
	r.enableStatsFn = func() (io.Closer, error) {
		completedCalls.Add(1)
		return nil, unix.EPERM
	}

	ctx, cancel := context.WithCancel(context.Background())
	owner.reaper = r
	owner.reaperCancel = cancel
	stateMu.Lock()
	activeOwner = owner
	stateMu.Unlock()

	r.start(ctx)

	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for reaper to start first dir probe")
	}

	// Shutdown while dir #1 is in its slow stats probe. Without ctx checks
	// between directories, GracefulShutdown would wait numDirs * probeDur (~2.25s).
	start := time.Now()
	GracefulShutdown(context.Background(), logger)
	elapsed := time.Since(start)

	const maxShutdownWait = 800 * time.Millisecond
	if elapsed > maxShutdownWait {
		t.Fatalf("GracefulShutdown took %v (want <= %v; uncancelled scan of %d dirs would take %v)",
			elapsed, maxShutdownWait, numDirs, numDirs*probeDur)
	}

	if got := probeCalls.Load(); got > 2 {
		t.Fatalf("reaper probed %d dirs after shutdown cancel, want <= 2", got)
	}

	// Every unfinished grace directory and its pinned program must stay untouched on disk.
	for _, dir := range deadDirs {
		if _, err := os.Stat(filepath.Join(dir, "000001-p")); err != nil {
			t.Fatalf("grace dir %s pin missing after early shutdown: %v", dir, err)
		}
	}

	deferredLogs := filterDeferredLogs(logs)
	if len(deferredLogs) != 1 {
		t.Fatalf("got %d deferred-on-shutdown logs, want exactly 1 (all logs: %v)", len(deferredLogs), logs.All())
	}
	wantDeferred := int64(numDirs - int(completedCalls.Load()))
	gotDeferred, ok := deferredLogs[0].ContextMap()["deferredDirs"].(int64)
	if !ok || gotDeferred != wantDeferred {
		t.Fatalf("deferredDirs = %v (ok=%v), want %d", deferredLogs[0].ContextMap()["deferredDirs"], ok, wantDeferred)
	}

	// Next agent's reaper must still be able to lock and cleanly reap all deferred dirs.
	nextReaper := newGraceReaper(root, GraceDirPrefix+"next-agent", DefaultReapInterval, zap.NewNop())
	nextReaper.statsProbeWait = time.Millisecond
	nextReaper.kallsymsSysctlFn = func() bool { return false }
	nextReaper.inspectTargetsFn = func(string) (dirTargets, error) {
		return dirTargets{keyToFunc: map[uint64]string{6442555249: "unix_dgram_sendmsg"}}, nil
	}
	nextReaper.rebuildTargetFn = func(string) error { return nil }
	nextReaper.enableStatsFn = func() (io.Closer, error) { return nopCloser{}, nil }
	nextReaper.runCntFn = func(string) (uint64, error) { return 42, nil }
	nextReaper.round()

	for _, dir := range deadDirs {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("next agent reaper failed to reap deferred grace dir %s: err=%v", dir, err)
		}
	}
}

func TestGraceReaper_StopAndWaitHonorsHardBoundWithoutBlockingNoopMu(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()

	const numDirs = 3
	const key = uint64(6442555249)
	const stuckAddr = uint64(0xffffffffc031a300)
	store := autoStateStore{}
	deadDirs := make([]string, 0, numDirs)
	for i := 0; i < numDirs; i++ {
		dir := filepath.Join(root, fmt.Sprintf("%sdead-%02d", GraceDirPrefix, i))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "000001-p"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := store.writeSnapshot(dir, []trampImageRef{{Key: key, Addr: stuckAddr}}); err != nil {
			t.Fatal(err)
		}
		if err := store.writeState(dir, reaperState{
			Flags:           stateCleanSnapshot | stateForcedRebuild,
			FirstSeenBootNs: 1,
			LastProbeBootNs: 1,
			SnapshotCount:   1,
		}); err != nil {
			t.Fatal(err)
		}
		deadDirs = append(deadDirs, dir)
	}

	core, logs := observer.New(zapcore.InfoLevel)
	logger := zap.New(core)

	owner, err := openGraceOwnerInRoot(root, logger)
	if err != nil {
		t.Fatal(err)
	}

	const stopBound = 80 * time.Millisecond
	entered := make(chan struct{})
	unblock := make(chan struct{})
	var enterOnce sync.Once

	r := newGraceReaper(root, owner.self, DefaultReapInterval, logger)
	r.stopWaitTimeout = stopBound
	r.bootNowNs = func() uint64 { return uint64(10 * time.Second) }
	// Seed a non-nil empty noopCache map so we can verify closeNoopCache() runs
	// asynchronously on goroutine exit (nil-ing the map) without blocking shutdown.
	r.noopCache = map[string]*ebpf.Program{}
	// Keep kallsyms visible with a live trampoline address matching owner.attachedKeys
	// so persistCleanSnapshot WOULD write stateCleanSnapshot if GracefulShutdown
	// failed to skip it on a timed-out stopAndWait.
	r.dynamicTrampImageFn = func() bool { return true }
	r.kallsymsSysctlFn = func() bool { return true }
	r.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
		return map[uint64][]uint64{key: {stuckAddr}}, true, nil
	}
	r.inspectTargetsFn = func(string) (dirTargets, error) {
		return dirTargets{keyToFunc: map[uint64]string{key: "unix_dgram_sendmsg"}}, nil
	}
	// Hold r.noopMu while blocked to mirror forceRebuildTarget stuck in kernel
	// trampoline attach/close: GracefulShutdown MUST NOT block on closeNoopCache.
	r.rebuildTargetFn = func(string) error {
		r.noopMu.Lock()
		defer r.noopMu.Unlock()
		enterOnce.Do(func() { close(entered) })
		<-unblock
		return nil
	}
	r.enableStatsFn = func() (io.Closer, error) { return nil, unix.EPERM }

	ctx, cancel := context.WithCancel(context.Background())
	owner.reaper = r
	owner.reaperCancel = cancel
	owner.keysMu.Lock()
	if owner.attachedKeys == nil {
		owner.attachedKeys = make(map[uint64]struct{})
	}
	owner.attachedKeys[key] = struct{}{}
	owner.keysMu.Unlock()
	stateMu.Lock()
	activeOwner = owner
	stateMu.Unlock()

	r.start(ctx)
	r.doneMu.Lock()
	doneCh := r.doneCh
	r.doneMu.Unlock()

	t.Cleanup(func() {
		select {
		case <-unblock:
		default:
			close(unblock)
		}
		select {
		case <-doneCh:
		case <-time.After(2 * time.Second):
			t.Errorf("reaper goroutine did not exit after unblocking probe")
		}
	})

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stuck probe to enter")
	}

	start := time.Now()
	GracefulShutdown(context.Background(), logger)
	elapsed := time.Since(start)

	if elapsed > 500*time.Millisecond {
		t.Fatalf("GracefulShutdown took %v with stopWaitTimeout=%v (blocked on stuck probe or noopMu)", elapsed, stopBound)
	}

	// Fail-closed invariant: because stopAndWait timed out while the reaper
	// goroutine could still allocate a trampoline image or pin a noop program
	// after postRefs, GracefulShutdown MUST NOT persist stateCleanSnapshot.
	if st, ok, serr := (autoStateStore{}).readState(owner.dir); serr != nil {
		t.Fatalf("readState(owner.dir) err = %v", serr)
	} else if ok && st.Flags&stateCleanSnapshot != 0 {
		t.Fatalf("GracefulShutdown persisted stateCleanSnapshot despite timed-out reaper: flags=%#x", st.Flags)
	}

	for _, dir := range deadDirs {
		if _, err := os.Stat(filepath.Join(dir, "000001-p")); err != nil {
			t.Fatalf("grace dir %s missing after bounded shutdown: %v", dir, err)
		}
	}

	// Unblock the stuck probe and wait for clean goroutine exit; verify the
	// deferred warning was logged strictly once (no duplicate on delayed exit)
	// and closeNoopCache ran on exit.
	close(unblock)
	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
		t.Fatal("reaper goroutine did not exit after probe unblocked")
	}

	r.noopMu.Lock()
	cacheAfterExit := r.noopCache
	r.noopMu.Unlock()
	if cacheAfterExit != nil {
		t.Fatalf("noopCache not cleared by reaper goroutine exit after bounded shutdown")
	}

	deferredLogs := filterDeferredLogs(logs)
	if len(deferredLogs) != 1 {
		t.Fatalf("got %d deferred logs, want exactly 1 (logs: %v)", len(deferredLogs), logs.All())
	}
	if deferredLogs[0].Level != zapcore.WarnLevel {
		t.Fatalf("timeout deferred log level = %v, want Warn", deferredLogs[0].Level)
	}
	gotDeferred, ok := deferredLogs[0].ContextMap()["deferredDirs"].(int64)
	if !ok || gotDeferred != numDirs {
		t.Fatalf("deferredDirs = %v (ok=%v), want %d", deferredLogs[0].ContextMap()["deferredDirs"], ok, numDirs)
	}
}

func TestGraceReaper_StatsProbeWaitCancelsPromptly(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()

	const numDirs = 2
	deadDirs := seedPass1DeadGraceDirs(t, root, numDirs)

	core, logs := observer.New(zapcore.InfoLevel)
	logger := zap.New(core)

	closer := &trackingCloser{}
	inWait := make(chan struct{})
	var waitOnce sync.Once

	r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, logger)
	r.statsProbeWait = 10 * time.Second
	r.kallsymsSysctlFn = func() bool { return false }
	r.inspectTargetsFn = func(string) (dirTargets, error) {
		return dirTargets{keyToFunc: map[uint64]string{6442555249: "unix_dgram_sendmsg"}}, nil
	}
	r.rebuildTargetFn = func(string) error { return nil }
	r.enableStatsFn = func() (io.Closer, error) { return closer, nil }
	r.runCntFn = func(string) (uint64, error) {
		waitOnce.Do(func() { close(inWait) })
		return 100, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	r.start(ctx)

	select {
	case <-inWait:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for statsProbeWait")
	}

	start := time.Now()
	exited := r.stopAndWait(cancel)
	elapsed := time.Since(start)

	if !exited {
		t.Fatalf("stopAndWait returned false during cancellable statsProbeWait (elapsed=%v)", elapsed)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("stopAndWait took %v during 10s statsProbeWait, want <= 500ms", elapsed)
	}
	if !closer.closed.Load() {
		t.Fatal("BPF_ENABLE_STATS closer was not closed on context cancellation")
	}

	for _, entry := range logs.All() {
		if strings.Contains(entry.Message, "stats fallback failed") {
			t.Fatalf("unexpected stats fallback failed warning on clean shutdown cancel: %v", entry)
		}
	}
	deferredLogs := filterDeferredLogs(logs)
	if len(deferredLogs) != 1 {
		t.Fatalf("got %d deferred logs, want 1", len(deferredLogs))
	}
	if got, ok := deferredLogs[0].ContextMap()["deferredDirs"].(int64); !ok || got != numDirs {
		t.Fatalf("deferredDirs = %v, want %d", deferredLogs[0].ContextMap()["deferredDirs"], numDirs)
	}
	for _, dir := range deadDirs {
		if _, err := os.Stat(filepath.Join(dir, "000001-p")); err != nil {
			t.Fatalf("grace dir %s pin missing after statsProbeWait cancel: %v", dir, err)
		}
	}
}

func TestGraceReaper_Pass2KallsymsRebuildLoopCancelsPromptly(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()

	deadDirs := seedPass1DeadGraceDirs(t, root, 1)

	core, logs := observer.New(zapcore.InfoLevel)
	logger := zap.New(core)

	keyToFunc := make(map[uint64]string, 8)
	tramps := make(map[uint64][]uint64, 8)
	for i := uint64(1); i <= 8; i++ {
		keyToFunc[i] = fmt.Sprintf("kern_fn_%d", i)
		tramps[i] = []uint64{0xffffffffc0000000 + i*0x100}
	}

	var rebuildCalls atomic.Int32
	firstRebuild := make(chan struct{})
	var firstOnce sync.Once

	r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, logger)
	r.dynamicTrampImageFn = func() bool { return true }
	r.kallsymsSysctlFn = func() bool { return true }
	r.readKallsymsFn = func() (map[uint64][]uint64, bool, error) { return tramps, true, nil }
	r.inspectTargetsFn = func(string) (dirTargets, error) {
		return dirTargets{keyToFunc: keyToFunc}, nil
	}
	r.rebuildTargetFn = func(string) error {
		rebuildCalls.Add(1)
		firstOnce.Do(func() { close(firstRebuild) })
		time.Sleep(150 * time.Millisecond)
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	r.start(ctx)

	select {
	case <-firstRebuild:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pass-2 rebuild")
	}

	start := time.Now()
	exited := r.stopAndWait(cancel)
	elapsed := time.Since(start)

	if !exited {
		t.Fatalf("stopAndWait returned false (elapsed=%v)", elapsed)
	}
	if elapsed > 600*time.Millisecond {
		t.Fatalf("stopAndWait took %v across 8 target rebuilds, want <= 600ms", elapsed)
	}
	if got := rebuildCalls.Load(); got > 2 {
		t.Fatalf("rebuildCalls = %d after cancel, want <= 2", got)
	}
	if _, err := os.Stat(filepath.Join(deadDirs[0], "000001-p")); err != nil {
		t.Fatalf("grace dir missing after cancel: %v", err)
	}
	st, ok, serr := (autoStateStore{}).readState(deadDirs[0])
	if serr != nil || !ok {
		t.Fatalf("readState after cancel = (%+v, %v, %v), want pass-1 state preserved", st, ok, serr)
	}
	if st.Flags&stateDeadSnapshot != 0 {
		t.Fatalf("stateDeadSnapshot set despite cancelled pass-2 rebuild loop: flags=%#x", st.Flags)
	}
	deferredLogs := filterDeferredLogs(logs)
	if len(deferredLogs) != 1 {
		t.Fatalf("got %d deferred logs, want 1", len(deferredLogs))
	}
	if got, ok := deferredLogs[0].ContextMap()["deferredDirs"].(int64); !ok || got != 1 {
		t.Fatalf("deferredDirs = %v, want 1", deferredLogs[0].ContextMap()["deferredDirs"])
	}
}

func TestGraceReaper_StopAndWaitWhenNeverStarted(t *testing.T) {
	resetStateForTest(t)
	r := newGraceReaper(t.TempDir(), GraceDirPrefix+"self", DefaultReapInterval, zap.NewNop())
	cancelled := false
	if !r.stopAndWait(func() { cancelled = true }) {
		t.Fatal("stopAndWait returned false when reaper was never started")
	}
	if !cancelled {
		t.Fatal("stopAndWait did not invoke cancel func when reaper was never started")
	}
}

func TestGraceReaper_Case2ForcedRebuildStatsFallbackCancelsPromptly(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()

	const numDirs = 8
	const key = uint64(6442555249)
	const stuckAddr = uint64(0xffffffffc031a300)
	store := autoStateStore{}
	deadDirs := make([]string, 0, numDirs)
	for i := 0; i < numDirs; i++ {
		dir := filepath.Join(root, fmt.Sprintf("%scase2-%02d", GraceDirPrefix, i))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "000001-p"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := store.writeSnapshot(dir, []trampImageRef{{Key: key, Addr: stuckAddr}}); err != nil {
			t.Fatal(err)
		}
		if err := store.writeState(dir, reaperState{
			Flags:           stateCleanSnapshot | stateForcedRebuild,
			FirstSeenBootNs: 1,
			LastProbeBootNs: 1,
			SnapshotCount:   1,
		}); err != nil {
			t.Fatal(err)
		}
		deadDirs = append(deadDirs, dir)
	}

	core, logs := observer.New(zapcore.InfoLevel)
	logger := zap.New(core)

	var probeCalls atomic.Int32
	var completedCalls atomic.Int32
	firstStarted := make(chan struct{})
	var startOnce sync.Once

	r := newGraceReaper(root, GraceDirPrefix+"self", DefaultReapInterval, logger)
	r.bootNowNs = func() uint64 { return uint64(10 * time.Second) }
	r.dynamicTrampImageFn = func() bool { return true }
	r.kallsymsSysctlFn = func() bool { return true }
	r.readKallsymsFn = func() (map[uint64][]uint64, bool, error) {
		return map[uint64][]uint64{key: {stuckAddr}}, true, nil
	}
	r.inspectTargetsFn = func(string) (dirTargets, error) {
		return dirTargets{keyToFunc: map[uint64]string{key: "unix_dgram_sendmsg"}}, nil
	}
	r.rebuildTargetFn = func(string) error {
		probeCalls.Add(1)
		startOnce.Do(func() { close(firstStarted) })
		time.Sleep(150 * time.Millisecond)
		return nil
	}
	r.enableStatsFn = func() (io.Closer, error) {
		completedCalls.Add(1)
		return nil, unix.EPERM
	}

	ctx, cancel := context.WithCancel(context.Background())
	r.start(ctx)

	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for case-2 stats fallback probe")
	}

	start := time.Now()
	exited := r.stopAndWait(cancel)
	elapsed := time.Since(start)

	if !exited {
		t.Fatalf("stopAndWait returned false (elapsed=%v)", elapsed)
	}
	if elapsed > 600*time.Millisecond {
		t.Fatalf("stopAndWait took %v across %d case-2 dirs, want <= 600ms", elapsed, numDirs)
	}
	if got := probeCalls.Load(); got > 2 {
		t.Fatalf("probeCalls = %d after cancel, want <= 2", got)
	}
	for _, dir := range deadDirs {
		if _, err := os.Stat(filepath.Join(dir, "000001-p")); err != nil {
			t.Fatalf("case-2 grace dir %s missing after cancel: %v", dir, err)
		}
	}
	deferredLogs := filterDeferredLogs(logs)
	if len(deferredLogs) != 1 {
		t.Fatalf("got %d deferred logs, want 1", len(deferredLogs))
	}
	wantDeferred := int64(numDirs - int(completedCalls.Load()))
	if got, ok := deferredLogs[0].ContextMap()["deferredDirs"].(int64); !ok || got != wantDeferred {
		t.Fatalf("deferredDirs = %v, want %d", deferredLogs[0].ContextMap()["deferredDirs"], wantDeferred)
	}
}

type blockingPinLink struct {
	link.Link
	entered   chan struct{}
	unblock   chan struct{}
	enterOnce sync.Once
	pinErr    error
}

func (b *blockingPinLink) Pin(string) error {
	b.enterOnce.Do(func() { close(b.entered) })
	<-b.unblock
	return b.pinErr
}

func TestGraceReaper_TimedOutRetryAnchorsRetainedOnShutdown(t *testing.T) {
	resetStateForTest(t)
	root := t.TempDir()

	owner, err := openGraceOwnerInRoot(root, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}

	stub := &blockingPinLink{
		entered: make(chan struct{}),
		unblock: make(chan struct{}),
		pinErr:  unix.ENOSPC,
	}
	owner.anchorMu.Lock()
	owner.unpinnedAnchors = []pendingAnchor{{
		funcName: "unix_dgram_sendmsg",
		linkPath: filepath.Join(root, "unix_dgram_sendmsg-link"),
		lnk:      stub,
	}}
	owner.anchorMu.Unlock()

	r := newGraceReaper(root, owner.self, DefaultReapInterval, zap.NewNop())
	r.stopWaitTimeout = 60 * time.Millisecond
	r.retryAnchorsFn = owner.retryUnpinnedAnchors

	ctx, cancel := context.WithCancel(context.Background())
	owner.reaper = r
	owner.reaperCancel = cancel
	stateMu.Lock()
	activeOwner = owner
	stateMu.Unlock()

	r.start(ctx)
	r.doneMu.Lock()
	doneCh := r.doneCh
	r.doneMu.Unlock()

	t.Cleanup(func() {
		select {
		case <-stub.unblock:
		default:
			close(stub.unblock)
		}
		select {
		case <-doneCh:
		case <-time.After(2 * time.Second):
			t.Errorf("reaper goroutine did not exit after unblocking anchor Pin")
		}
	})

	select {
	case <-stub.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for retryUnpinnedAnchors to enter Pin")
	}

	// GracefulShutdown times out stopAndWait while retryUnpinnedAnchors still
	// holds the popped pendingAnchor locally, so retainUnpinnedAnchorsOnShutdown
	// sees an empty owner.unpinnedAnchors slice.
	start := time.Now()
	GracefulShutdown(context.Background(), zap.NewNop())
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("GracefulShutdown took %v with stuck retryUnpinnedAnchors, want <= 500ms", elapsed)
	}

	// Unblock Pin (returning ENOSPC) and wait for the reaper goroutine to exit.
	// Because shuttingDown is true, retryUnpinnedAnchors MUST move the still-unpinned
	// link into retainedAnchorLinks instead of re-appending onto the orphaned owner.
	close(stub.unblock)
	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
		t.Fatal("reaper goroutine did not exit after anchor Pin unblocked")
	}

	owner.anchorMu.Lock()
	leftOnOwner := len(owner.unpinnedAnchors)
	owner.anchorMu.Unlock()
	if leftOnOwner != 0 {
		t.Fatalf("owner.unpinnedAnchors has %d entries after shutdown retry, want 0", leftOnOwner)
	}

	stateMu.Lock()
	retained := append([]link.Link(nil), retainedAnchorLinks...)
	stateMu.Unlock()
	if len(retained) != 1 || retained[0] != stub {
		t.Fatalf("retainedAnchorLinks = %v (len=%d), want [%p]", retained, len(retained), stub)
	}
}
