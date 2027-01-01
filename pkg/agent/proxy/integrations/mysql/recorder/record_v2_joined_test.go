package recorder

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/directive"
)

// These tests are for the connection pool wedge: a MySQL connection that was
// authenticated before the capture began (a pre-warmed pool's, joined
// mid-stream) sends its next command as its first captured packet, with
// sequence id 0. The relay holds the client's writes (ClientWritesHeld) until
// the parser decides they may go upstream. The parser used to read the server's
// greeting first and then decode the held command as a HandshakeResponse41:
// the server, which has seen nothing of the client's, cannot answer the auth
// exchange that follows, so the parser waited for it while the command stayed
// held. The application waited for its answer, kept its pooled connection
// checked out, and the pool exhausted (HikariCP's "Connection is not
// available").
//
// The parser must instead see the command for what it is (sequence id 0),
// release the hold so the application's traffic is not held up, and end this
// connection's recording gracefully.

// answerHeldDirective stands in for the relay: it takes one directive from
// h.dirs, reports its kind, and acks it OK. A relay that never gets a
// directive reports nothing (the channel is closed after the timeout).
func answerHeldDirective(t *testing.T, h *v2Harness, within time.Duration) <-chan directive.Kind {
	t.Helper()
	taken := make(chan directive.Kind, 1)
	go func() {
		defer close(taken)
		select {
		case d := <-h.dirs:
			taken <- d.Kind
			h.acks <- directive.Ack{Kind: d.Kind, OK: true}
		case <-time.After(within):
		}
	}()
	return taken
}

// runRecordV2Bounded runs RecordV2 and reports its result, or finished=false
// if it was still running after wait. The streams are ended so a wedged run
// returns.
func runRecordV2Bounded(t *testing.T, h *v2Harness, wait time.Duration) (err error, finished bool) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- recordV2NoPanic(t, context.Background(), h.logger, h.sess) }()
	select {
	case err = <-done:
		h.closeStreams()
		return err, true
	case <-time.After(wait):
		h.closeStreams()
		return <-done, false
	}
}

func TestRecordV2_JoinedPooledConnectionIsReleasedAndSkipped(t *testing.T) {
	base := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		// greeting is whether the server's HandshakeV10 was captured. A
		// connection joined mid-stream has none of its own, but the probe
		// path can supply one from a fresh upstream dial.
		greeting bool
		// first is the client's first captured packet. It is a command
		// (sequence id 0) in every case: a COM_QUERY, or a packet that
		// decodes as a HandshakeResponse41 to show that the sequence id,
		// not a lucky decode, is what tells a command from a handshake.
		first []byte
	}{
		{
			name:  "command without greeting",
			first: cannedCOMQuery(t, 0, "SELECT 1"),
		},
		{
			name:     "command with greeting",
			greeting: true,
			first:    cannedCOMQuery(t, 0, "SELECT 1"),
		},
		{
			name:     "command that decodes as a handshake response",
			greeting: true,
			first:    cannedHandshakeResponse41(t, 0, false),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetWarnLimiters()
			h := newV2Harness(t)
			h.sess.ClientWritesHeld = true
			if tc.greeting {
				h.pushDest(cannedHandshakeV10(t), base)
			}
			h.pushClient(tc.first, base.Add(time.Millisecond))

			taken := answerHeldDirective(t, h, 5*time.Second)

			err, finished := runRecordV2Bounded(t, h, 2*time.Second)
			if !finished {
				t.Fatal("RecordV2 did not return within 2 s: the connection is wedged while the client's command is held")
			}
			if err != nil {
				t.Fatalf("RecordV2 = %v; want the joined connection skipped silently", err)
			}
			if k, ok := <-taken; !ok || k != directive.KindReleaseClient {
				t.Fatalf("relay took %v (taken: %v); want %v: the client's command must be released", k, ok, directive.KindReleaseClient)
			}
			if n := len(h.mocks); n != 0 {
				t.Fatalf("%d mock(s) recorded; want none: the connection was authenticated before the capture began", n)
			}
		})
	}
}

// A held connection whose greeting the capture missed (joined mid-handshake):
// the client's HandshakeResponse41 is complete and needs no TLS decision, so
// the hold must be released even while the parser still waits for the greeting.
// Otherwise the application is held behind a hold nothing releases until the
// parser is retired.
func TestRecordV2_HeldHandshakeReleasesTheHoldBeforeTheGreeting(t *testing.T) {
	resetWarnLimiters()
	h := newV2Harness(t)
	h.sess.ClientWritesHeld = true
	h.pushClient(cannedHandshakeResponse41(t, 1, false), time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC))

	taken := answerHeldDirective(t, h, 5*time.Second)
	done := make(chan error, 1)
	go func() { done <- recordV2NoPanic(t, context.Background(), h.logger, h.sess) }()

	select {
	case k, ok := <-taken:
		if !ok || k != directive.KindReleaseClient {
			t.Fatalf("relay took %v (taken: %v); want %v: a plaintext handshake response must not stay held", k, ok, directive.KindReleaseClient)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the relay was not asked to release the client's writes within 2 s: the application is held while the parser waits for a greeting the capture missed")
	}
	h.closeStreams()
	if err := <-done; err != nil {
		t.Fatalf("RecordV2 = %v; want a silent end after the streams' end", err)
	}
}

// N pooled connections joined mid-stream at once: none may wedge the recording.
// Each is its own connection (its own harness), as a pool's are.
func TestRecordV2_NJoinedPooledConnectionsDoNotWedge(t *testing.T) {
	const n = 12
	resetWarnLimiters()
	base := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	type conn struct {
		h     *v2Harness
		taken <-chan directive.Kind
	}
	conns := make([]conn, n)
	for i := range conns {
		h := newV2Harness(t)
		h.sess.ClientWritesHeld = true
		h.pushClient(cannedCOMQuery(t, 0, "SELECT 1"), base.Add(time.Millisecond))
		conns[i] = conn{h: h, taken: answerHeldDirective(t, h, 10*time.Second)}
	}

	errs := make([]error, n)
	done := make(chan int, n)
	for i := range conns {
		go func(i int) {
			errs[i] = recordV2NoPanic(t, context.Background(), conns[i].h.logger, conns[i].h.sess)
			done <- i
		}(i)
	}

	returned := 0
	deadline := time.After(5 * time.Second)
	for returned < n {
		select {
		case <-done:
			returned++
		case <-deadline:
			for i := range conns {
				conns[i].h.closeStreams()
			}
			for returned < n {
				<-done
				returned++
			}
			t.Fatalf("pooled connections still wedged after 5 s; want every one released and skipped")
		}
	}

	for i := range conns {
		h := conns[i].h
		h.closeStreams()
		if errs[i] != nil {
			t.Errorf("connection %d: RecordV2 = %v; want the joined connection skipped silently", i, errs[i])
		}
		if k, ok := <-conns[i].taken; !ok || k != directive.KindReleaseClient {
			t.Errorf("connection %d: relay took %v (taken: %v); want %v", i, k, ok, directive.KindReleaseClient)
		}
		if n := len(h.mocks); n != 0 {
			t.Errorf("connection %d: %d mock(s) recorded; want none", i, n)
		}
	}
}
