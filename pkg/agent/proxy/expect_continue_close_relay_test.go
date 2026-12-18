package proxy

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/connseq"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sync/errgroup"
)

func runExpectContinueCloseRelayCase(t *testing.T, head, trailingBody, resp string, wantMocks int64) {
	t.Helper()
	supervisor.ResetLeftOutWarningsForTest()
	core, logs := observer.New(zapcore.DebugLevel)
	logger := zap.New(core)
	mgr := syncMock.New(nil)
	ctx, cancel := context.WithTimeout(syncMock.NewContext(context.Background(), mgr), 30*time.Second)
	defer cancel()

	clientApp, rawSrc, cleanupSrc := tcpConnPair(t)
	defer cleanupSrc()
	dstConn, destSvc, cleanupDst := tcpConnPair(t)
	defer cleanupDst()
	srcConn := &util.Conn{Conn: rawSrc, Reader: rawSrc, Logger: zap.NewNop()}

	p := &Proxy{
		logger:                     logger,
		recordBufferCap:            1 << 20,
		recordBufferQueueSize:      64,
		recordBufferStallGrace:     2 * time.Second,
		recordBufferHalfCloseGrace: 200 * time.Millisecond,
	}

	// Upstream reads only the request head, replies immediately with
	// Connection: close, then drains any trailing client bytes briefly before
	// closing (matching Go net/http, nginx, and Tomcat lingering-close).
	go func() {
		br := bufio.NewReader(destSvc)
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			if line == "\r\n" {
				break
			}
		}
		_, _ = destSvc.Write([]byte(resp))
		_ = destSvc.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		_, _ = io.Copy(io.Discard, br)
		_ = destSvc.Close()
	}()

	started := time.Now()
	done := make(chan error, 1)
	go func() {
		done <- p.recordViaSupervisor(ctx, srcConn, connseq.NewUpstream(dstConn), httpint.New(logger), integrations.HTTP,
			make(chan *models.Mock, 8), &errgroup.Group{}, logger, 1, 2, models.OutgoingOptions{})
	}()

	if _, err := clientApp.Write([]byte(head)); err != nil {
		t.Fatalf("write request head: %v", err)
	}
	_ = clientApp.SetReadDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReader(clientApp)
	r, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read refusal: %v", err)
	}
	// Clients such as Apache HttpClient 5 classic terminateRequest still send
	// the request body (or chunked terminator) after a >= 400 refusal even when
	// the response carries Connection: close.
	if trailingBody != "" {
		_, _ = clientApp.Write([]byte(trailingBody))
	}
	_, _ = io.Copy(io.Discard, r.Body)
	_, _ = io.Copy(io.Discard, br)
	_ = clientApp.Close()

	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("recordViaSupervisor did not return")
	}
	time.Sleep(300 * time.Millisecond)

	_, _, added, _ := mgr.GetDropStats()
	over, n := mgr.WasMockOrphanedInWindow(started, time.Now())
	recorded, _, _ := mgr.OrphanRangeCount()
	warns := logs.FilterLevelExact(zapcore.WarnLevel).FilterMessage(supervisor.LeftOutWarnMsg).All()
	if added != wantMocks {
		t.Errorf("recorded mocks = %d, want %d", added, wantMocks)
	}
	if over || recorded != 0 {
		t.Errorf("unexpected orphan span over connection (over=%v n=%d recorded=%d)", over, n, recorded)
	}
	if len(warns) != 0 {
		t.Errorf("unexpected left-out WARN count=%d: %v", len(warns), warns[0].ContextMap())
	}
}

func TestExpectContinue_CloseRefusalWithTrailingBody_NoOrphanSpan(t *testing.T) {
	t.Run("content-length JSON body after Connection close 413", func(t *testing.T) {
		runExpectContinueCloseRelayCase(t,
			"POST /upload HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: 13\r\nExpect: 100-continue\r\n\r\n",
			`{"a":"hello"}`,
			"HTTP/1.1 413 Request Entity Too Large\r\nConnection: close\r\nContent-Length: 0\r\n\r\n",
			1,
		)
	})
	t.Run("chunked terminator after Connection close 413", func(t *testing.T) {
		runExpectContinueCloseRelayCase(t,
			"POST /upload HTTP/1.1\r\nHost: upstream\r\nTransfer-Encoding: chunked\r\nExpect: 100-continue\r\n\r\n",
			"0\r\n\r\n",
			"HTTP/1.1 413 Request Entity Too Large\r\nConnection: close\r\nContent-Length: 0\r\n\r\n",
			1,
		)
	})
	t.Run("no trailing body after Connection close 413", func(t *testing.T) {
		runExpectContinueCloseRelayCase(t,
			"POST /upload HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: 13\r\nExpect: 100-continue\r\n\r\n",
			"",
			"HTTP/1.1 413 Request Entity Too Large\r\nConnection: close\r\nContent-Length: 0\r\n\r\n",
			1,
		)
	})
	t.Run("content-length body after Connection close 413 with HTML response body", func(t *testing.T) {
		runExpectContinueCloseRelayCase(t,
			"POST /upload HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: 13\r\nExpect: 100-continue\r\n\r\n",
			`{"a":"hello"}`,
			"HTTP/1.1 413 Request Entity Too Large\r\nConnection: close\r\nContent-Type: text/html\r\nContent-Length: 24\r\n\r\n<html>too large</html>\r\n",
			1,
		)
	})
}

func TestExpectContinue_KeepAliveRefusalWithTrailingBody_RealRelay(t *testing.T) {
	for _, tc := range []struct {
		name  string
		glued bool
	}{
		{name: "separate body then next request", glued: false},
		{name: "glued body and next request", glued: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			supervisor.ResetLeftOutWarningsForTest()
			core, logs := observer.New(zapcore.DebugLevel)
			logger := zap.New(core)
			mgr := syncMock.New(nil)
			ctx, cancel := context.WithTimeout(syncMock.NewContext(context.Background(), mgr), 30*time.Second)
			defer cancel()

			clientApp, rawSrc, cleanupSrc := tcpConnPair(t)
			defer cleanupSrc()
			dstConn, destSvc, cleanupDst := tcpConnPair(t)
			defer cleanupDst()
			srcConn := &util.Conn{Conn: rawSrc, Reader: rawSrc, Logger: zap.NewNop()}
			p := &Proxy{
				logger:                     logger,
				recordBufferCap:            1 << 20,
				recordBufferQueueSize:      64,
				recordBufferStallGrace:     2 * time.Second,
				recordBufferHalfCloseGrace: 200 * time.Millisecond,
			}
			go func() {
				br := bufio.NewReader(destSvc)
				for {
					line, err := br.ReadString('\n')
					if err != nil {
						return
					}
					if line == "\r\n" {
						break
					}
				}
				_, _ = destSvc.Write([]byte("HTTP/1.1 413 Request Entity Too Large\r\nContent-Length: 0\r\n\r\n"))
				body := make([]byte, 13)
				if _, err := io.ReadFull(br, body); err != nil {
					return
				}
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				_ = req.Body.Close()
				_, _ = destSvc.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"))
				_, _ = io.Copy(io.Discard, br)
				_ = destSvc.Close()
			}()

			started := time.Now()
			done := make(chan error, 1)
			go func() {
				done <- p.recordViaSupervisor(ctx, srcConn, connseq.NewUpstream(dstConn), httpint.New(logger), integrations.HTTP,
					make(chan *models.Mock, 8), &errgroup.Group{}, logger, 1, 2, models.OutgoingOptions{})
			}()

			if _, err := clientApp.Write([]byte("POST /upload HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: 13\r\nExpect: 100-continue\r\n\r\n")); err != nil {
				t.Fatalf("write head: %v", err)
			}
			_ = clientApp.SetReadDeadline(time.Now().Add(10 * time.Second))
			br := bufio.NewReader(clientApp)
			r, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("read refusal: %v", err)
			}
			_, _ = io.Copy(io.Discard, r.Body)
			next := "GET /next HTTP/1.1\r\nHost: upstream\r\n\r\n"
			if tc.glued {
				_, _ = clientApp.Write([]byte(`{"a":"hello"}` + next))
			} else {
				_, _ = clientApp.Write([]byte(`{"a":"hello"}`))
				time.Sleep(50 * time.Millisecond)
				_, _ = clientApp.Write([]byte(next))
			}
			r2, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("read next: %v", err)
			}
			b2, _ := io.ReadAll(r2.Body)
			if r2.StatusCode != 200 || string(b2) != "ok" {
				t.Fatalf("second response = %d %q, want 200 ok", r2.StatusCode, string(b2))
			}
			_ = clientApp.Close()

			select {
			case <-done:
			case <-time.After(20 * time.Second):
				t.Fatal("recordViaSupervisor did not return")
			}
			time.Sleep(300 * time.Millisecond)

			_, _, added, _ := mgr.GetDropStats()
			over, n := mgr.WasMockOrphanedInWindow(started, time.Now())
			recorded, _, _ := mgr.OrphanRangeCount()
			warns := logs.FilterLevelExact(zapcore.WarnLevel).FilterMessage(supervisor.LeftOutWarnMsg).All()
			if added != 2 {
				t.Errorf("recorded mocks = %d, want 2", added)
			}
			if over || recorded != 0 {
				t.Errorf("unexpected orphan span over connection (over=%v n=%d recorded=%d)", over, n, recorded)
			}
			if len(warns) != 0 {
				t.Errorf("unexpected left-out WARN count=%d: %v", len(warns), warns[0].ContextMap())
			}
		})
	}
}
