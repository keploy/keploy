//go:build linux

package http

import (
	"context"
	"io"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// Through the relay on real sockets, as the proxy records: a long-poll (a
// config watch) whose upstream sent the answer's head, and perhaps part of
// its body, at once and held the rest, still held when the recording
// stopped. It is recorded as a timeout after the head, with the bytes the
// upstream sent, and replay sends those bytes and holds the call until the
// application closes it, as the upstream did. Before, the stop's cut of the
// body failed its decode and the call was left out, and replay had no mock
// for it.

const watchReq = "GET /v1/buckets/app-config?watch=true HTTP/1.1\r\nHost: config.internal\r\n\r\n"

// recordHeldAtStop records watchReq answered with sent, which the upstream
// then holds, until the recording stops.
func recordHeldAtStop(t *testing.T, sent string) []*models.Mock {
	t.Helper()
	old := pendingAtStopMin
	pendingAtStopMin = 50 * time.Millisecond
	t.Cleanup(func() { pendingAtStopMin = old })

	c := newRelayedConn(t)
	c.start(t)
	write(t, c.app, c.src, watchReq)
	relayed(t, c.dest, watchReq)
	write(t, c.dest, c.dst, sent)
	relayed(t, c.app, sent)
	// The upstream holds the rest; the recording stops past the threshold.
	time.Sleep(4 * pendingAtStopMin)
	done := make(chan struct{})
	close(done)
	c.sess.RecordingDone = done
	c.stopBegun.Store(true)
	c.stopRelay()
	<-c.relayDone
	mocks, err := c.finish(t)
	if err != nil {
		t.Fatalf("recordV2 = %v, want nil: a long-poll held at the stop is recorded, not a decode error", err)
	}
	return mocks
}

func TestRecordV2_LongPollHeadSentHeldAtStopIsRecordedAsATimeoutAfterTheHead(t *testing.T) {
	for _, tc := range []struct {
		name      string
		head      string
		body      string
		wantChunk bool
		wantLen   int64
	}{
		{"chunked, no body yet", "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n", "", true, 0},
		{"chunked, a first chunk sent", "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n", "5\r\n{\"v\":\r\n", true, 0},
		{"a Content-Length, part of the body sent", "HTTP/1.1 200 OK\r\nContent-Length: 20\r\n\r\n", "01234", false, 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mocks := recordHeldAtStop(t, tc.head+tc.body)
			m := oneMock(t, mocks, nil)
			f := m.Spec.Fault
			if f == nil || f.Kind != models.FaultTimeout || !f.AfterHead || f.AppEndedFirst || f.BodyBytes != int64(len(tc.body)) {
				t.Fatalf("recorded fault %+v; want a timeout after the head with %d body bytes, the application not ending it", f, len(tc.body))
			}
			if err := f.Validate(); err != nil {
				t.Fatalf("recorded fault does not validate: %v", err)
			}
			if m.Spec.HTTPReq == nil || m.Spec.HTTPReq.URLParams["watch"] != "true" {
				t.Fatalf("recorded request %+v; want the watch", m.Spec.HTTPReq)
			}
			if m.Spec.HTTPResp == nil || m.Spec.HTTPResp.StatusCode != 200 || m.Spec.HTTPResp.Body != tc.body {
				t.Fatalf("recorded response %+v; want the 200's head and the body bytes sent (%q)", m.Spec.HTTPResp, tc.body)
			}

			// Replay sends the head and the bytes, then holds the call until
			// the application closes it.
			h := &HTTP{Logger: zap.NewNop()}
			app, served := loopback(t)
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			returned := make(chan error, 1)
			go func() { _, err := h.EnactFault(ctx, served, m); returned <- err }()
			_ = app.SetReadDeadline(time.Now().Add(5 * time.Second))
			buf := make([]byte, 4096)
			var got []byte
			for len(got) < len(tc.head)+len(tc.body) {
				n, err := app.Read(buf)
				got = append(got, buf[:n]...)
				if err != nil {
					t.Fatalf("the application read %q, then %v; want the head and the body bytes", got, err)
				}
			}
			if string(got[len(got)-len(tc.body):]) != tc.body || string(got[:9]) != "HTTP/1.1 " {
				t.Fatalf("the application read %q; want the recorded head then %q", got, tc.body)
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
		})
	}
}

// A call the stop cut short moments after its upstream last sent anything is
// left as before: not a long-poll.
func TestRecordV2_AnswerInFlightAtStopIsNotATimeout(t *testing.T) {
	c := newRelayedConn(t)
	c.start(t)
	const head = "HTTP/1.1 200 OK\r\nContent-Length: 20\r\n\r\n"
	write(t, c.app, c.src, watchReq)
	relayed(t, c.dest, watchReq)
	write(t, c.dest, c.dst, head+"01234")
	relayed(t, c.app, head+"01234")
	done := make(chan struct{})
	close(done)
	c.sess.RecordingDone = done
	c.stopBegun.Store(true)
	c.stopRelay()
	<-c.relayDone
	mocks, _ := c.finish(t)
	for _, m := range mocks {
		if m.Spec.Fault != nil {
			t.Errorf("recorded fault %v, want none: the answer was still coming at the stop", m.Spec.Fault)
		}
	}
}
