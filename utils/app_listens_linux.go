package utils

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// tcpListen is /proc/net/tcp's state of a listening socket.
const tcpListen = "0A"

// linuxClockTick is the unit of /proc/<pid>/stat's CPU times (USER_HZ, 100 on
// every Linux architecture keploy runs on).
const linuxClockTick = 10 * time.Millisecond

// appTreeSnapshotOf inspects pid and its descendants in a single pass over
// /proc, returning each process's own CPU time (utime+stime) and every TCP
// listening socket across every distinct network namespace in the tree.
// If wantStart is non-zero and pid's current /proc/<pid>/stat starttime differs,
// pid has been recycled by another process and an empty (Supported: true)
// snapshot is returned.
func appTreeSnapshotOf(pid int, wantStart uint64) AppTreeState {
	state := AppTreeState{Supported: true}
	if pid <= 0 {
		return state
	}
	if wantStart != 0 {
		if curStart, _, ok := readProcStatCPU(pid); ok && curStart != wantStart {
			return state
		}
	}

	pids := []int{pid}
	if kids, _, err := findChildPIDs(pid); err == nil {
		pids = append(pids, kids...)
	}

	inodes := map[string]bool{}
	seenNetNS := map[string]bool{}
	type netNSRep struct {
		ns  string
		pid int
	}
	var netReps []netNSRep

	for _, p := range pids {
		if start, cpuTicks, ok := readProcStatCPU(p); ok {
			state.Alive = true
			state.Procs = append(state.Procs, AppProcSample{
				PID:       p,
				StartTime: start,
				CPU:       time.Duration(cpuTicks) * linuxClockTick,
			})
		}
		dir := filepath.Join("/proc", strconv.Itoa(p), "fd")
		fds, _ := os.ReadDir(dir) // a process gone or not ours: none
		hasSock := false
		for _, fd := range fds {
			link, _ := os.Readlink(filepath.Join(dir, fd.Name()))
			inode, ok := strings.CutPrefix(link, "socket:[")
			if !ok {
				continue
			}
			inodes[strings.TrimSuffix(inode, "]")] = true
			hasSock = true
		}
		if hasSock {
			ns, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(p), "ns", "net"))
			if err != nil {
				ns = "pid:" + strconv.Itoa(p)
			}
			if !seenNetNS[ns] {
				seenNetNS[ns] = true
				netReps = append(netReps, netNSRep{ns: ns, pid: p})
			}
		}
	}

	if len(inodes) == 0 {
		return state
	}

	seenEP := map[string]bool{}
	for _, rep := range netReps {
		for _, tbl := range []struct {
			name string
			v6   bool
		}{{"tcp", false}, {"tcp6", true}} {
			eps := listeningEndpointsIn(filepath.Join("/proc", strconv.Itoa(rep.pid), "net", tbl.name), inodes, tbl.v6, rep.ns)
			for _, ep := range eps {
				key := ep.NetNS + "|" + ep.Addr
				if seenEP[key] {
					continue
				}
				seenEP[key] = true
				state.Listens = append(state.Listens, ep)
				state.Ports = append(state.Ports, ep.Port)
			}
		}
	}

	slices.SortFunc(state.Listens, func(a, b AppListenEndpoint) int {
		if a.Port != b.Port {
			return a.Port - b.Port
		}
		if a.Addr != b.Addr {
			return strings.Compare(a.Addr, b.Addr)
		}
		return strings.Compare(a.NetNS, b.NetNS)
	})
	slices.Sort(state.Ports)
	state.Ports = slices.Compact(state.Ports)
	return state
}

// readProcStatCPU reads /proc/<pid>/stat and returns (starttime, utime+stime, ok).
func readProcStatCPU(pid int) (uint64, uint64, bool) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, 0, false
	}
	return parseProcStatCPU(data)
}

func parseProcStatCPU(data []byte) (uint64, uint64, bool) {
	closeIdx := bytes.LastIndexByte(data, ')')
	if closeIdx < 0 {
		return 0, 0, false
	}
	rest := strings.Fields(string(data[closeIdx+1:]))
	if len(rest) < 20 {
		return 0, 0, false
	}
	utime, err1 := strconv.ParseUint(rest[11], 10, 64)
	stime, err2 := strconv.ParseUint(rest[12], 10, 64)
	start, err3 := strconv.ParseUint(rest[19], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, false
	}
	return start, utime + stime, true
}

// listeningEndpointsIn reads the listening TCP sockets in the /proc/net/tcp-
// shaped file at path whose inode is in inodes.
func listeningEndpointsIn(path string, inodes map[string]bool, v6 bool, netNS string) []AppListenEndpoint {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	var eps []AppListenEndpoint
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		// sl local_address rem_address st tx:rx tr:when retrnsmt uid timeout inode
		fields := strings.Fields(sc.Text())
		if len(fields) < 10 || fields[3] != tcpListen || !inodes[fields[9]] {
			continue
		}
		colon := strings.LastIndexByte(fields[1], ':')
		if colon < 0 {
			continue
		}
		hexIP, hexPort := fields[1][:colon], fields[1][colon+1:]
		port, err := strconv.ParseUint(hexPort, 16, 16)
		if err != nil {
			continue
		}
		ipStr := parseProcHexIP(hexIP, v6)
		addr := strconv.FormatUint(port, 10)
		if ipStr != "" {
			addr = net.JoinHostPort(ipStr, strconv.FormatUint(port, 10))
		}
		eps = append(eps, AppListenEndpoint{
			Addr:  addr,
			Port:  int(port),
			NetNS: netNS,
		})
	}
	return eps
}

// parseProcHexIP decodes the hex local_address column from /proc/net/tcp (4
// little-endian bytes) or /proc/net/tcp6 (four little-endian 32-bit words).
func parseProcHexIP(hexIP string, v6 bool) string {
	raw, err := hex.DecodeString(hexIP)
	if err != nil {
		return ""
	}
	if !v6 {
		if len(raw) != 4 {
			return ""
		}
		return net.IPv4(raw[3], raw[2], raw[1], raw[0]).String()
	}
	if len(raw) != 16 {
		return ""
	}
	ip := make(net.IP, 16)
	for w := 0; w < 16; w += 4 {
		ip[w] = raw[w+3]
		ip[w+1] = raw[w+2]
		ip[w+2] = raw[w+1]
		ip[w+3] = raw[w]
	}
	return ip.String()
}
