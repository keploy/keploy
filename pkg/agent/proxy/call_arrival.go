package proxy

import (
	"context"
	"crypto/tls"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.keploy.io/server/v3/pkg/agent"
	pTls "go.keploy.io/server/v3/pkg/agent/proxy/tls"
	"go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/models"
)

// arrivalTracker tracks per-connection and per-request arrival timestamps from
// accept() and the first Read() bytes of each request so misses whose parser
// dispatch (MarkCallRound) lagged past response receipt keep their real
// arrival time without backdating genuine post-response calls on fresh,
// idle-pooled, pre-warmed, TLS, keep-alive, one-way, or multiplexed connections.
type arrivalTracker struct {
	mu                sync.Mutex
	acceptAt          time.Time
	acceptTest        string
	reqAt             time.Time
	reqAtKernel       bool
	wroteOnce         bool
	firstCallDone     bool
	firstReadDone     bool
	firstBytesWaiting bool
	rawSuperseded     bool
	hasStamp          atomic.Bool
	disabled          atomic.Bool
}

func (a *arrivalTracker) wantKernelRxAt() bool {
	return a != nil && !a.disabled.Load() && !a.hasStamp.Load()
}

func (a *arrivalTracker) disable() {
	if a == nil {
		return
	}
	a.disabled.Store(true)
	a.mu.Lock()
	a.reqAt = time.Time{}
	a.reqAtKernel = false
	a.hasStamp.Store(false)
	a.mu.Unlock()
}

func (a *arrivalTracker) needFirstReadCheck() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	need := !a.firstReadDone && !a.wroteOnce && !a.firstCallDone
	a.mu.Unlock()
	return need
}

func (a *arrivalTracker) recordFirstReadWaiting(waiting bool) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if !a.firstReadDone {
		a.firstReadDone = true
		a.firstBytesWaiting = waiting
	}
	a.mu.Unlock()
}

func (a *arrivalTracker) onRead(at time.Time, fromKernel bool) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if a.reqAt.IsZero() {
		a.reqAt = at
		a.reqAtKernel = fromKernel
		a.hasStamp.Store(true)
	}
	a.mu.Unlock()
}

func resolveRxAt(rxAt, now time.Time) (time.Time, bool) {
	if rxAt.IsZero() || rxAt.After(now) {
		return now, false
	}
	return rxAt, true
}

func (a *arrivalTracker) onWrite() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.wroteOnce = true
	a.firstCallDone = true
	a.reqAt = time.Time{}
	a.reqAtKernel = false
	a.hasStamp.Store(a.rawSuperseded)
	a.mu.Unlock()
}

func (a *arrivalTracker) resetNoResponse() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.firstCallDone = true
	a.reqAt = time.Time{}
	a.reqAtKernel = false
	a.hasStamp.Store(a.rawSuperseded)
	a.mu.Unlock()
}

func (a *arrivalTracker) onTLSHandshakeDone() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.wroteOnce = true
	a.firstCallDone = true
	a.reqAt = time.Time{}
	a.reqAtKernel = false
	a.rawSuperseded = true
	// Proxy-terminated TLS connections never use kernel receive timestamps (no
	// kernel time -> in-test misses stay in their test), so disable raw Recvmsg.
	a.hasStamp.Store(true)
	a.mu.Unlock()
}

func (a *arrivalTracker) isRawSuperseded() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	sup := a.rawSuperseded
	a.mu.Unlock()
	return sup
}

// takeCallAt returns the arrival instant for the call currently being reported
// on this connection, consuming it so subsequent calls never reuse an earlier
// call's timestamp.
//
// Rules:
//  1. Disabled parsers (anything outside integrations.AnswersEveryRequest,
//     plus ReadsAhead / RequestHolding parsers) always return zero so
//     MarkCallRound's per-call timestamp is preserved without a one-way
//     message (memcached noreply, quiet Couchbase, Pulsar ACK/FLOW) or an
//     earlier multiplexed stream bleeding into a later post-response call.
//  2. The very first call on a freshly accepted plaintext connection (no Write
//     yet, not yet consumed, and first request bytes already queued in the
//     socket before the first Read) whose connection was accepted while
//     markedTest was already open uses acceptAt. Connections dialled in the
//     test and left idle in a client pool until after the response have no
//     bytes waiting at the first Read, so they use reqAt instead.
//  3. All other calls (keep-alive subsequent calls, post-TLS-handshake calls,
//     pre-warmed idle connections, idle-pooled connections, calls after
//     no-response commands, gap-started calls reaching into a later test) use
//     reqAt captured on the first Read that returned bytes for that request.
func (a *arrivalTracker) takeCallAt(markedTest string) (time.Time, bool) {
	if a == nil || a.disabled.Load() {
		return time.Time{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.disabled.Load() {
		return time.Time{}, false
	}
	if a.reqAtKernel && !a.reqAt.IsZero() {
		at := a.reqAt
		a.firstCallDone = true
		a.reqAt = time.Time{}
		a.reqAtKernel = false
		a.hasStamp.Store(a.rawSuperseded)
		return at, true
	}
	if !a.wroteOnce && !a.firstCallDone && a.firstBytesWaiting && !a.acceptAt.IsZero() && markedTest != "" && a.acceptTest == markedTest {
		a.firstCallDone = true
		a.reqAt = time.Time{}
		a.reqAtKernel = false
		a.hasStamp.Store(a.rawSuperseded)
		return a.acceptAt, false
	}
	at := a.reqAt
	a.firstCallDone = true
	a.reqAt = time.Time{}
	a.reqAtKernel = false
	a.hasStamp.Store(a.rawSuperseded)
	return at, false
}

type connArrivalKey struct{}

func withConnArrival(ctx context.Context, a *arrivalTracker) context.Context {
	if a == nil {
		return ctx
	}
	return context.WithValue(ctx, connArrivalKey{}, a)
}

func connArrivalFrom(ctx context.Context) *arrivalTracker {
	if ctx == nil {
		return nil
	}
	a, _ := ctx.Value(connArrivalKey{}).(*arrivalTracker)
	return a
}

// arrivalConn wraps a client net.Conn inside serveConnection (after acceptedConn
// and pairedDest, and again above *tls.Conn once a TLS handshake completes) to
// timestamp each request's first Read bytes and reset on Write or no-response
// command completion while preserving NetConn, Unwrap, SyscallConn,
// HoldTLSLayer, and half-close capabilities.
type arrivalConn struct {
	net.Conn
	a       *arrivalTracker
	tracked *trackedConn
	outer   bool
}

func findTrackedConn(c net.Conn) *trackedConn {
	for cur := c; cur != nil; {
		if tc, ok := cur.(*trackedConn); ok {
			return tc
		}
		switch u := cur.(type) {
		case interface{ Unwrap() net.Conn }:
			cur = u.Unwrap()
		case interface{ NetConn() net.Conn }:
			cur = u.NetConn()
		default:
			return nil
		}
	}
	return nil
}

func newArrivalConn(c net.Conn, a *arrivalTracker) net.Conn {
	if c == nil || a == nil {
		return c
	}
	tc := findTrackedConn(c)
	if rxTimestampsSupported {
		enableConnRxTimestamp(c)
		if tc != nil {
			tc.attachRxTracker(a)
		}
	}
	return &arrivalConn{Conn: c, a: a, tracked: tc}
}

func newOuterArrivalConn(c net.Conn, a *arrivalTracker) net.Conn {
	if c == nil || a == nil {
		return c
	}
	return &arrivalConn{Conn: c, a: a, outer: true}
}

func (c *arrivalConn) Read(b []byte) (int, error) {
	if c.a.disabled.Load() || (!c.outer && c.a.isRawSuperseded()) {
		return c.Conn.Read(b)
	}
	if c.outer {
		n, err := c.Conn.Read(b)
		if n > 0 && !c.a.disabled.Load() {
			c.a.onRead(time.Now(), false)
		}
		return n, err
	}
	if c.a.needFirstReadCheck() {
		c.a.recordFirstReadWaiting(connHasBufferedBytes(c.Conn))
	}
	if c.tracked != nil {
		n, err := c.Conn.Read(b)
		if n > 0 && !c.a.disabled.Load() {
			at, fromKernel := resolveRxAt(c.tracked.takeRxTimestamp(), time.Now())
			c.a.onRead(at, fromKernel)
		}
		return n, err
	}
	if rxTimestampsSupported && c.a.wantKernelRxAt() {
		n, rxAt, err := readConnWithRxTimestamp(c.Conn, b)
		if n > 0 && !c.a.disabled.Load() {
			at, fromKernel := resolveRxAt(rxAt, time.Now())
			c.a.onRead(at, fromKernel)
		}
		return n, err
	}
	n, err := c.Conn.Read(b)
	if n > 0 && !c.a.disabled.Load() {
		c.a.onRead(time.Now(), false)
	}
	return n, err
}

func (c *arrivalConn) Write(b []byte) (int, error) {
	if c.a.disabled.Load() || (!c.outer && c.a.isRawSuperseded()) {
		return c.Conn.Write(b)
	}
	c.a.onWrite()
	return c.Conn.Write(b)
}

func (c *arrivalConn) ResetCallArrival() {
	c.a.resetNoResponse()
}

func (c *arrivalConn) NetConn() net.Conn { return c.Conn }

func (c *arrivalConn) Unwrap() net.Conn { return c.Conn }

func (c *arrivalConn) HoldTLSLayer(l *tls.Conn) { pTls.PassTLSLayer(c.Conn, l) }

func (c *arrivalConn) SyscallConn() (syscall.RawConn, error) {
	if sc, ok := c.Conn.(syscall.Conn); ok {
		return sc.SyscallConn()
	}
	return nil, syscall.EINVAL
}

func (c *arrivalConn) CloseWrite() error {
	return util.CloseWriteIfPossible(c.Conn)
}

func (c *arrivalConn) CloseRead() error {
	if cr, ok := c.Conn.(interface{ CloseRead() error }); ok {
		return cr.CloseRead()
	}
	return nil
}

func (p *Proxy) openExactTest(inst uint32) string {
	mm := p.missManager(inst)
	if mm == nil {
		return ""
	}
	if v := mm.exactView(); v != nil {
		return v.test
	}
	return ""
}

func (p *Proxy) openExactTestForConn(conn net.Conn) string {
	if conn != nil {
		if v, ok := p.pairs.Load(pairKey(conn)); ok {
			if pairing, ok := v.(agent.ProxyConnPairing); ok && pairing.Dst != nil && pairing.Dst.Instance != 0 {
				return p.openExactTest(pairing.Dst.Instance)
			}
		}
	}
	return p.openExactTest(0)
}

func (p *Proxy) noteAcceptedArrival(conn net.Conn, acceptAt time.Time, acceptTest string) {
	if conn == nil {
		return
	}
	if rule := p.getSession(); rule != nil && rule.Mode != models.MODE_TEST {
		return
	}
	if acceptAt.IsZero() {
		acceptAt = time.Now()
		if acceptTest == "" {
			acceptTest = p.openExactTestForConn(conn)
		}
	}
	key := pairKey(conn)
	p.connArrivals.LoadOrStore(key, &arrivalTracker{
		acceptAt:   acceptAt,
		acceptTest: acceptTest,
	})
}

func (p *Proxy) takeAcceptedArrival(conn net.Conn) *arrivalTracker {
	if conn == nil {
		return nil
	}
	if v, ok := p.connArrivals.LoadAndDelete(pairKey(conn)); ok {
		if a, ok := v.(*arrivalTracker); ok {
			return a
		}
	}
	return nil
}

func (p *Proxy) deleteAcceptedArrival(conn net.Conn) {
	if conn == nil {
		return
	}
	p.connArrivals.Delete(pairKey(conn))
}
