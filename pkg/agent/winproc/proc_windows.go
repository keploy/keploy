//go:build windows

package winproc

import (
	"errors"
	"math"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ProcStart returns process pid's creation time (FILETIME: 100 ns intervals
// since 1601) when pid is a live (non-exited) process this user may query, or
// false otherwise. The requested access rights require no elevation for the
// user's own processes.
func ProcStart(pid int) (uint64, bool) {
	if pid <= 0 || int64(pid) > math.MaxUint32 {
		return 0, false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return 0, false
	}
	defer func() { _ = windows.CloseHandle(h) }()
	// A process handle is signaled once the process exits, even while another
	// open handle keeps the kernel process object (and its PID) alive.
	if ev, err := windows.WaitForSingleObject(h, 0); err != nil || ev != uint32(windows.WAIT_TIMEOUT) {
		return 0, false
	}
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return 0, false
	}
	return uint64(created.HighDateTime)<<32 | uint64(created.LowDateTime), true
}

// ProcessParents snapshots every process's parent PID via Toolhelp32, which a
// standard user calls with no elevation.
func ProcessParents() (map[int]int, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = windows.CloseHandle(snap) }()
	parents := map[int]int{}
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		parents[int(e.ProcessID)] = int(e.ParentProcessID)
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return nil, err
	}
	return parents, nil
}

// Descends reports whether pid is ancestor or one of its descendants, from one
// Toolhelp32 process snapshot and each link's live creation time
// (DescendsByCreation). A process whose parent has exited descends from no
// one, matching Linux reparenting to init and preventing PID-recycling false
// positives.
func Descends(pid, ancestor int) bool {
	if pid <= 0 || ancestor <= 0 {
		return false
	}
	if pid == ancestor {
		return true
	}
	parents, err := ProcessParents()
	if err != nil {
		return false
	}
	return DescendsByCreation(pid, ancestor, func(p int) (int, bool) {
		ppid, ok := parents[p]
		return ppid, ok
	}, ProcStart)
}

// DirectChildStart returns child's creation time when it is a running direct
// child of parent (DirectChild), reading the parent snapshot after child's
// creation time.
func DirectChildStart(child, parent int) (uint64, bool) {
	return DirectChild(child, parent, func(pid int) (int, bool) {
		parents, err := ProcessParents()
		if err != nil {
			return 0, false
		}
		ppid, ok := parents[pid]
		return ppid, ok
	}, ProcStart)
}
