package generic

import (
	"bytes"
	"context"
	"errors"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// TestLargeRequestStreamedPastQuietWindowIsAnsweredWhole reproduces the
// 4-CPU / k8s-CPU-limit failure where a legitimate 16 MiB generic TCP request
// streams continuously without any quiet gap (> quietWindow), yet takes longer
// than quietWindow (10 ms) to finish writing across the socket buffer.
//
// Without sliding the read deadline while full chunks arrive, decodeGeneric's
// fixed start+10ms deadline expires mid-transfer and cuts the request after
// SO_RCVBUF (+ at most readOnLimit), causing no_match + broken pipe.
func TestLargeRequestStreamedPastQuietWindowIsAnsweredWhole(t *testing.T) {
	const reqSize = 16 << 20
	req := varied(reqSize, true)

	runCase := func(t *testing.T, paceEvery int, paceSleep time.Duration, burnCPUs int) {
		t.Helper()
		recorded := recordedAs("mock-16m", req)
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
		core, logs := observer.New(zapcore.WarnLevel)
		done := make(chan error, 1)
		go func() {
			done <- decodeGeneric(context.Background(), zap.New(core), []byte("PING"), proxySide, nil, store, models.OutgoingOptions{})
		}()

		readAnswer(t, app, "PONG")

		var stopBurn chan struct{}
		if burnCPUs > 0 {
			stopBurn = make(chan struct{})
			for range burnCPUs {
				go func() {
					var x uint64 = 1
					for {
						select {
						case <-stopBurn:
							return
						default:
							for range 10000 {
								x = x*6364136223846793005 + 1
							}
							runtime.Gosched()
						}
					}
				}()
			}
			defer close(stopBurn)
		}

		wrote := make(chan error, 1)
		go func() {
			if paceEvery <= 0 {
				_, err := app.Write(req)
				wrote <- err
				return
			}
			for off := 0; off < len(req); off += paceEvery {
				end := min(off+paceEvery, len(req))
				if _, err := app.Write(req[off:end]); err != nil {
					wrote <- err
					return
				}
				if end < len(req) && paceSleep > 0 {
					time.Sleep(paceSleep)
				}
			}
			wrote <- nil
		}()

		readAnswer(t, app, "BIGOK")
		if err := <-wrote; err != nil {
			t.Fatalf("app.Write(16 MiB) failed: %v", err)
		}
		if _, err := app.Write([]byte("AFTER")); err != nil {
			t.Fatalf("write AFTER: %v", err)
		}
		readAnswer(t, app, "AFTEROK")
		if never := logs.FilterMessageSnippet("never paused").Len(); never != 0 {
			t.Fatalf("legitimate 16 MiB stream logged %d 'never paused' warnings", never)
		}
		_ = app.Close()
		awaitEnd(t, done, "a connection the application closed")
	}

	t.Run("continuous 16 MiB stream taking ~25 ms (~640 MiB/s)", func(t *testing.T) {
		eachSwitch(t, func(t *testing.T) {
			// 64 chunks of 256 KiB with 400 us spacing = ~25 ms total,
			// well under quietWindow (10 ms) between any two chunks.
			runCase(t, 256<<10, 400*time.Microsecond, 0)
		})
	})

	t.Run("single 16 MiB write under CPU contention", func(t *testing.T) {
		eachSwitch(t, func(t *testing.T) {
			runCase(t, 0, 0, 8)
		})
	})

	t.Run("deterministic 30 ms CFS freeze mid-transfer at 2 MiB of 16 MiB", func(t *testing.T) {
		eachSwitch(t, func(t *testing.T) {
			recorded := recordedAs("mock-16m-cfs", req)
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
			conn := &cfsFreezeConn{Conn: proxySide, freezeAt: 2 << 20, freezeDur: 30 * time.Millisecond}
			core, logs := observer.New(zapcore.WarnLevel)
			done := make(chan error, 1)
			go func() {
				done <- decodeGeneric(context.Background(), zap.New(core), []byte("PING"), conn, nil, store, models.OutgoingOptions{})
			}()

			readAnswer(t, app, "PONG")
			wrote := make(chan error, 1)
			go func() {
				_, err := app.Write(req)
				wrote <- err
			}()
			readAnswer(t, app, "BIGOK")
			if err := <-wrote; err != nil {
				t.Fatalf("app.Write(16 MiB) failed: %v", err)
			}
			if _, err := app.Write([]byte("AFTER")); err != nil {
				t.Fatalf("write AFTER: %v", err)
			}
			readAnswer(t, app, "AFTEROK")
			if never := logs.FilterMessageSnippet("never paused").Len(); never != 0 {
				t.Fatalf("CFS-frozen 16 MiB transfer logged %d 'never paused' warnings", never)
			}
			conn.mu.Lock()
			froze := conn.froze
			conn.mu.Unlock()
			if !froze {
				t.Fatal("expected deterministic CFS freeze timeout to be injected")
			}
			_ = app.Close()
			awaitEnd(t, done, "a connection the application closed")
		})
	})
}

// cfsFreezeConn simulates a container CFS quota pause mid-transfer: once
// freezeAt bytes have been read from the socket, the next Read sleeps
// freezeDur (past quietWindow) and returns timedOut while unread bytes remain
// queued in the socket.
type cfsFreezeConn struct {
	net.Conn
	freezeAt  int
	freezeDur time.Duration
	mu        sync.Mutex
	readBytes int
	froze     bool
}

func (c *cfsFreezeConn) NetConn() net.Conn { return c.Conn }

func (c *cfsFreezeConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	doFreeze := !c.froze && c.readBytes >= c.freezeAt
	if doFreeze {
		c.froze = true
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

// TestUnboundedFastStreamStillTerminatesAtStreamCap verifies that a client
// that writes 4 KiB+ chunks forever without pausing stops sliding its deadline
// once maxStreamExtendBytes is reached and terminates via a miss rather than
// growing unboundedly.
func TestUnboundedFastStreamStillTerminatesAtStreamCap(t *testing.T) {
	prev := maxStreamExtendBytes
	maxStreamExtendBytes = 4 << 20
	t.Cleanup(func() { maxStreamExtendBytes = prev })

	eachSwitch(t, func(t *testing.T) {
		app, proxySide := tcpPair(t)
		done := make(chan error, 1)
		go func() {
			done <- decodeGeneric(context.Background(), zap.NewNop(), []byte("PING"), proxySide, nil, bigStore(), models.OutgoingOptions{})
		}()
		readAnswer(t, app, "PONG")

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
	})
}

// slideDeadlineErrConn fails SetReadDeadline on the first deadline slide after
// bulk payload bytes have begun arriving on the connection.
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
	fail := c.bulkBytes >= 4096 && !c.failed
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
// fails while sliding the deadline for a bulk transfer, decodeGeneric returns
// cleanly without filing a false miss.
func TestSlideDeadlineErrorEndsParserCleanly(t *testing.T) {
	eachSwitch(t, func(t *testing.T) {
		app, proxySide := tcpPair(t)
		conn := &slideDeadlineErrConn{Conn: proxySide, err: errors.New("slide deadline refused")}
		done := make(chan error, 1)
		go func() {
			done <- decodeGeneric(context.Background(), zap.NewNop(), []byte("PING"), conn, nil, bigStore(), models.OutgoingOptions{})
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
