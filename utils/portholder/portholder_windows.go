//go:build windows

package portholder

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	iphlpapi                = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetExtendedTcpTable = iphlpapi.NewProc("GetExtendedTcpTable")
	procGetExtendedUdpTable = iphlpapi.NewProc("GetExtendedUdpTable")
)

const (
	tcpTableOwnerPIDListener = 3 // TCP_TABLE_OWNER_PID_LISTENER
	udpTableOwnerPID         = 1 // UDP_TABLE_OWNER_PID

	mibTCPRowSize  = 24 // sizeof(MIB_TCPROW_OWNER_PID)
	mibTCP6RowSize = 56 // sizeof(MIB_TCP6ROW_OWNER_PID)
	mibUDPRowSize  = 12 // sizeof(MIB_UDPROW_OWNER_PID)
	mibUDP6RowSize = 28 // sizeof(MIB_UDP6ROW_OWNER_PID)
)

func heldOS(proto Proto, port uint16, opts Options) (bool, error) {
	selfPID := uint32(os.Getpid())
	switch proto {
	case ProtoTCP:
		for _, family := range []uint32{windows.AF_INET, windows.AF_INET6} {
			buf, err := queryExtendedTable(procGetExtendedTcpTable, family, tcpTableOwnerPIDListener)
			if err != nil {
				if family == windows.AF_INET6 {
					continue
				}
				return false, err
			}
			if matchWindowsTCPTable(buf, family == windows.AF_INET6, port, selfPID, opts) {
				return true, nil
			}
		}
		return false, nil
	case ProtoUDP:
		for _, family := range []uint32{windows.AF_INET, windows.AF_INET6} {
			buf, err := queryExtendedTable(procGetExtendedUdpTable, family, udpTableOwnerPID)
			if err != nil {
				if family == windows.AF_INET6 {
					continue
				}
				return false, err
			}
			if matchWindowsUDPTable(buf, family == windows.AF_INET6, port, selfPID, opts) {
				return true, nil
			}
		}
		return false, nil
	default:
		return false, fmt.Errorf("portholder: unknown proto %d", proto)
	}
}

func queryExtendedTable(proc *windows.LazyProc, family, tableClass uint32) ([]byte, error) {
	var size uint32
	for attempt := 0; attempt < 6; attempt++ {
		var ptr uintptr
		var buf []byte
		if size > 0 {
			buf = make([]byte, size)
			ptr = uintptr(unsafe.Pointer(&buf[0]))
		}
		r1, _, _ := proc.Call(
			ptr,
			uintptr(unsafe.Pointer(&size)),
			0, // bOrder = FALSE
			uintptr(family),
			uintptr(tableClass),
			0, // Reserved
		)
		if r1 == 0 {
			return buf, nil
		}
		if r1 == uintptr(windows.ERROR_INSUFFICIENT_BUFFER) {
			if size == 0 {
				size = 4096
			}
			continue
		}
		return nil, windows.Errno(r1)
	}
	return nil, fmt.Errorf("portholder: %s buffer kept growing", proc.Name)
}

func ntohs32(v uint32) uint16 {
	return uint16(v&0xff)<<8 | uint16((v>>8)&0xff)
}

func matchWindowsTCPTable(buf []byte, isV6 bool, targetPort uint16, selfPID uint32, opts Options) bool {
	if len(buf) < 4 {
		return false
	}
	n := int(binary.LittleEndian.Uint32(buf[0:4]))
	rowSize := mibTCPRowSize
	if isV6 {
		rowSize = mibTCP6RowSize
	}
	for i := 0; i < n; i++ {
		off := 4 + i*rowSize
		if off+rowSize > len(buf) {
			break
		}
		row := buf[off : off+rowSize]
		var port uint16
		var pid uint32
		var addr netip.Addr
		if !isV6 {
			addr = netip.AddrFrom4([4]byte(row[4:8]))
			port = ntohs32(binary.LittleEndian.Uint32(row[8:12]))
			pid = binary.LittleEndian.Uint32(row[20:24])
		} else {
			addr = netip.AddrFrom16([16]byte(row[0:16]))
			port = ntohs32(binary.LittleEndian.Uint32(row[20:24]))
			pid = binary.LittleEndian.Uint32(row[52:56])
		}
		if port != targetPort {
			continue
		}
		if opts.ExcludeOwnPID && pid == selfPID {
			continue
		}
		if addrMatches(addr, opts) {
			return true
		}
	}
	return false
}

func matchWindowsUDPTable(buf []byte, isV6 bool, targetPort uint16, selfPID uint32, opts Options) bool {
	if len(buf) < 4 {
		return false
	}
	n := int(binary.LittleEndian.Uint32(buf[0:4]))
	rowSize := mibUDPRowSize
	if isV6 {
		rowSize = mibUDP6RowSize
	}
	for i := 0; i < n; i++ {
		off := 4 + i*rowSize
		if off+rowSize > len(buf) {
			break
		}
		row := buf[off : off+rowSize]
		var port uint16
		var pid uint32
		var addr netip.Addr
		if !isV6 {
			addr = netip.AddrFrom4([4]byte(row[0:4]))
			port = ntohs32(binary.LittleEndian.Uint32(row[4:8]))
			pid = binary.LittleEndian.Uint32(row[8:12])
		} else {
			addr = netip.AddrFrom16([16]byte(row[0:16]))
			port = ntohs32(binary.LittleEndian.Uint32(row[20:24]))
			pid = binary.LittleEndian.Uint32(row[24:28])
		}
		if port != targetPort {
			continue
		}
		if opts.ExcludeOwnPID && pid == selfPID {
			continue
		}
		if addrMatches(addr, opts) {
			return true
		}
	}
	return false
}
