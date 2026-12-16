package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/internal/testnet"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql"
	"go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type countingListener struct {
	net.Listener
	count *atomic.Int32
}

func (l *countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.count.Add(1)
	}
	return c, err
}

// A client that speaks first on an uncached port (sending a TLS ClientHello)
// already proves the destination is not MySQL. When handshakes are not held
// (pre == nil), the probe's upstream TCP dial may still be in flight; blocking
// handleConnection on that dial starves the client's TLSHandshakeTimeout until
// the client gives up with EOF before the MITM handshake even begins.
//
// Handing the in-flight dial off to Predialed lets the client-side MITM TLS
// handshake complete immediately while still reusing that exact single upstream
// TCP connection once the dial completes.
func TestHandleConnectionDoesNotStarveClientTLSHandshakeBehindSlowProbeDial(t *testing.T) {
	testnet.HoldFinalizers(t)
	t.Setenv(provenswitch.Env, "")

	rawLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var upstreamConns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	srv.Listener = &countingListener{Listener: rawLn, count: &upstreamConns}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	addr := srv.Listener.Addr().String()

	dialStarted := make(chan struct{})
	var dialStartOnce sync.Once
	releaseDial := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseDial) }) }
	t.Cleanup(release)

	origDial := dialProbeUpstream
	dialProbeUpstream = func(ctx context.Context, logger *zap.Logger, dstAddr string) (net.Conn, error) {
		dialStartOnce.Do(func() { close(dialStarted) })
		select {
		case <-releaseDial:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return origDial(ctx, logger, dstAddr)
	}
	t.Cleanup(func() { dialProbeUpstream = origDial })

	core, logs := observer.New(zap.ErrorLevel)
	logger := zap.New(core)

	cfg := config.New()
	isolateGlobalSyncMock(t)
	cfg.Agent.Mode = models.MODE_RECORD
	p := New(logger, fakeDestInfo{dest: ipv4Dest(t, addr)}, cfg)
	p.Integrations = map[integrations.IntegrationType]integrations.Integrations{
		integrations.MYSQL: mysql.New(logger),
		integrations.HTTP:  httpint.New(logger),
	}
	mc := make(chan *models.Mock, 16)
	if err := p.Record(context.Background(), mc, models.OutgoingOptions{}); err != nil {
		t.Fatal(err)
	}

	app, src := acceptedConn(t)
	hctx, hcancel := context.WithCancel(context.Background())
	t.Cleanup(hcancel)
	hdone := make(chan error, 1)
	go func() { hdone <- p.handleConnection(hctx, src) }()

	// Client initiates TLS with a short handshake budget while dialProbeUpstream
	// is still paused behind releaseDial. The MITM handshake must complete
	// BEFORE releaseDial is opened.
	tlsClient := tls.Client(app, &tls.Config{
		ServerName:         "api.example.test",
		InsecureSkipVerify: true,
	})
	hsCtx, hsCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer hsCancel()
	if err := tlsClient.HandshakeContext(hsCtx); err != nil {
		_ = app.Close()
		release()
		var herr error
		select {
		case herr = <-hdone:
		case <-time.After(2 * time.Second):
		}
		t.Fatalf("client MITM TLS handshake starved behind in-flight probe dial: %v (handleConnection err: %v, proxy errors: %v)", err, herr, logs.All())
	}

	// Confirm the probe dial actually started concurrently, then unblock it
	// and verify the request succeeds over that single reused TCP connection.
	awaitEvent(t, dialStarted, "probe dial started")
	release()
	if _, err := io.WriteString(tlsClient, "GET /api/v2/location-area HTTP/1.1\r\nHost: api.example.test\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatalf("write request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(tlsClient), nil)
	if err != nil {
		t.Fatalf("read response: %v (proxy errors: %v)", err, logs.All())
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"ok":true`) {
		t.Fatalf("unexpected response: status=%d body=%q", resp.StatusCode, string(body))
	}
	_ = tlsClient.Close()
	if err := awaitEvent(t, hdone, "handleConnection returning"); err != nil {
		t.Fatalf("handleConnection returned error: %v", err)
	}

	if got := upstreamConns.Load(); got != 1 {
		t.Fatalf("upstream accepted %d TCP connections, want 1 (in-flight probe dial must be reused)", got)
	}
	if errs := logs.All(); len(errs) != 0 {
		t.Fatalf("unexpected proxy error logs: %v", errs)
	}
}

// When the client closes after sending a TLS ClientHello while the probe's
// upstream dial is still in flight, CloseIfUnused must cancel that dial
// promptly so neither the dial goroutine nor an upstream socket leaks.
func TestHandleConnectionCancelsPendingProbeDialWhenClientClosesDuringTLS(t *testing.T) {
	testnet.HoldFinalizers(t)
	t.Setenv(provenswitch.Env, "")

	abandoned := make(chan struct{})
	origDial := dialProbeUpstream
	dialProbeUpstream = func(ctx context.Context, _ *zap.Logger, _ string) (net.Conn, error) {
		<-ctx.Done()
		close(abandoned)
		return nil, ctx.Err()
	}
	t.Cleanup(func() { dialProbeUpstream = origDial })

	cfg := config.New()
	isolateGlobalSyncMock(t)
	cfg.Agent.Mode = models.MODE_RECORD
	p := New(zap.NewNop(), fakeDestInfo{dest: ipv4Dest(t, "127.0.0.1:4443")}, cfg)
	p.Integrations = map[integrations.IntegrationType]integrations.Integrations{
		integrations.MYSQL: mysql.New(zap.NewNop()),
	}
	if err := p.Record(context.Background(), make(chan *models.Mock, 16), models.OutgoingOptions{}); err != nil {
		t.Fatal(err)
	}

	app, src := acceptedConn(t)
	hdone := make(chan error, 1)
	go func() { hdone <- p.handleConnection(context.Background(), src) }()

	// Write a minimal 5-byte TLS record prefix and immediately close.
	if _, err := app.Write([]byte{0x16, 0x03, 0x01, 0x00, 0x05, 0x01, 0x00, 0x00, 0x01, 0x00}); err != nil {
		t.Fatal(err)
	}
	_ = app.Close()

	awaitEvent(t, abandoned, "pending probe dial cancelled when client closed")
	_ = awaitEvent(t, hdone, "handleConnection returning")
}

// When the in-flight probe dial fails after TLS handoff (nothing listens at
// the destination), handleConnection ends the connection with the dial error
// without opening a second dial. In no-hold mode the client completes the MITM
// TLS handshake first and then sees an error reading its response.
func TestHandleConnectionPendingDialFailureAfterHandoffEndsTheConnection(t *testing.T) {
	testnet.HoldFinalizers(t)
	t.Setenv(provenswitch.Env, "")

	addr := testnet.RefusedAddr(t, "tcp")
	releaseDial := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseDial) }) }
	t.Cleanup(release)

	var dials atomic.Int32
	origDial := dialProbeUpstream
	dialProbeUpstream = func(ctx context.Context, logger *zap.Logger, dstAddr string) (net.Conn, error) {
		dials.Add(1)
		select {
		case <-releaseDial:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return origDial(ctx, logger, dstAddr)
	}
	t.Cleanup(func() { dialProbeUpstream = origDial })

	cfg := config.New()
	isolateGlobalSyncMock(t)
	cfg.Agent.Mode = models.MODE_RECORD
	p := New(zap.NewNop(), fakeDestInfo{dest: ipv4Dest(t, addr)}, cfg)
	p.Integrations = map[integrations.IntegrationType]integrations.Integrations{
		integrations.MYSQL: mysql.New(zap.NewNop()),
		integrations.HTTP:  httpint.New(zap.NewNop()),
	}
	if err := p.Record(context.Background(), make(chan *models.Mock, 16), models.OutgoingOptions{}); err != nil {
		t.Fatal(err)
	}

	app, src := acceptedConn(t)
	hdone := make(chan error, 1)
	go func() { hdone <- p.handleConnection(context.Background(), src) }()

	tlsClient := tls.Client(app, &tls.Config{
		ServerName:         "api.example.test",
		InsecureSkipVerify: true,
	})
	hsCtx, hsCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer hsCancel()
	hsErr := tlsClient.HandshakeContext(hsCtx)
	release()
	if hsErr != nil {
		_ = app.Close()
		_ = awaitEvent(t, hdone, "handleConnection returning")
		t.Fatalf("client MITM TLS handshake did not complete while probe dial was held: %v", hsErr)
	}
	_, _ = io.WriteString(tlsClient, "GET / HTTP/1.1\r\nHost: api.example.test\r\nConnection: close\r\n\r\n")
	_ = tlsClient.SetReadDeadline(time.Now().Add(15 * time.Second))
	if _, rerr := http.ReadResponse(bufio.NewReader(tlsClient), nil); rerr == nil {
		t.Fatal("client got an HTTP response from an unreachable upstream")
	}
	_ = tlsClient.Close()

	herr := awaitEvent(t, hdone, "handleConnection returning")
	if herr == nil {
		t.Fatal("handleConnection returned nil for an unreachable upstream")
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("probe dialled %d times, want 1", got)
	}
}

// In replay mode on a bypass-rule port with no recorded mock, once the client
// speaks first (even plaintext), lookUndecidedReplay hands the still-in-flight
// server dial off via Predialed immediately instead of waiting on a slow
// upstream connect. The caller can either reuse that single dial via DialRaw
// or cancel it cleanly via CloseIfUnused.
func TestReplayLookHandsOffSlowServerDialOnceClientSpeaks(t *testing.T) {
	for _, closeUnused := range []bool{false, true} {
		t.Run("closeUnused="+strconv.FormatBool(closeUnused), func(t *testing.T) {
			addr, conns, _ := acceptingServer(t, silentUntilAsked)
			_, portStr, _ := net.SplitHostPort(addr)
			port, err := strconv.ParseUint(portStr, 10, 16)
			if err != nil {
				t.Fatal(err)
			}
			rules := []models.BypassRule{{Host: `^mail\.internal$`, Port: uint(port)}}
			p := replayProxyTo(t, addr, models.OutgoingOptions{Rules: rules})
			p.deriveMysqlPorts(nil)

			dialStarted := make(chan struct{})
			var startOnce sync.Once
			dialCancelled := make(chan struct{})
			var cancelOnce sync.Once
			releaseDial := make(chan struct{})
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseDial) }) }
			t.Cleanup(release)

			origDial := dialProbeUpstream
			dialProbeUpstream = func(ctx context.Context, logger *zap.Logger, dstAddr string) (net.Conn, error) {
				startOnce.Do(func() { close(dialStarted) })
				select {
				case <-releaseDial:
				case <-ctx.Done():
					cancelOnce.Do(func() { close(dialCancelled) })
					return nil, ctx.Err()
				}
				return origDial(ctx, logger, dstAddr)
			}
			t.Cleanup(func() { dialProbeUpstream = origDial })

			app, src := acceptedConn(t)
			type lookResult struct {
				look replayLook
				err  error
			}
			got := make(chan lookResult, 1)
			go func() {
				look, err := p.lookUndecidedReplay(context.Background(), zap.NewNop(), src, addr, nil, uint(port), rules)
				got <- lookResult{look: look, err: err}
			}()

			awaitEvent(t, dialStarted, "replay look server dial started")
			if _, err := io.WriteString(app, "ping\n"); err != nil {
				t.Fatal(err)
			}

			var r lookResult
			select {
			case r = <-got:
			case <-time.After(5 * time.Second):
				release()
				r = awaitEvent(t, got, "replay look returning")
				t.Fatalf("lookUndecidedReplay waited for slow server dial after client spoke (%+v, %v)", r.look, r.err)
			}
			if r.err != nil || r.look.Dst != nil || r.look.Predialed == nil {
				release()
				t.Fatalf("got (%+v, %v), want pending Predialed handoff with nil Dst", r.look, r.err)
			}
			line, err := bufio.NewReader(r.look.Src).ReadString('\n')
			if err != nil || line != "ping\n" {
				t.Fatalf("replayed client bytes = (%q, %v), want %q", line, err, "ping\n")
			}

			if closeUnused {
				closed := make(chan struct{})
				go func() {
					r.look.Predialed.CloseIfUnused()
					close(closed)
				}()
				awaitEvent(t, dialCancelled, "unused replay probe dial cancelled")
				awaitEvent(t, closed, "CloseIfUnused returning")
				release()
				if got := conns.Load(); got != 0 {
					t.Fatalf("server accepted %d connections after CloseIfUnused, want 0", got)
				}
				return
			}

			release()
			server, err := util.DialRaw(context.Background(), nil, "tcp", addr, r.look.Predialed)
			if err != nil {
				t.Fatalf("DialRaw with replay pending Predialed: %v", err)
			}
			defer func() { _ = server.Close() }()
			if _, err := io.WriteString(server, "x\n"); err != nil {
				t.Fatal(err)
			}
			readFirst(t, server, "ok x\n")
			if got := conns.Load(); got != 1 {
				t.Fatalf("server accepted %d connections, want 1", got)
			}
		})
	}
}

// When the client's TLS ClientHello races against upstream dial completion,
// handoffIfDialing must respect l.conn != nil || l.doneDial so an already
// completed dial is handed back via up.stop (never orphaned behind readGreeting),
// every probe preserves client bytes and opens exactly one upstream connection,
// CloseIfUnused after DialRaw leaves the taken connection open, and no
// goroutines leak.
func TestProbeHandoffRacesDialCompletion(t *testing.T) {
	addr, conns, accepted := acceptingServer(t, silentUntilAsked)
	go func() {
		for range accepted {
		}
	}()
	port := uint32(mustPort(t, addr))

	var dialDelay atomic.Int64
	var dialFinished atomic.Bool
	origDial := dialProbeUpstream
	dialProbeUpstream = func(ctx context.Context, logger *zap.Logger, dstAddr string) (net.Conn, error) {
		defer dialFinished.Store(true)
		if d := time.Duration(dialDelay.Load()); d > 0 {
			select {
			case <-time.After(d):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return origDial(ctx, logger, dstAddr)
	}
	t.Cleanup(func() { dialProbeUpstream = origDial })

	hello := []byte{0x16, 0x03, 0x01, 0x00, 0x05, 'h', 'e', 'l', 'l', 'o'}
	baseG := runtime.NumGoroutine()
	const iterations = 60
	handedOff := 0

	for i := 0; i < iterations; i++ {
		dialFinished.Store(false)
		dialDelay.Store(int64(time.Duration(i%6) * 400 * time.Microsecond))
		clientDelay := time.Duration((i/6)%5) * 400 * time.Microsecond

		p := testProxy(t)
		app, src := clientPair(t)
		writeDone := make(chan struct{})
		go func() {
			defer close(writeDone)
			time.Sleep(clientDelay)
			_, _ = app.Write(hello)
		}()

		probe, err := p.probeMysql(context.Background(), src, addr, nil, port, models.MODE_RECORD, models.OutgoingOptions{}, zap.NewNop())
		<-writeDone
		if err != nil {
			t.Fatalf("iteration %d: probeMysql: %v", i, err)
		}
		if !dialFinished.Load() {
			handedOff++
		}
		if probe.IsMySQL || probe.Reason != "client-spoke-first" {
			t.Fatalf("iteration %d: IsMySQL=%v reason=%q", i, probe.IsMySQL, probe.Reason)
		}
		got := make([]byte, len(hello))
		if _, err := io.ReadFull(probe.SrcConn, got); err != nil || !bytes.Equal(got, hello) {
			t.Fatalf("iteration %d: client bytes = (%q, %v), want %q", i, got, err, hello)
		}
		if probe.Predialed == nil {
			t.Fatalf("iteration %d: expected probe Predialed", i)
		}

		dctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		up, err := util.DialRaw(dctx, nil, "tcp", addr, probe.Predialed)
		cancel()
		if err != nil {
			t.Fatalf("iteration %d: DialRaw: %v", i, err)
		}
		if _, err := io.WriteString(up, "x\n"); err != nil {
			t.Fatalf("iteration %d: write x: %v", i, err)
		}
		readFirst(t, up, "ok x\n")
		probe.Predialed.CloseIfUnused()
		if _, err := io.WriteString(up, "y\n"); err != nil {
			t.Fatalf("iteration %d: write y after CloseIfUnused: %v", i, err)
		}
		readFirst(t, up, "ok y\n")
		_ = up.Close()
		_ = app.Close()
		_ = src.Close()
	}

	t.Logf("%d of %d probes handed off while dial was still in flight", handedOff, iterations)
	if got := conns.Load(); got != iterations {
		t.Fatalf("upstream accepted %d connections across %d probes, want %d", got, iterations, iterations)
	}
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > baseG+8 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if g := runtime.NumGoroutine(); g > baseG+8 {
		buf := make([]byte, 1<<20)
		t.Fatalf("goroutines leaked: %d at start, %d now:\n%s", baseG, g, buf[:runtime.Stack(buf, true)])
	}
}

type readSignalConn struct {
	net.Conn
	once   sync.Once
	onRead chan struct{}
}

func (c *readSignalConn) Read(b []byte) (int, error) {
	c.once.Do(func() { close(c.onRead) })
	return c.Conn.Read(b)
}

// When the replay serverLook dial has already finished and is waiting on
// conn.Read, handoffIfDialing must return nil (respecting l.conn != nil ||
// l.doneDial) so lookUndecidedReplay takes the server.stop(false) path and
// never wraps a read-blocked serverLook in AdoptPending.
func TestServerLookHandoffIfDialingReturnsNilAfterDialCompletes(t *testing.T) {
	t.Run("direct_handoff_returns_nil_once_dial_done", func(t *testing.T) {
		addr, _, _ := acceptingServer(t, silentUntilAsked)
		readEntered := make(chan struct{})
		origDial := dialProbeUpstream
		dialProbeUpstream = func(ctx context.Context, logger *zap.Logger, dstAddr string) (net.Conn, error) {
			c, err := origDial(ctx, logger, dstAddr)
			if err != nil {
				return nil, err
			}
			return &readSignalConn{Conn: c, onRead: readEntered}, nil
		}
		t.Cleanup(func() { dialProbeUpstream = origDial })

		l := startServerLook(context.Background(), zap.NewNop(), addr, nil)
		awaitEvent(t, readEntered, "serverLook entered conn.Read after dial completed")

		if pre := l.handoffIfDialing(addr); pre != nil {
			conn, _, _, _ := l.stop(false)
			if conn != nil {
				_ = conn.Close()
			}
			pre.CloseIfUnused()
			t.Fatal("handoffIfDialing returned non-nil Predialed after dial already completed")
		}
		conn, _, _, dialErr := l.stop(false)
		if dialErr != nil || conn == nil {
			t.Fatalf("serverLook.stop = (%v, %v), want live conn", conn, dialErr)
		}
		_ = conn.Close()
	})

	t.Run("replay_look_after_dial_done_returns_usable_predialed", func(t *testing.T) {
		addr, conns, _ := acceptingServer(t, silentUntilAsked)
		_, portStr, _ := net.SplitHostPort(addr)
		port, err := strconv.ParseUint(portStr, 10, 16)
		if err != nil {
			t.Fatal(err)
		}
		rules := []models.BypassRule{{Host: `^mail\.internal$`, Port: uint(port)}}
		p := replayProxyTo(t, addr, models.OutgoingOptions{Rules: rules})
		p.deriveMysqlPorts(nil)

		readEntered := make(chan struct{})
		origDial := dialProbeUpstream
		dialProbeUpstream = func(ctx context.Context, logger *zap.Logger, dstAddr string) (net.Conn, error) {
			c, err := origDial(ctx, logger, dstAddr)
			if err != nil {
				return nil, err
			}
			return &readSignalConn{Conn: c, onRead: readEntered}, nil
		}
		t.Cleanup(func() { dialProbeUpstream = origDial })

		app, src := acceptedConn(t)
		type lookResult struct {
			look replayLook
			err  error
		}
		doneCh := make(chan lookResult, 1)
		go func() {
			look, err := p.lookUndecidedReplay(context.Background(), zap.NewNop(), src, addr, nil, uint(port), rules)
			doneCh <- lookResult{look: look, err: err}
		}()

		awaitEvent(t, readEntered, "replay serverLook entered conn.Read after dial completed")

		req := []byte("GET /after-dial HTTP/1.1\r\nHost: x\r\n\r\n")
		if _, err := app.Write(req); err != nil {
			t.Fatal(err)
		}

		var res lookResult
		select {
		case res = <-doneCh:
		case <-time.After(5 * time.Second):
			t.Fatal("lookUndecidedReplay blocked after client spoke")
		}
		if res.err != nil {
			t.Fatalf("lookUndecidedReplay: %v", res.err)
		}
		if res.look.Predialed == nil {
			t.Fatal("expected non-nil Predialed from lookUndecidedReplay")
		}
		defer res.look.Predialed.CloseIfUnused()

		got := make([]byte, len(req))
		if _, err := io.ReadFull(res.look.Src, got); err != nil || !bytes.Equal(got, req) {
			t.Fatalf("client bytes = (%q, %v), want %q", got, err, req)
		}

		dctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		up, err := util.DialRaw(dctx, nil, "tcp", addr, res.look.Predialed)
		if err != nil {
			t.Fatalf("DialRaw with post-dial replay Predialed timed out or failed: %v", err)
		}
		defer func() { _ = up.Close() }()
		if _, err := io.WriteString(up, "x\n"); err != nil {
			t.Fatal(err)
		}
		readFirst(t, up, "ok x\n")
		if gotConns := conns.Load(); gotConns != 1 {
			t.Fatalf("server accepted %d connections, want 1", gotConns)
		}
	})
}
