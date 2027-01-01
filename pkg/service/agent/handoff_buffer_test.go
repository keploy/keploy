//go:build linux || darwin

package agent

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	incoming "go.keploy.io/server/v3/pkg/agent/proxy/incoming"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type handoffTestHooks struct {
	coreAgent.Hooks
}

func (handoffTestHooks) WatchBindEvents(ctx context.Context) (<-chan models.IngressEvent, error) {
	ch := make(chan models.IngressEvent)
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch, nil
}

type spyGracefulProxy struct {
	coreAgent.Proxy
	calls atomic.Int32
}

func (p *spyGracefulProxy) SetGracefulShutdown(context.Context) error {
	p.calls.Add(1)
	return nil
}

func startHandoffApp(t *testing.T, bodySize int) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	payload := strings.Repeat("x", bodySize)
	srv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = fmt.Fprintf(w, "%s:%s", r.URL.Path, payload)
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	return ln.Addr().String(), func() {
		_ = srv.Close()
		_ = ln.Close()
	}
}

func driveLiveExchange(t *testing.T, ctx context.Context, pm *incoming.IngressProxyManager, appAddr, path string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	accepted := make(chan net.Conn, 1)
	go func() {
		c, aerr := ln.Accept()
		if aerr == nil {
			accepted <- c
		}
	}()

	client, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	_ = client.SetDeadline(time.Now().Add(10 * time.Second))

	proxied := <-accepted
	done := make(chan struct{})
	go func() {
		defer close(done)
		pm.ServeLive(ctx, proxied, appAddr, 8080)
		_ = proxied.Close()
	}()

	if _, err := fmt.Fprintf(client, "GET %s HTTP/1.1\r\nHost: app\r\nConnection: close\r\n\r\n", path); err != nil {
		t.Fatalf("write request %s: %v", path, err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(client), nil)
	if err != nil {
		t.Fatalf("read response %s: %v", path, err)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read body %s: %v", path, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200", path, resp.StatusCode)
	}
	<-done
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestAgentHandoffBuffer_RealIngress_PreservesCasesAndNeverStallsOver100(t *testing.T) {
	appAddr, stopApp := startHandoffApp(t, 32)
	defer stopApp()

	mgr := syncMock.New(zap.NewNop())
	setupCtx, setupCancel := context.WithCancel(syncMock.NewContext(context.Background(), mgr))
	defer setupCancel()

	cfg := config.New()
	cfg.Agent.MockMode = true
	cfg.Agent.RecordRequests = true
	pm := incoming.New(zap.NewNop(), handoffTestHooks{}, cfg)
	proxy := &spyGracefulProxy{}
	a := &Agent{
		logger:        zap.NewNop(),
		Proxy:         proxy,
		IncomingProxy: pm,
		setupCtx:      setupCtx,
	}
	a.SetHandoffBufferLimits(20, 16*1024*1024, 30*time.Second)

	stream1Ctx, stream1Cancel := context.WithCancel(context.Background())
	tc1, err := a.StartIncomingProxy(stream1Ctx, models.IncomingOptions{})
	if err != nil {
		t.Fatalf("StartIncomingProxy(1): %v", err)
	}

	// Drive 2 pre-handoff exchanges and consume them on stream 1.
	for i := 0; i < 2; i++ {
		driveLiveExchange(t, setupCtx, pm, appAddr, fmt.Sprintf("/pre/%d", i))
		select {
		case got := <-tc1:
			if !strings.Contains(got.HTTPReq.URL, fmt.Sprintf("/pre/%d", i)) {
				t.Fatalf("pre-handoff url = %q, want /pre/%d", got.HTTPReq.URL, i)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out reading pre-handoff case %d", i)
		}
	}

	// Signal recording handoff and close outgoing stream 1.
	if err := a.SetGracefulShutdown(models.WithRecordHandoff(context.Background())); err != nil {
		t.Fatalf("SetGracefulShutdown(WithRecordHandoff): %v", err)
	}
	if proxy.calls.Load() != 0 {
		t.Fatalf("handoff SetGracefulShutdown called Proxy.SetGracefulShutdown %d times, want 0", proxy.calls.Load())
	}
	stream1Cancel()

	// Drive 140 (> 100 tcChan + 16 capture slots) live exchanges through the
	// real IngressProxyManager while NO /agent/incoming stream is attached.
	// Without the drainer this blocks HandOn and stalls ingress; with the
	// bounded handoff drainer every exchange completes without stalling.
	// Pace the first 20 (the FIFO-verified prefix) so async ServeLive capture
	// goroutines enter tcChan in strict request order even under -race/-cpu=1,
	// then drive the remaining 120 unpaced to exercise rapid overflow.
	const gapReqs = 140
	const keptCap = 20
	for i := 0; i < gapReqs; i++ {
		driveLiveExchange(t, setupCtx, pm, appAddr, fmt.Sprintf("/gap/%03d", i))
		if i < keptCap {
			wantLen := i + 1
			waitUntil(t, 5*time.Second, fmt.Sprintf("handoffBuf len %d", wantLen), func() bool {
				a.handoffMu.Lock()
				n := len(a.handoffBuf)
				a.handoffMu.Unlock()
				return n >= wantLen
			})
		}
	}

	waitUntil(t, 10*time.Second, "all 140 gap exchanges drained into buffer or counted", func() bool {
		a.handoffMu.Lock()
		n := uint64(len(a.handoffBuf)) + a.handoffDropped
		a.handoffMu.Unlock()
		return n == gapReqs
	})

	// Replacement owner attaches /agent/incoming.
	stream2Ctx, stream2Cancel := context.WithCancel(context.Background())
	defer stream2Cancel()
	if _, err := a.StartIncomingProxy(stream2Ctx, models.IncomingOptions{}); err != nil {
		t.Fatalf("StartIncomingProxy(2): %v", err)
	}
	kept, dropped := a.TakeHandoffTestCases()
	if len(kept) != 20 {
		t.Fatalf("kept = %d, want 20", len(kept))
	}
	if dropped != gapReqs-20 {
		t.Fatalf("dropped = %d, want %d", dropped, gapReqs-20)
	}
	if got := mgr.NotHandedOn(); got != gapReqs-20 {
		t.Fatalf("syncMock.NotHandedOn = %d, want %d", got, gapReqs-20)
	}
	// Verify kept test cases are in exact FIFO order from the start of the gap.
	for i, tc := range kept {
		want := fmt.Sprintf("/gap/%03d", i)
		if !strings.Contains(tc.HTTPReq.URL, want) {
			t.Fatalf("kept[%d].URL = %q, want %s", i, tc.HTTPReq.URL, want)
		}
	}

	// Genuine (non-handoff) shutdown MUST still notify Proxy.SetGracefulShutdown.
	if err := a.SetGracefulShutdown(context.Background()); err != nil {
		t.Fatalf("SetGracefulShutdown(genuine): %v", err)
	}
	if proxy.calls.Load() != 1 {
		t.Fatalf("genuine SetGracefulShutdown proxy calls = %d, want 1", proxy.calls.Load())
	}
}

func TestAgentHandoffBuffer_ByteBoundAndTTLExpiryAndUploadCleanup(t *testing.T) {
	t.Run("byte_bound_caps_memory_and_cleans_binary_upload_files", func(t *testing.T) {
		mgr := syncMock.New(zap.NewNop())
		mgr.LeftOutWake() // the first owner's stream reads what is left out
		at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		setupCtx, setupCancel := context.WithCancel(syncMock.NewContext(context.Background(), mgr))
		defer setupCancel()

		tcChan := make(chan *models.TestCase, 100)
		ing := &stoppingIngress{tc: tcChan}
		a := &Agent{
			logger:        zap.NewNop(),
			Proxy:         &spyGracefulProxy{},
			IncomingProxy: ing,
			setupCtx:      setupCtx,
		}
		// Each test case below is ~2560 bytes (512 base + 2048 body), so maxBytes=6000
		// keeps exactly 2 and drops the remaining 3.
		a.SetHandoffBufferLimits(50, 6000, 30*time.Second)

		stream1Ctx, stream1Cancel := context.WithCancel(context.Background())
		if _, err := a.StartIncomingProxy(stream1Ctx, models.IncomingOptions{}); err != nil {
			t.Fatalf("StartIncomingProxy(1): %v", err)
		}
		if err := a.SetGracefulShutdown(models.WithRecordHandoff(context.Background())); err != nil {
			t.Fatalf("SetGracefulShutdown: %v", err)
		}
		stream1Cancel()

		tmpDir := t.TempDir()
		var droppedFile string
		for i := 0; i < 5; i++ {
			tc := &models.TestCase{
				Name:     fmt.Sprintf("tc-%d", i),
				HTTPReq:  models.HTTPReq{URL: fmt.Sprintf("/bytes/%d", i), Body: strings.Repeat("a", 1024), Timestamp: at.Add(time.Duration(i) * time.Second)},
				HTTPResp: models.HTTPResp{Body: strings.Repeat("b", 1024), Timestamp: at.Add(time.Duration(i)*time.Second + time.Millisecond)},
			}
			if i == 4 {
				p := filepath.Join(tmpDir, "upload-4.bin")
				if err := os.WriteFile(p, []byte("bin"), 0o600); err != nil {
					t.Fatal(err)
				}
				tc.HasBinaryFile = true
				tc.HTTPReq.Form = []models.FormData{{Key: "f", Paths: []string{p}}}
				droppedFile = p
			}
			tcChan <- tc
		}

		waitUntil(t, 5*time.Second, "all 5 byte-bounded items processed", func() bool {
			a.handoffMu.Lock()
			n := uint64(len(a.handoffBuf)) + a.handoffDropped
			a.handoffMu.Unlock()
			return n == 5
		})

		stream2Ctx, stream2Cancel := context.WithCancel(context.Background())
		defer stream2Cancel()
		if _, err := a.StartIncomingProxy(stream2Ctx, models.IncomingOptions{}); err != nil {
			t.Fatalf("StartIncomingProxy(2): %v", err)
		}
		kept, dropped := a.TakeHandoffTestCases()
		if len(kept) != 2 {
			t.Fatalf("kept = %d, want 2 under 6000-byte cap", len(kept))
		}
		if dropped != 3 || mgr.NotHandedOn() != 3 {
			t.Fatalf("dropped=%d mgr.NotHandedOn=%d, want 3/3", dropped, mgr.NotHandedOn())
		}
		// Their calls were handed on already: the owner that takes over is
		// told each one's span.
		told := mgr.TakeLeftOut()
		if len(told) != 3 {
			t.Fatalf("told %+v, want the 3 dropped", told)
		}
		for i, r := range told {
			if r.Reason != models.LeftOutNotHandedOn || !r.Start.Equal(at.Add(time.Duration(i+2)*time.Second)) {
				t.Errorf("told %+v for test case %d", r, i+2)
			}
		}
		if _, err := os.Stat(droppedFile); !os.IsNotExist(err) {
			t.Fatalf("expected dropped binary upload file %s to be removed, stat err=%v", droppedFile, err)
		}
	})

	t.Run("ttl_expiry_frees_buffer_and_keeps_draining_without_stalling", func(t *testing.T) {
		appAddr, stopApp := startHandoffApp(t, 16)
		defer stopApp()

		mgr := syncMock.New(zap.NewNop())
		setupCtx, setupCancel := context.WithCancel(syncMock.NewContext(context.Background(), mgr))
		defer setupCancel()

		cfg := config.New()
		cfg.Agent.MockMode = true
		cfg.Agent.RecordRequests = true
		pm := incoming.New(zap.NewNop(), handoffTestHooks{}, cfg)
		a := &Agent{
			logger:        zap.NewNop(),
			Proxy:         &spyGracefulProxy{},
			IncomingProxy: pm,
			setupCtx:      setupCtx,
		}
		a.SetHandoffBufferLimits(50, 16*1024*1024, 80*time.Millisecond)

		stream1Ctx, stream1Cancel := context.WithCancel(context.Background())
		if _, err := a.StartIncomingProxy(stream1Ctx, models.IncomingOptions{}); err != nil {
			t.Fatalf("StartIncomingProxy(1): %v", err)
		}
		if err := a.SetGracefulShutdown(models.WithRecordHandoff(context.Background())); err != nil {
			t.Fatalf("SetGracefulShutdown: %v", err)
		}
		stream1Cancel()

		// Buffer 6 items before TTL fires.
		for i := 0; i < 6; i++ {
			driveLiveExchange(t, setupCtx, pm, appAddr, fmt.Sprintf("/pre-ttl/%d", i))
		}
		// Wait for TTL to expire and discard the buffered items.
		waitUntil(t, 5*time.Second, "TTL expiry to discard buffered items", func() bool {
			a.handoffMu.Lock()
			bufLen := len(a.handoffBuf)
			dropped := a.handoffDropped
			a.handoffMu.Unlock()
			return bufLen == 0 && dropped == 6
		})

		// Drive 130 MORE (> 100 tcChan + 16 capture slots) exchanges AFTER TTL
		// expiry with no stream attached: ingress must NEVER stall.
		const postTTL = 130
		for i := 0; i < postTTL; i++ {
			driveLiveExchange(t, setupCtx, pm, appAddr, fmt.Sprintf("/post-ttl/%03d", i))
		}
		waitUntil(t, 10*time.Second, "post-TTL exchanges drained and counted", func() bool {
			a.handoffMu.Lock()
			dropped := a.handoffDropped
			a.handoffMu.Unlock()
			return dropped == 6+postTTL
		})

		stream2Ctx, stream2Cancel := context.WithCancel(context.Background())
		defer stream2Cancel()
		if _, err := a.StartIncomingProxy(stream2Ctx, models.IncomingOptions{}); err != nil {
			t.Fatalf("StartIncomingProxy(2): %v", err)
		}
		kept, dropped := a.TakeHandoffTestCases()
		if len(kept) != 0 {
			t.Fatalf("kept after TTL expiry = %d, want 0", len(kept))
		}
		if dropped != 6+postTTL || mgr.NotHandedOn() != 6+postTTL {
			t.Fatalf("dropped=%d mgr.NotHandedOn=%d, want %d", dropped, mgr.NotHandedOn(), 6+postTTL)
		}
	})

	t.Run("return_handoff_prepends_fifo_and_genuine_stop_clears_buffer", func(t *testing.T) {
		mgr := syncMock.New(zap.NewNop())
		setupCtx, setupCancel := context.WithCancel(syncMock.NewContext(context.Background(), mgr))
		defer setupCancel()

		a := &Agent{
			logger:        zap.NewNop(),
			Proxy:         &spyGracefulProxy{},
			IncomingProxy: &stoppingIngress{tc: make(chan *models.TestCase, 4)},
			setupCtx:      setupCtx,
		}
		a.SetHandoffBufferLimits(3, 16*1024*1024, 30*time.Second)

		a.ReturnHandoffTestCases([]*models.TestCase{{Name: "c"}, {Name: "d"}})
		a.ReturnHandoffTestCases([]*models.TestCase{{Name: "a"}, {Name: "b"}})
		// Max count 3: keeps [a, b, c] and drops [d] with NoteNotHandedOn.
		kept, dropped := a.TakeHandoffTestCases()
		if len(kept) != 3 || kept[0].Name != "a" || kept[1].Name != "b" || kept[2].Name != "c" {
			t.Fatalf("kept = %v, want [a b c]", kept)
		}
		if dropped != 1 || mgr.NotHandedOn() != 1 {
			t.Fatalf("dropped=%d mgr.NotHandedOn=%d, want 1/1", dropped, mgr.NotHandedOn())
		}

		// Genuine (non-handoff) SetGracefulShutdown clears any returned backlog.
		a.ReturnHandoffTestCases([]*models.TestCase{{Name: "stale"}})
		if err := a.SetGracefulShutdown(context.Background()); err != nil {
			t.Fatalf("SetGracefulShutdown: %v", err)
		}
		kept2, dropped2 := a.TakeHandoffTestCases()
		if len(kept2) != 0 || dropped2 != 0 {
			t.Fatalf("genuine shutdown left handoff buffer len=%d dropped=%d, want 0/0", len(kept2), dropped2)
		}
	})
}
