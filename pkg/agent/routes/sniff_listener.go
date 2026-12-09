package routes

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"sync"
	"syscall"
	"time"

	"go.keploy.io/server/v3/pkg/replaycaller"
)

// replaySniffWait bounds how long the agent's API listener waits for a new
// connection's first bytes to tell a replayed call (replaycaller.Prefix) from
// an HTTP request. Every HTTP client speaks first, the health check's
// included, so an HTTP connection is told at once, from its method's first
// byte; only a connection that says nothing waits it out, and is then the
// HTTP server's, as before (net/http's own ReadHeaderTimeout runs from there).
// A replayer writes its whole line at once after its connect.
var replaySniffWait = 2 * time.Second

// sniffListener is the agent's API listener while the agent forwards
// replayed calls (WithReplayCallers): it accepts every connection itself, at
// once, and classifies each in a goroutine of its own, so a connection that
// is slow to say anything never holds up the Accept of another. A connection
// whose first bytes are replaycaller.Prefix is handed to replay (the
// forwarder), and the HTTP server never sees it; any other is the HTTP
// server's, through Accept, with the bytes read to tell it replayed in front
// of its own (peekedConn), so not one is lost. The HTTP server's conn
// tracking (serverConnTracker, srv.ConnState) and shutdown see only its own
// connections, as before.
//
// Close closes the listener, as the HTTP server's Shutdown does, and with it
// every connection not yet classified or not yet taken by Accept: none was
// the server's yet, and none can be after its Shutdown began.
type sniffListener struct {
	net.Listener
	replay func(net.Conn, *bufio.Reader)
	wait   time.Duration

	accepted chan net.Conn
	done     chan struct{}

	mu      sync.Mutex
	closed  bool
	pending map[net.Conn]struct{}
	err     error // the inner listener's last Accept error, once it is closed

	errs chan error
}

func newSniffListener(inner net.Listener, replay func(net.Conn, *bufio.Reader), wait time.Duration) *sniffListener {
	l := &sniffListener{
		Listener: inner,
		replay:   replay,
		wait:     wait,
		accepted: make(chan net.Conn),
		done:     make(chan struct{}),
		pending:  make(map[net.Conn]struct{}),
		errs:     make(chan error),
	}
	go l.acceptLoop()
	return l
}

// acceptLoop accepts from the inner listener until it is closed. An error
// that does not close it (a process out of file descriptors) is handed to
// Accept, as the inner listener would have handed it: net/http's Serve backs
// off a temporary one and calls Accept again, which this loop's next Accept
// serves, after a backoff of its own so it does not spin meanwhile.
func (l *sniffListener) acceptLoop() {
	var backoff time.Duration
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || l.isClosed() {
				l.mu.Lock()
				l.err = err
				l.mu.Unlock()
				l.closeOnce()
				return
			}
			select {
			case l.errs <- err:
			case <-l.done:
				return
			}
			if backoff == 0 {
				backoff = 5 * time.Millisecond
			} else if backoff *= 2; backoff > time.Second {
				backoff = time.Second
			}
			select {
			case <-time.After(backoff):
			case <-l.done:
				return
			}
			continue
		}
		backoff = 0
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			_ = c.Close()
			return
		}
		l.pending[c] = struct{}{}
		l.mu.Unlock()
		go l.classify(c)
	}
}

// classify reads c's first bytes, for up to wait, until they are
// replaycaller.Prefix or cannot be (a byte that differs from it, the end of
// c, or the wait's end), and hands c on.
func (l *sniffListener) classify(c net.Conn) {
	_ = c.SetReadDeadline(time.Now().Add(l.wait))
	head, replay := sniffPrefix(c)
	_ = c.SetReadDeadline(time.Time{})
	l.mu.Lock()
	if _, mine := l.pending[c]; !mine || l.closed {
		l.mu.Unlock()
		_ = c.Close()
		return
	}
	delete(l.pending, c)
	l.mu.Unlock()
	if replay {
		l.replay(c, bufio.NewReaderSize(io.MultiReader(bytes.NewReader(head), c), 2*replaycaller.MaxLineLen))
		return
	}
	if len(head) > 0 {
		c = &peekedConn{Conn: c, head: head}
	}
	select {
	case l.accepted <- c:
	case <-l.done:
		_ = c.Close()
	}
}

// sniffPrefix reads from r until what it read is replaycaller.Prefix (replay)
// or cannot become it; head is every byte it read. A read error (the
// deadline among them) ends it, with what it has.
func sniffPrefix(r io.Reader) (head []byte, replay bool) {
	want := []byte(replaycaller.Prefix)
	buf := make([]byte, len(want))
	n := 0
	for n < len(want) {
		m, err := r.Read(buf[n:])
		n += m
		if !bytes.HasPrefix(want, buf[:n]) {
			return buf[:n], false
		}
		if err != nil {
			break
		}
	}
	return buf[:n], n == len(want)
}

// Accept is the next connection that is not a replayed call, for the HTTP
// server.
func (l *sniffListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.accepted:
		return c, nil
	case err := <-l.errs:
		return nil, err
	case <-l.done:
		l.mu.Lock()
		err := l.err
		l.mu.Unlock()
		if err == nil {
			err = net.ErrClosed
		}
		return nil, err
	}
}

// Close closes the inner listener and every connection not yet the HTTP
// server's (classifying, or classified and not yet accepted).
func (l *sniffListener) Close() error {
	err := l.Listener.Close()
	l.closeOnce()
	return err
}

func (l *sniffListener) isClosed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

func (l *sniffListener) closeOnce() {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	pending := l.pending
	l.pending = map[net.Conn]struct{}{}
	close(l.done)
	l.mu.Unlock()
	for c := range pending {
		_ = c.Close()
	}
}

// peekedConn is an HTTP connection whose first bytes the sniffListener read:
// its reads return them first. It keeps what the HTTP server and its
// trackers ask of a TCP connection: its socket (SyscallConn, for the frame
// streams' acknowledged bytes) and its half-close (CloseWrite).
type peekedConn struct {
	net.Conn
	head []byte
}

func (c *peekedConn) Read(p []byte) (int, error) {
	if len(c.head) > 0 {
		n := copy(p, c.head)
		c.head = c.head[n:]
		if len(c.head) == 0 {
			c.head = nil
		}
		return n, nil
	}
	return c.Conn.Read(p)
}

func (c *peekedConn) SyscallConn() (syscall.RawConn, error) {
	if sc, ok := c.Conn.(syscall.Conn); ok {
		return sc.SyscallConn()
	}
	return nil, errors.New("not a socket")
}

func (c *peekedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return errors.New("no half-close")
}
