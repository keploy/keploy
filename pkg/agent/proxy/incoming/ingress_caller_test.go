//go:build linux || darwin

package proxy

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/internal/testnet"
	hooksUtils "go.keploy.io/server/v3/pkg/agent/hooks/conn"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type shownDial struct {
	conn  net.Conn
	shown netip.AddrPort
	err   error
}

// Two calls from different clients wait for an app that does not listen yet.
// The poll names, before each dial, the client of the call it picked, and
// hands that connection to the same call: so each call is shown its own
// client, or none, never the other call's. Handing the poll's connection to
// any waiter passes a test with one waiter; it fails this one.
func TestTwoEarlyCallsAreEachShownOnlyTheirOwnClient(t *testing.T) {
	for i := 0; i < 40; i++ {
		addr := sharedAppAddr(t)
		holder := &fakePortHolder{moved: map[uint16]uint16{}, steers: true}
		pm := New(zap.NewNop(), nil, &config.Config{})
		pm.portHolder = holder
		_, a := tcpPairForWatch(t)
		_, b := tcpPairForWatch(t)
		dial := func(c net.Conn) <-chan shownDial {
			ch := make(chan shownDial, 1)
			go func() {
				conn, shown, err := pm.dialApp(context.Background(), addr, c)
				ch <- shownDial{conn, shown, err}
			}()
			return ch
		}
		ra, rb := dial(a), dial(b)
		awaitWaiters(t, pm, addr, 2)
		ln := testnet.ListenShared(t, "tcp4", addr)
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				t.Cleanup(func() { _ = c.Close() })
			}
		}()
		for _, r := range []struct {
			name string
			ch   <-chan shownDial
			own  net.Conn
		}{{"a", ra, a}, {"b", rb, b}} {
			var got shownDial
			select {
			case got = <-r.ch:
			case <-time.After(30 * time.Second):
				t.Fatalf("round %d: call %s was not handed a connection", i, r.name)
			}
			if got.err != nil {
				t.Fatalf("round %d: call %s: %v", i, r.name, got.err)
			}
			_ = got.conn.Close()
			if own := realCaller(r.own); got.shown.IsValid() && got.shown != own {
				t.Fatalf("round %d: call %s was handed a connection that showed the app %v; its own client is %v", i, r.name, got.shown, own)
			}
		}
	}
}

// A call (a) leaves its wait while the poll's dial for it is in flight, and
// that dial named a's client to the app. Another call (b) still waits. The
// connection shows the app a's client, so it must not go to b: b's app would
// see the wrong client, and b's test case would record it. b dials its own
// connection, which shows its own client, and the poll closes a's.
func TestANamedConnectionWhoseCallLeftIsNotHandedToAnotherCall(t *testing.T) {
	addr := sharedAppAddr(t)
	holder := &fakePortHolder{moved: map[uint16]uint16{}, steers: true}
	pm := New(zap.NewNop(), nil, &config.Config{})
	pm.portHolder = holder
	inDial, release := make(chan struct{}), make(chan struct{})
	var dials atomic.Int32
	pm.pollControl = func(string, string, syscall.RawConn) error {
		if dials.Add(1) == 1 {
			close(inDial)
			<-release
		}
		return nil
	}
	_, a := tcpPairForWatch(t)
	_, b := tcpPairForWatch(t)
	dial := func(ctx context.Context, c net.Conn) <-chan shownDial {
		ch := make(chan shownDial, 1)
		go func() {
			conn, shown, err := pm.dialApp(ctx, addr, c)
			ch <- shownDial{conn, shown, err}
		}()
		return ch
	}
	aCtx, aLeaves := context.WithCancel(context.Background())
	defer aLeaves()
	ra := dial(aCtx, a)
	select {
	case <-inDial:
	case <-time.After(30 * time.Second):
		t.Fatal("the poll did not dial the app for the waiting call")
	}
	holder.mu.Lock()
	named := append([]netip.AddrPort(nil), holder.callers...)
	holder.mu.Unlock()
	if len(named) == 0 || named[len(named)-1] != realCaller(a) {
		close(release)
		t.Fatalf("the poll's dial named %v, want a's client %v last", named, realCaller(a))
	}
	rb := dial(context.Background(), b)
	awaitWaiters(t, pm, addr, 2)
	ln := testnet.ListenShared(t, "tcp4", addr)
	accepted := make(chan net.Conn, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close() })
			accepted <- c
		}
	}()
	aLeaves()
	awaitWaiters(t, pm, addr, 1)
	close(release)

	var gotA, gotB shownDial
	for _, r := range []struct {
		name string
		ch   <-chan shownDial
		got  *shownDial
	}{{"a", ra, &gotA}, {"b", rb, &gotB}} {
		select {
		case *r.got = <-r.ch:
		case <-time.After(30 * time.Second):
			t.Fatalf("call %s did not return", r.name)
		}
		if r.got.conn != nil {
			defer func() { _ = r.got.conn.Close() }()
		}
	}
	if gotA.err == nil {
		t.Fatalf("call a, which left its wait, returned a connection (shown %v)", gotA.shown)
	}
	if gotB.err != nil {
		t.Fatalf("call b: %v", gotB.err)
	}
	if gotB.shown != realCaller(b) {
		t.Fatalf("call b was handed a connection that showed the app %v; its own client is %v", gotB.shown, realCaller(b))
	}
	// The app's first connection is the poll's, named for a: the poll closes
	// it, so the app reads its end.
	var first net.Conn
	select {
	case first = <-accepted:
	case <-time.After(10 * time.Second):
		t.Fatal("the app saw no connection")
	}
	_ = first.SetReadDeadline(time.Now().Add(10 * time.Second))
	if n, err := first.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("the connection named for a, whose call left, was not closed: read %d bytes, %v", n, err)
	}
}

// When the app's connection ends before it answers, the call is sent again
// on a new connection (the redial), whose dial names the caller again. The
// call is recorded with the caller the new connection showed the app: here
// the redial could not write it (the map full), so the app saw keploy's
// address and the call keeps no client, though the first connection had
// shown the app the client.
func TestARedialedCallKeepsOnlyTheCallerItsNewConnectionShowed(t *testing.T) {
	stubIngressPaused(t, func() bool { return false })
	captured := make(chan string, 1)
	stubCaptureHook(t, func(ctx context.Context, _ *zap.Logger, _ chan *models.TestCase,
		req *http.Request, resp *http.Response, _ time.Time, _ time.Time,
		_ models.IncomingOptions, _ bool, _ bool, _ uint16) {
		if req.URL.Path == "/hello" && resp.StatusCode == http.StatusOK {
			captured <- hooksUtils.ClientAddrFromContext(ctx)
		}
	})
	app := loopbackListener(t)
	go func() {
		// The first connection reads the request's head and ends with no
		// answer; the second answers.
		first, err := app.Accept()
		if err != nil {
			return
		}
		br := bufio.NewReader(first)
		for {
			if line, err := br.ReadString('\n'); err != nil || line == "\r\n" {
				break
			}
		}
		_ = first.Close()
		second, err := app.Accept()
		if err != nil {
			return
		}
		defer func() { _ = second.Close() }()
		if _, err := http.ReadRequest(bufio.NewReader(second)); err == nil {
			_, _ = io.WriteString(second, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
		}
	}()
	port := portOf(t, app.Addr().String())
	park := parkListener{Listener: loopbackListener(t), orig: int(port), ip: net.IPv4(127, 0, 0, 1)}
	holder := &fakePortHolder{park: park, moved: map[uint16]uint16{}, held: true, steers: true, callerFailsAfter: 1}
	pm := &IngressProxyManager{logger: zap.NewNop(), tcChan: make(chan *models.TestCase, 4), samplingSem: make(chan struct{}, 1), portHolder: holder}
	t.Cleanup(pm.captures.Wait)
	ctx, cancel := context.WithCancel(syncMock.NewContext(context.Background(), syncMock.New(zap.NewNop())))
	defer cancel()
	go pm.serveParkedConnections(ctx, park)

	c, err := net.Dial("tcp4", park.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	client := c.LocalAddr().(*net.TCPAddr).AddrPort()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := io.WriteString(c, "GET /hello HTTP/1.1\r\nHost: app\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("the redialed call got no answer: %v", err)
	}
	_ = resp.Body.Close()
	select {
	case got := <-captured:
		if got != "" {
			t.Fatalf("the redialed call keeps client %q, but its new connection showed the app no caller", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the redialed call was not recorded")
	}
	holder.mu.Lock()
	defer holder.mu.Unlock()
	if len(holder.callers) != 2 || holder.callers[0] != client || holder.callers[1] != client {
		t.Fatalf("NameCaller was given %v, want the call's client %v twice: the first dial and the redial", holder.callers, client)
	}
}
