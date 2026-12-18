//go:build windows

package proxy

import (
	"math"

	"golang.org/x/sys/windows"
)

// ProgramOf is the program process pid runs: its full executable image path
// from QueryFullProcessImageName; "" when pid is not a running process or
// cannot be opened. A LIVE row and a mocked-local row name a listener's
// program by it (models.LiveRow.Exe, models.MockedRow.Exe).
func ProgramOf(pid int) string {
	if pid <= 0 || int64(pid) > math.MaxUint32 {
		return ""
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return ""
	}
	defer func() { _ = windows.CloseHandle(h) }()
	if ev, err := windows.WaitForSingleObject(h, 0); err != nil || ev != uint32(windows.WAIT_TIMEOUT) {
		return ""
	}
	size := uint32(windows.MAX_PATH)
	for try := 0; try < 4; try++ {
		buf := make([]uint16, size)
		n := size
		err := windows.QueryFullProcessImageName(h, 0, &buf[0], &n)
		if err == nil {
			return windows.UTF16ToString(buf[:n])
		}
		if err != windows.ERROR_INSUFFICIENT_BUFFER {
			return ""
		}
		size *= 2
	}
	return ""
}
