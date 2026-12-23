//go:build windows

package winproc

import (
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procGetExtendedTCPTable = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("GetExtendedTcpTable")

// TCPTable reads family af's GetExtendedTcpTable table of the given class
// (TCPTableOwnerPIDListener or TCPTableOwnerPIDConnections) into a buffer
// starting at first bytes, retrying with TCPTableHeadroom on
// ERROR_INSUFFICIENT_BUFFER. A standard user reads every process's rows with
// no elevation.
func TCPTable(af, class, first uint32) ([]byte, error) {
	if err := procGetExtendedTCPTable.Find(); err != nil {
		return nil, fmt.Errorf("the system's TCP tables cannot be read: %w", err)
	}
	buf, err := ReadTCPTable(first, TCPTableHeadroom, TCPTableMaxTries, windows.ERROR_INSUFFICIENT_BUFFER, func(buf []byte, size *uint32) syscall.Errno {
		r, _, _ := procGetExtendedTCPTable.Call(
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(unsafe.Pointer(size)),
			0,
			uintptr(af),
			uintptr(class),
			0,
		)
		return syscall.Errno(r)
	})
	if err != nil {
		return nil, fmt.Errorf("reading the system's TCP table of address family %d: %w", af, err)
	}
	return buf, nil
}
