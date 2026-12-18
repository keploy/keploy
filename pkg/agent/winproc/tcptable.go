package winproc

import (
	"encoding/binary"
	"fmt"
	"math"
	"net"
	"net/netip"
	"sort"
	"syscall"
)

// Constants describing Windows GetExtendedTcpTable classes, states, and buffer
// sizing (tcpmib.h).
const (
	// TCPStateListen is MIB_TCP_STATE_LISTEN (2).
	TCPStateListen = 2
	// TCPTableOwnerPIDListener is TCP_TABLE_OWNER_PID_LISTENER (3).
	TCPTableOwnerPIDListener = 3
	// TCPTableOwnerPIDConnections is TCP_TABLE_OWNER_PID_CONNECTIONS (4).
	TCPTableOwnerPIDConnections = 4
	// TCPTableHeadroom adds space for 64 MIB_TCP6ROW_OWNER_PID rows whenever a
	// table grows between the size probe and the retry read.
	TCPTableHeadroom = 64 * 56
	// TCPTableMaxTries bounds retries on ERROR_INSUFFICIENT_BUFFER.
	TCPTableMaxTries = 4
)

// HeldTCPState lists MIB_TCP_STATE values in which a process can still hold a
// connected TCP socket: ESTAB, FIN_WAIT1, FIN_WAIT2, CLOSE_WAIT, CLOSING, and
// LAST_ACK.
var HeldTCPState = map[uint32]bool{
	5:  true, // MIB_TCP_STATE_ESTAB
	6:  true, // MIB_TCP_STATE_FIN_WAIT1
	7:  true, // MIB_TCP_STATE_FIN_WAIT2
	8:  true, // MIB_TCP_STATE_CLOSE_WAIT
	9:  true, // MIB_TCP_STATE_CLOSING
	10: true, // MIB_TCP_STATE_LAST_ACK
}

// TCPRowLayout describes the byte offsets of a row returned by Windows
// GetExtendedTcpTable for TCP_TABLE_OWNER_PID_LISTENER or
// TCP_TABLE_OWNER_PID_CONNECTIONS. A table starts with a little-endian uint32
// row count followed by that many fixed-size rows. DWORD fields are
// little-endian, except addresses (network byte order) and TCP ports (network
// byte order in the low 16 bits of the DWORD).
type TCPRowLayout struct {
	Size, AddrLen                 int
	State, LocalAddr, LocalPort   int
	RemoteAddr, RemotePort, Owner int
}

var (
	// TCP4Rows is the layout of MIB_TCPROW_OWNER_PID (AF_INET):
	// dwState(0), dwLocalAddr(4), dwLocalPort(8),
	// dwRemoteAddr(12), dwRemotePort(16), dwOwningPid(20).
	TCP4Rows = TCPRowLayout{
		Size: 24, AddrLen: 4,
		State: 0, LocalAddr: 4, LocalPort: 8,
		RemoteAddr: 12, RemotePort: 16, Owner: 20,
	}
	// TCP6Rows is the layout of MIB_TCP6ROW_OWNER_PID (AF_INET6):
	// ucLocalAddr[16](0), dwLocalScopeId(16), dwLocalPort(20),
	// ucRemoteAddr[16](24), dwRemoteScopeId(40), dwRemotePort(44),
	// dwState(48), dwOwningPid(52).
	TCP6Rows = TCPRowLayout{
		Size: 56, AddrLen: 16,
		LocalAddr: 0, LocalPort: 20,
		RemoteAddr: 24, RemotePort: 44, State: 48, Owner: 52,
	}
)

// ReadTCPTable reads a dynamically sized Windows TCP table: call fills buf and
// returns 0 on success, or returns tooSmall while updating *size to the
// required byte length. On tooSmall it reallocates size+headroom and retries
// up to tries times.
func ReadTCPTable(first, headroom uint32, tries int, tooSmall syscall.Errno, call func(buf []byte, size *uint32) syscall.Errno) ([]byte, error) {
	if first == 0 || tries <= 0 {
		return nil, fmt.Errorf("invalid TCP table read parameters: first=%d tries=%d", first, tries)
	}
	size := first
	for try := 0; try < tries; try++ {
		buf := make([]byte, size)
		switch errno := call(buf, &size); errno {
		case 0:
			return buf, nil
		case tooSmall:
			if size == 0 {
				size = first
			}
			if size > math.MaxUint32-headroom {
				return nil, fmt.Errorf("the TCP table size %d overflows", size)
			}
			size += headroom
		default:
			return nil, errno
		}
	}
	return nil, fmt.Errorf("the TCP table kept growing while it was read, %d times", tries)
}

// TCPListenerOwner finds the owning PID of a TCP listener matching ip:port
// across raw Windows AF_INET (v4) and AF_INET6 (v6) owner-PID tables. Either
// table may be nil/empty if that family was not queried.
//
// Matching is strictly within the same address family (after unmapping any
// IPv4-mapped IPv6 address), preferring:
//  1. an exact address match,
//  2. a same-family wildcard (0.0.0.0 for IPv4, :: for IPv6).
//
// Cross-family wildcards never match: on Windows, a dual-stack [::] listener
// already appears as 0.0.0.0 in the AF_INET table, whereas an IPV6_V6ONLY [::]
// listener appears only in AF_INET6 and refuses IPv4 connections.
func TCPListenerOwner(v4, v6 []byte, ip net.IP, port uint32) (pid int, listening bool, err error) {
	if port == 0 || port > math.MaxUint16 {
		return 0, false, nil
	}
	want, ok := netip.AddrFromSlice(ip)
	if !ok {
		return 0, false, nil
	}
	want = want.Unmap().WithZone("")
	wantPort := uint16(port)

	var bestRank, bestPID int
	var found bool
	if err := scanListeners(v4, TCP4Rows, want, wantPort, &bestRank, &bestPID, &found); err != nil {
		return 0, false, err
	}
	if err := scanListeners(v6, TCP6Rows, want, wantPort, &bestRank, &bestPID, &found); err != nil {
		return 0, false, err
	}
	if !found {
		return 0, false, nil
	}
	return bestPID, true, nil
}

func scanListeners(table []byte, rows TCPRowLayout, want netip.Addr, wantPort uint16, bestRank, bestPID *int, found *bool) error {
	if len(table) == 0 {
		return nil
	}
	n, err := tableRowCount(table, rows.Size)
	if err != nil {
		return err
	}
	for i := uint64(0); i < n; i++ {
		off := 4 + int(i)*rows.Size
		row := table[off : off+rows.Size]
		if binary.LittleEndian.Uint32(row[rows.State:]) != TCPStateListen {
			continue
		}
		if binary.BigEndian.Uint16(row[rows.LocalPort:]) != wantPort {
			continue
		}
		local := rowAddr(row, rows.LocalAddr, rows.AddrLen)
		rank := listenerMatchRank(local, want)
		if rank == 0 {
			continue
		}
		rawPID := binary.LittleEndian.Uint32(row[rows.Owner:])
		pid := 0
		if uint64(rawPID) <= math.MaxInt {
			pid = int(rawPID)
		}
		if !*found || rank > *bestRank || (rank == *bestRank && *bestPID == 0 && pid > 0) {
			*found = true
			*bestRank = rank
			*bestPID = pid
		}
	}
	return nil
}

// TCPConnTableOwners returns the owning PID of each connected row in table
// whose local endpoint is self and remote endpoint is peer. Rows owned by PID
// 0 (system/TIME_WAIT) or not in HeldTCPState are skipped.
func TCPConnTableOwners(table []byte, rows TCPRowLayout, self, peer netip.AddrPort) ([]int, error) {
	n, err := tableRowCount(table, rows.Size)
	if err != nil {
		return nil, err
	}
	var owners []int
	for i := uint64(0); i < n; i++ {
		off := 4 + int(i)*rows.Size
		row := table[off : off+rows.Size]
		owner := binary.LittleEndian.Uint32(row[rows.Owner:])
		if !HeldTCPState[binary.LittleEndian.Uint32(row[rows.State:])] || owner == 0 {
			continue
		}
		la := rowAddr(row, rows.LocalAddr, rows.AddrLen)
		ra := rowAddr(row, rows.RemoteAddr, rows.AddrLen)
		local := netip.AddrPortFrom(la, binary.BigEndian.Uint16(row[rows.LocalPort:]))
		remote := netip.AddrPortFrom(ra, binary.BigEndian.Uint16(row[rows.RemotePort:]))
		if sameEndpoint(local, self) && sameEndpoint(remote, peer) {
			owners = append(owners, int(owner))
		}
	}
	return owners, nil
}

// TCPConnOwner returns the unique process owning the client end self -> peer
// across the AF_INET table v4 and AF_INET6 table v6.
func TCPConnOwner(v4, v6 []byte, self, peer netip.AddrPort) (int, error) {
	owners := map[int]bool{}
	for _, t := range []struct {
		table []byte
		rows  TCPRowLayout
	}{{v4, TCP4Rows}, {v6, TCP6Rows}} {
		pids, err := TCPConnTableOwners(t.table, t.rows, self, peer)
		if err != nil {
			return 0, err
		}
		for _, pid := range pids {
			owners[pid] = true
		}
	}
	pids := make([]int, 0, len(owners))
	for pid := range owners {
		pids = append(pids, pid)
	}
	switch len(pids) {
	case 0:
		return 0, fmt.Errorf("no process holds the socket %s -> %s", self, peer)
	case 1:
		return pids[0], nil
	}
	sort.Ints(pids)
	return 0, fmt.Errorf("the socket %s -> %s is held by processes %v", self, peer, pids)
}

func tableRowCount(table []byte, rowSize int) (uint64, error) {
	if len(table) < 4 {
		return 0, fmt.Errorf("the TCP table is %d bytes, too short for its row count", len(table))
	}
	n := uint64(binary.LittleEndian.Uint32(table))
	if n > uint64(len(table)-4)/uint64(rowSize) {
		return 0, fmt.Errorf("the TCP table says it has %d rows of %d bytes, but it has %d bytes after its count", n, rowSize, len(table)-4)
	}
	return n, nil
}

func rowAddr(row []byte, off, n int) netip.Addr {
	if n == 4 {
		return netip.AddrFrom4([4]byte(row[off : off+4]))
	}
	return netip.AddrFrom16([16]byte(row[off : off+16]))
}

func sameEndpoint(a, b netip.AddrPort) bool {
	return a.Port() == b.Port() && a.Addr().Unmap().WithZone("") == b.Addr().Unmap().WithZone("")
}

// listenerMatchRank returns how well a listening socket bound to local matches
// a connection destination want in the same address family (0 = no match,
// 1 = same-family wildcard, 2 = exact address match).
func listenerMatchRank(local, want netip.Addr) int {
	local = local.Unmap().WithZone("")
	want = want.Unmap().WithZone("")
	if !local.IsValid() || !want.IsValid() {
		return 0
	}
	if local.Is4() != want.Is4() {
		return 0
	}
	if local == want {
		return 2
	}
	if local.IsUnspecified() || want.IsUnspecified() {
		return 1
	}
	return 0
}
