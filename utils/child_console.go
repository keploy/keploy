package utils

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	keployLog "go.keploy.io/server/v3/utils/log"
)

type suppressChildOutputKey struct{}
type childOutputCaptureKey struct{}

// ChildOutputTail is a thread-safe bounded writer that retains the last
// maxBytes written to it so suppressed child output (e.g., during keploy
// record's post-record learn round) can be surfaced when the round fails or
// crash-loops.
type ChildOutputTail struct {
	mu        sync.Mutex
	maxBytes  int
	buf       []byte
	truncated bool
}

// NewChildOutputTail returns a ChildOutputTail keeping up to maxBytes of the
// most recent output.
func NewChildOutputTail(maxBytes int) *ChildOutputTail {
	if maxBytes <= 0 {
		maxBytes = 16 << 10
	}
	return &ChildOutputTail{maxBytes: maxBytes}
}

func (t *ChildOutputTail) Write(p []byte) (int, error) {
	if t == nil || len(p) == 0 {
		return len(p), nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(p) >= t.maxBytes {
		t.buf = append(t.buf[:0], p[len(p)-t.maxBytes:]...)
		t.truncated = true
		return len(p), nil
	}
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.maxBytes {
		drop := len(t.buf) - t.maxBytes
		copy(t.buf, t.buf[drop:])
		t.buf = t.buf[:t.maxBytes]
		t.truncated = true
	}
	return len(p), nil
}

// Len returns the number of bytes currently held in the tail buffer.
func (t *ChildOutputTail) Len() int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.buf)
}

// String returns the captured output trimmed of surrounding whitespace,
// prefixed with a truncation marker if older bytes were dropped.
func (t *ChildOutputTail) String() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	trimmed := strings.TrimSpace(string(bytes.Trim(t.buf, "\x00")))
	if trimmed == "" {
		return ""
	}
	if t.truncated {
		return "...(truncated)...\n" + trimmed
	}
	return trimmed
}

// WithChildOutputCapture attaches w to ctx so suppressed child application
// output is buffered into w instead of discarded, allowing callers to surface
// why a suppressed run (such as a post-record learn round) failed.
func WithChildOutputCapture(ctx context.Context, w io.Writer) context.Context {
	if w == nil {
		return ctx
	}
	return context.WithValue(ctx, childOutputCaptureKey{}, w)
}

// ChildOutputCapture returns the capture writer attached by
// WithChildOutputCapture, or nil if none was set.
func ChildOutputCapture(ctx context.Context) io.Writer {
	if ctx == nil {
		return nil
	}
	w, _ := ctx.Value(childOutputCaptureKey{}).(io.Writer)
	return w
}

// CombineOutputTee combines an optional existing tee factory with an extra
// writer (such as ChildOutputCapture(ctx)).
func CombineOutputTee(existing func() io.Writer, extra io.Writer) func() io.Writer {
	if extra == nil {
		return existing
	}
	if existing == nil {
		return func() io.Writer { return extra }
	}
	return func() io.Writer { return TeeWriter(existing(), extra) }
}

// WithSuppressChildOutput returns a context under which child application
// stdout/stderr is discarded instead of written to keploy's console (while
// any output tee still receives it). Used by keploy record's post-record
// learn round so keploy record's stdout contains only the recording
// session's app output.
func WithSuppressChildOutput(ctx context.Context) context.Context {
	return context.WithValue(ctx, suppressChildOutputKey{}, true)
}

// ChildOutputSuppressed reports whether child application output should be
// suppressed from keploy's stdout/stderr under ctx.
func ChildOutputSuppressed(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(suppressChildOutputKey{}).(bool)
	return v
}

// ChildConsole is the stdout and stderr of a child process keploy starts.
//
// When the active redactor cuts nothing from child output
// (log.CutsChildOutput) they are keploy's own os.Stdout and os.Stderr: the
// child inherits keploy's files, as it always has, and sees a terminal when
// keploy has one. Otherwise each is the write end of a pipe keploy owns, whose
// read end is copied to keploy's file through a log.ChildOutputWriter, so
// each line the child prints reaches it cut. The child gets the pipe as an
// *os.File, so cmd.Wait waits on the process alone, never on a process it
// left running that still holds the pipe (`./mock-server &` in a script): the
// copy goes on until the last holder closes it.
//
// When os.Stdout and os.Stderr are one file (a terminal, one CI log), the
// child gets one pipe for both, so its lines keep their order there.
//
// The choice is made when it is set: a value registered after the child
// started is not cut from its output. A child writing to a pipe may buffer
// its output in blocks and drop its colour, as it does under any pipe. Once
// keploy has exited (killed first, say), the child, an agent mid-teardown
// included, and any process it left running on the pipe die of SIGPIPE at
// their next write, and nohup does not move their output to nohup.out, as
// under any pipe.
type ChildConsole struct {
	parentEnds []*os.File
	copies     []*ChildOutputCopy
	// tee, when set, is a writer for each pipe the child gets: SetChildConsoleTee.
	tee      func() io.Writer
	suppress bool
}

// SetChildConsole sets cmd's Stdout and Stderr to keploy's own, through a
// ChildConsole. Call Started once cmd.Start has returned, whatever it
// returned, and Exited once cmd.Wait has.
func SetChildConsole(cmd *exec.Cmd) (*ChildConsole, error) {
	return SetChildConsoleTee(cmd, nil)
}

// SetChildConsoleTee is SetChildConsole that also copies what the child
// prints, cut as keploy's console gets it, to a writer of its own for each
// pipe the child gets, from tee: one for its stdout and stderr when they are
// one file, else one each. With tee set the child always gets pipes, even
// when the redactor cuts nothing (so it does not see keploy's terminal). A
// tee's writes are not waited on for errors: a failing one drops what it was
// given, as keploy's console does. A nil tee is SetChildConsole.
func SetChildConsoleTee(cmd *exec.Cmd, tee func() io.Writer) (*ChildConsole, error) {
	return setChildConsole(cmd, tee, false)
}

// SetChildConsoleSuppressed is SetChildConsoleTee with keploy's console output
// suppressed (redirected to os.DevNull / io.Discard) while still feeding tee
// if non-nil.
func SetChildConsoleSuppressed(cmd *exec.Cmd, tee func() io.Writer) (*ChildConsole, error) {
	return setChildConsole(cmd, tee, true)
}

func setChildConsole(cmd *exec.Cmd, tee func() io.Writer, suppress bool) (*ChildConsole, error) {
	c := &ChildConsole{tee: tee, suppress: suppress}
	out, err := c.file(os.Stdout)
	if err != nil {
		return nil, err
	}
	if (suppress && tee == nil) || (out != os.Stdout && sameFile(os.Stdout, os.Stderr)) {
		cmd.Stdout, cmd.Stderr = out, out
		return c, nil
	}
	errOut, err := c.file(os.Stderr)
	if err != nil {
		c.Started()
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = out, errOut
	return c, nil
}

// file is what the child gets for dst: dst itself, os.DevNull when suppressed
// with no tee, or a pipe copied to dst (or io.Discard when suppressed) cut.
func (c *ChildConsole) file(dst *os.File) (*os.File, error) {
	if c.suppress && c.tee == nil {
		devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
		if err != nil {
			return nil, fmt.Errorf("open %s to suppress child output: %w", os.DevNull, err)
		}
		c.parentEnds = append(c.parentEnds, devNull)
		return devNull, nil
	}
	if !c.suppress && c.tee == nil && !keployLog.CutsChildOutput() {
		return dst, nil
	}
	r, w, err := childConsolePipe()
	if err != nil {
		return nil, fmt.Errorf("make the pipe the child's output is cut through: %w", err)
	}
	c.parentEnds = append(c.parentEnds, w)
	var baseDst io.Writer = dst
	if c.suppress {
		baseDst = io.Discard
	}
	cp := StartChildOutputCopy(teeTo(baseDst, c.tee), r, true)
	c.copies = append(c.copies, cp)
	go func() {
		<-cp.Done()
		_ = r.Close()
	}()
	return w, nil
}

// sameFile says whether a and b are one open file.
func sameFile(a, b *os.File) bool {
	ai, err := a.Stat()
	if err != nil {
		return false
	}
	bi, err := b.Stat()
	return err == nil && os.SameFile(ai, bi)
}

// Started closes keploy's copy of the pipes' write ends, so that each copy
// ends when the child, and every process it left holding the pipe, has
// closed it. Call it once cmd.Start has returned, whatever it returned.
func (c *ChildConsole) Started() {
	if c == nil {
		return
	}
	for _, w := range c.parentEnds {
		_ = w.Close()
	}
	c.parentEnds = nil
}

// Exited writes out, cut, everything the child wrote before it exited, its
// last line too if it left it unended, and returns: it does not wait for a
// process the child left running (whose output goes on being copied). Call it
// once cmd.Wait has returned.
func (c *ChildConsole) Exited() {
	if c == nil {
		return
	}
	for _, cp := range c.copies {
		cp.Drain()
	}
}

// ChildOutputCopy copies what a child process prints, from the read end of
// its pipe or the master side of its terminal, to keploy's console, through
// a log.ChildOutputWriter: each line is cut of what the active redactor cuts
// when it is written, so a value registered after the child started is cut
// too, and with nothing to cut the bytes are the child's.
type ChildOutputCopy struct {
	src       *os.File
	dst       io.Writer
	flush     func()
	keep      bool
	drainOnce sync.Once
	canDrain  bool
	drainReq  chan struct{}
	drained   chan struct{}
	done      chan struct{}
}

// StartChildOutputCopy starts copying src to dst until src ends (EOF, or EIO
// once a terminal's last slave is closed), or until Drain, after which it
// goes on only when keep is set. Its caller closes src. A write to dst that
// fails is dropped, and the copy goes on: a child is never stopped by
// keploy's console going away.
//
// A terminal's master side is not drained: creack/pty leaves it in blocking
// mode, where a deadline does not wake a read already blocked on it. Its
// copy is waited on (Done) before it is closed, and ends at EIO, once the
// kernel has moved to it all the command wrote.
func StartChildOutputCopy(dst io.Writer, src *os.File, keep bool) *ChildOutputCopy {
	var cw *keployLog.ChildOutputWriter
	if _, isTee := dst.(teeWriter); isTee {
		cw = keployLog.NewPersistedChildOutputWriter(dropErrors{dst})
	} else {
		cw = keployLog.NewChildOutputWriter(dropErrors{dst})
	}
	return startChildOutputCopyCustom(cw, src, keep)
}

type flushWriter interface {
	io.Writer
	Flush() error
}

func startChildOutputCopyCustom(dst flushWriter, src *os.File, keep bool) *ChildOutputCopy {
	c := &ChildOutputCopy{
		src:      src,
		dst:      dst,
		flush:    func() { _ = dst.Flush() },
		keep:     keep,
		drainReq: make(chan struct{}),
		drained:  make(chan struct{}),
		done:     make(chan struct{}),
	}
	go c.run()
	return c
}

// Drain writes out all src holds now, flushes the line held unended, and
// returns. Call it once the child has exited: what it wrote is then all in
// src. It reads no more than src held when it began, so a process the child
// left running that writes on cannot keep it from returning. Without
// deadlines on src (no poller) it returns at once and the copy goes on to
// src's end.
func (c *ChildOutputCopy) Drain() {
	c.drainOnce.Do(func() {
		// Not a time budget: a deadline in the past is how a read blocked
		// on src is woken to drain it. It is set before drainReq is closed,
		// so a copy that sees drainReq closed reads no more but the drain.
		c.canDrain = c.src.SetReadDeadline(time.Unix(1, 0)) == nil
		close(c.drainReq)
	})
	if !c.canDrain {
		return
	}
	select {
	case <-c.drained:
	case <-c.done:
	}
}

// Done is closed once the copy has stopped.
func (c *ChildOutputCopy) Done() <-chan struct{} { return c.done }

func (c *ChildOutputCopy) run() {
	defer close(c.done)
	buf := make([]byte, 32<<10)
	for {
		n, err := c.src.Read(buf)
		if n > 0 {
			_, _ = c.dst.Write(buf[:n])
		}
		if err == nil {
			continue
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			// Only Drain sets a deadline, and it closes drainReq next.
			<-c.drainReq
			drainNow(c.src, buf, c.dst)
			c.flush()
			close(c.drained)
			if !c.keep {
				return
			}
			_ = c.src.SetReadDeadline(time.Time{})
			continue
		}
		c.flush()
		return
	}
}

// teeTo is dst, and also a writer from tee when tee is set: each write goes to
// both, and a failing one is dropped without keeping it from the other.
func teeTo(dst io.Writer, tee func() io.Writer) io.Writer {
	if tee == nil {
		return dst
	}
	t := tee()
	if t == nil {
		return dst
	}
	return teeWriter{dst: dst, tee: t}
}

// TeeWriter is dst that also writes each write to tee (nil: dst alone), a
// failing one dropped without keeping it from the other, as a ChildConsole's
// tee is.
func TeeWriter(dst, tee io.Writer) io.Writer {
	if tee == nil {
		return dst
	}
	return teeWriter{dst: dst, tee: tee}
}

type teeWriter struct{ dst, tee io.Writer }

func (w teeWriter) Write(p []byte) (int, error) {
	_, _ = w.dst.Write(p)
	_, _ = w.tee.Write(p)
	return len(p), nil
}

// dropErrors writes to w and reports every write whole.
type dropErrors struct{ w io.Writer }

func (d dropErrors) Write(p []byte) (int, error) {
	_, _ = d.w.Write(p)
	return len(p), nil
}
