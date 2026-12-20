package generic

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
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
	req4M := varied(4<<20, false)
	req256K := varied(256<<10, true)
	// Encode large fixtures once outside eachSwitch / -count=20 loops so
	// repeated runs clone only the lightweight Mock header (no 22 MiB base64
	// re-encoding churn under cgroup CPU limits).
	base16M := recordedAs("mock-bulk-16m", req16M)
	base4M := recordedAs("mock-bulk-4m", req4M)
	base256K := recordedAs("mock-bulk-256k", req256K)
	baseUnrelated64K := recordedAs("mock-unrelated-64k", varied(64<<10, false))

	cloneMock := func(src *models.Mock, resp string) *models.Mock {
		m := *src
		m.TestModeInfo.IsFiltered = true
		m.Spec.GenericResponses = []models.Payload{{
			Message: []models.OutputBinary{{Type: models.String, Data: resp}},
		}}
		return &m
	}

	runStream := func(t *testing.T, payload []byte, baseMock *models.Mock, paceEvery int, paceSleep time.Duration, wrap func(net.Conn) net.Conn) {
		t.Helper()
		store := eofStore{mocks: []*models.Mock{
			recordedExchange("mock-ping", "PING", "PONG"),
			cloneMock(baseUnrelated64K, "UNRELOK"),
			cloneMock(baseMock, "BIGOK"),
			recordedExchange("mock-after", "AFTER", "AFTEROK"),
		}}

		app, proxySide := tcpPair(t)
		conn := proxySide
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
			var pc *pacedReadConn
			runStream(t, req16M, base16M, 0, 0, func(c net.Conn) net.Conn {
				// Assert zero mid-stream post-window looks across the exact-prefix
				// 16 MiB stream before the full payload finishes.
				pc = &pacedReadConn{Conn: c, pauseEvery: 256 << 10, pauseDur: 400 * time.Microsecond, payloadLen: len(req16M)}
				return pc
			})
			if got := pc.midStreamLooks.Load(); got != 0 {
				t.Fatalf("continuous 16 MiB stream fell back to post-window look %d times mid-transfer; want 0 (quiet window must slide on progress)", got)
			}
		})
	})

	t.Run("continuous 4 MiB string stream past quietWindow", func(t *testing.T) {
		eachSwitch(t, func(t *testing.T) {
			var pc *pacedReadConn
			runStream(t, req4M, base4M, 0, 0, func(c net.Conn) net.Conn {
				pc = &pacedReadConn{Conn: c, pauseEvery: 128 << 10, pauseDur: 600 * time.Microsecond, payloadLen: len(req4M) * 9 / 10}
				return pc
			})
			if got := pc.midStreamLooks.Load(); got != 0 {
				t.Fatalf("continuous 4 MiB string stream fell back to post-window look %d times mid-transfer; want 0", got)
			}
		})
	})

	t.Run("fuzzy 4 MiB stream with mutated leading bytes past quietWindow", func(t *testing.T) {
		// First 2 MiB repeats an 8 KiB binary block so a shorter 64 KiB
		// unrelated mock shares the exact shingle set of the first 2 MiB
		// (shifted by 1 byte so it never exact-prefix matches), while the
		// second 2 MiB carries distinct bytes so full-request matching
		// unambiguously picks mock-fuzzy-4m. Socket-progress continuation keeps
		// the active 4 MiB stream sliding past quietWindow without being cut
		// off by the 64 KiB mock.
		block8K := varied(8<<10, true)
		tail2M := varied(2<<20, true)
		for i := range tail2M {
			tail2M[i] ^= 0x5a
		}
		rec4MBin := make([]byte, 0, 4<<20)
		rec4MBin = append(rec4MBin, bytes.Repeat(block8K, 256)...)
		rec4MBin = append(rec4MBin, tail2M...)
		base4MBin := recordedAs("mock-fuzzy-4m", rec4MBin)
		live4M := append([]byte(nil), rec4MBin...)
		for i := 4; i < 260; i++ {
			live4M[i] ^= 0x01
		}
		rec64KBin := append([]byte(nil), live4M[1:(64<<10)+1]...)
		baseBin64K := recordedAs("mock-unrelated-bin-64k", rec64KBin)
		eachSwitch(t, func(t *testing.T) {
			store := eofStore{mocks: []*models.Mock{
				recordedExchange("mock-ping", "PING", "PONG"),
				cloneMock(baseBin64K, "UNRELOK"),
				cloneMock(base4MBin, "BIGOK"),
				recordedExchange("mock-after", "AFTER", "AFTEROK"),
			}}
			app, proxySide := tcpPair(t)
			pc := &pacedReadConn{Conn: proxySide, pauseEvery: 128 << 10, pauseDur: 600 * time.Microsecond, payloadLen: len(live4M) * 9 / 10}
			core, logs := observer.New(zapcore.WarnLevel)
			done := make(chan error, 1)
			go func() {
				done <- decodeGeneric(context.Background(), zap.New(core), []byte("PING"), pc, nil, store, models.OutgoingOptions{})
			}()
			readAnswer(t, app, "PONG")
			wrote := make(chan error, 1)
			go func() {
				_, err := app.Write(live4M)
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
				t.Fatalf("fuzzy 4 MiB stream logged %d 'never paused' warnings", never)
			}
			if got := pc.midStreamLooks.Load(); got != 0 {
				t.Fatalf("fuzzy 4 MiB stream fell back to post-window look %d times mid-transfer; want 0", got)
			}
			_ = app.Close()
			awaitEnd(t, done, "a connection the application closed")
		})
	})

	t.Run("paced 256 KiB stream in 16 KiB/2 ms chunks past quietWindow", func(t *testing.T) {
		eachSwitch(t, func(t *testing.T) {
			runStream(t, req256K, base256K, 16<<10, 2*time.Millisecond, nil)
		})
	})

	t.Run("exact serving extends past unrelated smaller mock length (64 KiB)", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "1")
		store := exactEofStore{eofStore: eofStore{mocks: []*models.Mock{
			recordedExchange("mock-ping", "PING", "PONG"),
			cloneMock(baseUnrelated64K, "UNRELOK"),
			cloneMock(base256K, "BIGOK"),
			recordedExchange("mock-after", "AFTER", "AFTEROK"),
		}}}

		app, proxySide := tcpPair(t)
		done := make(chan error, 1)
		go func() {
			done <- decodeGeneric(context.Background(), zap.NewNop(), []byte("PING"), proxySide, nil, store, models.OutgoingOptions{})
		}()
		readAnswer(t, app, "PONG")

		// Arrive at exactly 64 KiB (the unrelated mock's length) at +6 ms, then
		// wait 6 ms so the initial 10 ms quietWindow expires at totalRead == 64 KiB
		// before the remaining 192 KiB arrives at +12 ms. Under exact serving,
		// the 64 KiB mock's prefix differs and the 256 KiB mock matches, so
		// canExtend must keep extending instead of cutting at 64 KiB.
		if _, err := app.Write(req256K[:32<<10]); err != nil {
			t.Fatalf("write part 1: %v", err)
		}
		time.Sleep(6 * time.Millisecond)
		if _, err := app.Write(req256K[32<<10 : 64<<10]); err != nil {
			t.Fatalf("write part 2: %v", err)
		}
		time.Sleep(6 * time.Millisecond)
		if _, err := app.Write(req256K[64<<10:]); err != nil {
			t.Fatalf("write part 3: %v", err)
		}

		readAnswer(t, app, "BIGOK")
		if _, err := app.Write([]byte("AFTER")); err != nil {
			t.Fatalf("write AFTER: %v", err)
		}
		readAnswer(t, app, "AFTEROK")
		_ = app.Close()
		awaitEnd(t, done, "a connection the application closed")
	})

	t.Run("CFS freeze at 512 KiB of 16 MiB (no 1 MiB threshold)", func(t *testing.T) {
		eachSwitch(t, func(t *testing.T) {
			var fc *cfsFreezeConn
			runStream(t, req16M, base16M, 0, 0, func(c net.Conn) net.Conn {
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
		req4MBin := varied(4<<20, true)
		base4MBin := recordedAs("mock-refill-4m", req4MBin)
		const held = 64 << 10
		eachSwitch(t, func(t *testing.T) {
			store := eofStore{mocks: []*models.Mock{
				cloneMock(base4MBin, "BIGOK"),
				recordedExchange("mock-after", "AFTER", "AFTEROK"),
			}}

			app, proxySide := tcpPair(t)
			conn := &refillingPayloadConn{
				Conn:    proxySide,
				payload: req4MBin,
				cut:     512 << 10,
				held:    held,
			}
			core, logs := observer.New(zapcore.WarnLevel)
			done := make(chan error, 1)
			go func() {
				done <- decodeGeneric(context.Background(), zap.New(core), nil, conn, nil, store, models.OutgoingOptions{})
			}()

			if _, err := app.Write(req4MBin[len(req4MBin)-held:]); err != nil {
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

	t.Run("refilling sender entering look mode after single 32 KiB read is not cut off at readOnLimit", func(t *testing.T) {
		req4MBin := varied(4<<20, true)
		base4MBin := recordedAs("mock-refill-look-4m", req4MBin)
		const held = 64 << 10
		eachSwitch(t, func(t *testing.T) {
			store := eofStore{mocks: []*models.Mock{
				cloneMock(base4MBin, "BIGOK"),
				recordedExchange("mock-after", "AFTER", "AFTEROK"),
			}}

			app, proxySide := tcpPair(t)
			// cut=32 KiB finishes in one read (lastProgress == first), so at
			// quietWindow timeout deadline.Before(lastProgress+quietWindow) is
			// false and the parser enters looked=true directly while held tail
			// bytes keep UnreadBytes > 0 through readOn > lookTotal+readOnLimit.
			conn := &refillingPayloadConn{
				Conn:    proxySide,
				payload: req4MBin,
				cut:     32 << 10,
				held:    held,
			}
			core, logs := observer.New(zapcore.WarnLevel)
			done := make(chan error, 1)
			go func() {
				done <- decodeGeneric(context.Background(), zap.New(core), nil, conn, nil, store, models.OutgoingOptions{})
			}()

			if _, err := app.Write(req4MBin[len(req4MBin)-held:]); err != nil {
				t.Fatalf("write tail: %v", err)
			}
			readAnswer(t, app, "BIGOK")
			if never := logs.FilterMessageSnippet("never paused").Len(); never != 0 {
				t.Fatalf("legitimate 4 MiB recorded request in look mode logged %d 'never paused' warnings", never)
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
			runStream(t, req16M, base16M, 0, 0, func(c net.Conn) net.Conn {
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
			store := eofStore{mocks: []*models.Mock{
				recordedExchange("mock-ping", "PING", "PONG"),
				cloneMock(base16M, "BIGOK"),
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

// exactEofStore wraps eofStore with ExactServing enabled so tests can exercise
// exact-serving prefix disambiguation directly.
type exactEofStore struct {
	eofStore
}

func (exactEofStore) ExactServing() bool { return true }

// pacedReadConn models a continuous TCP transfer whose wire rate takes longer
// than quietWindow (~25 ms for 16 MiB) by pausing pauseDur every pauseEvery
// bytes read while the sender keeps the kernel socket continuously fed. It
// also detects entry into decodeGeneric's post-window look loop while strictly
// mid-payload (0 < bytesRead < payloadLen): in looked mode, decodeGeneric
// calls UnreadBytes (NetConn) immediately before Read with no intervening
// SetReadDeadline, whereas sliding the quiet window always calls
// SetReadDeadline between UnreadBytes and the next Read.
type pacedReadConn struct {
	net.Conn
	pauseEvery     int
	pauseDur       time.Duration
	payloadLen     int
	sincePause     int
	bytesRead      atomic.Int64
	midStreamLooks atomic.Int64
	sawNetConn     atomic.Bool
}

func (c *pacedReadConn) NetConn() net.Conn {
	if got := c.bytesRead.Load(); got > 0 && got < int64(c.payloadLen) {
		c.sawNetConn.Store(true)
	}
	return c.Conn
}

func (c *pacedReadConn) SetReadDeadline(t time.Time) error {
	c.sawNetConn.Store(false)
	if got := c.bytesRead.Load(); got > 0 && got < int64(c.payloadLen) && t.Equal(time.Unix(1, 0)) {
		c.midStreamLooks.Add(1)
	}
	return c.Conn.SetReadDeadline(t)
}

func (c *pacedReadConn) Read(p []byte) (int, error) {
	if c.sawNetConn.Swap(false) {
		if got := c.bytesRead.Load(); got > 0 && got < int64(c.payloadLen) {
			c.midStreamLooks.Add(1)
		}
	}
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.bytesRead.Add(int64(n))
		if c.pauseEvery > 0 {
			c.sincePause += n
			if c.sincePause >= c.pauseEvery {
				c.sincePause -= c.pauseEvery
				time.Sleep(c.pauseDur)
			}
		}
	}
	return n, err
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
// request A (8 KiB) followed by B (+6 ms) is NOT merged into one miss — when A
// is the largest recording, when B is larger than A (16 KiB), when an
// unrelated larger recording (64 KiB) is in the session store (including when A
// arrives in 3 chunks within its window), and when A went through the
// post-window looked/drained path.
func TestPipelinedRequestsDoNotMergePastRecordedLength(t *testing.T) {
	runPipelined := func(t *testing.T, reqA, reqB []byte, extra []*models.Mock, chunksA []int, sleepsA []time.Duration, gapB time.Duration) {
		t.Helper()
		eachSwitch(t, func(t *testing.T) {
			mockA := recordedAs("mock-a", reqA)
			mockA.TestModeInfo.IsFiltered = true
			mockA.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "AOK"}}}}
			mockB := recordedAs("mock-b", reqB)
			mockB.TestModeInfo.IsFiltered = true
			mockB.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "BOK"}}}}

			mocks := []*models.Mock{
				recordedExchange("mock-ping", "PING", "PONG"),
				mockA,
				mockB,
			}
			mocks = append(mocks, extra...)
			store := eofStore{mocks: mocks}

			app, proxySide := tcpPair(t)
			cc := &countingConn{Conn: proxySide, notify: make(chan struct{}, 1)}
			done := make(chan error, 1)
			go func() {
				done <- decodeGeneric(context.Background(), zap.NewNop(), []byte("PING"), cc, nil, store, models.OutgoingOptions{})
			}()
			readAnswer(t, app, "PONG")

			off := 0
			for i, sz := range chunksA {
				if _, err := app.Write(reqA[off : off+sz]); err != nil {
					t.Fatalf("write A chunk %d: %v", i, err)
				}
				off += sz
				if i == 0 && sz > 0 {
					if !cc.waitAtLeast(int64(sz), 10*time.Second) {
						t.Fatalf("parser never read A chunk 0 (%d bytes)", sz)
					}
				}
				if i < len(sleepsA) && sleepsA[i] > 0 {
					time.Sleep(sleepsA[i])
				}
			}
			time.Sleep(gapB)
			if _, err := app.Write(reqB); err != nil {
				t.Fatalf("write B: %v", err)
			}

			readAnswer(t, app, "AOK")
			readAnswer(t, app, "BOK")
			_ = app.Close()
			awaitEnd(t, done, "a connection the application closed")
		})
	}

	t.Run("A is largest (8 KiB) followed by smaller B (4 KiB)", func(t *testing.T) {
		runPipelined(t, varied(8<<10, true), varied(4<<10, false), nil,
			[]int{4 << 10, 4 << 10}, []time.Duration{5 * time.Millisecond}, 7*time.Millisecond)
	})

	t.Run("A (8 KiB) followed by larger B (16 KiB)", func(t *testing.T) {
		runPipelined(t, varied(8<<10, true), varied(16<<10, false), nil,
			[]int{4 << 10, 4 << 10}, []time.Duration{5 * time.Millisecond}, 7*time.Millisecond)
	})

	t.Run("A (8 KiB in 3 chunks) with unrelated 64 KiB mock followed by B (4 KiB)", func(t *testing.T) {
		bigMock := recordedAs("mock-unrelated-64k", varied(64<<10, true))
		bigMock.TestModeInfo.IsFiltered = true
		bigMock.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "BIGOK"}}}}
		runPipelined(t, varied(8<<10, true), varied(4<<10, false), []*models.Mock{bigMock},
			[]int{3 << 10, 3 << 10, 2 << 10}, []time.Duration{4 * time.Millisecond, 2 * time.Millisecond}, 6*time.Millisecond)
	})

	t.Run("looked small request A (8 KiB) draining with unrelated 64 KiB mock does not merge B", func(t *testing.T) {
		reqA := varied(8<<10, true)
		reqB := varied(4<<10, false)
		eachSwitch(t, func(t *testing.T) {
			mockA := recordedAs("mock-a", reqA)
			mockA.TestModeInfo.IsFiltered = true
			mockA.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "AOK"}}}}
			mockB := recordedAs("mock-b", reqB)
			mockB.TestModeInfo.IsFiltered = true
			mockB.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "BOK"}}}}
			bigMock := recordedAs("mock-unrelated-64k", varied(64<<10, true))
			bigMock.TestModeInfo.IsFiltered = true
			bigMock.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "BIGOK"}}}}

			store := eofStore{mocks: []*models.Mock{
				recordedExchange("mock-ping", "PING", "PONG"),
				mockA,
				mockB,
				bigMock,
			}}

			app, proxySide := tcpPair(t)
			// Hold the parser past quietWindow after reading 4 KiB of A while
			// the remaining 4 KiB of A sits unread in the socket, so the parser
			// enters looked=true -> drains the remaining 4 KiB -> drained=true.
			// Because totalRead == 8 KiB is an exact recorded length, drained
			// timeout must break immediately instead of granting a second 10 ms
			// window that would merge B arriving 5 ms later.
			fc := &cfsFreezeConn{Conn: proxySide, freezeAt: 4 << 10, freezeDur: 15 * time.Millisecond, freezes: 1}
			done := make(chan error, 1)
			go func() {
				done <- decodeGeneric(context.Background(), zap.NewNop(), []byte("PING"), fc, nil, store, models.OutgoingOptions{})
			}()
			readAnswer(t, app, "PONG")

			// Write the first 4 KiB so fc reads it and enters its 15 ms freeze;
			// while fc is frozen, write the remaining 4 KiB into the socket so
			// UnreadBytes > 0 when the freeze ends and decodeGeneric enters
			// looked=true -> drains the remaining 4 KiB -> drained=true.
			if _, err := app.Write(reqA[:4<<10]); err != nil {
				t.Fatalf("write A part 1: %v", err)
			}
			if !until(func() bool {
				fc.mu.Lock()
				froze := fc.froze == 1
				fc.mu.Unlock()
				return froze
			}) {
				t.Fatal("parser never hit freeze after first 4 KiB of A")
			}
			if _, err := app.Write(reqA[4<<10:]); err != nil {
				t.Fatalf("write A part 2: %v", err)
			}
			// fc.readBytes only reaches len(reqA) after the freeze ends and
			// the parser drains the second 4 KiB through looked -> drained.
			if !until(func() bool {
				fc.mu.Lock()
				doneDrain := fc.readBytes >= len(reqA)
				fc.mu.Unlock()
				return doneDrain
			}) {
				t.Fatal("parser never drained A past freeze")
			}
			// Send B 4 ms after A drained: within a spurious second 10 ms
			// window if drained resumed, but cleanly in round 2 if drained
			// broke immediately at exact recorded length 8 KiB.
			time.Sleep(4 * time.Millisecond)
			if _, err := app.Write(reqB); err != nil {
				t.Fatalf("write B: %v", err)
			}

			readAnswer(t, app, "AOK")
			readAnswer(t, app, "BOK")
			_ = app.Close()
			awaitEnd(t, done, "a connection the application closed")
		})
	})

	mutateBytes := func(src []byte, at, count int) []byte {
		out := append([]byte(nil), src...)
		for i := at; i < at+count; i++ {
			out[i] ^= 0x01
		}
		return out
	}

	runPipelinedFuzzy := func(t *testing.T, recA, liveA, reqB []byte, extra []*models.Mock, chunksA []int, sleepsA []time.Duration, gapB time.Duration) {
		t.Helper()
		eachSwitch(t, func(t *testing.T) {
			mockA := recordedAs("mock-a", recA)
			mockA.TestModeInfo.IsFiltered = true
			mockA.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "AOK"}}}}
			mockB := recordedAs("mock-b", reqB)
			mockB.TestModeInfo.IsFiltered = true
			mockB.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "BOK"}}}}

			mocks := []*models.Mock{
				recordedExchange("mock-ping", "PING", "PONG"),
				mockA,
				mockB,
			}
			mocks = append(mocks, extra...)
			store := eofStore{mocks: mocks}

			app, proxySide := tcpPair(t)
			cc := &countingConn{Conn: proxySide, notify: make(chan struct{}, 1)}
			done := make(chan error, 1)
			go func() {
				done <- decodeGeneric(context.Background(), zap.NewNop(), []byte("PING"), cc, nil, store, models.OutgoingOptions{})
			}()
			readAnswer(t, app, "PONG")

			off := 0
			for i, sz := range chunksA {
				if _, err := app.Write(liveA[off : off+sz]); err != nil {
					t.Fatalf("write fuzzy A chunk %d: %v", i, err)
				}
				off += sz
				if i == 0 && sz > 0 {
					if !cc.waitAtLeast(int64(sz), 10*time.Second) {
						t.Fatalf("parser never read fuzzy A chunk 0 (%d bytes)", sz)
					}
				}
				if i < len(sleepsA) && sleepsA[i] > 0 {
					time.Sleep(sleepsA[i])
				}
			}
			time.Sleep(gapB)
			if _, err := app.Write(reqB); err != nil {
				t.Fatalf("write B: %v", err)
			}

			readAnswer(t, app, "AOK")
			readAnswer(t, app, "BOK")
			_ = app.Close()
			awaitEnd(t, done, "a connection the application closed")
		})
	}

	t.Run("fuzzy A (8 KiB, bytes 4-7 mutated) followed by larger B (16 KiB)", func(t *testing.T) {
		recA := varied(8<<10, true)
		liveA := mutateBytes(recA, 4, 4)
		runPipelinedFuzzy(t, recA, liveA, varied(16<<10, false), nil,
			[]int{4 << 10, 4 << 10}, []time.Duration{5 * time.Millisecond}, 7*time.Millisecond)
	})

	t.Run("fuzzy A+3 bytes (8 KiB+3) followed by larger B (16 KiB)", func(t *testing.T) {
		recA := varied(8<<10, true)
		liveA := append(append([]byte(nil), recA...), 'x', 'y', 'z')
		runPipelinedFuzzy(t, recA, liveA, varied(16<<10, false), nil,
			[]int{4 << 10, len(liveA) - (4 << 10)}, []time.Duration{5 * time.Millisecond}, 7*time.Millisecond)
	})

	t.Run("fuzzy A-3 bytes (8 KiB-3) followed by larger B (16 KiB)", func(t *testing.T) {
		recA := varied(8<<10, true)
		liveA := append([]byte(nil), recA[:len(recA)-3]...)
		runPipelinedFuzzy(t, recA, liveA, varied(16<<10, false), nil,
			[]int{4 << 10, len(liveA) - (4 << 10)}, []time.Duration{5 * time.Millisecond}, 7*time.Millisecond)
	})

	t.Run("fuzzy A+3 bytes (8 KiB+3) with unrelated 64 KiB mock followed by B (4 KiB)", func(t *testing.T) {
		recA := varied(8<<10, true)
		liveA := append(append([]byte(nil), recA...), 'x', 'y', 'z')
		bigMock := recordedAs("mock-unrelated-64k", varied(64<<10, true))
		bigMock.TestModeInfo.IsFiltered = true
		bigMock.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "BIGOK"}}}}
		runPipelinedFuzzy(t, recA, liveA, varied(4<<10, false), []*models.Mock{bigMock},
			[]int{4 << 10, len(liveA) - (4 << 10)}, []time.Duration{5 * time.Millisecond}, 7*time.Millisecond)
	})

	big16MShared := recordedAs("mock-unrelated-16m", varied(16<<20, true))
	big16MShared.TestModeInfo.IsFiltered = true
	big16MShared.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "BIGOK"}}}}

	t.Run("exact A (8 KiB) with unrelated 16 MiB binary mock splits pipelined B at 20 ms without scanning 16 MiB", func(t *testing.T) {
		recA := varied(8<<10, true)
		recB := varied(8<<10, false)
		for i := range recB {
			recB[i] ^= 0x20
		}
		eachSwitch(t, func(t *testing.T) {
			mockA := recordedAs("mock-a", recA)
			mockA.TestModeInfo.IsFiltered = true
			mockA.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "AOK"}}}}
			mockB := recordedAs("mock-b", recB)
			mockB.TestModeInfo.IsFiltered = true
			mockB.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "BOK"}}}}
			big := *big16MShared
			store := eofStore{mocks: []*models.Mock{
				recordedExchange("mock-ping", "PING", "PONG"),
				mockA,
				mockB,
				&big,
			}}
			app, proxySide := tcpPair(t)
			done := make(chan error, 1)
			go func() {
				done <- decodeGeneric(context.Background(), zap.NewNop(), []byte("PING"), proxySide, nil, store, models.OutgoingOptions{})
			}()
			readAnswer(t, app, "PONG")

			start := time.Now()
			if _, err := app.Write(recA); err != nil {
				t.Fatalf("write A: %v", err)
			}
			time.Sleep(20 * time.Millisecond)
			if _, err := app.Write(recB); err != nil {
				t.Fatalf("write B: %v", err)
			}
			readAnswer(t, app, "AOK")
			if lat := time.Since(start); lat > 100*time.Millisecond {
				t.Fatalf("exact A (8 KiB) with unrelated 16 MiB mock took %v; want <= 100ms (O(totalRead))", lat)
			}
			readAnswer(t, app, "BOK")
			_ = app.Close()
			awaitEnd(t, done, "a connection the application closed")
		})
	})

	t.Run("fuzzy A+3 (8 KiB+3) with unrelated 16 MiB binary mock splits pipelined B at 20 ms without scanning 16 MiB", func(t *testing.T) {
		recA := varied(8<<10, true)
		liveA := append(append([]byte(nil), recA...), 'x', 'y', 'z')
		recB := varied(8<<10, false)
		for i := range recB {
			recB[i] ^= 0x20
		}
		big := *big16MShared
		runPipelinedFuzzy(t, recA, liveA, recB, []*models.Mock{&big},
			[]int{4 << 10, len(liveA) - (4 << 10)}, []time.Duration{5 * time.Millisecond}, 20*time.Millisecond)
	})

	t.Run("unfiltered fuzzy A (6 KiB of 8 KiB random binary, bytes 4-7 mutated) followed by larger B (16 KiB)", func(t *testing.T) {
		rng := rand.New(rand.NewSource(7))
		recA := make([]byte, 8<<10)
		recB := make([]byte, 16<<10)
		rng.Read(recA)
		rng.Read(recB)
		liveA := mutateBytes(recA[:6<<10], 4, 4)
		eachSwitch(t, func(t *testing.T) {
			mockA := recordedAs("mock-a", recA)
			mockA.TestModeInfo.IsFiltered = false
			mockA.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "AOK"}}}}
			mockB := recordedAs("mock-b", recB)
			mockB.TestModeInfo.IsFiltered = false
			mockB.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "BOK"}}}}
			store := eofStore{mocks: []*models.Mock{
				recordedExchange("mock-ping", "PING", "PONG"),
				mockA,
				mockB,
			}}
			app, proxySide := tcpPair(t)
			cc := &countingConn{Conn: proxySide, notify: make(chan struct{}, 1)}
			done := make(chan error, 1)
			go func() {
				done <- decodeGeneric(context.Background(), zap.NewNop(), []byte("PING"), cc, nil, store, models.OutgoingOptions{})
			}()
			readAnswer(t, app, "PONG")
			if _, err := app.Write(liveA[:3<<10]); err != nil {
				t.Fatalf("write fuzzy A chunk 0: %v", err)
			}
			if !cc.waitAtLeast(int64(3<<10), 10*time.Second) {
				t.Fatal("parser never read fuzzy A chunk 0")
			}
			time.Sleep(5 * time.Millisecond)
			if _, err := app.Write(liveA[3<<10:]); err != nil {
				t.Fatalf("write fuzzy A chunk 1: %v", err)
			}
			time.Sleep(7 * time.Millisecond)
			if _, err := app.Write(recB); err != nil {
				t.Fatalf("write B: %v", err)
			}
			readAnswer(t, app, "AOK")
			readAnswer(t, app, "BOK")
			_ = app.Close()
			awaitEnd(t, done, "a connection the application closed")
		})
	})

	t.Run("filtered periodic binary A (6 KiB shifted from 8 KiB) followed by larger B (16 KiB)", func(t *testing.T) {
		block := varied(1<<10, true)
		recA := bytes.Repeat(block, 8)
		liveA := append(append([]byte(nil), recA[13:]...), recA[:13]...)[:6<<10]
		rng := rand.New(rand.NewSource(11))
		recB := make([]byte, 16<<10)
		rng.Read(recB)
		runPipelinedFuzzy(t, recA, liveA, recB, nil,
			[]int{3 << 10, 3 << 10}, []time.Duration{5 * time.Millisecond}, 7*time.Millisecond)
	})

	t.Run("fuzzy 8 KiB split across quietWindow with unrelated 16 MiB unfiltered binary mock stops in O(totalRead)", func(t *testing.T) {
		rng := rand.New(rand.NewSource(19))
		recA := make([]byte, 8<<10)
		bigBytes := make([]byte, 16<<20)
		rng.Read(recA)
		rng.Read(bigBytes)
		liveA := mutateBytes(recA, 4, 4)
		bigMock := recordedAs("mock-unrelated-unfiltered-16m", bigBytes)
		bigMock.TestModeInfo.IsFiltered = false
		bigMock.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "BIGOK"}}}}
		eachSwitch(t, func(t *testing.T) {
			mockA := recordedAs("mock-a", recA)
			mockA.TestModeInfo.IsFiltered = true
			mockA.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "AOK"}}}}
			big := *bigMock
			store := eofStore{mocks: []*models.Mock{
				recordedExchange("mock-ping", "PING", "PONG"),
				mockA,
				&big,
			}}
			app, proxySide := tcpPair(t)
			done := make(chan error, 1)
			go func() {
				done <- decodeGeneric(context.Background(), zap.NewNop(), []byte("PING"), proxySide, nil, store, models.OutgoingOptions{})
			}()
			readAnswer(t, app, "PONG")
			start := time.Now()
			// Send first 4 KiB in two 2 KiB chunks separated by 5 ms so
			// lastProgress > first when quietWindow expires at +10 ms,
			// triggering canExtend at totalRead = 4 KiB. 4 KiB does not
			// whole-match mock-a (Jaccard ~0.5 <= 0.9), forcing canExtend to
			// evaluate bigMock (16 MiB unfiltered). Exact Bottom-K Jaccard
			// upper bound stops streaming bigMock after ~10 KiB.
			if _, err := app.Write(liveA[:2<<10]); err != nil {
				t.Fatalf("write A chunk 0: %v", err)
			}
			time.Sleep(5 * time.Millisecond)
			if _, err := app.Write(liveA[2<<10 : 4<<10]); err != nil {
				t.Fatalf("write A chunk 1: %v", err)
			}
			time.Sleep(8 * time.Millisecond)
			if _, err := app.Write(liveA[4<<10:]); err != nil {
				t.Fatalf("write A chunk 2: %v", err)
			}
			readAnswer(t, app, "AOK")
			if lat := time.Since(start); lat > 150*time.Millisecond {
				t.Fatalf("fuzzy 8 KiB with unrelated 16 MiB unfiltered mock took %v; want <= 150ms (O(totalRead) early-stop)", lat)
			}
			_ = app.Close()
			awaitEnd(t, done, "a connection the application closed")
		})
	})

	t.Run("fuzzy A (8 KiB, bytes 4-7 mutated, 3 chunks) with unrelated 64 KiB mock followed by B (4 KiB)", func(t *testing.T) {
		recA := varied(8<<10, true)
		liveA := mutateBytes(recA, 4, 4)
		bigMock := recordedAs("mock-unrelated-64k", varied(64<<10, true))
		bigMock.TestModeInfo.IsFiltered = true
		bigMock.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "BIGOK"}}}}
		runPipelinedFuzzy(t, recA, liveA, varied(4<<10, false), []*models.Mock{bigMock},
			[]int{3 << 10, 3 << 10, 2 << 10}, []time.Duration{4 * time.Millisecond, 2 * time.Millisecond}, 6*time.Millisecond)
	})

	t.Run("looked fuzzy A (8 KiB, bytes 4-7 mutated) draining with unrelated 64 KiB mock does not merge B", func(t *testing.T) {
		recA := varied(8<<10, true)
		liveA := mutateBytes(recA, 4, 4)
		reqB := varied(4<<10, false)
		eachSwitch(t, func(t *testing.T) {
			mockA := recordedAs("mock-a", recA)
			mockA.TestModeInfo.IsFiltered = true
			mockA.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "AOK"}}}}
			mockB := recordedAs("mock-b", reqB)
			mockB.TestModeInfo.IsFiltered = true
			mockB.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "BOK"}}}}
			bigMock := recordedAs("mock-unrelated-64k", varied(64<<10, true))
			bigMock.TestModeInfo.IsFiltered = true
			bigMock.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "BIGOK"}}}}

			store := eofStore{mocks: []*models.Mock{
				recordedExchange("mock-ping", "PING", "PONG"),
				mockA,
				mockB,
				bigMock,
			}}

			app, proxySide := tcpPair(t)
			fc := &cfsFreezeConn{Conn: proxySide, freezeAt: 4 << 10, freezeDur: 15 * time.Millisecond, freezes: 1}
			done := make(chan error, 1)
			go func() {
				done <- decodeGeneric(context.Background(), zap.NewNop(), []byte("PING"), fc, nil, store, models.OutgoingOptions{})
			}()
			readAnswer(t, app, "PONG")

			if _, err := app.Write(liveA[:4<<10]); err != nil {
				t.Fatalf("write fuzzy A part 1: %v", err)
			}
			if !until(func() bool {
				fc.mu.Lock()
				froze := fc.froze == 1
				fc.mu.Unlock()
				return froze
			}) {
				t.Fatal("parser never hit freeze after first 4 KiB of fuzzy A")
			}
			if _, err := app.Write(liveA[4<<10:]); err != nil {
				t.Fatalf("write fuzzy A part 2: %v", err)
			}
			if !until(func() bool {
				fc.mu.Lock()
				doneDrain := fc.readBytes >= len(liveA)
				fc.mu.Unlock()
				return doneDrain
			}) {
				t.Fatal("parser never drained fuzzy A past freeze")
			}
			time.Sleep(4 * time.Millisecond)
			if _, err := app.Write(reqB); err != nil {
				t.Fatalf("write B: %v", err)
			}

			readAnswer(t, app, "AOK")
			readAnswer(t, app, "BOK")
			_ = app.Close()
			awaitEnd(t, done, "a connection the application closed")
		})
	})

	type timedWrite struct {
		b     []byte
		after time.Duration
	}
	randBytes := func(seed int64, n int) []byte {
		b := make([]byte, n)
		rand.New(rand.NewSource(seed)).Read(b)
		return b
	}
	makeMock := func(name string, req []byte, resp string, filtered bool) *models.Mock {
		m := recordedAs(name, req)
		m.TestModeInfo.IsFiltered = filtered
		m.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: resp}}}}
		return m
	}
	readShortAnswer := func(app net.Conn, d time.Duration) string {
		if err := app.SetReadDeadline(time.Now().Add(d)); err != nil {
			return "ERR"
		}
		got := make([]byte, 3)
		if _, err := io.ReadFull(app, got); err != nil {
			return "MISS"
		}
		return string(got)
	}
	runTimedPipeline := func(t *testing.T, exactStore bool, mocks []*models.Mock, writes []timedWrite, wantFirst, wantSecond string, checkBytes func(t *testing.T, read int64)) {
		t.Helper()
		eachSwitch(t, func(t *testing.T) {
			all := append([]*models.Mock{recordedExchange("mock-ping", "PING", "PONG")}, mocks...)
			var db integrations.MockMemDb = eofStore{mocks: all}
			if exactStore {
				db = exactEofStore{eofStore: eofStore{mocks: all}}
			}
			app, proxySide := tcpPair(t)
			cc := &countingConn{Conn: proxySide, notify: make(chan struct{}, 1)}
			done := make(chan error, 1)
			go func() {
				err := decodeGeneric(context.Background(), zap.NewNop(), []byte("PING"), cc, nil, db, models.OutgoingOptions{})
				_ = proxySide.Close()
				done <- err
			}()
			readAnswer(t, app, "PONG")
			for i, w := range writes {
				if _, err := app.Write(w.b); err != nil {
					if wantFirst == "MISS" {
						break
					}
					t.Fatalf("write %d: %v", i, err)
				}
				if i == 0 && len(w.b) > 0 {
					wantFirstChunk := int64(len(w.b))
					if !cc.waitAtLeast(wantFirstChunk, 10*time.Second) {
						t.Fatalf("parser never read write 0 (%d bytes)", wantFirstChunk)
					}
				}
				if w.after > 0 {
					time.Sleep(w.after)
				}
			}
			first := readShortAnswer(app, 5*time.Second)
			second := "-"
			if first != "MISS" {
				second = readShortAnswer(app, 5*time.Second)
			}
			if first != wantFirst || second != wantSecond {
				t.Fatalf("got first=%s second=%s; want %s then %s", first, second, wantFirst, wantSecond)
			}
			if wantFirst == "MISS" {
				awaitMiss(t, done)
				_ = app.Close()
			} else {
				_ = app.Close()
				awaitEnd(t, done, "a connection the application closed")
			}
			if checkBytes != nil {
				checkBytes(t, cc.bytesRead.Load())
			}
		})
	}

	ms := time.Millisecond

	t.Run("exact truncated A-3 random binary followed by unfiltered B (16 KiB)", func(t *testing.T) {
		rA := randBytes(101, 8<<10)
		rB := randBytes(102, 16<<10)
		rA3 := append([]byte(nil), rA[:len(rA)-3]...)
		runTimedPipeline(t, false,
			[]*models.Mock{makeMock("mock-a", rA, "AOK", true), makeMock("mock-b", rB, "BOK", false)},
			[]timedWrite{{rA3[:4<<10], 5 * ms}, {rA3[4<<10:], 7 * ms}, {rB, 0}},
			"AOK", "BOK", nil)
	})

	t.Run("prefix-only unfiltered A (2 KiB of 8 KiB) followed by unfiltered B misses honestly instead of serving B", func(t *testing.T) {
		uA := randBytes(7, 8<<10)
		uB := randBytes(8, 16<<10)
		uA2 := mutateBytes(uA[:2<<10], 4, 4)
		runTimedPipeline(t, false,
			[]*models.Mock{makeMock("mock-a", uA, "AOK", false), makeMock("mock-b", uB, "BOK", false)},
			[]timedWrite{{uA2[:1<<10], 5 * ms}, {uA2[1<<10:], 7 * ms}, {uB, 0}},
			"MISS", "-", nil)
	})

	t.Run("prefix-only filtered A (6 KiB of 8 KiB) followed by unfiltered B misses honestly instead of serving B", func(t *testing.T) {
		fA := randBytes(11, 8<<10)
		fB := randBytes(12, 16<<10)
		fA6 := mutateBytes(fA[:6<<10], 4, 4)
		runTimedPipeline(t, false,
			[]*models.Mock{makeMock("mock-a", fA, "AOK", true), makeMock("mock-b", fB, "BOK", false)},
			[]timedWrite{{fA6[:3<<10], 5 * ms}, {fA6[3<<10:], 7 * ms}, {fB, 0}},
			"MISS", "-", nil)
	})

	t.Run("exact A (16 KiB) finishing in extension followed by unfiltered B (64 KiB) +2 ms", func(t *testing.T) {
		eA := randBytes(21, 16<<10)
		eB := randBytes(22, 64<<10)
		writes := []timedWrite{{eA[:8<<10], 8 * ms}, {eA[8<<10 : 12<<10], 3 * ms}, {eA[12<<10:], 2 * ms}, {eB, 0}}
		t.Run("fuzzy store", func(t *testing.T) {
			runTimedPipeline(t, false,
				[]*models.Mock{makeMock("mock-a", eA, "AOK", true), makeMock("mock-b", eB, "BOK", false)},
				writes, "AOK", "BOK", nil)
		})
		t.Run("exact store", func(t *testing.T) {
			runTimedPipeline(t, true,
				[]*models.Mock{makeMock("mock-a", eA, "AOK", true), makeMock("mock-b", eB, "BOK", false)},
				writes, "AOK", "BOK", nil)
		})
	})

	t.Run("near-identical 260 KiB pair A-3 followed by B", func(t *testing.T) {
		shared := randBytes(31, 256<<10)
		nA := append(append([]byte(nil), shared...), randBytes(32, 4<<10)...)
		nB := append(append([]byte(nil), shared...), randBytes(33, 4<<10)...)
		nA3 := append([]byte(nil), nA[:len(nA)-3]...)
		writes := []timedWrite{{nA3[:200<<10], 5 * ms}, {nA3[200<<10:], 7 * ms}, {nB, 0}}
		t.Run("fuzzy store serves AOK then BOK", func(t *testing.T) {
			runTimedPipeline(t, false,
				[]*models.Mock{makeMock("mock-b", nB, "BOK", true), makeMock("mock-a", nA, "AOK", true)},
				writes, "AOK", "BOK", nil)
		})
		t.Run("exact store misses honestly instead of serving B", func(t *testing.T) {
			runTimedPipeline(t, true,
				[]*models.Mock{makeMock("mock-b", nB, "BOK", true), makeMock("mock-a", nA, "AOK", true)},
				writes, "MISS", "-", nil)
		})
		t.Run("fuzzy store stops on whole match even after prior extension", func(t *testing.T) {
			// 128 KiB -> +6ms 64 KiB -> +6ms remaining 68 KiB-3 (crosses first
			// window at 192 KiB, enters extension with justifiedMocks={nA,nB});
			// once the parser has read all of nA3, wait 15ms (past the extended
			// quietWindow) and send B: at the second deadline (260 KiB-3), whole
			// match MUST stop instead of extending into B.
			eachSwitch(t, func(t *testing.T) {
				all := []*models.Mock{
					recordedExchange("mock-ping", "PING", "PONG"),
					makeMock("mock-b", nB, "BOK", true),
					makeMock("mock-a", nA, "AOK", true),
				}
				db := eofStore{mocks: all}
				app, proxySide := tcpPair(t)
				cc := &countingConn{Conn: proxySide, notify: make(chan struct{}, 1)}
				done := make(chan error, 1)
				go func() {
					err := decodeGeneric(context.Background(), zap.NewNop(), []byte("PING"), cc, nil, db, models.OutgoingOptions{})
					_ = proxySide.Close()
					done <- err
				}()
				readAnswer(t, app, "PONG")
				if _, err := app.Write(nA3[:128<<10]); err != nil {
					t.Fatal(err)
				}
				if !cc.waitAtLeast(int64(128<<10), 10*time.Second) {
					t.Fatal("parser never read nA3 chunk 0")
				}
				time.Sleep(6 * ms)
				if _, err := app.Write(nA3[128<<10 : 192<<10]); err != nil {
					t.Fatal(err)
				}
				time.Sleep(6 * ms)
				if _, err := app.Write(nA3[192<<10:]); err != nil {
					t.Fatal(err)
				}
				if !cc.waitAtLeast(int64(len(nA3)), 10*time.Second) {
					t.Fatal("parser never read nA3 tail")
				}
				time.Sleep(15 * ms)
				if _, err := app.Write(nB); err != nil {
					t.Fatal(err)
				}
				first := readShortAnswer(app, 5*time.Second)
				second := "-"
				if first != "MISS" {
					second = readShortAnswer(app, 5*time.Second)
				}
				if first != "AOK" || second != "BOK" {
					t.Fatalf("got first=%s second=%s; want AOK then BOK", first, second)
				}
				_ = app.Close()
				awaitEnd(t, done, "a connection the application closed")
			})
		})
	})

	t.Run("exact store equal-length match stops before longer prefix recording", func(t *testing.T) {
		cA := randBytes(41, 8<<10)
		cALong := append(append([]byte(nil), cA...), randBytes(43, 8<<10)...)
		cB := randBytes(42, 16<<10)
		runTimedPipeline(t, true,
			[]*models.Mock{
				makeMock("mock-a", cA, "AOK", true),
				makeMock("mock-a-long", cALong, "LOK", true),
				makeMock("mock-b", cB, "BOK", true),
			},
			[]timedWrite{{cA[:4<<10], 5 * ms}, {cA[4<<10:], 7 * ms}, {cB, 0}},
			"AOK", "BOK", nil)
	})

	t.Run("exact store non-prefix request does not extend into pipelined B", func(t *testing.T) {
		cA := randBytes(51, 8<<10)
		liveA := mutateBytes(cA, 4, 4)
		cB := randBytes(52, 16<<10)
		runTimedPipeline(t, true,
			[]*models.Mock{makeMock("mock-a", cA, "AOK", true), makeMock("mock-b", cB, "BOK", true)},
			[]timedWrite{{liveA[:4<<10], 5 * ms}, {liveA[4<<10:], 7 * ms}, {cB, 0}},
			"MISS", "-", func(t *testing.T, read int64) {
				if read != int64(len(liveA)) {
					t.Fatalf("exact store read %d bytes (merged pipelined B); want %d", read, len(liveA))
				}
			})
	})

	t.Run("text-only store non-prefix request does not extend into pipelined B", func(t *testing.T) {
		tA := varied(8<<10, false)
		liveA := mutateBytes(tA, 4, 4)
		tB := varied(16<<10, false)
		runTimedPipeline(t, false,
			[]*models.Mock{makeMock("mock-a", tA, "AOK", true), makeMock("mock-b", tB, "BOK", true)},
			[]timedWrite{{liveA[:4<<10], 5 * ms}, {liveA[4<<10:], 7 * ms}, {tB, 0}},
			"MISS", "-", func(t *testing.T, read int64) {
				if read != int64(len(liveA)) {
					t.Fatalf("text-only store read %d bytes (merged pipelined B); want %d", read, len(liveA))
				}
			})
	})

	t.Run("below-threshold shared header prefix does not extend into pipelined B", func(t *testing.T) {
		hdr := randBytes(61, 256)
		liveA := append(append([]byte(nil), hdr...), randBytes(62, (4<<10)-256)...)
		recLong := append(append([]byte(nil), hdr...), randBytes(63, (16<<10)-256)...)
		recB := randBytes(64, 16<<10)
		runTimedPipeline(t, false,
			[]*models.Mock{makeMock("mock-long", recLong, "LOK", true), makeMock("mock-b", recB, "BOK", true)},
			[]timedWrite{{liveA[:2<<10], 5 * ms}, {liveA[2<<10:], 7 * ms}, {recB, 0}},
			"MISS", "-", func(t *testing.T, read int64) {
				if read != int64(len(liveA)) {
					t.Fatalf("below-threshold prefix read %d bytes (merged pipelined B); want %d", read, len(liveA))
				}
			})
	})

	t.Run("longer prefix scoring below bestWhole does not extend into pipelined B", func(t *testing.T) {
		// 10 distinct 1 KiB blocks for liveA; mock-1 (filtered 0.9) shares
		// 9/10 blocks (wholeSim ~0.818 <= 0.9); mock-2 (unfiltered 0.4, 20 KiB)
		// shares 7/10 blocks in its first 10 KiB (prefixSim ~0.538 > 0.4,
		// wholeSim ~0.304 <= 0.4). Both start with distinct blocks so neither
		// is an exact prefix. bestLongerPrefix (0.538) <= bestWhole (0.818)
		// must stop before pipelined B arrives.
		rng := rand.New(rand.NewSource(71))
		b := make([][]byte, 10)
		for i := range b {
			b[i] = make([]byte, 1<<10)
			rng.Read(b[i])
		}
		c := make([][]byte, 14)
		for i := range c {
			c[i] = make([]byte, 1<<10)
			rng.Read(c[i])
		}
		var liveA, mock1Bytes, mock2Bytes []byte
		for i := 0; i < 10; i++ {
			liveA = append(liveA, b[i]...)
		}
		mock1Bytes = append(mock1Bytes, c[0]...)
		for i := 1; i < 10; i++ {
			mock1Bytes = append(mock1Bytes, b[i]...)
		}
		mock2Bytes = append(mock2Bytes, c[1]...)
		mock2Bytes = append(mock2Bytes, c[2]...)
		mock2Bytes = append(mock2Bytes, c[3]...)
		for i := 3; i < 10; i++ {
			mock2Bytes = append(mock2Bytes, b[i]...)
		}
		for i := 4; i < 14; i++ {
			mock2Bytes = append(mock2Bytes, c[i]...)
		}
		recB := randBytes(72, 16<<10)
		runTimedPipeline(t, false,
			[]*models.Mock{
				makeMock("mock-1", mock1Bytes, "M1K", true),
				makeMock("mock-2", mock2Bytes, "M2K", false),
				makeMock("mock-b", recB, "BOK", true),
			},
			[]timedWrite{{liveA[:5<<10], 5 * ms}, {liveA[5<<10:], 7 * ms}, {recB, 0}},
			"MISS", "-", func(t *testing.T, read int64) {
				if read != int64(len(liveA)) {
					t.Fatalf("prefix below bestWhole read %d bytes (merged pipelined B); want %d", read, len(liveA))
				}
			})
	})
}

type countingConn struct {
	net.Conn
	bytesRead atomic.Int64
	notify    chan struct{}
}

func (c *countingConn) NetConn() net.Conn { return c.Conn }

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.bytesRead.Add(int64(n))
		if c.notify != nil {
			select {
			case c.notify <- struct{}{}:
			default:
			}
		}
	}
	return n, err
}

func (c *countingConn) waitAtLeast(want int64, timeout time.Duration) bool {
	if c.bytesRead.Load() >= want {
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for c.bytesRead.Load() < want {
		select {
		case <-c.notify:
		case <-timer.C:
			return c.bytesRead.Load() >= want
		}
	}
	return true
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
	payload := varied(16<<20, false)
	baseMock := recordedAs("mock-slide-16m", payload)
	eachSwitch(t, func(t *testing.T) {
		m := *baseMock
		m.TestModeInfo.IsFiltered = true
		m.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: "BIGOK"}}}}
		store := eofStore{mocks: []*models.Mock{
			recordedExchange("mock-ping", "PING", "PONG"),
			&m,
		}}
		app, proxySide := tcpPair(t)
		conn := &slideDeadlineErrConn{Conn: proxySide, err: errors.New("slide deadline refused")}
		done := make(chan error, 1)
		go func() {
			done <- decodeGeneric(context.Background(), zap.NewNop(), []byte("PING"), conn, nil, store, models.OutgoingOptions{})
		}()
		readAnswer(t, app, "PONG")

		stop, wrote := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(wrote)
			const step = 64 << 10
			for off := 0; off < len(payload); off += step {
				select {
				case <-stop:
					return
				default:
				}
				end := min(off+step, len(payload))
				if _, err := app.Write(payload[off:end]); err != nil {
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
