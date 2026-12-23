package proxy

import (
	"encoding/binary"
	"sync"
	"time"

	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"golang.org/x/net/http2"
)

// callWindows holds the windows (syncMock.OpenWindow) of one connection's gRPC
// calls by stream id: each opens as its request's first frame is read, before
// the app can read it (started), and holds every per-test mock the app makes
// from then on that may be the call's, so no reaper drops one while the call
// is in flight (the stale cutoff another request's verdict runs, a duplicate's
// prune). Its capture takes it (take) and decides it as the HTTP/1 capture
// decides a request's (conn.CaptureGRPC); a reset ends it (reset), and the
// connection's end, or a parser that gives up on it, ends what is left (stop).
type callWindows struct {
	mgr *syncMock.SyncMockManager
	// synchronous: the recording is --sync's. Its manager holds the mocks
	// the app makes for its calls' windows only once it has seen the
	// recording's first request (SetFirstRequestSignaled); before, each goes
	// out at once, owned by no test. A call that may be recorded signals it
	// as its window opens, before the app can read it, as the HTTP/1
	// ingress's request does: else a recording of gRPC calls alone maps no
	// mock to any of its test cases.
	synchronous bool
	// starts follows the client's frames; only its forwarder's goroutine
	// touches it (started).
	starts startScanner
	mu     sync.Mutex
	open   map[uint32]*syncMock.Window
	// stopped: the connection's calls are all handled, or its parser gave
	// up on it; no window opens any more. Under mu.
	stopped bool
	// sample, when set, is the recording's sampling (--enable-sampling): a
	// slot of the concurrent captures it allows, taken without waiting as a
	// call opens, or ok false when they are all taken. An HTTP/1.x ingress
	// takes one per connection; a gRPC connection carries every call of a
	// client for hours, so each call takes its own. slots holds the release
	// of each call that took one, until its capture is done (release);
	// sampledOut the calls that found none, which are forwarded and not
	// recorded. Under mu.
	sample     func() (release func(), ok bool)
	slots      map[uint32]func()
	sampledOut map[uint32]bool
}

func newCallWindows(mgr *syncMock.SyncMockManager, synchronous bool, sample func() (release func(), ok bool)) *callWindows {
	return &callWindows{
		mgr: mgr, synchronous: synchronous, open: make(map[uint32]*syncMock.Window),
		sample: sample, slots: make(map[uint32]func()), sampledOut: make(map[uint32]bool),
	}
}

// started opens, at, the window of each call whose request b, the client's
// next bytes, opens: at is b's stamp, taken before b is written to the app.
// With --sync, a call read while the memory guard had not paused recording
// (paused false), which may be recorded, signals the recording's first
// request (synchronous).
func (c *callWindows) started(b []byte, at time.Time, paused bool) {
	for _, id := range c.starts.scan(b) {
		w := c.mgr.OpenWindow(at, nil)
		c.mu.Lock()
		if c.stopped {
			c.mu.Unlock()
			w.Close()
			continue
		}
		c.open[id] = w
		if c.sample != nil {
			if release, ok := c.sample(); ok {
				c.slots[id] = release
			} else {
				c.sampledOut[id] = true
			}
		}
		c.mu.Unlock()
		if (c.synchronous || c.mgr.BufferOnFirstRequest()) && !paused {
			c.mgr.SetFirstRequestSignaled()
		}
	}
}

// take hands the window of stream id's call to its capture, which decides it;
// nil when it has none (a reset ended it, or none opened).
func (c *callWindows) take(id uint32) *syncMock.Window {
	c.mu.Lock()
	defer c.mu.Unlock()
	w := c.open[id]
	delete(c.open, id)
	return w
}

// unsampled reports whether stream id's call found no sampling slot as it
// opened: it is forwarded, not recorded.
func (c *callWindows) unsampled(id uint32) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.sampledOut[id]
	delete(c.sampledOut, id)
	return out
}

// release gives back the sampling slot stream id's call took, if it took
// one: its capture is done, or it ended without one.
func (c *callWindows) release(id uint32) {
	c.mu.Lock()
	rel := c.slots[id]
	delete(c.slots, id)
	delete(c.sampledOut, id)
	c.mu.Unlock()
	if rel != nil {
		rel()
	}
}

// reset ends the window of stream id's call, which was reset before it was
// complete: no test case is built of it, and its sampling slot is free.
func (c *callWindows) reset(id uint32) {
	c.take(id).Close()
	c.release(id)
}

// stop ends every window still open and opens none from then on; every
// sampling slot still held is given back.
func (c *callWindows) stop() {
	c.mu.Lock()
	c.stopped = true
	open := c.open
	c.open = make(map[uint32]*syncMock.Window)
	slots := c.slots
	c.slots = make(map[uint32]func())
	c.sampledOut = make(map[uint32]bool)
	c.mu.Unlock()
	for _, w := range open {
		w.Close()
	}
	for _, rel := range slots {
		rel()
	}
}

// startScanner follows the HTTP/2 frames a client sends its app, from the
// connection's preface on, across the reads they arrive in, and finds each
// HEADERS frame that opens a stream: one on a stream id above every stream it
// opened before. A client opens its streams in increasing order (RFC 9113
// §5.1.1); a HEADERS frame on a stream it opened already is that request's
// trailers. A frame opens its call where its header is complete: the app
// cannot read the call's request before that.
type startScanner struct {
	preface int // bytes of the client's preface read
	hdr     [frameHeaderSize]byte
	have    int    // bytes held of the header of the frame in progress
	left    int    // bytes left of the payload of the frame in progress
	last    uint32 // the highest stream id a HEADERS frame opened
}

// scan follows b, the client's next bytes, and returns, in order, the ids of
// the streams the HEADERS frames whose header b completes open.
func (s *startScanner) scan(b []byte) []uint32 {
	var out []uint32
	if k := min(len(http2.ClientPreface)-s.preface, len(b)); k > 0 {
		s.preface += k
		b = b[k:]
	}
	for i := 0; i < len(b); {
		if s.have < frameHeaderSize {
			k := copy(s.hdr[s.have:], b[i:])
			s.have += k
			i += k
			if s.have < frameHeaderSize {
				break
			}
			s.left = int(s.hdr[0])<<16 | int(s.hdr[1])<<8 | int(s.hdr[2])
			id := binary.BigEndian.Uint32(s.hdr[5:]) & (1<<31 - 1)
			if http2.FrameType(s.hdr[3]) == http2.FrameHeaders && id > s.last {
				s.last = id
				out = append(out, id)
			}
		}
		k := min(s.left, len(b)-i)
		s.left -= k
		i += k
		if s.left == 0 {
			s.have = 0
		}
	}
	return out
}
