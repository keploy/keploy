package generic

import (
	"bytes"
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pUtil "go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// TestLargeRequestStreamedPastQuietWindowIsAnsweredWhole verifies that a
// multi-MiB generic TCP request that takes longer than quietWindow (10 ms) to
// stream across the socket — or stalls mid-transfer under container CFS quota
// throttling even below 1 MiB (e.g. 512 KiB) or across consecutive pauses — is
// read whole and answered cleanly in both switch_off and switch_on modes.
func TestLargeRequestStreamedPastQuietWindowIsAnsweredWhole(t *testing.T) {
	req16M := varied(16<<20, true)

	runStream := func(t *testing.T, payload []byte, paceEvery int, paceSleep time.Duration, wrap func(net.Conn) net.Conn) {
		t.Helper()
		recorded := recordedAs("mock-bulk", payload)
		recorded.TestModeInfo.IsFiltered = true
		recorded.Spec.GenericResponses = []models.Payload{{
			Message: []models.OutputBinary{{Type: models.String, Data: "BIGOK"}},
		}}
		store := eofStore{mocks: []*models.Mock{
			recordedExchange("mock-ping", "PING", "PONG"),
			recorded,
			recordedExchange("mock-after", "AFTER", "AFTEROK"),
		}}

		app, proxySide := tcpPair(t)
		var conn net.Conn = proxySide
		if wrap != nil {
			conn = wrap(proxySide)
		}
		core, logs := observer.New(zapcore.WarnLevel)
		done := make(chan error, 1)
		go func() {
			done <- decodeGeneric(context.Background(), zap.New(core), []byte("PING"), conn, nil, store, models.OutgoingOptions{})
		}()

		readAnswer(t, app, "PONG")

		wrote := make(chan error, 1)
		go func() {
			if paceEvery <= 0 {
				_, err := app.Write(payload)
				wrote <- err
				return
			}
			for off := 0; off < len(payload); off += paceEvery {
				end := min(off+paceEvery, len(payload))
				if _, err := app.Write(payload[off:end]); err != nil {
					wrote <- err
					return
				}
				if end < len(payload) && paceSleep > 0 {
					time.Sleep(paceSleep)
				}
			}
			wrote <- nil
		}()

		readAnswer(t, app, "BIGOK")
		if err := <-wrote; err != nil {
			t.Fatalf("app.Write(%d bytes) failed: %v", len(payload), err)
		}
		if _, err := app.Write([]byte("AFTER")); err != nil {
			t.Fatalf("write AFTER: %v", err)
		}
		readAnswer(t, app, "AFTEROK")
		if never := logs.FilterMessageSnippet("never paused").Len(); never != 0 {
			t.Fatalf("legitimate bulk stream logged %d 'never paused' warnings", never)
		}
		_ = app.Close()
		awaitEnd(t, done, "a connection the application closed")
	}

	t.Run("continuous 16 MiB stream taking ~25 ms (~640 MiB/s)", func(t *testing.T) {
		eachSwitch(t, func(t *testing.T) {
			runStream(t, req16M, 256<<10, 400*time.Microsecond, nil)
		})
	})

	t.Run("continuous 4 MiB string stream in 16 KiB chunks past quietWindow", func(t *testing.T) {
		req4M := varied(4<<20, false)
		eachSwitch(t, func(t *testing.T) {
			runStream(t, req4M, 16<<10, 100*time.Microsecond, nil)
		})
	})

	t.Run("CFS freeze at 512 KiB of 16 MiB (no 1 MiB threshold)", func(t *testing.T) {
		eachSwitch(t, func(t *testing.T) {
			var fc *cfsFreezeConn
			runStream(t, req16M, 0, 0, func(c net.Conn) net.Conn {
				fc = &cfsFreezeConn{Conn: c, freezeAt: 512 << 10, freezeDur: 30 * time.Millisecond, freezes: 1}
				return fc
			})
			fc.mu.Lock()
			got := fc.froze
			fc.mu.Unlock()
			if got != 1 {
				t.Fatalf("expected 1 injected CFS freeze at 512 KiB, got %d", got)
			}
		})
	})

	t.Run("refilling sender of 4 MiB recorded request past CFS freeze is not cut off at readOnLimit", func(t *testing.T) {
		req4M := varied(4<<20, true)
		const held = 64 << 10
		eachSwitch(t, func(t *testing.T) {
			recorded := recordedAs("mock-refill-4m", req4M)
			recorded.TestModeInfo.IsFiltered = true
			recorded.Spec.GenericResponses = []models.Payload{{
				Message: []models.OutputBinary{{Type: models.String, Data: "BIGOK"}},
			}}
			store := eofStore{mocks: []*models.Mock{
				recorded,
				recordedExchange("mock-after", "AFTER", "AFTEROK"),
			}}

			app, proxySide := tcpPair(t)
			conn := &refillingPayloadConn{
				Conn:    proxySide,
				payload: req4M,
				cut:     512 << 10,
				held:    held,
			}
			core, logs := observer.New(zapcore.WarnLevel)
			done := make(chan error, 1)
			go func() {
				done <- decodeGeneric(context.Background(), zap.New(core), nil, conn, nil, store, models.OutgoingOptions{})
			}()

			if _, err := app.Write(req4M[len(req4M)-held:]); err != nil {
				t.Fatalf("write tail: %v", err)
			}
			readAnswer(t, app, "BIGOK")

			conn.mu.Lock()
			looked := conn.looked
			conn.mu.Unlock()
			if !looked {
				t.Fatal("expected parser to enter look/read-on path after CFS freeze")
			}
			if never := logs.FilterMessageSnippet("never paused").Len(); never != 0 {
				t.Fatalf("legitimate 4 MiB recorded request logged %d 'never paused' warnings", never)
			}

			if _, err := app.Write([]byte("AFTER")); err != nil {
				t.Fatalf("write AFTER: %v", err)
			}
			readAnswer(t, app, "AFTEROK")
			_ = app.Close()
			awaitEnd(t, done, "a connection the application closed")
		})
	})

	t.Run("consecutive double CFS freeze at 512 KiB with zero progress on second timeout", func(t *testing.T) {
		eachSwitch(t, func(t *testing.T) {
			var fc *cfsFreezeConn
			runStream(t, req16M, 0, 0, func(c net.Conn) net.Conn {
				fc = &cfsFreezeConn{Conn: c, freezeAt: 512 << 10, freezeDur: 20 * time.Millisecond, freezes: 2}
				return fc
			})
			fc.mu.Lock()
			got := fc.froze
			fc.mu.Unlock()
			if got != 2 {
				t.Fatalf("expected 2 consecutive injected CFS freezes at 512 KiB, got %d", got)
			}
		})
	})

	t.Run("socket empties mid-transfer after CFS freeze at 512 KiB before remaining 14 MiB arrives", func(t *testing.T) {
		eachSwitch(t, func(t *testing.T) {
			recorded := recordedAs("mock-drain-resume", req16M)
			recorded.TestModeInfo.IsFiltered = true
			recorded.Spec.GenericResponses = []models.Payload{{
				Message: []models.OutputBinary{{Type: models.String, Data: "BIGOK"}},
			}}
			store := eofStore{mocks: []*models.Mock{
				recordedExchange("mock-ping", "PING", "PONG"),
				recorded,
				recordedExchange("mock-after", "AFTER", "AFTEROK"),
			}}

			app, proxySide := tcpPair(t)
			fc := &cfsFreezeConn{Conn: proxySide, freezeAt: 512 << 10, freezeDur: 25 * time.Millisecond, freezes: 1}
			core, logs := observer.New(zapcore.WarnLevel)
			done := make(chan error, 1)
			go func() {
				done <- decodeGeneric(context.Background(), zap.New(core), []byte("PING"), fc, nil, store, models.OutgoingOptions{})
			}()
			readAnswer(t, app, "PONG")

			wrote := make(chan error, 1)
			go func() {
				// Write 1.5 MiB (fits in SO_RCVBUF), wait 30 ms so the parser
				// hits the CFS freeze at 512 KiB and drains the remaining 1 MiB
				// (entering drained=true while totalRead < maxRecorded), then
				// write the remaining 14.5 MiB within quietWindow.
				if _, err := app.Write(req16M[:1536<<10]); err != nil {
					wrote <- err
					return
				}
				time.Sleep(30 * time.Millisecond)
				_, err := app.Write(req16M[1536<<10:])
				wrote <- err
			}()

			readAnswer(t, app, "BIGOK")
			if err := <-wrote; err != nil {
				t.Fatalf("app.Write failed: %v", err)
			}
			if _, err := app.Write([]byte("AFTER")); err != nil {
				t.Fatalf("write AFTER: %v", err)
			}
			readAnswer(t, app, "AFTEROK")
			if never := logs.FilterMessageSnippet("never paused").Len(); never != 0 {
				t.Fatalf("unexpected 'never paused' warning count: %d", never)
			}
			_ = app.Close()
			awaitEnd(t, done, "a connection the application closed")
		})
	})
}

// cfsFreezeConn simulates one or more consecutive container CFS quota pauses
// once freezeAt bytes have been read: each freeze sleeps past quietWindow and
// returns timedOut while unread bytes remain queued in the socket. With
// freezes == 2, the second freeze fires with zero bytes read since the first
// timeout (readInWindow == 0, UnreadBytes > 0).
type cfsFreezeConn struct {
	net.Conn
	freezeAt  int
	freezeDur time.Duration
	freezes   int
	mu        sync.Mutex
	readBytes int
	froze     int
}

func (c *cfsFreezeConn) NetConn() net.Conn { return c.Conn }

func (c *cfsFreezeConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	doFreeze := c.froze < c.freezes && c.readBytes >= c.freezeAt
	if doFreeze {
		c.froze++
	}
	c.mu.Unlock()
	if doFreeze {
		time.Sleep(c.freezeDur)
		return 0, timedOut
	}
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.mu.Lock()
		c.readBytes += n
		c.mu.Unlock()
	}
	return n, err
}

// refillingPayloadConn serves a recorded payload whose sender refills the
// socket on every read once the parser enters the post-window look path: reads
// up to cut come from payload, then Read waits past the deadline while held
// tail bytes sit unread in the real TCP socket so the parser enters look mode.
// Subsequent reads serve the remaining prefix from payload without draining the
// socket (keeping UnreadBytes constant so readOn climbs past lookTotal +
// readOnLimit), then hand off to c.Conn to drain the final held tail bytes.
type refillingPayloadConn struct {
	net.Conn
	payload []byte
	cut     int
	held    int

	mu       sync.Mutex
	pos      int
	looked   bool
	deadline time.Time
}

func (c *refillingPayloadConn) NetConn() net.Conn {
	c.mu.Lock()
	if !c.looked && c.pos >= c.cut {
		c.looked = true
	}
	c.mu.Unlock()
	return c.Conn
}

func (c *refillingPayloadConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return c.Conn.SetReadDeadline(t)
}

func (c *refillingPayloadConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	pos, looked, deadline := c.pos, c.looked, c.deadline
	c.mu.Unlock()
	tailStart := len(c.payload) - c.held
	if looked && pos >= tailStart {
		return c.Conn.Read(p)
	}
	if !looked && pos >= c.cut {
		if !until(func() bool { return time.Now().After(deadline) && pUtil.UnreadBytes(c.Conn) >= int64(c.held) }) {
			return 0, errors.New("socket never held the request tail")
		}
		return 0, timedOut
	}
	limit := tailStart
	if !looked {
		limit = c.cut
	}
	n := min(len(p), limit-pos)
	copy(p[:n], c.payload[pos:pos+n])
	c.mu.Lock()
	c.pos += n
	c.mu.Unlock()
	return n, nil
}

// TestPipelinedRequestsDoNotMergePastRecordedLength verifies that a pipelined
// request A (4 KiB, then +7 ms another 4 KiB = 8 KiB) followed by B (+6 ms)
// is NOT merged into one miss when the session's largest recorded generic
// request is 8 KiB.
func TestPipelinedRequestsDoNotMergePastRecordedLength(t *testing.T) {
	reqA := varied(8<<10, true)
	reqB := varied(4<<10, false)

	eachSwitch(t, func(t *testing.T) {
		mockA := recordedAs("mock-a", reqA)
		mockA.TestModeInfo.IsFiltered = true
		mockA.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "AOK"}}}}
		mockB := recordedAs("mock-b", reqB)
		mockB.TestModeInfo.IsFiltered = true
		mockB.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "BOK"}}}}

		store := eofStore{mocks: []*models.Mock{
			recordedExchange("mock-ping", "PING", "PONG"),
			mockA,
			mockB,
		}}

		app, proxySide := tcpPair(t)
		done := make(chan error, 1)
		go func() {
			done <- decodeGeneric(context.Background(), zap.NewNop(), []byte("PING"), proxySide, nil, store, models.OutgoingOptions{})
		}()
		readAnswer(t, app, "PONG")

		if _, err := app.Write(reqA[:4<<10]); err != nil {
			t.Fatalf("write A part 1: %v", err)
		}
		time.Sleep(7 * time.Millisecond)
		if _, err := app.Write(reqA[4<<10:]); err != nil {
			t.Fatalf("write A part 2: %v", err)
		}
		time.Sleep(6 * time.Millisecond)
		if _, err := app.Write(reqB); err != nil {
			t.Fatalf("write B: %v", err)
		}

		readAnswer(t, app, "AOK")
		readAnswer(t, app, "BOK")
		_ = app.Close()
		awaitEnd(t, done, "a connection the application closed")
	})
}

type countingConn struct {
	net.Conn
	bytesRead atomic.Int64
}

func (c *countingConn) NetConn() net.Conn { return c.Conn }

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.bytesRead.Add(int64(n))
	}
	return n, err
}

// TestUnboundedStreamBoundedByLargestRecordedGenericMock verifies that an
// unbounded fast or slow stream cannot grow past the largest recorded generic
// request in the session store (preserving constant memory instead of a flat
// multi-hundred-MiB cap).
func TestUnboundedStreamBoundedByLargestRecordedGenericMock(t *testing.T) {
	t.Run("fast 64 KiB/200 us firehose stops near 256 KiB recorded bound", func(t *testing.T) {
		eachSwitch(t, func(t *testing.T) {
			app, proxySide := tcpPair(t)
			cc := &countingConn{Conn: proxySide}
			done := make(chan error, 1)
			go func() {
				done <- decodeGeneric(context.Background(), zap.NewNop(), []byte("PING"), cc, nil, bigStore(256<<10), models.OutgoingOptions{})
			}()
			readAnswer(t, app, "PONG")

			start := time.Now()
			stop, wrote := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(wrote)
				chunk := bytes.Repeat([]byte("Z"), 64<<10)
				for {
					select {
					case <-stop:
						return
					default:
					}
					if _, err := app.Write(chunk); err != nil {
						return
					}
					time.Sleep(200 * time.Microsecond)
				}
			}()
			t.Cleanup(func() { close(stop); _ = app.Close(); <-wrote })
			awaitMiss(t, done)

			elapsed := time.Since(start)
			gotBytes := cc.bytesRead.Load()
			// Must terminate well below a flat 256 MiB / multi-second runaway:
			// largest recorded mock is 256 KiB (+ at most SO_RCVBUF + readOnLimit).
			if elapsed > 2*time.Second {
				t.Fatalf("unbounded fast stream took %v to terminate (read %d bytes); want < 2s", elapsed, gotBytes)
			}
			if gotBytes > 16<<20 {
				t.Fatalf("unbounded fast stream read %d bytes against 256 KiB store; want <= 16 MiB", gotBytes)
			}
		})
	})

	t.Run("slow 4 KiB/8 ms trickle stops promptly at 16 KiB recorded bound", func(t *testing.T) {
		eachSwitch(t, func(t *testing.T) {
			app, proxySide := tcpPair(t)
			cc := &countingConn{Conn: proxySide}
			done := make(chan error, 1)
			go func() {
				done <- decodeGeneric(context.Background(), zap.NewNop(), []byte("PING"), cc, nil, bigStore(16<<10), models.OutgoingOptions{})
			}()
			readAnswer(t, app, "PONG")

			start := time.Now()
			stop, wrote := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(wrote)
				chunk := bytes.Repeat([]byte("Z"), 4<<10)
				for {
					select {
					case <-stop:
						return
					default:
					}
					if _, err := app.Write(chunk); err != nil {
						return
					}
					time.Sleep(8 * time.Millisecond)
				}
			}()
			t.Cleanup(func() { close(stop); _ = app.Close(); <-wrote })
			awaitMiss(t, done)

			elapsed := time.Since(start)
			gotBytes := cc.bytesRead.Load()
			if elapsed > 1*time.Second {
				t.Fatalf("4 KiB/8 ms trickle took %v to terminate (read %d bytes); want < 1s", elapsed, gotBytes)
			}
			if gotBytes > 128<<10 {
				t.Fatalf("4 KiB/8 ms trickle read %d bytes against 16 KiB store; want <= 128 KiB", gotBytes)
			}
		})
	})
}

// slideDeadlineErrConn fails SetReadDeadline once bulk bytes have started
// arriving and the parser attempts to extend its read deadline.
type slideDeadlineErrConn struct {
	net.Conn
	mu        sync.Mutex
	bulkBytes int
	failed    bool
	err       error
}

func (c *slideDeadlineErrConn) NetConn() net.Conn { return c.Conn }

func (c *slideDeadlineErrConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.mu.Lock()
		c.bulkBytes += n
		c.mu.Unlock()
	}
	return n, err
}

func (c *slideDeadlineErrConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	fail := c.bulkBytes >= 64<<10 && !c.failed
	if fail {
		c.failed = true
	}
	c.mu.Unlock()
	if fail {
		return c.err
	}
	return c.Conn.SetReadDeadline(t)
}

// TestSlideDeadlineErrorEndsParserCleanly verifies that if SetReadDeadline
// fails when extending the deadline for an active request, decodeGeneric
// returns cleanly without filing a false miss.
func TestSlideDeadlineErrorEndsParserCleanly(t *testing.T) {
	eachSwitch(t, func(t *testing.T) {
		app, proxySide := tcpPair(t)
		conn := &slideDeadlineErrConn{Conn: proxySide, err: errors.New("slide deadline refused")}
		done := make(chan error, 1)
		go func() {
			done <- decodeGeneric(context.Background(), zap.NewNop(), []byte("PING"), conn, nil, bigStore(16<<20), models.OutgoingOptions{})
		}()
		readAnswer(t, app, "PONG")

		stop, wrote := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(wrote)
			chunk := bytes.Repeat([]byte("Z"), 64<<10)
			for range 128 {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := app.Write(chunk); err != nil {
					return
				}
				time.Sleep(500 * time.Microsecond)
			}
		}()
		t.Cleanup(func() { close(stop); _ = app.Close(); <-wrote })
		awaitEnd(t, done, "a connection whose slide deadline failed")
		conn.mu.Lock()
		failed := conn.failed
		conn.mu.Unlock()
		if !failed {
			t.Fatal("expected slide SetReadDeadline error to be injected")
		}
	})
}
