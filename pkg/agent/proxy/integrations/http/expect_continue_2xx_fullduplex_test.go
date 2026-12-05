package http

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	pUtil "go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap/zaptest"
	"golang.org/x/sync/errgroup"
)

type exactExpectMockDb struct {
	*mockMemDb
}

func (*exactExpectMockDb) ExactServing() bool { return true }

type h1ServerSideTapConn struct {
	net.Conn
	mu       sync.Mutex
	closed   bool
	seq      uint32
	clientCh chan<- fakeconn.Chunk
	destCh   chan<- fakeconn.Chunk
}

func (c *h1ServerSideTapConn) emit(dir fakeconn.Direction, ch chan<- fakeconn.Chunk, data []byte) {
	cp := make([]byte, len(data))
	copy(cp, data)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	now := time.Now()
	c.seq++
	seq := c.seq
	ch <- fakeconn.Chunk{
		Dir:       dir,
		Bytes:     cp,
		ReadAt:    now,
		WrittenAt: now,
		ConnSeq:   seq,
	}
}

func (c *h1ServerSideTapConn) closeChannels(clientCh, destCh chan fakeconn.Chunk) {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	close(clientCh)
	close(destCh)
}

func (c *h1ServerSideTapConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.emit(fakeconn.FromClient, c.clientCh, p[:n])
	}
	return n, err
}

func (c *h1ServerSideTapConn) Write(p []byte) (int, error) {
	if len(p) > 0 {
		c.emit(fakeconn.FromDest, c.destCh, p)
	}
	return c.Conn.Write(p)
}

func replayH1ViaDecodeHTTP(t *testing.T, db integrations.MockMemDb, cl int64, body []byte) (status int, respBody string, got100 bool) {
	t.Helper()
	clientConn, proxyConn := net.Pipe()
	h := &HTTP{Logger: zaptest.NewLogger(t)}
	done := make(chan error, 1)
	go func() {
		defer func() { _ = proxyConn.Close() }()
		buf := make([]byte, 4096)
		n, err := proxyConn.Read(buf)
		if err != nil && n == 0 {
			done <- err
			return
		}
		done <- h.decodeHTTP(context.Background(), buf[:n], proxyConn, nil, db, models.OutgoingOptions{})
	}()

	tr := &http.Transport{
		DisableKeepAlives:     true,
		ExpectContinueTimeout: 200 * time.Millisecond,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
	}
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	var got100Flag atomic.Bool
	var r io.Reader = bytes.NewReader(body)
	if cl < 0 {
		r = struct{ io.Reader }{bytes.NewReader(body)}
	}
	req, err := http.NewRequestWithContext(
		httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
			Got100Continue: func() { got100Flag.Store(true) },
		}),
		http.MethodPost, "http://upload.example.com:8080/v1/upload", r,
	)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.ContentLength = cl
	req.Header.Set("Expect", "100-continue")
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("replay client.Do: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	tr.CloseIdleConnections()
	_ = clientConn.Close()
	<-done
	return resp.StatusCode, string(b), got100Flag.Load()
}

type oneShotListener struct {
	once sync.Once
	conn net.Conn
	addr net.Addr
}

func (l *oneShotListener) Accept() (net.Conn, error) {
	var c net.Conn
	l.once.Do(func() { c = l.conn })
	if c == nil {
		return nil, net.ErrClosed
	}
	return c, nil
}
func (l *oneShotListener) Close() error   { return nil }
func (l *oneShotListener) Addr() net.Addr { return l.addr }

// TestRecordAndReplay_HTTP1_ExpectContinue_Live2xxFullDuplex exercises:
//  1. A real full-duplex HTTP/1.1 TCP server writing 200 OK headers without
//     100 Continue before reading the request body, driven by a client that
//     waits on Expect: 100-continue and then sends its body (CL and chunked):
//     must record an ordinary mock with the full request body and reject a
//     different body under exact serving (502).
//  2. A real Go http.Client whose HTTP/1.1 transport aborts sending its body
//     upon receiving an early 200 OK without 100 Continue (answer-before-body):
//     because the 200 response completes before any client body byte arrives,
//     it is recorded as expect_continue_refused and replays cleanly without
//     hanging on a body read.
func TestRecordAndReplay_HTTP1_ExpectContinue_Live2xxFullDuplex(t *testing.T) {
	bodyA := []byte("payload-A-0123456789")
	bodyB := []byte("payload-B-9876543210")

	for _, chunked := range []bool{false, true} {
		mode := "cl"
		clVal := int64(len(bodyA))
		if chunked {
			mode = "chunked"
			clVal = -1
		}
		t.Run("fullduplex_200_headers_first_"+mode, func(t *testing.T) {
			clientCh := make(chan fakeconn.Chunk, 64)
			destCh := make(chan fakeconn.Chunk, 64)
			clientStream := fakeconn.New(clientCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 54321}, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080})
			destStream := fakeconn.New(destCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 54321})
			mocksCh := make(chan *models.Mock, 8)
			sess := &supervisor.Session{
				ClientStream: clientStream,
				DestStream:   destStream,
				Mocks:        mocksCh,
				Logger:       zaptest.NewLogger(t),
				ClientConnID: "h1-fullduplex-" + mode,
			}
			h := &HTTP{Logger: zaptest.NewLogger(t)}
			recDone := make(chan error, 1)
			go func() {
				recDone <- h.recordV2(context.Background(), sess)
			}()

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("net.Listen: %v", err)
			}
			t.Cleanup(func() { _ = ln.Close() })

			var tap *h1ServerSideTapConn
			var tapMu sync.Mutex
			var srvWG sync.WaitGroup
			srvWG.Add(1)
			go func() {
				defer srvWG.Done()
				conn, aerr := ln.Accept()
				if aerr != nil {
					return
				}
				tapped := &h1ServerSideTapConn{
					Conn:     conn,
					clientCh: clientCh,
					destCh:   destCh,
				}
				tapMu.Lock()
				tap = tapped
				tapMu.Unlock()
				defer func() { _ = tapped.Close() }()
				br := bufio.NewReader(tapped)
				req, rerr := http.ReadRequest(br)
				if rerr != nil {
					return
				}
				// Full-duplex HTTP/1.1 server: writes 200 OK headers without
				// 100 Continue, then reads the entire request body and writes
				// the chunked response body.
				_, _ = io.WriteString(tapped, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n")
				b, _ := io.ReadAll(req.Body)
				_ = req.Body.Close()
				echo := "echo:" + string(b)
				_, _ = fmt.Fprintf(tapped, "%x\r\n%s\r\n0\r\n\r\n", len(echo), echo)
			}()

			c, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
			if err != nil {
				t.Fatalf("net.Dial: %v", err)
			}
			var hdr bytes.Buffer
			hdr.WriteString("POST /v1/upload HTTP/1.1\r\n")
			hdr.WriteString("Host: upload.example.com:8080\r\n")
			hdr.WriteString("Expect: 100-continue\r\n")
			hdr.WriteString("Content-Type: application/octet-stream\r\n")
			hdr.WriteString("User-Agent: Go-http-client/1.1\r\n")
			hdr.WriteString("Accept-Encoding: gzip\r\n")
			if chunked {
				hdr.WriteString("Transfer-Encoding: chunked\r\n")
			} else {
				fmt.Fprintf(&hdr, "Content-Length: %d\r\n", len(bodyA))
			}
			hdr.WriteString("Connection: close\r\n\r\n")
			if _, err := c.Write(hdr.Bytes()); err != nil {
				t.Fatalf("write headers: %v", err)
			}

			// Wait for server's flushed 200 OK headers before sending body
			// (mirrors curl / full-duplex client sending body after Expect wait).
			br := bufio.NewReader(c)
			statusLine, err := br.ReadString('\n')
			if err != nil || !strings.Contains(statusLine, "200 OK") {
				t.Fatalf("want 200 OK status line, got %q err=%v", statusLine, err)
			}
			for {
				line, lerr := br.ReadString('\n')
				if lerr != nil {
					t.Fatalf("read 200 headers: %v", lerr)
				}
				if line == "\r\n" {
					break
				}
			}
			if chunked {
				if _, err := fmt.Fprintf(c, "%x\r\n%s\r\n0\r\n\r\n", len(bodyA), bodyA); err != nil {
					t.Fatalf("write chunked body: %v", err)
				}
			} else {
				if _, err := c.Write(bodyA); err != nil {
					t.Fatalf("write CL body: %v", err)
				}
			}
			rest, _ := io.ReadAll(br)
			_ = c.Close()
			srvWG.Wait()
			tapMu.Lock()
			tapped := tap
			tapMu.Unlock()
			tapped.closeChannels(clientCh, destCh)
			if err := <-recDone; err != nil {
				t.Fatalf("recordV2: %v", err)
			}
			close(mocksCh)
			var got []*models.Mock
			for m := range mocksCh {
				got = append(got, m)
			}
			if len(got) != 1 || !strings.Contains(string(rest), "echo:"+string(bodyA)) {
				t.Fatalf("want 1 mock with echo:%s; got mocks=%d wire=%q", bodyA, len(got), string(rest))
			}
			if got[0].Spec.Metadata[models.MetadataExpectContinueRefused] == "true" {
				t.Fatalf("full-duplex 200 upload must NOT be stamped expect_continue_refused")
			}
			if got[0].Spec.HTTPReq.Body != string(bodyA) {
				t.Fatalf("recorded req body = %q, want %q", got[0].Spec.HTTPReq.Body, string(bodyA))
			}
			if got[0].Spec.HTTPResp.StatusCode != http.StatusOK || got[0].Spec.HTTPResp.Body != "echo:"+string(bodyA) {
				t.Fatalf("recorded resp = %d %q, want 200 echo:%s", got[0].Spec.HTTPResp.StatusCode, got[0].Spec.HTTPResp.Body, bodyA)
			}

			// Replay verification:
			//  - Same body -> 200 echo:payloadA (both default and proven modes).
			//  - Disambiguation with two recorded mocks (bodyA vs bodyB):
			//    sending bodyB serves echo:bodyB (impossible if body was dropped).
			//  - Under exact serving (KEPLOY_PROVEN=1): different body -> 502.
			dbSame := &exactExpectMockDb{mockMemDb: &mockMemDb{
				mocks:                  []*models.Mock{got[0].DeepCopy()},
				updateUnFilteredReturn: true,
				deleteFilteredReturn:   true,
			}}
			sSame, bSame, _ := replayH1ViaDecodeHTTP(t, dbSame, clVal, bodyA)
			if sSame != http.StatusOK || bSame != "echo:"+string(bodyA) {
				t.Fatalf("replay same body: got %d %q, want 200 echo:%s", sSame, bSame, bodyA)
			}
			mockB := got[0].DeepCopy()
			mockB.Name = "mock-body-B"
			mockB.Spec.HTTPReq.Body = string(bodyB)
			mockB.Spec.HTTPResp.Body = "echo:" + string(bodyB)
			dbPair := &exactExpectMockDb{mockMemDb: &mockMemDb{
				mocks:                  []*models.Mock{got[0].DeepCopy(), mockB},
				updateUnFilteredReturn: true,
				deleteFilteredReturn:   true,
			}}
			sPairB, bPairB, _ := replayH1ViaDecodeHTTP(t, dbPair, clVal, bodyB)
			if sPairB != http.StatusOK || bPairB != "echo:"+string(bodyB) {
				t.Fatalf("replay pair bodyB: got %d %q, want 200 echo:%s", sPairB, bPairB, bodyB)
			}
			t.Run("exact_proven_rejects_different_body", func(t *testing.T) {
				t.Setenv(provenswitch.Env, "1")
				if !provenswitch.On() {
					t.Fatal("expected provenswitch.On() == true")
				}
				dbDiff := &exactExpectMockDb{mockMemDb: &mockMemDb{
					mocks:                  []*models.Mock{got[0].DeepCopy()},
					updateUnFilteredReturn: true,
					deleteFilteredReturn:   true,
				}}
				sDiff, bDiff, _ := replayH1ViaDecodeHTTP(t, dbDiff, clVal, bodyB)
				if sDiff == http.StatusOK {
					t.Fatalf("exact replay different body (%q) wrongly served recorded 200 %q; want 502 mismatch", bodyB, bDiff)
				}
			})
		})
	}

	t.Run("go_http1_client_aborts_body_on_early_200_answer_before_body", func(t *testing.T) {
		clientCh := make(chan fakeconn.Chunk, 64)
		destCh := make(chan fakeconn.Chunk, 64)
		clientStream := fakeconn.New(clientCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 54325}, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080})
		destStream := fakeconn.New(destCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 54325})
		mocksCh := make(chan *models.Mock, 8)
		sess := &supervisor.Session{
			ClientStream: clientStream,
			DestStream:   destStream,
			Mocks:        mocksCh,
			Logger:       zaptest.NewLogger(t),
			ClientConnID: "h1-go-early-200",
		}
		h := &HTTP{Logger: zaptest.NewLogger(t)}
		recDone := make(chan error, 1)
		go func() {
			recDone <- h.recordV2(context.Background(), sess)
		}()

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		var tap *h1ServerSideTapConn
		var tapMu sync.Mutex
		srv := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("early-ok"))
			}),
		}
		var srvWG sync.WaitGroup
		srvWG.Add(1)
		go func() {
			defer srvWG.Done()
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			tapped := &h1ServerSideTapConn{Conn: conn, clientCh: clientCh, destCh: destCh}
			tapMu.Lock()
			tap = tapped
			tapMu.Unlock()
			_ = srv.Serve(&oneShotListener{conn: tapped, addr: ln.Addr()})
		}()

		tr := &http.Transport{DisableKeepAlives: true, ExpectContinueTimeout: 200 * time.Millisecond}
		client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://"+ln.Addr().String()+"/v1/upload", bytes.NewReader(bodyA))
		req.Host = "upload.example.com:8080"
		req.ContentLength = int64(len(bodyA))
		req.Header.Set("Expect", "100-continue")
		req.Header.Set("Content-Type", "application/octet-stream")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("client.Do: %v", err)
		}
		rb, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(rb) != "early-ok" {
			t.Fatalf("want 200 early-ok, got %d %q", resp.StatusCode, string(rb))
		}
		tr.CloseIdleConnections()
		_ = srv.Close()
		srvWG.Wait()
		tapMu.Lock()
		tapped := tap
		tapMu.Unlock()
		tapped.closeChannels(clientCh, destCh)
		if err := <-recDone; err != nil {
			t.Fatalf("recordV2: %v", err)
		}
		close(mocksCh)
		var got []*models.Mock
		for m := range mocksCh {
			got = append(got, m)
		}
		if len(got) != 1 || got[0].Spec.Metadata[models.MetadataExpectContinueRefused] != "true" || got[0].Spec.HTTPReq.Body != "" {
			t.Fatalf("answer-before-body 200 must record as expect_continue_refused with empty body; got %d mocks (%+v)", len(got), got)
		}
		// Exact replay answers 200 early-ok immediately without 100 Continue in both modes.
		for _, proven := range []string{"", "1"} {
			t.Run("replay_proven="+proven, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				db := &exactExpectMockDb{mockMemDb: &mockMemDb{
					mocks:                  []*models.Mock{got[0].DeepCopy()},
					updateUnFilteredReturn: true,
					deleteFilteredReturn:   true,
				}}
				st, b, got100 := replayH1ViaDecodeHTTP(t, db, int64(len(bodyA)), bodyA)
				if st != http.StatusOK || b != "early-ok" || got100 {
					t.Fatalf("exact replay early-200 (proven=%q): got status=%d body=%q got100=%v, want 200 early-ok got100=false", proven, st, b, got100)
				}
			})
		}
	})
}

// TestRecordV2_HTTP1_ExpectContinue_StatusTimingKeepAliveFramingMatrix tests
// the full cross product of (final status x client body timing x keep-alive x
// CL/chunked framing) on recordV2, aligned with HTTP/2's refusal boundary:
// status >= 300 refuses at response HEADERS; 2xx refuses only when the response
// completes before any client body byte arrives.
func TestRecordV2_HTTP1_ExpectContinue_StatusTimingKeepAliveFramingMatrix(t *testing.T) {
	payloadA := []byte("payload-A-0123456789")
	payloadB := []byte("payload-B-9876543210")
	statuses := []int{200, 201, 204, 300, 307, 401, 413, 417, 503}

	statusText := func(code int) string {
		if s := http.StatusText(code); s != "" {
			return s
		}
		return "Status"
	}
	buildReqHead := func(chunked, keepAlive bool) []byte {
		connHdr := "close"
		if keepAlive {
			connHdr = "keep-alive"
		}
		framing := fmt.Sprintf("Content-Length: %d\r\n", len(payloadA))
		if chunked {
			framing = "Transfer-Encoding: chunked\r\n"
		}
		return []byte("POST /v1/upload HTTP/1.1\r\n" +
			"Host: upload.example.com:8080\r\n" +
			"Expect: 100-continue\r\n" +
			"Content-Type: application/octet-stream\r\n" +
			"User-Agent: Go-http-client/1.1\r\n" +
			"Accept-Encoding: gzip\r\n" +
			framing +
			"Connection: " + connHdr + "\r\n\r\n")
	}
	buildReqBody := func(chunked bool) []byte {
		if chunked {
			return []byte(fmt.Sprintf("%x\r\n%s\r\n0\r\n\r\n", len(payloadA), payloadA))
		}
		return payloadA
	}
	buildRespHead := func(status int, keepAlive bool) []byte {
		connHdr := "close"
		if keepAlive {
			connHdr = "keep-alive"
		}
		if status == http.StatusNoContent {
			return []byte(fmt.Sprintf("HTTP/1.1 %d %s\r\nConnection: %s\r\n\r\n", status, statusText(status), connHdr))
		}
		return []byte(fmt.Sprintf("HTTP/1.1 %d %s\r\nContent-Type: text/plain\r\nTransfer-Encoding: chunked\r\nConnection: %s\r\n\r\n", status, statusText(status), connHdr))
	}
	buildChunk := func(s string) []byte {
		return []byte(fmt.Sprintf("%x\r\n%s\r\n", len(s), s))
	}
	endChunk := []byte("0\r\n\r\n")
	nextReq := []byte("GET /next HTTP/1.1\r\nHost: upload.example.com:8080\r\nConnection: close\r\n\r\n")
	nextResp := []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")

	type timingCase struct {
		name           string
		wantRefused    func(status int) bool
		wantRespBody   string
		checkExactDiff bool
		feed           func(status int, chunked, keepAlive bool, sendReq, sendResp func([]byte, time.Time, time.Time), t0 time.Time)
	}

	isHeadOrRefusal := func(status int) bool {
		return status == http.StatusNoContent || status >= http.StatusMultipleChoices
	}

	timings := []timingCase{
		{
			name:           "headers_first_then_body",
			wantRefused:    isHeadOrRefusal,
			wantRespBody:   "echo:" + string(payloadA),
			checkExactDiff: true,
			feed: func(status int, chunked, keepAlive bool, sendReq, sendResp func([]byte, time.Time, time.Time), t0 time.Time) {
				sendReq(buildReqHead(chunked, keepAlive), t0, t0)
				sendResp(buildRespHead(status, keepAlive), t0.Add(time.Millisecond), t0.Add(time.Millisecond))
				sendReq(buildReqBody(chunked), t0.Add(2*time.Millisecond), t0.Add(2*time.Millisecond))
				if status != http.StatusNoContent {
					sendResp(append(buildChunk("echo:"+string(payloadA)), endChunk...), t0.Add(3*time.Millisecond), t0.Add(3*time.Millisecond))
				}
			},
		},
		{
			name:           "headers_partial_then_body",
			wantRefused:    isHeadOrRefusal,
			wantRespBody:   "pre:echo:" + string(payloadA),
			checkExactDiff: true,
			feed: func(status int, chunked, keepAlive bool, sendReq, sendResp func([]byte, time.Time, time.Time), t0 time.Time) {
				sendReq(buildReqHead(chunked, keepAlive), t0, t0)
				sendResp(buildRespHead(status, keepAlive), t0.Add(time.Millisecond), t0.Add(time.Millisecond))
				if status != http.StatusNoContent {
					sendResp(buildChunk("pre:"), t0.Add(2*time.Millisecond), t0.Add(2*time.Millisecond))
				}
				sendReq(buildReqBody(chunked), t0.Add(3*time.Millisecond), t0.Add(3*time.Millisecond))
				if status != http.StatusNoContent {
					sendResp(append(buildChunk("echo:"+string(payloadA)), endChunk...), t0.Add(4*time.Millisecond), t0.Add(4*time.Millisecond))
				}
			},
		},
		{
			name:         "resp_end_then_body",
			wantRefused:  func(int) bool { return true },
			wantRespBody: "done-early",
			feed: func(status int, chunked, keepAlive bool, sendReq, sendResp func([]byte, time.Time, time.Time), t0 time.Time) {
				connHdr := "close"
				if keepAlive {
					connHdr = "keep-alive"
				}
				var fullResp []byte
				if status == http.StatusNoContent {
					fullResp = buildRespHead(status, keepAlive)
				} else {
					fullResp = []byte(fmt.Sprintf("HTTP/1.1 %d %s\r\nContent-Type: text/plain\r\nContent-Length: 10\r\nConnection: %s\r\n\r\ndone-early", status, statusText(status), connHdr))
				}
				sendReq(buildReqHead(chunked, keepAlive), t0, t0)
				sendResp(fullResp, t0.Add(time.Millisecond), t0.Add(time.Millisecond))
				sendReq(buildReqBody(chunked), t0.Add(2*time.Millisecond), t0.Add(2*time.Millisecond))
			},
		},
		{
			name:         "body_before_resp",
			wantRefused:  func(int) bool { return false },
			wantRespBody: "echo:" + string(payloadA),
			feed: func(status int, chunked, keepAlive bool, sendReq, sendResp func([]byte, time.Time, time.Time), t0 time.Time) {
				sendReq(buildReqHead(chunked, keepAlive), t0, t0)
				sendReq(buildReqBody(chunked), t0.Add(time.Millisecond), t0.Add(time.Millisecond))
				if status == http.StatusNoContent {
					sendResp(buildRespHead(status, keepAlive), t0.Add(2*time.Millisecond), t0.Add(2*time.Millisecond))
				} else {
					sendResp(append(append(buildRespHead(status, keepAlive), buildChunk("echo:"+string(payloadA))...), endChunk...), t0.Add(2*time.Millisecond), t0.Add(2*time.Millisecond))
				}
			},
		},
		{
			name:         "100_continue_then_body",
			wantRefused:  func(int) bool { return false },
			wantRespBody: "echo:" + string(payloadA),
			feed: func(status int, chunked, keepAlive bool, sendReq, sendResp func([]byte, time.Time, time.Time), t0 time.Time) {
				sendReq(buildReqHead(chunked, keepAlive), t0, t0)
				sendResp([]byte("HTTP/1.1 100 Continue\r\n\r\n"), t0.Add(time.Millisecond), t0.Add(time.Millisecond))
				sendReq(buildReqBody(chunked), t0.Add(2*time.Millisecond), t0.Add(2*time.Millisecond))
				if status == http.StatusNoContent {
					sendResp(buildRespHead(status, keepAlive), t0.Add(3*time.Millisecond), t0.Add(3*time.Millisecond))
				} else {
					sendResp(append(append(buildRespHead(status, keepAlive), buildChunk("echo:"+string(payloadA))...), endChunk...), t0.Add(3*time.Millisecond), t0.Add(3*time.Millisecond))
				}
			},
		},
		{
			name:         "103_then_final_headers_then_body",
			wantRefused:  isHeadOrRefusal,
			wantRespBody: "echo:" + string(payloadA),
			feed: func(status int, chunked, keepAlive bool, sendReq, sendResp func([]byte, time.Time, time.Time), t0 time.Time) {
				sendReq(buildReqHead(chunked, keepAlive), t0, t0)
				sendResp([]byte("HTTP/1.1 103 Early Hints\r\nLink: </a.css>; rel=preload\r\n\r\n"), t0.Add(time.Millisecond), t0.Add(time.Millisecond))
				sendResp(buildRespHead(status, keepAlive), t0.Add(2*time.Millisecond), t0.Add(2*time.Millisecond))
				sendReq(buildReqBody(chunked), t0.Add(3*time.Millisecond), t0.Add(3*time.Millisecond))
				if status != http.StatusNoContent {
					sendResp(append(buildChunk("echo:"+string(payloadA)), endChunk...), t0.Add(4*time.Millisecond), t0.Add(4*time.Millisecond))
				}
			},
		},
	}

	for _, tm := range timings {
		for _, status := range statuses {
			for _, chunked := range []bool{false, true} {
				framing := "cl"
				if chunked {
					framing = "chunked"
				}
				for _, keepAlive := range []bool{false, true} {
					connMode := "close"
					if keepAlive {
						connMode = "keep_alive"
					}
					name := fmt.Sprintf("%s/status=%d/%s/%s", tm.name, status, framing, connMode)
					t.Run(name, func(t *testing.T) {
						t0 := time.Date(2026, 12, 5, 10, 25, 0, 0, time.UTC)
						mocks := runRecordV2ForExpectTest(t, func(
							sendReq func([]byte, time.Time, time.Time),
							closeReq func(),
							sendResp func([]byte, time.Time, time.Time),
							closeResp func(),
						) {
							tm.feed(status, chunked, keepAlive, sendReq, sendResp, t0)
							if keepAlive {
								sendReq(nextReq, t0.Add(10*time.Millisecond), t0.Add(10*time.Millisecond))
								sendResp(nextResp, t0.Add(11*time.Millisecond), t0.Add(11*time.Millisecond))
							}
							closeReq()
							closeResp()
						})
						wantCount := 1
						if keepAlive {
							wantCount = 2
						}
						if len(mocks) != wantCount {
							t.Fatalf("got %d mocks, want %d", len(mocks), wantCount)
						}
						m := mocks[0]
						wantRef := tm.wantRefused(status)
						gotRef := m.Spec.Metadata[models.MetadataExpectContinueRefused] == "true"
						if gotRef != wantRef {
							t.Fatalf("expect_continue_refused=%v, want %v", gotRef, wantRef)
						}
						wantReqBody := string(payloadA)
						if wantRef {
							wantReqBody = ""
						}
						if m.Spec.HTTPReq.Body != wantReqBody {
							t.Fatalf("req body=%q, want %q", m.Spec.HTTPReq.Body, wantReqBody)
						}
						wantRespBody := tm.wantRespBody
						if status == http.StatusNoContent {
							wantRespBody = ""
						}
						if m.Spec.HTTPResp.StatusCode != status || m.Spec.HTTPResp.Body != wantRespBody {
							t.Fatalf("resp = %d %q, want %d %q", m.Spec.HTTPResp.StatusCode, m.Spec.HTTPResp.Body, status, wantRespBody)
						}
						if keepAlive {
							m2 := mocks[1]
							if m2.Spec.HTTPReq.Method != http.MethodGet || !strings.Contains(m2.Spec.HTTPReq.URL, "/next") || m2.Spec.HTTPResp.StatusCode != http.StatusOK || m2.Spec.HTTPResp.Body != "ok" {
								t.Fatalf("keep-alive second mock = %s %s -> %d %q, want GET /next -> 200 ok",
									m2.Spec.HTTPReq.Method, m2.Spec.HTTPReq.URL, m2.Spec.HTTPResp.StatusCode, m2.Spec.HTTPResp.Body)
							}
						}
						if tm.checkExactDiff && (status == http.StatusOK || status == http.StatusCreated) && !keepAlive {
							t.Run("exact_proven", func(t *testing.T) {
								t.Setenv(provenswitch.Env, "1")
								if !provenswitch.On() {
									t.Fatal("expected provenswitch.On() == true")
								}
								clVal := int64(len(payloadA))
								if chunked {
									clVal = -1
								}
								dbDiff := &exactExpectMockDb{mockMemDb: &mockMemDb{
									mocks:                  []*models.Mock{m.DeepCopy()},
									updateUnFilteredReturn: true,
									deleteFilteredReturn:   true,
								}}
								sDiff, bDiff, _ := replayH1ViaDecodeHTTP(t, dbDiff, clVal, payloadB)
								if sDiff == status {
									t.Fatalf("exact replay different body wrongly served recorded %d %q; want 502", status, bDiff)
								}
							})
						}
					})
				}
			}
		}
	}
}

// TestRecordV2_HTTP1_ExpectContinue_2xxResponseEndFraming verifies all three
// 2xx response-END shapes (Content-Length, chunked 0\r\n\r\n, and head-only
// 204 No Content) classify answer-before-body as refused and open-response
// uploads as ordinary.
func TestRecordV2_HTTP1_ExpectContinue_2xxResponseEndFraming(t *testing.T) {
	reqHead := []byte("POST /v1/end HTTP/1.1\r\nHost: upload.example.com:8080\r\nExpect: 100-continue\r\nContent-Length: 5\r\nConnection: close\r\n\r\n")
	reqBody := []byte("hello")
	t0 := time.Date(2026, 12, 5, 10, 25, 0, 0, time.UTC)

	t.Run("chunked_200_ends_before_client_body", func(t *testing.T) {
		mocks := runRecordV2ForExpectTest(t, func(
			sendReq func([]byte, time.Time, time.Time),
			closeReq func(),
			sendResp func([]byte, time.Time, time.Time),
			closeResp func(),
		) {
			sendReq(reqHead, t0, t0)
			sendResp([]byte("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n"), t0.Add(time.Millisecond), t0.Add(time.Millisecond))
			sendResp([]byte("2\r\nok\r\n0\r\n\r\n"), t0.Add(2*time.Millisecond), t0.Add(2*time.Millisecond))
			closeReq()
			closeResp()
		})
		if len(mocks) != 1 || mocks[0].Spec.Metadata[models.MetadataExpectContinueRefused] != "true" || mocks[0].Spec.HTTPReq.Body != "" {
			t.Fatalf("chunked 200 answer-before-body want 1 refused mock with empty req body; got %d (%+v)", len(mocks), mocks)
		}
	})

	t.Run("head_only_204_ends_at_headers_before_client_body", func(t *testing.T) {
		mocks := runRecordV2ForExpectTest(t, func(
			sendReq func([]byte, time.Time, time.Time),
			closeReq func(),
			sendResp func([]byte, time.Time, time.Time),
			closeResp func(),
		) {
			sendReq(reqHead, t0, t0)
			sendResp([]byte("HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n"), t0.Add(time.Millisecond), t0.Add(time.Millisecond))
			closeReq()
			closeResp()
		})
		if len(mocks) != 1 || mocks[0].Spec.Metadata[models.MetadataExpectContinueRefused] != "true" || mocks[0].Spec.HTTPReq.Body != "" || mocks[0].Spec.HTTPResp.StatusCode != 204 {
			t.Fatalf("204 answer-before-body want 1 refused 204 mock with empty req body; got %d (%+v)", len(mocks), mocks)
		}
	})

	t.Run("close_delimited_200_ends_at_server_eof_before_client_body", func(t *testing.T) {
		clientCh := make(chan fakeconn.Chunk, 4)
		destCh := make(chan fakeconn.Chunk, 4)
		clientStream := fakeconn.New(clientCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 54402}, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080})
		destStream := fakeconn.New(destCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 54402})
		mocksCh := make(chan *models.Mock, 4)
		sess := &supervisor.Session{
			ClientStream: clientStream,
			DestStream:   destStream,
			Mocks:        mocksCh,
			Logger:       zaptest.NewLogger(t),
			ClientConnID: "h1-close-delim-200-eof",
		}
		h := &HTTP{Logger: zaptest.NewLogger(t)}
		recDone := make(chan error, 1)
		go func() {
			recDone <- h.recordV2(context.Background(), sess)
		}()
		clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, Bytes: reqHead, ReadAt: t0, WrittenAt: t0, ConnSeq: 1}
		destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, Bytes: []byte("HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n"), ReadAt: t0.Add(time.Millisecond), WrittenAt: t0.Add(time.Millisecond), ConnSeq: 2}
		destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, Bytes: []byte("early-eof"), ReadAt: t0.Add(2 * time.Millisecond), WrittenAt: t0.Add(2 * time.Millisecond), ConnSeq: 3}
		sess.MarkPeerEnded(fakeconn.FromDest, false)
		close(destCh)
		time.Sleep(15 * time.Millisecond)
		close(clientCh)
		if err := <-recDone; err != nil {
			t.Fatalf("recordV2: %v", err)
		}
		close(mocksCh)
		var mocks []*models.Mock
		for m := range mocksCh {
			mocks = append(mocks, m)
		}
		if len(mocks) != 1 || mocks[0].Spec.Metadata[models.MetadataExpectContinueRefused] != "true" || mocks[0].Spec.HTTPReq.Body != "" || mocks[0].Spec.HTTPResp.Body != "early-eof" {
			t.Fatalf("close-delimited 200 EOF answer-before-body want 1 refused mock with resp 'early-eof'; got %d (%+v)", len(mocks), mocks)
		}
	})

	t.Run("103_then_client_body_then_204_keeps_body", func(t *testing.T) {
		mocks := runRecordV2ForExpectTest(t, func(
			sendReq func([]byte, time.Time, time.Time),
			closeReq func(),
			sendResp func([]byte, time.Time, time.Time),
			closeResp func(),
		) {
			sendReq(reqHead, t0, t0)
			sendResp([]byte("HTTP/1.1 103 Early Hints\r\nLink: </style.css>; rel=preload\r\n\r\n"), t0.Add(time.Millisecond), t0.Add(time.Millisecond))
			sendReq(reqBody, t0.Add(2*time.Millisecond), t0.Add(2*time.Millisecond))
			sendResp([]byte("HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n"), t0.Add(3*time.Millisecond), t0.Add(3*time.Millisecond))
			closeReq()
			closeResp()
		})
		if len(mocks) != 1 || mocks[0].Spec.Metadata[models.MetadataExpectContinueRefused] == "true" || mocks[0].Spec.HTTPReq.Body != string(reqBody) {
			t.Fatalf("103 -> client body -> 204 want 1 ordinary mock with body %q; got %d (%+v)", string(reqBody), len(mocks), mocks)
		}
	})
}

// TestEncodeHTTP_ExpectContinue_2xxFullDuplexAnd3xxRefusal verifies the V1
// encode.go relay path applies the same response-END boundary for 2xx:
// full-duplex open 200 keeps its request body as an ordinary mock, while
// complete answer-before-body 200 (single-write, split-write, or close-EOF)
// and >= 300 refusals omit the body and stamp expect_continue_refused.
func TestEncodeHTTP_ExpectContinue_2xxFullDuplexAnd3xxRefusal(t *testing.T) {
	bodyA := []byte("payload-A-0123456789")

	runEncode := func(t *testing.T, serverFn func(conn net.Conn), clientFn func(conn net.Conn)) []*models.Mock {
		t.Helper()
		logger := zaptest.NewLogger(t)
		mocksCh := make(chan *models.Mock, 8)
		if mgr := syncMock.Get(); mgr != nil {
			mgr.SetOutputChannel(mocksCh)
			t.Cleanup(func() { mgr.SetOutputChannel(make(chan<- *models.Mock, 1)) })
		}
		clientSide, rawProxyClient := tcpPair(t)
		serverSide, rawProxyDest := tcpPair(t)
		// Wrap both proxy ends in SafeConn (whose SetReadDeadline is a no-op)
		// to match production record mode and prove raceOpen2xxOrClientBody
		// never relies on deadline-based read cancellation.
		proxyClient := pUtil.NewSafeConn(rawProxyClient, logger)
		proxyDest := pUtil.NewSafeConn(rawProxyDest, logger)

		h := &HTTP{Logger: logger}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		g, gctx := errgroup.WithContext(ctx)
		gctx = context.WithValue(gctx, models.ErrGroupKey, g)
		gctx = context.WithValue(gctx, models.ClientConnectionIDKey, "test-h1-expect-2xx")

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			defer func() { _ = serverSide.Close() }()
			serverFn(serverSide)
		}()
		go func() {
			defer wg.Done()
			defer func() { _ = clientSide.Close() }()
			clientFn(clientSide)
		}()

		err := h.encodeHTTP(gctx, nil, proxyClient, proxyDest, mocksCh, models.OutgoingOptions{}, nil)
		_ = rawProxyClient.Close()
		_ = rawProxyDest.Close()
		wg.Wait()
		_ = g.Wait()
		if ctx.Err() != nil {
			t.Fatalf("encodeHTTP timed out / hung: ctx.Err()=%v encodeErr=%v", ctx.Err(), err)
		}
		if err != nil && err != io.EOF {
			t.Fatalf("encodeHTTP returned unexpected error: %v", err)
		}
		close(mocksCh)
		var out []*models.Mock
		for m := range mocksCh {
			out = append(out, m)
		}
		return out
	}

	for _, chunked := range []bool{false, true} {
		mode := "cl"
		if chunked {
			mode = "chunked"
		}
		t.Run("fullduplex_200_"+mode, func(t *testing.T) {
			mocks := runEncode(t,
				func(s net.Conn) {
					br := bufio.NewReader(s)
					req, err := http.ReadRequest(br)
					if err != nil {
						return
					}
					_, _ = io.WriteString(s, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n")
					b, _ := io.ReadAll(req.Body)
					echo := "echo:" + string(b)
					_, _ = fmt.Fprintf(s, "%x\r\n%s\r\n0\r\n\r\n", len(echo), echo)
				},
				func(c net.Conn) {
					framing := fmt.Sprintf("Content-Length: %d\r\n", len(bodyA))
					if chunked {
						framing = "Transfer-Encoding: chunked\r\n"
					}
					_, _ = io.WriteString(c, "POST /v1/upload HTTP/1.1\r\nHost: upload.example.com:8080\r\nExpect: 100-continue\r\n"+framing+"Connection: close\r\n\r\n")
					br := bufio.NewReader(c)
					for {
						line, err := br.ReadString('\n')
						if err != nil || line == "\r\n" {
							break
						}
					}
					if chunked {
						_, _ = fmt.Fprintf(c, "%x\r\n%s\r\n0\r\n\r\n", len(bodyA), bodyA)
					} else {
						_, _ = c.Write(bodyA)
					}
					_, _ = io.ReadAll(httputil.NewChunkedReader(br))
				},
			)
			if len(mocks) != 1 {
				t.Fatalf("want 1 mock, got %d", len(mocks))
			}
			if mocks[0].Spec.Metadata[models.MetadataExpectContinueRefused] == "true" {
				t.Fatalf("V1 full-duplex 200 must NOT be stamped expect_continue_refused")
			}
			if mocks[0].Spec.HTTPReq.Body != string(bodyA) || mocks[0].Spec.HTTPResp.Body != "echo:"+string(bodyA) {
				t.Fatalf("V1 full-duplex 200 got req=%q resp=%q, want req=%q resp=%q",
					mocks[0].Spec.HTTPReq.Body, mocks[0].Spec.HTTPResp.Body, string(bodyA), "echo:"+string(bodyA))
			}
		})
	}

	t.Run("fullduplex_200_close_delimited", func(t *testing.T) {
		var wireResp []byte
		mocks := runEncode(t,
			func(s net.Conn) {
				br := bufio.NewReader(s)
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				_, _ = io.WriteString(s, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nConnection: close\r\n\r\n")
				b, _ := io.ReadAll(req.Body)
				_, _ = io.WriteString(s, "echo:"+string(b))
			},
			func(c net.Conn) {
				_, _ = io.WriteString(c, fmt.Sprintf("POST /v1/upload HTTP/1.1\r\nHost: upload.example.com:8080\r\nExpect: 100-continue\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", len(bodyA)))
				br := bufio.NewReader(c)
				for {
					line, err := br.ReadString('\n')
					if err != nil || line == "\r\n" {
						break
					}
				}
				_, _ = c.Write(bodyA)
				wireResp, _ = io.ReadAll(br)
			},
		)
		if string(wireResp) != "echo:"+string(bodyA) {
			t.Fatalf("V1 full-duplex close-delimited 200 client got %q, want %q", string(wireResp), "echo:"+string(bodyA))
		}
		if len(mocks) != 1 || mocks[0].Spec.Metadata[models.MetadataExpectContinueRefused] == "true" || mocks[0].Spec.HTTPReq.Body != string(bodyA) || mocks[0].Spec.HTTPResp.Body != "echo:"+string(bodyA) {
			t.Fatalf("V1 full-duplex close-delimited 200 want 1 ordinary mock with req/resp bodies; got %d (%+v)", len(mocks), mocks)
		}
	})

	t.Run("two_consecutive_keep_alive_fullduplex_200_expect", func(t *testing.T) {
		body2 := []byte("second-upload-body-987")
		mocks := runEncode(t,
			func(s net.Conn) {
				br := bufio.NewReader(s)
				for i := 0; i < 2; i++ {
					req, err := http.ReadRequest(br)
					if err != nil {
						return
					}
					connHdr := "keep-alive"
					if i == 1 {
						connHdr = "close"
					}
					_, _ = io.WriteString(s, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nTransfer-Encoding: chunked\r\nConnection: "+connHdr+"\r\n\r\n")
					b, _ := io.ReadAll(req.Body)
					_ = req.Body.Close()
					echo := "echo:" + string(b)
					_, _ = fmt.Fprintf(s, "%x\r\n%s\r\n0\r\n\r\n", len(echo), echo)
				}
			},
			func(c net.Conn) {
				br := bufio.NewReader(c)
				for i, payload := range [][]byte{bodyA, body2} {
					connHdr := "keep-alive"
					if i == 1 {
						connHdr = "close"
					}
					_, _ = io.WriteString(c, fmt.Sprintf("POST /v1/upload HTTP/1.1\r\nHost: upload.example.com:8080\r\nExpect: 100-continue\r\nContent-Length: %d\r\nConnection: %s\r\n\r\n", len(payload), connHdr))
					for {
						line, err := br.ReadString('\n')
						if err != nil || line == "\r\n" {
							break
						}
					}
					_, _ = c.Write(payload)
					_, _ = io.ReadAll(httputil.NewChunkedReader(br))
				}
			},
		)
		if len(mocks) != 2 {
			t.Fatalf("V1 two consecutive keep-alive full-duplex 200 want 2 mocks; got %d (%+v)", len(mocks), mocks)
		}
		for i, payload := range [][]byte{bodyA, body2} {
			if mocks[i].Spec.Metadata[models.MetadataExpectContinueRefused] == "true" || mocks[i].Spec.HTTPReq.Body != string(payload) || mocks[i].Spec.HTTPResp.Body != "echo:"+string(payload) {
				t.Fatalf("mock[%d] want ordinary 200 req=%q resp=%q; got %+v", i, string(payload), "echo:"+string(payload), mocks[i])
			}
		}
	})

	t.Run("answer_before_body_complete_200", func(t *testing.T) {
		mocks := runEncode(t,
			func(s net.Conn) {
				br := bufio.NewReader(s)
				_, _ = http.ReadRequest(br)
				_, _ = io.WriteString(s, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
			},
			func(c net.Conn) {
				_, _ = io.WriteString(c, "POST /v1/upload HTTP/1.1\r\nHost: upload.example.com:8080\r\nExpect: 100-continue\r\nContent-Length: 20\r\nConnection: close\r\n\r\n")
				br := bufio.NewReader(c)
				if resp, err := http.ReadResponse(br, nil); err == nil {
					_, _ = io.ReadAll(resp.Body)
					_ = resp.Body.Close()
				}
			},
		)
		if len(mocks) != 1 || mocks[0].Spec.Metadata[models.MetadataExpectContinueRefused] != "true" || mocks[0].Spec.HTTPReq.Body != "" {
			t.Fatalf("V1 answer-before-body 200 want 1 refused mock with empty req body; got %d (%+v)", len(mocks), mocks)
		}
	})

	t.Run("answer_before_body_split_write_200", func(t *testing.T) {
		// Server sends 200 headers in write 1 and body in write 2 without
		// reading the request body; client aborts sending its body upon seeing
		// 200 headers and waits for the response body. Must NOT deadlock.
		mocks := runEncode(t,
			func(s net.Conn) {
				br := bufio.NewReader(s)
				_, _ = http.ReadRequest(br)
				_, _ = io.WriteString(s, "HTTP/1.1 200 OK\r\nContent-Length: 8\r\nConnection: close\r\n\r\n")
				time.Sleep(15 * time.Millisecond)
				_, _ = io.WriteString(s, "early-ok")
			},
			func(c net.Conn) {
				_, _ = io.WriteString(c, "POST /v1/upload HTTP/1.1\r\nHost: upload.example.com:8080\r\nExpect: 100-continue\r\nContent-Length: 20\r\nConnection: close\r\n\r\n")
				br := bufio.NewReader(c)
				resp, err := http.ReadResponse(br, nil)
				if err != nil {
					return
				}
				_, _ = io.ReadAll(resp.Body)
				_ = resp.Body.Close()
			},
		)
		if len(mocks) != 1 || mocks[0].Spec.Metadata[models.MetadataExpectContinueRefused] != "true" || mocks[0].Spec.HTTPReq.Body != "" || mocks[0].Spec.HTTPResp.Body != "early-ok" {
			t.Fatalf("V1 split-write answer-before-body 200 want 1 refused mock with resp 'early-ok'; got %d (%+v)", len(mocks), mocks)
		}
	})

	t.Run("answer_before_body_split_write_200_keep_alive_next_request", func(t *testing.T) {
		mocks := runEncode(t,
			func(s net.Conn) {
				br := bufio.NewReader(s)
				_, _ = http.ReadRequest(br)
				_, _ = io.WriteString(s, "HTTP/1.1 200 OK\r\nContent-Length: 8\r\nConnection: keep-alive\r\n\r\n")
				time.Sleep(15 * time.Millisecond)
				_, _ = io.WriteString(s, "early-ok")
				req2, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				_ = req2.Body.Close()
				_, _ = io.WriteString(s, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\nConnection: close\r\n\r\nnext")
			},
			func(c net.Conn) {
				_, _ = io.WriteString(c, "POST /v1/upload HTTP/1.1\r\nHost: upload.example.com:8080\r\nExpect: 100-continue\r\nContent-Length: 20\r\nConnection: keep-alive\r\n\r\n")
				br := bufio.NewReader(c)
				r1, err := http.ReadResponse(br, nil)
				if err != nil {
					return
				}
				_, _ = io.ReadAll(r1.Body)
				_ = r1.Body.Close()
				_, _ = io.WriteString(c, "GET /v1/next HTTP/1.1\r\nHost: upload.example.com:8080\r\nConnection: close\r\n\r\n")
				r2, err := http.ReadResponse(br, nil)
				if err != nil {
					return
				}
				_, _ = io.ReadAll(r2.Body)
				_ = r2.Body.Close()
			},
		)
		if len(mocks) != 2 {
			t.Fatalf("V1 keep-alive split-write answer-before-body 200 want 2 mocks; got %d (%+v)", len(mocks), mocks)
		}
		if mocks[0].Spec.Metadata[models.MetadataExpectContinueRefused] != "true" || mocks[0].Spec.HTTPReq.Body != "" || mocks[0].Spec.HTTPResp.Body != "early-ok" {
			t.Fatalf("mock[0] want refused 200 early-ok; got %+v", mocks[0])
		}
		if mocks[1].Spec.Metadata[models.MetadataExpectContinueRefused] == "true" || mocks[1].Spec.HTTPResp.Body != "next" {
			t.Fatalf("mock[1] want ordinary 200 next; got %+v", mocks[1])
		}
	})

	t.Run("answer_before_body_close_delimited_200", func(t *testing.T) {
		mocks := runEncode(t,
			func(s net.Conn) {
				br := bufio.NewReader(s)
				_, _ = http.ReadRequest(br)
				_, _ = io.WriteString(s, "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n")
				time.Sleep(15 * time.Millisecond)
				_, _ = io.WriteString(s, "eof-body")
			},
			func(c net.Conn) {
				_, _ = io.WriteString(c, "POST /v1/upload HTTP/1.1\r\nHost: upload.example.com:8080\r\nExpect: 100-continue\r\nContent-Length: 20\r\nConnection: close\r\n\r\n")
				_, _ = io.ReadAll(c)
			},
		)
		if len(mocks) != 1 || mocks[0].Spec.Metadata[models.MetadataExpectContinueRefused] != "true" || mocks[0].Spec.HTTPReq.Body != "" || mocks[0].Spec.HTTPResp.Body != "eof-body" {
			t.Fatalf("V1 close-delimited answer-before-body 200 want 1 refused mock with resp 'eof-body'; got %d (%+v)", len(mocks), mocks)
		}
	})

	t.Run("refusal_300", func(t *testing.T) {
		mocks := runEncode(t,
			func(s net.Conn) {
				br := bufio.NewReader(s)
				_, _ = http.ReadRequest(br)
				_, _ = io.WriteString(s, "HTTP/1.1 300 Multiple Choices\r\nContent-Length: 7\r\nConnection: close\r\n\r\nchoices")
			},
			func(c net.Conn) {
				_, _ = io.WriteString(c, "POST /v1/upload HTTP/1.1\r\nHost: upload.example.com:8080\r\nExpect: 100-continue\r\nContent-Length: 20\r\nConnection: close\r\n\r\n")
				br := bufio.NewReader(c)
				if resp, err := http.ReadResponse(br, nil); err == nil {
					_, _ = io.ReadAll(resp.Body)
					_ = resp.Body.Close()
				}
			},
		)
		if len(mocks) != 1 || mocks[0].Spec.Metadata[models.MetadataExpectContinueRefused] != "true" || mocks[0].Spec.HTTPReq.Body != "" || mocks[0].Spec.HTTPResp.StatusCode != 300 {
			t.Fatalf("V1 300 refusal want 1 refused 300 mock; got %d (%+v)", len(mocks), mocks)
		}
	})

	t.Run("refusal_300_open_headers_before_client_body", func(t *testing.T) {
		// Server writes open 300 Multiple Choices chunked headers first; even
		// if the client starts transmitting its body before the final chunk,
		// status >= 300 refuses at HEADERS and must omit the request body.
		mocks := runEncode(t,
			func(s net.Conn) {
				br := bufio.NewReader(s)
				_, _ = http.ReadRequest(br)
				_, _ = io.WriteString(s, "HTTP/1.1 300 Multiple Choices\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n")
				time.Sleep(25 * time.Millisecond)
				_, _ = io.WriteString(s, "7\r\nchoices\r\n0\r\n\r\n")
			},
			func(c net.Conn) {
				_, _ = io.WriteString(c, fmt.Sprintf("POST /v1/upload HTTP/1.1\r\nHost: upload.example.com:8080\r\nExpect: 100-continue\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", len(bodyA)))
				br := bufio.NewReader(c)
				for {
					line, err := br.ReadString('\n')
					if err != nil || line == "\r\n" {
						break
					}
				}
				// Client ignores the 300 refusal and sends body bytes while
				// the chunked 300 response is still open.
				_, _ = c.Write(bodyA)
				_, _ = io.ReadAll(httputil.NewChunkedReader(br))
			},
		)
		if len(mocks) != 1 || mocks[0].Spec.Metadata[models.MetadataExpectContinueRefused] != "true" || mocks[0].Spec.HTTPReq.Body != "" || mocks[0].Spec.HTTPResp.StatusCode != 300 {
			t.Fatalf("V1 open-headers 300 refusal want 1 refused 300 mock with empty req body; got %d (%+v)", len(mocks), mocks)
		}
	})

	t.Run("refusal_413", func(t *testing.T) {
		mocks := runEncode(t,
			func(s net.Conn) {
				br := bufio.NewReader(s)
				_, _ = http.ReadRequest(br)
				_, _ = io.WriteString(s, "HTTP/1.1 413 Payload Too Large\r\nContent-Length: 9\r\nConnection: close\r\n\r\ntoo large")
			},
			func(c net.Conn) {
				_, _ = io.WriteString(c, "POST /v1/upload HTTP/1.1\r\nHost: upload.example.com:8080\r\nExpect: 100-continue\r\nContent-Length: 20\r\nConnection: close\r\n\r\n")
				br := bufio.NewReader(c)
				if resp, err := http.ReadResponse(br, nil); err == nil {
					_, _ = io.ReadAll(resp.Body)
					_ = resp.Body.Close()
				}
			},
		)
		if len(mocks) != 1 || mocks[0].Spec.Metadata[models.MetadataExpectContinueRefused] != "true" || mocks[0].Spec.HTTPReq.Body != "" || mocks[0].Spec.HTTPResp.StatusCode != 413 {
			t.Fatalf("V1 413 refusal want 1 refused 413 mock; got %d (%+v)", len(mocks), mocks)
		}
	})
}

// TestExpectContinue_Open2xxLivenessOnStopAndCancel verifies that both recordV2
// (on recording stop / NoteStop) and V1 encodeHTTP (on ctx cancellation with
// hanging peers) unwind promptly without hanging and without mis-stamping an
// OpenAtStop mock as expect_continue_refused.
func TestExpectContinue_Open2xxLivenessOnStopAndCancel(t *testing.T) {
	t.Run("recordV2_note_stop_during_open_2xx_emits_open_at_stop_without_refused", func(t *testing.T) {
		clientCh := make(chan fakeconn.Chunk, 8)
		destCh := make(chan fakeconn.Chunk, 8)
		clientStream := fakeconn.New(clientCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 54401}, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080})
		destStream := fakeconn.New(destCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 54401})
		mocksCh := make(chan *models.Mock, 4)
		mgr := syncMock.New(nil)
		recordingDone := make(chan struct{})
		sess := &supervisor.Session{
			ClientStream:  clientStream,
			DestStream:    destStream,
			Mocks:         mocksCh,
			Mgr:           mgr,
			RecordingDone: recordingDone,
			Logger:        zaptest.NewLogger(t),
			ClientConnID:  "h1-open2xx-stop",
		}
		h := &HTTP{Logger: zaptest.NewLogger(t)}
		recDone := make(chan error, 1)
		go func() {
			recDone <- h.recordV2(context.Background(), sess)
		}()

		t0 := time.Now().Add(-10 * time.Second)
		clientCh <- fakeconn.Chunk{
			Dir:       fakeconn.FromClient,
			Bytes:     []byte("POST /v1/stream HTTP/1.1\r\nHost: upload.example.com:8080\r\nExpect: 100-continue\r\nContent-Length: 20\r\n\r\n"),
			ReadAt:    t0,
			WrittenAt: t0,
			ConnSeq:   1,
		}
		destCh <- fakeconn.Chunk{
			Dir:       fakeconn.FromDest,
			Bytes:     []byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nTransfer-Encoding: chunked\r\n\r\n"),
			ReadAt:    t0.Add(10 * time.Millisecond),
			WrittenAt: t0.Add(11 * time.Millisecond),
			ConnSeq:   2,
		}

		// Both peers hang (channels remain open); firing NoteStop (>= 2s after
		// head) + closing RecordingDone must wake inspectDestContinueV2 promptly
		// and emit an OpenAtStop + AfterHead mock without expect_continue_refused
		// while the connections are still open.
		time.Sleep(30 * time.Millisecond)
		mgr.NoteStop(t0.Add(5 * time.Second))
		destStream.NoteCapturedThrough(t0.Add(6 * time.Second))
		close(recordingDone)

		var got *models.Mock
		select {
		case got = <-mocksCh:
		case err := <-recDone:
			t.Fatalf("recordV2 exited early without emitting OpenAtStop mock: err=%v", err)
		case <-time.After(2 * time.Second):
			close(clientCh)
			close(destCh)
			<-recDone
			t.Fatal("recordV2 hung on NoteStop during open 2xx Expect: 100-continue")
		}
		close(clientCh)
		close(destCh)
		if err := <-recDone; err != nil {
			t.Fatalf("recordV2 returned error after stream close: %v", err)
		}
		if got.Spec.Fault == nil || !got.Spec.Fault.OpenAtStop || !got.Spec.Fault.AfterHead {
			t.Fatalf("want OpenAtStop+AfterHead fault, got %+v", got.Spec.Fault)
		}
		if got.Spec.Metadata[models.MetadataExpectContinueRefused] == "true" {
			t.Fatalf("OpenAtStop mock must NOT carry expect_continue_refused; meta=%+v", got.Spec.Metadata)
		}
	})

	for _, clientCloses := range []bool{false, true} {
		name := "encodeHTTP_ctx_cancel_both_peers_hung"
		if clientCloses {
			name = "encodeHTTP_ctx_cancel_client_closed_server_hung"
		}
		t.Run(name, func(t *testing.T) {
			logger := zaptest.NewLogger(t)
			mocksCh := make(chan *models.Mock, 4)
			if mgr := syncMock.Get(); mgr != nil {
				mgr.SetOutputChannel(mocksCh)
				t.Cleanup(func() { mgr.SetOutputChannel(make(chan<- *models.Mock, 1)) })
			}
			clientSide, rawProxyClient := tcpPair(t)
			serverSide, rawProxyDest := tcpPair(t)
			proxyClient := pUtil.NewSafeConn(rawProxyClient, logger)
			proxyDest := pUtil.NewSafeConn(rawProxyDest, logger)

			ctx, cancel := context.WithCancel(context.Background())
			g, gctx := errgroup.WithContext(ctx)
			gctx = context.WithValue(gctx, models.ErrGroupKey, g)
			gctx = context.WithValue(gctx, models.ClientConnectionIDKey, "h1-encode-liveness")
			h := &HTTP{Logger: logger}

			encDone := make(chan error, 1)
			go func() {
				encDone <- h.encodeHTTP(gctx, nil, proxyClient, proxyDest, mocksCh, models.OutgoingOptions{}, nil)
			}()

			serverSentHead := make(chan struct{})
			go func() {
				br := bufio.NewReader(serverSide)
				_, _ = http.ReadRequest(br)
				_, _ = io.WriteString(serverSide, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n")
				close(serverSentHead)
			}()

			_, _ = io.WriteString(clientSide, "POST /v1/hang HTTP/1.1\r\nHost: upload.example.com:8080\r\nExpect: 100-continue\r\nContent-Length: 20\r\n\r\n")
			<-serverSentHead
			br := bufio.NewReader(clientSide)
			for {
				line, err := br.ReadString('\n')
				if err != nil || line == "\r\n" {
					break
				}
			}
			if clientCloses {
				_ = clientSide.Close()
			}
			time.Sleep(25 * time.Millisecond)
			cancel()

			select {
			case err := <-encDone:
				if err != context.Canceled {
					t.Fatalf("want context.Canceled, got %v", err)
				}
			case <-time.After(2 * time.Second):
				_ = rawProxyClient.Close()
				_ = rawProxyDest.Close()
				t.Fatal("encodeHTTP hung on ctx cancel during open 2xx race")
			}
			_ = clientSide.Close()
			_ = serverSide.Close()
			_ = rawProxyClient.Close()
			_ = rawProxyDest.Close()
			_ = g.Wait()
		})
	}
}

func TestIsExpectContinueRefused_LegacyFallbackRequires300Plus(t *testing.T) {
	makeLegacy := func(status int, meta map[string]string) *models.Mock {
		return &models.Mock{
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: meta,
				HTTPReq: &models.HTTPReq{
					Method: models.Method(http.MethodPost),
					URL:    "http://upload.example.com/v1/upload",
					Header: map[string]string{
						"Expect":         "100-continue",
						"Content-Length": strconv.Itoa(20),
					},
					Body: "",
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: status,
					Body:       "resp",
				},
			},
		}
	}
	for _, code := range []int{200, 201, 204, 299} {
		if isExpectContinueRefused(makeLegacy(code, nil)) {
			t.Fatalf("legacy metadata-less %d mock must NOT be classified as refused", code)
		}
	}
	for _, code := range []int{300, 307, 401, 413, 503} {
		if !isExpectContinueRefused(makeLegacy(code, nil)) {
			t.Fatalf("legacy metadata-less %d mock must be classified as refused", code)
		}
	}
	if !isExpectContinueRefused(makeLegacy(200, map[string]string{models.MetadataExpectContinueRefused: "true"})) {
		t.Fatalf("explicitly stamped answer-before-body 200 mock must be classified as refused")
	}
}
