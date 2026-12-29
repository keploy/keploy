package http

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
)

func recordExpectV2(t *testing.T, feed func(sendReq, sendResp func([]byte, time.Time, time.Time), closeReq, closeResp func())) ([]*models.Mock, error) {
	t.Helper()
	h := &HTTP{Logger: zaptest.NewLogger(t)}
	sess, sendReq, closeReq, sendResp, closeResp, mocks := newTestSession(t)
	feed(sendReq, sendResp, closeReq, closeResp)
	done := make(chan error, 1)
	go func() { done <- h.recordV2(context.Background(), sess) }()
	var err error
	select {
	case err = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("recordV2 timed out")
	}
	var out []*models.Mock
	for {
		select {
		case m := <-mocks:
			out = append(out, m)
		case <-time.After(150 * time.Millisecond):
			return out, err
		}
	}
}

func runRawKeepAliveReplay(t *testing.T, mocks []*models.Mock, firstHead, afterFirst string) (int, string, int, string, error) {
	t.Helper()
	db := &mockMemDb{mocks: mocks, updateUnFilteredReturn: true, deleteFilteredReturn: true}
	_, addr := runDecodeHTTPClientServer(t, db, models.OutgoingOptions{})
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte(firstHead)); err != nil {
		return 0, "", 0, "", err
	}
	br := bufio.NewReader(conn)
	r1, err := http.ReadResponse(br, &http.Request{Method: http.MethodPost})
	if err != nil {
		return 0, "", 0, "", err
	}
	b1, _ := io.ReadAll(r1.Body)
	_ = r1.Body.Close()
	if _, err := conn.Write([]byte(afterFirst)); err != nil {
		return r1.StatusCode, string(b1), 0, "", err
	}
	r2, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		return r1.StatusCode, string(b1), 0, "", err
	}
	b2, _ := io.ReadAll(r2.Body)
	_ = r2.Body.Close()
	return r1.StatusCode, string(b1), r2.StatusCode, string(b2), nil
}

// TestExpectContinue_BodySentAfterKeepAliveRefusal_RecordAndReplay verifies
// clients (such as Apache HttpClient 5 classic terminateRequest or curl
// --keep-sending-on-error) that transmit the refused request body (fixed
// Content-Length or chunked terminator) after a keep-alive 413 and then reuse
// the connection for a subsequent request.
func TestExpectContinue_BodySentAfterKeepAliveRefusal_RecordAndReplay(t *testing.T) {
	now := time.Now()
	resp413 := []byte("HTTP/1.1 413 Payload Too Large\r\nContent-Type: application/json\r\nContent-Length: 11\r\n\r\n{\"e\":\"413\"}")
	reqNext := []byte("GET /next HTTP/1.1\r\nHost: 127.0.0.1:9101\r\n\r\n")
	resp200 := []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")

	cases := []struct {
		name      string
		head      string
		body      string
		glueNext  bool
		wantMocks int
	}{
		{
			name:      "content_length_json_body_after_413",
			head:      "POST /upload HTTP/1.1\r\nHost: 127.0.0.1:9101\r\nContent-Type: application/json\r\nContent-Length: 13\r\nExpect: 100-continue\r\n\r\n",
			body:      `{"name":"ab"}`,
			wantMocks: 2,
		},
		{
			name:      "content_length_all_token_chars_glued_to_next_request",
			head:      "POST /early HTTP/1.1\r\nHost: 127.0.0.1:9101\r\nContent-Length: 16\r\nExpect: 100-continue\r\n\r\n",
			body:      "0123456789abcdef",
			glueNext:  true,
			wantMocks: 2,
		},
		{
			name:      "content_length_method_like_body_glued_to_next_request",
			head:      "POST /early HTTP/1.1\r\nHost: 127.0.0.1:9101\r\nContent-Length: 16\r\nExpect: 100-continue\r\n\r\n",
			body:      "GET /aaaaaaaaaaa",
			glueNext:  true,
			wantMocks: 2,
		},
		{
			name:      "content_length_leading_newline_body_glued_to_next_request",
			head:      "POST /upload HTTP/1.1\r\nHost: 127.0.0.1:9101\r\nContent-Type: application/json\r\nContent-Length: 13\r\nExpect: 100-continue\r\n\r\n",
			body:      "\n{\"name\":\"a\"}",
			glueNext:  true,
			wantMocks: 2,
		},
		{
			name:      "chunked_last_chunk_after_413",
			head:      "POST /stream HTTP/1.1\r\nHost: 127.0.0.1:9101\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\nExpect: 100-continue\r\n\r\n",
			body:      "0\r\n\r\n",
			wantMocks: 2,
		},
		{
			name:      "chunked_last_chunk_glued_to_next_request",
			head:      "POST /stream HTTP/1.1\r\nHost: 127.0.0.1:9101\r\nTransfer-Encoding: chunked\r\nExpect: 100-continue\r\n\r\n",
			body:      "0\r\n\r\n",
			glueNext:  true,
			wantMocks: 2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ms, err := recordExpectV2(t, func(sendReq, sendResp func([]byte, time.Time, time.Time), closeReq, closeResp func()) {
				sendReq([]byte(tc.head), now, now)
				sendResp(resp413, now.Add(time.Millisecond), now.Add(time.Millisecond))
				if tc.glueNext {
					sendReq(append([]byte(tc.body), reqNext...), now.Add(2*time.Millisecond), now.Add(2*time.Millisecond))
				} else {
					sendReq([]byte(tc.body), now.Add(2*time.Millisecond), now.Add(2*time.Millisecond))
					sendReq(reqNext, now.Add(3*time.Millisecond), now.Add(3*time.Millisecond))
				}
				sendResp(resp200, now.Add(4*time.Millisecond), now.Add(4*time.Millisecond))
				closeReq()
				closeResp()
			})
			if err != nil {
				t.Fatalf("recordV2 error: %v", err)
			}
			if len(ms) != tc.wantMocks {
				t.Fatalf("recorded %d mocks, want %d", len(ms), tc.wantMocks)
			}
			if ms[0].Spec.HTTPResp.StatusCode != 413 || ms[0].Spec.Metadata[models.MetadataExpectContinueRefused] != "true" {
				t.Fatalf("mock[0] = status %d meta %v", ms[0].Spec.HTTPResp.StatusCode, ms[0].Spec.Metadata)
			}
			if ms[1].Spec.HTTPReq.Method != models.Method(http.MethodGet) || !strings.HasSuffix(ms[1].Spec.HTTPReq.URL, "/next") {
				t.Fatalf("mock[1] corrupted by post-refusal body: method=%q url=%q", ms[1].Spec.HTTPReq.Method, ms[1].Spec.HTTPReq.URL)
			}

			for _, proven := range []string{"", "1"} {
				t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
					t.Setenv(provenswitch.Env, proven)
					s1, b1, s2, b2, rerr := runRawKeepAliveReplay(t, ms, tc.head, tc.body+string(reqNext))
					if rerr != nil || s1 != 413 || b1 != `{"e":"413"}` || s2 != 200 || b2 != "ok" {
						t.Fatalf("replay mismatch: s1=%d b1=%q s2=%d b2=%q err=%v", s1, b1, s2, b2, rerr)
					}
				})
			}
		})
	}
}

// TestExpectContinue_SplitMethodChunkAfterRefusal verifies a keep-alive next
// request whose method name is split across TCP chunks ("GE" + "T /next...")
// still parses cleanly after a refusal without draining it as a body.
func TestExpectContinue_SplitMethodChunkAfterRefusal(t *testing.T) {
	now := time.Now()
	head := "POST /early HTTP/1.1\r\nHost: 127.0.0.1:9101\r\nContent-Length: 16\r\nExpect: 100-continue\r\n\r\n"
	resp413 := []byte("HTTP/1.1 413 Payload Too Large\r\nContent-Length: 3\r\n\r\nbig")
	resp200 := []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
	ms, err := recordExpectV2(t, func(sendReq, sendResp func([]byte, time.Time, time.Time), closeReq, closeResp func()) {
		sendReq([]byte(head), now, now)
		sendResp(resp413, now.Add(time.Millisecond), now.Add(time.Millisecond))
		sendReq([]byte("GE"), now.Add(2*time.Millisecond), now.Add(2*time.Millisecond))
		sendReq([]byte("T /next HTTP/1.1\r\nHost: 127.0.0.1:9101\r\n\r\n"), now.Add(3*time.Millisecond), now.Add(3*time.Millisecond))
		sendResp(resp200, now.Add(4*time.Millisecond), now.Add(4*time.Millisecond))
		closeReq()
		closeResp()
	})
	if err != nil || len(ms) != 2 || ms[1].Spec.HTTPReq.Method != models.Method(http.MethodGet) || !strings.HasSuffix(ms[1].Spec.HTTPReq.URL, "/next") {
		t.Fatalf("split-method keep-alive failed: err=%v len=%d", err, len(ms))
	}
	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			db := &mockMemDb{mocks: ms, updateUnFilteredReturn: true, deleteFilteredReturn: true}
			_, addr := runDecodeHTTPClientServer(t, db, models.OutgoingOptions{})
			conn, derr := net.DialTimeout("tcp", addr, 2*time.Second)
			if derr != nil {
				t.Fatalf("dial: %v", derr)
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			if _, werr := conn.Write([]byte(head)); werr != nil {
				t.Fatalf("write head: %v", werr)
			}
			br := bufio.NewReader(conn)
			r1, rerr := http.ReadResponse(br, &http.Request{Method: http.MethodPost})
			if rerr != nil {
				t.Fatalf("read r1: %v", rerr)
			}
			_, _ = io.ReadAll(r1.Body)
			_ = r1.Body.Close()
			if r1.StatusCode != 413 {
				t.Fatalf("r1 status=%d, want 413", r1.StatusCode)
			}
			if _, werr := conn.Write([]byte("GE")); werr != nil {
				t.Fatalf("write split 1: %v", werr)
			}
			time.Sleep(15 * time.Millisecond)
			if _, werr := conn.Write([]byte("T /next HTTP/1.1\r\nHost: 127.0.0.1:9101\r\n\r\n")); werr != nil {
				t.Fatalf("write split 2: %v", werr)
			}
			r2, rerr := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
			if rerr != nil {
				t.Fatalf("read r2: %v", rerr)
			}
			b2, _ := io.ReadAll(r2.Body)
			_ = r2.Body.Close()
			if r2.StatusCode != 200 || string(b2) != "ok" {
				t.Fatalf("r2 got %d %q, want 200 ok", r2.StatusCode, string(b2))
			}
		})
	}
}

// TestExpectContinue_417KeepAliveRetryWithoutExpect verifies a 417 refusal
// followed on the same connection by a POST retry without Expect: 100-continue.
func TestExpectContinue_417KeepAliveRetryWithoutExpect(t *testing.T) {
	now := time.Now()
	head := "POST /early HTTP/1.1\r\nHost: 127.0.0.1:9101\r\nContent-Length: 16\r\nExpect: 100-continue\r\n\r\n"
	resp417 := []byte("HTTP/1.1 417 Expectation Failed\r\nContent-Length: 0\r\n\r\n")
	retryReq := "POST /early HTTP/1.1\r\nHost: 127.0.0.1:9101\r\nContent-Length: 16\r\n\r\n0123456789abcdef"
	resp200 := []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")

	ms, err := recordExpectV2(t, func(sendReq, sendResp func([]byte, time.Time, time.Time), closeReq, closeResp func()) {
		sendReq([]byte(head), now, now)
		sendResp(resp417, now.Add(time.Millisecond), now.Add(time.Millisecond))
		sendReq([]byte(retryReq), now.Add(2*time.Millisecond), now.Add(2*time.Millisecond))
		sendResp(resp200, now.Add(3*time.Millisecond), now.Add(3*time.Millisecond))
		closeReq()
		closeResp()
	})
	if err != nil || len(ms) != 2 || ms[1].Spec.HTTPReq.Body != "0123456789abcdef" {
		t.Fatalf("417 retry record failed: err=%v len=%d", err, len(ms))
	}
	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			s1, _, s2, b2, rerr := runRawKeepAliveReplay(t, ms, head, retryReq)
			if rerr != nil || s1 != 417 || s2 != 200 || b2 != "ok" {
				t.Fatalf("417 retry replay failed: s1=%d s2=%d b2=%q err=%v", s1, s2, b2, rerr)
			}
		})
	}
}

// consumingPerTestMemDb wraps mockMemDb so per-test mocks are actually removed
// on DeleteFilteredMock, matching real MockManager consumption semantics.
type consumingPerTestMemDb struct {
	*mockMemDb
	perTest []*models.Mock
}

func (c *consumingPerTestMemDb) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*models.Mock, len(c.perTest))
	copy(out, c.perTest)
	return out, nil
}

func (c *consumingPerTestMemDb) GetSessionMocks() ([]*models.Mock, error) {
	return nil, nil
}

func (c *consumingPerTestMemDb) DeleteFilteredMock(mock models.Mock) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, m := range c.perTest {
		if m != nil && m.Name == mock.Name {
			c.perTest = append(c.perTest[:i], c.perTest[i+1:]...)
			return true
		}
	}
	return false
}

// TestExpectContinue_AcceptedThenRefusedSameHead_PreservesOrder verifies that
// when a recording holds an earlier accepted upload and a later refused upload
// sharing the same head and framing, replay answers in recorded order (200 then
// 429) in both default and KEPLOY_PROVEN=1 modes.
func TestExpectContinue_AcceptedThenRefusedSameHead_PreservesOrder(t *testing.T) {
	now := time.Now()
	body := "0123456789abcdef"
	head := "POST /part HTTP/1.1\r\nHost: 127.0.0.1:9101\r\nUser-Agent: Go-http-client/1.1\r\nContent-Length: 16\r\nExpect: 100-continue\r\nAccept-Encoding: gzip\r\n\r\n"
	ms, err := recordExpectV2(t, func(sendReq, sendResp func([]byte, time.Time, time.Time), closeReq, closeResp func()) {
		sendReq([]byte(head), now, now)
		sendResp([]byte("HTTP/1.1 100 Continue\r\n\r\n"), now.Add(time.Millisecond), now.Add(time.Millisecond))
		sendReq([]byte(body), now.Add(2*time.Millisecond), now.Add(2*time.Millisecond))
		sendResp([]byte("HTTP/1.1 200 OK\r\nContent-Length: 8\r\n\r\naccepted"), now.Add(3*time.Millisecond), now.Add(3*time.Millisecond))
		sendReq([]byte(head), now.Add(4*time.Millisecond), now.Add(4*time.Millisecond))
		sendResp([]byte("HTTP/1.1 429 Too Many Requests\r\nConnection: close\r\nContent-Length: 7\r\n\r\nslowdwn"), now.Add(5*time.Millisecond), now.Add(5*time.Millisecond))
		closeResp()
		closeReq()
	})
	if err != nil || len(ms) != 2 {
		t.Fatalf("record failed: err=%v len=%d", err, len(ms))
	}
	ms[0].Name = "mock-accepted-1"
	ms[1].Name = "mock-refused-2"
	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			db := &consumingPerTestMemDb{
				mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				perTest:   []*models.Mock{ms[0], ms[1]},
			}
			cli, _ := runDecodeHTTPClientServer(t, db, models.OutgoingOptions{})
			var got []string
			for i := 0; i < 2; i++ {
				req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://127.0.0.1:9101/part", bytes.NewReader([]byte(body)))
				req.Header.Set("Expect", "100-continue")
				resp, derr := cli.Do(req)
				if derr != nil {
					t.Fatalf("call %d failed: %v", i, derr)
				}
				b, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				got = append(got, fmt.Sprintf("%d %s", resp.StatusCode, string(b)))
			}
			if len(got) != 2 || got[0] != "200 accepted" || got[1] != "429 slowdwn" {
				t.Fatalf("order mismatch: got %v, want [200 accepted, 429 slowdwn]", got)
			}
		})
	}
}

// TestExpectContinue_EarlierAcceptedDifferentHeader_DoesNotPreemptRefusal
// verifies that an earlier accepted upload with a different non-noise header
// (X-Key: a) does not preempt a later refused upload matching the live header
// (X-Key: b).
func TestExpectContinue_EarlierAcceptedDifferentHeader_DoesNotPreemptRefusal(t *testing.T) {
	now := time.Now()
	accepted := &models.Mock{
		Version: models.GetVersion(),
		Name:    "mock-acc-a",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": models.HTTPClient},
			ReqTimestampMock: now,
			ResTimestampMock: now.Add(time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: models.Method(http.MethodPost), ProtoMajor: 1, ProtoMinor: 1,
				URL:    "http://127.0.0.1:9101/part",
				Header: map[string]string{"Host": "127.0.0.1:9101", "Content-Length": "16", "Expect": "100-continue", "X-Key": "a", "User-Agent": "Go-http-client/1.1", "Accept-Encoding": "gzip"},
				Body:   "0123456789abcdef",
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200, StatusMessage: "OK", ProtoMajor: 1, ProtoMinor: 1,
				Header: map[string]string{"Content-Length": "2"}, Body: "ok",
			},
		},
	}
	refused := newRefused413Mock("mock-ref-b", "http://127.0.0.1:9101/part", 16, "denied", true)
	refused.Spec.ReqTimestampMock = now.Add(10 * time.Millisecond)
	refused.Spec.ResTimestampMock = now.Add(11 * time.Millisecond)
	refused.Spec.HTTPReq.Header["X-Key"] = "b"
	refused.Spec.HTTPResp.StatusCode = 403
	refused.Spec.HTTPResp.StatusMessage = "Forbidden"

	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			db := &mockMemDb{mocks: []*models.Mock{accepted, refused}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
			cli, _ := runDecodeHTTPClientServer(t, db, models.OutgoingOptions{})
			poison := &poisonBodyReader{}
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://127.0.0.1:9101/part", poison)
			req.ContentLength = 16
			req.Header.Set("Expect", "100-continue")
			req.Header.Set("X-Key", "b")
			resp, err := cli.Do(req)
			if err != nil {
				t.Fatalf("cli.Do: %v", err)
			}
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != 403 || string(b) != "denied" || poison.reads.Load() != 0 {
				t.Fatalf("got status=%d body=%q poisonReads=%d; want 403 denied reads=0", resp.StatusCode, string(b), poison.reads.Load())
			}
		})
	}
}

// TestExpectContinue_ClientBodyArrivesBeforeDestHasAnyChunk verifies that when
// the client sends its body while DestStream is still completely empty
// (eager client or ExpectContinueTimeout), resolveExpectContinueV2 reads the
// client body rather than omitting it.
func TestExpectContinue_ClientBodyArrivesBeforeDestHasAnyChunk(t *testing.T) {
	now := time.Now()
	h := &HTTP{Logger: zaptest.NewLogger(t)}
	sess, sendReq, closeReq, sendResp, closeResp, mocks := newTestSession(t)
	done := make(chan error, 1)
	go func() { done <- h.recordV2(context.Background(), sess) }()

	sendReq([]byte("POST /eager HTTP/1.1\r\nHost: 127.0.0.1:9101\r\nContent-Length: 16\r\nExpect: 100-continue\r\n\r\n"), now, now)
	time.Sleep(25 * time.Millisecond)
	// Client sends body BEFORE server writes anything to DestStream.
	sendReq([]byte("0123456789abcdef"), now.Add(25*time.Millisecond), now.Add(25*time.Millisecond))
	time.Sleep(25 * time.Millisecond)
	sendResp([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"), now.Add(50*time.Millisecond), now.Add(50*time.Millisecond))
	closeReq()
	closeResp()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("recordV2 error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("recordV2 timed out")
	}
	select {
	case m := <-mocks:
		if m.Spec.HTTPReq.Body != "0123456789abcdef" || m.Spec.Metadata[models.MetadataExpectContinueRefused] != "" {
			t.Fatalf("expected eager body preserved without refused flag; body=%q meta=%v", m.Spec.HTTPReq.Body, m.Spec.Metadata)
		}
	case <-time.After(time.Second):
		t.Fatal("missing mock")
	}
}

// TestExpectContinue_RefusedMockDoesNotShadowPostBodyMatch verifies that a
// refused Expect: 100-continue mock is excluded from primary post-body matching
// and never answers a different-framing Expect upload or a non-Expect upload.
func TestExpectContinue_RefusedMockDoesNotShadowPostBodyMatch(t *testing.T) {
	now := time.Now()
	refused := newRefused413Mock("mock-refused-first", "http://127.0.0.1:9101/upload", 65536, "refused", true)
	refused.Spec.ReqTimestampMock = now
	accepted := &models.Mock{
		Version: models.GetVersion(),
		Name:    "mock-accepted-second",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": models.HTTPClient},
			ReqTimestampMock: now.Add(10 * time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: models.Method(http.MethodPost), ProtoMajor: 1, ProtoMinor: 1,
				URL:    "http://127.0.0.1:9101/upload",
				Header: map[string]string{"Host": "127.0.0.1:9101", "Content-Length": "16", "Expect": "100-continue", "User-Agent": "Go-http-client/1.1", "Accept-Encoding": "gzip"},
				Body:   "0123456789abcdef",
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200, StatusMessage: "OK", ProtoMajor: 1, ProtoMinor: 1,
				Header: map[string]string{"Content-Length": "8"}, Body: "accepted",
			},
		},
	}
	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			// Only refused mock (CL 65536) in store: a 16-byte Expect POST misses
			// the pre-continue framing probe, reads its body, and must NOT match
			// the refused mock in post-body primary matching.
			dbOnlyRefused := &mockMemDb{mocks: []*models.Mock{refused}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
			cliRef, _ := runDecodeHTTPClientServer(t, dbOnlyRefused, models.OutgoingOptions{})
			req0, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://127.0.0.1:9101/upload", bytes.NewReader([]byte("0123456789abcdef")))
			req0.Header.Set("Expect", "100-continue")
			resp0, err := cliRef.Do(req0)
			if err == nil {
				b0, _ := io.ReadAll(resp0.Body)
				_ = resp0.Body.Close()
				if resp0.StatusCode == 413 {
					t.Fatalf("refused mock shadowed post-body Expect POST: status=%d body=%q", resp0.StatusCode, string(b0))
				}
			}

			// With both mocks present (refused earlier), 16-byte Expect POST must match accepted.
			dbBoth := &mockMemDb{mocks: []*models.Mock{refused, accepted}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
			cliBoth, _ := runDecodeHTTPClientServer(t, dbBoth, models.OutgoingOptions{})
			req1, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://127.0.0.1:9101/upload", bytes.NewReader([]byte("0123456789abcdef")))
			req1.Header.Set("Expect", "100-continue")
			resp1, err := cliBoth.Do(req1)
			if err != nil {
				t.Fatalf("cliBoth.Do: %v", err)
			}
			b1, _ := io.ReadAll(resp1.Body)
			_ = resp1.Body.Close()
			if resp1.StatusCode != 200 || string(b1) != "accepted" {
				t.Fatalf("got status=%d body=%q; want 200 accepted", resp1.StatusCode, string(b1))
			}
		})
	}
}

// TestExpectContinue_LegacyRefusedMockWithoutMetadataHeuristic verifies the
// backward-compatibility heuristic in isExpectContinueRefused for mocks lacking
// MetadataExpectContinueRefused (Expect: 100-continue + positive Content-Length
// + empty body + final >=300 status).
func TestExpectContinue_LegacyRefusedMockWithoutMetadataHeuristic(t *testing.T) {
	legacyRefused := newRefused413Mock("mock-legacy-413", "http://127.0.0.1:9101/early", 16, "legacy-413", true)
	delete(legacyRefused.Spec.Metadata, models.MetadataExpectContinueRefused)
	if !isExpectContinueRefused(legacyRefused) {
		t.Fatal("expected compat heuristic to recognize legacy refused mock without metadata")
	}
	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			db := &mockMemDb{mocks: []*models.Mock{legacyRefused}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
			cli, _ := runDecodeHTTPClientServer(t, db, models.OutgoingOptions{})
			poison := &poisonBodyReader{}
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://127.0.0.1:9101/early", poison)
			req.ContentLength = 16
			req.Header.Set("Expect", "100-continue")
			resp, err := cli.Do(req)
			if err != nil {
				t.Fatalf("cli.Do: %v", err)
			}
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != 413 || string(b) != "legacy-413" || poison.reads.Load() != 0 {
				t.Fatalf("legacy heuristic failed: status=%d body=%q poisonReads=%d", resp.StatusCode, string(b), poison.reads.Load())
			}
		})
	}
}

// TestExpectContinue_OpenAtStop_DoesNotStampRefused verifies that an Expect:
// 100-continue exchange interrupted by recording stop (OpenAtStop fault) is not
// mislabeled with MetadataExpectContinueRefused.
func TestExpectContinue_OpenAtStop_DoesNotStampRefused(t *testing.T) {
	now := time.Now()
	head := []byte("POST /upload HTTP/1.1\r\nHost: 127.0.0.1:9101\r\nContent-Length: 16\r\nExpect: 100-continue\r\n\r\n")
	h := &HTTP{Logger: zaptest.NewLogger(t)}
	m, err := h.buildHTTPMock(context.Background(), &FinalHTTP{
		Req:              head,
		ReqTimestampMock: now,
		ResTimestampMock: now,
		ReqBodyOmitted:   true,
		Fault:            &models.Fault{OpenAtStop: true},
	}, 9101, "conn-open-at-stop", models.OutgoingOptions{})
	if err != nil {
		t.Fatalf("buildHTTPMock: %v", err)
	}
	if m.Spec.Metadata[models.MetadataExpectContinueRefused] != "" {
		t.Fatalf("OpenAtStop mock must not carry expect_continue_refused metadata; got %v", m.Spec.Metadata)
	}
}

// TestExpectContinue_AcceptedThenRefused_JSONAndChunked_PreservesOrder verifies
// recorded-order serving for both JSON bodies (where MatchBodyType would reject
// headers-only nil body in default mode) and chunked uploads recorded by
// recordV2 (where http.ReadRequest strips Transfer-Encoding on accepted mocks).
func TestExpectContinue_AcceptedThenRefused_JSONAndChunked_PreservesOrder(t *testing.T) {
	now := time.Now()
	t.Run("json_content_length", func(t *testing.T) {
		body := `{"part":1,"ok":true}`
		head := fmt.Sprintf("POST /json HTTP/1.1\r\nHost: 127.0.0.1:9101\r\nUser-Agent: Go-http-client/1.1\r\nContent-Type: application/json\r\nContent-Length: %d\r\nExpect: 100-continue\r\nAccept-Encoding: gzip\r\n\r\n", len(body))
		ms, err := recordExpectV2(t, func(sendReq, sendResp func([]byte, time.Time, time.Time), closeReq, closeResp func()) {
			sendReq([]byte(head), now, now)
			sendResp([]byte("HTTP/1.1 100 Continue\r\n\r\n"), now.Add(time.Millisecond), now.Add(time.Millisecond))
			sendReq([]byte(body), now.Add(2*time.Millisecond), now.Add(2*time.Millisecond))
			sendResp([]byte("HTTP/1.1 200 OK\r\nContent-Length: 8\r\n\r\naccepted"), now.Add(3*time.Millisecond), now.Add(3*time.Millisecond))
			sendReq([]byte(head), now.Add(4*time.Millisecond), now.Add(4*time.Millisecond))
			sendResp([]byte("HTTP/1.1 429 Too Many Requests\r\nConnection: close\r\nContent-Length: 7\r\n\r\nslowdwn"), now.Add(5*time.Millisecond), now.Add(5*time.Millisecond))
			closeResp()
			closeReq()
		})
		if err != nil || len(ms) != 2 {
			t.Fatalf("record failed: err=%v len=%d", err, len(ms))
		}
		ms[0].Name = "mock-json-acc"
		ms[1].Name = "mock-json-ref"
		for _, proven := range []string{"", "1"} {
			t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				db := &consumingPerTestMemDb{
					mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
					perTest:   []*models.Mock{ms[0], ms[1]},
				}
				cli, _ := runDecodeHTTPClientServer(t, db, models.OutgoingOptions{})
				var got []string
				for i := 0; i < 2; i++ {
					req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://127.0.0.1:9101/json", bytes.NewReader([]byte(body)))
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Expect", "100-continue")
					resp, derr := cli.Do(req)
					if derr != nil {
						t.Fatalf("call %d failed: %v", i, derr)
					}
					b, _ := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					got = append(got, fmt.Sprintf("%d %s", resp.StatusCode, string(b)))
				}
				if len(got) != 2 || got[0] != "200 accepted" || got[1] != "429 slowdwn" {
					t.Fatalf("json order mismatch: got %v, want [200 accepted, 429 slowdwn]", got)
				}
			})
		}
	})

	t.Run("chunked_recordv2", func(t *testing.T) {
		head := "POST /chunked HTTP/1.1\r\nHost: 127.0.0.1:9101\r\nUser-Agent: Go-http-client/1.1\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\nExpect: 100-continue\r\nAccept-Encoding: gzip\r\n\r\n"
		bodyJSON := `{"part":"ch"}`
		wireBody := fmt.Sprintf("%x\r\n%s\r\n0\r\n\r\n", len(bodyJSON), bodyJSON)
		ms, err := recordExpectV2(t, func(sendReq, sendResp func([]byte, time.Time, time.Time), closeReq, closeResp func()) {
			sendReq([]byte(head), now, now)
			sendResp([]byte("HTTP/1.1 100 Continue\r\n\r\n"), now.Add(time.Millisecond), now.Add(time.Millisecond))
			sendReq([]byte(wireBody), now.Add(2*time.Millisecond), now.Add(2*time.Millisecond))
			sendResp([]byte("HTTP/1.1 200 OK\r\nContent-Length: 8\r\n\r\naccepted"), now.Add(3*time.Millisecond), now.Add(3*time.Millisecond))
			sendReq([]byte(head), now.Add(4*time.Millisecond), now.Add(4*time.Millisecond))
			sendResp([]byte("HTTP/1.1 429 Too Many Requests\r\nConnection: close\r\nContent-Length: 7\r\n\r\nslowdwn"), now.Add(5*time.Millisecond), now.Add(5*time.Millisecond))
			closeResp()
			closeReq()
		})
		if err != nil || len(ms) != 2 {
			t.Fatalf("chunked record failed: err=%v len=%d", err, len(ms))
		}
		ms[0].Name = "mock-ch-acc"
		ms[1].Name = "mock-ch-ref"
		for _, proven := range []string{"", "1"} {
			t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				db := &consumingPerTestMemDb{
					mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
					perTest:   []*models.Mock{ms[0], ms[1]},
				}
				cli, _ := runDecodeHTTPClientServer(t, db, models.OutgoingOptions{})
				var got []string
				for i := 0; i < 2; i++ {
					req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://127.0.0.1:9101/chunked", io.NopCloser(strings.NewReader(bodyJSON)))
					req.ContentLength = -1 // force chunked Transfer-Encoding
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Expect", "100-continue")
					resp, derr := cli.Do(req)
					if derr != nil {
						t.Fatalf("chunked call %d failed: %v", i, derr)
					}
					b, _ := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					got = append(got, fmt.Sprintf("%d %s", resp.StatusCode, string(b)))
				}
				if len(got) != 2 || got[0] != "200 accepted" || got[1] != "429 slowdwn" {
					t.Fatalf("chunked order mismatch: got %v, want [200 accepted, 429 slowdwn]", got)
				}
			})
		}
	})
}

// TestExpectContinue_SigV4PayloadHash_ProvenMode verifies that under
// KEPLOY_PROVEN=1, S3/SigV4 Expect: 100-continue uploads carrying a 64-hex
// X-Amz-Content-Sha256 header match refused mocks before the body is read and
// preserve accepted-then-refused order.
func TestExpectContinue_SigV4PayloadHash_ProvenMode(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	body := []byte("0123456789abcdef")
	sum := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(sum[:])
	now := time.Now()

	t.Run("lone_refused_413", func(t *testing.T) {
		refused := newRefused413Mock("mock-s3-413", "http://127.0.0.1:9101/bucket/key", len(body), "too-big", true)
		refused.Spec.HTTPReq.Method = models.Method(http.MethodPut)
		refused.Spec.HTTPReq.Header["X-Amz-Content-Sha256"] = payloadHash
		db := &mockMemDb{mocks: []*models.Mock{refused}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
		cli, _ := runDecodeHTTPClientServer(t, db, models.OutgoingOptions{})
		poison := &poisonBodyReader{}
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPut, "http://127.0.0.1:9101/bucket/key", poison)
		req.ContentLength = int64(len(body))
		req.Header.Set("Expect", "100-continue")
		req.Header.Set("X-Amz-Content-Sha256", payloadHash)
		resp, err := cli.Do(req)
		if err != nil {
			t.Fatalf("cli.Do: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 413 || string(b) != "too-big" || poison.reads.Load() != 0 {
			t.Fatalf("sigv4 lone refusal failed: status=%d body=%q poisonReads=%d", resp.StatusCode, string(b), poison.reads.Load())
		}
	})

	t.Run("accepted_then_refused", func(t *testing.T) {
		accepted := &models.Mock{
			Version: models.GetVersion(),
			Name:    "mock-s3-acc",
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": models.HTTPClient},
				ReqTimestampMock: now,
				ResTimestampMock: now.Add(time.Millisecond),
				HTTPReq: &models.HTTPReq{
					Method: models.Method(http.MethodPut), ProtoMajor: 1, ProtoMinor: 1,
					URL:    "http://127.0.0.1:9101/bucket/key",
					Header: map[string]string{"Host": "127.0.0.1:9101", "Content-Length": "16", "Expect": "100-continue", "X-Amz-Content-Sha256": payloadHash, "User-Agent": "Go-http-client/1.1", "Accept-Encoding": "gzip"},
					Body:   string(body),
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200, StatusMessage: "OK", ProtoMajor: 1, ProtoMinor: 1,
					Header: map[string]string{"Content-Length": "8"}, Body: "accepted",
				},
			},
		}
		refused := newRefused413Mock("mock-s3-ref", "http://127.0.0.1:9101/bucket/key", len(body), "slowdwn", true)
		refused.Spec.ReqTimestampMock = now.Add(10 * time.Millisecond)
		refused.Spec.ResTimestampMock = now.Add(11 * time.Millisecond)
		refused.Spec.HTTPReq.Method = models.Method(http.MethodPut)
		refused.Spec.HTTPReq.Header["X-Amz-Content-Sha256"] = payloadHash
		refused.Spec.HTTPResp.StatusCode = 429
		refused.Spec.HTTPResp.StatusMessage = "Too Many Requests"

		db := &consumingPerTestMemDb{
			mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
			perTest:   []*models.Mock{accepted, refused},
		}
		cli, _ := runDecodeHTTPClientServer(t, db, models.OutgoingOptions{})
		var got []string
		for i := 0; i < 2; i++ {
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodPut, "http://127.0.0.1:9101/bucket/key", bytes.NewReader(body))
			req.Header.Set("Expect", "100-continue")
			req.Header.Set("X-Amz-Content-Sha256", payloadHash)
			resp, err := cli.Do(req)
			if err != nil {
				t.Fatalf("call %d failed: %v", i, err)
			}
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			got = append(got, fmt.Sprintf("%d %s", resp.StatusCode, string(b)))
		}
		if len(got) != 2 || got[0] != "200 accepted" || got[1] != "429 slowdwn" {
			t.Fatalf("sigv4 order mismatch: got %v, want [200 accepted, 429 slowdwn]", got)
		}
	})

	t.Run("different_payload_hash_does_not_match_refusal", func(t *testing.T) {
		// Under the shared header rule, X-Amz-Content-Sha256 is a non-meaning
		// header whose changed value ranks instead of refusing when sole
		// candidate, whereas a changed request-meaning header (X-Amz-Copy-Source)
		// still refuses the 413 mock.
		otherSum := sha256.Sum256([]byte("different-s3-obj"))
		otherHash := hex.EncodeToString(otherSum[:])
		refused := newRefused413Mock("mock-s3-ref-only", "http://127.0.0.1:9101/bucket/key", len(body), "too-big", true)
		refused.Spec.ReqTimestampMock = now
		refused.Spec.ResTimestampMock = now.Add(time.Millisecond)
		refused.Spec.HTTPReq.Method = models.Method(http.MethodPut)
		refused.Spec.HTTPReq.Header["X-Amz-Content-Sha256"] = payloadHash
		db := &mockMemDb{mocks: []*models.Mock{refused}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
		cli, _ := runDecodeHTTPClientServer(t, db, models.OutgoingOptions{})
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPut, "http://127.0.0.1:9101/bucket/key", bytes.NewReader([]byte("different-s3-obj")))
		req.Header.Set("Expect", "100-continue")
		req.Header.Set("X-Amz-Content-Sha256", otherHash)
		resp, err := cli.Do(req)
		if err != nil {
			t.Fatalf("cli.Do: %v", err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 413 {
			t.Fatalf("non-meaning X-Amz-Content-Sha256 value change should serve sole 413 refusal under shared header rule; got status=%d", resp.StatusCode)
		}

		// Request-meaning header change (X-Amz-Copy-Source) must still refuse the 413 mock.
		refMeaning := newRefused413Mock("mock-s3-ref-copy", "http://127.0.0.1:9101/bucket/key", len(body), "too-big", true)
		refMeaning.Spec.ReqTimestampMock = now
		refMeaning.Spec.ResTimestampMock = now.Add(time.Millisecond)
		refMeaning.Spec.HTTPReq.Method = models.Method(http.MethodPut)
		refMeaning.Spec.HTTPReq.Header["X-Amz-Copy-Source"] = "/src/a"
		db2 := &mockMemDb{mocks: []*models.Mock{refMeaning}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
		cli2, _ := runDecodeHTTPClientServer(t, db2, models.OutgoingOptions{})
		req2, _ := http.NewRequestWithContext(context.Background(), http.MethodPut, "http://127.0.0.1:9101/bucket/key", bytes.NewReader([]byte("different-s3-obj")))
		req2.Header.Set("Expect", "100-continue")
		req2.Header.Set("X-Amz-Copy-Source", "/src/b")
		resp2, err := cli2.Do(req2)
		if err != nil {
			t.Fatalf("cli2.Do: %v", err)
		}
		_, _ = io.ReadAll(resp2.Body)
		_ = resp2.Body.Close()
		if resp2.StatusCode == 413 {
			t.Fatalf("different request-meaning X-Amz-Copy-Source must not match the refused 413 mock; got status=%d", resp2.StatusCode)
		}
	})
}

func TestExpectContinue_DrainPendingRefusedBodyV2_NewlineAndOverflowChunk(t *testing.T) {
	t.Parallel()
	t1 := time.Date(2026, 12, 4, 12, 0, 1, 0, time.UTC)
	t2 := time.Date(2026, 12, 4, 12, 0, 2, 0, time.UTC)

	t.Run("newline-bounded probe leaves remaining header lines in stream", func(t *testing.T) {
		ch := make(chan fakeconn.Chunk, 4)
		ch <- fakeconn.Chunk{Bytes: []byte("GE"), ConnSeq: 10, ReadAt: t1}
		ch <- fakeconn.Chunk{Bytes: []byte("T /a HTTP/1.1\r\nHost: upstream\r\n\r\n"), ConnSeq: 11, ReadAt: t2}
		close(ch)
		fc := fakeconn.New(ch, nil, nil)

		carry, first, hasFirst, err := drainPendingRefusedBodyV2(fc, refusedExpectBodyFraming{contentLength: 16})
		if err != nil {
			t.Fatalf("drainPendingRefusedBodyV2: %v", err)
		}
		if !hasFirst || first.ConnSeq != 10 {
			t.Fatalf("first chunk = (%v, seq=%d), want (true, 10)", hasFirst, first.ConnSeq)
		}
		if string(carry) != "GET /a HTTP/1.1\r\n" {
			t.Fatalf("carry = %q, want only request line through first LF", string(carry))
		}
		rest, err := io.ReadAll(fc)
		if err != nil {
			t.Fatalf("ReadAll remaining: %v", err)
		}
		if string(rest) != "Host: upstream\r\n\r\n" {
			t.Fatalf("remaining stream = %q, want Host header untouched", string(rest))
		}
	})

	t.Run("overflowing Content-Length body stamps next request with overflow chunk", func(t *testing.T) {
		ch := make(chan fakeconn.Chunk, 4)
		ch <- fakeconn.Chunk{Bytes: []byte("GE"), ConnSeq: 10, ReadAt: t1}
		ch <- fakeconn.Chunk{Bytes: []byte("abGET /next HTTP/1.1\r\nHost: upstream\r\n\r\n"), ConnSeq: 20, ReadAt: t2}
		close(ch)
		fc := fakeconn.New(ch, nil, nil)

		carry, first, hasFirst, err := drainPendingRefusedBodyV2(fc, refusedExpectBodyFraming{contentLength: 4})
		if err != nil {
			t.Fatalf("drainPendingRefusedBodyV2: %v", err)
		}
		if !hasFirst || first.ConnSeq != 20 || !first.ReadAt.Equal(t2) {
			t.Fatalf("overflow first chunk = (%v, seq=%d, at=%v), want (true, 20, %v)", hasFirst, first.ConnSeq, first.ReadAt, t2)
		}
		if string(carry) != "GET /next HTTP/1.1\r\n" {
			t.Fatalf("carry = %q, want next request line", string(carry))
		}
	})
}

func TestExpectContinue_RecordV2_CarriedRequestFloorsStaleDestFrame(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 4, 13, 0, 0, 0, time.UTC)
	cCh := make(chan fakeconn.Chunk, 8)
	dCh := make(chan fakeconn.Chunk, 8)
	// Exchange 1: Expect: 100-continue with CL=4, refused keep-alive.
	cCh <- fakeconn.Chunk{Bytes: []byte("POST /upload HTTP/1.1\r\nHost: upstream\r\nContent-Length: 4\r\nExpect: 100-continue\r\n\r\n"), ConnSeq: 1, ReadAt: t0}
	dCh <- fakeconn.Chunk{Bytes: []byte("HTTP/1.1 413 Request Entity Too Large\r\nContent-Length: 0\r\n\r\n"), ConnSeq: 2, ReadAt: t0.Add(time.Millisecond)}
	// Post-refusal body "GEab" spans seq 10 and seq 20, with next request glued in seq 20.
	cCh <- fakeconn.Chunk{Bytes: []byte("GE"), ConnSeq: 10, ReadAt: t0.Add(2 * time.Millisecond)}
	// Stale/unasked server frame at seq 15 (before carried request's seq 20) must be dropped by FloorAt(20).
	dCh <- fakeconn.Chunk{Bytes: []byte("HTTP/1.1 500 Internal Server Error\r\nContent-Length: 5\r\n\r\nstale"), ConnSeq: 15, ReadAt: t0.Add(3 * time.Millisecond)}
	cCh <- fakeconn.Chunk{Bytes: []byte("abGET /next HTTP/1.1\r\nHost: upstream\r\n\r\n"), ConnSeq: 20, ReadAt: t0.Add(4 * time.Millisecond)}
	dCh <- fakeconn.Chunk{Bytes: []byte("HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\ngood"), ConnSeq: 25, ReadAt: t0.Add(5 * time.Millisecond)}
	close(cCh)
	close(dCh)

	mocks := make(chan *models.Mock, 8)
	sess := &supervisor.Session{
		ClientStream: fakeconn.New(cCh, nil, nil),
		DestStream:   fakeconn.New(dCh, nil, nil),
		Mocks:        mocks,
		Logger:       zaptest.NewLogger(t),
		ClientConnID: "c1",
		DestConnID:   "d1",
		Ctx:          context.Background(),
	}
	h := &HTTP{Logger: zaptest.NewLogger(t)}
	if err := h.recordV2(context.Background(), sess); err != nil {
		t.Fatalf("recordV2: %v", err)
	}
	var got []*models.Mock
	for len(mocks) > 0 {
		got = append(got, <-mocks)
	}
	if len(got) != 2 {
		t.Fatalf("recorded %d mocks, want 2", len(got))
	}
	if got[1].Spec.HTTPResp.StatusCode != 200 || got[1].Spec.HTTPResp.Body != "good" {
		t.Fatalf("second mock paired stale response: status=%d body=%q", got[1].Spec.HTTPResp.StatusCode, got[1].Spec.HTTPResp.Body)
	}
	if !got[1].Spec.ReqTimestampMock.Equal(t0.Add(4 * time.Millisecond)) {
		t.Fatalf("second mock ReqTimestampMock = %v, want overflow chunk time %v", got[1].Spec.ReqTimestampMock, t0.Add(4*time.Millisecond))
	}
}

func TestExpectContinue_NextRequestAfterRefusal_MultiReadCLWithGluedNext(t *testing.T) {
	t.Parallel()
	client, server := net.Pipe()
	defer func() { _ = client.Close(); _ = server.Close() }()

	go func() {
		_, _ = client.Write([]byte("012345"))
		time.Sleep(25 * time.Millisecond)
		_, _ = client.Write([]byte("6789GET /after HTTP/1.1\r\nHost: upstream\r\n\r\n"))
		_ = client.Close()
	}()

	refusedHead := []byte("POST /upload HTTP/1.1\r\nHost: upstream\r\nContent-Length: 10\r\nExpect: 100-continue\r\n\r\n")
	got, err := nextRequestAfterRefusal(context.Background(), zap.NewNop(), server, refusedHead)
	if err != nil {
		t.Fatalf("nextRequestAfterRefusal: %v", err)
	}
	want := "GET /after HTTP/1.1\r\nHost: upstream\r\n\r\n"
	if string(got) != want {
		t.Fatalf("nextRequestAfterRefusal = %q, want %q", string(got), want)
	}
}

type hitCountMockDb struct {
	*mockMemDb
	hits map[string]uint64
}

func (db *hitCountMockDb) SessionMockHitCounts() map[string]uint64 {
	return db.hits
}

func TestExpectContinue_ReplayOrderAndSessionHitCounts(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 4, 14, 0, 0, 0, time.UTC)
	perTestMock := &models.Mock{
		Name: "pt-1",
		Spec: models.MockSpec{ReqTimestampMock: now.Add(10 * time.Second)},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimePerTest,
		},
	}
	sessionMock := &models.Mock{
		Name: "sess-1",
		Spec: models.MockSpec{ReqTimestampMock: now},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimeSession,
		},
	}
	if !precedesInReplayOrder(perTestMock, sessionMock, nil) {
		t.Fatalf("per-test mock must precede session mock regardless of timestamp")
	}
	if precedesInReplayOrder(sessionMock, perTestMock, nil) {
		t.Fatalf("session mock must not precede per-test mock even with earlier timestamp")
	}
	own := func(m *models.Mock) bool { return m == perTestMock }
	if !precedesInReplayOrder(perTestMock, sessionMock, own) || precedesInReplayOrder(sessionMock, perTestMock, own) {
		t.Fatalf("open-test owned mock must precede unowned mock")
	}

	accepted := &models.Mock{
		Version: models.GetVersion(),
		Name:    "sess-acc",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": models.HTTPClient},
			ReqTimestampMock: now,
			ResTimestampMock: now.Add(time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: models.Method(http.MethodPost), ProtoMajor: 1, ProtoMinor: 1,
				URL:    "http://127.0.0.1:9101/upload",
				Header: map[string]string{"Host": "127.0.0.1:9101", "Content-Length": "13", "Expect": "100-continue"},
				Body:   `{"a":"hello"}`,
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, StatusMessage: "OK", Header: map[string]string{"Content-Length": "2"}, Body: "ok"},
		},
	}
	refused := newRefused413Mock("sess-ref", "http://127.0.0.1:9101/upload", 13, "too-big", true)
	refused.Spec.ReqTimestampMock = now.Add(5 * time.Millisecond)
	refused.Spec.ResTimestampMock = now.Add(6 * time.Millisecond)

	rawReq := []byte("POST /upload HTTP/1.1\r\nHost: 127.0.0.1:9101\r\nContent-Length: 13\r\nExpect: 100-continue\r\n\r\n")
	h := &HTTP{Logger: zap.NewNop()}
	u, _ := url.Parse("http://127.0.0.1:9101/upload")
	in := &req{
		method: http.MethodPost,
		url:    u,
		header: http.Header{"Host": {"127.0.0.1:9101"}, "Content-Length": {"13"}, "Expect": {"100-continue"}},
		raw:    rawReq,
	}
	pool := []*models.Mock{accepted, refused}
	strict := h.newStrictNoise(nil, nil, nil)

	refusedCtx := context.WithValue(context.Background(), expectContinueRefusedOnlyKey{}, true)
	dbEqual := &hitCountMockDb{mockMemDb: &mockMemDb{}, hits: map[string]uint64{"sess-acc": 0, "sess-ref": 0}}
	if !h.hasEarlierAcceptedExpectCandidate(refusedCtx, dbEqual, in, pool, refused, nil, nil, nil, strict, false) {
		t.Fatalf("equal hit counts: earlier accepted session mock must preempt refused mock")
	}

	dbSpent := &hitCountMockDb{mockMemDb: &mockMemDb{}, hits: map[string]uint64{"sess-acc": 1, "sess-ref": 0}}
	if h.hasEarlierAcceptedExpectCandidate(refusedCtx, dbSpent, in, pool, refused, nil, nil, nil, strict, false) {
		t.Fatalf("higher hit count on accepted session mock: must not preempt refused mock")
	}
}

type onceChainMockDb struct {
	*mockMemDb
	links map[string]integrations.OnceLink
}

func (db *onceChainMockDb) OnceLink(mock string) (integrations.OnceLink, bool) {
	l, ok := db.links[mock]
	return l, ok
}

func TestDecodeHTTP_ExpectContinueRefused_CarriesOnceChainToNextCall(t *testing.T) {
	t.Parallel()
	if !provenswitch.On() {
		// OnceChainOnConn forwarding runs under KEPLOY_PROVEN=1.
		return
	}
	now := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)

	refused := newRefused413Mock("chain-ref-1", "http://127.0.0.1:9102/upload", 13, "too-big", false)
	refused.Spec.ReqTimestampMock = now
	refused.Spec.ResTimestampMock = now.Add(time.Millisecond)
	refused.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:9102", "Content-Length": "13", "Expect": "100-continue"}
	refused.Spec.HTTPResp.Header["Connection"] = "keep-alive"

	otherStatus := &models.Mock{
		Version: models.GetVersion(),
		Name:    "status-other",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": models.HTTPClient},
			ReqTimestampMock: now.Add(2 * time.Millisecond),
			ResTimestampMock: now.Add(3 * time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: models.Method(http.MethodGet), ProtoMajor: 1, ProtoMinor: 1,
				URL:    "http://127.0.0.1:9102/status",
				Header: map[string]string{"Host": "127.0.0.1:9102"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200, StatusMessage: "OK",
				Header: map[string]string{"Content-Length": "5", "Connection": "keep-alive"},
				Body:   "wrong",
			},
		},
	}
	chainedStatus := &models.Mock{
		Version: models.GetVersion(),
		Name:    "status-chained",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": models.HTTPClient},
			ReqTimestampMock: now.Add(4 * time.Millisecond),
			ResTimestampMock: now.Add(5 * time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: models.Method(http.MethodGet), ProtoMajor: 1, ProtoMinor: 1,
				URL:    "http://127.0.0.1:9102/status",
				Header: map[string]string{"Host": "127.0.0.1:9102"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200, StatusMessage: "OK",
				Header: map[string]string{"Content-Length": "7", "Connection": "close"},
				Body:   "chained",
			},
		},
	}

	db := &onceChainMockDb{
		mockMemDb: &mockMemDb{
			mocks:                  []*models.Mock{refused, otherStatus, chainedStatus},
			deleteFilteredReturn:   true,
			updateUnFilteredReturn: true,
		},
		links: map[string]integrations.OnceLink{
			"chain-ref-1": {Series: "upload-series", First: true, Next: "status-chained"},
		},
	}

	h := &HTTP{Logger: zaptest.NewLogger(t)}
	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})

	dstCfg := &models.ConditionalDstCfg{Addr: "127.0.0.1:9102", Port: 9102}
	reqBuf := []byte("POST /upload HTTP/1.1\r\nHost: 127.0.0.1:9102\r\nContent-Length: 13\r\nExpect: 100-continue\r\n\r\n")
	done := make(chan error, 1)
	go func() {
		done <- h.decodeHTTP(context.Background(), reqBuf, server, dstCfg, db, models.OutgoingOptions{})
	}()

	br := bufio.NewReader(client)
	resp1, err := http.ReadResponse(br, &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatalf("read 413 response: %v", err)
	}
	_, _ = io.ReadAll(resp1.Body)
	_ = resp1.Body.Close()
	if resp1.StatusCode != 413 {
		t.Fatalf("first response status = %d, want 413", resp1.StatusCode)
	}

	if _, err := client.Write([]byte("GET /status HTTP/1.1\r\nHost: 127.0.0.1:9102\r\n\r\n")); err != nil {
		t.Fatalf("write follow-up GET: %v", err)
	}
	resp2, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read chained GET response: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	_ = client.Close()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("decodeHTTP returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("decodeHTTP did not exit after connection close")
	}

	if string(body2) != "chained" {
		t.Fatalf("follow-up response body = %q, want %q (refused serve must advance once chain)", string(body2), "chained")
	}
}

type backgroundExpectMockDb struct {
	*mockMemDb
	bg []*models.Mock
}

func (db *backgroundExpectMockDb) Background(kind models.Kind) []*models.Mock {
	if kind != models.HTTP {
		return nil
	}
	return db.bg
}

func (db *backgroundExpectMockDb) SpentBackground(models.Kind) []*models.Mock {
	return nil
}

func (db *backgroundExpectMockDb) BackgroundCursor() (integrations.MockCursor, bool) {
	return nil, true
}

func TestExpectContinueRefused_S12BackgroundYieldsToEarlierPrimaryAccepted(t *testing.T) {
	t.Parallel()
	if provenswitch.On() {
		// S12Background fallback runs only when KEPLOY_PROVEN is unset.
		return
	}
	now := time.Date(2026, 12, 4, 15, 5, 0, 0, time.UTC)

	makeAccepted := func(name string) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": models.HTTPClient},
				ReqTimestampMock: now,
				ResTimestampMock: now.Add(time.Millisecond),
				HTTPReq: &models.HTTPReq{
					Method: models.Method(http.MethodPost), ProtoMajor: 1, ProtoMinor: 1,
					URL:    "http://127.0.0.1:9103/upload",
					Header: map[string]string{"Host": "127.0.0.1:9103", "Content-Length": "13", "Expect": "100-continue"},
					Body:   `{"a":"hello"}`,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200, StatusMessage: "OK",
					Header: map[string]string{"Content-Length": "2"},
					Body:   "ok",
				},
			},
		}
	}
	makeBgRefused := func(name string) *models.Mock {
		m := newRefused413Mock(name, "http://127.0.0.1:9103/upload", 13, "too-big", false)
		m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:9103", "Content-Length": "13", "Expect": "100-continue"}
		m.Spec.ReqTimestampMock = now.Add(5 * time.Millisecond)
		m.Spec.ResTimestampMock = now.Add(6 * time.Millisecond)
		return m
	}

	rawReq := []byte("POST /upload HTTP/1.1\r\nHost: 127.0.0.1:9103\r\nContent-Length: 13\r\nExpect: 100-continue\r\n\r\n")
	u, _ := url.Parse("http://127.0.0.1:9103/upload")
	in := &req{
		method: http.MethodPost,
		url:    u,
		header: http.Header{"Host": {"127.0.0.1:9103"}, "Content-Length": {"13"}, "Expect": {"100-continue"}},
		raw:    rawReq,
	}
	refusedCtx := context.WithValue(context.Background(), expectContinueRefusedOnlyKey{}, true)
	h := &HTTP{Logger: zaptest.NewLogger(t)}

	t.Run("control_background_refused_matches_without_earlier_primary", func(t *testing.T) {
		db := &backgroundExpectMockDb{
			mockMemDb: &mockMemDb{deleteFilteredReturn: true},
			bg:        []*models.Mock{makeBgRefused("bg-ref")},
		}
		ok, stub, _, err := h.match(refusedCtx, in, db, nil, nil, nil, false, false, false, false, false)
		if err != nil {
			t.Fatalf("match error: %v", err)
		}
		if !ok || stub == nil || stub.Name != "bg-ref" {
			t.Fatalf("control: background refused mock must match when no earlier primary accepted upload exists, got ok=%v stub=%v", ok, stub)
		}
	})

	t.Run("no_primary_refused_mocks_fallback", func(t *testing.T) {
		db := &backgroundExpectMockDb{
			mockMemDb: &mockMemDb{mocks: []*models.Mock{makeAccepted("pri-acc")}, deleteFilteredReturn: true},
			bg:        []*models.Mock{makeBgRefused("bg-ref")},
		}
		ok, stub, _, err := h.match(refusedCtx, in, db, nil, nil, nil, false, false, false, false, false)
		if err != nil {
			t.Fatalf("match error: %v", err)
		}
		if ok || stub != nil {
			t.Fatalf("background refused mock must yield to earlier primary accepted upload, got ok=%v stub=%v", ok, stub)
		}
	})

	t.Run("primary_refused_miss_then_background_fallback", func(t *testing.T) {
		otherRef := newRefused413Mock("pri-other-ref", "http://127.0.0.1:9103/different", 13, "other", false)
		otherRef.Spec.HTTPReq.Header["Host"] = "127.0.0.1:9103"
		otherRef.Spec.ReqTimestampMock = now.Add(10 * time.Millisecond)
		otherRef.Spec.ResTimestampMock = now.Add(11 * time.Millisecond)

		db := &backgroundExpectMockDb{
			mockMemDb: &mockMemDb{mocks: []*models.Mock{makeAccepted("pri-acc"), otherRef}, deleteFilteredReturn: true},
			bg:        []*models.Mock{makeBgRefused("bg-ref")},
		}
		ok, stub, _, err := h.match(refusedCtx, in, db, nil, nil, nil, false, false, false, false, false)
		if err != nil {
			t.Fatalf("match error: %v", err)
		}
		if ok || stub != nil {
			t.Fatalf("background refused fallback after primary miss must yield to earlier primary accepted upload, got ok=%v stub=%v", ok, stub)
		}
	})
}

func TestExpectContinueRefused_StrictOrderingHookRequiresExactHeaderMatch(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 4, 15, 10, 0, 0, time.UTC)

	earlierAccepted := &models.Mock{
		Version: models.GetVersion(),
		Name:    "acc-alpha",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": models.HTTPClient},
			ReqTimestampMock: now,
			ResTimestampMock: now.Add(time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: models.Method(http.MethodPost), ProtoMajor: 1, ProtoMinor: 1,
				URL: "http://127.0.0.1:9104/upload",
				Header: map[string]string{
					"Host":           "127.0.0.1:9104",
					"Content-Length": "13",
					"Expect":         "100-continue",
					"User-Agent":     "client-alpha",
				},
				Body: `{"a":"hello"}`,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200, StatusMessage: "OK",
				Header: map[string]string{"Content-Length": "2"},
				Body:   "ok",
			},
		},
	}
	laterRefused := newRefused413Mock("ref-beta", "http://127.0.0.1:9104/upload", 13, "too-big", false)
	laterRefused.Spec.HTTPReq.Header = map[string]string{
		"Host":           "127.0.0.1:9104",
		"Content-Length": "13",
		"Expect":         "100-continue",
		"User-Agent":     "client-beta",
	}
	laterRefused.Spec.ReqTimestampMock = now.Add(5 * time.Millisecond)
	laterRefused.Spec.ResTimestampMock = now.Add(6 * time.Millisecond)

	rawReq := []byte("POST /upload HTTP/1.1\r\nHost: 127.0.0.1:9104\r\nContent-Length: 13\r\nExpect: 100-continue\r\nUser-Agent: client-beta\r\n\r\n")
	u, _ := url.Parse("http://127.0.0.1:9104/upload")
	in := &req{
		method: http.MethodPost,
		url:    u,
		header: http.Header{
			"Host":           {"127.0.0.1:9104"},
			"Content-Length": {"13"},
			"Expect":         {"100-continue"},
			"User-Agent":     {"client-beta"},
		},
		raw: rawReq,
	}
	pool := []*models.Mock{earlierAccepted, laterRefused}
	db := &mockMemDb{mocks: pool, deleteFilteredReturn: true, updateUnFilteredReturn: true}
	h := &HTTP{Logger: zaptest.NewLogger(t)}
	strict := h.newStrictNoise(nil, nil, nil)

	refusedCtx := context.WithValue(context.Background(), expectContinueRefusedOnlyKey{}, true)
	// Direct hook verification (runs in both default and KEPLOY_PROVEN=1):
	// earlierAccepted matches laxly (same method/URL/header keys, User-Agent
	// ignored by nonNoiseHeaderMismatches) but fails strictHeadDiff on
	// User-Agent, so useStrict=true allows claiming laterRefused while
	// useStrict=false defers it.
	strictCtx := h.withRefusedExpectOrderHook(refusedCtx, db, in, pool, nil, nil, nil, strict, true)
	if allow := beforeClaimHook(strictCtx); allow == nil || !allow(laterRefused) {
		t.Fatalf("useStrict=true hook must allow claiming laterRefused when earlier accepted mock differs on User-Agent")
	}
	laxCtx := h.withRefusedExpectOrderHook(refusedCtx, db, in, pool, nil, nil, nil, strict, false)
	if allow := beforeClaimHook(laxCtx); allow == nil || allow(laterRefused) {
		t.Fatalf("useStrict=false hook expected to defer laterRefused when earlier accepted mock matches lax schema")
	}

	if provenswitch.On() {
		ok, stub, _, err := h.match(refusedCtx, in, db, nil, nil, nil, false, false, false, false, false)
		if err != nil {
			t.Fatalf("match error in proven mode: %v", err)
		}
		if !ok || stub == nil || stub.Name != "ref-beta" {
			t.Fatalf("proven mode must serve ref-beta when earlier accepted mock differs on User-Agent, got ok=%v stub=%v", ok, stub)
		}
	}
}

func TestExpectContinue_RecordV2_ErrClosedMidPostRefusalDrainEndsCleanly(t *testing.T) {
	t.Parallel()
	h := &HTTP{Logger: zaptest.NewLogger(t)}
	sess, sendReq, _, sendResp, closeResp, mocks := newTestSession(t)

	t0 := time.Date(2026, 12, 4, 15, 15, 0, 0, time.UTC)
	sendReq([]byte("POST /upload HTTP/1.1\r\nHost: upstream\r\nContent-Length: 100\r\nExpect: 100-continue\r\n\r\n"), t0, t0)
	sendResp([]byte("HTTP/1.1 413 Payload Too Large\r\nContent-Length: 7\r\nConnection: close\r\n\r\ntoo-big"), t0.Add(time.Millisecond), t0.Add(time.Millisecond))
	// Partial trailing body followed by an abrupt Close() (fakeconn.ErrClosed, not io.EOF).
	sendReq([]byte("0123456789"), t0.Add(2*time.Millisecond), t0.Add(2*time.Millisecond))
	_ = sess.ClientStream.Close()
	closeResp()

	done := make(chan error, 1)
	go func() { done <- h.recordV2(context.Background(), sess) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("recordV2 returned error on fakeconn.ErrClosed mid-drain: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("recordV2 timed out")
	}
	var got []*models.Mock
	for len(mocks) > 0 {
		got = append(got, <-mocks)
	}
	if len(got) != 1 || got[0].Spec.HTTPResp.StatusCode != 413 {
		t.Fatalf("recorded mocks = %d, want 1 refused 413 mock", len(got))
	}
}
