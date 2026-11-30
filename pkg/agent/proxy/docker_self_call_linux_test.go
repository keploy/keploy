//go:build linux

package proxy

import (
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

const pongHelperEnv = "KEPLOY_PROXY_TEST_PONG_FD3"

// TestDockerSelfCallPongHelper is not a test: run by childPongServer, it
// answers "pong" to each "ping" on the listener at its fd 3 until killed.
func TestDockerSelfCallPongHelper(t *testing.T) {
	if os.Getenv(pongHelperEnv) != "1" {
		t.Skip("helper process for childPongServer")
	}
	l, err := net.FileListener(os.NewFile(3, "listener"))
	if err != nil {
		os.Exit(3)
	}
	for {
		c, err := l.Accept()
		if err != nil {
			os.Exit(0)
		}
		go func() {
			defer func() { _ = c.Close() }()
			buf := make([]byte, 4)
			if _, err := io.ReadFull(c, buf); err == nil {
				_, _ = c.Write([]byte("pong"))
			}
		}()
	}
}

// childPongServer is a loopback listener another process holds and serves
// (an app container's process, as the Docker agent sees it in the PID
// namespace the app shares with it): this process lets its own copies go.
func childPongServer(t *testing.T) (port uint32, pid int) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port = uint32(l.Addr().(*net.TCPAddr).Port)
	sock, err := l.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestDockerSelfCallPongHelper$", "-test.count=1")
	cmd.Env = append(os.Environ(), pongHelperEnv+"=1")
	cmd.ExtraFiles = []*os.File{sock}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	_ = sock.Close()
	_ = l.Close()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if owner, ok := listenerOwner(net.IPv4(127, 0, 0, 1), port); ok && owner == cmd.Process.Pid {
			return port, cmd.Process.Pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("the helper %d never became the only holder of :%d", cmd.Process.Pid, port)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// In a proven Docker mock run the app shares the agent's network and PID
// namespaces, and the CLI's pid (appPID) is not one of that namespace: a
// local listener of a process in the app container's cgroup (G1 run
// membership, and not the agent) is the app's own, and a call to it is the
// app calling itself, relayed live, never mocked. Before, the Docker agent
// never looked (refusesLocal), so a readiness probe to the app's own port was
// served the recording's answer before the app listened.
func TestDockerProvenRelaysTheAppsOwnListener(t *testing.T) {
	p, _ := provenTreeProxy(t)
	p.IsDocker, p.appPID = true, 1 // the CLI's pid, of another namespace
	port, pid := childPongServer(t)
	p.SetRunMemberChecker(func(_ context.Context, got int) bool { return got == pid })
	if got := p.treeListenerAt(ipv4Dest(t, "127.0.0.1:"+itoa(port))); got != (treeListener{owner: pid, found: true}) {
		t.Fatalf("treeListenerAt = %+v, want the app's process %d", got, pid)
	}
	served, got, outside := callTree(t, p, port, uint32(os.Getpid()))
	if !served || got != "pong" || outside != nil {
		t.Fatalf("the app's own listener: served=%v answer=%q outside=%+v, want relayed live", served, got, outside)
	}
}

// A compose sidecar sharing the app container's network and PID namespaces
// (network_mode: service:<app> + pid: service:<app>) is not the agent, but its
// process sits outside the app container's cgroup (G1 membership says false):
// it must stay on the mock path and be listed as a dependency rather than
// relayed live. When no membership checker is installed, Docker mode likewise
// fails closed.
func TestDockerProvenMocksSidecarOutsideAppCgroup(t *testing.T) {
	t.Run("sidecar-outside-app-cgroup-stays-mocked", func(t *testing.T) {
		p, _ := provenTreeProxy(t)
		core, logs := observer.New(zapcore.WarnLevel)
		p.logger = zap.New(core)
		p.IsDocker, p.appPID = true, 1
		port, sidecarPID := childPongServer(t)
		var asked []int
		p.SetRunMemberChecker(func(_ context.Context, got int) bool {
			asked = append(asked, got)
			return false
		})
		p.SetRunMemberReporterReady(func() bool { return true })
		served, _, outside := callTree(t, p, port, uint32(os.Getpid()))
		if served || outside == nil {
			t.Fatalf("sidecar listener (pid %d): served=%v outside=%+v, want mocked and listed", sidecarPID, served, outside)
		}
		if len(asked) == 0 || asked[0] != sidecarPID {
			t.Fatalf("run-member checker asked %v, want sidecar pid %d", asked, sidecarPID)
		}
		if n := logs.FilterLevelExact(zapcore.WarnLevel).Len(); n != 0 {
			t.Fatalf("sidecar refusal with active reporter emitted %d WARN lines: %v", n, logs.All())
		}
	})

	t.Run("no-membership-checker-fails-closed-and-warns-once", func(t *testing.T) {
		p, _ := provenTreeProxy(t)
		core, logs := observer.New(zapcore.WarnLevel)
		p.logger = zap.New(core)
		p.IsDocker, p.appPID = true, 1
		port, _ := childPongServer(t)
		for i := 0; i < 2; i++ {
			served, _, outside := callTree(t, p, port, uint32(os.Getpid()))
			if served || outside == nil {
				t.Fatalf("call %d without run-member checker: served=%v outside=%+v, want fail-closed mock path", i, served, outside)
			}
		}
		if n := logs.FilterMessageSnippet("no app-container cgroup membership reporter").Len(); n != 1 {
			t.Fatalf("expected exactly 1 WARN across repeated fail-closed calls, got %d: %v", n, logs.All())
		}
	})

	t.Run("reporter-not-ready-fails-closed-and-warns-once", func(t *testing.T) {
		p, _ := provenTreeProxy(t)
		core, logs := observer.New(zapcore.WarnLevel)
		p.logger = zap.New(core)
		p.IsDocker, p.appPID = true, 1
		port, _ := childPongServer(t)
		p.SetRunMemberChecker(func(_ context.Context, _ int) bool { return false })
		p.SetRunMemberReporterReady(func() bool { return false })
		for i := 0; i < 2; i++ {
			served, _, outside := callTree(t, p, port, uint32(os.Getpid()))
			if served || outside == nil {
				t.Fatalf("call %d with unready reporter: served=%v outside=%+v, want fail-closed mock path", i, served, outside)
			}
		}
		if n := logs.FilterMessageSnippet("no app-container cgroup membership reporter").Len(); n != 1 {
			t.Fatalf("expected exactly 1 WARN when reporter/registration did not answer, got %d: %v", n, logs.All())
		}
	})
}

// The agent's own listener is not the app's: listed and mocked as a
// dependency, as natively a listener outside the run's tree is.
func TestDockerProvenMocksTheAgentsOwnListener(t *testing.T) {
	p, _ := provenTreeProxy(t)
	p.IsDocker, p.appPID = true, 1
	p.SetRunMemberChecker(func(_ context.Context, _ int) bool { return true })
	port := pingServer(t) // held by this process: the agent
	served, _, outside := callTree(t, p, port, uint32(os.Getpid()))
	if served || outside == nil {
		t.Fatalf("the agent's own listener: served=%v outside=%+v, want it left to the mock path and listed", served, outside)
	}
}

// Off the proven switch a Docker run is unchanged: nothing local is relayed.
func TestDockerWithoutTheSwitchRelaysNothingLocal(t *testing.T) {
	p, _ := provenTreeProxy(t)
	t.Setenv(provenswitch.Env, "")
	p.IsDocker, p.appPID = true, 1
	port, _ := childPongServer(t)
	if p.refusesLocal() {
		t.Fatal("refusesLocal under Docker without the switch")
	}
	if served, _, outside := callTree(t, p, port, uint32(os.Getpid())); served || outside != nil {
		t.Fatalf("served=%v outside=%+v without the switch, want neither", served, outside)
	}
}
