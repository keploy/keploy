package proxy

import (
	"encoding/binary"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	Utils "go.keploy.io/server/v3/pkg/agent/hooks/conn"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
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
	logger     *zap.Logger
	loadOpts   func() models.IncomingOptions
}

func newCallWindows(mgr *syncMock.SyncMockManager, synchronous bool, sample func() (release func(), ok bool)) *callWindows {
	return &callWindows{
		mgr: mgr, synchronous: synchronous, open: make(map[uint32]*syncMock.Window),
		sample: sample, slots: make(map[uint32]func()), sampledOut: make(map[uint32]bool),
	}
}

// setFilter attaches ingress filter options so filtered gRPC/h2c health probes
// (e.g. /grpc.health.v1.Health/Check or Host-filtered probes) do not latch
// SetFirstRequestSignaled before the first real application request arrives.
func (c *callWindows) setFilter(logger *zap.Logger, loadOpts func() models.IncomingOptions) {
	if c == nil {
		return
	}
	c.logger = logger
	c.loadOpts = loadOpts
}

// started opens, at, the window of each call whose request b, the client's
// next bytes, opens: at is b's stamp, taken before b is written to the app.
// With --sync or BufferOnFirstRequest, a non-filtered call read while the
// memory guard had not paused recording (paused false) signals the recording's
// first request.
func (c *callWindows) started(b []byte, at time.Time, paused bool) {
	var opts models.IncomingOptions
	var hasFilters bool
	if c.loadOpts != nil && !c.mgr.FirstReqSeenFast() {
		opts = c.loadOpts()
		hasFilters = len(opts.Filters) > 0
	}
	evts := c.starts.scanEvents(b, hasFilters)
	for _, ev := range evts {
		if ev.opened {
			w := c.mgr.OpenWindow(at, nil)
			c.mu.Lock()
			if c.stopped {
				c.mu.Unlock()
				w.Close()
				continue
			}
			c.open[ev.id] = w
			if c.sample != nil {
				if release, ok := c.sample(); ok {
					c.slots[ev.id] = release
				} else {
					c.sampledOut[ev.id] = true
				}
			}
			c.mu.Unlock()
		}
		if (c.synchronous || c.mgr.BufferOnFirstRequest()) && !paused && !c.mgr.FirstReqSeenFast() {
			if !hasFilters {
				if ev.opened {
					c.mgr.SetFirstRequestSignaled()
				}
			} else if ev.headersDone {
				if ev.req == nil || !Utils.IsIngressFiltered(c.logger, ev.req, opts) {
					c.mgr.SetFirstRequestSignaled()
				}
			}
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

	// Lightweight HPACK state used only while ingress filters are active and
	// firstReqSeen is still false so filtered gRPC/h2c health probes do not
	// prematurely latch firstReqSeen before the first real request.
	hdec       *hpack.Decoder
	curStream  uint32
	curCapture bool
	curPayload []byte
	curBlock   []byte
	curFlags   http2.Flags
	curType    http2.FrameType
	curFailed  bool
}

type startEvent struct {
	id          uint32
	opened      bool
	headersDone bool
	req         *http.Request
}

// scan follows b, the client's next bytes, and returns, in order, the ids of
// the streams the HEADERS frames whose header b completes open.
func (s *startScanner) scan(b []byte) []uint32 {
	evts := s.scanEvents(b, false)
	if len(evts) == 0 {
		return nil
	}
	out := make([]uint32, 0, len(evts))
	for _, ev := range evts {
		if ev.opened {
			out = append(out, ev.id)
		}
	}
	return out
}

const maxScanHeaderBlockBytes = 64 << 10

func (s *startScanner) scanEvents(b []byte, decodeHeaders bool) []startEvent {
	var out []startEvent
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
			s.curType = http2.FrameType(s.hdr[3])
			s.curFlags = http2.Flags(s.hdr[4])
			id := binary.BigEndian.Uint32(s.hdr[5:]) & (1<<31 - 1)
			s.curCapture = false
			s.curPayload = s.curPayload[:0]
			if s.curType == http2.FrameHeaders && id > s.last {
				s.last = id
				out = append(out, startEvent{id: id, opened: true})
				if decodeHeaders {
					s.curStream = id
					s.curCapture = true
					s.curBlock = s.curBlock[:0]
					s.curFailed = false
				}
			} else if decodeHeaders && s.curType == http2.FrameContinuation && s.curStream != 0 && id == s.curStream {
				s.curCapture = true
			}
		}
		k := min(s.left, len(b)-i)
		if s.curCapture && !s.curFailed && k > 0 {
			if len(s.curPayload)+k <= maxScanHeaderBlockBytes {
				s.curPayload = append(s.curPayload, b[i:i+k]...)
			} else {
				s.curFailed = true
			}
		}
		s.left -= k
		i += k
		if s.left == 0 {
			s.have = 0
			if s.curCapture {
				s.finishHeaderFrame(&out)
			}
		}
	}
	return out
}

func (s *startScanner) finishHeaderFrame(out *[]startEvent) {
	payload := s.curPayload
	if !s.curFailed && s.curType == http2.FrameHeaders {
		var padLen int
		if s.curFlags.Has(http2.FlagHeadersPadded) {
			if len(payload) < 1 {
				s.curFailed = true
			} else {
				padLen = int(payload[0])
				payload = payload[1:]
			}
		}
		if !s.curFailed && s.curFlags.Has(http2.FlagHeadersPriority) {
			if len(payload) < 5 {
				s.curFailed = true
			} else {
				payload = payload[5:]
			}
		}
		if !s.curFailed {
			if padLen > len(payload) {
				s.curFailed = true
			} else {
				payload = payload[:len(payload)-padLen]
			}
		}
	}
	if !s.curFailed {
		if len(s.curBlock)+len(payload) <= maxScanHeaderBlockBytes {
			s.curBlock = append(s.curBlock, payload...)
		} else {
			s.curFailed = true
		}
	}
	endHeaders := (s.curType == http2.FrameHeaders && s.curFlags.Has(http2.FlagHeadersEndHeaders)) ||
		(s.curType == http2.FrameContinuation && s.curFlags.Has(http2.FlagContinuationEndHeaders))
	if !endHeaders {
		return
	}
	id := s.curStream
	s.curStream = 0
	s.curCapture = false
	var req *http.Request
	if !s.curFailed && len(s.curBlock) > 0 {
		req = s.decodeFilterRequest(s.curBlock)
	}
	s.curBlock = s.curBlock[:0]
	*out = append(*out, startEvent{id: id, headersDone: true, req: req})
}

func (s *startScanner) decodeFilterRequest(block []byte) *http.Request {
	hdr := make(http.Header)
	var method, path, authority string
	if s.hdec == nil {
		s.hdec = hpack.NewDecoder(4096, nil)
	}
	s.hdec.SetEmitFunc(func(f hpack.HeaderField) {
		switch f.Name {
		case ":method":
			method = f.Value
		case ":path":
			path = f.Value
		case ":authority":
			authority = f.Value
		default:
			if !strings.HasPrefix(f.Name, ":") {
				hdr.Add(f.Name, f.Value)
			}
		}
	})
	if _, err := s.hdec.Write(block); err != nil {
		return nil
	}
	if err := s.hdec.Close(); err != nil {
		return nil
	}
	if method == "" {
		method = http.MethodPost
	}
	if authority != "" && hdr.Get("Host") == "" {
		hdr.Set("Host", authority)
	}
	u := &url.URL{Path: path}
	if idx := strings.IndexByte(path, '?'); idx >= 0 {
		u.Path = path[:idx]
		u.RawQuery = path[idx+1:]
	}
	return &http.Request{
		Method: method,
		URL:    u,
		Host:   authority,
		Header: hdr,
	}
}
