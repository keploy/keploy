package http

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

type wireLogEvent struct {
	name         string
	kind         string
	phase        string
	writtenBytes int64
	wireDigest   string
	complete     bool
}

// stubStartupTracker mirrors MockManager's StartupServeTracker contract
// (in-flight claim, permanent seal on complete=true, bounded incomplete logs
// up to maxIncomplete while releasing in-flight so a later retry can log
// complete=true).
type stubStartupTracker struct {
	integrations.MockMemDb
	mu            sync.Mutex
	phase         string
	maxIncomplete int
	completed     map[string]struct{}
	inFlight      map[string]struct{}
	incomplete    map[string]int
	events        []wireLogEvent
}

func newStubStartupTracker(phase string, maxIncomplete int) *stubStartupTracker {
	return &stubStartupTracker{
		phase:         phase,
		maxIncomplete: maxIncomplete,
		completed:     make(map[string]struct{}),
		inFlight:      make(map[string]struct{}),
		incomplete:    make(map[string]int),
	}
}

func (s *stubStartupTracker) ClaimStartupWireLog(name string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, done := s.completed[name]; done {
		return "", false
	}
	if _, active := s.inFlight[name]; active {
		return "", false
	}
	s.inFlight[name] = struct{}{}
	return s.phase, true
}

func (s *stubStartupTracker) LogStartupWireServed(name, kind, phase string, writtenBytes int64, wireDigest string, complete bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.inFlight, name)
	if complete {
		s.completed[name] = struct{}{}
	} else {
		if s.incomplete[name] >= s.maxIncomplete {
			return
		}
		s.incomplete[name]++
	}
	s.events = append(s.events, wireLogEvent{
		name:         name,
		kind:         kind,
		phase:        phase,
		writtenBytes: writtenBytes,
		wireDigest:   wireDigest,
		complete:     complete,
	})
}

var _ integrations.StartupServeTracker = (*stubStartupTracker)(nil)

type stubWriteConn struct {
	net.Conn
	maxWrite int
	failErr  error
	buf      bytes.Buffer
}

func (c *stubWriteConn) Write(p []byte) (int, error) {
	if c.failErr == nil {
		return c.buf.Write(p)
	}
	rem := c.maxWrite - c.buf.Len()
	if rem <= 0 {
		return 0, c.failErr
	}
	if len(p) <= rem {
		return c.buf.Write(p)
	}
	n, _ := c.buf.Write(p[:rem])
	return n, c.failErr
}

func testWireDigest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestStartupWireTee_IncompleteReleaseAndBoundedRetry(t *testing.T) {
	payload := []byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\n\r\n" + strings.Repeat("wire-payload-", 200))
	stub := &models.Mock{Name: "mock-boot-http1", Kind: models.HTTP}

	t.Run("reset_then_good_retry_then_third_silent", func(t *testing.T) {
		tracker := newStubStartupTracker("boot", 3)

		// Serve 1: partial write + reset (complete=false)
		c1 := &stubWriteConn{maxWrite: 1500, failErr: errors.New("connection reset by peer")}
		tee1, w1 := beginStartupWireTee(tracker, c1, stub)
		if tee1 == nil {
			t.Fatal("first serve did not claim wire tee")
		}
		n1, err1 := w1.Write(payload)
		if err1 == nil || n1 != 1500 {
			t.Fatalf("first write got (%d, %v), want (1500, reset err)", n1, err1)
		}
		tee1.finish(false)
		// Double finish must be idempotent.
		tee1.finish(false)

		// Serve 2: retry succeeds (complete=true)
		c2 := &stubWriteConn{}
		tee2, w2 := beginStartupWireTee(tracker, c2, stub)
		if tee2 == nil {
			t.Fatal("retry serve after incomplete write did not claim wire tee")
		}
		n2, err2 := w2.Write(payload)
		if err2 != nil || n2 != len(payload) {
			t.Fatalf("second write got (%d, %v), want (%d, nil)", n2, err2, len(payload))
		}
		tee2.finish(true)

		// Serve 3: already completed in this epoch -> no claim, zero wrap.
		c3 := &stubWriteConn{}
		tee3, w3 := beginStartupWireTee(tracker, c3, stub)
		if tee3 != nil || w3 != c3 {
			t.Fatalf("third serve after complete write unexpectedly claimed tee: tee=%v", tee3)
		}

		if len(tracker.events) != 2 {
			t.Fatalf("got %d wire log events, want 2: %+v", len(tracker.events), tracker.events)
		}
		ev0, ev1 := tracker.events[0], tracker.events[1]
		if ev0.complete || ev0.writtenBytes != 1500 || ev0.wireDigest != testWireDigest(payload[:1500]) {
			t.Fatalf("event[0] mismatch: %+v", ev0)
		}
		if !ev1.complete || ev1.writtenBytes != int64(len(payload)) || ev1.wireDigest != testWireDigest(payload) {
			t.Fatalf("event[1] mismatch: %+v", ev1)
		}
	})

	t.Run("five_resets_bounded_to_three_then_good_retry_logs", func(t *testing.T) {
		tracker := newStubStartupTracker("boot", 3)

		for i := 0; i < 5; i++ {
			c := &stubWriteConn{maxWrite: 1200, failErr: errors.New("connection reset by peer")}
			tee, w := beginStartupWireTee(tracker, c, stub)
			if tee == nil {
				t.Fatalf("reset attempt %d did not claim wire tee", i+1)
			}
			_, _ = w.Write(payload)
			tee.finish(false)
		}
		if len(tracker.events) != 3 {
			t.Fatalf("5 consecutive resets emitted %d events, want 3", len(tracker.events))
		}

		// 6th serve succeeds -> must claim and emit complete=true!
		cGood := &stubWriteConn{}
		teeGood, wGood := beginStartupWireTee(tracker, cGood, stub)
		if teeGood == nil {
			t.Fatal("good retry after 5 resets did not claim wire tee")
		}
		if _, err := wGood.Write(payload); err != nil {
			t.Fatalf("good retry write failed: %v", err)
		}
		teeGood.finish(true)

		// 7th serve must be silent.
		cAfter := &stubWriteConn{}
		if teeAfter, _ := beginStartupWireTee(tracker, cAfter, stub); teeAfter != nil {
			t.Fatal("serve after complete=true unexpectedly claimed wire tee")
		}

		if len(tracker.events) != 4 {
			t.Fatalf("got %d total events, want 4 (3 incomplete + 1 complete): %+v", len(tracker.events), tracker.events)
		}
		for i := 0; i < 3; i++ {
			if tracker.events[i].complete || tracker.events[i].writtenBytes != 1200 {
				t.Fatalf("event[%d] mismatch: %+v", i, tracker.events[i])
			}
		}
		last := tracker.events[3]
		if !last.complete || last.writtenBytes != int64(len(payload)) || last.wireDigest != testWireDigest(payload) {
			t.Fatalf("final complete event mismatch: %+v", last)
		}
	})
}
