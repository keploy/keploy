//go:build linux || darwin || windows

package http

import (
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// U8: through the relay on real sockets, as the CLI flow runs: the app opens a
// long-poll watch, the recording's stop begins (c.stopBegun), the app closes
// its connection, and the upstream writes a late empty 200 that the closed
// client never takes (Session.EndedWhereClientStopped). The call must record
// as one mock with Fault{Kind: FaultTimeout, OpenAtStop: true} and no response.
func TestRecordV2_ThroughTheRelayOpenAtStopWithLateEmpty200(t *testing.T) {
	const watchReq = "GET /v1/buckets/app?watch=true HTTP/1.1\r\nHost: cfg.example\r\n\r\n"
	const lateEmpty200 = "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"

	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			c := newRelayedConn(t)
			c.start(t)

			write(t, c.app, c.src, watchReq)
			relayed(t, c.dest, watchReq)

			c.stopBegun.Store(true)
			if err := c.app.Close(); err != nil {
				t.Fatal(err)
			}
			awaitFIN(t, c.dest)

			if _, err := c.dest.Write([]byte(lateEmpty200)); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(10 * time.Second)
			for !c.sess.EndedWhereClientStopped() && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if !c.sess.EndedWhereClientStopped() {
				t.Fatal("the relay did not mark EndedWhereClientStopped for the late empty 200")
			}

			mocks := c.end(t)
			if len(mocks) != 1 {
				t.Fatalf("recorded %d mocks, want 1 open-at-stop watch mock", len(mocks))
			}
			m := mocks[0]
			wantFault(t, m, models.Fault{Kind: models.FaultTimeout, OpenAtStop: true})
			if m.Spec.HTTPReq == nil || m.Spec.HTTPReq.Method != "GET" || !strings.HasSuffix(m.Spec.HTTPReq.URL, "/v1/buckets/app?watch=true") {
				t.Fatalf("recorded request = %+v, want GET /v1/buckets/app?watch=true", m.Spec.HTTPReq)
			}
			if m.Spec.HTTPResp != nil && (m.Spec.HTTPResp.StatusCode != 0 || m.Spec.HTTPResp.Body != "") {
				t.Fatalf("recorded response = %+v, want no response for open-at-stop mock", m.Spec.HTTPResp)
			}
		})
	}
}

// U9: k8s auto-record stop path through the relay on real sockets: the app
// opens a long-poll watch, stop-begun is NEVER called, and BOTH sockets stay
// open across the recording stop (NoteStop). recordV2 must emit the OpenAtStop
// mock immediately while both sockets remain open, must not emit a duplicate
// when the socket later closes, and must keep HTTP/1 keep-alive framing intact
// if a late answer and subsequent request arrive on the still-open connection.
func TestRecordV2_ThroughTheRelayOpenAtStopWhileSocketsStayOpen(t *testing.T) {
	const watchReq = "GET /v1/buckets/app?watch=true HTTP/1.1\r\nHost: cfg.example\r\n\r\n"
	const lateResp = "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}"
	const nextReq = "GET /v1/buckets/app HTTP/1.1\r\nHost: cfg.example\r\n\r\n"
	const nextResp = "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\nnext"

	t.Run("emits OpenAtStop while sockets stay open and no duplicate on later close", func(t *testing.T) {
		c := newRelayedConn(t)
		c.start(t)

		write(t, c.app, c.src, watchReq)
		relayed(t, c.dest, watchReq)

		// Recording stops while app and upstream keep the socket open;
		// stop-begun is never called.
		c.mgr.NoteStop(time.Now())

		select {
		case m := <-c.mocks:
			wantFault(t, m, models.Fault{Kind: models.FaultTimeout, OpenAtStop: true})
			if m.Spec.HTTPReq == nil || !strings.HasSuffix(m.Spec.HTTPReq.URL, "/v1/buckets/app?watch=true") {
				t.Fatalf("recorded request = %+v, want GET /v1/buckets/app?watch=true", m.Spec.HTTPReq)
			}
			if m.Spec.HTTPResp != nil && (m.Spec.HTTPResp.StatusCode != 0 || m.Spec.HTTPResp.Body != "") {
				t.Fatalf("recorded response = %+v, want no response for open-at-stop mock", m.Spec.HTTPResp)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for OpenAtStop mock while watch socket stayed open")
		}

		// Later teardown closes the socket; no duplicate OpenAtStop mock may be emitted.
		rest := c.end(t)
		if len(rest) != 0 {
			t.Fatalf("expected 0 duplicate mocks on later close, got %d", len(rest))
		}
	})

	t.Run("keep-alive stays framed after NoteStop and post-stop call records normal answer", func(t *testing.T) {
		c := newRelayedConn(t)
		c.start(t)

		write(t, c.app, c.src, watchReq)
		relayed(t, c.dest, watchReq)

		c.mgr.NoteStop(time.Now())

		select {
		case m := <-c.mocks:
			wantFault(t, m, models.Fault{Kind: models.FaultTimeout, OpenAtStop: true})
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for OpenAtStop mock on NoteStop")
		}

		// Upstream eventually answers the watch on the still-open socket, and
		// the app sends a post-stop request (reqTs > stopAt) on the same
		// keep-alive connection.
		write(t, c.dest, c.dst, lateResp)
		relayed(t, c.app, lateResp)
		time.Sleep(2 * time.Millisecond)
		write(t, c.app, c.src, nextReq)
		relayed(t, c.dest, nextReq)
		write(t, c.dest, c.dst, nextResp)
		relayed(t, c.app, nextResp)

		rest := c.end(t)
		var sawNext bool
		for _, m := range rest {
			if m.Spec.HTTPReq != nil && strings.HasSuffix(m.Spec.HTTPReq.URL, "?watch=true") {
				t.Fatalf("unexpected second mock for already-emitted open-at-stop watch: fault=%+v resp=%+v", m.Spec.Fault, m.Spec.HTTPResp)
			}
			if m.Spec.HTTPReq != nil && strings.HasSuffix(m.Spec.HTTPReq.URL, "/v1/buckets/app") {
				if m.Spec.Fault != nil {
					t.Fatalf("post-stop answered request got unexpected fault: %+v", m.Spec.Fault)
				}
				if m.Spec.HTTPResp == nil || m.Spec.HTTPResp.Body != "next" {
					t.Fatalf("post-stop answered response = %+v, want body %q", m.Spec.HTTPResp, "next")
				}
				sawNext = true
			}
		}
		if !sawNext {
			t.Fatalf("expected post-stop keep-alive request /v1/buckets/app to be recorded cleanly, got %d mocks", len(rest))
		}
	})
}

// TestNoAnsweredTwinAfterOpenAtStopEmit verifies that once NoteStop wakes
// recordV2 and emits an OpenAtStop mock for an open watch, a response arriving
// later on the still-open connection is read for framing only and never emits
// a second answered twin mock.
func TestNoAnsweredTwinAfterOpenAtStopEmit(t *testing.T) {
	const watchReq = "GET /v1/buckets/app?watch=true HTTP/1.1\r\nHost: cfg.example\r\n\r\n"
	const lateResp = "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}"

	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			c := newRelayedConn(t)
			c.start(t)
			write(t, c.app, c.src, watchReq)
			relayed(t, c.dest, watchReq)
			c.mgr.NoteStop(time.Now())

			var all []*models.Mock
			select {
			case m := <-c.mocks:
				wantFault(t, m, models.Fault{Kind: models.FaultTimeout, OpenAtStop: true})
				all = append(all, m)
			case <-time.After(5 * time.Second):
				t.Fatal("no OpenAtStop mock on NoteStop")
			}

			write(t, c.dest, c.dst, lateResp)
			relayed(t, c.app, lateResp)
			all = append(all, c.end(t)...)

			var watch, answered int
			for _, m := range all {
				if m.Spec.HTTPReq != nil && strings.HasSuffix(m.Spec.HTTPReq.URL, "?watch=true") {
					watch++
					if m.Spec.Fault == nil || !m.Spec.Fault.OpenAtStop {
						answered++
					}
				}
			}
			if watch != 1 || answered != 0 {
				t.Fatalf("watch request recorded %d times (%d answered twins), want once open-at-stop", watch, answered)
			}
		})
	}
}

// TestOpenAtStopPerSessionBudgetCap verifies that openAtStopBudget caps emitted
// open-at-stop mocks per recording session at maxOpenAtStopMocksPerSession.
func TestOpenAtStopPerSessionBudgetCap(t *testing.T) {
	h := &HTTP{}
	key := make(chan struct{})
	var admitted, skipped int
	for i := 0; i < maxOpenAtStopMocksPerSession+10; i++ {
		if h.takeOpenAtStopSlot(key) {
			admitted++
		} else {
			skipped++
		}
	}
	if admitted != maxOpenAtStopMocksPerSession || skipped != 10 {
		t.Fatalf("admitted=%d skipped=%d, want %d and 10", admitted, skipped, maxOpenAtStopMocksPerSession)
	}
	// A fresh recording session key gets its own independent budget.
	key2 := make(chan struct{})
	if !h.takeOpenAtStopSlot(key2) {
		t.Fatal("fresh recording session should have a fresh open-at-stop budget")
	}
}
