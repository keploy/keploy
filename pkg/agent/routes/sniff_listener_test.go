package routes

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// sniffServer is an HTTP server on a sniffListener whose replayed
// connections go to replayed, each with the reader that holds its first
// bytes.
type sniffServer struct {
	addr     string
	ln       *sniffListener
	replayed chan string // each replayed connection's first line
	conns    sync.Map    // the connections the HTTP server saw: net.Conn -> []http.ConnState
}

func startSniffServer(t *testing.T, wait time.Duration) *sniffServer {
	t.Helper()
	inner, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &sniffServer{addr: inner.Addr().String(), replayed: make(chan string, 8)}
	s.ln = newSniffListener(inner, func(c net.Conn, br *bufio.Reader) {
		line, _ := br.ReadString('\n')
		s.replayed <- line
		_ = c.Close()
	}, wait)
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			_, _ = io.WriteString(w, r.Method+" "+r.URL.Path+" "+string(body))
		}),
		ConnState: func(c net.Conn, st http.ConnState) {
			v, _ := s.conns.LoadOrStore(c, &[]http.ConnState{})
			p := v.(*[]http.ConnState)
			*p = append(*p, st)
		},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(s.ln)
	}()
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
		<-done
	})
	return s
}

// rawRequest writes parts to a new connection, pausing between them, and
// returns the HTTP answer's status line and body.
func (s *sniffServer) rawRequest(t *testing.T, pause time.Duration, parts ...string) (string, string) {
	t.Helper()
	c, err := net.Dial("tcp4", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	for i, p := range parts {
		if i > 0 {
			time.Sleep(pause)
		}
		if _, err := io.WriteString(c, p); err != nil {
			t.Fatal(err)
		}
	}
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("no HTTP answer: %v", err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res.Status, string(b)
}

// An HTTP request is the HTTP server's, whole: the bytes the listener read
// to tell it from a replayed call are not lost, however the request is cut
// into segments, a PUT among them (its "P" is a replayed call's first byte
// too) and a request whose first bytes say "PRO" before the rest arrives.
func TestTheSniffListenerHandsHTTPToTheServerWithEveryByte(t *testing.T) {
	s := startSniffServer(t, 2*time.Second)
	for _, r := range []struct {
		name  string
		parts []string
		want  string
	}{
		{"one write", []string{"GET /agent/health HTTP/1.1\r\nHost: x\r\n\r\n"}, "GET /agent/health "},
		{"a PUT", []string{"PUT /x HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\nhi"}, "PUT /x hi"},
		{"cut after its first byte", []string{"P", "OST /y HTTP/1.1\r\nHost: x\r\nContent-Length: 1\r\n\r\nz"}, "POST /y z"},
		{"cut after PROP", []string{"PROP", "FIND /z HTTP/1.1\r\nHost: x\r\n\r\n"}, "PROPFIND /z "},
	} {
		t.Run(r.name, func(t *testing.T) {
			status, body := s.rawRequest(t, 100*time.Millisecond, r.parts...)
			if !strings.HasPrefix(status, "200") || body != r.want {
				t.Fatalf("answered %q %q, want 200 %q", status, body, r.want)
			}
		})
	}
	select {
	case line := <-s.replayed:
		t.Fatalf("an HTTP request was taken as a replayed call: %q", line)
	default:
	}
}

// A connection that begins with "PROXY " is handed to the replay handler,
// its first bytes still in front of its reader, and the HTTP server never
// sees it.
func TestTheSniffListenerHandsAProxyLineToTheReplayHandler(t *testing.T) {
	s := startSniffServer(t, 2*time.Second)
	c, err := net.Dial("tcp4", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	// Cut inside the prefix: the listener reads until it is sure.
	for _, p := range []string{"PRO", "XY TCP4 10.0.0.1 127.0.0.1 4000 8080\r\n"} {
		if _, err := io.WriteString(c, p); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	select {
	case line := <-s.replayed:
		if line != "PROXY TCP4 10.0.0.1 127.0.0.1 4000 8080\r\n" {
			t.Fatalf("the replay handler read %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the PROXY connection never reached the replay handler")
	}
	n := 0
	s.conns.Range(func(_, _ any) bool { n++; return true })
	if n != 0 {
		t.Fatalf("the HTTP server saw %d connections, want none", n)
	}
}

// A connection that says nothing at first is the HTTP server's once the wait
// is over, and is served when it speaks; meanwhile another client's request
// is served at once: one slow connection holds up no other's Accept.
func TestASilentConnectionHoldsUpNoOtherAndIsServedWhenItSpeaks(t *testing.T) {
	wait := 300 * time.Millisecond
	s := startSniffServer(t, wait)
	silent, err := net.Dial("tcp4", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = silent.Close() }()

	began := time.Now()
	status, body := s.rawRequest(t, 0, "GET /fast HTTP/1.1\r\nHost: x\r\n\r\n")
	if !strings.HasPrefix(status, "200") || body != "GET /fast " {
		t.Fatalf("answered %q %q", status, body)
	}
	if took := time.Since(began); took >= wait {
		t.Fatalf("a request beside a silent connection took %v, the silent one's whole wait (%v)", took, wait)
	}

	time.Sleep(2 * wait)
	if _, err := io.WriteString(silent, "GET /late HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	_ = silent.SetReadDeadline(time.Now().Add(5 * time.Second))
	res, err := http.ReadResponse(bufio.NewReader(silent), nil)
	if err != nil {
		t.Fatalf("the silent connection was not served once it spoke: %v", err)
	}
	b, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if string(b) != "GET /late " {
		t.Fatalf("the silent connection was answered %q", b)
	}
}

// Close closes the listener and every connection not yet the HTTP server's:
// one still being told, and Accept then says the listener is closed.
func TestClosingTheSniffListenerClosesTheConnectionsItHolds(t *testing.T) {
	inner, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := newSniffListener(inner, func(c net.Conn, _ *bufio.Reader) { _ = c.Close() }, time.Minute)
	c, err := net.Dial("tcp4", inner.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	// Wait for the listener to take it.
	deadline := time.Now().Add(5 * time.Second)
	for {
		l.mu.Lock()
		n := len(l.pending)
		l.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the listener never took the connection")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("the held connection is open after Close")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("the held connection was not closed by Close")
	}
	if _, err := l.Accept(); err == nil {
		t.Fatal("Accept after Close returned a connection")
	}
}

// The HTTP connection the listener read from keeps its socket and its
// half-close for the server's trackers (frame streams' acknowledged bytes).
func TestAPeekedConnectionKeepsItsSocket(t *testing.T) {
	inner, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inner.Close() }()
	c, err := net.Dial("tcp4", inner.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	a, err := inner.Accept()
	if err != nil {
		t.Fatal(err)
	}
	p := &peekedConn{Conn: a, head: []byte("GE")}
	if _, err := p.SyscallConn(); err != nil {
		t.Fatalf("SyscallConn: %v", err)
	}
	if _, err := io.WriteString(c, "T /"); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 5)
	if _, err := io.ReadFull(p, b); err != nil || string(b) != "GET /" {
		t.Fatalf("read %q, %v; want %q", b, err, "GET /")
	}
	if err := p.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
}
