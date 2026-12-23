package proxy

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func buildProxyTestReq(totalHdr int, body string) []byte {
	prefix := fmt.Sprintf("POST /proxy-cap HTTP/1.1\r\nHost: api.example\r\nContent-Length: %d\r\nX-Pad: ", len(body))
	const suffix = "\r\n\r\n"
	pad := totalHdr - len(prefix) - len(suffix)
	if pad < 0 {
		panic("totalHdr too small")
	}
	var b bytes.Buffer
	b.Grow(totalHdr + len(body))
	b.WriteString(prefix)
	b.Write(bytes.Repeat([]byte("p"), pad))
	b.WriteString(suffix)
	b.WriteString(body)
	return b.Bytes()
}

// TestHandleConnection_OversizedPartialHTTPHeader_Replay431AndRecovery proves
// proxy.go's handleConnection partial-header wiring enforces
// KEPLOY_HTTP_MAX_HEADER_BYTES via ReadHTTPHeadersUntilEndWithPrefix, preserves
// the bounded prefix into HTTP parser dispatch so replay answers 431 +
// mismatch report (with WARN, not ERROR), and continues serving subsequent
// normal connections cleanly.
func TestHandleConnection_OversizedPartialHTTPHeader_Replay431AndRecovery(t *testing.T) {
	const capBytes = 8192
	t.Setenv("KEPLOY_HTTP_MAX_HEADER_BYTES", strconv.Itoa(capBytes))
	provenswitch.Pin(true)
	t.Cleanup(provenswitch.Unpin)

	upstream, _, _ := echoUpstream(t)
	dest := ipv4Dest(t, upstream)

	core, logs := observer.New(zapcore.WarnLevel)
	cfg := config.New()
	cfg.Agent.Mode = models.MODE_TEST
	p := New(zap.New(core), fakeDestInfo{dest: dest}, cfg)
	p.Integrations = map[integrations.IntegrationType]integrations.Integrations{integrations.HTTP: httpint.New(p.logger)}
	p.integrationsPriority = []ParserPriority{{Priority: 1, ParserType: integrations.HTTP}}
	p.nsswitchData = []byte("preseeded-by-test")
	if err := p.Mock(context.Background(), models.OutgoingOptions{Mocking: true}); err != nil {
		t.Fatal(err)
	}
	p.getMockManager().SetMocksWithWindow([]*models.Mock{
		{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    "proxy-after-431",
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("GET"),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://api.example/healthy",
					Header:     map[string]string{"Host": "api.example", "Connection": "close"},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "text/plain", "Content-Length": strconv.Itoa(len("PROXY-HEALTHY"))},
					Body:       "PROXY-HEALTHY",
				},
			},
		},
	}, nil, models.BaseTime, time.Now())

	p.BeginTestErrorCapture()
	ctx := context.Background()

	// Send partial header in two writes so ReadInitialBuf sees an incomplete
	// header and enters proxy.go's ReadHTTPHeadersUntilEndWithPrefix path.
	bigReq := buildProxyTestReq(capBytes+1, "body")
	app, src := acceptedConn(t)
	done := make(chan error, 1)
	go func() { done <- p.handleConnection(ctx, src) }()

	wDone := make(chan struct{})
	go func() {
		defer close(wDone)
		_, _ = app.Write(bigReq[:64])
		time.Sleep(15 * time.Millisecond)
		for off := 64; off < len(bigReq); off += 1024 {
			end := off + 1024
			if end > len(bigReq) {
				end = len(bigReq)
			}
			if _, err := app.Write(bigReq[off:end]); err != nil {
				return
			}
		}
	}()

	_ = app.SetReadDeadline(time.Now().Add(10 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(app), nil)
	if err != nil {
		t.Fatalf("ReadResponse: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	_ = app.Close()
	<-wDone
	_ = awaitEvent(t, done, "handleConnection returning after 431")

	if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("status = %d, want 431", resp.StatusCode)
	}
	gotErrors, gerr := p.GetMockErrors(context.Background())
	if gerr != nil {
		t.Fatalf("GetMockErrors: %v", gerr)
	}
	if len(gotErrors) != 1 || !strings.Contains(gotErrors[0].Diff, "KEPLOY_HTTP_MAX_HEADER_BYTES") {
		t.Fatalf("expected 1 mismatch report naming KEPLOY_HTTP_MAX_HEADER_BYTES, got %+v", gotErrors)
	}
	if errLogs := logs.FilterLevelExact(zapcore.ErrorLevel).All(); len(errLogs) != 0 {
		t.Fatalf("expected 0 ERROR logs on capped header, got %d: %v", len(errLogs), errLogs[0].Message)
	}

	// After-the-bad-moment: normal request on a new connection succeeds.
	app2, src2 := acceptedConn(t)
	done2 := make(chan error, 1)
	go func() { done2 <- p.handleConnection(ctx, src2) }()
	if _, err := app2.Write([]byte("GET /healthy HTTP/1.1\r\nHost: api.example\r\nConnection: close\r\n\r\n")); err != nil {
		t.Fatalf("app2 write: %v", err)
	}
	_ = app2.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp2, err := http.ReadResponse(bufio.NewReader(app2), nil)
	if err != nil {
		t.Fatalf("app2 ReadResponse: %v", err)
	}
	body2, rerr := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	_ = app2.Close()
	if rerr != nil {
		t.Fatalf("app2 ReadAll: %v", rerr)
	}
	_ = awaitEvent(t, done2, "handleConnection returning after normal replay")
	if resp2.StatusCode != 200 || string(body2) != "PROXY-HEALTHY" {
		t.Fatalf("after-431 proxy replay: status=%d body=%q, want 200 PROXY-HEALTHY", resp2.StatusCode, body2)
	}
}

// TestHandleConnection_OversizedPartialHTTPHeader_RecordPassthroughAndRecovery
// proves proxy.go's handleConnection partial-header wiring in MODE_RECORD
// preserves all buffered bytes on ErrHTTPHeaderTooLarge so the upstream
// receives the exact cap+1 request and body unchanged, and a subsequent normal
// connection records cleanly.
func TestHandleConnection_OversizedPartialHTTPHeader_RecordPassthroughAndRecovery(t *testing.T) {
	const capBytes = 8192
	t.Setenv("KEPLOY_HTTP_MAX_HEADER_BYTES", strconv.Itoa(capBytes))
	isolateGlobalSyncMock(t)

	wantReq := buildProxyTestReq(capBytes+1, "record-wiring-body-intact")
	wantResp := []byte("HTTP/1.1 200 OK\r\nContent-Length: 9\r\nConnection: close\r\n\r\nUP-INTACT")
	normalReq := []byte("GET /after-cap-rec HTTP/1.1\r\nHost: api.example\r\nConnection: close\r\n\r\n")
	normalResp := []byte("HTTP/1.1 200 OK\r\nContent-Length: 6\r\nConnection: close\r\n\r\nREC-OK")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	gotFirstReq := make(chan []byte, 1)
	go func() {
		// Conn 1: oversized header request.
		c1, err := ln.Accept()
		if err != nil {
			return
		}
		_ = c1.SetReadDeadline(time.Now().Add(10 * time.Second))
		buf := make([]byte, len(wantReq))
		if _, err := io.ReadFull(c1, buf); err == nil {
			gotFirstReq <- buf
			_, _ = c1.Write(wantResp)
		} else {
			gotFirstReq <- nil
		}
		_ = c1.Close()

		// Conn 2: normal request after cap.
		c2, err := ln.Accept()
		if err != nil {
			return
		}
		_ = c2.SetReadDeadline(time.Now().Add(10 * time.Second))
		buf2 := make([]byte, len(normalReq))
		if _, err := io.ReadFull(c2, buf2); err == nil {
			_, _ = c2.Write(normalResp)
		}
		_ = c2.Close()
	}()

	dest := ipv4Dest(t, ln.Addr().String())
	mocks := make(chan *models.Mock, 8)
	recCore, recLogs := observer.New(zapcore.DebugLevel)
	p := New(zap.New(recCore), fakeDestInfo{dest: dest}, config.New())
	p.Integrations = map[integrations.IntegrationType]integrations.Integrations{integrations.HTTP: httpint.New(p.logger)}
	p.integrationsPriority = []ParserPriority{{Priority: 1, ParserType: integrations.HTTP}}
	p.nsswitchData = []byte("preseeded-by-test")
	if err := p.Record(context.Background(), mocks, models.OutgoingOptions{DisableMysqlAutoDetect: true}); err != nil {
		t.Fatal(err)
	}

	// Conn 1: partial header > cap delivered in chunks.
	app, src := acceptedConn(t)
	done := make(chan error, 1)
	go func() { done <- p.handleConnection(context.Background(), src) }()

	if _, err := app.Write(wantReq[:64]); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	if _, err := app.Write(wantReq[64:]); err != nil {
		t.Fatal(err)
	}
	_ = app.SetReadDeadline(time.Now().Add(10 * time.Second))
	gotResp, err := io.ReadAll(app)
	_ = app.Close()
	if err != nil {
		t.Fatalf("app read resp: %v", err)
	}
	_ = awaitEvent(t, done, "record handleConnection returning after cap+1 passthrough")

	if srvReq := <-gotFirstReq; !bytes.Equal(srvReq, wantReq) {
		t.Fatalf("upstream got %d bytes (match=%v), want exact %d-byte cap+1 request", len(srvReq), bytes.Equal(srvReq, wantReq), len(wantReq))
	}
	if !bytes.Equal(gotResp, wantResp) {
		t.Fatalf("app got %q, want %q", gotResp, wantResp)
	}
	// In record mode, proxy.go logs the partial-header cap hit at Debug (not
	// WARN) so the V2 recorder owns the single rate-limited WARN per event.
	for _, entry := range recLogs.FilterLevelExact(zapcore.WarnLevel).All() {
		if strings.Contains(entry.Message, "continuing with bounded prefix") {
			t.Fatalf("proxy.go logged duplicate WARN in record mode: %q", entry.Message)
		}
	}

	// Conn 2: normal connection records cleanly after the capped connection.
	app2, src2 := acceptedConn(t)
	done2 := make(chan error, 1)
	go func() { done2 <- p.handleConnection(context.Background(), src2) }()
	if _, err := app2.Write(normalReq); err != nil {
		t.Fatal(err)
	}
	_ = app2.SetReadDeadline(time.Now().Add(10 * time.Second))
	gotResp2, err := io.ReadAll(app2)
	_ = app2.Close()
	if err != nil {
		t.Fatalf("app2 read resp: %v", err)
	}
	_ = awaitEvent(t, done2, "record handleConnection returning after normal request")
	if !bytes.Equal(gotResp2, normalResp) {
		t.Fatalf("app2 got %q, want %q", gotResp2, normalResp)
	}
	select {
	case m := <-mocks:
		if m.Spec.HTTPResp == nil || m.Spec.HTTPResp.Body != "REC-OK" {
			t.Fatalf("unexpected recorded mock: %+v", m.Spec.HTTPResp)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("expected normal connection after capped connection to record a mock")
	}
}

// TestHandleConnection_PartialHTTPHeader_PrefixBoundarySplit verifies that
// proxy.go passes initialBuf when reading the rest of partial headers, so a
// "\r\n\r" + "\n" split across ReadInitialBuf and the next read finds the
// header terminator without stalling.
func TestHandleConnection_PartialHTTPHeader_PrefixBoundarySplit(t *testing.T) {
	provenswitch.Pin(true)
	t.Cleanup(provenswitch.Unpin)

	upstream, _, _ := echoUpstream(t)
	dest := ipv4Dest(t, upstream)

	cfg := config.New()
	cfg.Agent.Mode = models.MODE_TEST
	p := New(zap.NewNop(), fakeDestInfo{dest: dest}, cfg)
	p.Integrations = map[integrations.IntegrationType]integrations.Integrations{integrations.HTTP: httpint.New(p.logger)}
	p.integrationsPriority = []ParserPriority{{Priority: 1, ParserType: integrations.HTTP}}
	p.nsswitchData = []byte("preseeded-by-test")
	if err := p.Mock(context.Background(), models.OutgoingOptions{Mocking: true}); err != nil {
		t.Fatal(err)
	}
	p.getMockManager().SetMocksWithWindow([]*models.Mock{
		{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    "prefix-split",
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("GET"),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://api.example/split",
					Header:     map[string]string{"Host": "api.example", "Connection": "close"},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "text/plain", "Content-Length": strconv.Itoa(len("SPLIT-OK"))},
					Body:       "SPLIT-OK",
				},
			},
		},
	}, nil, models.BaseTime, time.Now())

	app, src := acceptedConn(t)
	done := make(chan error, 1)
	go func() { done <- p.handleConnection(context.Background(), src) }()

	// First write ends in "\r\n\r" (incomplete); second write supplies "\n".
	if _, err := app.Write([]byte("GET /split HTTP/1.1\r\nHost: api.example\r\nConnection: close\r\n\r")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	if _, err := app.Write([]byte("\n")); err != nil {
		t.Fatal(err)
	}

	_ = app.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(app), nil)
	if err != nil {
		t.Fatalf("ReadResponse: %v", err)
	}
	body, rerr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	_ = app.Close()
	if rerr != nil {
		t.Fatalf("ReadAll: %v", rerr)
	}
	_ = awaitEvent(t, done, "handleConnection returning after split header")
	if resp.StatusCode != 200 || string(body) != "SPLIT-OK" {
		t.Fatalf("prefix split: status=%d body=%q, want 200 SPLIT-OK", resp.StatusCode, body)
	}
}
