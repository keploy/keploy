//go:build linux

package portholder

import (
	"bufio"
	"encoding/hex"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func heldOS(proto Proto, port uint16, opts Options) (bool, error) {
	excludeInodes := ownSocketInodes(opts)
	var paths []string
	var requireState string
	switch proto {
	case ProtoTCP:
		paths = []string{"/proc/net/tcp", "/proc/net/tcp6"}
		requireState = "0A" // TCP_LISTEN
	case ProtoUDP:
		paths = []string{"/proc/net/udp", "/proc/net/udp6"}
	default:
		return false, fmt.Errorf("portholder: unknown proto %d", proto)
	}

	var firstErr error
	var readAny bool
	for _, p := range paths {
		matched, err := scanProcNet(p, port, requireState, excludeInodes, opts)
		if err != nil {
			if os.IsNotExist(err) {
				// IPv6 disabled kernels may not expose /proc/net/{tcp6,udp6}.
				continue
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		readAny = true
		if matched {
			return true, nil
		}
	}
	if !readAny && firstErr != nil {
		return false, firstErr
	}
	return false, nil
}

func ownSocketInodes(opts Options) map[uint64]struct{} {
	if !opts.ExcludeOwnPID && len(opts.ExcludeFDs) == 0 {
		return nil
	}
	out := make(map[uint64]struct{})
	if opts.ExcludeOwnPID {
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			return out
		}
		for _, e := range entries {
			if inode, ok := readSocketFDInode(filepath.Join("/proc/self/fd", e.Name())); ok {
				out[inode] = struct{}{}
			}
		}
		return out
	}
	for _, fd := range opts.ExcludeFDs {
		if inode, ok := readSocketFDInode(fmt.Sprintf("/proc/self/fd/%d", fd)); ok {
			out[inode] = struct{}{}
		}
	}
	return out
}

func readSocketFDInode(linkPath string) (uint64, bool) {
	target, err := os.Readlink(linkPath)
	if err != nil {
		return 0, false
	}
	if !strings.HasPrefix(target, "socket:[") || !strings.HasSuffix(target, "]") {
		return 0, false
	}
	n, err := strconv.ParseUint(target[len("socket:["):len(target)-1], 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

func scanProcNet(path string, targetPort uint16, requireState string, excludeInodes map[uint64]struct{}, opts Options) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()

	isV6 := strings.HasSuffix(path, "6")
	sc := bufio.NewScanner(f)
	// Skip header line.
	if !sc.Scan() {
		return false, sc.Err()
	}
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		// Format: sl local_address rem_address st tx_queue:rx_queue tr:tm->when retrnsmt uid timeout inode ...
		if len(fields) < 10 {
			continue
		}
		if requireState != "" && !strings.EqualFold(fields[3], requireState) {
			continue
		}
		addrHex, portHex, ok := strings.Cut(fields[1], ":")
		if !ok {
			continue
		}
		p, err := strconv.ParseUint(portHex, 16, 16)
		if err != nil || uint16(p) != targetPort {
			continue
		}
		if len(excludeInodes) > 0 {
			if inode, err := strconv.ParseUint(fields[9], 10, 64); err == nil {
				if _, skip := excludeInodes[inode]; skip {
					continue
				}
			}
		}
		addr, ok := parseProcNetAddr(addrHex, isV6)
		if !ok {
			continue
		}
		if addrMatches(addr, opts) {
			return true, nil
		}
	}
	return false, sc.Err()
}

func parseProcNetAddr(h string, isV6 bool) (netip.Addr, bool) {
	raw, err := hex.DecodeString(h)
	if err != nil {
		return netip.Addr{}, false
	}
	if !isV6 {
		if len(raw) != 4 {
			return netip.Addr{}, false
		}
		// /proc/net/{tcp,udp} prints the IPv4 u32 in host byte order (little-endian on x86/arm64).
		return netip.AddrFrom4([4]byte{raw[3], raw[2], raw[1], raw[0]}), true
	}
	if len(raw) != 16 {
		return netip.Addr{}, false
	}
	// /proc/net/{tcp6,udp6} prints four 32-bit words in host byte order.
	var b [16]byte
	for w := 0; w < 4; w++ {
		off := w * 4
		b[off+0] = raw[off+3]
		b[off+1] = raw[off+2]
		b[off+2] = raw[off+1]
		b[off+3] = raw[off+0]
	}
	return netip.AddrFrom16(b), true
}
