//go:build linux

package utils

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// unnamedHolder is why PortTaken names no holder (PortHolder ""): the
// socket's process is in another namespace, or its /proc cannot be read.
const unnamedHolder = "by a process keploy cannot name: another network namespace's, or one it may not read"

// fallbackUnnamedHolder is why PortTaken names no holder when at least one
// socket table had to fall back from NETLINK_SOCK_DIAG to /proc/net.
const fallbackUnnamedHolder = "by a process keploy cannot name: sock_diag was unavailable and the /proc/net fallback found none (or it is in another namespace / unreadable /proc)"

// openSockDiag opens a NETLINK_SOCK_DIAG socket. Replaced in tests to cover
// the fd < 0 fallback path.
var openSockDiag = func() (int, error) {
	return syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, netlinkSockDiag)
}

const (
	netlinkSockDiag     = 4
	sockDiagByFamily    = 20
	inetDiagReqBytecode = 1
	inetDiagBCSGe       = 2
	inetDiagBCSLe       = 3
	inetDiagReqV2Len    = 56
	inetDiagMsgMinLen   = 72

	// Linux TCP socket states (include/net/tcp_states.h) that /proc/net/tcp
	// and tcp6 list: established/connecting/closing/listening (1..6, 8..12).
	// Explicitly excludes TCP_CLOSE (7) and TCP_BOUND_INACTIVE (13), which
	// hold sockets that only called bind(2) without listen(2) or connect(2).
	tcpDiagStates = (1 << 1) | (1 << 2) | (1 << 3) | (1 << 4) | (1 << 5) | (1 << 6) |
		(1 << 8) | (1 << 9) | (1 << 10) | (1 << 11) | (1 << 12)
	// Bound UDP sockets are in TCP_CLOSE (7); connected UDP sockets are in
	// TCP_ESTABLISHED (1).
	udpDiagStates = (1 << 1) | (1 << 7)
)

type socketTable struct {
	family uint8
	proto  uint8
	states uint32
	proc   string
}

var inetSocketTables = []socketTable{
	{family: syscall.AF_INET, proto: syscall.IPPROTO_TCP, states: tcpDiagStates, proc: "/proc/net/tcp"},
	{family: syscall.AF_INET6, proto: syscall.IPPROTO_TCP, states: tcpDiagStates, proc: "/proc/net/tcp6"},
	{family: syscall.AF_INET, proto: syscall.IPPROTO_UDP, states: udpDiagStates, proc: "/proc/net/udp"},
	{family: syscall.AF_INET6, proto: syscall.IPPROTO_UDP, states: udpDiagStates, proc: "/proc/net/udp6"},
}

// PortHolder names the processes of this network namespace that hold a TCP or
// UDP socket bound to port, as "pid 4242 (keploy)" (at most three, then how
// many more), or "" when it can name none: the socket's process is in another
// pid namespace, or /proc cannot be read.
func PortHolder(port uint32) string {
	holder, _ := portHolderReason(port)
	return holder
}

func portHolderReason(port uint32) (holder, why string) {
	if port == 0 || port > 0xffff {
		return "", unnamedHolder
	}
	inodes, usedFallback := socketInodes(uint16(port))
	reason := unnamedHolder
	if usedFallback {
		reason = fallbackUnnamedHolder
	}
	if len(inodes) == 0 {
		return "", reason
	}
	pids := pidsHoldingInodes(inodes)
	if len(pids) == 0 {
		return "", reason
	}
	var named []string
	for i, pid := range pids {
		if i == 3 {
			named = append(named, fmt.Sprintf("%d more", len(pids)-3))
			break
		}
		comm, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
		named = append(named, fmt.Sprintf("pid %d (%s)", pid, strings.TrimSpace(string(comm))))
	}
	return strings.Join(named, ", "), ""
}

// socketInodes returns the "socket:[<inode>]" targets for all TCP and UDP
// sockets (IPv4 and IPv6) in this network namespace bound to port, plus
// whether any table had to fall back to /proc/net because sock_diag was
// unavailable.
//
// It queries the kernel over NETLINK_SOCK_DIAG with an in-kernel source-port
// bytecode filter instead of reading /proc/net/{tcp,tcp6,udp,udp6}: the
// /proc/net seq_file tables paginate by ordinal index across 4 KiB refills, so
// concurrent socket closes in earlier hash buckets shift entries and skip live
// sockets. When sock_diag is unavailable (for example in a restricted sandbox
// or without tcp_diag/udp_diag), it falls back to /proc/net for that table.
func socketInodes(port uint16) (inodes map[string]bool, usedFallback bool) {
	inodes = map[string]bool{}
	fd, err := openSockDiag()
	if err != nil {
		fd = -1
		usedFallback = true
	} else {
		defer func() {
			if fd >= 0 {
				_ = syscall.Close(fd)
			}
		}()
	}

	var rbuf []byte
	if fd >= 0 {
		rbuf = make([]byte, 64*1024)
	}

	for i, tbl := range inetSocketTables {
		if fd >= 0 {
			diagInos, transportErr, err := sockDiagInodesOnPort(fd, uint32(i+1), tbl.family, tbl.proto, tbl.states, port, rbuf)
			if err == nil {
				for ino := range diagInos {
					inodes["socket:["+strconv.FormatUint(uint64(ino), 10)+"]"] = true
				}
				continue
			}
			if transportErr {
				_ = syscall.Close(fd)
				fd = -1
			}
		}
		usedFallback = true
		for ino := range socketInodesOnPort(tbl.proc, uint32(port)) {
			inodes["socket:["+ino+"]"] = true
		}
	}
	return inodes, usedFallback
}

// sockDiagInodesOnPort queries NETLINK_SOCK_DIAG (SOCK_DIAG_BY_FAMILY) for
// sockets matching (family, proto) whose local port equals port. Because the
// INET_DIAG_REQ_BYTECODE filter (S_GE && S_LE) rejects non-matching sockets in
// the kernel, matching entries for a single port fit in a single dump pass.
// transportErr is true when the netlink socket may have unread state and must
// not be reused.
func sockDiagInodesOnPort(fd int, seq uint32, family, proto uint8, states uint32, port uint16, rbuf []byte) (inodes map[uint32]bool, transportErr bool, err error) {
	// nlmsghdr (16) + inet_diag_req_v2 (56) + nlattr (4) + bytecode (16) = 92 bytes.
	const totalLen = syscall.NLMSG_HDRLEN + inetDiagReqV2Len + 4 + 16
	var req [totalLen]byte

	binary.NativeEndian.PutUint32(req[0:4], totalLen)
	binary.NativeEndian.PutUint16(req[4:6], sockDiagByFamily)
	binary.NativeEndian.PutUint16(req[6:8], syscall.NLM_F_REQUEST|syscall.NLM_F_DUMP)
	binary.NativeEndian.PutUint32(req[8:12], seq)

	// struct inet_diag_req_v2
	hdr := req[16 : 16+inetDiagReqV2Len]
	hdr[0] = family
	hdr[1] = proto
	binary.NativeEndian.PutUint32(hdr[4:8], states)       // idiag_states
	binary.NativeEndian.PutUint32(hdr[48:52], ^uint32(0)) // id.idiag_cookie[0] = INET_DIAG_NOCOOKIE
	binary.NativeEndian.PutUint32(hdr[52:56], ^uint32(0)) // id.idiag_cookie[1] = INET_DIAG_NOCOOKIE

	// nlattr INET_DIAG_REQ_BYTECODE wrapping two 8-byte ops: sport >= port && sport <= port.
	nla := req[72:]
	binary.NativeEndian.PutUint16(nla[0:2], 4+16)
	binary.NativeEndian.PutUint16(nla[2:4], inetDiagReqBytecode)

	bc := nla[4:]
	// op 0 (remaining 16): S_GE(port), yes=+8, no=+20 (past end -> reject)
	bc[0] = inetDiagBCSGe
	bc[1] = 8
	binary.NativeEndian.PutUint16(bc[2:4], 20)
	binary.NativeEndian.PutUint16(bc[6:8], port)
	// op 1 (remaining 8): S_LE(port), yes=+8 (exact end -> accept), no=+12 (past end -> reject)
	bc[8] = inetDiagBCSLe
	bc[9] = 8
	binary.NativeEndian.PutUint16(bc[10:12], 12)
	binary.NativeEndian.PutUint16(bc[14:16], port)

	sa := &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}
	for {
		err = syscall.Sendto(fd, req[:], 0, sa)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		return nil, true, err
	}

	out := map[uint32]bool{}
	for {
		var n int
		for {
			n, _, err = syscall.Recvfrom(fd, rbuf, 0)
			if !errors.Is(err, syscall.EINTR) {
				break
			}
		}
		if err != nil {
			return nil, true, err
		}
		msgs, err := syscall.ParseNetlinkMessage(rbuf[:n])
		if err != nil {
			return nil, true, err
		}
		for _, m := range msgs {
			if m.Header.Seq != seq {
				continue
			}
			switch m.Header.Type {
			case syscall.NLMSG_NOOP:
				continue
			case syscall.NLMSG_DONE:
				// A dump that fails once started ends with NLMSG_DONE carrying
				// the dump's negative errno, not NLMSG_ERROR: inet_diag looks up
				// its protocol handler in the dump itself, so a kernel without
				// tcp_diag or udp_diag (not built, or a module it cannot load)
				// answers -ENOENT here. Taking that DONE as an empty answer would
				// say no socket is on the port instead of reading /proc/net.
				if len(m.Data) >= 4 {
					if errno := int32(binary.NativeEndian.Uint32(m.Data[0:4])); errno < 0 {
						return nil, false, syscall.Errno(-errno)
					}
				}
				return out, false, nil
			case syscall.NLMSG_ERROR:
				if len(m.Data) < 4 {
					return nil, true, syscall.EINVAL
				}
				errno := int32(binary.NativeEndian.Uint32(m.Data[0:4]))
				if errno == 0 {
					return out, false, nil
				}
				return nil, false, syscall.Errno(-errno)
			case sockDiagByFamily:
				if len(m.Data) < inetDiagMsgMinLen {
					continue
				}
				sport := binary.BigEndian.Uint16(m.Data[4:6])
				inode := binary.NativeEndian.Uint32(m.Data[68:72])
				if sport == port && inode != 0 {
					out[inode] = true
				}
			}
		}
	}
}

// pidsHoldingInodes scans /proc/<pid>/fd for processes holding any descriptor
// whose symlink target is in inodes and returns the sorted unique PIDs.
func pidsHoldingInodes(inodes map[string]bool) []int {
	procDir, err := os.Open("/proc")
	if err != nil {
		return nil
	}
	names, _ := procDir.Readdirnames(-1)
	_ = procDir.Close()

	var pids []int
	for _, name := range names {
		pid, err := strconv.Atoi(name)
		if err != nil || pid <= 0 {
			continue
		}
		fdDirPath := "/proc/" + name + "/fd"
		fdDir, err := os.Open(fdDirPath)
		if err != nil {
			continue
		}
		fdNames, _ := fdDir.Readdirnames(-1)
		_ = fdDir.Close()
		for _, fdName := range fdNames {
			if target, err := os.Readlink(fdDirPath + "/" + fdName); err == nil && inodes[target] {
				pids = append(pids, pid)
				break
			}
		}
	}
	slices.Sort(pids)
	return slices.Compact(pids)
}

// socketInodesOnPort reads a /proc/net table (tcp, tcp6, udp, udp6) and
// returns the inodes of its sockets whose local port is port. A table that
// cannot be read has none.
func socketInodesOnPort(table string, port uint32) map[string]bool {
	data, _ := os.ReadFile(table)
	out := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n")[1:] {
		// sl local_address rem_address st tx:rx tr:tm retrnsmt uid timeout inode:
		// local_address is the kernel's HEXIP:HEXPORT.
		f := strings.Fields(line)
		if len(f) < 10 {
			continue
		}
		local := f[1]
		if p, _ := strconv.ParseUint(local[strings.LastIndexByte(local, ':')+1:], 16, 32); uint32(p) == port && f[9] != "0" {
			out[f[9]] = true
		}
	}
	return out
}
