package relay

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/memoryguard"
	"go.keploy.io/server/v3/pkg/agent/proxy/connseq"
	"go.keploy.io/server/v3/pkg/agent/proxy/directive"
	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils/stall"
	"go.uber.org/zap"
)

// relayHarness wires a Relay to two net.Pipe pairs and starts Run in
// a background goroutine. The caller writes to clientApp to simulate
// the real client writing to the proxy, and reads from destSvc to
// simulate the real destination receiving bytes.
//
//	clientApp <-> srcProxy  ---(Relay)---  dstProxy <-> destSvc
type relayHarness struct {
	t *testing.T

	clientApp net.Conn // user's app writes here (simulating real client)
	srcProxy  net.Conn // proxy's view of the client-side pipe (the real CLIENT-side socket)
	dstProxy  net.Conn // proxy's view of the dest-side pipe (the real DEST-side socket)
	destSvc   net.Conn // destination service reads here

	r *Relay

	runCtx    context.Context
	runCancel context.CancelFunc
	runDone   chan struct{}
	runErr    error
}

func newHarness(t *testing.T, cfg Config) *relayHarness {
	t.Helper()
	return newHarnessOver(t, cfg, nil)
}

// newHarnessOver is newHarness with the relay reading the client's socket
// through src(srcProxy), for a row that needs that socket to do more than a
// pipe does (nil: srcProxy itself).
func newHarnessOver(t *testing.T, cfg Config, src func(net.Conn) net.Conn) *relayHarness {
	t.Helper()
	return newHarnessOverBoth(t, cfg, src, nil)
}

// newHarnessOverBoth is newHarnessOver with the relay reading the
// destination through dst(the Upstream over its socket) too (nil: the
// Upstream itself).
func newHarnessOverBoth(t *testing.T, cfg Config, src func(net.Conn) net.Conn, dst func(*connseq.Upstream) net.Conn) *relayHarness {
	t.Helper()
	clientApp, srcProxy := net.Pipe()
	dstProxy, destSvc := net.Pipe()

	// Default to a no-op logger so tests are quiet.
	if cfg.Logger == nil {
		cfg.Logger = zap.NewNop()
	}

	relaySrc := srcProxy
	if src != nil {
		relaySrc = src(srcProxy)
	}
	var relayDst net.Conn = connseq.NewUpstream(dstProxy)
	if dst != nil {
		relayDst = dst(relayDst.(*connseq.Upstream))
	}
	r := New(cfg, relaySrc, relayDst)
	ctx, cancel := context.WithCancel(context.Background())

	h := &relayHarness{
		t:         t,
		clientApp: clientApp,
		srcProxy:  srcProxy,
		dstProxy:  dstProxy,
		destSvc:   destSvc,
		r:         r,
		runCtx:    ctx,
		runCancel: cancel,
		runDone:   make(chan struct{}),
	}
	go func() {
		defer close(h.runDone)
		h.runErr = r.Run(ctx)
	}()
	t.Cleanup(h.shutdown)
	return h
}

// shutdown tears down the harness in the same sequence the production
// caller will: cancel ctx, wait for Run to return, close real sockets.
func (h *relayHarness) shutdown() {
	h.runCancel()
	// Close the pipes from the user side to help Run unblock on any
	// remaining reads.
	_ = h.clientApp.Close()
	_ = h.destSvc.Close()

	select {
	case <-h.runDone:
	case <-time.After(5 * time.Second):
		h.t.Errorf("Run did not return within 5s")
	}
	// Close the proxy-side pipes last; the relay never closes these
	// itself, so the test harness must.
	_ = h.srcProxy.Close()
	_ = h.dstProxy.Close()
}

// writeClient writes p from the user's app and asserts the write succeeds.
func (h *relayHarness) writeClient(p []byte) {
	h.t.Helper()
	n, err := h.clientApp.Write(p)
	if err != nil {
		h.t.Fatalf("clientApp.Write: %v", err)
	}
	if n != len(p) {
		h.t.Fatalf("clientApp.Write: short %d/%d", n, len(p))
	}
}

// readDest reads exactly n bytes from the destination service side with
// a bounded timeout. Returns the bytes received.
func (h *relayHarness) readDest(n int) []byte {
	h.t.Helper()
	return readExact(h.t, h.destSvc, n)
}

func (h *relayHarness) writeDest(p []byte) {
	h.t.Helper()
	n, err := h.destSvc.Write(p)
	if err != nil {
		h.t.Fatalf("destSvc.Write: %v", err)
	}
	if n != len(p) {
		h.t.Fatalf("destSvc.Write: short %d/%d", n, len(p))
	}
}

func (h *relayHarness) readClient(n int) []byte {
	h.t.Helper()
	return readExact(h.t, h.clientApp, n)
}

func readExact(t *testing.T, r net.Conn, n int) []byte {
	t.Helper()
	_ = r.SetReadDeadline(time.Now().Add(2 * time.Second))
	defer func() { _ = r.SetReadDeadline(time.Time{}) }()
	out := make([]byte, n)
	total := 0
	for total < n {
		k, err := r.Read(out[total:])
		total += k
		if err != nil {
			if total == n {
				break
			}
			t.Fatalf("read: got %d/%d, err=%v", total, n, err)
		}
	}
	return out
}

func TestForwardsBothDirections(t *testing.T) {
	t.Parallel()
	h := newHarness(t, Config{})

	// Client → Dest.
	payload := []byte("hello world")
	go h.writeClient(payload)
	got := h.readDest(len(payload))
	if string(got) != string(payload) {
		t.Fatalf("dest got %q, want %q", got, payload)
	}

	// Dest → Client.
	reply := []byte("hi back")
	go h.writeDest(reply)
	rec := h.readClient(len(reply))
	if string(rec) != string(reply) {
		t.Fatalf("client got %q, want %q", rec, reply)
	}

	// FakeConns should have received both chunks with correct Dir.
	c, err := h.r.ClientStream().ReadChunk()
	if err != nil {
		t.Fatalf("ClientStream.ReadChunk: %v", err)
	}
	if c.Dir != fakeconn.FromClient {
		t.Fatalf("ClientStream chunk Dir=%v, want FromClient", c.Dir)
	}
	if string(c.Bytes) != string(payload) {
		t.Fatalf("ClientStream chunk bytes=%q, want %q", c.Bytes, payload)
	}
	if c.ReadAt.IsZero() || c.WrittenAt.IsZero() {
		t.Fatalf("ClientStream chunk missing timestamps: %+v", c)
	}

	d, err := h.r.DestStream().ReadChunk()
	if err != nil {
		t.Fatalf("DestStream.ReadChunk: %v", err)
	}
	if d.Dir != fakeconn.FromDest {
		t.Fatalf("DestStream chunk Dir=%v, want FromDest", d.Dir)
	}
	if string(d.Bytes) != string(reply) {
		t.Fatalf("DestStream chunk bytes=%q, want %q", d.Bytes, reply)
	}
}

func TestTimestampsStampedAtRealBoundary(t *testing.T) {
	t.Parallel()
	h := newHarness(t, Config{})

	before := time.Now()
	go h.writeClient([]byte("Z"))
	_ = h.readDest(1)
	after := time.Now()

	c, err := h.r.ClientStream().ReadChunk()
	if err != nil {
		t.Fatalf("ReadChunk: %v", err)
	}
	if c.ReadAt.Before(before) || c.ReadAt.After(after) {
		t.Fatalf("ReadAt %v outside window [%v, %v]", c.ReadAt, before, after)
	}
	if !c.WrittenAt.After(c.ReadAt) && !c.WrittenAt.Equal(c.ReadAt) {
		// WrittenAt must be >= ReadAt; in fast machines they can be
		// equal because time.Now() has monotonic-clock granularity.
		t.Fatalf("WrittenAt %v must be >= ReadAt %v", c.WrittenAt, c.ReadAt)
	}
	if c.SeqNo == 0 {
		t.Fatalf("expected non-zero SeqNo, got 0")
	}
	// The relay took the stamp itself: it is on the proxy's clock, which
	// is named for the run.
	if c.ReadClock != fakeconn.ClockProxy {
		t.Fatalf("the chunk's clock is %s; want proxy", c.ReadClock)
	}
	if id := fakeconn.ClockID(c.ReadClock); !strings.HasPrefix(id, "proxy:") {
		t.Fatalf("the proxy's clock is named %q; want proxy:<run>", id)
	}
}

// TestAMemoryGuardPauseKeepsTheCapturedStreamWhole pins that a memory-guard
// pause does not cut a connection's captured byte stream.
//
// The tee used to refuse every chunk while the guard paused recording. A pooled
// MySQL connection that carried one command during a half-second pause then
// had a hole in its stream; the MySQL parser cannot re-anchor after one, so the
// connection was never captured again, and every test it served for the rest
// of the recording was suppressed. Not parallel: the pause is the process's.
func TestAMemoryGuardPauseKeepsTheCapturedStreamWhole(t *testing.T) {
	drops := newDropSink()
	var desyncs atomic.Int32
	// The relay forwards a chunk before it tees it, so the destination having
	// it does not say the tee has seen it: OnCarried, after the tee, does.
	carried := make(chan bool, 4)
	h := newHarness(t, Config{
		OnMarkMockIncomplete: drops.record,
		OnCaptureDesync:      func(string) bool { desyncs.Add(1); return true },
		OnCarried: func(dir fakeconn.Direction, _ time.Time, teed bool, _ int64) {
			if dir == fakeconn.FromClient {
				carried <- teed
			}
		},
	})

	restore := memoryguard.SetRecordingPausedForTest(true)
	t.Cleanup(restore)
	go h.writeClient([]byte("during"))
	if got := h.readDest(len("during")); string(got) != "during" {
		t.Fatalf("dest got %q, want %q", got, "during")
	}
	if teed := <-carried; !teed {
		t.Fatal("the chunk sent during the pause was not teed")
	}
	restore()
	go h.writeClient([]byte("after"))
	if got := h.readDest(len("after")); string(got) != "after" {
		t.Fatalf("dest got %q, want %q", got, "after")
	}
	if teed := <-carried; !teed {
		t.Fatal("the chunk sent after the pause was not teed")
	}

	// The parser is handed both, in order: the one sent during the pause and
	// the one after it. The mock manager, not the tee, decides what a pause
	// costs (syncMock.SyncMockManager.AddMock).
	var got []byte
	for len(got) < len("duringafter") {
		c, err := h.r.ClientStream().ReadChunk()
		if err != nil {
			t.Fatalf("the parser's stream ended after %q: %v", got, err)
		}
		got = append(got, c.Bytes...)
	}
	if string(got) != "duringafter" {
		t.Fatalf("the parser read %q, want %q", got, "duringafter")
	}
	if snap := drops.snapshot(); len(snap) != 0 {
		t.Fatalf("the tee dropped %v during a memory-guard pause", snap)
	}
	if n := desyncs.Load(); n != 0 {
		t.Fatalf("the connection's capture desynced %d times over a memory-guard pause", n)
	}
}

func TestTeeDropOnPerConnCap(t *testing.T) {
	t.Parallel()
	drops := newDropSink()
	// The forwarder tees a chunk after its Write to the destination has
	// returned, so the test can have read every byte before the tee has seen
	// any; how much later it does is up to the scheduler. OnCarried runs
	// right after each push, so a client chunk the tee refused is the event
	// the drop is reported by: the row waits for it, not for a time.
	refused := make(chan struct{}, 64)

	h := newHarness(t, Config{
		PerConnCap:           4,
		TeeChanBuf:           64,
		OnMarkMockIncomplete: drops.record,
		OnCarried: func(dir fakeconn.Direction, _ time.Time, teed bool, _ int64) {
			if dir == fakeconn.FromClient && !teed {
				select {
				case refused <- struct{}{}:
				default:
				}
			}
		},
	})

	// Don't drain the FakeConn so bytes accumulate in staging and hit
	// the cap. Write 10 bytes total in several pieces.
	payload := []byte("0123456789")
	doneW := make(chan error, 1)
	go func() {
		_, err := h.clientApp.Write(payload)
		doneW <- err
	}()
	// Drain at destination so forwarding isn't blocked.
	_ = h.readDest(len(payload))
	if err := <-doneW; err != nil {
		t.Fatalf("writeClient error: %v", err)
	}

	// A hang guard, not a wait: a tee that never refuses a chunk over its
	// cap never gets here, on any host.
	select {
	case <-refused:
	case <-time.After(30 * time.Second):
		t.Fatalf("the tee refused none of the client's chunks over its cap of 4 bytes: got reasons %v (c2d drops=%d)",
			drops.snapshot(), h.r.teeC2D.dropCount())
	}

	if drops.count(DropPerConnCap) == 0 {
		t.Fatalf("expected per_conn_cap drop, got reasons %v (c2d drops=%d)",
			drops.snapshot(), h.r.teeC2D.dropCount())
	}
}

func TestTeeSpillsOnChannelFull(t *testing.T) {
	t.Parallel()
	drops := newDropSink()

	h := newHarness(t, Config{
		TeeChanBuf:           1,
		PerConnCap:           1 << 30, // large → spill absorbs the burst, no drop
		OnMarkMockIncomplete: drops.record,
		// Nothing reads the FakeConn, so teardown waits out the stall
		// window, which is time the process could run: on a starved host
		// many times its length in wall time. The harness bounds teardown in
		// wall time, so the window runs on an injected clock.
		stallClock: &stall.ManualClock{Step: stall.OnTime},
	})

	// Send many small chunks while NOT draining the FakeConn — this used to
	// force a channel_full drop (and the boot "no_mocks" loss). The overflow
	// spill must now absorb the burst without dropping.
	for i := 0; i < 32; i++ {
		go h.writeClient([]byte("x"))
		_ = h.readDest(1)
	}

	// Give goroutines a moment.
	time.Sleep(100 * time.Millisecond)

	if drops.count(DropChannelFull) != 0 {
		t.Fatalf("channel_full drop should no longer occur with the spill: %v", drops.snapshot())
	}
}

func TestDirectiveAbortMock(t *testing.T) {
	t.Parallel()
	drops := newDropSink()

	h := newHarness(t, Config{OnMarkMockIncomplete: drops.record})

	h.r.Directives() <- directive.AbortMock("parser-confused")

	// Wait for ack.
	select {
	case a := <-h.r.Acks():
		if a.Kind != directive.KindAbortMock || !a.OK {
			t.Fatalf("bad ack: %+v", a)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("no ack for AbortMock")
	}

	if drops.count("parser-confused") == 0 {
		t.Fatalf("expected parser-confused reason in drop sink, got %v", drops.snapshot())
	}

	// Forwarders should still be running: a subsequent write lands.
	go h.writeClient([]byte("post-abort"))
	got := h.readDest(len("post-abort"))
	if string(got) != "post-abort" {
		t.Fatalf("dest got %q, want %q", got, "post-abort")
	}
}

func TestDirectivePauseResume(t *testing.T) {
	t.Parallel()
	h := newHarness(t, Config{})

	h.r.Directives() <- directive.Pause(fakeconn.FromClient, "parser-pause")
	select {
	case a := <-h.r.Acks():
		if a.Kind != directive.KindPauseDir || !a.OK {
			t.Fatalf("bad pause ack: %+v", a)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("no pause ack")
	}

	// Bytes still flow end-to-end.
	go h.writeClient([]byte("while-paused"))
	got := h.readDest(len("while-paused"))
	if string(got) != "while-paused" {
		t.Fatalf("dest got %q, want %q", got, "while-paused")
	}

	// But FakeConn sees nothing.
	_ = h.r.ClientStream().SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if _, err := h.r.ClientStream().ReadChunk(); err == nil {
		t.Fatalf("ClientStream should have timed out while paused")
	}
	_ = h.r.ClientStream().SetReadDeadline(time.Time{})

	// Resume and confirm new bytes come through.
	h.r.Directives() <- directive.Resume(fakeconn.FromClient, "parser-resume")
	select {
	case <-h.r.Acks():
	case <-time.After(2 * time.Second):
		t.Fatalf("no resume ack")
	}

	go h.writeClient([]byte("post-resume"))
	_ = h.readDest(len("post-resume"))

	c, err := h.r.ClientStream().ReadChunk()
	if err != nil {
		t.Fatalf("ReadChunk after resume: %v", err)
	}
	if string(c.Bytes) != "post-resume" {
		t.Fatalf("got %q, want post-resume", c.Bytes)
	}
}

// fakeTLSUpgrader returns a TLSUpgradeFn that wraps the underlying
// conn with a trivial xor-based transformer so post-upgrade bytes can
// be distinguished from pre-upgrade bytes. failDest/failClient make
// the corresponding side return an error.
type xorConn struct {
	net.Conn
	mask byte
}

func (x xorConn) Read(p []byte) (int, error) {
	n, err := x.Conn.Read(p)
	for i := 0; i < n; i++ {
		p[i] ^= x.mask
	}
	return n, err
}
func (x xorConn) Write(p []byte) (int, error) {
	buf := make([]byte, len(p))
	for i := range p {
		buf[i] = p[i] ^ x.mask
	}
	return x.Conn.Write(buf)
}

func fakeTLSUpgrader(failDest, failClient bool) TLSUpgradeFn {
	return func(_ context.Context, conn net.Conn, isClient bool, _ *tls.Config) (net.Conn, error) {
		if isClient && failDest {
			return nil, errors.New("dest upgrade failed (simulated)")
		}
		if !isClient && failClient {
			return nil, errors.New("client upgrade failed (simulated)")
		}
		// Both sides use the same mask so bytes survive the round
		// trip: client writes plaintext → forwarder reads with
		// xor-client → writes with xor-dest → dest reads with xor
		// on its end. In this test we only upgrade the proxy's two
		// sockets; the user-side pipes remain cleartext so the xor
		// is symmetric only on the proxy boundary. To avoid garbling
		// end-to-end traffic after upgrade we use mask=0 here and
		// assert on Ack shape rather than on byte transformation.
		return xorConn{Conn: conn, mask: 0}, nil
	}
}

// countingConn counts Read and Write calls so we can prove that the
// relay started using the upgraded net.Conn after a successful TLS
// upgrade directive.
type countingConn struct {
	net.Conn
	reads, writes atomic.Int64
}

func (c *countingConn) Read(p []byte) (int, error)  { c.reads.Add(1); return c.Conn.Read(p) }
func (c *countingConn) Write(p []byte) (int, error) { c.writes.Add(1); return c.Conn.Write(p) }

type fixedReadAtConn struct {
	net.Conn
	readAt time.Time
}

func (c fixedReadAtConn) LastReadTime() time.Time { return c.readAt }

func TestDirectiveUpgradeTLS_UsesUpgradedConn(t *testing.T) {
	t.Parallel()
	var upgraded countingConn
	upgraderFn := func(_ context.Context, conn net.Conn, isClient bool, _ *tls.Config) (net.Conn, error) {
		if !isClient {
			// Client side only: wrap with counter. Dest returns
			// unwrapped to keep the test focused.
			upgraded.Conn = conn
			return &upgraded, nil
		}
		return conn, nil
	}

	h := newHarness(t, Config{TLSUpgradeFn: upgraderFn})

	h.r.Directives() <- directive.UpgradeTLS(&tls.Config{}, &tls.Config{}, "upgrade")
	select {
	case ack := <-h.r.Acks():
		if !ack.OK {
			t.Fatalf("TLS upgrade failed: %+v", ack)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("no ack")
	}

	// Dest→client traffic now traverses upgraded.Read on the way out
	// (client side) — i.e. the dst→src forwarder reads dst, writes src,
	// and src is the upgraded conn.
	go h.writeDest([]byte("post"))
	_ = h.readClient(4)

	if upgraded.writes.Load() == 0 {
		t.Fatalf("upgraded conn never Written; pointer swap did not take effect")
	}
}

func TestDirectiveUpgradeTLS_PostUpgradeChunkUsesSocketReadTime(t *testing.T) {
	t.Parallel()

	clientApp, srcPipe := net.Pipe()
	dstProxy, destSvc := net.Pipe()
	t.Cleanup(func() {
		_ = clientApp.Close()
		_ = srcPipe.Close()
		_ = dstProxy.Close()
		_ = destSvc.Close()
	})

	readAt := time.Unix(1_700_000_000, 987_654_321)
	srcProxy := fixedReadAtConn{Conn: srcPipe, readAt: readAt}
	r := New(Config{
		TLSUpgradeFn: func(_ context.Context, conn net.Conn, _ bool, _ *tls.Config) (net.Conn, error) {
			return conn, nil
		},
	}, srcProxy, connseq.NewUpstream(dstProxy))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Errorf("Run did not return")
		}
	})

	r.Directives() <- directive.UpgradeTLS(nil, &tls.Config{}, "client-side upgrade")
	select {
	case ack := <-r.Acks():
		if !ack.OK {
			t.Fatalf("TLS upgrade failed: %+v", ack)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("no ack")
	}

	go func() {
		_, _ = clientApp.Write([]byte("post-upgrade"))
	}()
	_ = readExact(t, destSvc, len("post-upgrade"))

	chunk, err := r.ClientStream().ReadChunk()
	if err != nil {
		t.Fatalf("ReadChunk: %v", err)
	}
	if got := string(chunk.Bytes); got != "post-upgrade" {
		t.Fatalf("chunk bytes = %q, want post-upgrade", got)
	}
	if !chunk.ReadAt.Equal(readAt) {
		t.Fatalf("chunk ReadAt = %v, want socket read time %v", chunk.ReadAt, readAt)
	}
}

func TestDirectiveUpgradeTLS_PrependsStashedClientBytesThroughPreamble(t *testing.T) {
	t.Parallel()

	var gotClientHandshake atomic.Value
	upgraderFn := func(_ context.Context, conn net.Conn, isClient bool, _ *tls.Config) (net.Conn, error) {
		if isClient {
			return conn, nil
		}
		if err := conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
			return nil, err
		}
		defer func() { _ = conn.SetReadDeadline(time.Time{}) }()

		buf := make([]byte, len("CLIENTHELLO"))
		n, err := conn.Read(buf)
		if err != nil {
			return nil, err
		}
		gotClientHandshake.Store(string(buf[:n]))
		return conn, nil
	}

	h := newHarness(t, Config{TLSUpgradeFn: upgraderFn})
	stashAt := time.Unix(1_700_000_001, 123)
	h.r.stashInflightFromPause(fakeconn.FromDest, []byte("S"), stashAt)
	h.r.stashInflightFromPause(fakeconn.FromClient, []byte("CLIENTHELLO"), stashAt)

	d := directive.UpgradeTLS(nil, &tls.Config{}, "postgres sslrequest")
	d.TLS.PreambleReadFromDest = 1
	d.TLS.ProceedOnPreamble = []byte{'S'}
	h.r.Directives() <- d

	select {
	case ack := <-h.r.Acks():
		if !ack.OK {
			t.Fatalf("TLS upgrade failed: %+v", ack)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("no ack")
	}

	if got, _ := gotClientHandshake.Load().(string); got != "CLIENTHELLO" {
		t.Fatalf("client-side upgrader read %q, want stashed ClientHello", got)
	}
}

func TestDirectiveUpgradeTLS_Success(t *testing.T) {
	t.Parallel()
	h := newHarness(t, Config{TLSUpgradeFn: fakeTLSUpgrader(false, false)})

	before := time.Now()
	h.r.Directives() <- directive.UpgradeTLS(&tls.Config{}, &tls.Config{}, "parser-prelude-done")

	var ack directive.Ack
	select {
	case ack = <-h.r.Acks():
	case <-time.After(2 * time.Second):
		t.Fatalf("no TLS ack")
	}
	after := time.Now()

	if !ack.OK {
		t.Fatalf("TLS upgrade failed: %+v", ack)
	}
	if ack.BoundaryReadAt.Before(before) || ack.BoundaryReadAt.After(after) {
		t.Fatalf("BoundaryReadAt %v outside window", ack.BoundaryReadAt)
	}
	if ack.BoundaryWrittenAt.Before(ack.BoundaryReadAt) {
		t.Fatalf("BoundaryWrittenAt %v before BoundaryReadAt %v",
			ack.BoundaryWrittenAt, ack.BoundaryReadAt)
	}

	// Post-upgrade bytes still flow (xor mask=0 in the fake).
	go h.writeClient([]byte("post-tls"))
	got := h.readDest(len("post-tls"))
	if string(got) != "post-tls" {
		t.Fatalf("post-TLS got %q, want post-tls", got)
	}
}

func TestDirectiveUpgradeTLS_FailDest(t *testing.T) {
	t.Parallel()
	h := newHarness(t, Config{TLSUpgradeFn: fakeTLSUpgrader(true, false)})

	h.r.Directives() <- directive.UpgradeTLS(&tls.Config{}, &tls.Config{}, "try-upgrade")

	var ack directive.Ack
	select {
	case ack = <-h.r.Acks():
	case <-time.After(2 * time.Second):
		t.Fatalf("no TLS ack")
	}

	if ack.OK {
		t.Fatalf("expected OK=false, got ok ack: %+v", ack)
	}
	if ack.Err == nil {
		t.Fatalf("expected ack.Err to be set")
	}

	// Forwarders keep running on the original conns.
	go h.writeClient([]byte("still-plain"))
	got := h.readDest(len("still-plain"))
	if string(got) != "still-plain" {
		t.Fatalf("after failed TLS: got %q, want still-plain", got)
	}
}

func TestDirectiveUpgradeTLS_NoUpgraderConfigured(t *testing.T) {
	t.Parallel()
	h := newHarness(t, Config{}) // no TLSUpgradeFn
	h.r.Directives() <- directive.UpgradeTLS(&tls.Config{}, &tls.Config{}, "no-upgrader")
	select {
	case ack := <-h.r.Acks():
		if ack.OK {
			t.Fatalf("expected OK=false without upgrader")
		}
		if !errors.Is(ack.Err, ErrNoTLSUpgrader) {
			t.Fatalf("expected ErrNoTLSUpgrader, got %v", ack.Err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("no ack")
	}
}

func TestCleanShutdownOnCtxCancel(t *testing.T) {
	t.Parallel()
	// Don't use the harness's built-in shutdown timing; we want to
	// observe the cancel itself.
	clientApp, srcProxy := net.Pipe()
	dstProxy, destSvc := net.Pipe()
	t.Cleanup(func() {
		_ = clientApp.Close()
		_ = destSvc.Close()
		_ = srcProxy.Close()
		_ = dstProxy.Close()
	})

	r := New(Config{}, srcProxy, connseq.NewUpstream(dstProxy))
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()

	// Let goroutines start.
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err != nil && !errors.Is(err, io.EOF) {
			// Benign errors like deadline-exceeded are filtered out
			// inside Run; a non-nil return here would indicate a
			// genuine forwarder error we surfaced.
			t.Fatalf("Run returned non-nil error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Run did not return after ctx cancel")
	}
}

// TestRunReturnsPromptlyWhenDestClosesWhileClientIdle is a regression
// guard for the 60s tail introduced by issue #4173. The relay starts
// two forwarder goroutines and joins them via wgForward.Wait(). When
// the upstream side closes (e.g. an AWS ALB sending FIN at idle
// timeout), the FromDest forwarder reads EOF and exits — but the
// FromClient forwarder is still parked in a blocking Read on the
// client conn, with no event to wake it. Without the
// closeStopping+nudgeDeadline coordinator added to run(), Run() then
// blocks until the application's HTTP client closes the client side
// itself (typically 60s for botocore's default read_timeout).
//
// The test pipes both sides explicitly, lets the relay reach a
// steady-state where both forwarders are blocked in Read, then closes
// the dest peer and asserts that Run returns within a short bound.
// On the regression, this hangs until t.Fatalf fires.
func TestRunReturnsPromptlyWhenDestClosesWhileClientIdle(t *testing.T) {
	t.Parallel()
	clientApp, srcProxy := net.Pipe()
	dstProxy, destSvc := net.Pipe()
	t.Cleanup(func() {
		_ = clientApp.Close()
		_ = destSvc.Close()
		_ = srcProxy.Close()
		_ = dstProxy.Close()
	})

	r := New(Config{}, srcProxy, connseq.NewUpstream(dstProxy))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()

	// Let both forwarder goroutines reach their respective Read calls.
	time.Sleep(20 * time.Millisecond)

	// Simulate the upstream peer closing the connection (FIN) while the
	// client side stays idle — the exact production shape from #4173.
	// The FromDest forwarder will read 0/EOF; the FromClient forwarder
	// is still parked in Read on srcProxy (clientApp has sent nothing).
	_ = destSvc.Close()

	// With the fix: FromDest's defer fires closeStopping() and
	// nudgeDeadline(srcProxy); FromClient's Read returns Timeout(),
	// loops up, observes stopping closed, exits; wgForward.Wait()
	// completes; Run returns. All within ~ms.
	//
	// Without the fix: Run would block until clientApp.Close() or ctx
	// cancellation — neither of which we trigger in this test. The
	// timeout below is the regression guard.
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatalf("Run returned non-nil error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Run did not return within 2s after dest close while client idle (regression of #4173 — relay stuck waiting for FromClient forwarder)")
	}
}

func TestFinalizeMockIsNoop(t *testing.T) {
	t.Parallel()
	drops := newDropSink()
	h := newHarness(t, Config{OnMarkMockIncomplete: drops.record})

	h.r.Directives() <- directive.FinalizeMock("commit")
	select {
	case ack := <-h.r.Acks():
		if !ack.OK || ack.Kind != directive.KindFinalizeMock {
			t.Fatalf("bad ack: %+v", ack)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("no ack")
	}
	if len(drops.snapshot()) != 0 {
		t.Fatalf("FinalizeMock should not mark incomplete, got %v", drops.snapshot())
	}
}

func TestSecondRunReturnsError(t *testing.T) {
	t.Parallel()
	clientApp, srcProxy := net.Pipe()
	dstProxy, destSvc := net.Pipe()
	t.Cleanup(func() {
		_ = clientApp.Close()
		_ = destSvc.Close()
		_ = srcProxy.Close()
		_ = dstProxy.Close()
	})

	r := New(Config{}, srcProxy, connseq.NewUpstream(dstProxy))
	ctx, cancel := context.WithCancel(context.Background())

	// The second call is made once the first has returned, not after a
	// time: a first Run the scheduler starts late would otherwise be the
	// second one, and the call below the first, which runs on with no end.
	first := make(chan struct{})
	go func() {
		defer close(first)
		_ = r.Run(ctx)
	}()
	cancel()
	select {
	case <-first:
	case <-time.After(30 * time.Second):
		t.Fatal("the first Run did not return after its context was cancelled")
	}

	// Second call should refuse.
	if err := r.Run(context.Background()); !errors.Is(err, ErrRelayAlreadyRun) {
		t.Fatalf("second Run got %v, want ErrRelayAlreadyRun", err)
	}
}

func TestBumpActivityInvoked(t *testing.T) {
	t.Parallel()
	var count atomic.Int64
	// A forwarder bumps activity after its Write has returned and its chunk
	// is teed, so the peer can have read the bytes well before: the row
	// waits for the two bumps themselves, not for a time.
	bumped := make(chan struct{}, 16)
	h := newHarness(t, Config{BumpActivity: func() {
		count.Add(1)
		select {
		case bumped <- struct{}{}:
		default:
		}
	}})

	go h.writeClient([]byte("tick"))
	_ = h.readDest(4)
	go h.writeDest([]byte("tock"))
	_ = h.readClient(4)

	// A hang guard, not a wait: forwarders that never bump never get past
	// it, on any host.
	for i := 0; i < 2; i++ {
		select {
		case <-bumped:
		case <-time.After(30 * time.Second):
			t.Fatalf("BumpActivity count=%d, want >=2", count.Load())
		}
	}
	if got := count.Load(); got < 2 {
		t.Fatalf("BumpActivity count=%d, want >=2", got)
	}
}

// carriedEvent is one call of Config.OnCarried.
type carriedEvent struct {
	dir     fakeconn.Direction
	at      time.Time
	teed    bool
	through int64
}

// OnCarried tells of each chunk as the forwarder hands it to the tee, with
// where it ends in the parser's stream, in the offsets the parser's FakeConn
// counts what it has taken in (Consumed): what tells a chunk the parser read
// from one it never did once it has stopped reading. A chunk the tee refuses
// is told of as not teed, and moves no position. Teed is the position past
// the last chunk teed.
func TestOnCarriedTellsWhereEachChunkEndsInTheParsersStream(t *testing.T) {
	t.Parallel()
	events := make(chan carriedEvent, 16)
	h := newHarness(t, Config{
		TeeChanBuf: 64,
		OnCarried: func(dir fakeconn.Direction, at time.Time, teed bool, through int64) {
			events <- carriedEvent{dir, at, teed, through}
		},
	})
	next := func(what string) carriedEvent {
		t.Helper()
		select {
		case e := <-events:
			return e
		case <-time.After(5 * time.Second):
			t.Fatalf("OnCarried never told of %s", what)
			return carriedEvent{}
		}
	}

	go h.writeClient([]byte("abc"))
	_ = h.readDest(3)
	first := next("the first chunk")
	if first.dir != fakeconn.FromClient || !first.teed || first.through != 3 {
		t.Fatalf("first chunk told of as %+v, want a teed client chunk through 3", first)
	}
	c, err := h.r.ClientStream().ReadChunk()
	if err != nil {
		t.Fatalf("ReadChunk: %v", err)
	}
	if got := h.r.ClientStream().Consumed(); got != first.through {
		t.Fatalf("the parser took the whole chunk and stands at %d, told it ends at %d", got, first.through)
	}
	if !c.ReadAt.Equal(first.at) {
		t.Fatalf("chunk told of as read at %v, the parser's chunk says %v", first.at, c.ReadAt)
	}

	go h.writeClient([]byte("defg"))
	_ = h.readDest(4)
	if e := next("the second chunk"); !e.teed || e.through != 7 {
		t.Fatalf("second chunk told of as %+v, want teed through 7", e)
	}

	go h.writeDest([]byte("xy"))
	_ = h.readClient(2)
	if e := next("the destination's chunk"); e.dir != fakeconn.FromDest || !e.teed || e.through != 2 {
		t.Fatalf("destination chunk told of as %+v, want a teed dest chunk through 2 of its own stream", e)
	}

	h.r.teeC2D.setPaused(true)
	go h.writeClient([]byte("hij"))
	_ = h.readDest(3)
	if e := next("the refused chunk"); e.teed || e.through != 7 {
		t.Fatalf("refused chunk told of as %+v, want not teed, the stream still through 7", e)
	}
	if c, d := h.r.Teed(fakeconn.FromClient), h.r.Teed(fakeconn.FromDest); c != 7 || d != 2 {
		t.Fatalf("Teed = %d client, %d dest, want 7 and 2: where the last teed chunk of each stream ends", c, d)
	}
}

// dropSink mirrors dropRecorder in tee_test.go but lives here so the
// relay tests stay self-contained; kept separate to avoid exporting
// test helpers across files.
type dropSink struct {
	mu   sync.Mutex
	seen []string
}

func newDropSink() *dropSink { return &dropSink{} }

func (d *dropSink) record(reason string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.seen = append(d.seen, reason)
}

func (d *dropSink) snapshot() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, len(d.seen))
	copy(out, d.seen)
	return out
}

func (d *dropSink) count(reason string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, r := range d.seen {
		if r == reason {
			n++
		}
	}
	return n
}

// TestPreDispatchPause_HoldsC2DUntilResume — the canonical scenario the
// pre-dispatch pause exists to handle: bytes the client sends DO NOT
// reach the real destination until the parser explicitly releases the
// pause. The parser's FakeConn DOES see those bytes (otherwise it
// couldn't decide whether to release or escalate to a TLS upgrade).
// Mirrors the Postgres SSL preamble race (keploy/enterprise#2012):
// without this guarantee, the C2D forwarder would deliver SSLRequest
// to the server while the parser was still scheduling, the server's
// 'S' reply would race back through D2C to the client, and the
// recorder would see whatever byte landed instead of 'S'.
func TestPreDispatchPause_HoldsC2DUntilResume(t *testing.T) {
	t.Parallel()
	h := newHarness(t, Config{PreDispatchPause: true})

	// Client writes the first chunk. Without pre-dispatch this would
	// land on destSvc within microseconds; with pre-dispatch it must
	// be held until the parser releases.
	payload := []byte("first-chunk")
	go h.writeClient(payload)

	// destSvc must NOT receive the payload while pre-dispatch is active.
	// Use a short read deadline and assert the Read times out specifically
	// (not a closed-connection / EOF / unrelated error — those would make
	// this test pass trivially without proving the pause guarantee).
	_ = h.destSvc.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	buf := make([]byte, len(payload))
	n, err := h.destSvc.Read(buf)
	if err == nil {
		t.Fatalf("destSvc should have timed out while pre-dispatch held the write; got %d bytes %q",
			n, buf[:n])
	}
	if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("destSvc Read should have failed with a timeout (net.Error.Timeout()==true); got %v (n=%d)", err, n)
	}
	_ = h.destSvc.SetReadDeadline(time.Time{})

	// The parser's FakeConn DOES see the chunk — the whole point of
	// pre-dispatch is that the parser inspects the first message
	// before any byte hits the real peer.
	c, err := h.r.ClientStream().ReadChunk()
	if err != nil {
		t.Fatalf("ClientStream.ReadChunk during pre-dispatch: %v", err)
	}
	if string(c.Bytes) != string(payload) {
		t.Fatalf("ClientStream chunk bytes=%q, want %q", c.Bytes, payload)
	}
	if c.Dir != fakeconn.FromClient {
		t.Fatalf("ClientStream chunk Dir=%v, want FromClient", c.Dir)
	}
	if c.ReadAt.IsZero() {
		t.Fatalf("ClientStream chunk missing ReadAt: %+v", c)
	}

	// The handler drains the C2D stash to destSvc synchronously and
	// destSvc is a net.Pipe — the Write blocks until somebody reads.
	// Start the reader BEFORE issuing the directive so the handler's
	// Write can complete (otherwise the ack never lands).
	gotCh := make(chan []byte, 1)
	go func() { gotCh <- h.readDest(len(payload)) }()

	h.r.Directives() <- directive.ResumePreDispatch("parser-decided-no-tls")
	select {
	case a := <-h.r.Acks():
		if a.Kind != directive.KindResumePreDispatch || !a.OK {
			t.Fatalf("bad ResumePreDispatch ack: %+v", a)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("no ack for ResumePreDispatch")
	}

	got := <-gotCh
	if string(got) != string(payload) {
		t.Fatalf("dest got %q after resume, want %q", got, payload)
	}

	// Subsequent traffic flows normally — pre-dispatch is a one-shot
	// gate, not a sticky mode. Write a new payload and confirm it
	// reaches destSvc without another directive round-trip.
	post := []byte("post-resume")
	go h.writeClient(post)
	got = h.readDest(len(post))
	if string(got) != string(post) {
		t.Fatalf("post-resume dest got %q, want %q", got, post)
	}
}

// TestPreDispatchPause_HoldsD2CUntilResume — symmetric to the C2D test,
// but exercises the destination→client direction. In the postgres SSL
// scenario this is the load-bearing one: the server's 'S' reply must
// NOT reach the client before the parser decides whether to handle the
// TLS upgrade itself (otherwise the client reacts with TLS ClientHello
// and the parser-driven handshake collides with the wild one).
func TestPreDispatchPause_HoldsD2CUntilResume(t *testing.T) {
	t.Parallel()
	h := newHarness(t, Config{PreDispatchPause: true})

	// Simulate Postgres replying. The real client must NOT see this
	// until the parser explicitly resumes.
	payload := []byte("S") // mimics the SSLResponse byte
	go h.writeDest(payload)

	// clientApp must NOT receive the payload while pre-dispatch held.
	// Assert specifically on timeout so the test cannot be falsified by
	// an unrelated read error (e.g. the connection getting torn down).
	_ = h.clientApp.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	buf := make([]byte, len(payload))
	n, err := h.clientApp.Read(buf)
	if err == nil {
		t.Fatalf("clientApp should have timed out while pre-dispatch held the write; got %d bytes %q",
			n, buf[:n])
	}
	if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("clientApp Read should have failed with a timeout (net.Error.Timeout()==true); got %v (n=%d)", err, n)
	}
	_ = h.clientApp.SetReadDeadline(time.Time{})

	// The parser's DestStream does NOT see the chunk during pre-
	// dispatch. The directive handler (TLS upgrade) reads server-side
	// preamble bytes from the stash directly via takeStashedPrefix,
	// and a tee here would leave those bytes lingering in the FakeConn
	// buffer for the post-handshake captureSessionV2 to misread as
	// the first auth-response message. Server-side bytes are stashed
	// (so the directive handler can claim them) but not teed. Assert
	// the DestStream stays empty under a short deadline.
	_ = h.r.DestStream().SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	if c, err := h.r.DestStream().ReadChunk(); err == nil {
		t.Fatalf("DestStream should NOT see the D2C byte during pre-dispatch (UpgradeTLS reads it from the stash); got chunk %q", c.Bytes)
	}
	_ = h.r.DestStream().SetReadDeadline(time.Time{})

	// Same pipe-blocking concern as the C2D test: drain Write blocks
	// until the test reads. Spawn the reader first.
	gotCh := make(chan []byte, 1)
	go func() { gotCh <- h.readClient(len(payload)) }()

	h.r.Directives() <- directive.ResumePreDispatch("parser-decided-no-tls")
	select {
	case a := <-h.r.Acks():
		if a.Kind != directive.KindResumePreDispatch || !a.OK {
			t.Fatalf("bad ResumePreDispatch ack: %+v", a)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("no ack for ResumePreDispatch")
	}

	got := <-gotCh
	if string(got) != string(payload) {
		t.Fatalf("client got %q after resume, want %q", got, payload)
	}
}

// TestDirectiveUpgradeTLS_PreDispatch_FlushesC2DStashBeforePreambleRead
// pins the SSL-preamble-under-pre-dispatch flow that integrations#200
// exercised on every TLS postgres lane.
//
// Without the fix in handleUpgradeTLS, the C2D stash (the client's
// SSLRequest, held by the pre-dispatch pause and never forwarded) sits
// on the relay while the handler tries to read the SSLResponse byte
// from the live dest socket. Postgres never sees the SSLRequest, so
// it never replies — the preamble Read blocks until the deadline
// kick, the directive returns an error, the supervisor falls through
// to passthrough, and the live app sees `EOF` on its first DB call.
//
// This test reproduces that exact wire shape:
//   - PreDispatchPause=true so r.preDispatchActive is set
//   - Client writes an 8-byte SSLRequest-shaped payload that the C2D
//     forwarder stashes (and tees to the parser FakeConn) but does not
//     forward to dst
//   - The test reads the stash-flushed bytes from destSvc and
//     synchronously writes back a single 'S' that the directive
//     handler picks up via the live-socket preamble Read path
//
// Assertions: destSvc receives the SSLRequest in full before any
// preamble-read activity; the ack returns OK=true with TLSUpgraded=true.
//
// Reverting the C2D flush block in handleUpgradeTLS makes this test
// fail with the original CI symptom: the directive handler's
// readFullPreamble blocks on dst (the upstream never got the
// SSLRequest), no byte is ever written to destSvc, the test times out
// waiting for the flushed SSLRequest, and the eventual ack carries
// the i/o-timeout error from readFullPreamble.
func TestDirectiveUpgradeTLS_PreDispatch_FlushesC2DStashBeforePreambleRead(t *testing.T) {
	t.Parallel()

	upgraderFn := fakeTLSUpgrader(false, false)
	h := newHarness(t, Config{
		PreDispatchPause: true,
		TLSUpgradeFn:     upgraderFn,
	})

	// Client writes the SSLRequest. Pre-dispatch holds it; the C2D
	// forwarder stashes the chunk and tees it to the parser via the
	// ClientStream FakeConn but does NOT write to dst.
	sslRequest := []byte{0x00, 0x00, 0x00, 0x08, 0x04, 0xd2, 0x16, 0x2f} // length=8, code=80877103
	go h.writeClient(sslRequest)

	// Sync on the parser tee — once the parser sees the chunk, the
	// forwarder has finished its post-Read pause path and the stash
	// is committed. Without this read, the directive could race past
	// an empty stash.
	chunk, err := h.r.ClientStream().ReadChunk()
	if err != nil {
		t.Fatalf("ClientStream.ReadChunk during pre-dispatch: %v", err)
	}
	if string(chunk.Bytes) != string(sslRequest) {
		t.Fatalf("ClientStream chunk = %v, want SSLRequest %v", chunk.Bytes, sslRequest)
	}

	// destSvc is a net.Pipe; the handler's dst.Write of the stash and
	// dst.Read of the preamble both block until the test side reads /
	// writes. Run that side concurrently with the directive: read the
	// SSLRequest the handler flushes, then write 'S' so the handler's
	// preamble Read completes.
	flushedCh := make(chan []byte, 1)
	go func() {
		flushedCh <- h.readDest(len(sslRequest))
		// Write back the SSLResponse byte after the test sees the
		// flushed SSLRequest — same ordering as a real postgres.
		if _, werr := h.destSvc.Write([]byte{'S'}); werr != nil {
			h.t.Errorf("destSvc.Write 'S': %v", werr)
		}
	}()

	d := directive.UpgradeTLS(&tls.Config{}, &tls.Config{}, "postgres sslrequest")
	d.TLS.PreambleReadFromDest = 1
	d.TLS.ProceedOnPreamble = []byte{'S'}
	h.r.Directives() <- d

	flushed := <-flushedCh
	if string(flushed) != string(sslRequest) {
		t.Fatalf("dest got %v, want pre-dispatch C2D flush of SSLRequest %v", flushed, sslRequest)
	}

	select {
	case ack := <-h.r.Acks():
		if !ack.OK {
			t.Fatalf("UpgradeTLS ack failed: %+v", ack)
		}
		if !ack.TLSUpgraded {
			t.Fatalf("expected TLSUpgraded=true on 'S' match, got %+v", ack)
		}
		if len(ack.PreamblePayload) != 1 || ack.PreamblePayload[0] != 'S' {
			t.Fatalf("expected preamble 'S', got %v", ack.PreamblePayload)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("no UpgradeTLS ack — handler hung (likely a regression: C2D stash not flushed before preamble read)")
	}
}

// waitForCond polls cond until it holds or the budget expires. Used where the
// observable effect is produced by the forwarder goroutine, so there is no
// synchronisation point the test can join on.
func waitForCond(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestDesyncedRelayKeepsForwardingButStopsCapturing is the invariant that makes
// the whole gate safe to ship: cutting a desynced parser's feed changes what is
// CAPTURED and nothing else. The application's bytes still cross the proxy,
// unchanged and in order, after capture has stopped.
//
// That holds by construction — the forwarder writes the payload to the real
// peer BEFORE it ever offers the chunk to a tee, so push's verdict cannot
// reach the wire — but "by construction" is exactly the kind of claim that
// quietly stops being true, so it is pinned end to end through real sockets.
func TestDesyncedRelayKeepsForwardingButStopsCapturing(t *testing.T) {
	t.Parallel()
	drops := newDropSink()

	h := newHarness(t, Config{
		// Small enough that the first client write blows straight through it.
		PerConnCap:           4,
		TeeChanBuf:           64,
		OnMarkMockIncomplete: drops.record,
		// ParserCanResyncAfterGap left false: the default, and what every
		// parser but mongo/v2 gets.
	})

	// Round 1 — the loss. Oversized for the cap, so the tee drops it and
	// latches the desync. The destination must still receive every byte.
	first := []byte("0123456789")
	go h.writeClient(first)
	if got := h.readDest(len(first)); string(got) != string(first) {
		t.Fatalf("dest got %q, want %q: a tee drop must never touch the forward path",
			got, first)
	}
	waitForCond(t, "the c2d tee to latch its desync", h.r.teeC2D.desynced.Load)
	if drops.count(DropPerConnCap) == 0 {
		t.Fatalf("expected a %s drop, got %v", DropPerConnCap, drops.snapshot())
	}

	// Round 2 — after the desync. Two bytes fit the 4-byte cap with room to
	// spare and the queue is empty, so the ONLY thing that can refuse this
	// chunk is the desync gate.
	second := []byte("ok")
	go h.writeClient(second)
	if got := h.readDest(len(second)); string(got) != string(second) {
		t.Fatalf("dest got %q, want %q: the application must keep seeing its own "+
			"traffic long after keploy has given up recording the connection", got, second)
	}
	waitForCond(t, "the post-desync chunk to be refused", func() bool {
		return drops.count(DropDesynced) > 0
	})

	// And the parser was fed nothing at all — not the lost chunk (it never
	// had it) and not the one after it (it could only mis-frame it).
	_ = h.r.ClientStream().SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if c, err := h.r.ClientStream().ReadChunk(); err == nil {
		t.Fatalf("ClientStream delivered %q after the connection desynced; the parser "+
			"would frame it from the wrong offset, read a length prefix out of the middle "+
			"of a body, and emit nothing but garbage", c.Bytes)
	}
}

// TestDesyncedRelayKeepsFeedingAResyncCapableParser is the other half, and the
// reason the gate is a capability rather than a blanket stop.
//
// mongo/v2 recovers from a hole by content-scanning the bytes that arrive
// AFTER it for a chain-validated message header. Those bytes are the only
// evidence it has. Cutting its feed at the desync would leave it resyncing
// forever on a pooled connection — a regression of the fix that the resync
// machinery is.
func TestDesyncedRelayKeepsFeedingAResyncCapableParser(t *testing.T) {
	t.Parallel()
	drops := newDropSink()

	h := newHarness(t, Config{
		PerConnCap:              4,
		TeeChanBuf:              64,
		OnMarkMockIncomplete:    drops.record,
		ParserCanResyncAfterGap: true,
	})

	first := []byte("0123456789")
	go h.writeClient(first)
	_ = h.readDest(len(first))
	waitForCond(t, "the c2d tee to latch its desync", h.r.teeC2D.desynced.Load)

	second := []byte("ok")
	go h.writeClient(second)
	_ = h.readDest(len(second))

	_ = h.r.ClientStream().SetReadDeadline(time.Now().Add(2 * time.Second))
	c, err := h.r.ClientStream().ReadChunk()
	if err != nil {
		t.Fatalf("ReadChunk after desync: %v — a resync-capable parser must keep "+
			"receiving, because the post-hole bytes are the only thing it can re-anchor on",
			err)
	}
	if string(c.Bytes) != string(second) {
		t.Fatalf("parser got %q, want %q", c.Bytes, second)
	}
	if got := drops.count(DropDesynced); got != 0 {
		t.Fatalf("%s drops = %d, want 0 for a resync-capable parser; reasons=%v",
			DropDesynced, got, drops.snapshot())
	}
}

// A TLS upgrade the relay could not make is a capture loss once the client's
// bytes go through after it: they are not parsed, so the relay says so, once
// (TestAnUpgradeNotMadeIsChargedOnlyForRawBytesAfterIt covers more).
func TestAFailedTLSUpgradeIsACaptureLoss(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var kinds []models.CaptureLossKind
	h := newHarness(t, Config{OnCaptureLoss: func(k models.CaptureLossKind, _ string, _ ...models.LossHost) {
		mu.Lock()
		kinds = append(kinds, k)
		mu.Unlock()
	}}) // no TLSUpgradeFn: the upgrade cannot be made
	h.r.Directives() <- directive.UpgradeTLS(&tls.Config{}, &tls.Config{}, "no-upgrader")
	// No deadline of its own: the test binary's -timeout bounds it.
	if ack := <-h.r.Acks(); ack.OK {
		t.Fatal("expected OK=false without an upgrader")
	}
	// What the client sends next goes through raw: that is the loss.
	h.writeClient([]byte{0x16})
	h.readDest(1)
	mu.Lock()
	defer mu.Unlock()
	if len(kinds) != 1 || kinds[0] != models.CaptureLossSTARTTLS {
		t.Fatalf("capture losses %v, want one %s", kinds, models.CaptureLossSTARTTLS)
	}
}

// A chunk is on the proxy's clock only when the relay took its stamp itself:
// its time.Now, or a read time one of the relay's own wrappers took so, over
// a conn that tells none. A read time another producer stamped (a conn that
// tells its own) is on no clock the relay can name, however it is wrapped.
func TestObservedReadTrustsOnlyTheRelaysOwnStamp(t *testing.T) {
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	now := time.Unix(100, 0)
	foreignAt := time.Unix(50, 0)
	foreign := fixedReadAtConn{Conn: a, readAt: foreignAt}
	tracked := newReadTrackingConn(a, nil)
	tracked.lastReadNano.Store(time.Unix(90, 0).UnixNano())
	trackedForeign := newReadTrackingConn(foreign, nil)
	trackedForeign.lastReadNano.Store(foreignAt.UnixNano())
	for _, tc := range []struct {
		name  string
		conn  net.Conn
		at    time.Time
		clock fakeconn.Clock
	}{
		{"a conn that tells no read time", a, now, fakeconn.ClockProxy},
		{"the relay's tracker over it", tracked, time.Unix(90, 0), fakeconn.ClockProxy},
		{"a reporter over the tracker", newReadTimeReportingConn(a, tracked), time.Unix(90, 0), fakeconn.ClockProxy},
		{"a prefix over the tracker", newPrependingConnWithReadAt(tracked, []byte("x"), time.Unix(80, 0)), now, fakeconn.ClockProxy},
		{"a conn that tells its own", foreign, foreignAt, fakeconn.ClockUnset},
		{"the relay's tracker over that", trackedForeign, foreignAt, fakeconn.ClockUnset},
		{"a reporter over a foreign source", newReadTimeReportingConn(a, foreign), foreignAt, fakeconn.ClockUnset},
		{"a foreign teller that told no time yet", fixedReadAtConn{Conn: a}, now, fakeconn.ClockUnset},
	} {
		at, clock := observedRead(tc.conn, now)
		if !at.Equal(tc.at) || clock != tc.clock {
			t.Errorf("%s: observedRead = %v, %v; want %v, %v", tc.name, at, clock, tc.at, tc.clock)
		}
	}
}

// A parser that reads a connection's capture only once the relay has ended
// (a parser behind its capture) reads each stream to its end and then io.EOF,
// as one keeping up does. A parser tells a stream that ran out (io.EOF) from
// its reader being closed while the capture could still send
// (fakeconn.ErrClosed), so the relay's teardown must not close a FakeConn
// before its stream has ended: as the relay closes each FakeConn, the tee
// that feeds it has closed its channel and its drain has returned. The row
// checks that at the moment of each Close (fakeconn.SetCloseHookForTest).
func TestAParserBehindTheRelayReadsTheEndOfAStreamAsEOF(t *testing.T) {
	t.Parallel()
	h := newHarness(t, Config{})
	followed := map[*fakeconn.FakeConn]struct {
		name string
		t    *tee
	}{
		h.r.ClientStream(): {"client", h.r.teeC2D},
		h.r.DestStream():   {"destination", h.r.teeD2C},
	}
	var mu sync.Mutex
	closes := map[string]bool{}
	var early []string
	restore := fakeconn.SetCloseHookForTest(func(fc *fakeconn.FakeConn) {
		s, ok := followed[fc]
		if !ok {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if closes[s.name] {
			return
		}
		closes[s.name] = true
		select {
		case <-s.t.done:
		default:
			early = append(early, "the relay closed the "+s.name+"'s FakeConn before the tee feeding it had ended its stream")
		}
	})
	defer restore()
	read := make(chan error, 1)
	go func() {
		b := make([]byte, len("response"))
		_, err := io.ReadFull(h.clientApp, b)
		read <- err
	}()
	if _, err := h.destSvc.Write([]byte("response")); err != nil {
		t.Fatal(err)
	}
	if err := <-read; err != nil {
		t.Fatalf("the client did not get the response: %v", err)
	}
	_ = h.destSvc.Close()
	_ = h.clientApp.Close()
	select {
	case <-h.runDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the relay did not end once both peers had closed")
	}
	c, err := h.r.DestStream().ReadChunk()
	if err != nil || string(c.Bytes) != "response" {
		t.Fatalf("the destination's stream read %q, %v once the relay had ended, want the response", c.Bytes, err)
	}
	for i := 0; i < 2; i++ {
		if _, err := h.r.DestStream().ReadChunk(); err != io.EOF {
			t.Fatalf("after the response, the destination's stream read %v, want io.EOF", err)
		}
	}
	if _, err := h.r.ClientStream().ReadChunk(); err != io.EOF {
		t.Fatalf("the client's stream, which carried nothing, read %v, want io.EOF", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(closes) != 2 {
		t.Errorf("the relay closed %d of its two FakeConns", len(closes))
	}
	for _, e := range early {
		t.Error(e)
	}
}

// A parser that is gone while the pre-dispatch window is still up (the
// Postgres parser retired before its ResumePreDispatch or UpgradeTLS) must
// not leave the connection held: PauseTees, which the proxy calls once the
// parser is dead, ends the window, so the client's first bytes reach the
// destination and its answer reaches the client. Before, both stayed
// stashed until the client timed out.
func TestPauseTeesEndsThePreDispatchWindowOfAParserThatIsGone(t *testing.T) {
	t.Parallel()
	h := newHarness(t, Config{PreDispatchPause: true})
	payload := []byte("startup-message")
	// The write blocks until the relay reads it; its error is checked here,
	// on the test's goroutine, once the destination has the bytes.
	wrote := make(chan error, 1)
	go func() {
		_, err := h.clientApp.Write(payload) // a short write returns an error
		wrote <- err
	}()
	// Held while the parser could still decide.
	_ = h.destSvc.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	if n, err := h.destSvc.Read(make([]byte, 64)); err == nil {
		t.Fatalf("the destination got %d bytes during the pre-dispatch window", n)
	}
	if h.r.HeldAtParserEnd() {
		t.Fatal("HeldAtParserEnd before the parser ended")
	}
	// The parser is gone.
	h.r.PauseTees()
	if !h.r.HeldAtParserEnd() {
		t.Fatal("the pre-dispatch window the parser left up is not reported as a hold")
	}
	_ = h.r.ClientStream().Close()
	_ = h.r.DestStream().Close()
	_ = h.destSvc.SetReadDeadline(time.Now().Add(5 * time.Second))
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(h.destSvc, got); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("the destination did not get the client's bytes after the parser was gone: %q, %v", got, err)
	}
	if err := <-wrote; err != nil {
		t.Fatalf("clientApp.Write: %v", err)
	}
	reply := []byte("N")
	go func() { _, _ = h.destSvc.Write(reply) }()
	_ = h.clientApp.SetReadDeadline(time.Now().Add(5 * time.Second))
	back := make([]byte, 1)
	if _, err := io.ReadFull(h.clientApp, back); err != nil || !bytes.Equal(back, reply) {
		t.Fatalf("the client did not get the destination's answer: %q, %v", back, err)
	}
	if h.r.currentPauseCh() != nil || h.r.preDispatchActive.Load() {
		t.Fatal("the relay is still held after the parser was gone")
	}
}

// A relay that held nothing for its parser (no pre-dispatch window, no
// pause, no client hold) is not reported as held when the parser goes.
func TestHeldAtParserEndIsFalseForAFreeRelay(t *testing.T) {
	t.Parallel()
	h := newHarness(t, Config{})
	h.r.PauseTees()
	if h.r.HeldAtParserEnd() {
		t.Fatal("a relay that held nothing is reported as held")
	}
}

// The same, for a parser gone before Run's goroutine ran: the proxy registers
// its abort hook between New and `go r.Run`, so PauseTees can come first. The
// window is armed in New, so PauseTees finds it, and the release it queues
// runs once Run starts. Armed in Run, the window went up after PauseTees had
// found nothing, and nothing ended it.
func TestPauseTeesBeforeRunEndsThePreDispatchWindow(t *testing.T) {
	t.Parallel()
	clientApp, srcProxy := net.Pipe()
	dstProxy, destSvc := net.Pipe()
	r := New(Config{Logger: zap.NewNop(), PreDispatchPause: true}, srcProxy, connseq.NewUpstream(dstProxy))
	r.PauseTees()
	if !r.HeldAtParserEnd() {
		t.Fatal("the window armed by New is not reported as a hold")
	}
	_ = r.ClientStream().Close()
	_ = r.DestStream().Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = r.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = clientApp.Close()
		_ = destSvc.Close()
		<-done
		_ = srcProxy.Close()
		_ = dstProxy.Close()
	})
	payload := []byte("startup-message")
	go func() { _, _ = clientApp.Write(payload) }()
	_ = destSvc.SetReadDeadline(time.Now().Add(5 * time.Second))
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(destSvc, got); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("the destination did not get the client's bytes: %q, %v", got, err)
	}
	go func() { _, _ = destSvc.Write([]byte("N")) }()
	_ = clientApp.SetReadDeadline(time.Now().Add(5 * time.Second))
	back := make([]byte, 1)
	if _, err := io.ReadFull(clientApp, back); err != nil || back[0] != 'N' {
		t.Fatalf("the client did not get the destination's answer: %q, %v", back, err)
	}
}
