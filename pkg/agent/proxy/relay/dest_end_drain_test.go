package relay

import (
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
)

// The destination closing an idle keepalive connection is the shape of issue
// #4173: an AWS ALB (or any HTTP server) sends FIN at its idle timeout while
// the application's pooled client has nothing outstanding. The relay read the
// destination's end and forwarded the FIN, but the client's forwarder stayed
// parked in Read, so Run waited for the application's own read_timeout (60s for
// botocore) before the connection was let go.
//
// These tests use real TCP pairs, not net.Pipe: a pipe has no FIN, so a
// half-close on it fails and the relay tears down at once, which hides exactly
// the path under test (the earlier regression test in relay_test.go ran into
// this and passed for the wrong reason).

// awaitTheFIN reads the destination's FIN at the client, bounded.
func awaitTheFIN(t *testing.T, c net.Conn) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	defer func() { _ = c.SetReadDeadline(time.Time{}) }()
	if n, err := c.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("the client read %d byte(s), %v, want the destination's FIN", n, err)
	}
}

// TestTheRelayEndsPromptlyWhenTheDestinationFINsWhileTheClientIsIdle is the
// regression guard for #4173's tail: with the client idle and the destination
// half-closed, Run must return in the drain window, not after the whole
// HalfCloseGrace (a minute here, 10s by default), let alone the application's
// read timeout.
func TestTheRelayEndsPromptlyWhenTheDestinationFINsWhileTheClientIsIdle(t *testing.T) {
	for _, row := range []struct {
		name string
		end  func(net.Conn) error
	}{
		{"the destination half-closes (FIN)", func(c net.Conn) error { return c.(*net.TCPConn).CloseWrite() }},
		{"the destination closes", func(c net.Conn) error { return c.Close() }},
	} {
		t.Run(row.name, func(t *testing.T) {
			h := newHalfCloseHarness(t, Config{HalfCloseGrace: time.Minute})

			if err := row.end(h.destSvc); err != nil {
				t.Fatalf("end the destination: %v", err)
			}
			// The client is told the destination will send nothing more...
			awaitTheFIN(t, h.clientApp)

			// ...and, idle, it is let go promptly: the client's forwarder
			// drains and ends instead of parking in Read until the client
			// itself gives up.
			start := time.Now()
			select {
			case <-h.done:
			case <-time.After(2 * time.Second):
				t.Fatalf("the relay did not end within 2s of the destination's end with the client idle "+
					"(took >%v; it waited for HalfCloseGrace or the application's read timeout, issue #4173)", time.Since(start))
			}
		})
	}
}

// TestARequestTheClientSendsAfterTheDestinationsFINIsStillCaptured is the other
// half of the fix: ending the client's direction promptly must not cut off a
// request the client is still sending. It drains while the client is sending,
// so a request written after the FIN reaches the destination and the parser.
func TestARequestTheClientSendsAfterTheDestinationsFINIsStillCaptured(t *testing.T) {
	// Wide enough that the test is about the drain, not its bound: the
	// client's write below is not racing the window.
	h := newHalfCloseHarness(t, Config{destEndDrain: 5 * time.Second})

	req1 := []byte("GET /one HTTP/1.1\r\nHost: upstream\r\n\r\n")
	if _, err := h.clientApp.Write(req1); err != nil {
		t.Fatalf("write the first request: %v", err)
	}
	readN(t, h.destSvc, len(req1))

	// The destination answers nothing more, but keeps its read side open
	// (a server that half-closes once it has answered).
	if err := h.destSvc.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatalf("half-close the destination: %v", err)
	}
	awaitTheFIN(t, h.clientApp)

	// The client ignores the FIN and sends the next request on the same
	// connection. The destination still reads, so the relay forwards it.
	req2 := []byte("GET /two HTTP/1.1\r\nHost: upstream\r\n\r\n")
	if _, err := h.clientApp.Write(req2); err != nil {
		t.Fatalf("write the second request: %v", err)
	}
	readN(t, h.destSvc, len(req2))

	// Both requests reached the parser's client stream: none was lost as
	// the client's forwarder drained.
	want := len(req1) + len(req2)
	got := 0
	for got < want {
		c, err := h.r.ClientStream().ReadChunk()
		if err != nil {
			t.Fatalf("read the client stream after %d of %d bytes: %v", got, want, err)
		}
		if c.Dir != fakeconn.FromClient {
			t.Fatalf("the client stream gave a %v chunk", c.Dir)
		}
		got += len(c.Bytes)
	}

	_ = h.clientApp.Close()
	_ = h.destSvc.Close()
	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the relay did not end after both peers closed")
	}
}
