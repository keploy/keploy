//go:build darwin

package routes

import (
	"bufio"
	"errors"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/procsock/spawnhold"
)

// The kernel names this process as the holder of the client end of its own
// connection, over IPv4 and over IPv6, and only of the client end: the
// server's accepted end, the same two endpoints the other way round, is not
// the socket asked for.
func TestTCPOwnerFindsTheClientEnd(t *testing.T) {
	for _, network := range []string{"tcp4", "tcp6"} {
		t.Run(network, func(t *testing.T) {
			host := "127.0.0.1"
			if network == "tcp6" {
				host = "[::1]"
			}
			ln, err := net.Listen(network, host+":0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ln.Close() }()
			c, err := net.Dial(network, ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			s, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			self := netip.MustParseAddrPort(c.LocalAddr().String())
			peer := netip.MustParseAddrPort(c.RemoteAddr().String())
			pid, err := tcpOwner(self, peer)
			if err != nil || pid != os.Getpid() {
				t.Fatalf("tcpOwner(%s -> %s) = %d, %v; want this process %d", self, peer, pid, err, os.Getpid())
			}
		})
	}
}

// A connection no process holds names no one.
func TestTCPOwnerNamesNoOneForAConnectionNobodyHolds(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	peer := netip.MustParseAddrPort(ln.Addr().String())
	self := netip.AddrPortFrom(peer.Addr(), peer.Port()+1)
	if pid, err := tcpOwner(self, peer); err == nil || !strings.Contains(err.Error(), "no process holds") {
		t.Fatalf("tcpOwner of a connection nobody holds = %d, %v; want no process", pid, err)
	}
}

// Only TCP sockets are read: a UDP socket this process binds to the same two
// endpoints as a child's TCP connection (UDP ports are their own namespace)
// does not make this process, the child's parent, its holder.
func TestTCPOwnerReadsOnlyTCPSockets(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	peer := netip.MustParseAddrPort(ln.Addr().String())

	// TCP and UDP ports are separate namespaces: the child's ephemeral TCP
	// port may already be bound in UDP by another process on the host. Retry
	// while keeping colliding TCP connections open so the kernel allocates a
	// distinct ephemeral port on each attempt, then close the discarded ones
	// before inspecting the socket tables.
	var (
		child     *exec.Cmd
		self      netip.AddrPort
		decoy     *net.UDPConn
		discarded []func()
	)
	stopDiscarded := func() {
		for _, fn := range discarded {
			fn()
		}
		discarded = nil
	}
	defer stopDiscarded()

	const maxAttempts = 16
	for attempt := 0; attempt < maxAttempts; attempt++ {
		c, local, stopChild := startHoldConnFrom(t, ln.Addr().String())
		s, err := ln.Accept()
		if err != nil {
			stopChild()
			t.Fatal(err)
		}
		cand := netip.MustParseAddrPort(local)
		u, err := net.DialUDP("udp4", net.UDPAddrFromAddrPort(cand), net.UDPAddrFromAddrPort(peer))
		if err != nil {
			if errors.Is(err, syscall.EADDRINUSE) && attempt+1 < maxAttempts {
				discarded = append(discarded, func() {
					_ = s.Close()
					stopChild()
				})
				continue
			}
			_ = s.Close()
			stopChild()
			t.Fatalf("binding the UDP decoy to %s -> %s: %v", cand, peer, err)
		}
		t.Cleanup(func() {
			_ = s.Close()
			stopChild()
		})
		child, self, decoy = c, cand, u
		break
	}
	stopDiscarded()
	defer func() { _ = decoy.Close() }()
	pid, err := tcpOwner(self, peer)
	if err != nil || pid != child.Process.Pid {
		t.Fatalf("tcpOwner(%s -> %s) = %d, %v; want the child %d", self, peer, pid, err, child.Process.Pid)
	}
}

// A listening socket on the asked local endpoint is not the connection asked
// for: the remote end must match too.
func TestTCPOwnerNeedsTheRemoteEndToMatch(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	self := netip.MustParseAddrPort(ln.Addr().String())
	peer := netip.AddrPortFrom(self.Addr(), 1)
	if pid, err := tcpOwner(self, peer); err == nil || !strings.Contains(err.Error(), "no process holds") {
		t.Fatalf("tcpOwner(%s -> %s), only a listener on %s = %d, %v; want no process", self, peer, self, pid, err)
	}
}

// A child that holds a copy of this process's client socket (as one being
// started holds it between its fork and its exec) does not hide the caller:
// the holder the other descends from, this process, is named.
func TestTCPOwnerNamesTheParentOfAChildHoldingACopy(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	c, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	s, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	f, err := c.(*net.TCPConn).File()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	child := exec.Command(os.Args[0], "-test.run=^$")
	child.Env = append(os.Environ(), envHoldUntilStdinCloses+"=1")
	child.ExtraFiles = []*os.File{f}
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil { // returns once the child has exec'd, holding the copy
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = syscall.Kill(-child.Process.Pid, syscall.SIGKILL)
		_ = child.Wait()
	})
	self := netip.MustParseAddrPort(c.LocalAddr().String())
	peer := netip.MustParseAddrPort(c.RemoteAddr().String())
	if pid, err := tcpOwner(self, peer); err != nil || pid != os.Getpid() {
		t.Fatalf("tcpOwner(%s -> %s), held by this process and its child %d = %d, %v; want this process %d", self, peer, child.Process.Pid, pid, err, os.Getpid())
	}
}

// startHoldConnFrom starts this test binary again as a child that dials addr
// and holds the connection; it returns the child, the connection's local
// address, and a stop function that kills the child and its process group.
func startHoldConnFrom(t *testing.T, addr string) (*exec.Cmd, string, func()) {
	t.Helper()
	c := exec.Command(os.Args[0], "-test.run=^$")
	c.Env = append(os.Environ(), envHoldConnTo+"="+addr)
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := c.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := c.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		_ = stdin.Close()
		t.Fatal(err)
	}
	stop := func() {
		_ = stdin.Close()
		_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
		_ = c.Wait()
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		stop()
		t.Fatalf("the holding child said nothing: %v", err)
	}
	return c, strings.TrimSpace(line), stop
}

// While a posix_spawn anywhere on the machine is held in the kernel, the
// holder of a connection is still found at once: reading the processes'
// descriptor tables waits for no other process. Listing them through the
// kern.proc sysctls waited for the held spawn, and the agent with it.
func TestTCPOwnerAnswersWhileASpawnIsHeld(t *testing.T) {
	spawnhold.Hold(t)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	c, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	s, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	self := netip.MustParseAddrPort(c.LocalAddr().String())
	peer := netip.MustParseAddrPort(c.RemoteAddr().String())
	type owner struct {
		pid int
		err error
	}
	done := make(chan owner, 1)
	go func() {
		pid, err := tcpOwner(self, peer)
		done <- owner{pid, err}
	}()
	select {
	case o := <-done:
		if o.err != nil || o.pid != os.Getpid() {
			t.Fatalf("tcpOwner(%s -> %s) = %d, %v; want this process %d", self, peer, o.pid, o.err, os.Getpid())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("tcpOwner waited for the held spawn")
	}
}
