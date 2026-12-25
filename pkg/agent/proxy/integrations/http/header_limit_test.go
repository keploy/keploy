package http

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	pUtil "go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sync/errgroup"
)

func buildExactRequestHeader(total int, body string) []byte {
	prefix := fmt.Sprintf("POST /upload HTTP/1.1\r\nHost: api.example\r\nContent-Length: %d\r\nX-Secret: super-secret-token-value\r\nX-Pad: ", len(body))
	const suffix = "\r\n\r\n"
	pad := total - len(prefix) - len(suffix)
	if pad < 0 {
		panic("total too small for request header")
	}
	var b bytes.Buffer
	b.Grow(total + len(body))
	b.WriteString(prefix)
	b.Write(bytes.Repeat([]byte("r"), pad))
	b.WriteString(suffix)
	b.WriteString(body)
	return b.Bytes()
}

func buildExactResponseHeader(total int, body string) []byte {
	prefix := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nX-Pad: ", len(body))
	const suffix = "\r\n\r\n"
	pad := total - len(prefix) - len(suffix)
	if pad < 0 {
		panic("total too small for response header")
	}
	var b bytes.Buffer
	b.Grow(total + len(body))
	b.WriteString(prefix)
	b.Write(bytes.Repeat([]byte("s"), pad))
	b.WriteString(suffix)
	b.WriteString(body)
	return b.Bytes()
}

// TestHeadScanner_MatchesMessageHeadAndCaps proves headScanner matches
// messageHead byte-for-byte across every 1-byte split, CRLF, bare LF, leading
// empty lines, bare CR in header values, and interim 1xx responses, while
// enforcing maxBytes in O(N) time.
func TestHeadScanner_MatchesMessageHeadAndCaps(t *testing.T) {
	cases := []struct {
		name     string
		response bool
		msg      string
	}{
		{"req_crlf", false, "GET /a HTTP/1.1\r\nHost: x\r\nX-A: 1\r\n\r\nBODY"},
		{"req_bare_lf", false, "GET /a HTTP/1.1\nHost: x\n\nBODY"},
		{"req_leading_empty_lines", false, "\r\n\r\nGET /a HTTP/1.1\r\nHost: x\r\n\r\nBODY"},
		{"req_bare_cr_in_value", false, "GET /a HTTP/1.1\r\nHost: x\r\nX-Weird: foo\rbar\r\n\r\nBODY"},
		{"resp_crlf", true, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\nBODY"},
		{"resp_bare_lf", true, "HTTP/1.1 200 OK\nContent-Length: 4\n\nBODY"},
		{"resp_bare_cr_in_value", true, "HTTP/1.1 200 OK\r\nX-Weird: a\rb\r\nContent-Length: 4\r\n\r\nBODY"},
		{"resp_interim_100_103", true, "HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 103 Early Hints\r\nLink: </a.css>\r\n\r\nHTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nOK"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantHead, wantBodyStart, wantStatus, wantOK := messageHead([]byte(tc.msg), tc.response)
			if !wantOK {
				t.Fatalf("messageHead did not complete on %q", tc.msg)
			}
			var scan headScanner
			if tc.response {
				scan = newResponseHeadScanner()
			} else {
				scan = newRequestHeadScanner()
			}
			var gotHead []byte
			var gotBodyStart, gotStatus int
			var gotOK bool
			for n := 1; n <= len(tc.msg); n++ {
				var err error
				gotHead, gotBodyStart, gotStatus, gotOK, err = scan.advance([]byte(tc.msg[:n]), 1<<20)
				if err != nil {
					t.Fatalf("unexpected error at n=%d: %v", n, err)
				}
				if gotOK {
					if n != wantBodyStart {
						t.Fatalf("completed at n=%d, want %d", n, wantBodyStart)
					}
					break
				}
			}
			if !gotOK || !bytes.Equal(gotHead, wantHead) || gotBodyStart != wantBodyStart || gotStatus != wantStatus {
				t.Fatalf("got (%q, %d, %d, %v), want (%q, %d, %d, %v)", gotHead, gotBodyStart, gotStatus, gotOK, wantHead, wantBodyStart, wantStatus, wantOK)
			}
		})
	}

	t.Run("single_section_scanner_does_not_skip_leading_blank_lines", func(t *testing.T) {
		// Regression guard for inspectDestContinueV2: a malformed response
		// starting with "\r\n\r\n" must terminate immediately at offset 4,
		// not strip leading blank lines and wait forever.
		s := newSingleSectionHeadScanner()
		head, bodyStart, _, ok, err := s.advance([]byte("\r\n\r\n"), 1024)
		if err != nil || !ok || bodyStart != 4 || string(head) != "\r\n\r\n" {
			t.Fatalf("single-section blank lines: got (%q, %d, %v, %v), want (\"\\r\\n\\r\\n\", 4, true, nil)", head, bodyStart, ok, err)
		}
	})

	t.Run("leading_empty_lines_only_capped", func(t *testing.T) {
		const capBytes = 64
		s := newRequestHeadScanner()
		var buf []byte
		var gotErr error
		for i := 0; i < 64; i++ {
			buf = append(buf, '\r', '\n')
			_, _, _, _, err := s.advance(buf, capBytes)
			if err != nil {
				gotErr = err
				break
			}
		}
		if !errors.Is(gotErr, pUtil.ErrHTTPHeaderTooLarge) {
			t.Fatalf("leading CRLF flood: err = %v, want ErrHTTPHeaderTooLarge", gotErr)
		}
	})

	t.Run("exact_cap_allowed_cap_plus_one_rejected", func(t *testing.T) {
		const capBytes = 1024
		okWire := buildExactRequestHeader(capBytes, "trailing-body-exceeding-cap-"+strings.Repeat("B", 2048))
		s1 := newRequestHeadScanner()
		if _, bodyStart, _, ok, err := s1.advance(okWire, capBytes); err != nil || !ok || bodyStart != capBytes {
			t.Fatalf("exact cap: got (bodyStart=%d, ok=%v, err=%v), want (%d, true, nil)", bodyStart, ok, err, capBytes)
		}

		badWire := buildExactRequestHeader(capBytes+1, "body")
		s2 := newRequestHeadScanner()
		if _, _, _, _, err := s2.advance(badWire, capBytes); !errors.Is(err, pUtil.ErrHTTPHeaderTooLarge) {
			t.Fatalf("cap+1: err = %v, want ErrHTTPHeaderTooLarge", err)
		}
	})

	t.Run("infinite_103_interim_capped", func(t *testing.T) {
		const capBytes = 512
		var buf []byte
		s := newResponseHeadScanner()
		interim := []byte("HTTP/1.1 103 Early Hints\r\nLink: </style.css>; rel=preload\r\n\r\n")
		var gotErr error
		for i := 0; i < 32; i++ {
			buf = append(buf, interim...)
			_, _, _, _, err := s.advance(buf, capBytes)
			if err != nil {
				gotErr = err
				break
			}
		}
		if !errors.Is(gotErr, pUtil.ErrHTTPHeaderTooLarge) {
			t.Fatalf("infinite 103 interim: err = %v, want ErrHTTPHeaderTooLarge", gotErr)
		}
	})

	t.Run("linear_time_1MiB_in_1KiB_chunks", func(t *testing.T) {
		const size = 1 << 20
		wire := buildExactRequestHeader(size, "ok")
		s := newRequestHeadScanner()
		var ok bool
		var bodyStart int
		var calls int
		for off := 1024; off <= len(wire); off += 1024 {
			end := off
			if end > len(wire) {
				end = len(wire)
			}
			calls++
			var err error
			_, bodyStart, _, ok, err = s.advance(wire[:end], size)
			if err != nil {
				t.Fatalf("unexpected err at %d: %v", end, err)
			}
			if ok {
				break
			}
			if s.scanFrom != end {
				t.Fatalf("scanFrom = %d after advance(%d), want %d (cursor must advance monotonically)", s.scanFrom, end, end)
			}
		}
		if !ok {
			calls++
			var err error
			_, bodyStart, _, ok, err = s.advance(wire, size)
			if err != nil || !ok {
				t.Fatalf("final advance: ok=%v err=%v", ok, err)
			}
		}
		if bodyStart != size {
			t.Fatalf("bodyStart = %d, want %d", bodyStart, size)
		}
		// O(N) scans each byte at most once plus up to 2 overlap bytes per
		// incremental advance call; O(N^2) would scan ~512 MiB.
		if maxScanned := size + 2*calls; s.bytesScanned > maxScanned {
			t.Fatalf("1 MiB incremental scan examined %d bytes (> %d); expected O(N)", s.bytesScanned, maxScanned)
		}
	})
}

// TestDecodeHTTP_OversizedHeaderReturns431AndReportsMismatch proves replay
// rejects HTTP/1 request headers exceeding KEPLOY_HTTP_MAX_HEADER_BYTES with
// 431 Request Header Fields Too Large, invokes ReportMockMismatch BEFORE
// writing 431 (never leaking raw header values), returns the expected error in
// both KEPLOY_PROVEN modes and with/without a reporter, bounds allocation, and
// serves subsequent normal requests on a new connection cleanly.
func TestDecodeHTTP_OversizedHeaderReturns431AndReportsMismatch(t *testing.T) {
	const capBytes = 8192
	t.Setenv("KEPLOY_HTTP_MAX_HEADER_BYTES", strconv.Itoa(capBytes))

	for _, proven := range []bool{false, true} {
		t.Run(fmt.Sprintf("proven=%v", proven), func(t *testing.T) {
			provenswitch.Pin(proven)
			t.Cleanup(provenswitch.Unpin)

			var mu sync.Mutex
			var reported []error
			var reportSeen atomic.Bool
			ctx := models.WithMockMismatchReporter(context.Background(), func(m error) {
				mu.Lock()
				reported = append(reported, m)
				mu.Unlock()
				reportSeen.Store(true)
			})

			h := &HTTP{Logger: zap.NewNop()}
			db := &mockMemDb{
				updateUnFilteredReturn: true,
				deleteFilteredReturn:   true,
				mocks: []*models.Mock{
					{
						Version: models.GetVersion(),
						Kind:    models.HTTP,
						Name:    "normal-after-431",
						Spec: models.MockSpec{
							HTTPReq: &models.HTTPReq{
								Method:     models.Method("GET"),
								ProtoMajor: 1,
								ProtoMinor: 1,
								URL:        "http://api.example/after-431",
								Header:     map[string]string{"Host": "api.example", "Connection": "close"},
							},
							HTTPResp: &models.HTTPResp{
								StatusCode: 200,
								Header:     map[string]string{"Content-Type": "text/plain", "Content-Length": strconv.Itoa(len("RECOVERED-OK"))},
								Body:       "RECOVERED-OK",
							},
						},
					},
				},
			}
			app, proxy := tcpPair(t)
			defer func() { _ = app.Close() }()
			defer func() { _ = proxy.Close() }()

			firstChunk := []byte("POST /upload?secret=query-token HTTP/1.1\r\nHost: api.example\r\nX-Secret: super-secret-token-value\r\nX-Pad: ")
			done := make(chan error, 1)
			go func() {
				err := h.decodeHTTP(ctx, firstChunk, proxy, nil, db, models.OutgoingOptions{})
				_ = proxy.Close()
				done <- err
			}()

			runtime.GC()
			var ms0 runtime.MemStats
			runtime.ReadMemStats(&ms0)

			writerDone := make(chan struct{})
			go func() {
				defer close(writerDone)
				chunk := bytes.Repeat([]byte("x"), 4096)
				for i := 0; i < 1024; i++ {
					if _, err := app.Write(chunk); err != nil {
						return
					}
				}
			}()

			_ = app.SetReadDeadline(time.Now().Add(10 * time.Second))
			resp, err := http.ReadResponse(bufio.NewReader(app), nil)
			// ReportMockMismatch must already have fired BEFORE the client
			// received the 431 response.
			if !reportSeen.Load() {
				t.Fatal("431 response arrived before ReportMockMismatch was invoked")
			}
			if err != nil {
				t.Fatalf("ReadResponse: %v", err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			_ = app.Close()
			<-writerDone

			var ms1 runtime.MemStats
			runtime.ReadMemStats(&ms1)

			if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
				t.Fatalf("status = %d, want 431", resp.StatusCode)
			}
			mu.Lock()
			gotReports := append([]error(nil), reported...)
			mu.Unlock()
			if len(gotReports) != 1 {
				t.Fatalf("ReportMockMismatch called %d times, want 1", len(gotReports))
			}
			var carrier interface {
				MismatchReport() *models.MockMismatchReport
			}
			if !errors.As(gotReports[0], &carrier) || carrier.MismatchReport() == nil {
				t.Fatalf("reported error %v carries no MockMismatchReport", gotReports[0])
			}
			rep := carrier.MismatchReport()
			if !strings.Contains(rep.Diff, "KEPLOY_HTTP_MAX_HEADER_BYTES") {
				t.Fatalf("mismatch report diff %q does not name KEPLOY_HTTP_MAX_HEADER_BYTES", rep.Diff)
			}
			if strings.Contains(gotReports[0].Error(), "super-secret-token-value") || strings.Contains(rep.Diff, "super-secret-token-value") {
				t.Fatal("raw header secret leaked into mismatch report!")
			}
			if rep.ActualSummary != "POST /upload" {
				t.Fatalf("ActualSummary = %q, want %q (METHOD path without query)", rep.ActualSummary, "POST /upload")
			}
			if strings.Contains(rep.ActualSummary, "query-token") || strings.Contains(rep.Diff, "query-token") {
				t.Fatalf("query string leaked into 431 mismatch report: summary=%q diff=%q", rep.ActualSummary, rep.Diff)
			}
			if alloc := ms1.TotalAlloc - ms0.TotalAlloc; alloc > 2<<20 {
				t.Fatalf("oversized header rejection allocated %d bytes, want <= 2 MiB", alloc)
			}
			decodeErr := <-done
			if proven {
				if decodeErr != nil {
					t.Fatalf("proven=true: decodeHTTP err = %v, want nil", decodeErr)
				}
			} else {
				if !models.IsMismatchReported(decodeErr) {
					t.Fatalf("proven=false: decodeHTTP err = %v, want IsMismatchReported", decodeErr)
				}
			}

			// After-the-bad-moment: a subsequent normal request on a fresh
			// connection using the same HTTP parser + mockMemDb must succeed.
			app2, proxy2 := tcpPair(t)
			defer func() { _ = app2.Close() }()
			defer func() { _ = proxy2.Close() }()
			normalReq := []byte("GET /after-431 HTTP/1.1\r\nHost: api.example\r\nConnection: close\r\n\r\n")
			done2 := make(chan error, 1)
			go func() {
				err := h.decodeHTTP(ctx, normalReq, proxy2, nil, db, models.OutgoingOptions{})
				_ = proxy2.Close()
				done2 <- err
			}()
			_ = app2.SetReadDeadline(time.Now().Add(5 * time.Second))
			resp2, err := http.ReadResponse(bufio.NewReader(app2), nil)
			if err != nil {
				t.Fatalf("after-431 normal ReadResponse: %v", err)
			}
			body2, rerr := io.ReadAll(resp2.Body)
			_ = resp2.Body.Close()
			_ = app2.Close()
			if rerr != nil {
				t.Fatalf("after-431 ReadAll: %v", rerr)
			}
			if resp2.StatusCode != 200 || string(body2) != "RECOVERED-OK" {
				t.Fatalf("after-431 recovery: status=%d body=%q, want 200 RECOVERED-OK", resp2.StatusCode, body2)
			}
			if err := <-done2; err != nil {
				t.Fatalf("after-431 normal decodeHTTP err = %v", err)
			}
		})
	}

	t.Run("no_reporter_returns_mismatch_report_error", func(t *testing.T) {
		provenswitch.Pin(false)
		t.Cleanup(provenswitch.Unpin)

		h := &HTTP{Logger: zap.NewNop()}
		db := &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true}
		app, proxy := tcpPair(t)
		defer func() { _ = app.Close() }()
		defer func() { _ = proxy.Close() }()

		wire := buildExactRequestHeader(capBytes+1, "body")
		done := make(chan error, 1)
		go func() {
			err := h.decodeHTTP(context.Background(), bytes.Clone(wire[:64]), proxy, nil, db, models.OutgoingOptions{})
			_ = proxy.Close()
			done <- err
		}()
		wDone := make(chan struct{})
		go func() {
			defer close(wDone)
			_, _ = app.Write(wire[64:])
		}()
		_ = app.SetReadDeadline(time.Now().Add(5 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(app), nil)
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		_ = resp.Body.Close()
		_ = app.Close()
		<-wDone

		if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
			t.Fatalf("status = %d, want 431", resp.StatusCode)
		}
		decodeErr := <-done
		var carrier interface {
			MismatchReport() *models.MockMismatchReport
		}
		if !errors.As(decodeErr, &carrier) || carrier.MismatchReport() == nil {
			t.Fatalf("default branch (no reporter) returned %v without MockMismatchReport", decodeErr)
		}
		if !strings.Contains(carrier.MismatchReport().Diff, "KEPLOY_HTTP_MAX_HEADER_BYTES") {
			t.Fatalf("diff %q does not name KEPLOY_HTTP_MAX_HEADER_BYTES", carrier.MismatchReport().Diff)
		}
	})

	t.Run("report_mismatch_invoked_before_431_written", func(t *testing.T) {
		provenswitch.Pin(true)
		t.Cleanup(provenswitch.Unpin)

		reportEntered := make(chan struct{})
		allowReport := make(chan struct{})
		ctx := models.WithMockMismatchReporter(context.Background(), func(error) {
			close(reportEntered)
			<-allowReport
		})

		h := &HTTP{Logger: zap.NewNop()}
		db := &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true}
		app, proxy := tcpPair(t)
		defer func() { _ = app.Close() }()
		defer func() { _ = proxy.Close() }()

		wire := buildExactRequestHeader(capBytes+1, "body")
		done := make(chan error, 1)
		go func() {
			err := h.decodeHTTP(ctx, bytes.Clone(wire[:64]), proxy, nil, db, models.OutgoingOptions{})
			_ = proxy.Close()
			done <- err
		}()
		wDone := make(chan struct{})
		go func() {
			defer close(wDone)
			_, _ = app.Write(wire[64:])
		}()

		select {
		case <-reportEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("ReportMockMismatch was not invoked")
		}
		// While ReportMockMismatch is still blocked, no 431 bytes may have been
		// written to the app connection yet.
		_ = app.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
		probe := make([]byte, 1)
		if n, err := app.Read(probe); n > 0 || err == nil {
			close(allowReport)
			t.Fatalf("431 bytes arrived before ReportMockMismatch completed (n=%d err=%v)", n, err)
		}
		close(allowReport)

		_ = app.SetReadDeadline(time.Now().Add(5 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(app), nil)
		if err != nil {
			t.Fatalf("ReadResponse after releasing reporter: %v", err)
		}
		_ = resp.Body.Close()
		_ = app.Close()
		<-wDone
		<-done
		if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
			t.Fatalf("status = %d, want 431", resp.StatusCode)
		}
	})
}

// TestRecordV2_OversizedHeaderForwardsLiveTrafficUnchanged proves that during
// V2 record, oversized request headers, oversized response headers (both
// in-memory and spilled >= largeRespSpillThreshold), and oversized 100-continue
// interim chains forward live traffic byte-for-byte unchanged, log at WARN
// (never ERROR), keep subsequent keep-alive requests flowing unchanged, and
// allow fresh connections to record normally.
func resetOversizedWarnLimiter(t *testing.T) {
	t.Helper()
	prev := oversizedHeaderWarns
	oversizedHeaderWarns = supervisor.NewWarnLimiters(30 * time.Second)
	t.Cleanup(func() { oversizedHeaderWarns = prev })
}

func TestRecordV2_OversizedHeaderForwardsLiveTrafficUnchanged(t *testing.T) {
	const capBytes = 8192
	t.Setenv("KEPLOY_HTTP_MAX_HEADER_BYTES", strconv.Itoa(capBytes))

	assertWarnNotError := func(t *testing.T, c *relayedConn, snippet string) {
		t.Helper()
		if errLogs := c.logs.FilterLevelExact(zapcore.ErrorLevel).All(); len(errLogs) != 0 {
			t.Fatalf("expected 0 ERROR logs on capped header, got %d: %v", len(errLogs), errLogs[0].Message)
		}
		if c.logs.FilterLevelExact(zapcore.WarnLevel).FilterMessageSnippet(snippet).Len() == 0 {
			t.Fatalf("expected WARN log containing %q", snippet)
		}
	}

	t.Run("request_header_cap_plus_one_and_keepalive_continuation", func(t *testing.T) {
		resetOversizedWarnLimiter(t)
		c := newRelayedConn(t)
		c.start(t)

		wantReq1 := buildExactRequestHeader(capBytes+1, "payload-must-arrive-intact-12345")
		wantResp1 := []byte("HTTP/1.1 200 OK\r\nContent-Length: 7\r\n\r\nSUCCESS")
		wantReq2 := []byte("GET /after-oversized-on-same-conn HTTP/1.1\r\nHost: api.example\r\nConnection: close\r\n\r\n")
		wantResp2 := []byte("HTTP/1.1 200 OK\r\nContent-Length: 9\r\nConnection: close\r\n\r\nKEEPALIVE")

		serverErr := make(chan error, 1)
		go func() {
			defer func() { _ = c.dest.Close() }()
			_ = c.dest.SetReadDeadline(time.Now().Add(10 * time.Second))
			buf1 := make([]byte, len(wantReq1))
			if _, err := io.ReadFull(c.dest, buf1); err != nil {
				serverErr <- fmt.Errorf("read req1: %w", err)
				return
			}
			if !bytes.Equal(buf1, wantReq1) {
				serverErr <- fmt.Errorf("req1 mismatch (%d vs %d bytes)", len(buf1), len(wantReq1))
				return
			}
			if _, err := c.dest.Write(wantResp1); err != nil {
				serverErr <- fmt.Errorf("write resp1: %w", err)
				return
			}
			buf2 := make([]byte, len(wantReq2))
			if _, err := io.ReadFull(c.dest, buf2); err != nil {
				serverErr <- fmt.Errorf("read req2: %w", err)
				return
			}
			if !bytes.Equal(buf2, wantReq2) {
				serverErr <- fmt.Errorf("req2 mismatch")
				return
			}
			_, err := c.dest.Write(wantResp2)
			serverErr <- err
		}()

		if _, err := c.app.Write(wantReq1); err != nil {
			t.Fatalf("app write req1: %v", err)
		}
		_ = c.app.SetReadDeadline(time.Now().Add(10 * time.Second))
		gotResp1 := make([]byte, len(wantResp1))
		if _, err := io.ReadFull(c.app, gotResp1); err != nil {
			t.Fatalf("app read resp1: %v", err)
		}
		if !bytes.Equal(gotResp1, wantResp1) {
			t.Fatalf("resp1 = %q, want %q", gotResp1, wantResp1)
		}
		// Keep-alive 2nd request on the same connection after parser stopped
		// must still be relayed unchanged.
		if _, err := c.app.Write(wantReq2); err != nil {
			t.Fatalf("app write req2: %v", err)
		}
		gotResp2, err := io.ReadAll(c.app)
		_ = c.app.Close()
		if err != nil {
			t.Fatalf("app read resp2: %v", err)
		}
		if !bytes.Equal(gotResp2, wantResp2) {
			t.Fatalf("resp2 = %q, want %q", gotResp2, wantResp2)
		}
		if err := <-serverErr; err != nil {
			t.Fatalf("server: %v", err)
		}
		select {
		case <-c.done:
		case <-time.After(5 * time.Second):
			t.Fatal("recordV2 parser did not stop after oversized request header")
		}
		if len(c.mocks) != 0 {
			t.Fatalf("expected 0 recorded mocks, got %d", len(c.mocks))
		}
		assertWarnNotError(t, c, "KEPLOY_HTTP_MAX_HEADER_BYTES")
	})

	t.Run("response_header_cap_plus_one", func(t *testing.T) {
		c := newRelayedConn(t)
		c.start(t)

		wantReq := []byte("GET /big-resp-hdr HTTP/1.1\r\nHost: api.example\r\nConnection: close\r\n\r\n")
		wantResp := buildExactResponseHeader(capBytes+1, "response-body-intact-67890")

		go func() {
			defer func() { _ = c.dest.Close() }()
			_ = c.dest.SetReadDeadline(time.Now().Add(10 * time.Second))
			buf := make([]byte, len(wantReq))
			if _, err := io.ReadFull(c.dest, buf); err != nil {
				return
			}
			_, _ = c.dest.Write(wantResp)
		}()

		if _, err := c.app.Write(wantReq); err != nil {
			t.Fatalf("app write: %v", err)
		}
		_ = c.app.SetReadDeadline(time.Now().Add(10 * time.Second))
		gotResp, err := io.ReadAll(c.app)
		_ = c.app.Close()
		if err != nil {
			t.Fatalf("app read resp: %v", err)
		}
		if !bytes.Equal(gotResp, wantResp) {
			t.Fatalf("client received %d bytes (match=%v), want exact %d-byte cap+1 response", len(gotResp), bytes.Equal(gotResp, wantResp), len(wantResp))
		}
		select {
		case <-c.done:
		case <-time.After(5 * time.Second):
			t.Fatal("recordV2 parser did not stop after oversized response header")
		}
		if len(c.mocks) != 0 {
			t.Fatalf("expected 0 recorded mocks for oversized cap+1 response header, got %d", len(c.mocks))
		}
		assertWarnNotError(t, c, "KEPLOY_HTTP_MAX_HEADER_BYTES")
	})

	t.Run("spilled_response_header_cap_plus_one_cannot_bypass_cap", func(t *testing.T) {
		resetOversizedWarnLimiter(t)
		// Regression guard for large_body.go: a response whose body exceeds
		// largeRespSpillThreshold AND whose header exceeds cap must STILL be
		// stopped by the header cap (not spilled & recorded via messageHead).
		origThresh := largeRespSpillThreshold
		largeRespSpillThreshold = 4 << 10
		t.Cleanup(func() { largeRespSpillThreshold = origThresh })

		opener, _ := newTestTempBodySpillOpener(t, 1<<20)
		spillCtx := supervisor.WithBodySpillOpener(context.Background(), opener)

		c := newRelayedConn(t)
		c.startRelay(t)
		c.sess.Ctx = spillCtx
		go func() { c.done <- (&HTTP{Logger: c.sess.Logger}).recordV2(spillCtx, c.sess) }()

		wantReq := []byte("GET /big-spilled-resp HTTP/1.1\r\nHost: api.example\r\nConnection: close\r\n\r\n")
		wantResp := buildExactResponseHeader(capBytes+1, strings.Repeat("Z", 12<<10))

		go func() {
			defer func() { _ = c.dest.Close() }()
			_ = c.dest.SetReadDeadline(time.Now().Add(10 * time.Second))
			buf := make([]byte, len(wantReq))
			if _, err := io.ReadFull(c.dest, buf); err != nil {
				return
			}
			_, _ = c.dest.Write(wantResp)
		}()

		if _, err := c.app.Write(wantReq); err != nil {
			t.Fatalf("app write: %v", err)
		}
		_ = c.app.SetReadDeadline(time.Now().Add(10 * time.Second))
		gotResp, err := io.ReadAll(c.app)
		_ = c.app.Close()
		if err != nil {
			t.Fatalf("app read resp: %v", err)
		}
		if !bytes.Equal(gotResp, wantResp) {
			t.Fatalf("client received %d bytes (match=%v), want exact %d-byte spilled response", len(gotResp), bytes.Equal(gotResp, wantResp), len(wantResp))
		}
		select {
		case <-c.done:
		case <-time.After(5 * time.Second):
			t.Fatal("recordV2 parser did not stop on oversized spilled response header")
		}
		if len(c.mocks) != 0 {
			t.Fatalf("spilled response bypassed header cap: recorded %d mocks, want 0", len(c.mocks))
		}
		assertWarnNotError(t, c, "KEPLOY_HTTP_MAX_HEADER_BYTES")
	})

	t.Run("expect_100_continue_cumulative_103_exceeding_cap", func(t *testing.T) {
		resetOversizedWarnLimiter(t)
		c := newRelayedConn(t)
		c.start(t)

		reqHead := []byte("POST /expect-big HTTP/1.1\r\nHost: api.example\r\nExpect: 100-continue\r\nContent-Length: 4\r\n\r\n")
		reqBody := []byte("BODY")
		interim := []byte("HTTP/1.1 103 Early Hints\r\nLink: </" + strings.Repeat("a", 400) + ".css>; rel=preload\r\n\r\n")
		var upstreamReply bytes.Buffer
		for upstreamReply.Len() <= capBytes+1024 {
			upstreamReply.Write(interim)
		}
		upstreamReply.WriteString("HTTP/1.1 100 Continue\r\n\r\n")
		finalResp := []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nOK")

		serverDone := make(chan error, 1)
		go func() {
			defer func() { _ = c.dest.Close() }()
			_ = c.dest.SetReadDeadline(time.Now().Add(10 * time.Second))
			buf := make([]byte, len(reqHead))
			if _, err := io.ReadFull(c.dest, buf); err != nil {
				serverDone <- err
				return
			}
			if _, err := c.dest.Write(upstreamReply.Bytes()); err != nil {
				serverDone <- err
				return
			}
			b2 := make([]byte, len(reqBody))
			if _, err := io.ReadFull(c.dest, b2); err != nil {
				serverDone <- err
				return
			}
			_, err := c.dest.Write(finalResp)
			serverDone <- err
		}()

		if _, err := c.app.Write(reqHead); err != nil {
			t.Fatalf("app write head: %v", err)
		}
		_ = c.app.SetReadDeadline(time.Now().Add(10 * time.Second))
		gotPrefix := make([]byte, upstreamReply.Len())
		if _, err := io.ReadFull(c.app, gotPrefix); err != nil {
			t.Fatalf("app read 103+100: %v", err)
		}
		if _, err := c.app.Write(reqBody); err != nil {
			t.Fatalf("app write body: %v", err)
		}
		gotFinal, err := io.ReadAll(c.app)
		_ = c.app.Close()
		if err != nil {
			t.Fatalf("app read final: %v", err)
		}
		if err := <-serverDone; err != nil {
			t.Fatalf("server: %v", err)
		}
		if !bytes.Equal(gotFinal, finalResp) {
			t.Fatalf("final resp = %q, want %q", gotFinal, finalResp)
		}
		select {
		case <-c.done:
		case <-time.After(5 * time.Second):
			t.Fatal("recordV2 parser did not stop after 100-continue 103 flood")
		}
		if len(c.mocks) != 0 {
			t.Fatalf("expected 0 mocks on 103 flood, got %d", len(c.mocks))
		}
		assertWarnNotError(t, c, "KEPLOY_HTTP_MAX_HEADER_BYTES")
	})

	t.Run("expect_100_continue_malformed_blank_lines_does_not_hang", func(t *testing.T) {
		// Regression guard for inspectDestContinueV2: a malformed server
		// reply starting with "\r\n\r\n" must not be stripped as request-style
		// leading empty lines and block forever waiting for a start line.
		c := newRelayedConn(t)
		c.start(t)

		reqHead := []byte("POST /expect-malformed HTTP/1.1\r\nHost: api.example\r\nExpect: 100-continue\r\nContent-Length: 4\r\n\r\n")
		holdOpen := make(chan struct{})
		defer close(holdOpen)
		go func() {
			defer func() { _ = c.dest.Close() }()
			buf := make([]byte, len(reqHead))
			if _, err := io.ReadFull(c.dest, buf); err != nil {
				return
			}
			_, _ = c.dest.Write([]byte("\r\n\r\n"))
			<-holdOpen
		}()

		if _, err := c.app.Write(reqHead); err != nil {
			t.Fatalf("app write head: %v", err)
		}
		_ = c.app.SetReadDeadline(time.Now().Add(5 * time.Second))
		got := make([]byte, 4)
		if _, err := io.ReadFull(c.app, got); err != nil {
			t.Fatalf("app read malformed reply: %v", err)
		}
		// Parser must fail closed promptly on the malformed blank-line response
		// WITHOUT waiting for either side to close the TCP connection.
		select {
		case <-c.done:
		case <-time.After(3 * time.Second):
			t.Fatal("inspectDestContinueV2 hung on malformed leading \\r\\n\\r\\n response")
		}
		_ = c.app.Close()
	})

	t.Run("fresh_connection_records_normally_after_oversized", func(t *testing.T) {
		c := newRelayedConn(t)
		c.start(t)

		wantReq := []byte("GET /normal-after-cap HTTP/1.1\r\nHost: api.example\r\nConnection: close\r\n\r\n")
		wantResp := []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nOK")
		go func() {
			defer func() { _ = c.dest.Close() }()
			buf := make([]byte, len(wantReq))
			if _, err := io.ReadFull(c.dest, buf); err != nil {
				return
			}
			_, _ = c.dest.Write(wantResp)
		}()
		_, _ = c.app.Write(wantReq)
		_, _ = io.ReadAll(c.app)
		_ = c.app.Close()
		mocks, err := c.finish(t)
		if err != nil {
			t.Fatalf("normal connection after cap failed: %v", err)
		}
		if len(mocks) != 1 || mocks[0].Spec.HTTPResp.Body != "OK" {
			t.Fatalf("expected 1 normal mock with body OK, got %d mocks", len(mocks))
		}
	})
}

// TestEncodeV1_OversizedHeaderForwardsLiveTrafficUnchanged proves that legacy
// v1 encodeHTTP switches cleanly to raw passthrough on cap+1 request headers,
// cap+1 response headers, and cap+1 Expect: 100-continue interim chains,
// forwarding live traffic byte-for-byte unchanged.
func TestEncodeV1_OversizedHeaderForwardsLiveTrafficUnchanged(t *testing.T) {
	const capBytes = 8192
	t.Setenv("KEPLOY_HTTP_MAX_HEADER_BYTES", strconv.Itoa(capBytes))

	t.Run("request_header_cap_plus_one", func(t *testing.T) {
		wantReq := buildExactRequestHeader(capBytes+1, "v1-body-intact")
		wantResp := []byte("HTTP/1.1 200 OK\r\nContent-Length: 5\r\nConnection: close\r\n\r\nV1-OK")

		app, proxyClient := tcpPair(t)
		proxyDest, upstream := tcpPair(t)
		defer func() { _ = app.Close() }()
		defer func() { _ = upstream.Close() }()

		h := &HTTP{Logger: zap.NewNop()}
		mocks := make(chan *models.Mock, 4)

		initChunk := bytes.Clone(wantReq[:64])
		g, gctx := errgroup.WithContext(context.Background())
		gctx = context.WithValue(gctx, models.ErrGroupKey, g)
		encDone := make(chan error, 1)
		go func() {
			err := h.encodeHTTP(gctx, initChunk, proxyClient, proxyDest, mocks, models.OutgoingOptions{}, nil)
			_ = g.Wait()
			_ = proxyClient.Close()
			_ = proxyDest.Close()
			encDone <- err
		}()

		serverGot := make(chan []byte, 1)
		go func() {
			defer func() { _ = upstream.Close() }()
			_ = upstream.SetReadDeadline(time.Now().Add(10 * time.Second))
			buf := make([]byte, len(wantReq))
			if _, err := io.ReadFull(upstream, buf); err != nil {
				serverGot <- nil
				return
			}
			serverGot <- buf
			_, _ = upstream.Write(wantResp)
		}()

		if _, err := app.Write(wantReq[64:]); err != nil {
			t.Fatalf("app write rest: %v", err)
		}
		_ = app.SetReadDeadline(time.Now().Add(10 * time.Second))
		gotResp, err := io.ReadAll(app)
		_ = app.Close()
		if err != nil {
			t.Fatalf("app read resp: %v", err)
		}
		gotReq := <-serverGot
		<-encDone
		if !bytes.Equal(gotReq, wantReq) {
			t.Fatalf("v1 upstream got %d bytes (match=%v), want exact %d-byte cap+1 request", len(gotReq), bytes.Equal(gotReq, wantReq), len(wantReq))
		}
		if !bytes.Equal(gotResp, wantResp) {
			t.Fatalf("v1 client got %q, want %q", gotResp, wantResp)
		}
	})

	t.Run("response_header_cap_plus_one", func(t *testing.T) {
		wantReq := []byte("GET /v1-big-resp HTTP/1.1\r\nHost: api.example\r\nConnection: close\r\n\r\n")
		wantResp := buildExactResponseHeader(capBytes+1, "v1-resp-body-intact")

		app, proxyClient := tcpPair(t)
		proxyDest, upstream := tcpPair(t)
		defer func() { _ = app.Close() }()
		defer func() { _ = upstream.Close() }()

		h := &HTTP{Logger: zap.NewNop()}
		mocks := make(chan *models.Mock, 4)

		g, gctx := errgroup.WithContext(context.Background())
		gctx = context.WithValue(gctx, models.ErrGroupKey, g)
		encDone := make(chan error, 1)
		go func() {
			err := h.encodeHTTP(gctx, bytes.Clone(wantReq), proxyClient, proxyDest, mocks, models.OutgoingOptions{}, nil)
			_ = g.Wait()
			_ = proxyClient.Close()
			_ = proxyDest.Close()
			encDone <- err
		}()

		go func() {
			defer func() { _ = upstream.Close() }()
			_ = upstream.SetReadDeadline(time.Now().Add(10 * time.Second))
			buf := make([]byte, len(wantReq))
			if _, err := io.ReadFull(upstream, buf); err != nil {
				return
			}
			for off := 0; off < len(wantResp); off += 1024 {
				end := off + 1024
				if end > len(wantResp) {
					end = len(wantResp)
				}
				if _, err := upstream.Write(wantResp[off:end]); err != nil {
					return
				}
				time.Sleep(2 * time.Millisecond)
			}
		}()

		_ = app.SetReadDeadline(time.Now().Add(10 * time.Second))
		gotResp, err := io.ReadAll(app)
		_ = app.Close()
		if err != nil {
			t.Fatalf("app read resp: %v", err)
		}
		<-encDone
		if !bytes.Equal(gotResp, wantResp) {
			t.Fatalf("v1 client got %d bytes (match=%v), want exact %d-byte cap+1 response", len(gotResp), bytes.Equal(gotResp, wantResp), len(wantResp))
		}
	})

	t.Run("expect_100_continue_cumulative_103_exceeding_cap", func(t *testing.T) {
		resetOversizedWarnLimiter(t)
		reqHead := []byte("POST /v1-expect HTTP/1.1\r\nHost: api.example\r\nExpect: 100-continue\r\nContent-Length: 4\r\n\r\n")
		reqBody := []byte("DATA")
		interim := []byte("HTTP/1.1 103 Early Hints\r\nLink: </" + strings.Repeat("b", 400) + ".css>; rel=preload\r\n\r\n")
		var prefixReply bytes.Buffer
		for prefixReply.Len() <= capBytes+1024 {
			prefixReply.Write(interim)
		}
		prefixReply.WriteString("HTTP/1.1 100 Continue\r\n\r\n")
		finalResp := []byte("HTTP/1.1 200 OK\r\nContent-Length: 4\r\nConnection: close\r\n\r\nDONE")

		app, proxyClient := tcpPair(t)
		proxyDest, upstream := tcpPair(t)
		defer func() { _ = app.Close() }()
		defer func() { _ = upstream.Close() }()

		h := &HTTP{Logger: zap.NewNop()}
		mocks := make(chan *models.Mock, 4)

		g, gctx := errgroup.WithContext(context.Background())
		gctx = context.WithValue(gctx, models.ErrGroupKey, g)
		encDone := make(chan error, 1)
		go func() {
			err := h.encodeHTTP(gctx, bytes.Clone(reqHead), proxyClient, proxyDest, mocks, models.OutgoingOptions{}, nil)
			_ = g.Wait()
			_ = proxyClient.Close()
			_ = proxyDest.Close()
			encDone <- err
		}()

		serverErr := make(chan error, 1)
		go func() {
			defer func() { _ = upstream.Close() }()
			_ = upstream.SetReadDeadline(time.Now().Add(10 * time.Second))
			buf := make([]byte, len(reqHead))
			if _, err := io.ReadFull(upstream, buf); err != nil {
				serverErr <- err
				return
			}
			if _, err := upstream.Write(prefixReply.Bytes()); err != nil {
				serverErr <- err
				return
			}
			b2 := make([]byte, len(reqBody))
			if _, err := io.ReadFull(upstream, b2); err != nil {
				serverErr <- err
				return
			}
			_, err := upstream.Write(finalResp)
			serverErr <- err
		}()

		_ = app.SetReadDeadline(time.Now().Add(10 * time.Second))
		gotPrefix := make([]byte, prefixReply.Len())
		if _, err := io.ReadFull(app, gotPrefix); err != nil {
			t.Fatalf("app read 103+100: %v", err)
		}
		if _, err := app.Write(reqBody); err != nil {
			t.Fatalf("app write body: %v", err)
		}
		gotFinal, err := io.ReadAll(app)
		_ = app.Close()
		if err != nil {
			t.Fatalf("app read final: %v", err)
		}
		if err := <-serverErr; err != nil {
			t.Fatalf("upstream: %v", err)
		}
		<-encDone
		if !bytes.Equal(gotFinal, finalResp) {
			t.Fatalf("v1 100-continue final resp = %q, want %q", gotFinal, finalResp)
		}
		if len(mocks) != 0 {
			t.Fatalf("expected 0 mocks on capped v1 100-continue, got %d", len(mocks))
		}
	})
}

func TestWarnOversizedHeader_RateLimitsAndDemotesWhileStopping(t *testing.T) {
	const msg = "V2 HTTP record: request header section exceeded KEPLOY_HTTP_MAX_HEADER_BYTES; stopping parser (live traffic forwarded unchanged)"
	t.Setenv("KEPLOY_HTTP_MAX_HEADER_BYTES", "8192")

	t.Run("demotes_to_debug_while_recording_is_stopping", func(t *testing.T) {
		core, logs := observer.New(zapcore.DebugLevel)
		stopped := make(chan struct{})
		close(stopped)
		sess := &supervisor.Session{RecordingDone: stopped}
		lim := supervisor.NewWarnLimiters(time.Minute)

		warnOversizedHeaderWith(zap.New(core), sess, lim, msg, pUtil.ErrHTTPHeaderTooLarge)

		if got := logs.FilterLevelExact(zapcore.WarnLevel).Len(); got != 0 {
			t.Fatalf("stopping session logged %d WARNs, want 0", got)
		}
		dbg := logs.FilterLevelExact(zapcore.DebugLevel).All()
		if len(dbg) != 1 || dbg[0].ContextMap()["recordingStopping"] != true {
			t.Fatalf("expected 1 Debug entry with recordingStopping=true, got %+v", dbg)
		}
	})

	t.Run("rate_limits_across_connections_with_held_back_count_and_next_step", func(t *testing.T) {
		core, logs := observer.New(zapcore.DebugLevel)
		running := &supervisor.Session{RecordingDone: make(chan struct{})}
		lim := supervisor.NewWarnLimiters(25 * time.Millisecond)

		for i := 0; i < 10; i++ {
			warnOversizedHeaderWith(zap.New(core), running, lim, msg, pUtil.ErrHTTPHeaderTooLarge)
		}
		warns := logs.FilterLevelExact(zapcore.WarnLevel).All()
		if len(warns) != 1 {
			t.Fatalf("burst of 10 connections logged %d WARNs, want 1", len(warns))
		}
		if ns, _ := warns[0].ContextMap()["next_step"].(string); !strings.Contains(ns, "KEPLOY_HTTP_MAX_HEADER_BYTES") {
			t.Fatalf("first WARN missing next_step mentioning KEPLOY_HTTP_MAX_HEADER_BYTES: %+v", warns[0].ContextMap())
		}
		if gotDbg := logs.FilterLevelExact(zapcore.DebugLevel).Len(); gotDbg != 9 {
			t.Fatalf("expected 9 held-back Debug entries, got %d", gotDbg)
		}

		// After the limiter window elapses, the next WARN carries sameWarningsHeldBack=9.
		time.Sleep(35 * time.Millisecond)
		warnOversizedHeaderWith(zap.New(core), running, lim, msg, pUtil.ErrHTTPHeaderTooLarge)
		warns = logs.FilterLevelExact(zapcore.WarnLevel).All()
		if len(warns) != 2 {
			t.Fatalf("after window logged %d WARNs, want 2", len(warns))
		}
		if held, _ := warns[1].ContextMap()["sameWarningsHeldBack"].(uint64); held != 9 {
			t.Fatalf("sameWarningsHeldBack = %v, want 9", warns[1].ContextMap()["sameWarningsHeldBack"])
		}
	})
}

func TestOversizedRequestSummary(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"origin_form_strips_query", "POST /v1/orders?token=abc&sig=xyz HTTP/1.1\r\nHost: api.example\r\n", "POST /v1/orders"},
		{"leading_blank_lines", "\r\n\r\nGET /items#frag HTTP/1.1\r\nHost: api.example\r\n", "GET /items"},
		{"absolute_form_strips_host_and_query", "PUT https://api.example:8443/v2/users?key=1 HTTP/1.1\r\n", "PUT /v2/users"},
		{"incomplete_request_line_fallback", "GET /still-streaming-no-newline", "HTTP/1 request with oversized header section"},
		{"invalid_method_fallback", "Bearer eyJhbGciOiJIUzI1NiJ9 HTTP/1.1\r\n", "HTTP/1 request with oversized header section"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := oversizedRequestSummary([]byte(tc.raw)); got != tc.want {
				t.Fatalf("oversizedRequestSummary(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func BenchmarkHeadScanner_1MiB_1KiBChunks(b *testing.B) {
	const size = 1 << 20
	wire := buildExactRequestHeader(size, "ok")
	b.SetBytes(size)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s := newRequestHeadScanner()
		for off := 1024; off <= len(wire); off += 1024 {
			_, _, _, ok, err := s.advance(wire[:off], size)
			if err != nil {
				b.Fatal(err)
			}
			if ok {
				break
			}
		}
	}
}
