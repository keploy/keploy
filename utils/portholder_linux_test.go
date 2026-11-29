//go:build linux

package utils

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"go.keploy.io/server/v3/internal/testnet"
)

func ownName(t *testing.T, pid int) string {
	t.Helper()
	comm, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("pid %d (%s)", pid, strings.TrimSpace(string(comm)))
}

// PortHolder names the process that holds a port, by the socket's inode in
// the kernel's TCP and UDP tables (IPv4 and IPv6), and no process for a port
// the tables list no socket at. Each socket of the test is at a port the
// tables list no other socket at, and that no other socket is given while
// the test reads them (testnet.UnlistedPort): a port a bind to port 0 gave
// it could be at a socket of another process in another table, which
// PortHolder would name too.
func TestPortHolderNamesTheProcessOnThePort(t *testing.T) {
	me := ownName(t, os.Getpid())
	at := func(host string) string {
		return net.JoinHostPort(host, strconv.Itoa(testnet.UnlistedPort(t)))
	}
	tcp4, err := net.Listen("tcp4", at("127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tcp4.Close() }()
	tcp6, err := net.Listen("tcp", at("")) // dual-stack: the tcp6 table
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tcp6.Close() }()
	udp4, err := net.ListenPacket("udp4", at("127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = udp4.Close() }()
	udp6, err := net.ListenPacket("udp", at("")) // dual-stack: the udp6 table
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = udp6.Close() }()
	for name, port := range map[string]int{
		"tcp": tcp4.Addr().(*net.TCPAddr).Port, "tcp6": tcp6.Addr().(*net.TCPAddr).Port,
		"udp": udp4.LocalAddr().(*net.UDPAddr).Port, "udp6": udp6.LocalAddr().(*net.UDPAddr).Port,
	} {
		if got := PortHolder(uint32(port)); got != me {
			t.Fatalf("a %s socket on port %d: holder %q, want %q", name, port, got, me)
		}
		if got := PortTaken(uint32(port)); got != fmt.Sprintf("port %d is taken by %s", port, me) {
			t.Fatalf("PortTaken(%d) = %q", port, got)
		}
	}
	// A port the tables list no socket at, and that no other socket is
	// given while the test reads them: one a listener of this test closed
	// could be given to another process's socket at once.
	port := testnet.UnlistedPort(t)
	if got := PortHolder(uint32(port)); got != "" {
		t.Fatalf("port %d, which the tables list no socket at: holder %q", port, got)
	}
}

// A socket that many processes hold (inherited): the first three by pid
// are named, then how many more. The socket is at a port no other socket is
// at or given (testnet.UnlistedPort), so no other process is named.
func TestPortHolderNamesThreeHoldersThenCounts(t *testing.T) {
	ln, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(testnet.UnlistedPort(t))))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	f, err := ln.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	pids := []int{os.Getpid()}
	for i := 0; i < 4; i++ {
		cmd := exec.Command("sleep", "60")
		cmd.ExtraFiles = []*os.File{f}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pid := cmd.Process.Pid
		t.Cleanup(func() { _ = syscall.Kill(-pid, syscall.SIGKILL); _ = cmd.Wait() })
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	var want []string
	for _, pid := range pids[:3] {
		want = append(want, ownName(t, pid))
	}
	want = append(want, "2 more")
	if got := PortHolder(uint32(ln.Addr().(*net.TCPAddr).Port)); got != strings.Join(want, ", ") {
		t.Fatalf("five holders: %q, want %q", got, strings.Join(want, ", "))
	}
}

// PortHolder must still name an open socket while other sockets in the same
// table open and close across multiple /proc/net seq_file pages. Reading
// /proc/net/udp across PAGE_SIZE refills shifts entries when earlier sockets
// close, which causes the table scan to skip live sockets.
func TestPortHolderFindsSocketUnderConcurrentSocketChurn(t *testing.T) {
	me := ownName(t, os.Getpid())

	// Hold enough baseline UDP and TCP sockets that /proc/net/{udp,tcp} span
	// multiple 4096-byte seq_file pages (each line is ~128 bytes, ~31 lines/page).
	for range 64 {
		c, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
	}

	at := func(host string) string {
		return net.JoinHostPort(host, strconv.Itoa(testnet.UnlistedPort(t)))
	}
	udp4, err := net.ListenPacket("udp4", at("127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = udp4.Close() }()
	udp6, err := net.ListenPacket("udp", at(""))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = udp6.Close() }()
	tcp4, err := net.Listen("tcp4", at("127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tcp4.Close() }()
	tcp6, err := net.Listen("tcp", at(""))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tcp6.Close() }()

	targets := map[string]int{
		"udp4": udp4.LocalAddr().(*net.UDPAddr).Port,
		"udp6": udp6.LocalAddr().(*net.UDPAddr).Port,
		"tcp4": tcp4.Addr().(*net.TCPAddr).Port,
		"tcp6": tcp6.Addr().(*net.TCPAddr).Port,
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				var batch [20]net.PacketConn
				for i := range batch {
					c, err := net.ListenPacket("udp4", "127.0.0.1:0")
					if err == nil {
						batch[i] = c
					}
				}
				for _, c := range batch {
					if c != nil {
						_ = c.Close()
					}
				}
			}
		}()
	}
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				var batch [16]net.Listener
				for i := range batch {
					ln, err := net.Listen("tcp4", "127.0.0.1:0")
					if err == nil {
						batch[i] = ln
					}
				}
				for _, ln := range batch {
					if ln != nil {
						_ = ln.Close()
					}
				}
			}
		}()
	}
	defer func() {
		stop.Store(true)
		wg.Wait()
	}()

	for i := range 30 {
		for name, port := range targets {
			if got := PortHolder(uint32(port)); got != me {
				t.Fatalf("iter %d: %s socket on port %d under churn: holder %q, want %q", i, name, port, got, me)
			}
		}
	}
}

func TestPortHolderInvalidPortsReturnEmpty(t *testing.T) {
	for _, port := range []uint32{0, 65536, 70000} {
		if got := PortHolder(port); got != "" {
			t.Fatalf("PortHolder(%d) = %q, want empty", port, got)
		}
	}
}

// A sock_diag dump that fails once started (here: a protocol inet_diag has no
// handler for, as a kernel without udp_diag or tcp_diag has none for UDP or
// TCP) ends with NLMSG_DONE carrying the dump's errno, not NLMSG_ERROR. It is
// an error, never an empty answer: an empty answer says no socket is on the
// port, where /proc/net would name one.
func TestSockDiagDumpThatFailsIsAnError(t *testing.T) {
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, netlinkSockDiag)
	if err != nil {
		t.Fatalf("no NETLINK_SOCK_DIAG socket, which PortHolder's other tests need too: %v", err)
	}
	defer func() { _ = syscall.Close(fd) }()
	// 253 is an IP protocol number kept for experiments (RFC 3692): no
	// kernel has an inet_diag handler for it.
	inodes, transportErr, err := sockDiagInodesOnPort(fd, 1, syscall.AF_INET, 253, udpDiagStates, 1, make([]byte, 64*1024))
	if !errors.Is(err, syscall.ENOENT) || transportErr || inodes != nil {
		t.Fatalf("a dump of a protocol with no handler: inodes %v, transportErr %v, err %v; want ENOENT, the socket reusable", inodes, transportErr, err)
	}
}

// A table whose sock_diag dump fails (its protocol has no handler, as UDP's
// has none on a kernel without udp_diag) is read from /proc/net instead: the
// UDP sockets on the port are still named, alongside the TCP ones sock_diag
// found.
func TestPortHolderReadsProcNetForATableSockDiagCannotDump(t *testing.T) {
	saved := inetSocketTables
	inetSocketTables = slices.Clone(saved)
	t.Cleanup(func() { inetSocketTables = saved })
	for i := range inetSocketTables {
		if inetSocketTables[i].proto == syscall.IPPROTO_UDP {
			inetSocketTables[i].proto = 253 // no inet_diag handler
		}
	}
	me := ownName(t, os.Getpid())
	at := func(host string) string {
		return net.JoinHostPort(host, strconv.Itoa(testnet.UnlistedPort(t)))
	}
	udp4, err := net.ListenPacket("udp4", at("127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = udp4.Close() }()
	udp6, err := net.ListenPacket("udp", at(""))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = udp6.Close() }()
	tcp4, err := net.Listen("tcp4", at("127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tcp4.Close() }()
	for name, port := range map[string]int{
		"udp": udp4.LocalAddr().(*net.UDPAddr).Port, "udp6": udp6.LocalAddr().(*net.UDPAddr).Port,
		"tcp": tcp4.Addr().(*net.TCPAddr).Port,
	} {
		if got := PortHolder(uint32(port)); got != me {
			t.Fatalf("a %s socket on port %d, its table's sock_diag dump failing: holder %q, want %q", name, port, got, me)
		}
	}
	// When no holder is found after a table fell back to /proc/net, PortTaken
	// says so instead of blaming another network namespace alone.
	freePort := testnet.UnlistedPort(t)
	if got, want := PortTaken(uint32(freePort)), fmt.Sprintf("port %d is taken (%s)", freePort, fallbackUnnamedHolder); got != want {
		t.Fatalf("PortTaken(%d) after /proc/net fallback = %q, want %q", freePort, got, want)
	}
}

// When opening the NETLINK_SOCK_DIAG socket itself fails (fd < 0, e.g. in a
// restricted sandbox), PortHolder falls back to /proc/net for every table and
// PortTaken reports the /proc/net fallback reason when no holder is named.
func TestPortHolderReadsProcNetWhenSockDiagSocketCannotOpen(t *testing.T) {
	saved := openSockDiag
	openSockDiag = func() (int, error) { return -1, syscall.EPERM }
	t.Cleanup(func() { openSockDiag = saved })

	me := ownName(t, os.Getpid())
	at := func(host string) string {
		return net.JoinHostPort(host, strconv.Itoa(testnet.UnlistedPort(t)))
	}
	udp4, err := net.ListenPacket("udp4", at("127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = udp4.Close() }()
	tcp4, err := net.Listen("tcp4", at("127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tcp4.Close() }()

	for name, port := range map[string]int{
		"udp": udp4.LocalAddr().(*net.UDPAddr).Port,
		"tcp": tcp4.Addr().(*net.TCPAddr).Port,
	} {
		if got := PortHolder(uint32(port)); got != me {
			t.Fatalf("a %s socket on port %d with sock_diag socket EPERM: holder %q, want %q", name, port, got, me)
		}
	}
	freePort := testnet.UnlistedPort(t)
	if got, want := PortTaken(uint32(freePort)), fmt.Sprintf("port %d is taken (%s)", freePort, fallbackUnnamedHolder); got != want {
		t.Fatalf("PortTaken(%d) with sock_diag EPERM = %q, want %q", freePort, got, want)
	}
}
