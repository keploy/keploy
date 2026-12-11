//go:build windows

package utils

import (
	"os/exec"
	"sync/atomic"
)

// SpawnedProcess represents a child process created inside Keploy's Windows
// pseudo console (ConPTY) by NativeProcessSpawn.
//
// When the caller requested windows.CREATE_SUSPENDED in extraFlags, the child's
// primary thread remains suspended until Resume is called so the caller can
// strip privileges, attach a job object, and inject an interception shim before
// any user code runs. On any setup error before Resume, call Kill to terminate
// the suspended child and release its thread handle and ConPTY resources.
type SpawnedProcess struct {
	PID    uint32
	Resume func() error
	Kill   func() error
}

// NativeProcessSpawn creates cmd inside Keploy's Windows pseudo console
// (ConPTY) with extraFlags OR'd into CreateProcess's CreationFlags (for
// example, windows.CREATE_SUSPENDED).
//
// The caller may mutate cmd.Env and cmd.Dir before invoking NativeProcessSpawn;
// both are read when the spawn function is called.
type NativeProcessSpawn func(cmd *exec.Cmd, extraFlags uint32) (*SpawnedProcess, error)

// nativeAppStarterWithSpawn, when set, wraps native application creation on
// Windows so an interception backend can create the process suspended inside
// Keploy's ConPTY, inject its shim, and resume it before ExecuteCommand waits.
var nativeAppStarterWithSpawn atomic.Pointer[func(cmd *exec.Cmd, spawn NativeProcessSpawn) error]

// SetNativeAppStarterWithSpawn installs the starter used for native
// application launches on Windows. Passing nil clears it.
func SetNativeAppStarterWithSpawn(fn func(cmd *exec.Cmd, spawn NativeProcessSpawn) error) {
	if fn == nil {
		nativeAppStarterWithSpawn.Store(nil)
		return
	}
	nativeAppStarterWithSpawn.Store(&fn)
}

// startApplicationWithSpawn runs cmd through the registered Windows native
// starter when kind == Native and one is installed, or calls spawn(cmd, 0)
// directly otherwise.
//
// kind gates this deliberately: ExecuteCommand also runs pre- and post-test
// orchestration scripts (utils.Empty) and docker commands, which must never be
// instrumented.
func startApplicationWithSpawn(cmd *exec.Cmd, kind CmdType, spawn NativeProcessSpawn) error {
	if kind != Native {
		_, err := spawn(cmd, 0)
		return err
	}
	if fn := nativeAppStarterWithSpawn.Load(); fn != nil {
		return (*fn)(cmd, spawn)
	}
	_, err := spawn(cmd, 0)
	return err
}
