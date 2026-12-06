package http

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap/zaptest"
)

func runRecordV2ForExpectTest(t *testing.T, feed func(
	sendReq func([]byte, time.Time, time.Time),
	closeReq func(),
	sendResp func([]byte, time.Time, time.Time),
	closeResp func(),
)) []*models.Mock {
	t.Helper()
	h := &HTTP{Logger: zaptest.NewLogger(t)}
	sess, sendReq, closeReq, sendResp, closeResp, mocks := newTestSession(t)
	feed(sendReq, closeReq, sendResp, closeResp)

	done := make(chan error, 1)
	go func() {
		done <- h.recordV2(context.Background(), sess)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("recordV2 returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("recordV2 timed out waiting on Expect: 100-continue")
	}
	close(mocks)
	var out []*models.Mock
	for m := range mocks {
		out = append(out, m)
	}
	return out
}

// TestRecordV2_ExpectContinueRefused413 verifies Expect: 100-continue refusal
// recording on the V2 record path (shared by Proxy V2 and proxyless mode):
// client sends POST /early?i=169 with Expect: 100-continue and Content-Length:
// 65536 (headers only), upstream immediately answers 413 without 100 Continue,
// and client never sends the 64 KiB body.
func TestRecordV2_ExpectContinueRefused413(t *testing.T) {
	reqHead := []byte("POST /early?i=169 HTTP/1.1\r\nHost: 127.0.0.1:9101\r\nContent-Length: 65536\r\nExpect: 100-continue\r\n\r\n")
	respBody := `{"early":"169"}`
	resp413 := []byte(fmt.Sprintf("HTTP/1.1 413 Payload Too Large\r\nContent-Type: application/json\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s", len(respBody), respBody))

	for _, order := range []string{"resp_before_client_eof", "client_eof_before_resp"} {
		t.Run(order, func(t *testing.T) {
			now := time.Now()
			mocks := runRecordV2ForExpectTest(t, func(
				sendReq func([]byte, time.Time, time.Time),
				closeReq func(),
				sendResp func([]byte, time.Time, time.Time),
				closeResp func(),
			) {
				sendReq(reqHead, now, now)
				if order == "resp_before_client_eof" {
					sendResp(resp413, now.Add(time.Millisecond), now.Add(time.Millisecond))
					closeResp()
					closeReq()
				} else {
					closeReq()
					sendResp(resp413, now.Add(time.Millisecond), now.Add(time.Millisecond))
					closeResp()
				}
			})
			if len(mocks) != 1 {
				t.Fatalf("expected 1 recorded mock for refused 100-continue 413, got %d", len(mocks))
			}
			m := mocks[0]
			if m.Spec.HTTPResp == nil || m.Spec.HTTPResp.StatusCode != 413 {
				t.Fatalf("status = %+v, want 413", m.Spec.HTTPResp)
			}
			if m.Spec.HTTPResp.Body != respBody {
				t.Fatalf("resp body = %q, want %q", m.Spec.HTTPResp.Body, respBody)
			}
			if m.Spec.HTTPReq == nil || m.Spec.HTTPReq.Body != "" {
				t.Fatalf("req body = %q, want empty (upload never sent)", m.Spec.HTTPReq.Body)
			}
			if m.Spec.HTTPReq.Header["Content-Length"] != "65536" {
				t.Fatalf("req Content-Length = %q, want 65536", m.Spec.HTTPReq.Header["Content-Length"])
			}
			if m.Spec.Metadata["expect_continue_refused"] != "true" {
				t.Fatalf("Metadata[expect_continue_refused] = %q, want true", m.Spec.Metadata["expect_continue_refused"])
			}
		})
	}
}

// TestRecordV2_ExpectContinueRefused_StatusVariants covers non-100 final
// statuses (401, 403, 417, 429, 500), chunked encoding, and gzip
// Content-Encoding when Expect: 100-continue is refused without a body.
func TestRecordV2_ExpectContinueRefused_StatusVariants(t *testing.T) {
	cases := []struct {
		name   string
		req    string
		status int
		reason string
	}{
		{
			name:   "401_unauthorized",
			req:    "POST /upload HTTP/1.1\r\nHost: api.example\r\nContent-Length: 4096\r\nExpect: 100-continue\r\n\r\n",
			status: 401, reason: "Unauthorized",
		},
		{
			name:   "403_forbidden",
			req:    "POST /upload HTTP/1.1\r\nHost: api.example\r\nContent-Length: 4096\r\nExpect: 100-continue\r\n\r\n",
			status: 403, reason: "Forbidden",
		},
		{
			name:   "417_expectation_failed",
			req:    "POST /upload HTTP/1.1\r\nHost: api.example\r\nContent-Length: 4096\r\nExpect: 100-continue\r\n\r\n",
			status: 417, reason: "Expectation Failed",
		},
		{
			name:   "429_too_many_requests",
			req:    "POST /upload HTTP/1.1\r\nHost: api.example\r\nContent-Length: 4096\r\nExpect: 100-continue\r\n\r\n",
			status: 429, reason: "Too Many Requests",
		},
		{
			name:   "500_internal_error",
			req:    "POST /upload HTTP/1.1\r\nHost: api.example\r\nContent-Length: 4096\r\nExpect: 100-continue\r\n\r\n",
			status: 500, reason: "Internal Server Error",
		},
		{
			name:   "chunked_refused_413",
			req:    "POST /upload HTTP/1.1\r\nHost: api.example\r\nTransfer-Encoding: chunked\r\nExpect: 100-continue\r\n\r\n",
			status: 413, reason: "Payload Too Large",
		},
		{
			name:   "gzip_content_encoding_refused_413",
			req:    "POST /upload HTTP/1.1\r\nHost: api.example\r\nContent-Length: 4096\r\nContent-Encoding: gzip\r\nExpect: 100-continue\r\n\r\n",
			status: 413, reason: "Payload Too Large",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			body := fmt.Sprintf(`{"status":%d}`, tc.status)
			resp := fmt.Sprintf("HTTP/1.1 %d %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
				tc.status, tc.reason, len(body), body)
			mocks := runRecordV2ForExpectTest(t, func(
				sendReq func([]byte, time.Time, time.Time),
				closeReq func(),
				sendResp func([]byte, time.Time, time.Time),
				closeResp func(),
			) {
				sendReq([]byte(tc.req), now, now)
				sendResp([]byte(resp), now.Add(time.Millisecond), now.Add(time.Millisecond))
				closeReq()
				closeResp()
			})
			if len(mocks) != 1 {
				t.Fatalf("got %d mocks, want 1", len(mocks))
			}
			if mocks[0].Spec.HTTPResp.StatusCode != tc.status {
				t.Fatalf("status = %d, want %d", mocks[0].Spec.HTTPResp.StatusCode, tc.status)
			}
			if mocks[0].Spec.Metadata["expect_continue_refused"] != "true" {
				t.Fatalf("Metadata[expect_continue_refused] = %q, want true", mocks[0].Spec.Metadata["expect_continue_refused"])
			}
		})
	}
}

// TestRecordV2_ExpectContinueRefused_KeepAliveReuse verifies that when an
// upstream refuses Expect: 100-continue with 413 without Connection: close and
// the client reuses the connection for GET /next, both mocks are recorded
// cleanly and GET /next is not swallowed as the unsent body of POST /early.
func TestRecordV2_ExpectContinueRefused_KeepAliveReuse(t *testing.T) {
	now := time.Now()
	req1 := []byte("POST /early HTTP/1.1\r\nHost: api.example\r\nContent-Length: 65536\r\nExpect: 100-continue\r\n\r\n")
	resp1 := []byte("HTTP/1.1 413 Payload Too Large\r\nContent-Length: 3\r\n\r\nbig")
	req2 := []byte("GET /next HTTP/1.1\r\nHost: api.example\r\n\r\n")
	resp2 := []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")

	mocks := runRecordV2ForExpectTest(t, func(
		sendReq func([]byte, time.Time, time.Time),
		closeReq func(),
		sendResp func([]byte, time.Time, time.Time),
		closeResp func(),
	) {
		sendReq(req1, now, now)
		sendResp(resp1, now.Add(time.Millisecond), now.Add(time.Millisecond))
		sendReq(req2, now.Add(2*time.Millisecond), now.Add(2*time.Millisecond))
		sendResp(resp2, now.Add(3*time.Millisecond), now.Add(3*time.Millisecond))
		closeReq()
		closeResp()
	})
	if len(mocks) != 2 {
		t.Fatalf("got %d mocks, want 2 (413 + follow-up GET /next)", len(mocks))
	}
	if mocks[0].Spec.HTTPResp.StatusCode != 413 || mocks[0].Spec.Metadata["expect_continue_refused"] != "true" {
		t.Fatalf("mock[0] = status %d meta=%v", mocks[0].Spec.HTTPResp.StatusCode, mocks[0].Spec.Metadata)
	}
	if mocks[1].Spec.HTTPReq.Method != "GET" || !strings.Contains(mocks[1].Spec.HTTPReq.URL, "/next") || mocks[1].Spec.HTTPResp.StatusCode != 200 {
		t.Fatalf("mock[1] = %+v / %+v", mocks[1].Spec.HTTPReq, mocks[1].Spec.HTTPResp)
	}
}

// TestRecordV2_ExpectContinueAccepted_Regression verifies normal 100 Continue
// (including 103 Early Hints before 100 Continue or 413) still records body
// normally and does NOT mark expect_continue_refused on accepted uploads.
func TestRecordV2_ExpectContinueAccepted_Regression(t *testing.T) {
	now := time.Now()
	body := bytes.Repeat([]byte("a"), 1024)
	reqHead := []byte(fmt.Sprintf("POST /cont HTTP/1.1\r\nHost: api.example\r\nContent-Length: %d\r\nExpect: 100-continue\r\n\r\n", len(body)))
	resp100 := []byte("HTTP/1.1 100 Continue\r\n\r\n")
	resp200 := []byte("HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\ndone")

	mocks := runRecordV2ForExpectTest(t, func(
		sendReq func([]byte, time.Time, time.Time),
		closeReq func(),
		sendResp func([]byte, time.Time, time.Time),
		closeResp func(),
	) {
		sendReq(reqHead, now, now)
		sendResp(resp100, now.Add(time.Millisecond), now.Add(time.Millisecond))
		sendReq(body, now.Add(2*time.Millisecond), now.Add(2*time.Millisecond))
		sendResp(resp200, now.Add(3*time.Millisecond), now.Add(3*time.Millisecond))
		closeReq()
		closeResp()
	})
	if len(mocks) != 1 {
		t.Fatalf("got %d mocks, want 1", len(mocks))
	}
	if mocks[0].Spec.HTTPResp.StatusCode != 200 || mocks[0].Spec.HTTPReq.Body != string(body) {
		t.Fatalf("accepted 100-continue mock corrupted: status=%d bodyLen=%d", mocks[0].Spec.HTTPResp.StatusCode, len(mocks[0].Spec.HTTPReq.Body))
	}
	if mocks[0].Spec.Metadata["expect_continue_refused"] != "" {
		t.Fatalf("accepted 100-continue must not set expect_continue_refused: %v", mocks[0].Spec.Metadata)
	}

	t.Run("103_early_hints_before_100_continue", func(t *testing.T) {
		resp103 := []byte("HTTP/1.1 103 Early Hints\r\nLink: </style.css>; rel=preload\r\n\r\n")
		ms := runRecordV2ForExpectTest(t, func(
			sendReq func([]byte, time.Time, time.Time),
			closeReq func(),
			sendResp func([]byte, time.Time, time.Time),
			closeResp func(),
		) {
			sendReq(reqHead, now, now)
			sendResp(resp103, now.Add(time.Millisecond), now.Add(time.Millisecond))
			sendResp(resp100, now.Add(2*time.Millisecond), now.Add(2*time.Millisecond))
			sendReq(body, now.Add(3*time.Millisecond), now.Add(3*time.Millisecond))
			sendResp(resp200, now.Add(4*time.Millisecond), now.Add(4*time.Millisecond))
			closeReq()
			closeResp()
		})
		if len(ms) != 1 || ms[0].Spec.HTTPResp.StatusCode != 200 || ms[0].Spec.HTTPReq.Body != string(body) {
			t.Fatalf("103+100+200 got %d mocks (%+v)", len(ms), ms)
		}
		if ms[0].Spec.Metadata["expect_continue_refused"] != "" {
			t.Fatalf("103+100+200 must not set expect_continue_refused")
		}
	})

	t.Run("103_early_hints_before_413_refusal", func(t *testing.T) {
		resp103 := []byte("HTTP/1.1 103 Early Hints\r\nLink: </hint>; rel=preload\r\n\r\n")
		resp413 := []byte("HTTP/1.1 413 Payload Too Large\r\nConnection: close\r\nContent-Length: 9\r\n\r\ntoo-large")
		ms := runRecordV2ForExpectTest(t, func(
			sendReq func([]byte, time.Time, time.Time),
			closeReq func(),
			sendResp func([]byte, time.Time, time.Time),
			closeResp func(),
		) {
			sendReq(reqHead, now, now)
			sendResp(resp103, now.Add(time.Millisecond), now.Add(time.Millisecond))
			sendResp(resp413, now.Add(2*time.Millisecond), now.Add(2*time.Millisecond))
			closeResp()
			closeReq()
		})
		if len(ms) != 1 || ms[0].Spec.HTTPResp.StatusCode != 413 || ms[0].Spec.HTTPResp.Body != "too-large" {
			t.Fatalf("103+413 got %d mocks (%+v)", len(ms), ms)
		}
		if ms[0].Spec.Metadata[models.MetadataExpectContinueRefused] != "true" {
			t.Fatalf("103+413 missing expect_continue_refused=true: %v", ms[0].Spec.Metadata)
		}
	})
}

// TestEncodeHTTP_ExpectContinueRefused413 verifies the legacy encodeHTTP path
// relays a multi-chunk 413 response completely and records the mock.
func TestEncodeHTTP_ExpectContinueRefused413(t *testing.T) {
	reqHead := "POST /early?i=7 HTTP/1.1\r\nHost: up\r\nContent-Length: 65536\r\nExpect: 100-continue\r\n\r\n"
	body := `{"early":"7"}`
	app, done, mocks := encodeHarness(t, reqHead, func(up net.Conn) {
		defer func() { _ = up.Close() }()
		_ = readUntil(up, "\r\n\r\n", 2*time.Second)
		_, _ = fmt.Fprintf(up, "HTTP/1.1 413 Payload Too Large\r\nContent-Type: application/json\r\nConnection: close\r\nContent-Length: %d\r\n\r\n", len(body))
		time.Sleep(10 * time.Millisecond)
		_, _ = up.Write([]byte(body))
	})
	defer func() { _ = app.Close() }()

	_ = app.SetReadDeadline(time.Now().Add(2 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(app), &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatalf("client ReadResponse failed: %v", err)
	}
	gotBody, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != 413 || string(gotBody) != body {
		t.Fatalf("client got status=%d body=%q err=%v, want 413 %q", resp.StatusCode, string(gotBody), err, body)
	}
	_ = app.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("encodeHTTP did not return")
	}
	select {
	case m := <-mocks:
		if m.Spec.HTTPResp.StatusCode != 413 || m.Spec.HTTPResp.Body != body {
			t.Fatalf("recorded mock mismatch: %+v", m.Spec.HTTPResp)
		}
		if m.Spec.Metadata["expect_continue_refused"] != "true" {
			t.Fatalf("Metadata[expect_continue_refused] = %q, want true", m.Spec.Metadata["expect_continue_refused"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected encodeHTTP to record refused 413 mock, got none")
	}
}

type poisonBodyReader struct {
	reads atomic.Int64
}

func (p *poisonBodyReader) Read(_ []byte) (int, error) {
	p.reads.Add(1)
	return 0, errors.New("upload body must NOT be read when 100-continue is refused with 413")
}

func newRefused413Mock(name, rawURL string, cl int, body string, connClose bool) *models.Mock {
	respHdr := map[string]string{
		"Content-Type":   "application/json",
		"Content-Length": fmt.Sprintf("%d", len(body)),
	}
	if connClose {
		respHdr["Connection"] = "close"
	}
	reqHdr := map[string]string{
		"Host":            "127.0.0.1:9101",
		"Expect":          "100-continue",
		"User-Agent":      "Go-http-client/1.1",
		"Accept-Encoding": "gzip",
	}
	if cl > 0 {
		reqHdr["Content-Length"] = fmt.Sprintf("%d", cl)
	}
	urlParams := map[string]string{}
	if parsed, err := url.Parse(rawURL); err == nil {
		for k, vs := range parsed.Query() {
			if len(vs) > 0 {
				urlParams[k] = vs[0]
			}
		}
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                    "Http",
				"expect_continue_refused": "true",
			},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method(http.MethodPost),
				ProtoMajor: 1, ProtoMinor: 1,
				URL:       rawURL,
				URLParams: urlParams,
				Header:    reqHdr,
				Body:      "",
			},
			HTTPResp: &models.HTTPResp{
				StatusCode:    413,
				StatusMessage: "Payload Too Large",
				ProtoMajor:    1, ProtoMinor: 1,
				Header: respHdr,
				Body:   body,
			},
		},
	}
}

func runDecodeHTTPClientServer(t *testing.T, db integrations.MockMemDb, opts models.OutgoingOptions) (*http.Client, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &HTTP{Logger: zaptest.NewLogger(t)}
	var wg sync.WaitGroup
	var connMu sync.Mutex
	var conns []net.Conn
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			connMu.Lock()
			conns = append(conns, c)
			connMu.Unlock()
			wg.Add(1)
			go func(conn net.Conn) {
				defer wg.Done()
				defer func() { _ = conn.Close() }()
				buf := make([]byte, 4096)
				n, err := conn.Read(buf)
				if err != nil || n == 0 {
					return
				}
				_ = h.decodeHTTP(ctx, buf[:n], conn, &models.ConditionalDstCfg{Addr: "127.0.0.1:9101"}, db, opts)
			}(c)
		}
	}()
	addr := ln.Addr().String()
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
		ExpectContinueTimeout: 2 * time.Second,
	}
	cli := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	cleanup := func() {
		tr.CloseIdleConnections()
		cancel()
		_ = ln.Close()
		connMu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		connMu.Unlock()
		wg.Wait()
	}
	t.Cleanup(cleanup)
	return cli, addr
}

// TestDecodeHTTP_ExpectContinueRefused413_EndToEnd drives a real Go
// net/http.Client with Expect: 100-continue and a poison body reader that fails
// if Read() is ever called, plus httptrace.Got100Continue asserting 100 Continue
// is NEVER written before serving the recorded 413 mock.
func TestDecodeHTTP_ExpectContinueRefused413_EndToEnd(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			m := newRefused413Mock("mock-413-169", "http://127.0.0.1:9101/early?i=169", 65536, `{"early":"169"}`, true)
			db := &mockMemDb{mocks: []*models.Mock{m}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
			cli, _ := runDecodeHTTPClientServer(t, db, models.OutgoingOptions{})

			poison := &poisonBodyReader{}
			var got100 atomic.Bool
			trace := &httptrace.ClientTrace{
				Got100Continue: func() { got100.Store(true) },
			}
			req, err := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace), http.MethodPost, "http://127.0.0.1:9101/early?i=169", poison)
			if err != nil {
				t.Fatal(err)
			}
			req.ContentLength = 65536
			req.Header.Set("Expect", "100-continue")

			resp, err := cli.Do(req)
			if err != nil {
				t.Fatalf("cli.Do failed: %v", err)
			}
			gotBody, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()

			if got100.Load() {
				t.Fatal("replay proxy sent 100 Continue before serving a recorded 413 refusal")
			}
			if poison.reads.Load() != 0 {
				t.Fatalf("poison body reader was read %d times (upload should never have been sent)", poison.reads.Load())
			}
			if resp.StatusCode != 413 || string(gotBody) != `{"early":"169"}` {
				t.Fatalf("got status=%d body=%q, want 413 %q", resp.StatusCode, string(gotBody), `{"early":"169"}`)
			}
		})
	}
}

// TestDecodeHTTP_ExpectContinueMixedAcceptedAndRefusedSamePath pins that on
// one URL with both a small accepted upload (Content-Length: 16 -> 200) and a
// large refused upload (Content-Length: 65536 -> 413), the small request still
// receives 100 Continue and 200 while the large request receives 413 without
// 100 Continue.
func TestDecodeHTTP_ExpectContinueMixedAcceptedAndRefusedSamePath(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	accepted := &models.Mock{
		Version: models.GetVersion(),
		Name:    "mock-small-200",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "Http"},
			HTTPReq: &models.HTTPReq{
				Method: models.Method(http.MethodPost), ProtoMajor: 1, ProtoMinor: 1,
				URL:    "http://127.0.0.1:9101/upload",
				Header: map[string]string{"Host": "127.0.0.1:9101", "Expect": "100-continue", "Content-Length": "16"},
				Body:   "small-valid-body",
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200, StatusMessage: "OK", ProtoMajor: 1, ProtoMinor: 1,
				Header: map[string]string{"Content-Length": "2"},
				Body:   "ok",
			},
		},
	}
	refused := newRefused413Mock("mock-big-413", "http://127.0.0.1:9101/upload", 65536, `{"early":"big"}`, true)
	db := &mockMemDb{mocks: []*models.Mock{refused, accepted}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
	cli, _ := runDecodeHTTPClientServer(t, db, models.OutgoingOptions{})

	// 1. Small upload (16 bytes) must NOT match refused 65536 mock; must get 100 Continue + 200.
	var smallGot100 atomic.Bool
	reqSmall, _ := http.NewRequestWithContext(
		httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{Got100Continue: func() { smallGot100.Store(true) }}),
		http.MethodPost, "http://127.0.0.1:9101/upload", strings.NewReader("small-valid-body"),
	)
	reqSmall.ContentLength = 16
	reqSmall.Header.Set("Expect", "100-continue")
	respSmall, err := cli.Do(reqSmall)
	if err != nil {
		t.Fatalf("small upload failed: %v", err)
	}
	smallBody, _ := io.ReadAll(respSmall.Body)
	_ = respSmall.Body.Close()
	if !smallGot100.Load() || respSmall.StatusCode != 200 || string(smallBody) != "ok" {
		t.Fatalf("small upload got 100=%v status=%d body=%q, want 100=true status=200 body=ok", smallGot100.Load(), respSmall.StatusCode, string(smallBody))
	}

	// 2. Large upload (65536 bytes) must get 413 without 100 Continue.
	poison := &poisonBodyReader{}
	var bigGot100 atomic.Bool
	reqBig, _ := http.NewRequestWithContext(
		httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{Got100Continue: func() { bigGot100.Store(true) }}),
		http.MethodPost, "http://127.0.0.1:9101/upload", poison,
	)
	reqBig.ContentLength = 65536
	reqBig.Header.Set("Expect", "100-continue")
	respBig, err := cli.Do(reqBig)
	if err != nil {
		t.Fatalf("big upload failed: %v", err)
	}
	bigBody, _ := io.ReadAll(respBig.Body)
	_ = respBig.Body.Close()
	if bigGot100.Load() || poison.reads.Load() != 0 || respBig.StatusCode != 413 || string(bigBody) != `{"early":"big"}` {
		t.Fatalf("big upload got 100=%v reads=%d status=%d body=%q", bigGot100.Load(), poison.reads.Load(), respBig.StatusCode, string(bigBody))
	}
}

// TestDecodeHTTP_ExpectContinueRefused_KeepAliveVsClose pins that a refused
// 413 with Connection: close closes the connection cleanly (does not hang),
// while a refused 413 without Connection: close keeps the connection alive so
// a subsequent GET on the same TCP socket succeeds.
func TestDecodeHTTP_ExpectContinueRefused_KeepAliveVsClose(t *testing.T) {
	t.Setenv(provenswitch.Env, "")

	t.Run("keep-alive stays open for next GET", func(t *testing.T) {
		refused := newRefused413Mock("mock-413-ka", "http://127.0.0.1:9101/early", 65536, `{"early":"ka"}`, false)
		get200 := &models.Mock{
			Version: models.GetVersion(),
			Name:    "mock-get-ok",
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "Http"},
				HTTPReq: &models.HTTPReq{
					Method: models.Method(http.MethodGet), ProtoMajor: 1, ProtoMinor: 1,
					URL:    "http://127.0.0.1:9101/after",
					Header: map[string]string{"Host": "127.0.0.1:9101"},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200, StatusMessage: "OK", ProtoMajor: 1, ProtoMinor: 1,
					Header: map[string]string{"Content-Length": "5"},
					Body:   "after",
				},
			},
		}
		db := &mockMemDb{mocks: []*models.Mock{refused, get200}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
		_, addr := runDecodeHTTPClientServer(t, db, models.OutgoingOptions{})

		conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial failed: %v", err)
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

		// Send POST headers only (Expect: 100-continue, Content-Length: 65536) — no body!
		_, _ = conn.Write([]byte("POST /early HTTP/1.1\r\nHost: 127.0.0.1:9101\r\nExpect: 100-continue\r\nContent-Length: 65536\r\nUser-Agent: Go-http-client/1.1\r\nAccept-Encoding: gzip\r\n\r\n"))
		br := bufio.NewReader(conn)
		resp1, err := http.ReadResponse(br, &http.Request{Method: http.MethodPost})
		if err != nil {
			t.Fatalf("read 413 resp failed: %v", err)
		}
		b1, _ := io.ReadAll(resp1.Body)
		_ = resp1.Body.Close()
		if resp1.StatusCode != 413 || string(b1) != `{"early":"ka"}` {
			t.Fatalf("first resp = %d %q, want 413", resp1.StatusCode, string(b1))
		}

		// Reuse SAME TCP connection for GET /after.
		_, _ = conn.Write([]byte("GET /after HTTP/1.1\r\nHost: 127.0.0.1:9101\r\n\r\n"))
		resp2, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
		if err != nil {
			t.Fatalf("read second resp on same keep-alive conn failed: %v", err)
		}
		b2, _ := io.ReadAll(resp2.Body)
		_ = resp2.Body.Close()
		if resp2.StatusCode != 200 || string(b2) != "after" {
			t.Fatalf("second resp = %d %q, want 200 after", resp2.StatusCode, string(b2))
		}
	})

	t.Run("connection close closes socket after 413", func(t *testing.T) {
		refused := newRefused413Mock("mock-413-close", "http://127.0.0.1:9101/early", 65536, `{"early":"close"}`, true)
		db := &mockMemDb{mocks: []*models.Mock{refused}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
		_, addr := runDecodeHTTPClientServer(t, db, models.OutgoingOptions{})

		conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial failed: %v", err)
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

		_, _ = conn.Write([]byte("POST /early HTTP/1.1\r\nHost: 127.0.0.1:9101\r\nExpect: 100-continue\r\nContent-Length: 65536\r\nUser-Agent: Go-http-client/1.1\r\nAccept-Encoding: gzip\r\n\r\n"))
		br := bufio.NewReader(conn)
		resp1, err := http.ReadResponse(br, &http.Request{Method: http.MethodPost})
		if err != nil {
			t.Fatalf("read 413 resp failed: %v", err)
		}
		b1, _ := io.ReadAll(resp1.Body)
		_ = resp1.Body.Close()
		if resp1.StatusCode != 413 || string(b1) != `{"early":"close"}` {
			t.Fatalf("resp = %d %q, want 413", resp1.StatusCode, string(b1))
		}
		// Server must close the connection cleanly (EOF on next read).
		var probe [1]byte
		n, rerr := br.Read(probe[:])
		if n != 0 || !errors.Is(rerr, io.EOF) {
			t.Fatalf("expected EOF after Connection: close 413, got n=%d err=%v", n, rerr)
		}
	})
}

// TestDecodeHTTP_ExpectContinueRefused_Chunked pins that a chunked
// Expect: 100-continue request (Transfer-Encoding: chunked, no Content-Length)
// refused with 413 replays without sending 100 Continue and without reading
// any chunked body.
func TestDecodeHTTP_ExpectContinueRefused_Chunked(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    "mock-chunked-413",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                    "Http",
				"expect_continue_refused": "true",
			},
			HTTPReq: &models.HTTPReq{
				Method: models.Method(http.MethodPost), ProtoMajor: 1, ProtoMinor: 1,
				URL: "http://127.0.0.1:9101/stream",
				Header: map[string]string{
					"Host":              "127.0.0.1:9101",
					"Expect":            "100-continue",
					"Transfer-Encoding": "chunked",
					"User-Agent":        "Go-http-client/1.1",
					"Accept-Encoding":   "gzip",
				},
				Body: "",
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 413, StatusMessage: "Payload Too Large", ProtoMajor: 1, ProtoMinor: 1,
				Header: map[string]string{"Content-Type": "application/json", "Connection": "close", "Content-Length": "18"},
				Body:   `{"early":"stream"}`,
			},
		},
	}
	db := &mockMemDb{mocks: []*models.Mock{m}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
	cli, _ := runDecodeHTTPClientServer(t, db, models.OutgoingOptions{})

	poison := &poisonBodyReader{}
	var got100 atomic.Bool
	req, _ := http.NewRequestWithContext(
		httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{Got100Continue: func() { got100.Store(true) }}),
		http.MethodPost, "http://127.0.0.1:9101/stream", poison,
	)
	req.ContentLength = -1 // forces Transfer-Encoding: chunked
	req.Header.Set("Expect", "100-continue")

	resp, err := cli.Do(req)
	if err != nil {
		t.Fatalf("chunked refused Do() failed: %v", err)
	}
	gotBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if got100.Load() || poison.reads.Load() != 0 || resp.StatusCode != 413 || string(gotBody) != `{"early":"stream"}` {
		t.Fatalf("chunked refused got 100=%v reads=%d status=%d body=%q", got100.Load(), poison.reads.Load(), resp.StatusCode, string(gotBody))
	}
}

// TestRecordAndReplay_ExpectContinueRefused_RoundTrip records refused
// Expect: 100-continue exchanges (Content-Length 413, chunked 413, and
// Content-Encoding: gzip 413) through recordV2 and replays the exact emitted
// mocks through decodeHTTP in both default and KEPLOY_PROVEN=1 modes.
func TestRecordAndReplay_ExpectContinueRefused_RoundTrip(t *testing.T) {
	cases := []struct {
		name            string
		path            string
		reqHead         string
		respBody        string
		contentLength   int64
		contentEncoding string
	}{
		{
			name:          "content_length_413",
			path:          "/early?i=169",
			reqHead:       "POST /early?i=169 HTTP/1.1\r\nHost: 127.0.0.1:9101\r\nUser-Agent: Go-http-client/1.1\r\nContent-Length: 65536\r\nExpect: 100-continue\r\nAccept-Encoding: gzip\r\n\r\n",
			respBody:      `{"early":"169"}`,
			contentLength: 65536,
		},
		{
			name:          "chunked_413",
			path:          "/stream?i=42",
			reqHead:       "POST /stream?i=42 HTTP/1.1\r\nHost: 127.0.0.1:9101\r\nUser-Agent: Go-http-client/1.1\r\nTransfer-Encoding: chunked\r\nExpect: 100-continue\r\nAccept-Encoding: gzip\r\n\r\n",
			respBody:      `{"early":"chunked"}`,
			contentLength: -1,
		},
		{
			name:            "gzip_413",
			path:            "/gz?i=7",
			reqHead:         "POST /gz?i=7 HTTP/1.1\r\nHost: 127.0.0.1:9101\r\nUser-Agent: Go-http-client/1.1\r\nContent-Length: 65536\r\nContent-Encoding: gzip\r\nExpect: 100-continue\r\nAccept-Encoding: gzip\r\n\r\n",
			respBody:        `{"early":"gz"}`,
			contentLength:   65536,
			contentEncoding: "gzip",
		},
	}

	for _, tc := range cases {
		for _, proven := range []string{"", "1"} {
			t.Run(tc.name+"/KEPLOY_PROVEN="+proven, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				now := time.Now()
				respWire := fmt.Sprintf("HTTP/1.1 413 Payload Too Large\r\nContent-Type: application/json\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s", len(tc.respBody), tc.respBody)
				recorded := runRecordV2ForExpectTest(t, func(
					sendReq func([]byte, time.Time, time.Time),
					closeReq func(),
					sendResp func([]byte, time.Time, time.Time),
					closeResp func(),
				) {
					sendReq([]byte(tc.reqHead), now, now)
					sendResp([]byte(respWire), now.Add(time.Millisecond), now.Add(time.Millisecond))
					closeResp()
					closeReq()
				})
				if len(recorded) != 1 {
					t.Fatalf("recordV2 produced %d mocks, want 1", len(recorded))
				}
				if recorded[0].Spec.Metadata[models.MetadataExpectContinueRefused] != "true" {
					t.Fatalf("recorded metadata missing %s=true: %v", models.MetadataExpectContinueRefused, recorded[0].Spec.Metadata)
				}

				db := &mockMemDb{mocks: recorded, updateUnFilteredReturn: true, deleteFilteredReturn: true}
				cli, _ := runDecodeHTTPClientServer(t, db, models.OutgoingOptions{})

				poison := &poisonBodyReader{}
				var got100 atomic.Bool
				req, err := http.NewRequestWithContext(
					httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{Got100Continue: func() { got100.Store(true) }}),
					http.MethodPost, "http://127.0.0.1:9101"+tc.path, poison,
				)
				if err != nil {
					t.Fatalf("NewRequest: %v", err)
				}
				req.ContentLength = tc.contentLength
				req.Header.Set("Expect", "100-continue")
				if tc.contentEncoding != "" {
					req.Header.Set("Content-Encoding", tc.contentEncoding)
				}

				resp, err := cli.Do(req)
				if err != nil {
					t.Fatalf("replay cli.Do failed: %v", err)
				}
				body, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()

				if resp.StatusCode != 413 || string(body) != tc.respBody {
					t.Fatalf("replay got status=%d body=%q (got100=%v reads=%d), want 413 %q", resp.StatusCode, string(body), got100.Load(), poison.reads.Load(), tc.respBody)
				}
				if got100.Load() {
					t.Fatal("replay wrote 100 Continue on recorded 413 refusal")
				}
				if poison.reads.Load() != 0 {
					t.Fatalf("upload body was read %d times on recorded 413 refusal (status=%d body=%q)", poison.reads.Load(), resp.StatusCode, string(body))
				}
			})
		}
	}

	t.Run("keyed_index_fast_path_and_learn_mode", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		refused := newRefused413Mock("mock-keyed-413", "http://127.0.0.1:9101/early?i=169", 65536, `{"early":"keyed"}`, true)
		accepted := &models.Mock{
			Version: models.GetVersion(),
			Name:    "mock-keyed-200",
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "Http"},
				HTTPReq: &models.HTTPReq{
					Method: models.Method(http.MethodPost), ProtoMajor: 1, ProtoMinor: 1,
					URL:    "http://127.0.0.1:9101/early?i=169",
					Header: map[string]string{"Host": "127.0.0.1:9101"},
					Body:   "",
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "ok"},
			},
		}
		// Cursor grouping must keep refused and empty-body accepted mocks separate.
		refused.TestModeInfo.Consume = models.ConsumeCursorSaturate
		accepted.TestModeInfo.Consume = models.ConsumeCursorSaturate
		if sameCursorRequest(refused, accepted) {
			t.Fatal("sameCursorRequest must not group a refused 100-continue mock with a normal empty-body mock")
		}
		// O(1) keyed index presence check on a keyed store (PerTestKeyRanger + SessionKeyReader)
		// with zero whole-store reads.
		keyedEmpty := keyedDB(accepted)
		h := &HTTP{Logger: zaptest.NewLogger(t)}
		if h.hasExpectContinueRefusedHTTPMocks(keyedEmpty) {
			t.Fatal("keyed store with only normal mocks reported refused mocks present")
		}
		if keyedEmpty.keyedReads == 0 || keyedEmpty.wholeReads != 0 {
			t.Fatalf("expected O(1) keyed read with 0 whole reads, got keyed=%d whole=%d", keyedEmpty.keyedReads, keyedEmpty.wholeReads)
		}
		keyedWithRefused := keyedDB(refused, accepted)
		if !h.hasExpectContinueRefusedHTTPMocks(keyedWithRefused) {
			t.Fatal("keyed store with refused mock failed to report refused mock via expectContinueRefusedIndex")
		}
		if keyedWithRefused.keyedReads == 0 || keyedWithRefused.wholeReads != 0 {
			t.Fatalf("expected O(1) keyed read with 0 whole reads, got keyed=%d whole=%d", keyedWithRefused.keyedReads, keyedWithRefused.wholeReads)
		}
		// Replay under KEPLOY_PROVEN=1 + opts.Learn=true still serves the refused 413 without 100 Continue.
		db := &mockMemDb{mocks: []*models.Mock{refused}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
		cli, _ := runDecodeHTTPClientServer(t, db, models.OutgoingOptions{Learn: true})
		poison := &poisonBodyReader{}
		var got100 atomic.Bool
		req, _ := http.NewRequestWithContext(
			httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{Got100Continue: func() { got100.Store(true) }}),
			http.MethodPost, "http://127.0.0.1:9101/early?i=169", poison,
		)
		req.ContentLength = 65536
		req.Header.Set("Expect", "100-continue")
		resp, err := cli.Do(req)
		if err != nil {
			t.Fatalf("Learn=true cli.Do failed: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if got100.Load() || poison.reads.Load() != 0 || resp.StatusCode != 413 || string(b) != `{"early":"keyed"}` {
			t.Fatalf("Learn=true got 100=%v reads=%d status=%d body=%q", got100.Load(), poison.reads.Load(), resp.StatusCode, string(b))
		}
	})
}
