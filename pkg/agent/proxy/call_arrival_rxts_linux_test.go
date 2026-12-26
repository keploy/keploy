//go:build linux

package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sys/unix"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils/bindaddr"
)

func waitSendQueueEmpty(t *testing.T, c net.Conn) {
	t.Helper()
	sc, ok := c.(syscall.Conn)
	if !ok {
		return
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var (
			n    int
			ierr error
		)
		if err := rc.Control(func(fd uintptr) {
			n, ierr = unix.IoctlGetInt(int(fd), unix.SIOCOUTQ)
		}); err != nil || ierr != nil || n == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

func listenerHasSO_TIMESTAMPNS(t *testing.T, ln net.Listener) bool {
	t.Helper()
	listeners := []net.Listener{ln}
	if ml, ok := ln.(*bindaddr.MultiListener); ok {
		listeners = ml.Listeners()
	}
	for _, l := range listeners {
		tl, ok := l.(*net.TCPListener)
		if !ok {
			continue
		}
		rc, err := tl.SyscallConn()
		if err != nil {
			t.Fatalf("listener SyscallConn: %v", err)
		}
		var val int
		var gerr error
		if err := rc.Control(func(fd uintptr) {
			val, gerr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_TIMESTAMPNS)
		}); err != nil || gerr != nil {
			t.Fatalf("GetsockoptInt(SO_TIMESTAMPNS): err=%v gerr=%v", err, gerr)
		}
		if val != 0 {
			return true
		}
	}
	return false
}

func TestKernelRxTimestampArrival(t *testing.T) {
	t.Run("dial-all then write-all fanout keeps kernel rx time before respAt even when Read wakes late", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer func() { _ = ln.Close() }()
		enableListenerRxTimestamps(ln)

		const fanout = 16
		var inf inflight
		type serverSide struct {
			conn    net.Conn
			tracker *arrivalTracker
		}
		accepted := make(chan serverSide, fanout)
		go func() {
			for i := 0; i < fanout; i++ {
				raw, aerr := ln.Accept()
				if aerr != nil {
					return
				}
				tc := inf.track(raw)
				a := &arrivalTracker{acceptAt: time.Now(), acceptTest: "get-fanout-1"}
				accepted <- serverSide{conn: newArrivalConn(tc, a), tracker: a}
			}
		}()

		conns := make([]net.Conn, 0, fanout)
		for i := 0; i < fanout; i++ {
			c, derr := net.Dial("tcp", ln.Addr().String())
			if derr != nil {
				t.Fatalf("dial %d: %v", i, derr)
			}
			conns = append(conns, c)
		}
		defer func() {
			for _, c := range conns {
				_ = c.Close()
			}
		}()

		servers := make([]serverSide, 0, fanout)
		for i := 0; i < fanout; i++ {
			servers = append(servers, <-accepted)
		}
		defer func() {
			for _, s := range servers {
				_ = s.conn.Close()
			}
		}()

		readGate := make(chan struct{})
		readDone := make(chan int, fanout)
		for i := 0; i < fanout/2; i++ {
			_ = servers[i].conn.SetReadDeadline(time.Now().Add(2 * time.Millisecond))
			var tmp [1]byte
			_, _ = servers[i].conn.Read(tmp[:])
			_ = servers[i].conn.SetReadDeadline(time.Time{})
		}

		for i, c := range conns {
			if _, werr := fmt.Fprintf(c, "GET /fanout/%d HTTP/1.1\r\nHost: localhost:8096\r\n\r\n", i); werr != nil {
				t.Fatalf("write %d: %v", i, werr)
			}
			waitSendQueueEmpty(t, c)
		}
		respAt := time.Now()

		time.Sleep(25 * time.Millisecond)
		close(readGate)
		for i, s := range servers {
			go func(idx int, s serverSide) {
				<-readGate
				buf := make([]byte, 256)
				n, rerr := s.conn.Read(buf)
				if rerr != nil || n == 0 {
					t.Errorf("server[%d].Read: n=%d err=%v", idx, n, rerr)
				}
				readDone <- idx
			}(i, s)
		}
		for i := 0; i < fanout; i++ {
			<-readDone
		}

		for i, s := range servers {
			at, fromKernel := s.tracker.takeCallAt("get-fanout-1")
			if at.IsZero() {
				t.Fatalf("server[%d]: zero takeCallAt", i)
			}
			if !fromKernel {
				t.Errorf("server[%d]: fromKernel=false, want true", i)
			}
			if at.After(respAt) {
				t.Errorf("server[%d] (firstBytesWaiting=%v): takeCallAt=%v AFTER respAt=%v (delta=%v)",
					i, s.tracker.firstBytesWaiting, at, respAt, at.Sub(respAt))
			}
		}
	})

	t.Run("unaccepted backlog connection written before respAt keeps kernel rx time before respAt", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer func() { _ = ln.Close() }()
		enableListenerRxTimestamps(ln)

		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer func() { _ = c.Close() }()
		if _, err := io.WriteString(c, "GET /fanout/backlog HTTP/1.1\r\nHost: localhost:8096\r\n\r\n"); err != nil {
			t.Fatalf("write: %v", err)
		}
		waitSendQueueEmpty(t, c)
		respAt := time.Now()

		time.Sleep(25 * time.Millisecond)
		raw, err := ln.Accept()
		if err != nil {
			t.Fatalf("accept: %v", err)
		}
		defer func() { _ = raw.Close() }()

		var inf inflight
		tc := inf.track(raw)
		a := &arrivalTracker{acceptAt: time.Now(), acceptTest: "get-fanout-1"}
		ac := newArrivalConn(tc, a)

		buf := make([]byte, 256)
		if n, rerr := ac.Read(buf); rerr != nil || n == 0 {
			t.Fatalf("Read: n=%d err=%v", n, rerr)
		}
		at, fromKernel := a.takeCallAt("get-fanout-1")
		if !fromKernel || at.IsZero() || at.After(respAt) {
			t.Fatalf("backlog call: fromKernel=%v at=%v, want fromKernel=true <= respAt=%v (acceptAt=%v)", fromKernel, at, respAt, a.acceptAt)
		}
	})

	t.Run("keep-alive second request written before respAt keeps kernel rx time before respAt", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer func() { _ = ln.Close() }()
		enableListenerRxTimestamps(ln)

		accepted := make(chan net.Conn, 1)
		go func() {
			raw, aerr := ln.Accept()
			if aerr == nil {
				accepted <- raw
			}
		}()
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer func() { _ = c.Close() }()
		raw := <-accepted
		defer func() { _ = raw.Close() }()

		var inf inflight
		tc := inf.track(raw)
		a := &arrivalTracker{acceptAt: time.Now(), acceptTest: "test-1"}
		ac := newArrivalConn(tc, a)

		if _, err := io.WriteString(c, "GET /req1 HTTP/1.1\r\n\r\n"); err != nil {
			t.Fatalf("write req1: %v", err)
		}
		buf := make([]byte, 256)
		if _, err := ac.Read(buf); err != nil {
			t.Fatalf("read req1: %v", err)
		}
		if _, err := io.WriteString(ac, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"); err != nil {
			t.Fatalf("write resp1: %v", err)
		}
		_, _ = c.Read(buf)

		if _, err := io.WriteString(c, "GET /req2 HTTP/1.1\r\n\r\n"); err != nil {
			t.Fatalf("write req2: %v", err)
		}
		waitSendQueueEmpty(t, c)
		respAt := time.Now()
		time.Sleep(25 * time.Millisecond)

		if _, err := ac.Read(buf); err != nil {
			t.Fatalf("read req2: %v", err)
		}
		at, fromKernel := a.takeCallAt("test-1")
		if !fromKernel || at.IsZero() || at.After(respAt) {
			t.Fatalf("keep-alive req2: fromKernel=%v at=%v, want fromKernel=true <= respAt=%v", fromKernel, at, respAt)
		}
	})

	t.Run("post-response write on idle pooled conn carries kernel time after respAt", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer func() { _ = ln.Close() }()
		enableListenerRxTimestamps(ln)

		accepted := make(chan net.Conn, 1)
		go func() {
			raw, aerr := ln.Accept()
			if aerr == nil {
				accepted <- raw
			}
		}()
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer func() { _ = c.Close() }()
		raw := <-accepted
		defer func() { _ = raw.Close() }()

		var inf inflight
		tc := inf.track(raw)
		a := &arrivalTracker{acceptAt: time.Now(), acceptTest: "test-1"}
		ac := newArrivalConn(tc, a)

		done := make(chan error, 1)
		go func() {
			buf := make([]byte, 256)
			_, rerr := ac.Read(buf)
			done <- rerr
		}()
		time.Sleep(5 * time.Millisecond)
		respAt := time.Now()
		time.Sleep(10 * time.Millisecond)

		if _, err := io.WriteString(c, "POST /audit HTTP/1.1\r\n\r\n"); err != nil {
			t.Fatalf("write post-response: %v", err)
		}
		if err := <-done; err != nil {
			t.Fatalf("Read: %v", err)
		}
		at, fromKernel := a.takeCallAt("test-1")
		if !fromKernel || at.IsZero() || !at.After(respAt) {
			t.Fatalf("post-response write: fromKernel=%v at=%v, want fromKernel=true > respAt=%v", fromKernel, at, respAt)
		}
	})

	t.Run("no kernel time on TLS, wrapped net.Pipe, or unset SO_TIMESTAMPNS leaves KernelArrivalAt=false", func(t *testing.T) {
		// 1. Wrapped non-TCP connection (net.Pipe): no kernel timestamp.
		clientPipe, serverPipe := net.Pipe()
		defer func() { _ = clientPipe.Close(); _ = serverPipe.Close() }()
		aPipe := &arrivalTracker{}
		acPipe := newArrivalConn(serverPipe, aPipe)
		go func() { _, _ = io.WriteString(clientPipe, "GET /pipe HTTP/1.1\r\n\r\n") }()
		buf := make([]byte, 64)
		if _, err := acPipe.Read(buf); err != nil {
			t.Fatalf("pipe Read: %v", err)
		}
		if _, fromKernel := aPipe.takeCallAt("test-1"); fromKernel {
			t.Fatalf("net.Pipe connection: fromKernel=true, want false")
		}

		// 2. Socket where SO_TIMESTAMPNS is unset (clause e): no error, fromKernel=false.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer func() { _ = ln.Close() }()
		accepted := make(chan net.Conn, 1)
		go func() {
			raw, aerr := ln.Accept()
			if aerr == nil {
				accepted <- raw
			}
		}()
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer func() { _ = c.Close() }()
		raw := <-accepted
		defer func() { _ = raw.Close() }()
		// Force SO_TIMESTAMPNS=0 to simulate an environment where setsockopt is unavailable.
		if rc := rxRawConnOf(raw); rc != nil {
			_ = rc.Control(func(fd uintptr) {
				_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_TIMESTAMPNS, 0)
			})
		}
		if _, err := io.WriteString(c, "GET /noopt HTTP/1.1\r\n\r\n"); err != nil {
			t.Fatalf("write noopt: %v", err)
		}
		waitSendQueueEmpty(t, c)
		var inf inflight
		tc := inf.track(raw)
		aNoOpt := &arrivalTracker{}
		// Attach tracker without re-enabling SO_TIMESTAMPNS.
		tc.attachRxTracker(aNoOpt)
		acNoOpt := &arrivalConn{Conn: tc, a: aNoOpt, tracked: tc}
		n, rerr := acNoOpt.Read(buf)
		if rerr != nil || n == 0 {
			t.Fatalf("no-opt Read: n=%d err=%v", n, rerr)
		}
		if _, fromKernel := aNoOpt.takeCallAt("test-1"); fromKernel {
			t.Fatalf("SO_TIMESTAMPNS=0 socket: fromKernel=true, want false")
		}

		// 3. TLS connection through Proxy.Serve: KernelArrivalAt=false (clause b).
		parser := &arrivalScriptParser{
			handler: func(ctx context.Context, src net.Conn, mockDb integrations.MockMemDb) error {
				br := bufio.NewReader(src)
				line, rerr := br.ReadString('\n')
				if rerr != nil {
					return rerr
				}
				reportLineMiss(ctx, mockDb, strings.TrimSpace(line))
				return nil
			},
		}
		p, mm, addr := startArrivalTestProxy(t, parser, integrations.HTTP)
		mm.ServeExactTest("test-tls", nil)
		p.BeginTestErrorCapture()

		tlsRaw, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("dial tls: %v", err)
		}
		defer func() { _ = tlsRaw.Close() }()
		tlsClient := tls.Client(tlsRaw, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // local test proxy CA
		if err := tlsClient.Handshake(); err != nil {
			t.Fatalf("tls handshake: %v", err)
		}
		if _, err := io.WriteString(tlsClient, "GET /tls-call\n"); err != nil {
			t.Fatalf("write tls: %v", err)
		}
		_ = tlsClient.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _ = tlsClient.Read(make([]byte, 1))

		got, err := p.GetMockErrors(models.WithTestEndRead(context.Background(), "test-tls"))
		if err != nil {
			t.Fatalf("GetMockErrors: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("got %d misses, want 1", len(got))
		}
		if got[0].KernelArrivalAt {
			t.Fatalf("TLS call has KernelArrivalAt=true, want false (no kernel time on TLS -> stays in test)")
		}
	})

	t.Run("SO_TIMESTAMPNS enabled only in MODE_TEST and never in MODE_RECORD", func(t *testing.T) {
		prevSkip := SkipNsswitchForTest
		SkipNsswitchForTest = true
		t.Cleanup(func() { SkipNsswitchForTest = prevSkip })

		parser := &arrivalScriptParser{}
		cfg := config.New()
		cfg.Agent.Mode = models.MODE_RECORD
		cfg.ProxyPort = 0
		dst := &agent.NetworkAddress{Version: 4, IPv4Addr: 0x7f000001, Port: 8096}
		p := New(zap.NewNop(), arrivalTestDestInfo{dest: dst}, cfg)
		p.Integrations = map[integrations.IntegrationType]integrations.Integrations{integrations.HTTP: parser}
		p.integrationsPriority = []ParserPriority{{Priority: 1, ParserType: integrations.HTTP}}
		if err := p.Record(context.Background(), make(chan *models.Mock, 4), models.OutgoingOptions{DisableMysqlAutoDetect: true}); err != nil {
			t.Fatalf("p.Record: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		ready := make(chan error, 1)
		done := make(chan error, 1)
		go func() { done <- p.Serve(ctx, ready) }()
		if err := <-ready; err != nil {
			cancel()
			t.Fatalf("p.Serve ready: %v", err)
		}
		t.Cleanup(func() {
			cancel()
			<-done
		})

		if listenerHasSO_TIMESTAMPNS(t, p.Listener) {
			t.Fatalf("MODE_RECORD proxy listener has SO_TIMESTAMPNS enabled; want disabled on recording side")
		}

		// Transitioning to MODE_TEST via p.Mock enables SO_TIMESTAMPNS on the listener.
		if err := p.Mock(context.Background(), models.OutgoingOptions{DisableMysqlAutoDetect: true, Mocking: true}); err != nil {
			t.Fatalf("p.Mock: %v", err)
		}
		if !listenerHasSO_TIMESTAMPNS(t, p.Listener) {
			t.Fatalf("MODE_TEST proxy listener does not have SO_TIMESTAMPNS enabled after p.Mock")
		}
		// Transitioning back to MODE_RECORD via p.Record clears SO_TIMESTAMPNS.
		if err := p.Record(context.Background(), make(chan *models.Mock, 4), models.OutgoingOptions{DisableMysqlAutoDetect: true}); err != nil {
			t.Fatalf("second p.Record: %v", err)
		}
		if listenerHasSO_TIMESTAMPNS(t, p.Listener) {
			t.Fatalf("MODE_RECORD proxy listener still has SO_TIMESTAMPNS enabled after returning from p.Mock")
		}
	})

	t.Run("plaintext Proxy.Serve stamps KernelArrivalAt=true even without parser ArrivalAt and keeps earlier mark", func(t *testing.T) {
		earlierMark := time.Now().Add(-50 * time.Millisecond)
		parser := &arrivalScriptParser{
			handler: func(ctx context.Context, src net.Conn, mockDb integrations.MockMemDb) error {
				br := bufio.NewReader(src)
				line, rerr := br.ReadString('\n')
				if rerr != nil {
					return rerr
				}
				trimmed := strings.TrimSpace(line)
				switch trimmed {
				case "GET /plain-unmarked":
					// Simulate a non-exact / unmarked parser report (ArrivalAt=false):
					// sendMockNotFoundErrorFrom must still stamp the kernel rx time.
					rep := &models.MockMismatchReport{
						Protocol:      "HTTP",
						ActualSummary: trimmed,
						Destination:   "127.0.0.1:8096",
					}
					models.ReportMockMismatch(ctx, models.NewMockMismatchError(models.ErrNoMockMatched, rep))
				case "GET /earlier-mark":
					// Simulate a parser that marked the call strictly BEFORE the
					// kernel rx bytes (e.g. a connection marked at dial/greeting):
					// sendMockNotFoundErrorFrom must keep the earlier mark and
					// leave KernelArrivalAt=false.
					rep := &models.MockMismatchReport{
						At:            earlierMark,
						ArrivalAt:     true,
						Protocol:      "HTTP",
						ActualSummary: trimmed,
						Destination:   "127.0.0.1:8096",
					}
					models.ReportMockMismatch(ctx, models.NewMockMismatchError(models.ErrNoMockMatched, rep))
				default:
					reportLineMiss(ctx, mockDb, trimmed)
				}
				return nil
			},
		}
		p, mm, addr := startArrivalTestProxy(t, parser, integrations.HTTP)
		mm.ServeExactTest("test-plain", nil)
		p.BeginTestErrorCapture()

		sendOne := func(req string) {
			c, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatalf("dial %s: %v", req, err)
			}
			defer func() { _ = c.Close() }()
			if _, err := io.WriteString(c, req+"\n"); err != nil {
				t.Fatalf("write %s: %v", req, err)
			}
			_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, _ = c.Read(make([]byte, 1))
		}

		sendOne("GET /plain-marked")
		sendOne("GET /plain-unmarked")
		sendOne("GET /earlier-mark")

		got, err := p.GetMockErrors(models.WithTestEndRead(context.Background(), "test-plain"))
		if err != nil {
			t.Fatalf("GetMockErrors: %v", err)
		}
		if len(got) != 3 {
			t.Fatalf("got %d misses, want 3: %+v", len(got), got)
		}
		byReq := make(map[string]models.UnmatchedCall, 3)
		for _, c := range got {
			byReq[c.ActualSummary] = c
		}
		for _, path := range []string{"GET /plain-marked", "GET /plain-unmarked"} {
			c, ok := byReq[path]
			if !ok {
				t.Fatalf("missing %s in %+v", path, got)
			}
			if !c.ArrivalAt || !c.KernelArrivalAt || c.At.IsZero() {
				t.Fatalf("%s: ArrivalAt=%v KernelArrivalAt=%v At=%v, want true/true/non-zero", path, c.ArrivalAt, c.KernelArrivalAt, c.At)
			}
		}
		em, ok := byReq["GET /earlier-mark"]
		if !ok {
			t.Fatalf("missing GET /earlier-mark in %+v", got)
		}
		if !em.ArrivalAt || em.KernelArrivalAt || !em.At.Equal(earlierMark) {
			t.Fatalf("GET /earlier-mark: ArrivalAt=%v KernelArrivalAt=%v At=%v, want true/false/%v", em.ArrivalAt, em.KernelArrivalAt, em.At, earlierMark)
		}
	})

	t.Run("first bytes read via Recvmsg reach parser unchanged for 1B, 64KiB, and closed conn", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer func() { _ = ln.Close() }()
		enableListenerRxTimestamps(ln)

		payload64K := make([]byte, 64*1024)
		for i := range payload64K {
			payload64K[i] = byte((i*31 + 7) & 0xff)
		}
		cases := []struct {
			name    string
			payload []byte
		}{
			{name: "1-byte", payload: []byte{'Z'}},
			{name: "64-KiB", payload: payload64K},
			{name: "closed-empty", payload: nil},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				accepted := make(chan net.Conn, 1)
				go func() {
					raw, aerr := ln.Accept()
					if aerr == nil {
						accepted <- raw
					}
				}()
				c, err := net.Dial("tcp", ln.Addr().String())
				if err != nil {
					t.Fatalf("dial: %v", err)
				}
				raw := <-accepted
				defer func() { _ = raw.Close() }()

				var inf inflight
				var pairRead atomic.Uint64
				tr := inf.track(raw)
				tr.pairRead = &pairRead
				a := &arrivalTracker{}
				ac := newArrivalConn(tr, a)

				go func() {
					if len(tc.payload) > 0 {
						_, _ = c.Write(tc.payload)
					}
					_ = c.Close()
				}()

				got, err := io.ReadAll(ac)
				if err != nil {
					t.Fatalf("io.ReadAll: %v", err)
				}
				if !bytes.Equal(got, tc.payload) {
					t.Fatalf("payload mismatch: got %d bytes, want %d bytes", len(got), len(tc.payload))
				}
				if tr.delivered.Load() != uint64(len(tc.payload)) {
					t.Fatalf("delivered = %d, want %d", tr.delivered.Load(), len(tc.payload))
				}
				if pairRead.Load() != uint64(len(tc.payload)) {
					t.Fatalf("pairRead = %d, want %d", pairRead.Load(), len(tc.payload))
				}
				if len(tc.payload) > 0 {
					if _, fromKernel := a.takeCallAt("test-1"); !fromKernel {
						t.Fatalf("expected fromKernel=true for %s payload", tc.name)
					}
				}
			})
		}

		// Also verify deadline timeout preserves net.Error Timeout()==true.
		accepted := make(chan net.Conn, 1)
		go func() {
			raw, aerr := ln.Accept()
			if aerr == nil {
				accepted <- raw
			}
		}()
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatalf("dial timeout: %v", err)
		}
		defer func() { _ = c.Close() }()
		raw := <-accepted
		defer func() { _ = raw.Close() }()
		var inf inflight
		ac := newArrivalConn(inf.track(raw), &arrivalTracker{})
		_ = ac.SetReadDeadline(time.Now().Add(15 * time.Millisecond))
		_, derr := ac.Read(make([]byte, 32))
		var ne net.Error
		if !errors.As(derr, &ne) || !ne.Timeout() {
			t.Fatalf("deadline err = %v, want net.Error Timeout()=true", derr)
		}
	})
}
