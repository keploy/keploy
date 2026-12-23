package util

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/connseq"
)

// Predialed is the upstream connection the proxy opened for an application's
// connection while it held that connection's handshake (synhold): the
// application's connect completed only because this dial did, so the
// connection's first dial of the same address must use it rather than open a
// second one the application never made. Where handshakes are not held, the
// connection the MySQL detection probe dialled for it is kept the same way
// (Adopt).
type Predialed struct {
	mu      sync.Mutex
	addr    string
	aliases []string
	conn    net.Conn
	taken   bool
	// watchDone is closed when WatchUntilTaken's watch ends; nil when the
	// connection is not watched.
	watchDone chan struct{}
	// onClosed is what the watch runs, kept so a connection handed back
	// (Return) is watched again.
	onClosed func()

	// pending holds an upstream dial still in flight (AdoptPending).
	pending       bool
	pendingDone   <-chan struct{}
	pendingResult func() (net.Conn, error)
	pendingCancel context.CancelFunc
}

// NewPredialed wraps conn, dialled to addr by DialUpstream: a pre-dialled
// connection is read through its connseq.Upstream, as every connection to a
// destination is, and watched through the Upstream's socket.
func NewPredialed(addr string, conn *connseq.Upstream) *Predialed {
	return &Predialed{addr: addr, conn: conn}
}

// Addr is the address the connection was dialled at; "" for a nil one.
func (p *Predialed) Addr() string {
	if p == nil {
		return ""
	}
	return p.addr
}

// Alias lets a dial of addr take the connection too: the same destination
// spelled another way, as the TLS path spells it with the server name the
// application sent (host:port) where the connection was dialled at the
// address the application connected to. The pre-dialled connection reaches
// the address the application chose; redialling the name would open a second
// connection, possibly to another address the name resolves to.
func (p *Predialed) Alias(addr string) {
	if p == nil || addr == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.aliases = append(p.aliases, addr)
}

// Adopt makes conn, dialled at addr for an application's connection before
// anything was read from it, that connection's pre-dialled one: its first dial
// of addr takes it, as it takes one dialled while the handshake was held,
// rather than opening a second connection the application never made. The
// MySQL detection probe dials so on a host where handshakes are not held, to
// see whether the destination speaks first. conn may wrap the socket to replay
// bytes the probe already read from it.
func Adopt(addr string, conn net.Conn) *Predialed {
	return &Predialed{addr: addr, conn: conn}
}

// AdoptPending wraps an upstream dial still in flight at addr as a Predialed.
// When the client has already spoken first (such as sending a TLS ClientHello),
// handing the in-flight dial off here lets the proxy start the client-side TLS
// handshake immediately instead of blocking behind a slow upstream TCP connect,
// while the connection's first dial of addr still awaits and reuses that exact
// upstream connection. If nothing dials addr before the connection ends,
// CloseIfUnused cancels the dial and closes any socket that completed
// concurrently.
func AdoptPending(addr string, done <-chan struct{}, result func() (net.Conn, error), cancel context.CancelFunc) *Predialed {
	return &Predialed{
		addr:          addr,
		pending:       true,
		pendingDone:   done,
		pendingResult: result,
		pendingCancel: cancel,
	}
}

// Look takes the connection for a look at what its destination sends first
// (the MySQL detection probe), as the first dial of addr would, but hands it
// over even when the destination has already closed it: the look reads that
// close as the destination's answer to the application's connection, where a
// dial would open a fresh one. Return hands it back. nil when there is none to
// take (a nil Predialed, taken already, or dialled at another address).
func (p *Predialed) Look(addr string) net.Conn {
	c, _ := p.takeConn(context.Background(), "tcp", addr, false)
	return c
}

// Take is take for a dial made outside this package that dials addr itself
// when it returns nil: the live handler's dial of the app (PredialedFrom).
// Unlike take, it hands over the pre-dialled connection even if the app has
// already closed it: that connection is the one the app accepted for the
// caller while the handshake was held, so handing it over passes the app's
// close through instead of opening a second connection the caller never made.
func (p *Predialed) Take(addr string) net.Conn {
	c, _ := p.takeConn(context.Background(), "tcp", addr, false)
	return c
}

// predialedKey is the context key PredialedFrom reads.
type predialedKey struct{}

// WithPredialed is ctx carrying p, the connection the handshake hold dialed
// for the connection ctx is handed with: the live handler, which dials the
// app for itself, takes it (PredialedFrom) rather than open a second
// connection the application never made.
func WithPredialed(ctx context.Context, p *Predialed) context.Context {
	if p == nil {
		return ctx
	}
	return context.WithValue(ctx, predialedKey{}, p)
}

// PredialedFrom is the pre-dialled connection ctx carries (WithPredialed);
// nil, which takes nothing, when it carries none.
func PredialedFrom(ctx context.Context) *Predialed {
	p, _ := ctx.Value(predialedKey{}).(*Predialed)
	return p
}

// take hands the connection to the first dial of its address, once.
func (p *Predialed) take(network, addr string) net.Conn {
	c, _ := p.takeConn(context.Background(), network, addr, true)
	return c
}

// takeCtx is take bounded by ctx, returning a pending dial error if one failed.
func (p *Predialed) takeCtx(ctx context.Context, network, addr string) (net.Conn, error) {
	return p.takeConn(ctx, network, addr, true)
}

// takeConn is take; one the destination closed is handed over too unless
// dialling, which dials afresh instead.
func (p *Predialed) takeConn(ctx context.Context, network, addr string, dialling bool) (net.Conn, error) {
	if p == nil || !strings.HasPrefix(network, "tcp") {
		return nil, nil
	}
	p.mu.Lock()
	if p.taken || (addr != p.addr && !slices.Contains(p.aliases, addr)) {
		p.mu.Unlock()
		return nil, nil
	}
	p.taken = true
	pending := p.pending
	pendingDone := p.pendingDone
	pendingResult := p.pendingResult
	pendingCancel := p.pendingCancel
	done := p.watchDone
	conn := p.conn
	p.mu.Unlock()
	if pending {
		if ctx == nil {
			ctx = context.Background()
		}
		select {
		case <-pendingDone:
			if pendingCancel != nil {
				pendingCancel()
			}
			c, err := pendingResult()
			if err != nil {
				if dialling {
					return nil, err
				}
				return nil, nil
			}
			if c == nil {
				return nil, nil
			}
			p.mu.Lock()
			p.conn = c
			p.pending = false
			p.mu.Unlock()
			if dialling && closedByPeer(c) {
				_ = c.Close()
				return nil, nil
			}
			return c, nil
		case <-ctx.Done():
			if pendingCancel != nil {
				pendingCancel()
			}
			go func() {
				<-pendingDone
				if c, err := pendingResult(); err == nil && c != nil {
					_ = c.Close()
				}
			}()
			if dialling {
				return nil, ctx.Err()
			}
			return nil, nil
		}
	}
	if done != nil {
		// End the watch before the connection changes hands: a read
		// deadline in the past wakes it, and the connection is handed over
		// with none.
		_ = conn.SetReadDeadline(time.Unix(1, 0))
		<-done
		_ = conn.SetReadDeadline(time.Time{})
	}
	// A connection the destination has already closed is no use to the
	// dial: it dials afresh, as it did before connections were pre-dialled.
	if dialling && closedByPeer(conn) {
		_ = conn.Close()
		return nil, nil
	}
	return conn, nil
}

// CloseIfUnused closes the connection if no dial took it: the application's
// connection ended (or took a path that never dials) before its upstream was
// used.
func (p *Predialed) CloseIfUnused() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.taken {
		p.mu.Unlock()
		return
	}
	p.taken = true
	pending := p.pending
	pendingDone := p.pendingDone
	pendingResult := p.pendingResult
	pendingCancel := p.pendingCancel
	conn := p.conn
	p.mu.Unlock()
	if pending {
		if pendingCancel != nil {
			pendingCancel()
		}
		<-pendingDone
		if c, err := pendingResult(); err == nil && c != nil {
			_ = c.Close()
		}
		return
	}
	if conn != nil {
		_ = conn.Close()
	}
}

// Is reports whether conn is the pre-dialled connection, taken by a dial:
// the application's own upstream rather than one opened for the proxy's own
// purposes.
func (p *Predialed) Is(conn net.Conn) bool {
	if p == nil || conn == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.taken && p.conn == conn
}

// Return hands the pre-dialled connection back after a dial took it for a
// look and decided it is not its to keep (the MySQL detection probe): the
// next dial of its address takes it again, as if it had never been taken.
// replay, if not nil, is what that dial gets instead of the bare connection —
// it wraps it to replay bytes the look already read. It reports whether
// taken was the pre-dialled connection.
func (p *Predialed) Return(taken, replay net.Conn) bool {
	if p == nil || taken == nil {
		return false
	}
	p.mu.Lock()
	if !p.taken || p.conn != taken {
		p.mu.Unlock()
		return false
	}
	if replay != nil {
		p.conn = replay
	}
	p.taken = false
	p.watchDone = nil
	onClosed := p.onClosed
	p.mu.Unlock()
	p.WatchUntilTaken(onClosed)
	return true
}

// DialUpstream dials addr: every connection to a destination is opened here,
// the pre-dialled ones too, and read through the connseq.Upstream it returns,
// under any TLS, so the relay can number what the connection carries by what
// the destination had sent (connseq.Upstream).
func DialUpstream(ctx context.Context, d *net.Dialer, network, addr string) (*connseq.Upstream, error) {
	if d == nil {
		d = &net.Dialer{}
	}
	c, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	return connseq.NewUpstream(c), nil
}

// DialRaw dials addr, or returns pre — the connection pre-dialled while the
// application's handshake was held — the first time it is asked for its
// address. Every dial of a connection's upstream goes through here or
// DialTLS; a deliberate extra connection (the MySQL recorder's greeting
// fetch) dials on its own and never takes it.
func DialRaw(ctx context.Context, d *net.Dialer, network, addr string, pre *Predialed) (net.Conn, error) {
	c, _, err := dialRaw(ctx, d, network, addr, pre)
	return c, err
}

// dialRaw is DialRaw, reporting whether the connection was the pre-dialled
// one.
func dialRaw(ctx context.Context, d *net.Dialer, network, addr string, pre *Predialed) (net.Conn, bool, error) {
	takeCtx := ctx
	if d != nil && d.Timeout != 0 {
		var cancel context.CancelFunc
		takeCtx, cancel = context.WithTimeout(takeCtx, d.Timeout)
		defer cancel()
	}
	if d != nil && !d.Deadline.IsZero() {
		var cancel context.CancelFunc
		takeCtx, cancel = context.WithDeadline(takeCtx, d.Deadline)
		defer cancel()
	}
	c, err := pre.takeCtx(takeCtx, network, addr)
	if err != nil {
		return nil, false, err
	}
	if c != nil {
		return c, true, nil
	}
	u, err := DialUpstream(ctx, d, network, addr)
	if err != nil {
		return nil, false, err
	}
	return u, false, nil
}

// DialTLS is tls.Dialer.DialContext over DialRaw: the same ServerName
// inference and handshake, on a connection that may have been pre-dialled.
func DialTLS(ctx context.Context, d *net.Dialer, network, addr string, cfg *tls.Config, pre *Predialed) (*tls.Conn, error) {
	// The dialer's timeout and deadline bound the handshake too, as they do
	// in tls.Dialer.
	if d != nil && d.Timeout != 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d.Timeout)
		defer cancel()
	}
	if d != nil && !d.Deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, d.Deadline)
		defer cancel()
	}
	raw, wasPre, err := dialRaw(ctx, d, network, addr, pre)
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		cfg = &tls.Config{}
	}
	// As crypto/tls does for a dial: with no ServerName, use the host part
	// of the address, as written.
	if cfg.ServerName == "" {
		colon := strings.LastIndex(addr, ":")
		if colon == -1 {
			colon = len(addr)
		}
		c := cfg.Clone()
		c.ServerName = addr[:colon]
		cfg = c
	}
	conn := tls.Client(raw, cfg)
	err = conn.HandshakeContext(ctx)
	if err != nil && wasPre && closedBeforeAnswering(err) {
		// The pre-dialled connection sat idle since the application's
		// connect, and the destination closed it just as the handshake
		// began. A dial made now — as it was before connections were
		// pre-dialled — gets a fresh connection.
		_ = raw.Close()
		var u *connseq.Upstream
		if u, err = DialUpstream(ctx, d, network, addr); err != nil {
			return nil, err
		}
		raw = u
		conn = tls.Client(raw, cfg)
		err = conn.HandshakeContext(ctx)
	}
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	return conn, nil
}

// closedBeforeAnswering reports whether a handshake failed because the
// destination had closed or reset the connection, not because of anything
// it answered.
func closedBeforeAnswering(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}
