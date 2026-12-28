package http

import (
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	"go.uber.org/zap"
)

// openCallBodyPrefixCap bounds how many raw response body bytes an
// OpenCallRecord copies for out-of-band observers so a streaming watch with
// initial handshake/snapshot chunks preserves its wire prefix without
// unbounded memory growth or concurrent reads of the parser's live buffer.
const openCallBodyPrefixCap = 64 * 1024

// OpenCallRecord is a read-only view of one in-flight HTTP/1.1 exchange whose
// final response headers are whole and whose response body is still open.
//
// All exported fields are immutable once RegisterOpenHTTP is invoked. The
// parser goroutine updates only the unexported lastReadNs and bodyPrefix
// fields via atomic/mutex helpers so observers on other goroutines never
// race with or disturb the live recording.
type OpenCallRecord struct {
	Session          *supervisor.Session
	ConnID           string
	ReqTimestamp     time.Time
	RespHeadAt       time.Time
	RawReq           []byte
	RawRespHead      []byte
	StatusCode       int
	ContentLength    int
	HasContentLength bool
	Chunked          bool
	TLS              bool
	DestPort         uint
	IsPollLane       bool

	lastReadNs atomic.Int64

	bodyMu        sync.Mutex
	bodyPrefix    []byte
	bodyTruncated bool
}

// LastRead returns the capture timestamp (Chunk.ReadAt) of the most recent
// upstream chunk observed for this response, or the zero time if none carried
// a timestamp. Safe for concurrent use.
func (r *OpenCallRecord) LastRead() time.Time {
	if r == nil {
		return time.Time{}
	}
	ns := r.lastReadNs.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

func (r *OpenCallRecord) setLastRead(t time.Time) {
	if r == nil || t.IsZero() {
		return
	}
	r.lastReadNs.Store(t.UnixNano())
}

// BodyPrefix returns an independent copy of the raw wire response body bytes
// observed so far (up to openCallBodyPrefixCap) and whether additional body
// bytes arrived past that cap. Safe for concurrent use.
func (r *OpenCallRecord) BodyPrefix() ([]byte, bool) {
	if r == nil {
		return nil, false
	}
	r.bodyMu.Lock()
	defer r.bodyMu.Unlock()
	if len(r.bodyPrefix) == 0 {
		return nil, r.bodyTruncated
	}
	out := make([]byte, len(r.bodyPrefix))
	copy(out, r.bodyPrefix)
	return out, r.bodyTruncated
}

func (r *OpenCallRecord) appendBody(p []byte) {
	if r == nil || len(p) == 0 {
		return
	}
	r.bodyMu.Lock()
	defer r.bodyMu.Unlock()
	if r.bodyTruncated {
		return
	}
	rem := openCallBodyPrefixCap - len(r.bodyPrefix)
	if rem <= 0 {
		r.bodyTruncated = true
		return
	}
	if len(p) > rem {
		r.bodyPrefix = append(r.bodyPrefix, p[:rem]...)
		r.bodyTruncated = true
		return
	}
	r.bodyPrefix = append(r.bodyPrefix, p...)
}

// OpenCallObserver is notified by the HTTP/1.1 V2 recorder when an exchange's
// final response headers become whole (while the body is still open) and when
// that exchange ends (via the returned unregister function).
//
// Implementations MUST NOT block, wake the parser, emit mocks, mutate the
// Session or its FakeConn streams, or touch open-at-stop accounting.
type OpenCallObserver interface {
	RegisterOpenHTTP(rec *OpenCallRecord) (unregister func())
}

type openCallObserverBox struct {
	obs OpenCallObserver
}

var defaultOpenCallObserver atomic.Pointer[openCallObserverBox]

func isNilOpenCallObserver(obs any) bool {
	if obs == nil {
		return true
	}
	rv := reflect.ValueOf(obs)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

// SetDefaultOpenCallObserver installs a process-wide fallback OpenCallObserver
// used when Session.OpenHTTPObserver is not set. Passing nil or a typed-nil
// value clears the fallback. Safe for concurrent use.
func SetDefaultOpenCallObserver(obs OpenCallObserver) {
	if isNilOpenCallObserver(obs) {
		defaultOpenCallObserver.Store(nil)
		return
	}
	defaultOpenCallObserver.Store(&openCallObserverBox{obs: obs})
}

func (h *HTTP) openCallObserverFor(sess *supervisor.Session) OpenCallObserver {
	if sess != nil {
		if raw := sess.OpenHTTPObserver(); raw != nil {
			if obs, ok := raw.(OpenCallObserver); ok && !isNilOpenCallObserver(obs) {
				return obs
			}
		}
	}
	if box := defaultOpenCallObserver.Load(); box != nil && box.obs != nil {
		return box.obs
	}
	return nil
}

// openCallTracker tracks one HTTP/1.1 exchange inside recordV2 on the parser
// goroutine. Nil is a zero-cost no-op.
type openCallTracker struct {
	obs        OpenCallObserver
	sess       *supervisor.Session
	h          *HTTP
	rawReq     []byte
	reqTs      time.Time
	respHeadAt time.Time
	initReadAt time.Time
	destPort   uint

	registered bool
	closed     bool
	rec        *OpenCallRecord
	unregister func()
}

func newOpenCallTracker(
	obs OpenCallObserver,
	sess *supervisor.Session,
	h *HTTP,
	rawReq []byte,
	reqTs, respHeadAt, initReadAt time.Time,
	destPort uint,
) *openCallTracker {
	if obs == nil {
		return nil
	}
	return &openCallTracker{
		obs:        obs,
		sess:       sess,
		h:          h,
		rawReq:     rawReq,
		reqTs:      reqTs,
		respHeadAt: respHeadAt,
		initReadAt: initReadAt,
		destPort:   destPort,
	}
}

func (t *openCallTracker) register(head, initialBody []byte, status, contentLength int, chunked bool, readAt time.Time) {
	if t == nil || t.closed || t.registered {
		return
	}
	lr := readAt
	if lr.IsZero() {
		lr = t.initReadAt
	}
	reqCopy := make([]byte, len(t.rawReq))
	copy(reqCopy, t.rawReq)
	headCopy := make([]byte, len(head))
	copy(headCopy, head)

	var connID string
	var tls bool
	var recPort uint
	if t.sess != nil {
		connID = t.sess.ClientConnID
		tls = t.sess.Opts.TLS
		recPort = recordedDestPort(t.destPort, t.sess.Opts)
	}
	rec := &OpenCallRecord{
		Session:          t.sess,
		ConnID:           connID,
		ReqTimestamp:     t.reqTs,
		RespHeadAt:       t.respHeadAt,
		RawReq:           reqCopy,
		RawRespHead:      headCopy,
		StatusCode:       status,
		ContentLength:    contentLength,
		HasContentLength: hasContentLengthHeader(head),
		Chunked:          chunked,
		TLS:              tls,
		DestPort:         recPort,
		IsPollLane:       t.h != nil && t.h.isPollLaneRequest(reqCopy),
	}
	rec.setLastRead(lr)
	if len(initialBody) > 0 {
		rec.appendBody(initialBody)
	}
	t.rec = rec
	t.registered = true
	t.callRegister(rec)
}

func (t *openCallTracker) safeLogger() *zap.Logger {
	if t.h != nil && t.h.Logger != nil {
		return t.h.Logger
	}
	if t.sess != nil && t.sess.Logger != nil {
		return t.sess.Logger
	}
	return nil
}

func (t *openCallTracker) callRegister(rec *OpenCallRecord) {
	defer func() {
		if r := recover(); r != nil {
			t.closed = true
			t.unregister = nil
			if l := t.safeLogger(); l != nil {
				l.Warn("open-call observer panicked during RegisterOpenHTTP; dropping tracker",
					zap.Any("panic", r),
					zap.String("connID", rec.ConnID),
				)
			}
		}
	}()
	t.unregister = t.obs.RegisterOpenHTTP(rec)
}

func (t *openCallTracker) callUnregister(unreg func()) {
	defer func() {
		if r := recover(); r != nil {
			if l := t.safeLogger(); l != nil {
				l.Warn("open-call observer panicked during unregister",
					zap.Any("panic", r),
				)
			}
		}
	}()
	unreg()
}

// onInitialBuffer checks an already-accumulated response buffer (for example a
// prefetched Expect: 100-continue response) when frame.end reported !done && err == nil.
// It is a no-op if the call is already registered or headers have not completed.
func (t *openCallTracker) onInitialBuffer(frame *messageFrame, msg []byte, readAt time.Time) {
	if t == nil || t.closed || t.registered || len(msg) == 0 || frame == nil || !frame.headDone {
		return
	}
	head := msg[frame.headStart:frame.bodyStart]
	t.register(head, msg[frame.bodyStart:], frame.status, frame.contentLength, frame.chunked, readAt)
}

// onInMemoryProgress is called by the response reader after a chunk has been
// appended to msg at offset from and frame.end(msg) reported !done && err == nil.
func (t *openCallTracker) onInMemoryProgress(frame *messageFrame, msg []byte, from int, readAt time.Time) {
	if t == nil || t.closed {
		return
	}
	if !readAt.IsZero() {
		t.initReadAt = readAt
	}
	if t.registered {
		t.rec.setLastRead(readAt)
		if from < len(msg) {
			t.rec.appendBody(msg[from:])
		}
		return
	}
	if frame == nil || !frame.headDone {
		return
	}
	head := msg[frame.headStart:frame.bodyStart]
	t.register(head, msg[frame.bodyStart:], frame.status, frame.contentLength, frame.chunked, readAt)
}

// onSpillTransition is called when a chunk completes the response head and
// transitions directly to streaming spill while !done. It is a no-op if the
// call is already registered (for example when stop-drain re-enters spill with
// discardBody=true on an already-registered in-memory response).
func (t *openCallTracker) onSpillTransition(head, initialBody []byte, readAt time.Time) {
	if t == nil || t.closed || t.registered {
		return
	}
	h, _, status, ok := messageHead(head, true)
	if !ok {
		return
	}
	cl, chunked, err := parseHeaders(h, true)
	if err != nil {
		return
	}
	t.register(h, initialBody, status, cl, chunked, readAt)
}

// onSpilledChunk updates lastRead and bounded body prefix on subsequent
// streamed-to-spill chunks.
func (t *openCallTracker) onSpilledChunk(body []byte, readAt time.Time) {
	if t == nil || t.closed || !t.registered {
		return
	}
	t.rec.setLastRead(readAt)
	if len(body) > 0 {
		t.rec.appendBody(body)
	}
}

func (t *openCallTracker) close() {
	if t == nil || t.closed {
		return
	}
	t.closed = true
	if t.unregister != nil {
		unreg := t.unregister
		t.unregister = nil
		t.callUnregister(unreg)
	}
}

// hasContentLengthHeader reports whether head contains any Content-Length
// header field, even when Transfer-Encoding: chunked is also present (where
// parseHeaders returns contentLength = -1 per RFC 9112 §6.3).
func hasContentLengthHeader(head []byte) bool {
	found := false
	_ = headerFields(head, func(name, _ []byte) {
		if asciiEqualFold(name, "content-length") {
			found = true
		}
	})
	return found
}
