//go:build windows

package winproc

import (
	"io"
	"net"
	"os"
	"os/exec"
	"testing"

	"golang.org/x/sys/windows"
)

const envWinprocHold = "KEPLOY_TEST_WINPROC_HOLD_UNTIL_STDIN_CLOSES"

func TestWindowsWinprocHolderHelper(t *testing.T) {
	if os.Getenv(envWinprocHold) != "1" {
		t.Skip("helper process for winproc Windows tests")
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

func TestWindowsProcStartAndDescends(t *testing.T) {
	self := os.Getpid()
	if start, ok := ProcStart(self); !ok || start == 0 {
		t.Fatalf("ProcStart(self %d) = (%d, %v), want non-zero true", self, start, ok)
	}
	if _, ok := ProcStart(0); ok {
		t.Fatal("ProcStart(0) must be false")
	}
	if _, ok := ProcStart(-1); ok {
		t.Fatal("ProcStart(-1) must be false")
	}
	if !Descends(self, self) {
		t.Fatal("Descends(self, self) must be true")
	}
	if Descends(self, 0) || Descends(0, self) {
		t.Fatal("Descends with PID 0 must be false")
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestWindowsWinprocHolderHelper$")
	cmd.Env = append(os.Environ(), envWinprocHold+"=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	child := cmd.Process.Pid
	if !Descends(child, self) {
		t.Fatalf("Descends(child %d, self %d) = false, want true", child, self)
	}
	if start, ok := DirectChildStart(child, self); !ok || start == 0 {
		t.Fatalf("DirectChildStart(child %d, self %d) = (%d, %v), want non-zero true", child, self, start, ok)
	}
}

func TestWindowsTCPTableReadsListenerFromOneByteBuffer(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	port := uint32(ln.Addr().(*net.TCPAddr).Port)

	v4, err := TCPTable(windows.AF_INET, TCPTableOwnerPIDListener, 1)
	if err != nil {
		t.Fatalf("TCPTable(AF_INET, listener, 1): %v", err)
	}
	pid, found, err := TCPListenerOwner(v4, nil, net.ParseIP("127.0.0.1"), port)
	if err != nil || !found || pid != os.Getpid() {
		t.Fatalf("TCPListenerOwner(127.0.0.1:%d) = (%d, %v, %v), want (%d, true, nil)", port, pid, found, err, os.Getpid())
	}
}
