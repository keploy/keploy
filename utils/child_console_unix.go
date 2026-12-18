//go:build !windows

package utils

import (
	"errors"
	"io"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

// SurviveClosedConsole has a write to this process's stdout or stderr whose
// pipe no one reads any more fail with EPIPE, as a write to any other file
// does, instead of killing the process with SIGPIPE, the Go runtime's answer
// for those two. A native agent's CLI hands it pipes for both (a ChildConsole
// with a tee, which keeps its last lines) and reads them while it lives. An
// agent whose CLI died ends itself (the parent-death watchdog) and has its
// teardown still to do, logging as it goes: dying of its first line there
// would leave what it attached to the kernel behind. The handler is the
// process's own: a process it starts gets SIGPIPE's default again.
func SurviveClosedConsole() {
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
}

// childConsolePipe returns a pipe whose read end supports read deadlines so
// ChildOutputCopy.Drain can wake a blocked read when the child exits.
func childConsolePipe() (r, w *os.File, err error) {
	return os.Pipe()
}

// drainNow writes to dst what src holds when it is called, and no more: a
// process the child left running may write on without end. src is in the
// poller (Drain set a deadline on it), so its descriptor does not block: a
// read that finds nothing says so.
func drainNow(src *os.File, buf []byte, dst io.Writer) {
	rc, err := src.SyscallConn()
	if err != nil {
		return
	}
	_ = rc.Control(func(fd uintptr) {
		left, err := unix.IoctlGetInt(int(fd), fionread)
		if err != nil {
			return
		}
		for left > 0 {
			n, err := syscall.Read(int(fd), buf[:min(left, len(buf))])
			if n > 0 {
				_, _ = dst.Write(buf[:n])
				left -= n
			}
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if err != nil || n <= 0 {
				return
			}
		}
	})
}
