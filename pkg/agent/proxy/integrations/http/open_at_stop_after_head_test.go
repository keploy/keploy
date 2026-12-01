//go:build linux

package http

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// A long-poll (a config watch) whose upstream sends the answer's head at once
// and holds the body until something changes is still held when the
// recording stops. Through the relay on real
// sockets, both ways a recording stops: keploy record stops the application
// (its close ends the stream), and the k8s auto-record stop leaves both
// sockets open (NoteStop wakes the read). Each records one mock, a timeout
// open at the stop after the head with the bytes the upstream sent, which
// replay sends before it holds the call. Before, the call was left out and its
// replay failed at once (a 502) where the upstream held it. An answer that had
// sent part of its body is not recorded so (TestRecordV2_AnAnswerThatSentPartOfItsBodyIsNotOpenAtStop).

const ahWatchReq = "GET /v1/buckets/app?watch=true HTTP/1.1\r\nHost: cfg.example\r\n\r\n"

type ahAnswer struct {
	name, head, body string
}

// ahAnswers are the heads a long-poll's upstream sends at once, with no byte
// of the body.
var ahAnswers = []ahAnswer{
	{"chunked", "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n", ""},
	{"a Content-Length", "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 20\r\n\r\n", ""},
}

// ahPartial are answers whose upstream had sent part of the body too.
var ahPartial = []ahAnswer{
	{"chunked, a first chunk sent", "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n", "5\r\n{\"v\":\r\n"},
	{"a Content-Length, part of the body sent", "HTTP/1.1 200 OK\r\nContent-Length: 20\r\n\r\n", "01234"},
}

// quietFor lowers openAtStopAfterHeadQuiet for the test.
func quietFor(t *testing.T, d time.Duration) {
	t.Helper()
	old := openAtStopAfterHeadQuiet
	openAtStopAfterHeadQuiet = d
	t.Cleanup(func() { openAtStopAfterHeadQuiet = old })
}

// wantOpenAfterHead checks m is the watch recorded open at the stop after a's
// head, with a's body bytes, and that replay sends those and holds the call
// until the application closes it.
func wantOpenAfterHead(t *testing.T, m *models.Mock, a ahAnswer) {
	t.Helper()
	wantFault(t, m, models.Fault{Kind: models.FaultTimeout, OpenAtStop: true, AfterHead: true, BodyBytes: int64(len(a.body))})
	if !isOpenAtStop(m) {
		t.Errorf("isOpenAtStop = false; want the mock matched as open at the stop")
	}
	if m.Spec.HTTPReq == nil || !strings.HasSuffix(m.Spec.HTTPReq.URL, "/v1/buckets/app?watch=true") {
		t.Fatalf("recorded request %+v; want the watch", m.Spec.HTTPReq)
	}
	if m.Spec.HTTPResp == nil || m.Spec.HTTPResp.StatusCode != 200 || m.Spec.HTTPResp.Body != a.body {
		t.Fatalf("recorded response %+v; want the 200's head and the body bytes sent (%q)", m.Spec.HTTPResp, a.body)
	}

	h := &HTTP{Logger: zap.NewNop()}
	app, served := loopback(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	returned := make(chan error, 1)
	go func() { _, err := h.EnactFault(ctx, served, m); returned <- err }()
	_ = app.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 4096)
	var got []byte
	for !strings.HasSuffix(string(got), "\r\n\r\n"+a.body) {
		n, err := app.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			t.Fatalf("the application read %q, then %v; want the head and %q", got, err, a.body)
		}
	}
	if !strings.HasPrefix(string(got), "HTTP/1.1 200 ") {
		t.Fatalf("the application read %q; want the recorded head first", got)
	}
	_ = app.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if n, err := app.Read(buf); n != 0 || err == io.EOF {
		t.Fatalf("the application read %q, %v after the head; want the call held, nothing more", buf[:n], err)
	}
	select {
	case err := <-returned:
		t.Fatalf("EnactFault returned (%v) while the application still waited; want the call held", err)
	default:
	}
	_ = app.Close()
	select {
	case err := <-returned:
		if err != nil {
			t.Fatalf("EnactFault = %v after the application closed", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the hold did not end within 10s of the application's close")
	}
}

// keploy record stops the application, whose close ends the stream. A
// chunked upstream (a Go server's long-poll handler) replies to the close: its
// request's context ends and it ends its body, which the closed application
// refuses (Session.EndedWhereClientStopped).
func TestRecordV2_OpenAtStopAfterHeadWhenTheStopClosesTheApp(t *testing.T) {
	for _, a := range ahAnswers {
		t.Run(a.name, func(t *testing.T) {
			quietFor(t, 50*time.Millisecond)
			c := newRelayedConn(t)
			c.start(t)
			write(t, c.app, c.src, ahWatchReq)
			relayed(t, c.dest, ahWatchReq)
			write(t, c.dest, c.dst, a.head+a.body)
			relayed(t, c.app, a.head+a.body)
			time.Sleep(200 * time.Millisecond)

			// keploy record's stop (Proxy.SetGracefulShutdown): the stop
			// begins and its instant is noted, then the application stops.
			c.stopBegun.Store(true)
			c.mgr.NoteStop(time.Now())
			_ = c.app.Close()
			if strings.Contains(a.head, "chunked") {
				awaitFIN(t, c.dest)
				_, _ = c.dest.Write([]byte("0\r\n\r\n"))
			}
			mocks := c.end(t)
			if len(mocks) != 1 {
				t.Fatalf("recorded %d mocks; want the watch once, open at the stop after its head", len(mocks))
			}
			wantOpenAfterHead(t, mocks[0], a)
		})
	}
}

// The k8s auto-record stop: both sockets stay open and NoteStop wakes the
// body's read. The watch is recorded at once; an answer that comes later is
// read for the connection's framing only (no second mock), and a request
// after it on the same connection is recorded as usual.
func TestRecordV2_OpenAtStopAfterHeadWhileSocketsStayOpen(t *testing.T) {
	const nextReq = "GET /v1/buckets/app HTTP/1.1\r\nHost: cfg.example\r\n\r\n"
	const nextResp = "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\nnext"
	rest := map[string]string{
		"chunked":          "2\r\n{}\r\n0\r\n\r\n",
		"a Content-Length": "01234567890123456789",
	}
	for _, a := range ahAnswers {
		t.Run(a.name, func(t *testing.T) {
			quietFor(t, 50*time.Millisecond)
			c := newRelayedConn(t)
			c.start(t)
			write(t, c.app, c.src, ahWatchReq)
			relayed(t, c.dest, ahWatchReq)
			write(t, c.dest, c.dst, a.head+a.body)
			relayed(t, c.app, a.head+a.body)
			time.Sleep(200 * time.Millisecond)

			c.mgr.NoteStop(time.Now())
			select {
			case m := <-c.mocks:
				wantOpenAfterHead(t, m, a)
			case <-time.After(5 * time.Second):
				t.Fatal("no mock within 5s of the stop; want the watch recorded open at the stop after its head while the sockets stay open")
			}

			write(t, c.dest, c.dst, rest[a.name])
			relayed(t, c.app, rest[a.name])
			time.Sleep(2 * time.Millisecond)
			write(t, c.app, c.src, nextReq)
			relayed(t, c.dest, nextReq)
			write(t, c.dest, c.dst, nextResp)
			relayed(t, c.app, nextResp)

			var sawNext bool
			for _, m := range c.end(t) {
				if m.Spec.HTTPReq != nil && strings.HasSuffix(m.Spec.HTTPReq.URL, "?watch=true") {
					t.Fatalf("a second mock of the watch (fault %v); want it recorded once, open at the stop", m.Spec.Fault)
				}
				if m.Spec.HTTPReq != nil && strings.HasSuffix(m.Spec.HTTPReq.URL, "/v1/buckets/app") {
					if m.Spec.Fault != nil || m.Spec.HTTPResp == nil || m.Spec.HTTPResp.Body != "next" {
						t.Fatalf("the request after the stop recorded %+v, fault %v; want its answer %q", m.Spec.HTTPResp, m.Spec.Fault, "next")
					}
					sawNext = true
				}
			}
			if !sawNext {
				t.Fatal("the request after the stop was not recorded; want the connection's framing kept")
			}
		})
	}
}

// An answer still arriving at the stop is not one its upstream holds: with the
// upstream's last bytes newer than openAtStopAfterHeadQuiet it is not recorded
// open at the stop, whichever way the recording stops.
func TestRecordV2_AnAnswerStillArrivingAtTheStopIsNotOpenAtStop(t *testing.T) {
	const head = "HTTP/1.1 200 OK\r\nContent-Length: 20\r\n\r\n"
	t.Run("the stop closes the app", func(t *testing.T) {
		c := newRelayedConn(t)
		c.start(t)
		write(t, c.app, c.src, ahWatchReq)
		relayed(t, c.dest, ahWatchReq)
		write(t, c.dest, c.dst, head+"01234")
		relayed(t, c.app, head+"01234")
		c.stopBegun.Store(true)
		c.mgr.NoteStop(time.Now())
		_ = c.app.Close()
		for _, m := range c.end(t) {
			if m.Spec.Fault != nil && m.Spec.Fault.OpenAtStop {
				t.Errorf("recorded %v; want no open-at-stop mock for an answer still arriving", m.Spec.Fault)
			}
		}
	})
	// The parser runs behind its capture: it reads the stream's end long
	// after the stop. The quiet is judged at the stop's instant, not when the
	// parser reads the end, so an answer still arriving at the stop is not
	// taken for one the upstream held.
	t.Run("the stop closes the app, the parser reads it late", func(t *testing.T) {
		quietFor(t, 100*time.Millisecond)
		c := newRelayedConn(t)
		c.startRelay(t)
		write(t, c.app, c.src, ahWatchReq)
		relayed(t, c.dest, ahWatchReq)
		write(t, c.dest, c.dst, head+"01234")
		relayed(t, c.app, head+"01234")
		c.stopBegun.Store(true)
		c.mgr.NoteStop(time.Now())
		_ = c.app.Close()
		time.Sleep(400 * time.Millisecond)
		c.startParser(t)
		for _, m := range c.end(t) {
			if m.Spec.Fault != nil && m.Spec.Fault.OpenAtStop {
				t.Errorf("recorded %v; want no open-at-stop mock: the answer was still arriving at the stop", m.Spec.Fault)
			}
		}
	})
	t.Run("the sockets stay open", func(t *testing.T) {
		c := newRelayedConn(t)
		c.start(t)
		write(t, c.app, c.src, ahWatchReq)
		relayed(t, c.dest, ahWatchReq)
		write(t, c.dest, c.dst, head+"01234")
		relayed(t, c.app, head+"01234")
		c.mgr.NoteStop(time.Now())
		select {
		case m := <-c.mocks:
			t.Fatalf("recorded %v at the stop; want the read to go on for an answer still arriving", m.Spec.Fault)
		case <-time.After(300 * time.Millisecond):
		}
		write(t, c.dest, c.dst, "567890123456789")
		relayed(t, c.app, "567890123456789")
		mocks := c.end(t)
		if len(mocks) != 1 || mocks[0].Spec.Fault != nil || mocks[0].Spec.HTTPResp == nil || mocks[0].Spec.HTTPResp.Body != "01234567890123456789" {
			t.Fatalf("recorded %d mocks (%+v); want the whole answer, no fault", len(mocks), mocks)
		}
	})
}

// A body its head does not frame ends only at the upstream's close, so a stop
// partway through it is not known to cut it: it is not recorded open at the
// stop.
func TestRecordV2_ACloseDelimitedBodyIsNotOpenAtStop(t *testing.T) {
	quietFor(t, 50*time.Millisecond)
	const head = "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\n\r\n"
	c := newRelayedConn(t)
	c.start(t)
	write(t, c.app, c.src, ahWatchReq)
	relayed(t, c.dest, ahWatchReq)
	write(t, c.dest, c.dst, head+"part")
	relayed(t, c.app, head+"part")
	time.Sleep(200 * time.Millisecond)
	c.stopBegun.Store(true)
	_ = c.app.Close()
	for _, m := range c.end(t) {
		if m.Spec.Fault != nil && m.Spec.Fault.OpenAtStop {
			t.Errorf("recorded %v; want a close-delimited body left as before", m.Spec.Fault)
		}
	}
}

func TestFault_OpenAtStopAfterHeadValidates(t *testing.T) {
	f := models.Fault{Kind: models.FaultTimeout, OpenAtStop: true, AfterHead: true, BodyBytes: 5}
	if err := f.Validate(); err != nil {
		t.Fatalf("Validate = %v; want a timeout open at the stop after the head accepted", err)
	}
	if got := f.String(); !strings.Contains(got, "open when the recording stopped") || !strings.Contains(got, "the head and 5 body bytes") {
		t.Errorf("String = %q; want it to say the call was open at the stop after the head and 5 body bytes", got)
	}
}

// The upstream closed partway through the answer before the stop: its end is
// the upstream's, not the stop's, though the stop is noted before the parser
// reads it. It stays the truncate it was, never open at the stop.
func TestRecordV2_AnUpstreamCloseBeforeTheStopIsNotOpenAtStop(t *testing.T) {
	quietFor(t, 50*time.Millisecond)
	const head = "HTTP/1.1 200 OK\r\nContent-Length: 20\r\n\r\n"
	c := newRelayedConn(t)
	c.startRelay(t)
	write(t, c.app, c.src, ahWatchReq)
	relayed(t, c.dest, ahWatchReq)
	write(t, c.dest, c.dst, head+"01234")
	relayed(t, c.app, head+"01234")
	time.Sleep(200 * time.Millisecond)
	_ = c.dest.Close()
	awaitPeerEnd(t, c, fakeconn.FromDest)
	c.stopBegun.Store(true)
	c.mgr.NoteStop(time.Now())
	c.startParser(t)
	mocks := c.end(t)
	if len(mocks) != 1 || mocks[0].Spec.Fault == nil || mocks[0].Spec.Fault.OpenAtStop || mocks[0].Spec.Fault.Kind != models.FaultTruncate {
		var f *models.Fault
		if len(mocks) == 1 {
			f = mocks[0].Spec.Fault
		}
		t.Fatalf("recorded %d mocks, fault %v; want the upstream's truncate, not open at the stop", len(mocks), f)
	}
}

// Under the default quiet (openAtStopAfterHeadQuiet), a watch re-armed a few
// seconds before the stop, its head sent and its body held since, is
// recorded open at the stop.
func TestRecordV2_AWatchReArmedShortlyBeforeTheStopIsOpenAtStop(t *testing.T) {
	if openAtStopAfterHeadQuiet > 2*time.Second {
		t.Fatalf("openAtStopAfterHeadQuiet = %s; want at most 2s, so a watch re-armed seconds before the stop is held", openAtStopAfterHeadQuiet)
	}
	a := ahAnswers[0]
	c := newRelayedConn(t)
	c.start(t)
	write(t, c.app, c.src, ahWatchReq)
	relayed(t, c.dest, ahWatchReq)
	write(t, c.dest, c.dst, a.head)
	relayed(t, c.app, a.head)
	time.Sleep(openAtStopAfterHeadQuiet + 500*time.Millisecond)
	c.mgr.NoteStop(time.Now())
	select {
	case m := <-c.mocks:
		wantOpenAfterHead(t, m, a)
	case <-time.After(5 * time.Second):
		t.Fatal("no mock within 5s of the stop; want the re-armed watch recorded open at the stop")
	}
	_ = c.end(t)
}

// An answer whose upstream had sent part of its body before it went quiet (an
// event stream between events, a stalled download) is not recorded open at
// the stop, whichever way the recording stops: an open-at-stop mock is never
// spent, and would serve those bytes again to every later call that falls
// back to it.
func TestRecordV2_AnAnswerThatSentPartOfItsBodyIsNotOpenAtStop(t *testing.T) {
	for _, a := range ahPartial {
		t.Run(a.name+", the stop closes the app", func(t *testing.T) {
			quietFor(t, 50*time.Millisecond)
			c := newRelayedConn(t)
			c.start(t)
			write(t, c.app, c.src, ahWatchReq)
			relayed(t, c.dest, ahWatchReq)
			write(t, c.dest, c.dst, a.head+a.body)
			relayed(t, c.app, a.head+a.body)
			time.Sleep(200 * time.Millisecond)
			c.stopBegun.Store(true)
			c.mgr.NoteStop(time.Now())
			_ = c.app.Close()
			for _, m := range c.end(t) {
				if m.Spec.Fault != nil && m.Spec.Fault.OpenAtStop {
					t.Errorf("recorded %v; want no open-at-stop mock for an answer that sent part of its body", m.Spec.Fault)
				}
			}
		})
		t.Run(a.name+", the sockets stay open", func(t *testing.T) {
			quietFor(t, 50*time.Millisecond)
			c := newRelayedConn(t)
			c.start(t)
			write(t, c.app, c.src, ahWatchReq)
			relayed(t, c.dest, ahWatchReq)
			write(t, c.dest, c.dst, a.head+a.body)
			relayed(t, c.app, a.head+a.body)
			time.Sleep(200 * time.Millisecond)
			c.mgr.NoteStop(time.Now())
			select {
			case m := <-c.mocks:
				t.Fatalf("recorded %v at the stop; want the read to go on for an answer that sent part of its body", m.Spec.Fault)
			case <-time.After(300 * time.Millisecond):
			}
			_ = c.end(t)
		})
	}
}

// A stop signal with no stop instant noted gives no instant to measure the
// upstream's quiet against (its wake time is not the stop's): the call is not
// recorded open at the stop after its head, and its read goes on.
func TestRecordV2_NoStopInstantRecordsNoOpenAtStopAfterHead(t *testing.T) {
	quietFor(t, 50*time.Millisecond)
	a := ahAnswers[0]
	c := newRelayedConn(t)
	c.start(t)
	write(t, c.app, c.src, ahWatchReq)
	relayed(t, c.dest, ahWatchReq)
	write(t, c.dest, c.dst, a.head)
	relayed(t, c.app, a.head)
	time.Sleep(200 * time.Millisecond)
	c.mgr.NoteStop(time.Time{})
	select {
	case m := <-c.mocks:
		if m.Spec.Fault != nil && m.Spec.Fault.AfterHead {
			t.Fatalf("recorded %v with no stop instant; want no open-at-stop mock after the head", m.Spec.Fault)
		}
	case <-time.After(300 * time.Millisecond):
	}
	_ = c.end(t)
}
