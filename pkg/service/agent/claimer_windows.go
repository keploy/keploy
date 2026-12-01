//go:build windows

package agent

import "go.keploy.io/server/v3/pkg/agent/winproc"

// procAlive reports whether process pid is the one created at start and has
// not exited: an exited process whose object another handle keeps has
// exited, and a reused pid has another creation time.
func procAlive(pid int, start uint64) bool {
	got, ok := procStart(pid)
	return ok && got == start
}

// procStart is process pid's creation time (FILETIME), false when no process
// has that pid, it has exited, or this user may not open it.
func procStart(pid int) (uint64, bool) {
	return winproc.ProcStart(pid)
}

// zombieExited is true: procStatStart reads a /proc, which Windows has not,
// so it never asks.
var zombieExited = func(int) bool { return true }

// procDescends reports whether pid is ancestor or one of its descendants,
// using the shared Windows Toolhelp32 + creation-time lineage walk.
func procDescends(pid, ancestor int) bool {
	return winproc.Descends(pid, ancestor)
}

// procChildStart is process child's creation time when it is a running child
// of process parent (directChild), its parent read from a snapshot of the
// system's processes taken after its creation time is read.
func procChildStart(child, parent int) (uint64, bool) {
	return winproc.DirectChildStart(child, parent)
}
