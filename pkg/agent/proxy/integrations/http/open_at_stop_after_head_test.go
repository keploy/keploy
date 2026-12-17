//go:build linux

package http

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/async"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"
)

// A long-poll (a config watch) whose upstream sends the answer's head at once
// and holds the body until something changes is still held when the
// recording stops. Through the relay on real
// sockets, both ways a recording stops: keploy record stops the application
// (its close ends the stream), and the k8s auto-record stop leaves both
// sockets open (NoteStop wakes the read). Each records one mock, a timeout
// open at the stop after the head with the bytes the upstream sent, which
// replay sends before it holds the call (delivering any partial body bytes
// once, then head-only on subsequent fallbacks). Before, the call was left out
// and its replay failed at once (a 502) where the upstream held it.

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
	// One byte short of whole is still partial: never taken for a complete answer.
	{"a Content-Length, all but its last byte sent", "HTTP/1.1 200 OK\r\nContent-Length: 20\r\n\r\n", "0123456789012345678"},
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
					if m.Spec.HTTPResp.Marks == nil || len(m.Spec.HTTPResp.Marks.Writes) == 0 {
						t.Fatalf("the request after the stop is missing resp.marks.writes: %+v", m.Spec.HTTPResp)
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
// upstream's head captured newer than openAtStopAfterHeadQuiet (0 body bytes so
// the quiet and stop-instant checks are exercised, not the partial-body reject)
// it is not recorded open at the stop, whichever way the recording stops.
func TestRecordV2_AnAnswerStillArrivingAtTheStopIsNotOpenAtStop(t *testing.T) {
	const head = "HTTP/1.1 200 OK\r\nContent-Length: 20\r\n\r\n"
	t.Run("the stop closes the app", func(t *testing.T) {
		c := newRelayedConn(t)
		c.start(t)
		write(t, c.app, c.src, ahWatchReq)
		relayed(t, c.dest, ahWatchReq)
		write(t, c.dest, c.dst, head)
		relayed(t, c.app, head)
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
	// parser reads the end, so an answer whose head arrived right before the
	// stop is not taken for one the upstream held.
	t.Run("the stop closes the app, the parser reads it late", func(t *testing.T) {
		quietFor(t, 100*time.Millisecond)
		c := newRelayedConn(t)
		c.startRelay(t)
		write(t, c.app, c.src, ahWatchReq)
		relayed(t, c.dest, ahWatchReq)
		write(t, c.dest, c.dst, head)
		relayed(t, c.app, head)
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
		write(t, c.dest, c.dst, head)
		relayed(t, c.app, head)
		c.mgr.NoteStop(time.Now())
		select {
		case m := <-c.mocks:
			t.Fatalf("recorded %v at the stop; want the read to go on for an answer still arriving", m.Spec.Fault)
		case <-time.After(300 * time.Millisecond):
		}
		write(t, c.dest, c.dst, "01234567890123456789")
		relayed(t, c.app, "01234567890123456789")
		mocks := c.end(t)
		if len(mocks) != 1 || mocks[0].Spec.Fault != nil || mocks[0].Spec.HTTPResp == nil || mocks[0].Spec.HTTPResp.Body != "01234567890123456789" {
			t.Fatalf("recorded %d mocks (%+v); want the whole answer, no fault", len(mocks), mocks)
		}
	})
	t.Run("head arrived long ago but body chunk arrived just before the stop", func(t *testing.T) {
		quietFor(t, 200*time.Millisecond)
		c := newRelayedConn(t)
		c.start(t)
		write(t, c.app, c.src, ahWatchReq)
		relayed(t, c.dest, ahWatchReq)
		write(t, c.dest, c.dst, head)
		relayed(t, c.app, head)
		time.Sleep(400 * time.Millisecond)
		// Body chunk arrives right before the stop: lastRead must advance to
		// this chunk's ReadAt so the call is NOT treated as quiet.
		write(t, c.dest, c.dst, "01234")
		relayed(t, c.app, "01234")
		c.stopBegun.Store(true)
		c.mgr.NoteStop(time.Now())
		_ = c.app.Close()
		for _, m := range c.end(t) {
			if m.Spec.Fault != nil && m.Spec.Fault.OpenAtStop {
				t.Errorf("recorded %v; want no open-at-stop mock: a body chunk arrived just before the stop", m.Spec.Fault)
			}
		}
	})
}

// A body its head does not frame ends only at the upstream's close, so a stop
// after its head (with or without partial body bytes) is not known to cut it:
// it is not recorded open at the stop.
func TestRecordV2_ACloseDelimitedBodyIsNotOpenAtStop(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"head only", ""},
		{"partial body", "part"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quietFor(t, 50*time.Millisecond)
			const head = "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\n\r\n"
			c := newRelayedConn(t)
			c.start(t)
			write(t, c.app, c.src, ahWatchReq)
			relayed(t, c.dest, ahWatchReq)
			write(t, c.dest, c.dst, head+tc.body)
			relayed(t, c.app, head+tc.body)
			time.Sleep(200 * time.Millisecond)
			c.stopBegun.Store(true)
			c.mgr.NoteStop(time.Now())
			_ = c.app.Close()
			for _, m := range c.end(t) {
				if m.Spec.Fault != nil && m.Spec.Fault.OpenAtStop {
					t.Errorf("recorded %v; want a close-delimited body left as before", m.Spec.Fault)
				}
			}
		})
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

// The upstream closed after sending the head (0 body bytes) before the stop:
// its end is the upstream's, not the stop's, though the stop is noted before
// the parser reads it. It stays the truncate it was, never open at the stop.
func TestRecordV2_AnUpstreamCloseBeforeTheStopIsNotOpenAtStop(t *testing.T) {
	quietFor(t, 50*time.Millisecond)
	const head = "HTTP/1.1 200 OK\r\nContent-Length: 20\r\n\r\n"
	c := newRelayedConn(t)
	c.startRelay(t)
	write(t, c.app, c.src, ahWatchReq)
	relayed(t, c.dest, ahWatchReq)
	write(t, c.dest, c.dst, head)
	relayed(t, c.app, head)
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

// An answer whose upstream sent its head and part of its body before going
// quiet at the stop (for example an event stream between events or a watch
// that sent an initial chunk) is recorded open at the stop with those exact
// body bytes. Replay delivers the recorded body bytes ONCE to the first
// caller that falls back to the mock, then holds; every subsequent fallback
// (such as a reconnect) receives the head only (0 body bytes) and is held so
// initial events are never replayed twice. A fresh mock instance (next test
// set) starts clean, and non-open-at-stop after-head timeouts keep serving
// their full BodyBytes on every serve.
func TestRecordV2_PartialBodyHeldAtStopRecordedAndServedOnceThenHeadOnly(t *testing.T) {
	assertServe := func(t *testing.T, h *HTTP, m *models.Mock, wantTail string, forbidSubstr string) {
		t.Helper()
		app, served := loopback(t)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		returned := make(chan error, 1)
		go func() { _, err := h.EnactFault(ctx, served, m); returned <- err }()
		got, rerr := readsThenNothing(app, wantTail, 250*time.Millisecond)
		if !strings.HasPrefix(got, "HTTP/1.1 200 ") || !strings.HasSuffix(got, wantTail) || !errors.Is(rerr, os.ErrDeadlineExceeded) {
			t.Fatalf("serve got %q (err=%v); want 200 ending in %q then held", got, rerr, wantTail)
		}
		if forbidSubstr != "" && strings.Contains(got, forbidSubstr) {
			t.Fatalf("second serve replayed partial body %q in %q; want head-only hold", forbidSubstr, got)
		}
		select {
		case err := <-returned:
			t.Fatalf("EnactFault returned (%v) while application still waited", err)
		default:
		}
		_ = app.Close()
		select {
		case err := <-returned:
			if err != nil {
				t.Fatalf("EnactFault = %v after application closed", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("hold did not end within 5s of application close")
		}
	}

	for _, a := range ahPartial {
		t.Run(a.name+", stop closes app, serve once then head-only", func(t *testing.T) {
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
			if strings.Contains(a.head, "chunked") {
				awaitFIN(t, c.dest)
				_, _ = c.dest.Write([]byte("0\r\n\r\n"))
			}
			mocks := c.end(t)
			if len(mocks) != 1 {
				t.Fatalf("recorded %d mocks; want 1 partial-body open-at-stop mock", len(mocks))
			}
			m := mocks[0]
			wantFault(t, m, models.Fault{Kind: models.FaultTimeout, OpenAtStop: true, AfterHead: true, BodyBytes: int64(len(a.body))})
			if m.Spec.HTTPResp == nil || m.Spec.HTTPResp.Body != a.body {
				t.Fatalf("recorded body = %+v; want %q", m.Spec.HTTPResp, a.body)
			}

			// One HTTP handler serving the same mock twice: first serve gets
			// head + recorded body bytes and holds; second serve (reconnect)
			// gets head-only (0 body bytes) and holds.
			h := &HTTP{Logger: zap.NewNop()}
			assertServe(t, h, m, "\r\n\r\n"+a.body, "")
			assertServe(t, h, m, "\r\n\r\n", a.body)
			assertServe(t, h, m, "\r\n\r\n", a.body)

			// A fresh mock instance (as loaded for the next test set) delivers
			// its recorded body bytes once again, then head-only.
			fresh := m.DeepCopy()
			assertServe(t, h, fresh, "\r\n\r\n"+a.body, "")
			assertServe(t, h, fresh, "\r\n\r\n", a.body)
		})

		t.Run(a.name+", sockets stay open", func(t *testing.T) {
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
				t.Fatal("no mock within 5s of NoteStop; want partial-body open-at-stop mock")
			}
			_ = c.end(t)
		})

		t.Run(a.name+", process exit without NoteStop", func(t *testing.T) {
			quietFor(t, 50*time.Millisecond)
			c := newRelayedConn(t)
			c.start(t)
			write(t, c.app, c.src, ahWatchReq)
			relayed(t, c.dest, ahWatchReq)
			write(t, c.dest, c.dst, a.head+a.body)
			relayed(t, c.app, a.head+a.body)
			time.Sleep(200 * time.Millisecond)
			c.clientEnd.Store(uint32(supervisor.EndAtExit))
			_ = c.app.Close()
			if strings.Contains(a.head, "chunked") {
				awaitFIN(t, c.dest)
				_, _ = c.dest.Write([]byte("0\r\n\r\n"))
			}
			mocks := c.end(t)
			if len(mocks) != 1 {
				t.Fatalf("recorded %d mocks; want 1 partial-body open-at-stop mock at process exit", len(mocks))
			}
			wantOpenAfterHead(t, mocks[0], a)
		})
	}

	t.Run("non-open-at-stop after-head timeout still serves BodyBytes on every serve", func(t *testing.T) {
		m := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    "manual-after-head-timeout",
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{Method: models.Method("GET"), ProtoMajor: 1, ProtoMinor: 1, URL: "http://cfg.example/stream"},
				HTTPResp: &models.HTTPResp{
					StatusCode:    200,
					StatusMessage: "OK",
					ProtoMajor:    1,
					ProtoMinor:    1,
					Header:        map[string]string{"Content-Length": "20"},
					Body:          "01234",
				},
				Fault: &models.Fault{Kind: models.FaultTimeout, AfterHead: true, BodyBytes: 5},
			},
		}
		h := &HTTP{Logger: zap.NewNop()}
		assertServe(t, h, m, "\r\n\r\n01234", "")
		assertServe(t, h, m, "\r\n\r\n01234", "")
	})
}

// A stop with no stop instant noted gives no instant to measure the upstream's
// quiet against (its wake time is not the stop's): bodyHeldAtStop returns a
// zero stopAt and openAtStopAfterHead records nothing on both path A and path B.
func TestRecordV2_NoStopInstantRecordsNoOpenAtStopAfterHead(t *testing.T) {
	t.Run("bodyHeldAtStop returns zero stopAt when NoteStop has not fired", func(t *testing.T) {
		quietFor(t, 50*time.Millisecond)
		sess, _, _, _, _, _ := newTestSession(t)
		sess.Mgr = syncMock.New(nil)
		stopAt, held, err := bodyHeldAtStop(sess)
		if err != nil || !held || !stopAt.IsZero() {
			t.Fatalf("bodyHeldAtStop(no NoteStop) = (stopAt=%v, held=%v, err=%v); want (zero, true, nil)", stopAt, held, err)
		}
		head := []byte(ahAnswers[0].head)
		if f := openAtStopAfterHead(sess, []byte(ahWatchReq), head, time.Now().Add(-time.Second), stopAt); f != nil {
			t.Fatalf("openAtStopAfterHead with zero stopAt = %v; want nil", f)
		}
	})

	t.Run("relay teardown without NoteStop or client end records no open-at-stop after-head mock", func(t *testing.T) {
		quietFor(t, 50*time.Millisecond)
		h := &HTTP{Logger: zaptest.NewLogger(t)}
		sess, sendReq, closeReq, sendResp, closeResp, mocks := newTestSession(t)
		sess.Mgr = syncMock.New(nil)
		recDone := make(chan struct{})
		close(recDone)
		sess.RecordingDone = recDone
		t0 := time.Now().Add(-time.Second)
		sendReq([]byte(ahWatchReq), t0, t0.Add(time.Millisecond))
		sendResp([]byte(ahAnswers[0].head), t0.Add(10*time.Millisecond), t0.Add(11*time.Millisecond))
		closeReq()
		closeResp()
		// Without a stop instant the incomplete chunked body is left out
		// (unexpected EOF), never recorded open at the stop.
		_ = h.recordV2(context.Background(), sess)
		select {
		case m := <-mocks:
			if m.Spec.Fault != nil && m.Spec.Fault.AfterHead {
				t.Fatalf("recorded %v with no stop instant; want no open-at-stop mock after the head", m.Spec.Fault)
			}
		default:
		}
	})
}

// When the application's process exits on its own (EndAtExit) while a watch is
// held after its head, the stop instant may be noted only afterwards (keploy
// record's NotifyGracefulShutdown) or never. The quiet is judged at the capture
// instant of the client's end (Session.ClientEndAt), never the parser's wall
// clock, so a long-held watch is recorded open at the stop after its head while
// an answer whose head just arrived before the exit is not.
func TestRecordV2_OpenAtStopAfterHeadAtProcessExit(t *testing.T) {
	for _, late := range []bool{false, true} {
		for _, a := range ahAnswers {
			name := a.name + ", no NoteStop"
			if late {
				name = a.name + ", NoteStop after end"
			}
			t.Run(name, func(t *testing.T) {
				quietFor(t, 50*time.Millisecond)
				c := newRelayedConn(t)
				c.start(t)
				write(t, c.app, c.src, ahWatchReq)
				relayed(t, c.dest, ahWatchReq)
				write(t, c.dest, c.dst, a.head)
				relayed(t, c.app, a.head)
				time.Sleep(200 * time.Millisecond)
				c.clientEnd.Store(uint32(supervisor.EndAtExit))
				_ = c.app.Close()
				if strings.Contains(a.head, "chunked") {
					awaitFIN(t, c.dest)
					_, _ = c.dest.Write([]byte("0\r\n\r\n"))
				}
				if late {
					time.Sleep(300 * time.Millisecond)
					c.mgr.NoteStop(time.Now())
				}
				mocks := c.end(t)
				if len(mocks) != 1 {
					t.Fatalf("recorded %d mocks (left out: %d); want the watch once, open at the stop after its head", len(mocks), c.mgr.MocksLeftOut())
				}
				wantOpenAfterHead(t, mocks[0], a)
			})
		}
	}

	t.Run("process exit immediately after head with parser starting late is not open at stop", func(t *testing.T) {
		quietFor(t, time.Second)
		a := ahAnswers[0]
		c := newRelayedConn(t)
		c.startRelay(t)
		write(t, c.app, c.src, ahWatchReq)
		relayed(t, c.dest, ahWatchReq)
		write(t, c.dest, c.dst, a.head)
		relayed(t, c.app, a.head)
		c.clientEnd.Store(uint32(supervisor.EndAtExit))
		_ = c.app.Close()
		awaitFIN(t, c.dest)
		_, _ = c.dest.Write([]byte("0\r\n\r\n"))
		time.Sleep(1500 * time.Millisecond)
		c.startParser(t)
		for _, m := range c.end(t) {
			if m.Spec.Fault != nil && m.Spec.Fault.OpenAtStop {
				t.Fatalf("recorded %v; want no open-at-stop mock: the head arrived right before process exit", m.Spec.Fault)
			}
		}
	})

	// B2c: when EndAtExit comes earlier than a later NoteStop, the quiet check
	// must use the earlier of the two (EndAtExit), never the later NoteStop.
	t.Run("exit 200ms after head with NoteStop 1.5s later is judged at exit and not open at stop", func(t *testing.T) {
		quietFor(t, time.Second)
		h := &HTTP{Logger: zaptest.NewLogger(t)}
		sess, sendReq, closeReq, sendResp, closeResp, mocks := newTestSession(t)
		mgr := syncMock.New(nil)
		sess.Mgr = mgr
		now := time.Now()
		reqAt := now.Add(-250 * time.Millisecond)
		headAt := now.Add(-200 * time.Millisecond)
		lateStopAt := now.Add(1500 * time.Millisecond)
		sendReq([]byte(ahWatchReq), reqAt, reqAt.Add(time.Millisecond))
		sendResp([]byte(ahAnswers[0].head), headAt, headAt.Add(time.Millisecond))
		sess.MarkPeerEndedBy(fakeconn.FromClient, false, supervisor.EndAtExit)
		mgr.NoteStop(lateStopAt)
		closeReq()
		closeResp()
		if err := h.recordV2(context.Background(), sess); err != nil {
			t.Fatalf("recordV2: %v", err)
		}
		select {
		case m := <-mocks:
			if m.Spec.Fault != nil && m.Spec.Fault.OpenAtStop {
				t.Fatalf("recorded OpenAtStop (%+v); exit was only 200ms after head (< 1s quiet) despite later NoteStop", m.Spec.Fault)
			}
		default:
		}
	})
}

// The relay tearing down the stream when the recording stops (RecordingDone
// closed, neither peer's end read, NoteStop noted) records a quiet head-only
// watch as open at the stop after its head.
func TestRecordV2_OpenAtStopAfterHeadAtRelayTeardown(t *testing.T) {
	quietFor(t, 50*time.Millisecond)
	h := &HTTP{Logger: zaptest.NewLogger(t)}
	sess, sendReq, closeReq, sendResp, closeResp, mocks := newTestSession(t)
	mgr := syncMock.New(nil)
	sess.Mgr = mgr
	recDone := make(chan struct{})
	close(recDone)
	sess.RecordingDone = recDone
	t0 := time.Now().Add(-3 * time.Second)
	stopAt := t0.Add(2 * time.Second)
	mgr.NoteStop(stopAt)
	sendReq([]byte(ahWatchReq), t0, t0.Add(time.Millisecond))
	sendResp([]byte(ahAnswers[0].head), t0.Add(10*time.Millisecond), t0.Add(11*time.Millisecond))
	closeReq()
	closeResp()
	if err := h.recordV2(context.Background(), sess); err != nil {
		t.Fatalf("recordV2 = %v", err)
	}
	select {
	case m := <-mocks:
		wantOpenAfterHead(t, m, ahAnswers[0])
	default:
		t.Fatal("expected open-at-stop after-head mock on relay teardown, got none")
	}
}

// A response stream closed without a peer end while the recording is NOT
// stopping (RecordingDone still open) must not be recorded open at the stop
// even if NoteStop has been noted.
func TestRecordV2_NonStopStreamAbortIsNotOpenAtStop(t *testing.T) {
	quietFor(t, 50*time.Millisecond)
	h := &HTTP{Logger: zaptest.NewLogger(t)}
	sess, sendReq, closeReq, sendResp, closeResp, mocks := newTestSession(t)
	mgr := syncMock.New(nil)
	sess.Mgr = mgr
	sess.RecordingDone = make(chan struct{}) // open: recording is not stopping
	t0 := time.Now().Add(-3 * time.Second)
	stopAt := t0.Add(2 * time.Second)
	mgr.NoteStop(stopAt)
	sendReq([]byte(ahWatchReq), t0, t0.Add(time.Millisecond))
	sendResp([]byte(ahAnswers[0].head), t0.Add(10*time.Millisecond), t0.Add(11*time.Millisecond))
	closeReq()
	closeResp()
	_ = h.recordV2(context.Background(), sess)
	select {
	case m := <-mocks:
		if m.Spec.Fault != nil && m.Spec.Fault.OpenAtStop {
			t.Fatalf("recorded %v when RecordingDone was open and no peer ended; want no open-at-stop mock", m.Spec.Fault)
		}
	default:
	}
}

// If the application gave up and closed before the stop (EndMayBeFault) while
// the upstream kept its side open, NoteStop waking the body read must not
// record the call as open at the stop.
func TestRecordV2_AppGaveUpBeforeTheStopIsNotOpenAtStop(t *testing.T) {
	quietFor(t, 50*time.Millisecond)
	a := ahAnswers[1]
	c := newRelayedConn(t)
	c.start(t)
	write(t, c.app, c.src, ahWatchReq)
	relayed(t, c.dest, ahWatchReq)
	write(t, c.dest, c.dst, a.head)
	relayed(t, c.app, a.head)
	time.Sleep(200 * time.Millisecond)
	appClosed(t, c)
	time.Sleep(100 * time.Millisecond)
	c.mgr.NoteStop(time.Now())
	select {
	case m := <-c.mocks:
		if m.Spec.Fault != nil && m.Spec.Fault.OpenAtStop {
			t.Fatalf("recorded %v; want no open-at-stop mock: the application gave up before the stop", m.Spec.Fault)
		}
	case <-time.After(400 * time.Millisecond):
	}
	for _, m := range c.end(t) {
		if m.Spec.Fault != nil && m.Spec.Fault.OpenAtStop {
			t.Fatalf("recorded %v; want no open-at-stop mock: the application gave up before the stop", m.Spec.Fault)
		}
	}
}

// A body chunk captured BEFORE NoteStop (ReadAt <= stopAt) while the parser is
// behind capture must still be read before judging the stop: when it completes
// the body, the call is recorded as a whole answered mock with no fault.
func TestRecordV2_PreStopBodyChunkCompletesAnswerInsteadOfOpenAtStop(t *testing.T) {
	quietFor(t, 100*time.Millisecond)
	h := &HTTP{Logger: zaptest.NewLogger(t)}
	sess, sendReq, closeReq, sendResp, closeResp, mocks := newTestSession(t)
	mgr := syncMock.New(nil)
	sess.Mgr = mgr
	t0 := time.Now().Add(-3 * time.Second)
	stopAt := t0.Add(2 * time.Second)
	head := "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n"
	sendReq([]byte(ahWatchReq), t0, t0.Add(time.Millisecond))
	sendResp([]byte(head), t0.Add(10*time.Millisecond), t0.Add(11*time.Millisecond))
	done := make(chan error, 1)
	go func() { done <- h.recordV2(context.Background(), sess) }()
	for limit := time.Now().Add(5 * time.Second); ; {
		if w, _ := sess.DestStream.Waiting(); w {
			break
		}
		if time.Now().After(limit) {
			t.Fatal("recordV2 never waited on DestStream")
		}
		time.Sleep(time.Millisecond)
	}
	sess.DestStream.NoteCapturedThrough(stopAt.Add(-time.Second))
	mgr.NoteStop(stopAt)
	select {
	case m := <-mocks:
		t.Fatalf("emitted %v while the capture was behind the stop", m.Spec.Fault)
	case <-time.After(200 * time.Millisecond):
	}
	sendResp([]byte("2\r\n{}\r\n0\r\n\r\n"), stopAt.Add(-500*time.Millisecond), stopAt.Add(-499*time.Millisecond))
	select {
	case m := <-mocks:
		if m.Spec.Fault != nil {
			t.Fatalf("recorded fault %v; want the whole answer: its rest was captured before the stop", m.Spec.Fault)
		}
		if m.Spec.HTTPResp == nil || m.Spec.HTTPResp.Body != "{}" {
			t.Fatalf("recorded response %+v; want the body {}", m.Spec.HTTPResp)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no mock within 5s")
	}
	closeReq()
	closeResp()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("recordV2 did not return")
	}
}

// If a capture lost a chunk on the exchange (IsMockIncomplete), openAtStopAfterHead
// must refuse to emit an open-at-stop after-head mock.
func TestRecordV2_IncompleteCaptureAfterHeadIsNotOpenAtStop(t *testing.T) {
	quietFor(t, 50*time.Millisecond)
	a := ahAnswers[0]
	c := newRelayedConn(t)
	c.start(t)
	write(t, c.app, c.src, ahWatchReq)
	relayed(t, c.dest, ahWatchReq)
	write(t, c.dest, c.dst, a.head)
	relayed(t, c.app, a.head)
	time.Sleep(150 * time.Millisecond)
	c.sess.MarkMockIncomplete("dropped test chunk")
	c.mgr.NoteStop(time.Now())
	select {
	case m := <-c.mocks:
		if m.Spec.Fault != nil && m.Spec.Fault.OpenAtStop {
			t.Fatalf("recorded %v despite IsMockIncomplete; want nil", m.Spec.Fault)
		}
	case <-time.After(300 * time.Millisecond):
	}
	_ = c.end(t)
}

// TestDecodeHTTP_AsyncPollLaneDefersWatchToOpenAtStopAfterHead verifies that an
// httpPoll async lane with active answered epochs does not hijack a distinct
// watch request whose recorded mock is open_at_stop (+ after_head), while still
// serving answered polls and identical answered twins.
func TestDecodeHTTP_AsyncPollLaneDefersWatchToOpenAtStopAfterHead(t *testing.T) {
	mkResp := func(body string) *models.HTTPResp {
		return &models.HTTPResp{
			StatusCode:    200,
			StatusMessage: "OK",
			ProtoMajor:    1,
			ProtoMinor:    1,
			Header: map[string]string{
				"Content-Type":   "application/json",
				"Content-Length": "13",
			},
			Body: body,
		}
	}
	mkAfterHeadWatch := func(name, rawURL string, params map[string]string) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "HTTP_CLIENT"},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("GET"),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        rawURL,
					URLParams:  params,
					Header:     map[string]string{"Host": "cfg.example"},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode:    200,
					StatusMessage: "OK",
					ProtoMajor:    1,
					ProtoMinor:    1,
					Header: map[string]string{
						"Content-Type":      "application/json",
						"Transfer-Encoding": "chunked",
					},
				},
				Fault: &models.Fault{
					Kind:       models.FaultTimeout,
					OpenAtStop: true,
					AfterHead:  true,
					Observed:   "the head, then no more of the answer by the recording's end",
				},
			},
		}
	}

	t.Run("broad httpPoll lane defers ?watch=true to after-head hold while serving non-watch poll", func(t *testing.T) {
		core, logs := observer.New(zapcore.InfoLevel)
		h := &HTTP{Logger: zap.New(core)}
		pollEpoch := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    "poll-epoch-0",
			Spec: models.MockSpec{
				Async: &models.AsyncMeta{Lane: "config-watch", Seq: 1, AnchorPos: 0, Poll: true},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("GET"),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://cfg.example/v1/buckets/app",
					Header:     map[string]string{"Host": "cfg.example"},
				},
				HTTPResp: mkResp(`{"version":1}`),
			},
		}
		eng := async.NewEngine(
			h.Logger,
			[]models.AsyncLane{{
				Name:       "config-watch",
				Type:       "httpPoll",
				ThrottleMs: 10,
				Match:      map[string]string{"pathRegex": "^/v1/buckets/.*$"},
			}},
			map[string]async.AsyncParser{"http": h},
		)
		eng.Load([]*models.Mock{pollEpoch})
		h.SetAsyncEngine(eng)

		watchMock := mkAfterHeadWatch("watch-after-head", "http://cfg.example/v1/buckets/app?watch=true", map[string]string{"watch": "true"})
		db := &mockMemDb{mocks: []*models.Mock{watchMock}, updateUnFilteredReturn: true}

		// 1) The ?watch=true request must receive the 200 head and then HOLD
		//    (never receive the poll epoch's complete body {"version":1}).
		app, proxy := tcpPair(t)
		t.Cleanup(func() { _ = app.Close() })
		if _, err := app.Write([]byte(ahWatchReq)); err != nil {
			t.Fatal(err)
		}
		if _, err := readFullConn(proxy, len(ahWatchReq)); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.WithValue(context.Background(), models.ClientConnectionIDKey, "conn-watch"))
		t.Cleanup(cancel)
		done := make(chan error, 1)
		go func() {
			err := h.decodeHTTP(ctx, []byte(ahWatchReq), proxy, nil, db, models.OutgoingOptions{})
			_ = proxy.Close()
			done <- err
		}()

		got, rerr := readsThenNothing(app, "\r\n\r\n", 200*time.Millisecond)
		if !strings.HasPrefix(got, "HTTP/1.1 200 ") || !strings.HasSuffix(got, "\r\n\r\n") || !errors.Is(rerr, os.ErrDeadlineExceeded) {
			t.Fatalf("watch got %q (err=%v); want 200 head held open, never poll body", got, rerr)
		}
		if strings.Contains(got, `"version":1`) {
			t.Fatalf("watch was hijacked by httpPoll epoch: %q", got)
		}
		_ = app.Close()
		<-done

		// Async lane must not have flagged a bogus shape mismatch and must log fallthrough_open_at_stop.
		if rep := eng.Report(); rep.Flag != 0 {
			t.Fatalf("async engine flagged %d unexpected drift(s): %v", rep.Flag, rep.Flags)
		}
		foundFallthrough := false
		for _, e := range logs.FilterMessage("async lane decision").All() {
			if e.ContextMap()["decision"] == "fallthrough_open_at_stop" {
				foundFallthrough = true
				break
			}
		}
		if !foundFallthrough {
			t.Fatalf("expected async lane decision=fallthrough_open_at_stop log")
		}

		// 2) The non-watch poll GET /v1/buckets/app must still be served by the httpPoll lane.
		const pollReq = "GET /v1/buckets/app HTTP/1.1\r\nHost: cfg.example\r\n\r\n"
		app2, proxy2 := tcpPair(t)
		t.Cleanup(func() { _ = app2.Close() })
		if _, err := app2.Write([]byte(pollReq)); err != nil {
			t.Fatal(err)
		}
		if _, err := readFullConn(proxy2, len(pollReq)); err != nil {
			t.Fatal(err)
		}
		ctx2, cancel2 := context.WithCancel(context.WithValue(context.Background(), models.ClientConnectionIDKey, "conn-poll"))
		t.Cleanup(cancel2)
		done2 := make(chan error, 1)
		go func() {
			err := h.decodeHTTP(ctx2, []byte(pollReq), proxy2, nil, db, models.OutgoingOptions{})
			_ = proxy2.Close()
			done2 <- err
		}()
		_ = app2.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 512)
		n, err := app2.Read(buf)
		if err != nil {
			t.Fatalf("read poll response: %v", err)
		}
		if !strings.Contains(string(buf[:n]), `{"version":1}`) {
			t.Fatalf("non-watch poll got %q; want httpPoll epoch body", string(buf[:n]))
		}
		_ = app2.Close()
		<-done2

		// AS3: a poll on the open-at-stop mock's path with a different query
		// (e.g. ?other=1 instead of ?watch=true) must stay on the httpPoll lane
		// and receive the epoch body, not defer to the open-at-stop watch.
		const otherQueryReq = "GET /v1/buckets/app?other=1 HTTP/1.1\r\nHost: cfg.example\r\n\r\n"
		app3, proxy3 := tcpPair(t)
		t.Cleanup(func() { _ = app3.Close() })
		if _, err := app3.Write([]byte(otherQueryReq)); err != nil {
			t.Fatal(err)
		}
		if _, err := readFullConn(proxy3, len(otherQueryReq)); err != nil {
			t.Fatal(err)
		}
		ctx3, cancel3 := context.WithCancel(context.WithValue(context.Background(), models.ClientConnectionIDKey, "conn-other-query"))
		t.Cleanup(cancel3)
		done3 := make(chan error, 1)
		go func() {
			err := h.decodeHTTP(ctx3, []byte(otherQueryReq), proxy3, nil, db, models.OutgoingOptions{})
			_ = proxy3.Close()
			done3 <- err
		}()
		_ = app3.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf3 := make([]byte, 512)
		n3, err := app3.Read(buf3)
		if err != nil {
			t.Fatalf("read other-query poll response: %v", err)
		}
		if !strings.Contains(string(buf3[:n3]), `{"version":1}`) {
			t.Fatalf("other-query poll got %q; want httpPoll epoch body (must not defer when query differs)", string(buf3[:n3]))
		}
		_ = app3.Close()
		<-done3
	})

	// AS3: when the httpPoll lane's recorded epoch is on another path (so the
	// incoming request is NOT an exact path+query twin of the epoch), a poll on
	// the open-at-stop mock's path with a different query (?other=1 vs
	// ?watch=true) must still stay on the lane rather than deferring to the
	// open-at-stop watch.
	t.Run("epoch on another path does not defer different-query poll on watch path", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		otherPathEpoch := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    "poll-epoch-other-path",
			Spec: models.MockSpec{
				Async: &models.AsyncMeta{Lane: "config-watch", Seq: 1, AnchorPos: 0, Poll: true},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("GET"),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://cfg.example/v1/buckets/other",
					Header:     map[string]string{"Host": "cfg.example"},
				},
				HTTPResp: mkResp(`{"version":9}`),
			},
		}
		eng := async.NewEngine(
			h.Logger,
			[]models.AsyncLane{{
				Name:       "config-watch",
				Type:       "httpPoll",
				ThrottleMs: 10,
				Match:      map[string]string{"pathRegex": "^/v1/buckets/.*$"},
			}},
			map[string]async.AsyncParser{"http": h},
		)
		eng.Load([]*models.Mock{otherPathEpoch})
		h.SetAsyncEngine(eng)

		watchMock := mkAfterHeadWatch("watch-after-head", "http://cfg.example/v1/buckets/app?watch=true", map[string]string{"watch": "true"})
		db := &mockMemDb{mocks: []*models.Mock{watchMock}, updateUnFilteredReturn: true}

		const otherQueryReq = "GET /v1/buckets/app?other=1 HTTP/1.1\r\nHost: cfg.example\r\n\r\n"
		app, proxy := tcpPair(t)
		t.Cleanup(func() { _ = app.Close() })
		if _, err := app.Write([]byte(otherQueryReq)); err != nil {
			t.Fatal(err)
		}
		if _, err := readFullConn(proxy, len(otherQueryReq)); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.WithValue(context.Background(), models.ClientConnectionIDKey, "conn-as3"))
		t.Cleanup(cancel)
		done := make(chan error, 1)
		go func() {
			err := h.decodeHTTP(ctx, []byte(otherQueryReq), proxy, nil, db, models.OutgoingOptions{})
			_ = proxy.Close()
			done <- err
		}()
		_ = app.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 512)
		n, err := app.Read(buf)
		if err != nil {
			t.Fatalf("read AS3 response: %v", err)
		}
		if !strings.Contains(string(buf[:n]), `{"version":9}`) {
			t.Fatalf("AS3 poll got %q; want httpPoll epoch body (must not defer when query differs)", string(buf[:n]))
		}
		_ = app.Close()
		<-done
	})

	t.Run("versioned watch re-arm defers to open-at-stop while identical answered twin still wins", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		v1Epoch := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    "watch-v1-epoch",
			Spec: models.MockSpec{
				Async: &models.AsyncMeta{Lane: "config-watch", Seq: 1, AnchorPos: 0, Poll: true},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("GET"),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://cfg.example/v1/buckets/app?watch=true&version=1",
					URLParams:  map[string]string{"watch": "true", "version": "1"},
					Header:     map[string]string{"Host": "cfg.example"},
				},
				HTTPResp: mkResp(`{"version":1}`),
			},
		}
		eng := async.NewEngine(
			h.Logger,
			[]models.AsyncLane{{
				Name:       "config-watch",
				Type:       "httpPoll",
				ThrottleMs: 10,
				Match:      map[string]string{"pathRegex": "^/v1/buckets/.*$"},
				MatchQuery: map[string]string{"watch": "true"},
			}},
			map[string]async.AsyncParser{"http": h},
		)
		eng.Load([]*models.Mock{v1Epoch})
		h.SetAsyncEngine(eng)

		v2Watch := mkAfterHeadWatch("watch-v2-open", "http://cfg.example/v1/buckets/app?watch=true&version=2", map[string]string{"watch": "true", "version": "2"})
		v1Twin := mkAfterHeadWatch("watch-v1-twin", "http://cfg.example/v1/buckets/app?watch=true&version=1", map[string]string{"watch": "true", "version": "1"})
		db := &mockMemDb{mocks: []*models.Mock{v2Watch, v1Twin}, updateUnFilteredReturn: true}

		// version=2 must defer to the open-at-stop after-head hold.
		const reqV2 = "GET /v1/buckets/app?watch=true&version=2 HTTP/1.1\r\nHost: cfg.example\r\n\r\n"
		app, proxy := tcpPair(t)
		t.Cleanup(func() { _ = app.Close() })
		if _, err := app.Write([]byte(reqV2)); err != nil {
			t.Fatal(err)
		}
		if _, err := readFullConn(proxy, len(reqV2)); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		done := make(chan error, 1)
		go func() {
			err := h.decodeHTTP(ctx, []byte(reqV2), proxy, nil, db, models.OutgoingOptions{})
			_ = proxy.Close()
			done <- err
		}()
		got, rerr := readsThenNothing(app, "\r\n\r\n", 200*time.Millisecond)
		if !strings.HasPrefix(got, "HTTP/1.1 200 ") || !strings.HasSuffix(got, "\r\n\r\n") || !errors.Is(rerr, os.ErrDeadlineExceeded) {
			t.Fatalf("version=2 watch got %q (err=%v); want 200 head held open", got, rerr)
		}
		_ = app.Close()
		<-done

		// version=1 has an identical answered epoch twin, so the answered epoch must still win.
		const reqV1 = "GET /v1/buckets/app?watch=true&version=1 HTTP/1.1\r\nHost: cfg.example\r\n\r\n"
		app1, proxy1 := tcpPair(t)
		t.Cleanup(func() { _ = app1.Close() })
		if _, err := app1.Write([]byte(reqV1)); err != nil {
			t.Fatal(err)
		}
		if _, err := readFullConn(proxy1, len(reqV1)); err != nil {
			t.Fatal(err)
		}
		ctx1, cancel1 := context.WithCancel(context.Background())
		t.Cleanup(cancel1)
		done1 := make(chan error, 1)
		go func() {
			err := h.decodeHTTP(ctx1, []byte(reqV1), proxy1, nil, db, models.OutgoingOptions{})
			_ = proxy1.Close()
			done1 <- err
		}()
		_ = app1.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 512)
		n, err := app1.Read(buf)
		if err != nil {
			t.Fatalf("read version=1 response: %v", err)
		}
		if !strings.Contains(string(buf[:n]), `{"version":1}`) {
			t.Fatalf("version=1 twin got %q; want answered epoch body", string(buf[:n]))
		}
		_ = app1.Close()
		<-done1
	})

	t.Run("broad httpPoll lane with epoch on another path still defers distinct watch path to open-at-stop", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		otherEpoch := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    "other-bucket-epoch",
			Spec: models.MockSpec{
				Async: &models.AsyncMeta{Lane: "buckets-poll", Seq: 1, AnchorPos: 0, Poll: true},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("GET"),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://cfg.example/v1/buckets/other",
					Header:     map[string]string{"Host": "cfg.example"},
				},
				HTTPResp: mkResp(`{"bucket":"other"}`),
			},
		}
		eng := async.NewEngine(
			h.Logger,
			[]models.AsyncLane{{
				Name:       "buckets-poll",
				Type:       "httpPoll",
				ThrottleMs: 10,
				Match:      map[string]string{"pathRegex": "^/v1/buckets/.*$"},
			}},
			map[string]async.AsyncParser{"http": h},
		)
		eng.Load([]*models.Mock{otherEpoch})
		h.SetAsyncEngine(eng)

		watchOpen := mkAfterHeadWatch("watch-app-open", "http://cfg.example/v1/buckets/app?watch=true", map[string]string{"watch": "true"})
		db := &mockMemDb{mocks: []*models.Mock{watchOpen}, updateUnFilteredReturn: true}

		const watchReq = "GET /v1/buckets/app?watch=true HTTP/1.1\r\nHost: cfg.example\r\n\r\n"
		app, proxy := tcpPair(t)
		t.Cleanup(func() { _ = app.Close() })
		if _, err := app.Write([]byte(watchReq)); err != nil {
			t.Fatal(err)
		}
		if _, err := readFullConn(proxy, len(watchReq)); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		done := make(chan error, 1)
		go func() {
			err := h.decodeHTTP(ctx, []byte(watchReq), proxy, nil, db, models.OutgoingOptions{})
			_ = proxy.Close()
			done <- err
		}()
		got, rerr := readsThenNothing(app, "\r\n\r\n", 200*time.Millisecond)
		if !strings.HasPrefix(got, "HTTP/1.1 200 ") || !strings.HasSuffix(got, "\r\n\r\n") || !errors.Is(rerr, os.ErrDeadlineExceeded) {
			t.Fatalf("watch on distinct path got %q (err=%v); want 200 head held open", got, rerr)
		}
		_ = app.Close()
		<-done
	})
}

// perConnView wraps a shared *mockMemDb as a distinct per-connection MockMemDb
// (like scopedMockDb) delegating ClaimOnce to the shared backing store.
type perConnView struct {
	*mockMemDb
}

// TestDecodeHTTP_PartialBodyOpenAtStopUsesClaimOnce verifies that HTTP/1
// partial-body open-at-stop delivery uses MockMemDb.ClaimOnce:
//   - two distinct per-connection views over the same store share the claim
//     (conn 1 gets head+BodyBytes, conn 2 gets head-only even with a DeepCopy
//     mock of the same Name);
//   - a pass/staging reset (ClaimOnce cleared, as across test sets or retry
//     cycles) allows the same mock to deliver its partial body once again;
//   - concurrent first serves across two connections deliver the partial body
//     to strictly one connection and head-only to the other.
func TestDecodeHTTP_PartialBodyOpenAtStopUsesClaimOnce(t *testing.T) {
	const rawBody = "5\r\n{\"v\":\r\n"
	const watchReq = "GET /v1/buckets/app?watch=true HTTP/1.1\r\nHost: cfg.example\r\n\r\n"

	mkPartialMock := func(name string) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "HTTP_CLIENT"},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("GET"),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://cfg.example/v1/buckets/app?watch=true",
					URLParams:  map[string]string{"watch": "true"},
					Header:     map[string]string{"Host": "cfg.example"},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode:    200,
					StatusMessage: "OK",
					ProtoMajor:    1,
					ProtoMinor:    1,
					Header: map[string]string{
						"Content-Type":      "application/json",
						"Transfer-Encoding": "chunked",
					},
					Body: rawBody,
				},
				Fault: &models.Fault{
					Kind:       models.FaultTimeout,
					OpenAtStop: true,
					AfterHead:  true,
					BodyBytes:  int64(len(rawBody)),
				},
			},
		}
	}

	serveOnce := func(t *testing.T, h *HTTP, db integrations.MockMemDb, wantTail string) string {
		t.Helper()
		app, proxy := tcpPair(t)
		t.Cleanup(func() { _ = app.Close() })
		if _, err := app.Write([]byte(watchReq)); err != nil {
			t.Fatal(err)
		}
		if _, err := readFullConn(proxy, len(watchReq)); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		done := make(chan error, 1)
		go func() {
			err := h.decodeHTTP(ctx, []byte(watchReq), proxy, nil, db, models.OutgoingOptions{})
			_ = proxy.Close()
			done <- err
		}()
		got, rerr := readsThenNothing(app, wantTail, 200*time.Millisecond)
		if !strings.HasPrefix(got, "HTTP/1.1 200 ") || !strings.HasSuffix(got, wantTail) || !errors.Is(rerr, os.ErrDeadlineExceeded) {
			t.Fatalf("decodeHTTP got %q (err=%v); want 200 ending in %q then held", got, rerr, wantTail)
		}
		_ = app.Close()
		<-done
		return got
	}

	t.Run("shared across per-connection views and DeepCopy, resets across passes", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		m := mkPartialMock("mock-partial-1")
		backing := &mockMemDb{mocks: []*models.Mock{m}, updateUnFilteredReturn: true}

		// Connection 1 on view 1 receives head + rawBody once.
		got1 := serveOnce(t, h, perConnView{mockMemDb: backing}, "\r\n\r\n"+rawBody)
		if !strings.Contains(got1, rawBody) {
			t.Fatalf("conn 1 got %q; want partial body %q", got1, rawBody)
		}

		// Connection 2 on a distinct per-connection view with a DeepCopy mock
		// of the same Name must receive head-only (no duplicate body bytes).
		backing.mocks = []*models.Mock{m.DeepCopy()}
		got2 := serveOnce(t, h, perConnView{mockMemDb: backing}, "\r\n\r\n")
		if strings.Contains(got2, rawBody) {
			t.Fatalf("conn 2 replayed partial body %q in %q; want head-only hold", rawBody, got2)
		}

		// Next pass (staging / retry cycle resets ClaimOnce): the same mock
		// name delivers its recorded partial body once again, then head-only.
		backing.resetClaims()
		got3 := serveOnce(t, h, perConnView{mockMemDb: backing}, "\r\n\r\n"+rawBody)
		if !strings.Contains(got3, rawBody) {
			t.Fatalf("new pass conn 1 got %q; want partial body %q after ClaimOnce reset", got3, rawBody)
		}
		got4 := serveOnce(t, h, perConnView{mockMemDb: backing}, "\r\n\r\n")
		if strings.Contains(got4, rawBody) {
			t.Fatalf("new pass conn 2 replayed partial body %q in %q; want head-only hold", rawBody, got4)
		}
	})

	t.Run("concurrent first serve delivers partial body to strictly one connection", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		m := mkPartialMock("mock-partial-concurrent")
		backing := &mockMemDb{mocks: []*models.Mock{m}, updateUnFilteredReturn: true}

		const n = 2
		results := make([]string, n)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(n)
		for i := 0; i < n; i++ {
			go func(idx int) {
				defer wg.Done()
				view := perConnView{mockMemDb: backing}
				app, proxy := tcpPair(t)
				defer func() { _ = app.Close() }()
				if _, err := app.Write([]byte(watchReq)); err != nil {
					t.Errorf("write req: %v", err)
					return
				}
				if _, err := readFullConn(proxy, len(watchReq)); err != nil {
					t.Errorf("read req: %v", err)
					return
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				done := make(chan error, 1)
				<-start
				go func() {
					err := h.decodeHTTP(ctx, []byte(watchReq), proxy, nil, view, models.OutgoingOptions{})
					_ = proxy.Close()
					done <- err
				}()
				// Read until header end, then wait briefly for any partial body bytes.
				got, _ := readsThenNothing(app, "\r\n\r\n", 250*time.Millisecond)
				results[idx] = got
				_ = app.Close()
				<-done
			}(i)
		}
		close(start)
		wg.Wait()

		withBody := 0
		headOnly := 0
		for _, r := range results {
			if !strings.HasPrefix(r, "HTTP/1.1 200 ") {
				t.Fatalf("unexpected response: %q", r)
			}
			if strings.HasSuffix(r, "\r\n\r\n"+rawBody) {
				withBody++
			} else if strings.HasSuffix(r, "\r\n\r\n") {
				headOnly++
			} else {
				t.Fatalf("unexpected wire bytes: %q", r)
			}
		}
		if withBody != 1 || headOnly != 1 {
			t.Fatalf("concurrent serves: withBody=%d headOnly=%d, want 1 and 1 (results=%q)", withBody, headOnly, results)
		}
	})
}

func ahPartialWatchMock(name, key, body string) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "HTTP_CLIENT"},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"), ProtoMajor: 1, ProtoMinor: 1,
				URL:       "http://cfg.example/v1/buckets/" + key + "?watch=true",
				URLParams: map[string]string{"watch": "true"},
				Header:    map[string]string{"Host": "cfg.example"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200, StatusMessage: "OK", ProtoMajor: 1, ProtoMinor: 1,
				Header: map[string]string{"Content-Type": "application/json", "Transfer-Encoding": "chunked"},
				Body:   body,
			},
			Fault: &models.Fault{Kind: models.FaultTimeout, OpenAtStop: true, AfterHead: true, BodyBytes: int64(len(body))},
		},
	}
}

func serveWatchVia(t *testing.T, h *HTTP, db integrations.MockMemDb, key, wantTail string) string {
	t.Helper()
	req := "GET /v1/buckets/" + key + "?watch=true HTTP/1.1\r\nHost: cfg.example\r\n\r\n"
	app, proxy := tcpPair(t)
	t.Cleanup(func() { _ = app.Close() })
	if _, err := app.Write([]byte(req)); err != nil {
		t.Fatal(err)
	}
	if _, err := readFullConn(proxy, len(req)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		err := h.decodeHTTP(ctx, []byte(req), proxy, nil, db, models.OutgoingOptions{})
		_ = proxy.Close()
		done <- err
	}()
	got, rerr := readsThenNothing(app, wantTail, 300*time.Millisecond)
	_ = app.Close()
	<-done
	if !strings.HasPrefix(got, "HTTP/1.1 200 ") || !strings.HasSuffix(got, wantTail) || !errors.Is(rerr, os.ErrDeadlineExceeded) {
		t.Fatalf("watch %s got %q (err=%v); want 200 ending in %q then held", key, got, rerr, wantTail)
	}
	return got
}

// Two held watches, each recorded with its own partial body, each deliver their
// own bytes once: the once-claim is per recording (its name), not one for every
// open-at-stop mock. The next test window's copy of a recording (ShallowCopy,
// as the default replay mode stages it) is served head-only.
func TestDecodeHTTP_EachPartialBodyRecordingDeliversItsOwnBytesOnce(t *testing.T) {
	const bodyA, bodyB = "5\r\n{\"a\":\r\n", "5\r\n{\"b\":\r\n"
	h := &HTTP{Logger: zap.NewNop()}
	a, b := ahPartialWatchMock("mock-a", "a", bodyA), ahPartialWatchMock("mock-b", "b", bodyB)
	db := &mockMemDb{mocks: []*models.Mock{a, b}, updateUnFilteredReturn: true}
	serveWatchVia(t, h, db, "a", "\r\n\r\n"+bodyA)
	serveWatchVia(t, h, db, "b", "\r\n\r\n"+bodyB) // its own bytes, though watch a claimed first
	serveWatchVia(t, h, db, "a", "\r\n\r\n")       // a again: head only
	// The next test window's copy of the same recordings (ShallowCopy, as the
	// default mode stages them): head only.
	db.mocks = []*models.Mock{a.ShallowCopy(), b.ShallowCopy()}
	serveWatchVia(t, h, db, "b", "\r\n\r\n")
	serveWatchVia(t, h, db, "a", "\r\n\r\n")
}

// TestRecordV2_OpenAtStopResTimestampAtLeastStopAtSurvivesMonotonicClamp proves
// that every HTTP/1 OpenAtStop emission path stamps ResTimestampMock >= stopAt
// (and >= last response write / ReqTimestampMock), so even when a prior mock on
// the same supervisor.Session causes enforceReqMonotonic to clamp the watch's
// ReqTimestampMock forward past its initial request/head timestamp, the emitted
// mock satisfies ResTimestampMock >= ReqTimestampMock, is NOT dropped by
// pkg.LeaveOutAnsweredBeforeAsked, and holds at replay.
func TestRecordV2_OpenAtStopResTimestampAtLeastStopAtSurvivesMonotonicClamp(t *testing.T) {
	t0 := time.Now().Add(-10 * time.Second).Truncate(time.Millisecond)
	watchReqAt := t0
	priorReqAt := t0.Add(2 * time.Second) // later request already emitted on sess
	headReadAt := t0.Add(10 * time.Millisecond)
	headWrittenAt := t0.Add(11 * time.Millisecond)
	stopAt := t0.Add(5 * time.Second)

	seedLaterPriorMock := func(t *testing.T, sess *supervisor.Session, mocks chan *models.Mock) {
		t.Helper()
		if err := sess.EmitMock(&models.Mock{
			Name: "fast-prior",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: priorReqAt,
				ResTimestampMock: priorReqAt.Add(time.Millisecond),
			},
		}); err != nil {
			t.Fatalf("seed prior EmitMock: %v", err)
		}
		select {
		case <-mocks:
		default:
			t.Fatal("seeded prior mock not emitted")
		}
	}

	assertKeptAtStop := func(t *testing.T, m *models.Mock, wantAfterHead bool) {
		t.Helper()
		if m.Spec.Fault == nil || !m.Spec.Fault.OpenAtStop {
			t.Fatalf("expected OpenAtStop fault, got %+v", m.Spec.Fault)
		}
		if m.Spec.Fault.AfterHead != wantAfterHead {
			t.Fatalf("Fault.AfterHead = %v, want %v", m.Spec.Fault.AfterHead, wantAfterHead)
		}
		if !m.Spec.ReqTimestampMock.After(priorReqAt) {
			t.Fatalf("expected enforceReqMonotonic to clamp ReqTimestampMock past %v, got %v", priorReqAt, m.Spec.ReqTimestampMock)
		}
		if m.Spec.ResTimestampMock.Before(stopAt) {
			t.Fatalf("ResTimestampMock = %v, want >= stopAt (%v)", m.Spec.ResTimestampMock, stopAt)
		}
		if m.Spec.ResTimestampMock.Before(m.Spec.ReqTimestampMock) {
			t.Fatalf("ResTimestampMock (%v) < ReqTimestampMock (%v): replay would drop the watch", m.Spec.ResTimestampMock, m.Spec.ReqTimestampMock)
		}
		if pkg.LeaveOutAnsweredBeforeAsked(zap.NewNop(), m) {
			t.Fatalf("LeaveOutAnsweredBeforeAsked returned true for OpenAtStop mock (req=%v res=%v)", m.Spec.ReqTimestampMock, m.Spec.ResTimestampMock)
		}
		// Replay path: ensure EnactFault holds cleanly for the recorded mock.
		h := &HTTP{Logger: zap.NewNop()}
		app, served := loopback(t)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		returned := make(chan error, 1)
		go func() { _, err := h.EnactFault(ctx, served, m); returned <- err }()
		if wantAfterHead {
			got, _ := readsThenNothing(app, "\r\n\r\n", 150*time.Millisecond)
			if !strings.HasPrefix(got, "HTTP/1.1 200 ") {
				t.Fatalf("replay got %q, want recorded 200 head", got)
			}
		} else {
			_ = app.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
			buf := make([]byte, 64)
			if n, err := app.Read(buf); n != 0 || err == io.EOF {
				t.Fatalf("pre-head hold returned (%q, %v), want silence", buf[:n], err)
			}
		}
		select {
		case err := <-returned:
			t.Fatalf("EnactFault returned early (%v); want hold", err)
		default:
		}
		_ = app.Close()
		select {
		case err := <-returned:
			if err != nil {
				t.Fatalf("EnactFault after close: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("EnactFault did not end after client close")
		}
	}

	t.Run("pre-head live socket (emitOpenAtStop)", func(t *testing.T) {
		h := &HTTP{Logger: zaptest.NewLogger(t)}
		sess, sendReq, closeReq, _, closeResp, mocks := newTestSession(t)
		mgr := syncMock.New(nil)
		sess.Mgr = mgr
		seedLaterPriorMock(t, sess, mocks)
		sendReq([]byte(ahWatchReq), watchReqAt, watchReqAt.Add(time.Millisecond))
		mgr.NoteStop(stopAt)
		sess.DestStream.NoteCapturedThrough(stopAt.Add(time.Millisecond))
		done := make(chan error, 1)
		go func() { done <- h.recordV2(context.Background(), sess) }()
		var got *models.Mock
		select {
		case got = <-mocks:
		case <-time.After(5 * time.Second):
			t.Fatal("no pre-head OpenAtStop mock emitted")
		}
		closeReq()
		closeResp()
		if err := <-done; err != nil {
			t.Fatalf("recordV2: %v", err)
		}
		assertKeptAtStop(t, got, false)
	})

	t.Run("pre-head stream ended (noAnswerFault)", func(t *testing.T) {
		h := &HTTP{Logger: zaptest.NewLogger(t)}
		sess, sendReq, closeReq, _, closeResp, mocks := newTestSession(t)
		mgr := syncMock.New(nil)
		sess.Mgr = mgr
		recDone := make(chan struct{})
		close(recDone)
		sess.RecordingDone = recDone
		mgr.NoteStop(stopAt)
		seedLaterPriorMock(t, sess, mocks)
		sendReq([]byte(ahWatchReq), watchReqAt, watchReqAt.Add(time.Millisecond))
		closeReq()
		closeResp()
		if err := h.recordV2(context.Background(), sess); err != nil {
			t.Fatalf("recordV2: %v", err)
		}
		select {
		case got := <-mocks:
			assertKeptAtStop(t, got, false)
		default:
			t.Fatal("no pre-head stream-ended OpenAtStop mock emitted")
		}
	})

	t.Run("after-head live socket (bodyHeldAtStop)", func(t *testing.T) {
		quietFor(t, 50*time.Millisecond)
		h := &HTTP{Logger: zaptest.NewLogger(t)}
		sess, sendReq, closeReq, sendResp, closeResp, mocks := newTestSession(t)
		mgr := syncMock.New(nil)
		sess.Mgr = mgr
		seedLaterPriorMock(t, sess, mocks)
		sendReq([]byte(ahWatchReq), watchReqAt, watchReqAt.Add(time.Millisecond))
		sendResp([]byte(ahAnswers[0].head), headReadAt, headWrittenAt)
		mgr.NoteStop(stopAt)
		sess.DestStream.NoteCapturedThrough(stopAt.Add(time.Millisecond))
		done := make(chan error, 1)
		go func() { done <- h.recordV2(context.Background(), sess) }()
		var got *models.Mock
		select {
		case got = <-mocks:
		case <-time.After(5 * time.Second):
			t.Fatal("no after-head live-socket OpenAtStop mock emitted")
		}
		closeReq()
		closeResp()
		if err := <-done; err != nil {
			t.Fatalf("recordV2: %v", err)
		}
		assertKeptAtStop(t, got, true)
	})

	t.Run("after-head stream ended (relay teardown)", func(t *testing.T) {
		quietFor(t, 50*time.Millisecond)
		h := &HTTP{Logger: zaptest.NewLogger(t)}
		sess, sendReq, closeReq, sendResp, closeResp, mocks := newTestSession(t)
		mgr := syncMock.New(nil)
		sess.Mgr = mgr
		recDone := make(chan struct{})
		close(recDone)
		sess.RecordingDone = recDone
		mgr.NoteStop(stopAt)
		seedLaterPriorMock(t, sess, mocks)
		sendReq([]byte(ahWatchReq), watchReqAt, watchReqAt.Add(time.Millisecond))
		sendResp([]byte(ahAnswers[0].head), headReadAt, headWrittenAt)
		closeReq()
		closeResp()
		if err := h.recordV2(context.Background(), sess); err != nil {
			t.Fatalf("recordV2: %v", err)
		}
		select {
		case got := <-mocks:
			assertKeptAtStop(t, got, true)
		default:
			t.Fatal("no after-head stream-ended OpenAtStop mock emitted")
		}
	})

	t.Run("pre-head stream ended with zero stop instant falls back to reqTs", func(t *testing.T) {
		h := &HTTP{Logger: zaptest.NewLogger(t)}
		sess, sendReq, closeReq, _, closeResp, mocks := newTestSession(t)
		recDone := make(chan struct{})
		close(recDone)
		sess.RecordingDone = recDone
		// Neither NoteStop nor ClientEndAt supplies a stop instant (stopAt is zero).
		sendReq([]byte(ahWatchReq), watchReqAt, watchReqAt.Add(time.Millisecond))
		closeReq()
		closeResp()
		if err := h.recordV2(context.Background(), sess); err != nil {
			t.Fatalf("recordV2: %v", err)
		}
		select {
		case got := <-mocks:
			if got.Spec.Fault == nil || !got.Spec.Fault.OpenAtStop {
				t.Fatalf("expected OpenAtStop fault, got %+v", got.Spec.Fault)
			}
			if got.Spec.ResTimestampMock.IsZero() || !got.Spec.ResTimestampMock.Equal(got.Spec.ReqTimestampMock) {
				t.Fatalf("ResTimestampMock = %v, want non-zero == ReqTimestampMock (%v)", got.Spec.ResTimestampMock, got.Spec.ReqTimestampMock)
			}
		default:
			t.Fatal("no pre-head zero-stop OpenAtStop mock emitted")
		}
	})
}

// TestRecordV2_OpenAtStopAfterHeadViaStopBegunAtBeforeNoteStop verifies that
// when a producer marks a stop-time close via
// MarkPeerEndedBy(FromDest, false, EndAtStop) and supplies the capture-clock
// stop instant via Session.SetStopBegunAt before SyncMockManager.NoteStop fires
// (for example a DaemonSet stop whose drain stays open while the recorded pod
// exits and closes its sockets), a framed long-poll watch quiet for at least
// openAtStopAfterHeadQuiet before that instant is recorded as an after-head
// OpenAtStop fault mock with ResTimestampMock == stopAt, while pre-stop closes
// read during or after the drain (even with SetStopBegunAt or RecordingDone
// set), active streams, zero/nil callbacks, pre-stop peer ends, and pre-stop
// calls answered during the drain behave unchanged.
func TestRecordV2_OpenAtStopAfterHeadViaStopBegunAtBeforeNoteStop(t *testing.T) {
	const (
		plainReq  = "GET /v1/buckets/app HTTP/1.1\r\nHost: cfg.example\r\n\r\n"
		plainResp = "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 14\r\n\r\n{\"version\": 4}"
	)
	base := time.Date(2026, 12, 10, 12, 30, 0, 0, time.UTC)

	t.Run("nil Session and nil/zero/lazy SetStopBegunAt are safe", func(t *testing.T) {
		var nilSess *supervisor.Session
		nilSess.SetStopBegunAt(func() time.Time { return base })
		if at, ok := nilSess.StopBegunInstant(); ok || !at.IsZero() {
			t.Fatalf("nil Session.StopBegunInstant() = (%v, %v), want (zero, false)", at, ok)
		}
		empty := &supervisor.Session{}
		empty.SetStopBegunAt(nil)
		if at, ok := empty.StopBegunInstant(); ok || !at.IsZero() {
			t.Fatalf("nil SetStopBegunAt: StopBegunInstant() = (%v, %v), want (zero, false)", at, ok)
		}
		var lazyNs atomic.Int64
		lazySess := &supervisor.Session{}
		lazySess.SetStopBegunAt(func() time.Time {
			if ns := lazyNs.Load(); ns != 0 {
				return time.Unix(0, ns).UTC()
			}
			return time.Time{}
		})
		if at, ok := lazySess.StopBegunInstant(); ok || !at.IsZero() {
			t.Fatalf("zero lazy SetStopBegunAt: StopBegunInstant() = (%v, %v), want (zero, false)", at, ok)
		}
		want := base.Add(10 * time.Second)
		lazyNs.Store(want.UnixNano())
		if at, ok := lazySess.StopBegunInstant(); !ok || !at.Equal(want) {
			t.Fatalf("flipped lazy SetStopBegunAt: StopBegunInstant() = (%v, %v), want (%v, true)", at, ok, want)
		}
		lazySess.SetStopBegunAt(nil)
		if at, ok := lazySess.StopBegunInstant(); ok || !at.IsZero() {
			t.Fatalf("cleared SetStopBegunAt: StopBegunInstant() = (%v, %v), want (zero, false)", at, ok)
		}
	})

	cases := append(append([]ahAnswer{}, ahAnswers...), ahPartial[0])
	for _, a := range cases {
		for _, closeRecDone := range []bool{true, false} {
			mode := "recording_done_closed"
			if !closeRecDone {
				mode = "recording_done_nil_slot0"
			}
			t.Run(a.name+"/"+mode, func(t *testing.T) {
				core, logs := observer.New(zapcore.DebugLevel)
				h := &HTTP{Logger: zap.New(core)}
				sess, sendReq, closeReq, sendResp, closeResp, mocks := newTestSession(t)
				sess.Logger = zap.New(core)
				// Mgr is present, but NoteStop is NEVER called (simulating a
				// DaemonSet stop drain still held open when the pod exits).
				sess.Mgr = syncMock.New(nil)
				if closeRecDone {
					recDone := make(chan struct{})
					close(recDone)
					sess.RecordingDone = recDone
				}
				// Install SetStopBegunAt while still returning zero (live
				// recording), then flip it when the stop begins so recordV2
				// must read the callback lazily rather than at install time.
				var stopNs atomic.Int64
				sess.SetStopBegunAt(func() time.Time {
					if ns := stopNs.Load(); ns != 0 {
						return time.Unix(0, ns).UTC()
					}
					return time.Time{}
				})
				headReadAt := base.Add(2 * time.Second)
				stopAt := headReadAt.Add(openAtStopAfterHeadQuiet + time.Second)

				// Plain GET answered on the same keep-alive connection, followed
				// by the watch whose framed head (and optional partial body)
				// arrives, then a stop-time close marked EndAtStop by the producer.
				sendReq([]byte(plainReq), base, base.Add(time.Millisecond))
				sendResp([]byte(plainResp), base.Add(10*time.Millisecond), base.Add(11*time.Millisecond))
				sendReq([]byte(ahWatchReq), base.Add(1*time.Second), base.Add(1*time.Second+time.Millisecond))
				sendResp([]byte(a.head+a.body), headReadAt, headReadAt.Add(time.Millisecond))
				stopNs.Store(stopAt.UnixNano())
				sess.MarkPeerEndedBy(fakeconn.FromDest, false, supervisor.EndAtStop)
				closeReq()
				closeResp()

				if err := h.recordV2(context.Background(), sess); err != nil {
					t.Fatalf("recordV2: %v", err)
				}

				var got []*models.Mock
				for {
					select {
					case m := <-mocks:
						got = append(got, m)
					default:
						goto drained
					}
				}
			drained:
				if len(got) != 2 {
					t.Fatalf("recorded %d mocks, want 2 (plain GET + watch OpenAtStop)", len(got))
				}
				if got[0].Spec.Fault != nil || got[0].Spec.HTTPResp == nil || got[0].Spec.HTTPResp.StatusCode != 200 {
					t.Fatalf("mock[0] = %+v, want answered HTTP 200 plain GET", got[0].Spec)
				}
				watch := got[1]
				wantOpenAfterHead(t, watch, a)
				if !watch.Spec.ResTimestampMock.Equal(stopAt) {
					t.Fatalf("watch ResTimestampMock = %v, want stopAt %v", watch.Spec.ResTimestampMock, stopAt)
				}
				for _, e := range logs.All() {
					if strings.Contains(e.Message, "left out a mock") || strings.Contains(e.Message, "failed to build mock") {
						t.Fatalf("unexpected drop log: %s %v", e.Message, e.ContextMap())
					}
				}
			})
		}
	}

	// Pre-stop ends read during the stop drain (SetStopBegunAt non-zero,
	// RecordingDone open, no EndAtStop) OR after RecordingDone closes when the
	// producer marked the pre-stop close EndUnjudged must NOT be misclassified
	// as OpenAtStop.
	preStopCases := []struct{ name, req, resp string }{
		{"watch_closed_pre_stop", ahWatchReq, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\n{\"v\":\r\n"},
		{"download_truncated_pre_stop", "GET /files/report.bin HTTP/1.1\r\nHost: files.example\r\n\r\n", "HTTP/1.1 200 OK\r\nContent-Type: application/octet-stream\r\nContent-Length: 100\r\n\r\n0123456789"},
	}
	for _, c := range preStopCases {
		t.Run("pre_stop_unmarked_end_during_drain_is_not_open_at_stop/"+c.name, func(t *testing.T) {
			h := &HTTP{Logger: zaptest.NewLogger(t)}
			sess, sendReq, closeReq, sendResp, closeResp, mocks := newTestSession(t)
			sess.Mgr = syncMock.New(nil)
			stopAt := base.Add(10 * time.Second)
			sess.SetStopBegunAt(func() time.Time { return stopAt })
			sendReq([]byte(c.req), base, base.Add(time.Millisecond))
			sendResp([]byte(c.resp), base.Add(10*time.Millisecond), base.Add(11*time.Millisecond))
			closeReq()
			closeResp()

			_ = h.recordV2(context.Background(), sess)
			select {
			case m := <-mocks:
				if m.Spec.Fault != nil && m.Spec.Fault.OpenAtStop {
					t.Fatalf("%s: pre-stop unmarked close during drain misclassified as OpenAtStop (fault=%+v ResTimestampMock=%v)", c.name, m.Spec.Fault, m.Spec.ResTimestampMock)
				}
			default:
			}
		})
		t.Run("pre_stop_unjudged_end_after_recording_done_is_not_open_at_stop/"+c.name, func(t *testing.T) {
			h := &HTTP{Logger: zaptest.NewLogger(t)}
			sess, sendReq, closeReq, sendResp, closeResp, mocks := newTestSession(t)
			sess.Mgr = syncMock.New(nil)
			stopAt := base.Add(10 * time.Second)
			sess.Mgr.NoteStop(stopAt)
			recDone := make(chan struct{})
			close(recDone)
			sess.RecordingDone = recDone
			sess.SetStopBegunAt(func() time.Time { return stopAt })
			sendReq([]byte(c.req), base, base.Add(time.Millisecond))
			sendResp([]byte(c.resp), base.Add(10*time.Millisecond), base.Add(11*time.Millisecond))
			sess.MarkPeerEndedBy(fakeconn.FromClient, false, supervisor.EndUnjudged)
			closeReq()
			closeResp()

			_ = h.recordV2(context.Background(), sess)
			select {
			case m := <-mocks:
				if m.Spec.Fault != nil && m.Spec.Fault.OpenAtStop {
					t.Fatalf("%s: pre-stop EndUnjudged close after RecordingDone misclassified as OpenAtStop (fault=%+v ResTimestampMock=%v)", c.name, m.Spec.Fault, m.Spec.ResTimestampMock)
				}
			default:
			}
		})
	}

	t.Run("stop instant within quiet window stays left out", func(t *testing.T) {
		core, logs := observer.New(zapcore.DebugLevel)
		h := &HTTP{Logger: zap.New(core)}
		sess, sendReq, closeReq, sendResp, closeResp, mocks := newTestSession(t)
		sess.Logger = zap.New(core)
		sess.Mgr = syncMock.New(nil)
		recDone := make(chan struct{})
		close(recDone)
		sess.RecordingDone = recDone

		headReadAt := base.Add(2 * time.Second)
		// Only 500ms of quiet before stop (< default 2s openAtStopAfterHeadQuiet):
		// active streaming body must stay left out (no false hold).
		stopAt := headReadAt.Add(500 * time.Millisecond)
		sess.SetStopBegunAt(func() time.Time { return stopAt })
		sess.MarkPeerEndedBy(fakeconn.FromDest, false, supervisor.EndAtStop)

		sendReq([]byte(ahWatchReq), base.Add(1*time.Second), base.Add(1*time.Second+time.Millisecond))
		sendResp([]byte(ahAnswers[0].head), headReadAt, headReadAt.Add(time.Millisecond))
		closeReq()
		closeResp()

		_ = h.recordV2(context.Background(), sess)
		select {
		case m := <-mocks:
			t.Fatalf("unexpected mock emitted for stream within quiet window: %+v", m.Spec)
		default:
		}
		foundEOF := false
		for _, e := range logs.All() {
			if e.Message == supervisor.LeftOutDebugMsg || e.Message == supervisor.LeftOutWarnMsg {
				if reason, _ := e.ContextMap()["reason"].(string); strings.Contains(reason, "read response body: unexpected EOF") {
					foundEOF = true
				}
			}
		}
		if !foundEOF {
			t.Fatalf("expected %q with unexpected EOF reason, got logs: %v", supervisor.LeftOutDebugMsg, logs.All())
		}
	})

	for _, tc := range []struct {
		name string
		fn   func() time.Time
	}{
		{"nil StopBegunAt", nil},
		{"zero StopBegunAt", func() time.Time { return time.Time{} }},
	} {
		t.Run(tc.name+" without NoteStop stays left out", func(t *testing.T) {
			core, logs := observer.New(zapcore.DebugLevel)
			h := &HTTP{Logger: zap.New(core)}
			sess, sendReq, closeReq, sendResp, closeResp, mocks := newTestSession(t)
			sess.Logger = zap.New(core)
			sess.Mgr = syncMock.New(nil)
			recDone := make(chan struct{})
			close(recDone)
			sess.RecordingDone = recDone
			sess.SetStopBegunAt(tc.fn)
			sess.MarkPeerEndedBy(fakeconn.FromDest, false, supervisor.EndAtStop)

			headReadAt := base.Add(2 * time.Second)
			sendReq([]byte(ahWatchReq), base.Add(1*time.Second), base.Add(1*time.Second+time.Millisecond))
			sendResp([]byte(ahAnswers[0].head), headReadAt, headReadAt.Add(time.Millisecond))
			closeReq()
			closeResp()

			_ = h.recordV2(context.Background(), sess)
			select {
			case m := <-mocks:
				t.Fatalf("unexpected mock emitted without stop instant: %+v", m.Spec)
			default:
			}
			foundEOF := false
			for _, e := range logs.All() {
				if e.Message == supervisor.LeftOutDebugMsg || e.Message == supervisor.LeftOutWarnMsg {
					if reason, _ := e.ContextMap()["reason"].(string); strings.Contains(reason, "read response body: unexpected EOF") {
						foundEOF = true
					}
				}
			}
			if !foundEOF {
				t.Fatalf("expected %q with unexpected EOF reason, got logs: %v", supervisor.LeftOutDebugMsg, logs.All())
			}
		})
	}

	t.Run("pre-stop call answered after SetStopBegunAt before NoteStop stays answered", func(t *testing.T) {
		h := &HTTP{Logger: zaptest.NewLogger(t)}
		sess, sendReq, closeReq, sendResp, closeResp, mocks := newTestSession(t)
		sess.Mgr = syncMock.New(nil)
		recDone := make(chan struct{})
		close(recDone)
		sess.RecordingDone = recDone
		stopAt := base.Add(2 * time.Second)
		sess.SetStopBegunAt(func() time.Time { return stopAt })

		// SetStopBegunAt must NOT close RecordingStop (no premature wake of
		// PeekOrStop or bodyStop while NoteStop has not fired).
		if stopCh := sess.RecordingStop(base); stopCh != nil {
			select {
			case <-stopCh:
				t.Fatal("RecordingStop channel closed by SetStopBegunAt without NoteStop")
			default:
			}
		}

		// Request began before stopAt; complete response arrives asynchronously
		// after stopAt while NoteStop has not fired. Wait until recordV2 is
		// actually blocked on DestStream rather than using a fixed sleep.
		sendReq([]byte(plainReq), base, base.Add(time.Millisecond))
		done := make(chan error, 1)
		go func() { done <- h.recordV2(context.Background(), sess) }()
		for limit := time.Now().Add(5 * time.Second); ; {
			if w, _ := sess.DestStream.Waiting(); w {
				break
			}
			if time.Now().After(limit) {
				t.Fatal("recordV2 never waited on DestStream")
			}
			time.Sleep(time.Millisecond)
		}
		select {
		case m := <-mocks:
			t.Fatalf("premature mock emitted before response arrived: %+v", m.Spec)
		default:
		}
		sendResp([]byte(plainResp), stopAt.Add(200*time.Millisecond), stopAt.Add(201*time.Millisecond))
		closeReq()
		closeResp()

		if err := <-done; err != nil {
			t.Fatalf("recordV2: %v", err)
		}
		select {
		case got := <-mocks:
			if got.Spec.Fault != nil {
				t.Fatalf("answered pre-stop call erroneously recorded with Fault %+v", got.Spec.Fault)
			}
			if got.Spec.HTTPResp == nil || got.Spec.HTTPResp.StatusCode != 200 || got.Spec.HTTPResp.Body != `{"version": 4}` {
				t.Fatalf("unexpected answered mock response: %+v", got.Spec.HTTPResp)
			}
		default:
			t.Fatal("pre-stop answered call emitted no mock")
		}
	})

	t.Run("NoteStop RecordingStopAt takes precedence over SetStopBegunAt", func(t *testing.T) {
		h := &HTTP{Logger: zaptest.NewLogger(t)}
		sess, sendReq, closeReq, sendResp, closeResp, mocks := newTestSession(t)
		sess.Mgr = syncMock.New(nil)
		headReadAt := base.Add(2 * time.Second)
		noteStopAt := headReadAt.Add(openAtStopAfterHeadQuiet + 2*time.Second)
		otherStopAt := headReadAt.Add(openAtStopAfterHeadQuiet + 9*time.Second)
		sess.Mgr.NoteStop(noteStopAt)
		sess.SetStopBegunAt(func() time.Time { return otherStopAt })
		sess.MarkPeerEndedBy(fakeconn.FromDest, false, supervisor.EndAtStop)

		sendReq([]byte(ahWatchReq), base.Add(1*time.Second), base.Add(1*time.Second+time.Millisecond))
		sendResp([]byte(ahAnswers[0].head), headReadAt, headReadAt.Add(time.Millisecond))
		closeReq()
		closeResp()

		if err := h.recordV2(context.Background(), sess); err != nil {
			t.Fatalf("recordV2: %v", err)
		}
		select {
		case got := <-mocks:
			wantOpenAfterHead(t, got, ahAnswers[0])
			if !got.Spec.ResTimestampMock.Equal(noteStopAt) {
				t.Fatalf("ResTimestampMock = %v, want NoteStop instant %v (not SetStopBegunAt %v)", got.Spec.ResTimestampMock, noteStopAt, otherStopAt)
			}
		default:
			t.Fatal("expected watch OpenAtStop mock")
		}
	})

	for _, tc := range []struct {
		name string
		mark func(*supervisor.Session)
	}{
		{
			name: "pre-stop client cancel (EndMayBeFault)",
			mark: func(s *supervisor.Session) {
				s.MarkPeerEndedBy(fakeconn.FromClient, false, supervisor.EndMayBeFault)
			},
		},
		{
			name: "pre-stop upstream close without EndFollowedStop",
			mark: func(s *supervisor.Session) {
				s.MarkPeerEnded(fakeconn.FromDest, false)
			},
		},
	} {
		t.Run("SetStopBegunAt does not override "+tc.name, func(t *testing.T) {
			h := &HTTP{Logger: zaptest.NewLogger(t)}
			sess, sendReq, closeReq, sendResp, closeResp, mocks := newTestSession(t)
			sess.Mgr = syncMock.New(nil)
			headReadAt := base.Add(2 * time.Second)
			stopAt := headReadAt.Add(openAtStopAfterHeadQuiet + time.Second)
			sess.SetStopBegunAt(func() time.Time { return stopAt })
			tc.mark(sess)

			if streamEndedByStop(sess) {
				t.Fatalf("streamEndedByStop(sess) = true for %s with SetStopBegunAt; want false", tc.name)
			}
			if at, ok := streamEndedStopAt(sess); ok || !at.IsZero() {
				t.Fatalf("streamEndedStopAt(sess) = (%v, %v) for %s with SetStopBegunAt; want (zero, false)", at, ok, tc.name)
			}

			sendReq([]byte(ahWatchReq), base.Add(1*time.Second), base.Add(1*time.Second+time.Millisecond))
			sendResp([]byte(ahAnswers[0].head), headReadAt, headReadAt.Add(time.Millisecond))
			closeReq()
			closeResp()

			_ = h.recordV2(context.Background(), sess)
			select {
			case m := <-mocks:
				if m.Spec.Fault != nil && m.Spec.Fault.OpenAtStop {
					t.Fatalf("SetStopBegunAt erroneously overrode %s into OpenAtStop: %+v", tc.name, m.Spec.Fault)
				}
			default:
			}
		})
	}

	t.Run("pre-head open-at-stop watch uses SetStopBegunAt for ResTimestampMock", func(t *testing.T) {
		h := &HTTP{Logger: zaptest.NewLogger(t)}
		sess, sendReq, closeReq, _, closeResp, mocks := newTestSession(t)
		sess.Mgr = syncMock.New(nil)
		stopAt := base.Add(5 * time.Second)
		sess.SetStopBegunAt(func() time.Time { return stopAt })
		sess.MarkPeerEndedBy(fakeconn.FromDest, false, supervisor.EndAtStop)

		sendReq([]byte(ahWatchReq), base.Add(1*time.Second), base.Add(1*time.Second+time.Millisecond))
		closeReq()
		closeResp()

		if err := h.recordV2(context.Background(), sess); err != nil {
			t.Fatalf("recordV2: %v", err)
		}
		select {
		case got := <-mocks:
			if got.Spec.Fault == nil || !got.Spec.Fault.OpenAtStop || got.Spec.Fault.AfterHead {
				t.Fatalf("fault = %+v, want pre-head OpenAtStop", got.Spec.Fault)
			}
			if !got.Spec.ResTimestampMock.Equal(stopAt) {
				t.Fatalf("pre-head watch ResTimestampMock = %v, want stopAt %v", got.Spec.ResTimestampMock, stopAt)
			}
		default:
			t.Fatal("expected pre-head OpenAtStop mock")
		}
	})
}
