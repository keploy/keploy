package utils

import (
	"context"
	"sync"
	"time"
)

// AppProcSample is one live process in the launched application's process tree.
type AppProcSample struct {
	PID       int
	StartTime uint64
	CPU       time.Duration
}

// AppListenEndpoint is one TCP listening socket owned by the launched
// application's process tree.
type AppListenEndpoint struct {
	Addr  string // host:port as bound (e.g. "127.0.0.1:8080", "[::1]:8080", "0.0.0.0:8080")
	Port  int
	NetNS string // network namespace identifier, when known
}

// AppTreeState is one snapshot of the launched application's process tree.
type AppTreeState struct {
	// Supported is true on platforms where keploy inspects the process tree's
	// CPU and listening sockets (Linux /proc). When false, Ports/Listens are
	// not known (rather than proven empty).
	Supported bool
	// Alive is true when at least one process of the launched tree is visible.
	Alive bool
	// Procs are the live processes observed in the tree.
	Procs []AppProcSample
	// Listens are the distinct listening TCP sockets owned by the tree, sorted.
	Listens []AppListenEndpoint
	// Ports are the distinct listening TCP ports owned by the tree, sorted.
	Ports []int
}

type appPIDKey struct{}

type appPIDRoom struct {
	mu        sync.RWMutex
	pid       int
	startTime uint64
}

// WithAppPID returns ctx with room for the pid (and OS process start time) of
// the application command ExecuteCommand starts under it (a native command's;
// a docker command's pid is docker's client, not the application). Every
// context derived from the returned one shares that room: the latest start's
// pid and launch-time startTime are the ones read.
func WithAppPID(ctx context.Context) context.Context {
	if _, ok := ctx.Value(appPIDKey{}).(*appPIDRoom); ok {
		return ctx
	}
	return context.WithValue(ctx, appPIDKey{}, &appPIDRoom{})
}

// NoteAppPID keeps pid and its OS process creation timestamp (captured at
// launch time to defend against PID reuse before the first dial) in the room
// WithAppPID made in ctx; a no-op on a ctx without one.
func NoteAppPID(ctx context.Context, pid int) {
	if room, ok := ctx.Value(appPIDKey{}).(*appPIDRoom); ok {
		start := processStartTimeOf(pid)
		room.mu.Lock()
		room.pid = pid
		room.startTime = start
		room.mu.Unlock()
	}
}

// AppPID is the pid NoteAppPID kept in ctx, 0 when none.
func AppPID(ctx context.Context) int {
	if room, ok := ctx.Value(appPIDKey{}).(*appPIDRoom); ok {
		room.mu.RLock()
		pid := room.pid
		room.mu.RUnlock()
		return pid
	}
	return 0
}

// AppPIDStartTime returns the pid NoteAppPID kept in ctx alongside the OS
// process start timestamp captured at NoteAppPID time (0 when unavailable on
// this platform or when pid could not be inspected).
func AppPIDStartTime(ctx context.Context) (int, uint64) {
	if room, ok := ctx.Value(appPIDKey{}).(*appPIDRoom); ok {
		room.mu.RLock()
		pid, start := room.pid, room.startTime
		room.mu.RUnlock()
		return pid, start
	}
	return 0, 0
}

// AppTreeSnapshot inspects the launched application's process tree (AppPID and
// its descendants) in a single pass, returning its live processes (with own CPU
// time) and listening TCP sockets across every network namespace in the tree.
// When no pid was noted on ctx, Supported is false.
func AppTreeSnapshot(ctx context.Context) AppTreeState {
	pid, start := AppPIDStartTime(ctx)
	if pid <= 0 {
		return AppTreeState{}
	}
	return appTreeSnapshotOf(pid, start)
}

// AppListenPorts is the TCP ports the application keploy started (AppPID)
// and its child processes listen on, sorted, each once. Nil when keploy does
// not know the application's pid, when the platform does not say (only
// Linux's /proc does), or when the processes cannot be read.
func AppListenPorts(ctx context.Context) []int {
	return AppTreeSnapshot(ctx).Ports
}
