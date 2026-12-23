package proxy

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	hooksUtils "go.keploy.io/server/v3/pkg/agent/hooks/conn"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestHandleHttp1ZeroCopy_BufferOnFirstRequestSignalsBeforeTest1Egress verifies
// Half 1 of non-sync per-request buffering (e.g. --static-dedup):
//   - Startup mocks arriving before Test #1 still pass straight to outChan.
//   - Filtered ingress probes (e.g. /healthz) before Test #1 do NOT flip
//     firstReqSeen, so late startup mocks still pass straight to outChan.
//   - When real Test #1 arrives, handleHttp1ZeroCopy signals firstReqSeen
//     BEFORE forwarding Test #1 to the app, so Test #1's egress mock enters
//     the syncMock buffer and is mapped to Test #1 via ResolveKeptIfOpen.
//   - When BufferOnFirstRequest is false (plain non-sync OSS mode),
//     firstReqSeen remains false (behavior-neutral).
func TestHandleHttp1ZeroCopy_BufferOnFirstRequestSignalsBeforeTest1Egress(t *testing.T) {
	t.Run("buffer_on_first_request_enabled", func(t *testing.T) {
		stubIngressPaused(t, func() bool { return false })
		mgr := syncMock.New(zap.NewNop())
		mgr.StartRecordSession()
		mgr.SetBufferOnFirstRequest(true)
		mgr.SetCaptureIDs(true)

		outCh := make(chan *models.Mock, 32)
		mapCh := make(chan models.TestMockMapping, 32)
		mgr.SetOutputChannel(outCh)
		mgr.SetMappingChannel(context.Background(), mapCh)

		// Startup mock before any request must go straight to outCh.
		startupMock := &models.Mock{
			Name: "startup-mock-0",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: time.Now(),
				ResTimestampMock: time.Now().Add(time.Millisecond),
			},
		}
		mgr.AddMock(startupMock)
		select {
		case got := <-outCh:
			if got.Name != "startup-mock-0" {
				t.Fatalf("expected startup-mock-0 on outCh, got %q", got.Name)
			}
		case <-time.After(time.Second):
			t.Fatal("startup mock did not pass through to outCh before first request")
		}

		// Record whether firstReqSeen was already true INSIDE the app handler
		// for Test #1, and emit Test #1's egress mock while the app handles it.
		var sawFirstReqInTest1 atomic.Bool
		var test1MockAdded atomic.Bool
		var test1Mock atomic.Pointer[models.Mock]
		app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/healthz" || r.URL.Path == "/probe" {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("ok"))
				return
			}
			sawFirstReqInTest1.Store(mgr.GetFirstReqSeen())
			now := time.Now()
			mk := &models.Mock{
				Name: "test1-egress-mock",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
					},
					ReqTimestampMock: now,
					ResTimestampMock: now.Add(time.Millisecond),
				},
			}
			test1Mock.Store(mk)
			mgr.AddMock(mk) //nolint:contextcheck // SyncMockManager.AddMock does not accept a context
			test1MockAdded.Store(true)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"item":1}`))
		}))
		defer app.Close()

		captureDone := make(chan string, 4)
		stubCaptureHook(t, func(ctx context.Context, logger *zap.Logger, tcCh chan *models.TestCase, req *http.Request, resp *http.Response, reqTS, respTS time.Time, opts models.IncomingOptions, synchronous bool, mapping bool, appPort uint16) {
			if req.Body != nil {
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
			}
			if resp != nil && resp.Body != nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
			if hooksUtils.IsFiltered(logger, req, opts) {
				return
			}
			m := syncMock.FromContextOrGlobal(ctx)
			win := syncMock.WindowFromContext(ctx)
			cid := m.NewCaptureID()
			if !m.ResolveKeptIfOpen(win, reqTS, respTS, cid, true) {
				t.Errorf("ResolveKeptIfOpen returned false for %s", req.URL.Path)
			}
			captureDone <- cid
		})

		pm := &IngressProxyManager{
			logger:      zap.NewNop(),
			tcChan:      make(chan *models.TestCase, 8),
			synchronous: false,
			mapping:     true,
			samplingSem: make(chan struct{}, 1),
		}
		opts := models.IncomingOptions{
			Filters: []models.Filter{
				{BypassRule: models.BypassRule{Path: "^/healthz$"}},
				{Headers: map[string]string{"Host": `^internal\.probe$`}},
			},
		}
		pm.incomingOpts.Store(&opts)
		t.Cleanup(pm.captures.Wait)

		appAddr := app.Listener.Addr().(*net.TCPAddr)
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer func() { _ = ln.Close() }()

		ctx, cancel := context.WithCancel(syncMock.NewContext(context.Background(), mgr))
		defer cancel()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(conn net.Conn) {
					defer func() { _ = conn.Close() }()
					pm.handleHttp1Connection(ctx, conn, fmt.Sprintf("127.0.0.1:%d", appAddr.Port), pm.logger, pm.tcChan, make(chan struct{}, 1), uint16(appAddr.Port))
				}(c)
			}
		}()

		client := &http.Client{Timeout: 5 * time.Second}
		baseURL := "http://" + ln.Addr().String()
		doGet := func(path string) *http.Response {
			t.Helper()
			req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+path, nil)
			if rerr != nil {
				t.Fatalf("new req %s: %v", path, rerr)
			}
			r, rerr := client.Do(req)
			if rerr != nil {
				t.Fatalf("GET %s: %v", path, rerr)
			}
			return r
		}

		// 1. Filtered /healthz probe must NOT flip firstReqSeen.
		resp := doGet("/healthz")
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if mgr.GetFirstReqSeen() {
			t.Fatal("filtered /healthz request prematurely flipped firstReqSeen")
		}

		// 1b. Filtered Host-header probe must NOT flip firstReqSeen (net/http
		// ReadRequest moves Host from req.Header into req.Host).
		hostReq, herr := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/probe", nil)
		if herr != nil {
			t.Fatalf("new host req: %v", herr)
		}
		hostReq.Host = "internal.probe"
		hresp, herr := client.Do(hostReq)
		if herr != nil {
			t.Fatalf("GET /probe with Host=internal.probe: %v", herr)
		}
		_, _ = io.Copy(io.Discard, hresp.Body)
		_ = hresp.Body.Close()
		if mgr.GetFirstReqSeen() {
			t.Fatal("Host-header filtered request prematurely flipped firstReqSeen")
		}

		// 2. Real Test #1 must flip firstReqSeen BEFORE the app runs so its
		//    egress mock is buffered and mapped to Test #1.
		resp = doGet("/http/item/1")
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()

		if !test1MockAdded.Load() {
			t.Fatal("app handler did not add test1-egress-mock")
		}
		if !sawFirstReqInTest1.Load() {
			t.Fatal("firstReqSeen was STILL false when app handled Test #1 (egress mock would bypass buffer!)")
		}

		var cid string
		select {
		case cid = <-captureDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Test #1 CaptureHook")
		}

		var wantID string
		select {
		case m := <-mapCh:
			if m.TestName != cid {
				t.Fatalf("mapping TestName = %q, want %q", m.TestName, cid)
			}
			wantID = test1Mock.Load().Name
			if len(m.MockIDs) != 1 || m.MockIDs[0] != wantID {
				t.Fatalf("Test #1 mapping MockIDs = %v, want [%s]", m.MockIDs, wantID)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Test #1 mapping with test1-egress-mock")
		}
		select {
		case got := <-outCh:
			if got.Name != wantID {
				t.Fatalf("outCh mock = %q, want %q", got.Name, wantID)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Test #1 mock on outCh")
		}
	})

	t.Run("buffer_on_first_request_disabled_stays_neutral", func(t *testing.T) {
		stubIngressPaused(t, func() bool { return false })
		mgr := syncMock.New(zap.NewNop())
		mgr.StartRecordSession()
		// BufferOnFirstRequest left false (plain non-sync OSS mode).

		var sawFirstReq atomic.Bool
		app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawFirstReq.Store(mgr.GetFirstReqSeen())
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}))
		defer app.Close()

		done := make(chan struct{}, 1)
		stubCaptureHook(t, func(ctx context.Context, logger *zap.Logger, tcCh chan *models.TestCase, req *http.Request, resp *http.Response, reqTS, respTS time.Time, opts models.IncomingOptions, synchronous bool, mapping bool, appPort uint16) {
			if req.Body != nil {
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
			}
			if resp != nil && resp.Body != nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
			done <- struct{}{}
		})

		pm := &IngressProxyManager{
			logger:      zap.NewNop(),
			tcChan:      make(chan *models.TestCase, 8),
			synchronous: false,
			mapping:     true,
			samplingSem: make(chan struct{}, 1),
		}
		t.Cleanup(pm.captures.Wait)

		appAddr := app.Listener.Addr().(*net.TCPAddr)
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer func() { _ = ln.Close() }()

		ctx, cancel := context.WithCancel(syncMock.NewContext(context.Background(), mgr))
		defer cancel()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(conn net.Conn) {
					defer func() { _ = conn.Close() }()
					pm.handleHttp1Connection(ctx, conn, fmt.Sprintf("127.0.0.1:%d", appAddr.Port), pm.logger, pm.tcChan, make(chan struct{}, 1), uint16(appAddr.Port))
				}(c)
			}
		}()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+ln.Addr().String()+"/ping", nil)
		if err != nil {
			t.Fatalf("new req /ping: %v", err)
		}
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			t.Fatalf("GET /ping: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		<-done

		if sawFirstReq.Load() || mgr.GetFirstReqSeen() {
			t.Fatal("plain non-sync mode without BufferOnFirstRequest must not flip firstReqSeen")
		}
	})

	t.Run("force_close_sync_skips_filtered_probe_before_signaling", func(t *testing.T) {
		stubIngressPaused(t, func() bool { return false })
		mgr := syncMock.New(zap.NewNop())
		mgr.StartRecordSession()

		var sawInReal atomic.Bool
		app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/healthz" {
				sawInReal.Store(mgr.GetFirstReqSeen())
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}))
		defer app.Close()

		done := make(chan string, 4)
		stubCaptureHook(t, func(ctx context.Context, logger *zap.Logger, tcCh chan *models.TestCase, req *http.Request, resp *http.Response, reqTS, respTS time.Time, opts models.IncomingOptions, synchronous bool, mapping bool, appPort uint16) {
			if req.Body != nil {
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
			}
			if resp != nil && resp.Body != nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
			done <- req.URL.Path
		})

		pm := &IngressProxyManager{
			logger:      zap.NewNop(),
			tcChan:      make(chan *models.TestCase, 8),
			synchronous: true,
			mapping:     true,
			samplingSem: make(chan struct{}, 1),
		}
		opts := models.IncomingOptions{
			Filters: []models.Filter{
				{BypassRule: models.BypassRule{Path: "^/healthz$"}},
				{Headers: map[string]string{"Host": `^internal\.probe$`}},
			},
		}
		pm.incomingOpts.Store(&opts)
		t.Cleanup(pm.captures.Wait)

		appAddr := app.Listener.Addr().(*net.TCPAddr)
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer func() { _ = ln.Close() }()

		ctx, cancel := context.WithCancel(syncMock.NewContext(context.Background(), mgr))
		defer cancel()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(conn net.Conn) {
					defer func() { _ = conn.Close() }()
					pm.handleHttp1Connection(ctx, conn, fmt.Sprintf("127.0.0.1:%d", appAddr.Port), pm.logger, pm.tcChan, make(chan struct{}, 1), uint16(appAddr.Port))
				}(c)
			}
		}()

		client := &http.Client{Timeout: 5 * time.Second}
		doGet := func(path string) {
			t.Helper()
			req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+ln.Addr().String()+path, nil)
			if rerr != nil {
				t.Fatalf("new req %s: %v", path, rerr)
			}
			r, rerr := client.Do(req)
			if rerr != nil {
				t.Fatalf("GET %s: %v", path, rerr)
			}
			_, _ = io.Copy(io.Discard, r.Body)
			_ = r.Body.Close()
		}

		doGet("/healthz")
		<-done
		if mgr.GetFirstReqSeen() {
			t.Fatal("filtered /healthz in --sync force-close mode prematurely flipped firstReqSeen")
		}

		doGet("/http/item/1")
		<-done
		if !sawInReal.Load() || !mgr.GetFirstReqSeen() {
			t.Fatal("real request in --sync force-close mode did not signal firstReqSeen before app handler")
		}
	})

	t.Run("real_oss_capture_maps_test1_when_buffer_on_first_request_enabled", func(t *testing.T) {
		stubIngressPaused(t, func() bool { return false })
		mgr := syncMock.New(zap.NewNop())
		mgr.StartRecordSession()
		mgr.SetBufferOnFirstRequest(true)
		mgr.SetCaptureIDs(true)

		outCh := make(chan *models.Mock, 32)
		mapCh := make(chan models.TestMockMapping, 32)
		mgr.SetOutputChannel(outCh)
		mgr.SetMappingChannel(context.Background(), mapCh)

		var test1Mock atomic.Pointer[models.Mock]
		app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			now := time.Now()
			mk := &models.Mock{
				Name: "real-oss-test1-egress",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
					},
					ReqTimestampMock: now,
					ResTimestampMock: now.Add(time.Millisecond),
				},
			}
			test1Mock.Store(mk)
			mgr.AddMock(mk) //nolint:contextcheck // SyncMockManager.AddMock does not accept a context
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"real":true}`))
		}))
		defer app.Close()

		// Use the REAL OSS hooksUtils.Capture (no stubbed CaptureHook).
		stubCaptureHook(t, hooksUtils.Capture)

		tcCh := make(chan *models.TestCase, 8)
		pm := &IngressProxyManager{
			logger:      zap.NewNop(),
			tcChan:      tcCh,
			synchronous: false,
			mapping:     true,
			samplingSem: make(chan struct{}, 1),
		}
		t.Cleanup(pm.captures.Wait)

		appAddr := app.Listener.Addr().(*net.TCPAddr)
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer func() { _ = ln.Close() }()

		ctx, cancel := context.WithCancel(syncMock.NewContext(context.Background(), mgr))
		defer cancel()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(conn net.Conn) {
					defer func() { _ = conn.Close() }()
					pm.handleHttp1Connection(ctx, conn, fmt.Sprintf("127.0.0.1:%d", appAddr.Port), pm.logger, pm.tcChan, make(chan struct{}, 1), uint16(appAddr.Port))
				}(c)
			}
		}()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+ln.Addr().String()+"/real/1", nil)
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			t.Fatalf("GET /real/1: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()

		var tc *models.TestCase
		select {
		case tc = <-tcCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for real OSS Capture test case")
		}
		if tc.CaptureID == "" {
			t.Fatal("expected non-empty CaptureID from real OSS Capture")
		}
		var m models.TestMockMapping
		select {
		case m = <-mapCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for real OSS Capture mapping on mapCh")
		}
		var got *models.Mock
		select {
		case got = <-outCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for real OSS Capture mock on outCh")
		}
		if got != test1Mock.Load() {
			t.Fatalf("outCh mock pointer = %p (%q), want test1Mock %p", got, got.Name, test1Mock.Load())
		}
		if m.TestName != tc.CaptureID || len(m.MockIDs) != 1 || m.MockIDs[0] != got.Name {
			t.Fatalf("real OSS Capture mapping = %+v, want TestName=%q MockIDs=[%s]", m, tc.CaptureID, got.Name)
		}
	})

	t.Run("include_host_filter_blocks_nonmatching_probe_via_IsIngressFiltered", func(t *testing.T) {
		stubIngressPaused(t, func() bool { return false })
		mgr := syncMock.New(zap.NewNop())
		mgr.StartRecordSession()
		mgr.SetBufferOnFirstRequest(true)
		mgr.SetCaptureIDs(true)
		outCh := make(chan *models.Mock, 16)
		mgr.SetOutputChannel(outCh)

		app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}))
		defer app.Close()

		stubCaptureHook(t, hooksUtils.Capture)
		tcCh := make(chan *models.TestCase, 8)
		pm := &IngressProxyManager{
			logger:      zap.NewNop(),
			tcChan:      tcCh,
			synchronous: false,
			mapping:     true,
			samplingSem: make(chan struct{}, 1),
		}
		// Include-only Host filter: ONLY Host == api.recorded.example may
		// record and flip firstReqSeen. Any other Host is filtered out.
		opts := models.IncomingOptions{
			Filters: []models.Filter{
				{
					FilterPolicy: models.Include,
					Headers:      map[string]string{"Host": `^api\.recorded\.example$`},
				},
			},
		}
		pm.incomingOpts.Store(&opts)
		t.Cleanup(pm.captures.Wait)

		appAddr := app.Listener.Addr().(*net.TCPAddr)
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer func() { _ = ln.Close() }()

		ctx, cancel := context.WithCancel(syncMock.NewContext(context.Background(), mgr))
		defer cancel()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(cc net.Conn) {
					defer func() { _ = cc.Close() }()
					pm.handleHttp1Connection(ctx, cc, fmt.Sprintf("127.0.0.1:%d", appAddr.Port), pm.logger, pm.tcChan, make(chan struct{}, 1), uint16(appAddr.Port))
				}(c)
			}
		}()

		// Non-matching Host probe must NOT flip firstReqSeen.
		probeReq, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://%s/orders", ln.Addr().String()), nil)
		if err != nil {
			t.Fatalf("probe req: %v", err)
		}
		probeReq.Host = "health.other.example"
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(probeReq)
		if err != nil {
			t.Fatalf("probe do: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if mgr.GetFirstReqSeen() {
			t.Fatal("non-matching Host under Include filter prematurely flipped firstReqSeen")
		}

		// Matching Host request MUST flip firstReqSeen and emit a TestCase.
		realReq, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://%s/orders", ln.Addr().String()), nil)
		if err != nil {
			t.Fatalf("real req: %v", err)
		}
		realReq.Host = "api.recorded.example"
		resp2, err := (&http.Client{Timeout: 5 * time.Second}).Do(realReq)
		if err != nil {
			t.Fatalf("real do: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp2.Body)
		_ = resp2.Body.Close()
		if !mgr.GetFirstReqSeen() {
			t.Fatal("matching Host under Include filter did not flip firstReqSeen")
		}
		select {
		case <-tcCh:
		case <-time.After(2 * time.Second):
			t.Fatal("expected TestCase for matching Host under Include filter")
		}
	})
}
