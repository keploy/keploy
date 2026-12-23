//go:build darwin

package utils

import "golang.org/x/sys/unix"

// processStartTimeOf returns the process creation timestamp in microseconds
// since the Unix epoch from kern.proc.pid, or 0 if unavailable.
func processStartTimeOf(pid int) uint64 {
	if pid <= 0 {
		return 0
	}
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || kp == nil {
		return 0
	}
	sec := kp.Proc.P_starttime.Sec
	usec := kp.Proc.P_starttime.Usec
	if sec < 0 || usec < 0 {
		return 0
	}
	return uint64(sec)*1_000_000 + uint64(usec)
}
