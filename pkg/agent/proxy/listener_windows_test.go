//go:build windows

package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sys/windows"
)

const (
	envWinListenerHelper     = "KEPLOY_TEST_WIN_LISTENER_HELPER"
	envWinListenerSpawnChild = "KEPLOY_TEST_WIN_LISTENER_SPAWN_CHILD"
)

// TestWindowsListenerHelperProcess is not a standalone test; it is re-executed
// by this file's tests as a child/grandchild process that listens on TCP
// 127.0.0.1:0, serves "pong" for "ping", prints its PID and port, and waits
// until stdin closes.
func TestWindowsListenerHelperProcess(t *testing.T) {
	if os.Getenv(envWinListenerHelper) != "1" {
		t.Skip("helper process for Windows listener tests")
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen failed: %v\n", err)
		os.Exit(2)
	}
	defer func() { _ = ln.Close() }()
	port := ln.Addr().(*net.TCPAddr).Port

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				buf := make([]byte, 4)
				if _, err := io.ReadFull(conn, buf); err == nil && string(buf) == "ping" {
					_, _ = conn.Write([]byte("pong"))
				}
			}(c)
		}
	}()

	var grandCmd *exec.Cmd
	var grandIn io.WriteCloser
	if os.Getenv(envWinListenerSpawnChild) == "1" {
		grandCmd = exec.Command(os.Args[0], "-test.run=^TestWindowsListenerHelperProcess$")
		grandCmd.Env = append(os.Environ(), envWinListenerHelper+"=1", envWinListenerSpawnChild+"=0")
		var err error
		grandIn, err = grandCmd.StdinPipe()
		if err != nil {
			fmt.Fprintf(os.Stderr, "grandchild stdin: %v\n", err)
			os.Exit(3)
		}
		grandOut, err := grandCmd.StdoutPipe()
		if err != nil {
			fmt.Fprintf(os.Stderr, "grandchild stdout: %v\n", err)
			os.Exit(4)
		}
		if err := grandCmd.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "start grandchild: %v\n", err)
			os.Exit(5)
		}
		sc := bufio.NewScanner(grandOut)
		if !sc.Scan() {
			_ = grandCmd.Process.Kill()
			_ = grandCmd.Wait()
			os.Exit(6)
		}
		fmt.Printf("SELF %d %d\n", os.Getpid(), port)
		fmt.Printf("CHILD %s\n", sc.Text())
	} else {
		fmt.Printf("SELF %d %d\n", os.Getpid(), port)
	}

	_, _ = io.Copy(io.Discard, os.Stdin)
	if grandIn != nil {
		_ = grandIn.Close()
	}
	if grandCmd != nil {
		_ = grandCmd.Process.Kill()
		_ = grandCmd.Wait()
	}
	os.Exit(0)
}

type winHelperProc struct {
	cmd            *exec.Cmd
	stdin          io.WriteCloser
	pid            int
	port           uint32
	grandchildPID  int
	grandchildPort uint32
}

func startWinListenerHelper(t *testing.T, spawnGrandchild bool) *winHelperProc {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestWindowsListenerHelperProcess$")
	spawnVal := "0"
	if spawnGrandchild {
		spawnVal = "1"
	}
	cmd.Env = append(os.Environ(), envWinListenerHelper+"=1", envWinListenerSpawnChild+"="+spawnVal)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper child: %v", err)
	}
	h := &winHelperProc{cmd: cmd, stdin: stdin}
	t.Cleanup(func() {
		_ = stdin.Close()
		if h.grandchildPID > 0 {
			if p, err := os.FindProcess(h.grandchildPID); err == nil {
				_ = p.Kill()
			}
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	parseLine := func(line string) (int, uint32) {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			t.Fatalf("unexpected helper output %q", line)
		}
		pid, err := strconv.Atoi(fields[len(fields)-2])
		if err != nil {
			t.Fatalf("parse pid from %q: %v", line, err)
		}
		port, err := strconv.ParseUint(fields[len(fields)-1], 10, 32)
		if err != nil {
			t.Fatalf("parse port from %q: %v", line, err)
		}
		return pid, uint32(port)
	}

	sc := bufio.NewScanner(stdout)
	if !sc.Scan() {
		t.Fatalf("helper exited before printing SELF line: %v", sc.Err())
	}
	h.pid, h.port = parseLine(sc.Text())
	if spawnGrandchild {
		if !sc.Scan() {
			t.Fatalf("helper exited before printing CHILD line: %v", sc.Err())
		}
		h.grandchildPID, h.grandchildPort = parseLine(sc.Text())
	}
	return h
}

func TestWindowsListenerOwnerFindsThisProcessPassively(t *testing.T) {
	cases := []struct {
		network string
		bind    string
		dest    string
		noMatch string
	}{
		{"tcp4", "127.0.0.1:0", "127.0.0.1", "::1"},
		{"tcp4", "0.0.0.0:0", "127.0.0.1", "::1"},
		{"tcp4", "127.0.0.1:0", "::ffff:127.0.0.1", "::1"},
		{"tcp6", "[::1]:0", "::1", "127.0.0.1"},
		{"tcp", "[::]:0", "::1", ""},
		{"tcp", "[::]:0", "127.0.0.1", ""},
	}
	for _, tc := range cases {
		t.Run(tc.network+" "+tc.bind+"->"+tc.dest, func(t *testing.T) {
			ln, err := net.Listen(tc.network, tc.bind)
			if err != nil {
				if strings.HasPrefix(tc.network, "tcp6") || strings.Contains(tc.bind, "::") {
					t.Skipf("IPv6 listener unavailable (%s %s): %v", tc.network, tc.bind, err)
				}
				t.Fatal(err)
			}
			port := uint32(ln.Addr().(*net.TCPAddr).Port)
			closed := false
			t.Cleanup(func() {
				if !closed {
					_ = ln.Close()
				}
			})

			ip := net.ParseIP(tc.dest)
			pid, ok := listenerOwner(ip, port)
			if !ok || pid != os.Getpid() {
				t.Fatalf("listenerOwner(%s, %d) = (%d, %v), want (%d, true)", tc.dest, port, pid, ok, os.Getpid())
			}
			if !listening(ip, port) {
				t.Fatalf("listening(%s, %d) = false, want true", tc.dest, port)
			}
			if tc.noMatch != "" {
				if otherPID, otherOK := listenerOwner(net.ParseIP(tc.noMatch), port); otherOK || otherPID != 0 {
					t.Fatalf("listenerOwner(%s, %d) = (%d, %v), want (0, false) across family", tc.noMatch, port, otherPID, otherOK)
				}
			}

			// Verify passive lookup never dialed the listener.
			_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(150 * time.Millisecond))
			if conn, err := ln.Accept(); err == nil {
				_ = conn.Close()
				t.Fatal("listenerOwner dialed the listener instead of reading it passively")
			}

			_ = ln.Close()
			closed = true
			if pid, ok := listenerOwner(ip, port); ok || pid != 0 {
				t.Fatalf("after Close, listenerOwner(%s, %d) = (%d, %v), want (0, false)", tc.dest, port, pid, ok)
			}
		})
	}
}

// An IPV6_V6ONLY [::] listener accepts IPv6 connections and refuses IPv4.
// listenerOwner must report this process for ::1 and (0, false) for 127.0.0.1.
func TestWindowsListenerOwnerRespectsIPv6Only(t *testing.T) {
	lc := net.ListenConfig{
		Control: func(_, _ string, c syscall.RawConn) error {
			var sockErr error
			if err := c.Control(func(fd uintptr) {
				sockErr = windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_IPV6, windows.IPV6_V6ONLY, 1)
			}); err != nil {
				return err
			}
			return sockErr
		},
	}
	ln, err := lc.Listen(context.Background(), "tcp6", "[::]:0")
	if err != nil {
		t.Skipf("IPV6_V6ONLY listener unavailable: %v", err)
	}
	defer func() { _ = ln.Close() }()
	port := uint32(ln.Addr().(*net.TCPAddr).Port)

	if pid, ok := listenerOwner(net.ParseIP("::1"), port); !ok || pid != os.Getpid() {
		t.Fatalf("listenerOwner(::1, %d) on IPV6_V6ONLY socket = (%d, %v), want (%d, true)", port, pid, ok, os.Getpid())
	}
	if pid, ok := listenerOwner(net.ParseIP("127.0.0.1"), port); ok || pid != 0 {
		t.Fatalf("listenerOwner(127.0.0.1, %d) on IPV6_V6ONLY socket = (%d, %v), want (0, false)", port, pid, ok)
	}
	if listening(net.ParseIP("127.0.0.1"), port) {
		t.Fatalf("listening(127.0.0.1, %d) on IPV6_V6ONLY socket = true, want false", port)
	}
}

func TestWindowsDescendsChildGrandchildAndProgramOf(t *testing.T) {
	h := startWinListenerHelper(t, true)
	self := os.Getpid()

	if pid, ok := listenerOwner(net.ParseIP("127.0.0.1"), h.port); !ok || pid != h.pid {
		t.Fatalf("child listenerOwner(:%d) = (%d, %v), want (%d, true)", h.port, pid, ok, h.pid)
	}
	if pid, ok := listenerOwner(net.ParseIP("127.0.0.1"), h.grandchildPort); !ok || pid != h.grandchildPID {
		t.Fatalf("grandchild listenerOwner(:%d) = (%d, %v), want (%d, true)", h.grandchildPort, pid, ok, h.grandchildPID)
	}

	if !descends(self, self) {
		t.Fatal("process must descend from itself")
	}
	if !descends(h.pid, self) {
		t.Fatalf("descends(child %d, self %d) = false, want true", h.pid, self)
	}
	if !descends(h.grandchildPID, self) {
		t.Fatalf("descends(grandchild %d, self %d) = false, want true", h.grandchildPID, self)
	}
	if !descends(h.grandchildPID, h.pid) {
		t.Fatalf("descends(grandchild %d, child %d) = false, want true", h.grandchildPID, h.pid)
	}
	if descends(self, h.pid) || descends(h.pid, h.grandchildPID) {
		t.Fatal("descends must not match in reverse direction")
	}
	if descends(self, 0) || descends(0, self) || descends(0, 0) || descends(-1, self) {
		t.Fatal("descends must reject non-positive PIDs")
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	wantBase := strings.ToLower(filepath.Base(exe))
	if got := ProgramOf(self); strings.ToLower(filepath.Base(got)) != wantBase {
		t.Fatalf("ProgramOf(self) = %q, want basename %q", got, wantBase)
	}
	if got := ProgramOf(h.pid); strings.ToLower(filepath.Base(got)) != wantBase {
		t.Fatalf("ProgramOf(child) = %q, want basename %q", got, wantBase)
	}
	if ProgramOf(0) != "" || ProgramOf(-1) != "" {
		t.Fatal("ProgramOf must return empty for non-positive PIDs")
	}

	// Caller lookup returns KernelPid with unnamed=false when known, and
	// unnamed=true when the sender PID is missing (nil or 0).
	if caller, unnamed := callerOf(&agent.NetworkAddress{KernelPid: uint32(self)}); caller != self || unnamed {
		t.Fatalf("callerOf = (%d, %v), want (%d, false)", caller, unnamed, self)
	}
	if caller, unnamed := callerOf(&agent.NetworkAddress{}); caller != 0 || !unnamed {
		t.Fatalf("callerOf(KernelPid=0) = (%d, %v), want (0, true)", caller, unnamed)
	}
	if caller, unnamed := callerOf(nil); caller != 0 || !unnamed {
		t.Fatalf("callerOf(nil) = (%d, %v), want (0, true)", caller, unnamed)
	}

	// Shut down helper and confirm exited PIDs no longer descend or resolve.
	_ = h.stdin.Close()
	_ = h.cmd.Wait()
	if descends(h.pid, self) {
		t.Fatalf("exited child %d still descends from %d", h.pid, self)
	}
	if got := ProgramOf(h.pid); got != "" {
		t.Fatalf("ProgramOf(exited child) = %q, want empty", got)
	}
}

func TestWindowsServeTreeListenerRoutesChildAppToLiveHandler(t *testing.T) {
	h := startWinListenerHelper(t, false)
	self := os.Getpid()
	addr := fmt.Sprintf("127.0.0.1:%d", h.port)

	for _, proven := range []bool{false, true} {
		t.Run("proven="+strconv.FormatBool(proven), func(t *testing.T) {
			recorded.forget()
			t.Cleanup(recorded.forget)
			if proven {
				t.Setenv("KEPLOY_PROVEN", "1")
			} else {
				t.Setenv("KEPLOY_PROVEN", "")
			}
			var liveCalls atomic.Int64
			p := &Proxy{
				logger:   zap.NewNop(),
				mockMode: true,
				appPID:   uint32(self),
			}
			p.SetLiveHandler(func(_ context.Context, conn net.Conn, upstream string, _ uint16) {
				liveCalls.Add(1)
				up, err := net.Dial("tcp", upstream)
				if err != nil {
					_ = conn.Close()
					return
				}
				defer func() { _ = up.Close() }()
				util.RelayRawPassthrough(conn, up)
			})

			client, srv := net.Pipe()
			defer func() { _ = client.Close() }()
			defer func() { _ = srv.Close() }()

			type result struct {
				served  bool
				outside any
				err     error
			}
			done := make(chan result, 1)
			dest := &agent.NetworkAddress{Version: 4, Port: h.port, KernelPid: uint32(self)}
			go func() {
				served, outside, err := p.serveTreeListener(context.Background(), srv, dest, addr, "1", nil, treeListener{})
				_ = srv.Close()
				done <- result{served: served, outside: outside, err: err}
			}()

			if _, err := client.Write([]byte("ping")); err != nil {
				t.Fatalf("write ping: %v", err)
			}
			reply := make([]byte, 4)
			if _, err := io.ReadFull(client, reply); err != nil {
				t.Fatalf("read pong: %v", err)
			}
			_ = client.Close()

			res := <-done
			if !res.served || res.err != nil {
				t.Fatalf("serveTreeListener = (served=%v, outside=%v, err=%v), want (true, nil, nil)", res.served, res.outside, res.err)
			}
			if string(reply) != "pong" {
				t.Fatalf("reply = %q, want pong", string(reply))
			}
			if got := liveCalls.Load(); got != 1 {
				t.Fatalf("live handler called %d times, want 1", got)
			}
		})
	}

	// When the shim supplies no sender PID (KernelPid=0), serveTreeListener
	// must warn and count the unnamed caller rather than relaying silently.
	t.Run("unnamed_caller_warns_and_counts", func(t *testing.T) {
		recorded.forget()
		t.Cleanup(recorded.forget)
		t.Setenv("KEPLOY_PROVEN", "1")
		core, logs := observer.New(zapcore.WarnLevel)
		var liveCalls atomic.Int64
		p := &Proxy{
			logger:   zap.New(core),
			mockMode: true,
			appPID:   uint32(self),
		}
		p.SetLiveHandler(func(_ context.Context, conn net.Conn, _ string, _ uint16) {
			liveCalls.Add(1)
			_ = conn.Close()
		})

		client, srv := net.Pipe()
		defer func() { _ = client.Close() }()
		defer func() { _ = srv.Close() }()

		done := make(chan error, 1)
		dest := &agent.NetworkAddress{Version: 4, Port: h.port, KernelPid: 0}
		go func() {
			_, _, err := p.serveTreeListener(context.Background(), srv, dest, addr, "3", nil, treeListener{})
			_ = srv.Close()
			done <- err
		}()

		if _, err := client.Write([]byte("ping")); err != nil {
			t.Fatalf("write ping: %v", err)
		}
		reply := make([]byte, 4)
		if _, err := io.ReadFull(client, reply); err != nil {
			t.Fatalf("read pong: %v", err)
		}
		_ = client.Close()
		if err := <-done; err != nil {
			t.Fatalf("serveTreeListener returned error: %v", err)
		}
		if liveCalls.Load() != 0 {
			t.Fatal("unnamed caller must not invoke live handler")
		}
		if got := p.unnamedConns.Load(); got != 1 {
			t.Fatalf("unnamedConns = %d, want 1", got)
		}
		warns := logs.FilterMessage(unnamedCallerWarning).All()
		if len(warns) != 1 {
			t.Fatalf("expected 1 unnamed caller warning, got %v", logs.All())
		}
		nextStep, _ := warns[0].ContextMap()["next_step"].(string)
		if strings.Contains(nextStep, "PID namespace") || strings.Contains(nextStep, "--pid=host") || strings.Contains(nextStep, "hostPID") {
			t.Fatalf("Windows unnamed-caller warning must not mention Linux PID namespaces: next_step=%q", nextStep)
		}
		if !strings.Contains(nextStep, "Windows") || !strings.Contains(nextStep, "control pipe") {
			t.Fatalf("Windows unnamed-caller warning next_step = %q, want Windows control pipe guidance", nextStep)
		}
	})

	// Verify a listener outside appPID's tree is NOT routed to p.live and is
	// reported as an outside mocked-local row with owner PID and Exe.
	t.Run("outside_tree_listener_stays_on_mock_path", func(t *testing.T) {
		recorded.forget()
		t.Cleanup(recorded.forget)
		t.Setenv("KEPLOY_PROVEN", "1")
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()
		selfPort := uint32(ln.Addr().(*net.TCPAddr).Port)
		selfAddr := fmt.Sprintf("127.0.0.1:%d", selfPort)

		var liveCalls atomic.Int64
		// Treat the child process as appPID; this parent process's listener
		// does NOT descend from the child, so it is an outside dependency.
		p := &Proxy{
			logger:   zap.NewNop(),
			mockMode: true,
			appPID:   uint32(h.pid),
		}
		p.SetLiveHandler(func(_ context.Context, conn net.Conn, _ string, _ uint16) {
			liveCalls.Add(1)
			_ = conn.Close()
		})

		client, srv := net.Pipe()
		defer func() { _ = client.Close() }()
		defer func() { _ = srv.Close() }()

		dest := &agent.NetworkAddress{Version: 4, Port: selfPort, KernelPid: uint32(h.pid)}
		served, outside, err := p.serveTreeListener(context.Background(), srv, dest, selfAddr, "2", nil, treeListener{})
		if served || err != nil {
			t.Fatalf("serveTreeListener for outside listener = (served=%v, err=%v), want (false, nil)", served, err)
		}
		if liveCalls.Load() != 0 {
			t.Fatal("outside listener must not invoke live handler")
		}
		if outside == nil || outside.PID != self || outside.Exe == "" {
			t.Fatalf("outside row = %+v, want PID=%d and non-empty Exe", outside, self)
		}
	})
}
