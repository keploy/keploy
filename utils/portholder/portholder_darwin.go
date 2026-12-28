//go:build darwin

package portholder

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// macOS socket table inspection via SYS_proc_info (proc_listallpids +
// PROC_PIDLISTFDS + PROC_PIDFDSOCKETINFO). Unlike net.inet.tcp.pcblist64,
// which hides other processes' PCBs from unprivileged callers on macOS 27+,
// proc_info exposes every readable process's TCP LISTEN and bound UDP sockets
// and waits on no held exec/posix_spawn.
const (
	sysProcInfo          = 336 // SYS_proc_info
	procInfoCallListPIDs = 1   // PROC_INFO_CALL_LISTPIDS
	procInfoCallPIDInfo  = 2   // PROC_INFO_CALL_PIDINFO
	procInfoCallFDInfo   = 3   // PROC_INFO_CALL_PIDFDINFO
	procAllPIDs          = 1   // PROC_ALL_PIDS
	procPIDListFDs       = 1   // PROC_PIDLISTFDS
	procPIDFDSocketInfo  = 3   // PROC_PIDFDSOCKETINFO
	proxFDTypeSocket     = 2   // PROX_FDTYPE_SOCKET
	sockinfoIn           = 1   // SOCKINFO_IN (UDP / raw inet)
	sockinfoTCP          = 2   // SOCKINFO_TCP
	tcpsListen           = 1   // TCPS_LISTEN
	iniIPv4              = 1   // INI_IPV4
	iniIPv6              = 2   // INI_IPV6
	procFDInfoSize       = 8   // sizeof(struct proc_fdinfo)
	socketFDInfoSize     = 792 // sizeof(struct socket_fdinfo)
	offSoiType           = 176 // pfi (24) + socket_info.soi_type (152)
	offSoiKind           = 256 // pfi (24) + socket_info.soi_kind (232)
	offInsi              = 264 // pfi (24) + socket_info.soi_proto (240): struct in_sockinfo
	offInsiLport         = offInsi + 4
	offInsiVflag         = offInsi + 24
	offInsiLaddr         = offInsi + 48
	offTCPState          = offInsi + 80
	maxRetries           = 4
	fdHeadroom           = 32
)

func procInfo(call, pid, flavor int, arg uint64, buf []byte) (int, error) {
	var p unsafe.Pointer
	if len(buf) > 0 {
		p = unsafe.Pointer(&buf[0])
	}
	n, _, errno := unix.Syscall6(sysProcInfo, uintptr(call), uintptr(pid), uintptr(flavor), uintptr(arg), uintptr(p), uintptr(len(buf)))
	if errno != 0 {
		return 0, errno
	}
	return int(n), nil
}

func listAllPIDs() ([]int, error) {
	size, err := procInfo(procInfoCallListPIDs, procAllPIDs, 0, 0, nil)
	if err != nil {
		return nil, err
	}
	for try := 0; try < maxRetries; try++ {
		buf := make([]byte, size+64*4)
		n, err := procInfo(procInfoCallListPIDs, procAllPIDs, 0, 0, buf)
		if err != nil {
			return nil, err
		}
		if n >= len(buf) {
			size = n * 2
			continue
		}
		pids := make([]int, 0, n/4)
		for off := 0; off+4 <= n; off += 4 {
			pid := int(int32(binary.LittleEndian.Uint32(buf[off:])))
			if pid > 0 {
				pids = append(pids, pid)
			}
		}
		return pids, nil
	}
	return nil, fmt.Errorf("portholder: process list kept growing")
}

func listSocketFDs(pid int) ([]int32, error) {
	size, err := procInfo(procInfoCallPIDInfo, pid, procPIDListFDs, 0, nil)
	if err != nil {
		return nil, err
	}
	for try := 0; try < maxRetries; try++ {
		buf := make([]byte, size+fdHeadroom*procFDInfoSize)
		n, err := procInfo(procInfoCallPIDInfo, pid, procPIDListFDs, 0, buf)
		if err != nil {
			return nil, err
		}
		if n >= len(buf) {
			size = n * 2
			continue
		}
		var fds []int32
		for off := 0; off+procFDInfoSize <= n; off += procFDInfoSize {
			if binary.LittleEndian.Uint32(buf[off+4:]) == proxFDTypeSocket {
				fds = append(fds, int32(binary.LittleEndian.Uint32(buf[off:])))
			}
		}
		return fds, nil
	}
	return nil, fmt.Errorf("portholder: pid %d fd table kept growing", pid)
}

func heldOS(proto Proto, port uint16, opts Options) (bool, error) {
	pids, err := listAllPIDs()
	if err != nil {
		return false, err
	}
	selfPID := os.Getpid()
	excludeFD := make(map[int32]struct{}, len(opts.ExcludeFDs))
	for _, fd := range opts.ExcludeFDs {
		excludeFD[int32(fd)] = struct{}{}
	}
	buf := make([]byte, socketFDInfoSize)
	for _, pid := range pids {
		if opts.ExcludeOwnPID && pid == selfPID {
			continue
		}
		fds, err := listSocketFDs(pid)
		if err != nil {
			// EPERM (other user's process) or ESRCH (exited): skip.
			continue
		}
		for _, fd := range fds {
			if pid == selfPID {
				if _, skip := excludeFD[fd]; skip {
					continue
				}
			}
			n, err := procInfo(procInfoCallFDInfo, pid, procPIDFDSocketInfo, uint64(fd), buf)
			if err != nil || n < socketFDInfoSize {
				continue
			}
			if matchDarwinSocketFDInfo(buf, proto, port, opts) {
				return true, nil
			}
		}
	}
	return false, nil
}

func matchDarwinSocketFDInfo(b []byte, proto Proto, targetPort uint16, opts Options) bool {
	if len(b) < socketFDInfoSize {
		return false
	}
	kind := int32(binary.LittleEndian.Uint32(b[offSoiKind:]))
	switch proto {
	case ProtoTCP:
		if kind != sockinfoTCP {
			return false
		}
		if binary.LittleEndian.Uint32(b[offTCPState:]) != tcpsListen {
			return false
		}
	case ProtoUDP:
		if kind != sockinfoIn {
			return false
		}
		if int32(binary.LittleEndian.Uint32(b[offSoiType:])) != unix.SOCK_DGRAM {
			return false
		}
	default:
		return false
	}
	lport := binary.BigEndian.Uint16(b[offInsiLport:])
	if lport != targetPort {
		return false
	}
	vflag := b[offInsiVflag]
	var addr netip.Addr
	switch {
	case vflag&iniIPv4 != 0:
		addr = netip.AddrFrom4([4]byte(b[offInsiLaddr+12 : offInsiLaddr+16]))
	case vflag&iniIPv6 != 0:
		addr = netip.AddrFrom16([16]byte(b[offInsiLaddr : offInsiLaddr+16]))
	default:
		return false
	}
	return addrMatches(addr, opts)
}
