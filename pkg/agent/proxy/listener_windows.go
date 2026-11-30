//go:build windows

package proxy

import (
	"errors"
	"math"
	"net"
	"net/netip"

	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/winproc"
	"golang.org/x/sys/windows"
)

// tcpListenerTableFirstSize starts large enough to hold hundreds of listening
// sockets in one GetExtendedTcpTable call without reallocating.
const tcpListenerTableFirstSize = 16 << 10

// callerOf is the process that made a redirected connection, by the number
// Windows names processes by: Windows has no PID namespaces, so the kernel's
// number (KernelPid) is that number. unnamed is true when the shim did not
// supply a sender PID (dest == nil or KernelPid == 0), so serveTreeListener
// emits the unnamed-caller warning and count rather than relaying silently.
func callerOf(dest *agent.NetworkAddress) (caller int, unnamed bool) {
	if dest == nil || dest.KernelPid == 0 {
		return 0, true
	}
	return int(dest.KernelPid), false
}

// listenerOwner returns the PID that owns a TCP socket listening at ip:port
// and whether anything listens there, read passively from Windows's IP Helper
// API (GetExtendedTcpTable with TCP_TABLE_OWNER_PID_LISTENER). A standard user
// reads every process's listening sockets without elevation, and no dial is
// made against the listener.
//
// Only the destination's own address family is queried (after unmapping any
// IPv4-mapped IPv6 address): on Windows a dual-stack [::] listener already
// appears as 0.0.0.0 in the AF_INET table, whereas an IPV6_V6ONLY [::]
// listener appears only in AF_INET6 and refuses IPv4 connections.
//
// Kernel-mode http.sys listeners (HttpListener, IIS) are owned by PID 4
// (System) and therefore do not descend from the app tree; they fail closed as
// outside listeners. On an unexpected API or parse error, listenerOwner fails
// closed on ownership (0) while keeping listening=true so live connections are
// never falsely refused.
func listenerOwner(ip net.IP, port uint32) (int, bool) {
	if port == 0 || port > math.MaxUint16 {
		return 0, false
	}
	want, ok := netip.AddrFromSlice(ip)
	if !ok {
		return 0, false
	}
	want = want.Unmap().WithZone("")

	var v4, v6 []byte
	var err error
	if want.Is4() {
		v4, err = winproc.TCPTable(windows.AF_INET, winproc.TCPTableOwnerPIDListener, tcpListenerTableFirstSize)
		if err != nil {
			return 0, true
		}
	} else {
		v6, err = winproc.TCPTable(windows.AF_INET6, winproc.TCPTableOwnerPIDListener, tcpListenerTableFirstSize)
		if err != nil {
			if errors.Is(err, windows.ERROR_NOT_SUPPORTED) {
				return 0, false
			}
			return 0, true
		}
	}

	pid, found, parseErr := winproc.TCPListenerOwner(v4, v6, ip, port)
	if parseErr != nil {
		return 0, true
	}
	return pid, found
}

func listening(ip net.IP, port uint32) bool {
	_, ok := listenerOwner(ip, port)
	return ok
}

// descends reports whether pid is ancestor or one of its descendants, using
// the shared Windows Toolhelp32 + creation-time lineage walk.
func descends(pid, ancestor int) bool {
	return winproc.Descends(pid, ancestor)
}
