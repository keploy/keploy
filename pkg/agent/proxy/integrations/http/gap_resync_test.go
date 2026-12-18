package http

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type gapTestEvent struct {
	exchange string
	reason   string
}

func runHTTP1GapRecordV2(t *testing.T, clientChunks, destChunks []fakeconn.Chunk) ([]*models.Mock, []gapTestEvent, []observer.LoggedEntry, error) {
	t.Helper()
	supervisor.ResetLeftOutWarningsForTest()

	core, logs := observer.New(zap.DebugLevel)
	logger := zap.New(core)

	clientCh := make(chan fakeconn.Chunk, len(clientChunks)+1)
	for _, c := range clientChunks {
		clientCh <- c
	}
	close(clientCh)

	destCh := make(chan fakeconn.Chunk, len(destChunks)+1)
	for _, c := range destChunks {
		destCh <- c
	}
	close(destCh)

	var leftOut []gapTestEvent
	ctx := supervisor.WithLeftOutHook(context.Background(), func(_ models.Kind, exchange, reason string) {
		leftOut = append(leftOut, gapTestEvent{exchange: exchange, reason: reason})
	})

	mocksCh := make(chan *models.Mock, 32)
	sess := &supervisor.Session{
		ClientStream: fakeconn.New(clientCh,
			&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000},
			&net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 8080}),
		DestStream: fakeconn.New(destCh,
			&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000},
			&net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 8080}),
		Mocks:        mocksCh,
		Logger:       logger,
		ClientConnID: "gap-test-conn",
		DestConnID:   "gap-test-conn-dst",
		Ctx:          ctx,
		Opts: models.OutgoingOptions{
			DstCfg: &models.ConditionalDstCfg{Addr: "backend.local:8080", Port: 8080},
		},
	}

	h := New(logger).(*HTTP)
	err := h.recordV2(ctx, sess)
	close(mocksCh)

	var mocks []*models.Mock
	for m := range mocksCh {
		mocks = append(mocks, m)
	}
	return mocks, leftOut, logs.All(), err
}

func makeGapChunk(dir fakeconn.Direction, seqNo uint64, connSeq uint32, at time.Time, payload string) fakeconn.Chunk {
	return fakeconn.Chunk{
		Dir:       dir,
		SeqNo:     seqNo,
		ConnSeq:   connSeq,
		ReadAt:    at,
		WrittenAt: at,
		Bytes:     []byte(payload),
	}
}

func TestHTTPImplementsGapResyncCapable(t *testing.T) {
	h := New(zap.NewNop())
	gr, ok := any(h).(integrations.GapResyncCapable)
	if !ok || !gr.CanResyncAfterGap() {
		t.Fatalf("HTTP parser must implement integrations.GapResyncCapable and return true (ok=%v)", ok)
	}
}

func TestRecordV2_ResponseGapRealignsKeepAliveViaConnSeqAndNamesLostExchange(t *testing.T) {
	base := time.Now().Add(-time.Second)

	req1 := "POST /v1/config/bulk?api_key=secret-token-xyz HTTP/1.1\r\n" +
		"Host: backend.local:8080\r\n" +
		"Authorization: Bearer super-secret-jwt\r\n" +
		"Content-Length: 17\r\n\r\n" +
		`{"token":"body1"}`
	req2 := "GET /v1/refresh HTTP/1.1\r\nHost: backend.local:8080\r\n\r\n"
	req3 := "GET /v1/status HTTP/1.1\r\nHost: backend.local:8080\r\n\r\n"

	// Response 1 has Content-Length: 1000, receives head + part of body, then
	// hits a capture hole (SeqNo jumps 1 -> 3), followed by post-hole residue
	// still belonging to Response 1 (ConnSeq < req2Seq), then clean Response 2
	// and Response 3.
	resp1Part1 := "HTTP/1.1 200 OK\r\nContent-Length: 1000\r\n\r\n" + strings.Repeat("A", 100)
	resp1Residue := strings.Repeat("B", 200)
	resp2 := "HTTP/1.1 200 OK\r\nContent-Length: 10\r\n\r\nrefresh-ok"
	resp3 := "HTTP/1.1 200 OK\r\nContent-Length: 9\r\n\r\nstatus-ok"

	const c1 uint32 = 1000
	c1Part1 := c1 + uint32(len(resp1Part1))
	const c2 uint32 = 2041 // after all of resp1 (41-byte head + 1000-byte body)
	c2End := c2 + uint32(len(resp2))
	c3End := c2End + uint32(len(resp3))

	clientChunks := []fakeconn.Chunk{
		makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, req1),
		makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(30*time.Millisecond), req2),
		makeGapChunk(fakeconn.FromClient, 3, kernelReqSeq(c2End), base.Add(60*time.Millisecond), req3),
	}
	destChunks := []fakeconn.Chunk{
		makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1Part1), base.Add(10*time.Millisecond), resp1Part1),
		// SeqNo 2 dropped (capture hole mid-response 1).
		makeGapChunk(fakeconn.FromDest, 3, kernelRespSeq(c2), base.Add(20*time.Millisecond), resp1Residue),
		makeGapChunk(fakeconn.FromDest, 4, kernelRespSeq(c2End), base.Add(40*time.Millisecond), resp2),
		makeGapChunk(fakeconn.FromDest, 5, kernelRespSeq(c3End), base.Add(70*time.Millisecond), resp3),
	}

	mocks, leftOut, logs, err := runHTTP1GapRecordV2(t, clientChunks, destChunks)
	if err != nil {
		t.Fatalf("recordV2 returned unexpected error after keep-alive re-align: %v", err)
	}
	if len(mocks) != 2 {
		t.Fatalf("recorded %d mocks, want 2 (exchanges 2 & 3 only; exchange 1 voided)", len(mocks))
	}
	if mocks[0].Spec.HTTPReq.URL != "/v1/refresh" || mocks[0].Spec.HTTPResp.Body != "refresh-ok" {
		t.Fatalf("mock[0] = (%s, %q), want (/v1/refresh, refresh-ok)", mocks[0].Spec.HTTPReq.URL, mocks[0].Spec.HTTPResp.Body)
	}
	if mocks[1].Spec.HTTPReq.URL != "/v1/status" || mocks[1].Spec.HTTPResp.Body != "status-ok" {
		t.Fatalf("mock[1] = (%s, %q), want (/v1/status, status-ok)", mocks[1].Spec.HTTPReq.URL, mocks[1].Spec.HTTPResp.Body)
	}

	if len(leftOut) != 1 {
		t.Fatalf("leftOut = %+v, want exactly 1 named lost exchange", leftOut)
	}
	if leftOut[0].exchange != "POST backend.local:8080/v1/config/bulk" {
		t.Fatalf("leftOut[0].exchange = %q, want %q", leftOut[0].exchange, "POST backend.local:8080/v1/config/bulk")
	}
	// Verify WARN log carries sanitized exchange name and ZERO secrets/payload.
	foundExchangeLog := false
	for _, entry := range logs {
		if ex, ok := entry.ContextMap()["exchange"].(string); ok && ex == "POST backend.local:8080/v1/config/bulk" {
			foundExchangeLog = true
		}
		for k, v := range entry.ContextMap() {
			if s, ok := v.(string); ok {
				for _, leak := range []string{"secret-token-xyz", "super-secret-jwt", "body1", "AAAA"} {
					if strings.Contains(s, leak) {
						t.Fatalf("log field %q leaked %q: %q", k, leak, s)
					}
				}
			}
		}
	}
	if !foundExchangeLog {
		t.Fatalf("expected structured log entry with exchange=POST backend.local:8080/v1/config/bulk; logs=%+v", logs)
	}
}

func TestRecordV2_ResponseGapBeforeFirstResponseChunkFailsClosedAndNamesExchange(t *testing.T) {
	base := time.Now().Add(-time.Second)

	req1 := "POST /v1/boot?secret=nope HTTP/1.1\r\nHost: backend.local:8080\r\n\r\n"
	req2 := "GET /v1/next HTTP/1.1\r\nHost: backend.local:8080\r\n\r\n"
	resp2 := "HTTP/1.1 200 OK\r\nContent-Length: 7\r\n\r\nnext-ok"

	const c1 uint32 = 100
	const c2 uint32 = 600
	c2End := c2 + uint32(len(resp2))
	clientChunks := []fakeconn.Chunk{
		makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, req1),
		makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(20*time.Millisecond), req2),
	}
	// SeqNo 1 (all of Response 1) was lost in the hole before any header byte
	// arrived: with no provable Content-Length framed end, recordV2 must fail
	// closed for the rest of the connection and name the lost exchange.
	destChunks := []fakeconn.Chunk{
		makeGapChunk(fakeconn.FromDest, 2, kernelRespSeq(c2End), base.Add(30*time.Millisecond), resp2),
	}

	mocks, leftOut, _, err := runHTTP1GapRecordV2(t, clientChunks, destChunks)
	if !errors.Is(err, errHTTP1ResponseGap) {
		t.Fatalf("recordV2 error = %v, want %v", err, errHTTP1ResponseGap)
	}
	if len(mocks) != 0 {
		t.Fatalf("mocks = %+v, want 0 mocks (must fail closed without framed end)", mocks)
	}
	if len(leftOut) != 1 || leftOut[0].exchange != "POST backend.local:8080/v1/boot" {
		t.Fatalf("leftOut = %+v, want [POST backend.local:8080/v1/boot]", leftOut)
	}
}

func TestRecordV2_ResponseGapMultiHoleAndSplitStatusLineRealign(t *testing.T) {
	base := time.Now().Add(-time.Second)

	r1 := "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nr1"
	r2Part := "HTTP/1.1 200 OK\r\nContent-Length: 500\r\n\r\npart"
	r3Part1 := "HTTP"
	r3Part2 := "/1.1 200 OK\r\nContent-Length: 2\r\n\r\nr3"
	r4Part := "HTTP/1.1 200 OK\r\nContent-Length: 500\r\n\r\npart4"
	r5 := "HTTP/1.0 201 Created\r\nContent-Length: 2\r\n\r\nr5"

	const c1 uint32 = 100
	c2 := c1 + uint32(len(r1))
	c2Part := c2 + uint32(len(r2Part))
	c3 := c2 + 540
	c3Part1 := c3 + uint32(len(r3Part1))
	c3End := c3Part1 + uint32(len(r3Part2))
	c4Part := c3End + uint32(len(r4Part))
	c5 := c3End + 540
	c5End := c5 + uint32(len(r5))

	clientChunks := []fakeconn.Chunk{
		makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, "GET /e1 HTTP/1.1\r\nHost: svc.local\r\n\r\n"),
		makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(10*time.Millisecond), "POST /e2 HTTP/1.1\r\nHost: svc.local\r\n\r\n"),
		makeGapChunk(fakeconn.FromClient, 3, kernelReqSeq(c3), base.Add(20*time.Millisecond), "GET /e3 HTTP/1.1\r\nHost: svc.local\r\n\r\n"),
		makeGapChunk(fakeconn.FromClient, 4, kernelReqSeq(c3End), base.Add(30*time.Millisecond), "POST /e4 HTTP/1.1\r\nHost: svc.local\r\n\r\n"),
		makeGapChunk(fakeconn.FromClient, 5, kernelReqSeq(c5), base.Add(40*time.Millisecond), "GET /e5 HTTP/1.1\r\nHost: svc.local\r\n\r\n"),
	}
	destChunks := []fakeconn.Chunk{
		makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c2), base.Add(5*time.Millisecond), r1),
		// Exchange 2 damaged mid-response (SeqNo 3 dropped).
		makeGapChunk(fakeconn.FromDest, 2, kernelRespSeq(c2Part), base.Add(12*time.Millisecond), r2Part),
		makeGapChunk(fakeconn.FromDest, 4, kernelRespSeq(c3), base.Add(15*time.Millisecond), "stale-tail-e2"),
		// Exchange 3 response split right inside the HTTP/1 status line.
		makeGapChunk(fakeconn.FromDest, 5, kernelRespSeq(c3Part1), base.Add(22*time.Millisecond), r3Part1),
		makeGapChunk(fakeconn.FromDest, 6, kernelRespSeq(c3End), base.Add(25*time.Millisecond), r3Part2),
		// Exchange 4 damaged mid-response (SeqNo 8 dropped).
		makeGapChunk(fakeconn.FromDest, 7, kernelRespSeq(c4Part), base.Add(32*time.Millisecond), r4Part),
		makeGapChunk(fakeconn.FromDest, 9, kernelRespSeq(c5), base.Add(35*time.Millisecond), "stale-tail-e4"),
		// Exchange 5 clean.
		makeGapChunk(fakeconn.FromDest, 10, kernelRespSeq(c5End), base.Add(45*time.Millisecond), r5),
	}

	mocks, leftOut, _, err := runHTTP1GapRecordV2(t, clientChunks, destChunks)
	if err != nil {
		t.Fatalf("recordV2 error = %v, want nil", err)
	}
	if len(mocks) != 3 {
		t.Fatalf("recorded %d mocks, want 3 (e1, e3, e5)", len(mocks))
	}
	wantBodies := []string{"r1", "r3", "r5"}
	for i, wb := range wantBodies {
		if mocks[i].Spec.HTTPResp.Body != wb {
			t.Fatalf("mock[%d] body = %q, want %q", i, mocks[i].Spec.HTTPResp.Body, wb)
		}
	}
	if len(leftOut) != 2 || leftOut[0].exchange != "POST svc.local/e2" || leftOut[1].exchange != "POST svc.local/e4" {
		t.Fatalf("leftOut = %+v, want [POST svc.local/e2, POST svc.local/e4]", leftOut)
	}
}

func TestRecordV2_ResponseGapFailsClosedWhenConnSeqUnordered(t *testing.T) {
	base := time.Now().Add(-time.Second)

	// Unordered stream: every chunk carries ConnSeq == 1 (unorderedConnSeq).
	clientChunks := []fakeconn.Chunk{
		makeGapChunk(fakeconn.FromClient, 1, 1, base, "POST /v1/boot HTTP/1.1\r\nHost: backend.local:80\r\n\r\n"),
		makeGapChunk(fakeconn.FromClient, 2, 1, base.Add(20*time.Millisecond), "GET /v1/next HTTP/1.1\r\nHost: backend.local:80\r\n\r\n"),
	}
	destChunks := []fakeconn.Chunk{
		makeGapChunk(fakeconn.FromDest, 1, 1, base.Add(5*time.Millisecond), "HTTP/1.1 200 OK\r\nContent-Length: 500\r\n\r\npart"),
		makeGapChunk(fakeconn.FromDest, 3, 1, base.Add(15*time.Millisecond), "stale-residue"),
		makeGapChunk(fakeconn.FromDest, 4, 1, base.Add(25*time.Millisecond), "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"),
	}

	mocks, leftOut, _, err := runHTTP1GapRecordV2(t, clientChunks, destChunks)
	if !errors.Is(err, errHTTP1ResponseGap) {
		t.Fatalf("recordV2 error = %v, want %v (fail closed on unordered ConnSeq)", err, errHTTP1ResponseGap)
	}
	if len(mocks) != 0 {
		t.Fatalf("recorded %d mocks on unordered ConnSeq resync, want 0", len(mocks))
	}
	if len(leftOut) < 1 || leftOut[0].exchange != "POST backend.local:80/v1/boot" {
		t.Fatalf("leftOut = %+v, want damaged exchange named", leftOut)
	}
}

func TestRecordV2_ResponseGapFailsClosedOnPipelinedAmbiguity(t *testing.T) {
	base := time.Now().Add(-time.Second)

	// Pipelined Request 2 (copied_seq 120) was sent BEFORE Response 1's pre-hole
	// chunk (copied_seq 144) and Content-Length end (640) -> ambiguous, MUST fail closed.
	r1Part := "HTTP/1.1 200 OK\r\nContent-Length: 500\r\n\r\npart"
	const c1 uint32 = 100
	clientChunks := []fakeconn.Chunk{
		makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, "POST /v1/pipe1 HTTP/1.1\r\nHost: backend.local:80\r\n\r\n"),
		makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c1+20), base.Add(5*time.Millisecond), "GET /v1/pipe2 HTTP/1.1\r\nHost: backend.local:80\r\n\r\n"),
	}
	destChunks := []fakeconn.Chunk{
		makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1+uint32(len(r1Part))), base.Add(10*time.Millisecond), r1Part),
		makeGapChunk(fakeconn.FromDest, 3, kernelRespSeq(c1+600), base.Add(15*time.Millisecond), "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"),
	}

	mocks, _, _, err := runHTTP1GapRecordV2(t, clientChunks, destChunks)
	if !errors.Is(err, errHTTP1ResyncUnordered) {
		t.Fatalf("recordV2 error = %v, want %v (fail closed on pipelined ConnSeq)", err, errHTTP1ResyncUnordered)
	}
	if len(mocks) != 0 {
		t.Fatalf("recorded %d mocks on pipelined resync ambiguity, want 0", len(mocks))
	}
}

func TestRecordV2_ResponseGapFailsClosedOnInvalidStatusLine(t *testing.T) {
	const c2 uint32 = 700
	cases := []struct {
		name        string
		resp2Chunks []fakeconn.Chunk
	}{
		{
			name: "garbage mid-body bytes",
			resp2Chunks: []fakeconn.Chunk{
				makeGapChunk(fakeconn.FromDest, 4, kernelRespSeq(c2+uint32(len("not-an-http-status-line\r\n\r\n"))), time.Now(), "not-an-http-status-line\r\n\r\n"),
			},
		},
		{
			name: "split status line turns invalid on second chunk",
			resp2Chunks: []fakeconn.Chunk{
				makeGapChunk(fakeconn.FromDest, 4, kernelRespSeq(c2+4), time.Now(), "HTTP"),
				makeGapChunk(fakeconn.FromDest, 5, kernelRespSeq(c2+4+uint32(len("/2.0 200 OK\r\n\r\n"))), time.Now(), "/2.0 200 OK\r\n\r\n"),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := time.Now().Add(-time.Second)
			r1Part := "HTTP/1.1 200 OK\r\nContent-Length: 500\r\n\r\npart"
			const c1 uint32 = 100
			clientChunks := []fakeconn.Chunk{
				makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, "POST /v1/boot HTTP/1.1\r\nHost: backend.local:80\r\n\r\n"),
				makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(20*time.Millisecond), "GET /v1/next HTTP/1.1\r\nHost: backend.local:80\r\n\r\n"),
			}
			destChunks := []fakeconn.Chunk{
				makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1+uint32(len(r1Part))), base.Add(5*time.Millisecond), r1Part),
				makeGapChunk(fakeconn.FromDest, 3, kernelRespSeq(c2), base.Add(10*time.Millisecond), "residue"),
			}
			destChunks = append(destChunks, tc.resp2Chunks...)

			mocks, leftOut, _, err := runHTTP1GapRecordV2(t, clientChunks, destChunks)
			if !errors.Is(err, errHTTP1ResyncInvalidStatus) {
				t.Fatalf("recordV2 error = %v, want %v", err, errHTTP1ResyncInvalidStatus)
			}
			if len(mocks) != 0 {
				t.Fatalf("recorded %d mocks on invalid status line, want 0", len(mocks))
			}
			if len(leftOut) < 2 || leftOut[1].exchange != "GET backend.local:80/v1/next" {
				t.Fatalf("leftOut = %+v, want stopped exchange GET backend.local:80/v1/next", leftOut)
			}
		})
	}
}

func TestRecordV2_ClientStreamGapFailsClosedAndNamesExchange(t *testing.T) {
	base := time.Now().Add(-time.Second)

	// Client stream hits a capture hole mid-request body (SeqNo 1 -> 3).
	clientChunks := []fakeconn.Chunk{
		makeGapChunk(fakeconn.FromClient, 1, 10, base, "POST /v1/upload?tok=sec HTTP/1.1\r\nHost: backend.local:80\r\nContent-Length: 20\r\n\r\npart"),
		makeGapChunk(fakeconn.FromClient, 3, 20, base.Add(10*time.Millisecond), "rest-after-hole!"),
	}
	destChunks := []fakeconn.Chunk{
		makeGapChunk(fakeconn.FromDest, 1, 30, base.Add(20*time.Millisecond), "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"),
	}

	mocks, leftOut, _, err := runHTTP1GapRecordV2(t, clientChunks, destChunks)
	if !errors.Is(err, errHTTP1ClientGap) {
		t.Fatalf("recordV2 error = %v, want %v", err, errHTTP1ClientGap)
	}
	if len(mocks) != 0 {
		t.Fatalf("recorded %d mocks on client gap, want 0", len(mocks))
	}
	if len(leftOut) != 1 || leftOut[0].exchange != "POST backend.local:80/v1/upload" {
		t.Fatalf("leftOut = %+v, want [POST backend.local:80/v1/upload]", leftOut)
	}
}

func TestRecordV2_ResponseGapFailsClosedWhenWholeResp2DroppedInSameBurst(t *testing.T) {
	base := time.Now().Add(-time.Second)

	// Single burst drops resp1 tail AND all of resp2: first delivered server
	// chunk after the hole is actually resp3 (after req3.ConnSeq > req2.ConnSeq).
	// Must fail closed with ZERO mispaired mocks (never pairing req2 with resp3).
	r1Part := "HTTP/1.1 200 OK\r\nContent-Length: 500\r\n\r\npart1"
	resp3 := "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nresp3"
	const (
		c1 uint32 = 100
		c2 uint32 = 700
		c3 uint32 = 900
	)
	clientChunks := []fakeconn.Chunk{
		makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, "POST /v1/boot HTTP/1.1\r\nHost: backend.local:80\r\n\r\n"),
		makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(20*time.Millisecond), "GET /v1/req2 HTTP/1.1\r\nHost: backend.local:80\r\n\r\n"),
		makeGapChunk(fakeconn.FromClient, 3, kernelReqSeq(c3), base.Add(40*time.Millisecond), "GET /v1/req3 HTTP/1.1\r\nHost: backend.local:80\r\n\r\n"),
	}
	destChunks := []fakeconn.Chunk{
		makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1+uint32(len(r1Part))), base.Add(5*time.Millisecond), r1Part),
		// SeqNo 2 (resp1 tail) and SeqNo 3 (all of resp2) lost; SeqNo 4 is resp3!
		makeGapChunk(fakeconn.FromDest, 4, kernelRespSeq(c3+uint32(len(resp3))), base.Add(50*time.Millisecond), resp3),
	}

	mocks, _, _, err := runHTTP1GapRecordV2(t, clientChunks, destChunks)
	if !errors.Is(err, errHTTP1ResyncUnordered) {
		t.Fatalf("recordV2 error = %v, want %v (must fail closed on whole-resp2 drop)", err, errHTTP1ResyncUnordered)
	}
	if len(mocks) != 0 {
		t.Fatalf("recorded %d mispaired mocks (%+v), want 0", len(mocks), mocks)
	}
}

func TestRecordV2_ResponseGapFailsClosedOnSecondHoleAfterDropBeforeResidue(t *testing.T) {
	base := time.Now().Add(-time.Second)

	// Hole 1 hits resp1 (SeqNo 2 lost); resp1 residue arrives at SeqNo 3
	// (dropped by DropBefore(req2.ConnSeq)); then a SECOND hole (SeqNo 4
	// lost) swallows resp2 before resp3 arrives at SeqNo 5 -> MUST fail closed.
	r1Part := "HTTP/1.1 200 OK\r\nContent-Length: 500\r\n\r\npart1"
	wrong := "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nwrong"
	const (
		c1 uint32 = 100
		c2 uint32 = 700
	)
	clientChunks := []fakeconn.Chunk{
		makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, "POST /v1/boot HTTP/1.1\r\nHost: backend.local:80\r\n\r\n"),
		makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(20*time.Millisecond), "GET /v1/req2 HTTP/1.1\r\nHost: backend.local:80\r\n\r\n"),
	}
	destChunks := []fakeconn.Chunk{
		makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1+uint32(len(r1Part))), base.Add(5*time.Millisecond), r1Part),
		makeGapChunk(fakeconn.FromDest, 3, kernelRespSeq(c2), base.Add(10*time.Millisecond), "resp1-residue"),
		// SeqNo 4 dropped (second hole between residue SeqNo 3 and SeqNo 5).
		makeGapChunk(fakeconn.FromDest, 5, kernelRespSeq(c2+uint32(len(wrong))), base.Add(30*time.Millisecond), wrong),
	}

	mocks, _, _, err := runHTTP1GapRecordV2(t, clientChunks, destChunks)
	if !errors.Is(err, errHTTP1ResyncUnordered) {
		t.Fatalf("recordV2 error = %v, want %v (must fail closed on second hole after residue)", err, errHTTP1ResyncUnordered)
	}
	if len(mocks) != 0 {
		t.Fatalf("recorded %d mocks, want 0", len(mocks))
	}
}

func TestRecordV2_ClientGapPostHoleSecretFragmentNeverLeaksAsExchangeName(t *testing.T) {
	base := time.Now().Add(-time.Second)

	// Client stream hits a hole between Exchange 1 and Exchange 2; post-hole
	// chunk starts in the middle of an Authorization header ("Bearer <jwt>").
	clientChunks := []fakeconn.Chunk{
		makeGapChunk(fakeconn.FromClient, 1, 10, base, "GET /v1/ok HTTP/1.1\r\nHost: backend.local:80\r\n\r\n"),
		// SeqNo 2 dropped on ClientStream; SeqNo 3 is a mid-header secret fragment.
		makeGapChunk(fakeconn.FromClient, 3, 30, base.Add(20*time.Millisecond), "Bearer eyJhbGciOiJIUzI1NiJ9.super-secret-jwt\r\n\r\n"),
	}
	destChunks := []fakeconn.Chunk{
		makeGapChunk(fakeconn.FromDest, 1, 20, base.Add(10*time.Millisecond), "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"),
	}

	mocks, leftOut, logs, err := runHTTP1GapRecordV2(t, clientChunks, destChunks)
	if !errors.Is(err, errHTTP1ClientGap) {
		t.Fatalf("recordV2 error = %v, want %v", err, errHTTP1ClientGap)
	}
	if len(mocks) != 1 {
		t.Fatalf("recorded %d mocks, want 1 (clean exchange 1 before client hole)", len(mocks))
	}
	for _, ev := range leftOut {
		if strings.Contains(ev.exchange, "super-secret-jwt") || strings.Contains(strings.ToUpper(ev.exchange), "BEARER") {
			t.Fatalf("leftOut leaked mid-header secret fragment: %+v", ev)
		}
	}
	for _, entry := range logs {
		for k, v := range entry.ContextMap() {
			if s, ok := v.(string); ok && strings.Contains(s, "super-secret-jwt") {
				t.Fatalf("log field %q leaked secret fragment: %q", k, s)
			}
		}
	}
}

func TestRecordV2_EmptyLineKeepAliveChunkDoesNotFalseTriggerClientGap(t *testing.T) {
	base := time.Now().Add(-time.Second)

	// RFC 9112 §2.2 leading empty-line chunk between keep-alive requests must
	// advance clientLastSeq rather than false-triggering errHTTP1ClientGap.
	clientChunks := []fakeconn.Chunk{
		makeGapChunk(fakeconn.FromClient, 1, 10, base, "GET /v1/one HTTP/1.1\r\nHost: backend.local:80\r\n\r\n"),
		makeGapChunk(fakeconn.FromClient, 2, 25, base.Add(15*time.Millisecond), "\r\n"),
		makeGapChunk(fakeconn.FromClient, 3, 30, base.Add(20*time.Millisecond), "GET /v1/two HTTP/1.1\r\nHost: backend.local:80\r\n\r\n"),
	}
	destChunks := []fakeconn.Chunk{
		makeGapChunk(fakeconn.FromDest, 1, 20, base.Add(10*time.Millisecond), "HTTP/1.1 200 OK\r\nContent-Length: 3\r\n\r\none"),
		makeGapChunk(fakeconn.FromDest, 2, 40, base.Add(30*time.Millisecond), "HTTP/1.1 200 OK\r\nContent-Length: 3\r\n\r\ntwo"),
	}

	mocks, _, _, err := runHTTP1GapRecordV2(t, clientChunks, destChunks)
	if err != nil {
		t.Fatalf("recordV2 error = %v, want nil (empty-line chunk is not a client hole)", err)
	}
	if len(mocks) != 2 || mocks[1].Spec.HTTPResp.Body != "two" {
		t.Fatalf("mocks = %+v, want both /v1/one and /v1/two", mocks)
	}
}

func TestRecordV2_MidResponseHoleAtEndReportsNamedLeftOutWithoutDecodeError(t *testing.T) {
	base := time.Now().Add(-time.Second)
	supervisor.ResetLeftOutWarningsForTest()

	clientCh := make(chan fakeconn.Chunk, 2)
	clientCh <- makeGapChunk(fakeconn.FromClient, 1, 10, base, "POST /v1/tailhole?k=sec HTTP/1.1\r\nHost: backend.local:80\r\n\r\n")
	close(clientCh)

	destCh := make(chan fakeconn.Chunk, 2)
	destCh <- makeGapChunk(fakeconn.FromDest, 1, 20, base.Add(5*time.Millisecond), "HTTP/1.1 200 OK\r\nContent-Length: 500\r\n\r\npartial")
	close(destCh)

	var leftOut []gapTestEvent
	ctx := supervisor.WithLeftOutHook(context.Background(), func(_ models.Kind, exchange, reason string) {
		leftOut = append(leftOut, gapTestEvent{exchange: exchange, reason: reason})
	})

	mocksCh := make(chan *models.Mock, 4)
	sess := &supervisor.Session{
		ClientStream: fakeconn.New(clientCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80}),
		DestStream:   fakeconn.New(destCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80}),
		Mocks:        mocksCh,
		Logger:       zap.NewNop(),
		ClientConnID: "tail-hole-conn",
		Ctx:          ctx,
	}
	sess.MarkEndedAtHole(fakeconn.FromDest, "capture hole")

	h := New(zap.NewNop()).(*HTTP)
	if err := h.recordV2(ctx, sess); err != nil {
		t.Fatalf("recordV2 error = %v, want nil (tail capture hole leaves out cleanly without parser decode error)", err)
	}
	close(mocksCh)
	if len(mocksCh) != 0 {
		t.Fatalf("expected 0 mocks on mid-response tail hole, got %d", len(mocksCh))
	}
	if len(leftOut) != 1 || leftOut[0].exchange != "POST backend.local:80/v1/tailhole" || !strings.Contains(leftOut[0].reason, "capture hole") {
		t.Fatalf("leftOut = %+v, want clean named capture hole left-out", leftOut)
	}
}

func TestRecordV2_ResponseGapZeroResidueFailsClosedWhenClientEndsAtHole(t *testing.T) {
	for _, tc := range []struct {
		name     string
		deferred bool
	}{
		{name: "immediate_client_eof_at_hole", deferred: false},
		{name: "deferred_pending_confirm_eof_at_hole", deferred: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := time.Now().Add(-time.Second)
			supervisor.ResetLeftOutWarningsForTest()

			clientCh := make(chan fakeconn.Chunk, 8)
			destCh := make(chan fakeconn.Chunk, 8)

			r1Part := "HTTP/1.1 200 OK\r\nContent-Length: 500\r\n\r\npart1"
			resp2 := "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nresp2"
			const c1 uint32 = 100
			const c2 uint32 = 700
			c2End := c2 + uint32(len(resp2))
			clientCh <- makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, "GET /v1/a HTTP/1.1\r\nHost: svc.local:80\r\n\r\n")
			destCh <- makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1+uint32(len(r1Part))), base.Add(2*time.Millisecond), r1Part)
			clientCh <- makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(5*time.Millisecond), "GET /v1/b HTTP/1.1\r\nHost: svc.local:80\r\n\r\n")
			// Zero DropBefore residue: response arrives matching req2's copied_seq,
			// while ClientConn ends at a capture hole (EndedAtHole(FromClient)).
			destCh <- makeGapChunk(fakeconn.FromDest, 4, kernelRespSeq(c2End), base.Add(10*time.Millisecond), resp2)
			close(destCh)

			var leftOut []gapTestEvent
			ctx := supervisor.WithLeftOutHook(context.Background(), func(_ models.Kind, exchange, reason string) {
				leftOut = append(leftOut, gapTestEvent{exchange: exchange, reason: reason})
			})
			mocksCh := make(chan *models.Mock, 4)
			sess := &supervisor.Session{
				ClientStream: fakeconn.New(clientCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80}),
				DestStream:   fakeconn.New(destCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80}),
				Mocks:        mocksCh,
				Logger:       zap.NewNop(),
				ClientConnID: "client-hole-eof-" + tc.name,
				Ctx:          ctx,
			}

			if !tc.deferred {
				sess.MarkEndedAtHole(fakeconn.FromClient, "capture hole")
				close(clientCh)
			} else {
				go func() {
					time.Sleep(30 * time.Millisecond)
					sess.MarkEndedAtHole(fakeconn.FromClient, "capture hole")
					close(clientCh)
				}()
			}

			h := New(zap.NewNop()).(*HTTP)
			err := h.recordV2(ctx, sess)
			if !errors.Is(err, errHTTP1ClientGap) {
				t.Fatalf("recordV2 error = %v, want errHTTP1ClientGap (must never emit mispaired mock on ClientStream EndedAtHole)", err)
			}
			close(mocksCh)
			if len(mocksCh) != 0 {
				t.Fatalf("expected 0 mocks when ClientStream ended at capture hole, got %d", len(mocksCh))
			}
			var sawA, sawB bool
			for _, ev := range leftOut {
				if ev.exchange == "GET svc.local:80/v1/a" {
					sawA = true
				}
				if ev.exchange == "GET svc.local:80/v1/b" {
					sawB = true
				}
			}
			if !sawA || !sawB {
				t.Fatalf("leftOut = %+v, want both /v1/a and /v1/b named", leftOut)
			}
		})
	}
}

func TestRecordV2_ResponseGapZeroResidueFailsClosedOnUpgradeTunnelWithoutConfirmation(t *testing.T) {
	base := time.Now().Add(-time.Second)
	supervisor.ResetLeftOutWarningsForTest()

	clientCh := make(chan fakeconn.Chunk, 8)
	destCh := make(chan fakeconn.Chunk, 8)

	r1Part := "HTTP/1.1 200 OK\r\nContent-Length: 500\r\n\r\npart1"
	resp101 := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"
	const c1 uint32 = 100
	const c2 uint32 = 700
	clientCh <- makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, "GET /v1/a HTTP/1.1\r\nHost: svc.local:80\r\n\r\n")
	destCh <- makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1+uint32(len(r1Part))), base.Add(2*time.Millisecond), r1Part)
	clientCh <- makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(5*time.Millisecond), "GET /v1/ws HTTP/1.1\r\nHost: svc.local:80\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	// Zero residue survived; 101 Switching Protocols arrives while ClientStream is still open.
	destCh <- makeGapChunk(fakeconn.FromDest, 4, kernelRespSeq(c2+uint32(len(resp101))), base.Add(10*time.Millisecond), resp101)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mocksCh := make(chan *models.Mock, 4)
	sess := &supervisor.Session{
		ClientStream: fakeconn.New(clientCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80}),
		DestStream:   fakeconn.New(destCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80}),
		Mocks:        mocksCh,
		Logger:       zap.NewNop(),
		ClientConnID: "upgrade-unconfirmed-conn",
		Ctx:          ctx,
	}

	h := New(zap.NewNop()).(*HTTP)
	err := h.recordV2(ctx, sess)
	close(clientCh)
	close(destCh)
	if !errors.Is(err, errHTTP1ResyncUnordered) {
		t.Fatalf("recordV2 error = %v, want errHTTP1ResyncUnordered for unconfirmed upgrade", err)
	}
	close(mocksCh)
	if len(mocksCh) != 0 {
		t.Fatalf("expected 0 mocks for unconfirmed zero-residue upgrade, got %d", len(mocksCh))
	}
}

func TestRecordV2_ResponseGapFailsClosedOnPipelinedDroppedInterimLeftoverResp(t *testing.T) {
	for _, tc := range []struct {
		name     string
		withReq3 bool
	}{
		{name: "client_eof_with_leftover_resp2", withReq3: false},
		{name: "req3_drops_leftover_resp2", withReq3: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := time.Now().Add(-time.Second)
			supervisor.ResetLeftOutWarningsForTest()

			clientCh := make(chan fakeconn.Chunk, 8)
			destCh := make(chan fakeconn.Chunk, 8)

			resp0Body := strings.Repeat("0", 40)
			resp0 := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(resp0Body), resp0Body)
			resp0Pre := resp0[:len(resp0)-20]
			resp1 := "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nresp1"
			resp2 := "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nresp2"
			resp3 := "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nresp3"
			const c1 uint32 = 100
			c1Pre := c1 + uint32(len(resp0Pre))
			c2 := c1 + uint32(len(resp0))
			cResp1End := c2 + uint32(len(resp1))
			cResp2End := cResp1End + uint32(len(resp2))
			cResp3End := cResp2End + uint32(len(resp3))

			// Content-Length hole on req1 arms re-align; an extra leftover server
			// response sits behind the candidate response before client EOF or
			// req3's DropBefore.
			clientCh <- makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, "GET /v1/p1 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n")
			destCh <- makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1Pre), base.Add(1*time.Millisecond), resp0Pre)
			// Hole at dest seq 2 drops resp0's remaining 20 bytes.
			clientCh <- makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(2*time.Millisecond), "GET /v1/p2 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n")
			destCh <- makeGapChunk(fakeconn.FromDest, 3, kernelRespSeq(cResp1End), base.Add(5*time.Millisecond), resp1)
			destCh <- makeGapChunk(fakeconn.FromDest, 4, kernelRespSeq(cResp2End), base.Add(8*time.Millisecond), resp2)
			if tc.withReq3 {
				clientCh <- makeGapChunk(fakeconn.FromClient, 3, kernelReqSeq(cResp2End), base.Add(12*time.Millisecond), "GET /v1/p3 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n")
				destCh <- makeGapChunk(fakeconn.FromDest, 5, kernelRespSeq(cResp3End), base.Add(15*time.Millisecond), resp3)
			}
			close(clientCh)
			close(destCh)

			mocksCh := make(chan *models.Mock, 8)
			sess := &supervisor.Session{
				ClientStream: fakeconn.New(clientCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80}),
				DestStream:   fakeconn.New(destCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80}),
				Mocks:        mocksCh,
				Logger:       zap.NewNop(),
				ClientConnID: "pipelined-interim-" + tc.name,
				Ctx:          context.Background(),
			}

			h := New(zap.NewNop()).(*HTTP)
			err := h.recordV2(context.Background(), sess)
			if !errors.Is(err, errHTTP1ResyncUnordered) {
				t.Fatalf("recordV2 error = %v, want errHTTP1ResyncUnordered (leftover resp2 must prevent mispairing req2 with resp1)", err)
			}
			close(mocksCh)
			if len(mocksCh) != 0 {
				t.Fatalf("expected 0 mispaired mocks, got %d", len(mocksCh))
			}
		})
	}
}

func kernelReqSeq(copied uint32) uint32  { return (copied << 1) | 1 }
func kernelRespSeq(copied uint32) uint32 { return copied << 1 }

func TestRecordV2_ResponseGapFailsClosedOnFakeStatusAtEnd(t *testing.T) {
	// Embedded status line at the end: hole eats resp1's tail AND resp2's head
	// (H bytes); what remains of resp2 is a complete embedded HTTP/1 message
	// ending right where resp2 ends (zero residue after it). Kernel copied_seq
	// proves the surviving chunk did not start at req2's copied_seq -> MUST fail
	// closed with 0 fake mocks.
	fakeResp := "HTTP/1.1 200 OK\r\nContent-Length: 12\r\n\r\nFAKE-ANSWER!"
	for _, tc := range []struct {
		name      string
		withReq3  bool
		lateReq3  bool
		splitFake bool
	}{
		{name: "with_next_req", withReq3: true},
		{name: "late_next_req", withReq3: true, lateReq3: true},
		{name: "clean_eof", withReq3: false},
		{name: "multi_chunk_fake_at_end", withReq3: true, splitFake: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := time.Now().Add(-time.Second)
			supervisor.ResetLeftOutWarningsForTest()

			req1 := "POST /v1/g1 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n"
			resp1Head := "HTTP/1.1 200 OK\r\nContent-Length: 500\r\n\r\npart1"
			req2 := "GET /v1/g2 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n"
			req3 := "GET /v1/g3 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n"
			resp3 := "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nreal3"

			// copied_seq accounting:
			// resp1 had total length 540 (from 1000..1540); head chunk is len(resp1Head).
			// req2 sent after client read all of resp1 -> copied_seq = 1540.
			// resp2 had 200 bytes of real head/prefix (lost in the hole) + fakeResp
			// ending right at the end of resp2 -> copied_seq = 1540 + 200 + len(fakeResp).
			const c1 uint32 = 1000
			c1Head := c1 + uint32(len(resp1Head))
			const c2 uint32 = 1540
			const lostResp2Head uint32 = 200
			c2End := c2 + lostResp2Head + uint32(len(fakeResp))
			c3End := c2End + uint32(len(resp3))

			clientCh := make(chan fakeconn.Chunk, 8)
			destCh := make(chan fakeconn.Chunk, 8)

			clientCh <- makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, req1)
			destCh <- makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1Head), base.Add(2*time.Millisecond), resp1Head)
			clientCh <- makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(5*time.Millisecond), req2)
			// Hole drops SeqNo 2 (resp1 tail + resp2 head). SeqNo 3 is the embedded fakeResp ending at c2End.
			if tc.splitFake {
				half := len(fakeResp) / 2
				destCh <- makeGapChunk(fakeconn.FromDest, 3, kernelRespSeq(c2End), base.Add(10*time.Millisecond), fakeResp[:half])
				destCh <- makeGapChunk(fakeconn.FromDest, 4, kernelRespSeq(c2End), base.Add(11*time.Millisecond), fakeResp[half:])
			} else {
				destCh <- makeGapChunk(fakeconn.FromDest, 3, kernelRespSeq(c2End), base.Add(10*time.Millisecond), fakeResp)
			}

			if tc.withReq3 && !tc.lateReq3 {
				clientCh <- makeGapChunk(fakeconn.FromClient, 3, kernelReqSeq(c2End), base.Add(15*time.Millisecond), req3)
				destCh <- makeGapChunk(fakeconn.FromDest, 5, kernelRespSeq(c3End), base.Add(20*time.Millisecond), resp3)
				close(clientCh)
				close(destCh)
			} else if tc.lateReq3 {
				go func() {
					time.Sleep(30 * time.Millisecond)
					clientCh <- makeGapChunk(fakeconn.FromClient, 3, kernelReqSeq(c2End), base.Add(15*time.Millisecond), req3)
					destCh <- makeGapChunk(fakeconn.FromDest, 5, kernelRespSeq(c3End), base.Add(20*time.Millisecond), resp3)
					close(clientCh)
					close(destCh)
				}()
			} else {
				close(clientCh)
				close(destCh)
			}

			mocksCh := make(chan *models.Mock, 8)
			sess := &supervisor.Session{
				ClientStream: fakeconn.New(clientCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80}),
				DestStream:   fakeconn.New(destCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80}),
				Mocks:        mocksCh,
				Logger:       zap.NewNop(),
				ClientConnID: "fake-status-at-end-" + tc.name,
				Ctx:          context.Background(),
			}

			h := New(zap.NewNop()).(*HTTP)
			err := h.recordV2(context.Background(), sess)
			close(mocksCh)
			var mocks []*models.Mock
			for m := range mocksCh {
				mocks = append(mocks, m)
			}
			if !errors.Is(err, errHTTP1ResyncUnordered) {
				t.Fatalf("recordV2 error = %v, want errHTTP1ResyncUnordered (mocks=%d)", err, len(mocks))
			}
			if len(mocks) != 0 {
				t.Fatalf("recorded %d wrong fake mocks (first body=%q), want 0", len(mocks), mocks[0].Spec.HTTPResp.Body)
			}
		})
	}
}

func TestRecordV2_ResponseGapRealignsAcrossCopiedSeqWrapsAndMultiRecv(t *testing.T) {
	t.Run("wrap_0x7FFFFFF0", func(t *testing.T) {
		base := time.Now().Add(-time.Second)
		r1Part := "HTTP/1.1 200 OK\r\nContent-Length: 400\r\n\r\npart"
		resp2 := "HTTP/1.1 200 OK\r\nContent-Length: 7\r\n\r\nwrap-7f"
		const c1 uint32 = 0x7FFFFE00
		const c2 uint32 = 0x7FFFFFF0
		c2End := c2 + uint32(len(resp2))
		clientChunks := []fakeconn.Chunk{
			makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, "POST /v1/w1 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n"),
			makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(10*time.Millisecond), "GET /v1/w2 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n"),
		}
		destChunks := []fakeconn.Chunk{
			makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1+uint32(len(r1Part))), base.Add(2*time.Millisecond), r1Part),
			makeGapChunk(fakeconn.FromDest, 3, kernelRespSeq(c2), base.Add(5*time.Millisecond), "tail"),
			makeGapChunk(fakeconn.FromDest, 4, kernelRespSeq(c2End), base.Add(15*time.Millisecond), resp2),
		}
		mocks, _, _, err := runHTTP1GapRecordV2(t, clientChunks, destChunks)
		if err != nil {
			t.Fatalf("recordV2 error across 0x7FFFFFF0 wrap = %v, want nil", err)
		}
		if len(mocks) != 1 || mocks[0].Spec.HTTPResp.Body != "wrap-7f" {
			t.Fatalf("mocks = %+v, want wrap-7f", mocks)
		}
	})

	t.Run("wrap_0xFFFFFF00", func(t *testing.T) {
		base := time.Now().Add(-time.Second)
		r1Part := "HTTP/1.1 200 OK\r\nContent-Length: 400\r\n\r\npart"
		resp2 := "HTTP/1.1 200 OK\r\nContent-Length: 7\r\n\r\nwrap-ff"
		const c1 uint32 = 0xFFFFFD00
		const c2 uint32 = 0xFFFFFF00
		c2End := c2 + uint32(len(resp2))
		clientChunks := []fakeconn.Chunk{
			makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, "POST /v1/f1 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n"),
			makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(10*time.Millisecond), "GET /v1/f2 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n"),
		}
		destChunks := []fakeconn.Chunk{
			makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1+uint32(len(r1Part))), base.Add(2*time.Millisecond), r1Part),
			makeGapChunk(fakeconn.FromDest, 3, kernelRespSeq(c2), base.Add(5*time.Millisecond), "tail"),
			makeGapChunk(fakeconn.FromDest, 4, kernelRespSeq(c2End), base.Add(15*time.Millisecond), resp2),
		}
		mocks, _, _, err := runHTTP1GapRecordV2(t, clientChunks, destChunks)
		if err != nil {
			t.Fatalf("recordV2 error across 0xFFFFFF00 wrap = %v, want nil", err)
		}
		if len(mocks) != 1 || mocks[0].Spec.HTTPResp.Body != "wrap-ff" {
			t.Fatalf("mocks = %+v, want wrap-ff", mocks)
		}
	})

	t.Run("single_recv_multi_chunk_and_multi_recv_chunked", func(t *testing.T) {
		base := time.Now().Add(-time.Second)
		r1Part := "HTTP/1.1 200 OK\r\nContent-Length: 900\r\n\r\npart"
		body64k := strings.Repeat("Z", 65536)
		resp2 := "HTTP/1.1 200 OK\r\nContent-Length: 65536\r\n\r\n" + body64k
		half := len(resp2) / 2
		resp3Head := "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n"
		resp3Body := "5\r\nhello\r\n0\r\n\r\n"
		resp4 := "HTTP/1.1 204 No Content\r\n\r\n"

		const c1 uint32 = 500
		const c2 uint32 = 1500
		c2End := c2 + uint32(len(resp2))
		c3Head := c2End + uint32(len(resp3Head))
		c3End := c3Head + uint32(len(resp3Body))
		c4End := c3End + uint32(len(resp4))

		clientChunks := []fakeconn.Chunk{
			makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, "POST /v1/big1 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n"),
			makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(10*time.Millisecond), "GET /v1/big2 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n"),
			makeGapChunk(fakeconn.FromClient, 3, kernelReqSeq(c2End), base.Add(20*time.Millisecond), "GET /v1/chunked3 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n"),
			makeGapChunk(fakeconn.FromClient, 4, kernelReqSeq(c3End), base.Add(30*time.Millisecond), "HEAD /v1/head4 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n"),
		}
		destChunks := []fakeconn.Chunk{
			makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1+uint32(len(r1Part))), base.Add(2*time.Millisecond), r1Part),
			makeGapChunk(fakeconn.FromDest, 3, kernelRespSeq(c2), base.Add(5*time.Millisecond), "tail"),
			// Single tcp_recvmsg split across two ringbuf chunks sharing the same ConnSeq.
			makeGapChunk(fakeconn.FromDest, 4, kernelRespSeq(c2End), base.Add(12*time.Millisecond), resp2[:half]),
			makeGapChunk(fakeconn.FromDest, 5, kernelRespSeq(c2End), base.Add(13*time.Millisecond), resp2[half:]),
			// Multi-recv chunked response after re-align.
			makeGapChunk(fakeconn.FromDest, 6, kernelRespSeq(c3Head), base.Add(22*time.Millisecond), resp3Head),
			makeGapChunk(fakeconn.FromDest, 7, kernelRespSeq(c3End), base.Add(24*time.Millisecond), resp3Body),
			// HEAD + 204 response.
			makeGapChunk(fakeconn.FromDest, 8, kernelRespSeq(c4End), base.Add(32*time.Millisecond), resp4),
		}
		mocks, _, _, err := runHTTP1GapRecordV2(t, clientChunks, destChunks)
		if err != nil {
			t.Fatalf("recordV2 error = %v, want nil", err)
		}
		if len(mocks) != 3 {
			t.Fatalf("recorded %d mocks, want 3", len(mocks))
		}
		if len(mocks[0].Spec.HTTPResp.Body) != 65536 || mocks[1].Spec.HTTPResp.Body != "hello" || mocks[2].Spec.HTTPResp.StatusCode != 204 {
			t.Fatalf("unexpected mocks: len0=%d body1=%q status2=%d", len(mocks[0].Spec.HTTPResp.Body), mocks[1].Spec.HTTPResp.Body, mocks[2].Spec.HTTPResp.StatusCode)
		}
	})

	t.Run("mid_event_boundary_mismatch_fails_closed", func(t *testing.T) {
		base := time.Now().Add(-time.Second)
		r1Part := "HTTP/1.1 200 OK\r\nContent-Length: 500\r\n\r\npart"
		part1 := "HTTP/1.1 200 OK\r\nContent-Length: 10\r\n\r\n12345"
		part2 := "67890"
		const c1 uint32 = 100
		const c2 uint32 = 700
		// Event 1 claims copied_seq advanced by len(part1)+2 (wrong!), even though
		// event 2 strictly advances and ends at c2+len(part1)+len(part2). Event-boundary check must reject it.
		clientChunks := []fakeconn.Chunk{
			makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, "POST /v1/m1 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n"),
			makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(10*time.Millisecond), "GET /v1/m2 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n"),
		}
		destChunks := []fakeconn.Chunk{
			makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1+uint32(len(r1Part))), base.Add(2*time.Millisecond), r1Part),
			makeGapChunk(fakeconn.FromDest, 3, kernelRespSeq(c2), base.Add(5*time.Millisecond), "tail"),
			makeGapChunk(fakeconn.FromDest, 4, kernelRespSeq(c2+uint32(len(part1))+2), base.Add(12*time.Millisecond), part1),
			makeGapChunk(fakeconn.FromDest, 5, kernelRespSeq(c2+uint32(len(part1)+len(part2))), base.Add(14*time.Millisecond), part2),
		}
		mocks, _, _, err := runHTTP1GapRecordV2(t, clientChunks, destChunks)
		if !errors.Is(err, errHTTP1ResyncUnordered) {
			t.Fatalf("recordV2 error = %v, want errHTTP1ResyncUnordered", err)
		}
		if len(mocks) != 0 {
			t.Fatalf("expected 0 mocks on mid-event boundary mismatch, got %d", len(mocks))
		}
	})
}

func TestRecordV2_ResponseGapLateNextRequestOverlapFailsClosed(t *testing.T) {
	// Zero-residue re-align where req3 arrives asynchronously AFTER recordV2
	// defers pendingConfirm, with req3.ConnSeq <= resp2.ConnSeq -> pendingConfirm
	// overlap check must reject and emit 0 mocks (kills deferred-overlap mutants).
	base := time.Now().Add(-time.Second)
	supervisor.ResetLeftOutWarningsForTest()

	r1Part := "HTTP/1.1 200 OK\r\nContent-Length: 500\r\n\r\npart"
	resp2 := "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nresp2"
	const c1 uint32 = 100
	const c2 uint32 = 700
	c2End := c2 + uint32(len(resp2))

	clientCh := make(chan fakeconn.Chunk, 4)
	destCh := make(chan fakeconn.Chunk, 4)

	clientCh <- makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, "GET /v1/l1 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n")
	destCh <- makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1+uint32(len(r1Part))), base.Add(2*time.Millisecond), r1Part)
	clientCh <- makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(5*time.Millisecond), "GET /v1/l2 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n")
	destCh <- makeGapChunk(fakeconn.FromDest, 3, kernelRespSeq(c2End), base.Add(10*time.Millisecond), resp2)

	// Deliver req3 AFTER recordV2 enters pendingConfirm wait, with ConnSeq <= resp2.ConnSeq.
	go func() {
		time.Sleep(30 * time.Millisecond)
		clientCh <- makeGapChunk(fakeconn.FromClient, 3, kernelReqSeq(c2+10), base.Add(12*time.Millisecond), "GET /v1/l3 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n")
		close(clientCh)
		close(destCh)
	}()

	mocksCh := make(chan *models.Mock, 4)
	sess := &supervisor.Session{
		ClientStream: fakeconn.New(clientCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80}),
		DestStream:   fakeconn.New(destCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80}),
		Mocks:        mocksCh,
		Logger:       zap.NewNop(),
		ClientConnID: "late-next-overlap",
		Ctx:          context.Background(),
	}

	h := New(zap.NewNop()).(*HTTP)
	err := h.recordV2(context.Background(), sess)
	close(mocksCh)
	if !errors.Is(err, errHTTP1ResyncUnordered) {
		t.Fatalf("recordV2 error = %v, want errHTTP1ResyncUnordered", err)
	}
	if len(mocksCh) != 0 {
		t.Fatalf("expected 0 mocks on late-next overlap, got %d", len(mocksCh))
	}
}

func TestRecordV2_ResponseGapPipelinedEmbeddedMessageFailsClosed(t *testing.T) {
	// Pipelined HTTP/1.1 request sent mid-response while the damaged response's
	// body contains a complete embedded HTTP/1 message starting at the exact
	// copied_seq where the pipelined request was sent. Both Content-Length and
	// chunked damaged responses, with or without DropBefore residue and at
	// pipeline depth 1 or depth 2, must fail closed with zero mispaired mocks.
	fakeResp := "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 12\r\n\r\nFAKE-ANSWER!"
	cases := []struct {
		name    string
		chunked bool
		residue bool
		depth2  bool
	}{
		{name: "content_length_with_residue", chunked: false, residue: true, depth2: false},
		{name: "content_length_no_residue_depth2", chunked: false, residue: false, depth2: true},
		{name: "chunked_with_residue", chunked: true, residue: true, depth2: false},
		{name: "chunked_no_residue_depth2", chunked: true, residue: false, depth2: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := time.Now().Add(-time.Second)
			supervisor.ResetLeftOutWarningsForTest()

			req1 := "GET /v1/u1 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n"
			resp1 := "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nreal1"
			req2 := "GET /v1/u2 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n"
			req3 := "GET /v1/u3 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n"
			resp3 := "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nreal3"
			req4 := "GET /v1/u4 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n"
			resp4 := "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nreal4"

			preBody := strings.Repeat("A", 12000)
			postBody := strings.Repeat("B", 8000)
			var resp2 string
			if tc.chunked {
				chunkPayload := preBody + fakeResp + postBody
				resp2 = fmt.Sprintf("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", len(chunkPayload), chunkPayload)
			} else {
				body := preBody + fakeResp + postBody
				resp2 = fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
			}
			embedOff := strings.Index(resp2, fakeResp)
			if embedOff < 4096 {
				t.Fatalf("unexpected embedded offset %d", embedOff)
			}

			var clientChunks, destChunks []fakeconn.Chunk
			var cSeq, dSeq uint64
			copied := uint32(0x1000)
			step := 0
			nextAt := func() time.Time {
				step++
				return base.Add(time.Duration(step) * time.Millisecond)
			}
			addReq := func(raw string) {
				cSeq++
				clientChunks = append(clientChunks, makeGapChunk(fakeconn.FromClient, cSeq, kernelReqSeq(copied), nextAt(), raw))
			}
			addResp := func(raw string) {
				dSeq++
				copied += uint32(len(raw))
				destChunks = append(destChunks, makeGapChunk(fakeconn.FromDest, dSeq, kernelRespSeq(copied), nextAt(), raw))
			}
			addHole := func(lost string) {
				dSeq++
				copied += uint32(len(lost))
			}

			// Exchange 1: intact.
			addReq(req1)
			addResp(resp1)

			// Exchange 2: damaged mid-body; embedded fakeResp starts at embedOff.
			addReq(req2)
			addResp(resp2[:4096])
			if tc.residue {
				addHole(resp2[4096:8192])
				addResp(resp2[8192:embedOff])
			} else {
				addHole(resp2[4096:embedOff])
			}

			// Exchange 3 pipelined at exact start of embedded fakeResp inside resp2.
			addReq(req3)
			addResp(resp2[embedOff : embedOff+len(fakeResp)])

			if tc.depth2 {
				// Exchange 4 pipelined right after embedded fakeResp, before tail of resp2.
				addReq(req4)
				addResp(resp2[embedOff+len(fakeResp):])
				addResp(resp3)
				addResp(resp4)
			} else {
				// Rest of resp2 and real resp3 arrive before non-pipelined req4.
				addResp(resp2[embedOff+len(fakeResp):])
				addResp(resp3)
				addReq(req4)
				addResp(resp4)
			}

			mocks, _, _, err := runHTTP1GapRecordV2(t, clientChunks, destChunks)
			if err == nil {
				t.Fatalf("expected fail-closed error on pipelined embedded message, got nil (mocks=%d)", len(mocks))
			}
			for _, m := range mocks {
				if m.Spec.HTTPReq != nil && m.Spec.HTTPReq.URL == "/v1/u3" {
					t.Fatalf("pipelined /v1/u3 emitted wrong mock with body %q", m.Spec.HTTPResp.Body)
				}
				if m.Spec.HTTPResp != nil && m.Spec.HTTPResp.Body == "FAKE-ANSWER!" {
					t.Fatalf("emitted embedded fake mock for %s", m.Spec.HTTPReq.URL)
				}
			}
		})
	}
}

func TestRecordV2_ResponseGapCloseDelimitedEOFEndProofFailsClosed(t *testing.T) {
	runClose := func(t *testing.T, clientChunks, destChunks []fakeconn.Chunk) ([]*models.Mock, error) {
		t.Helper()
		supervisor.ResetLeftOutWarningsForTest()
		clientCh := make(chan fakeconn.Chunk, len(clientChunks)+1)
		for _, c := range clientChunks {
			clientCh <- c
		}
		close(clientCh)
		destCh := make(chan fakeconn.Chunk, len(destChunks)+1)
		for _, c := range destChunks {
			destCh <- c
		}
		close(destCh)
		mocksCh := make(chan *models.Mock, 8)
		sess := &supervisor.Session{
			ClientStream: fakeconn.New(clientCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80}),
			DestStream:   fakeconn.New(destCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80}),
			Mocks:        mocksCh,
			Logger:       zap.NewNop(),
			ClientConnID: "close-delimited-resync",
			Ctx:          context.Background(),
		}
		sess.MarkPeerEnded(fakeconn.FromDest, false)
		h := New(zap.NewNop()).(*HTTP)
		err := h.recordV2(context.Background(), sess)
		close(mocksCh)
		var mocks []*models.Mock
		for m := range mocksCh {
			mocks = append(mocks, m)
		}
		return mocks, err
	}

	t.Run("mismatched_copied_seq_fails_closed", func(t *testing.T) {
		base := time.Now().Add(-time.Second)
		fakeClose := "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\nFAKE-CLOSE"
		const c1 uint32 = 1000
		resp1Head := "HTTP/1.1 200 OK\r\nContent-Length: 500\r\n\r\npart1"
		const c2 uint32 = 1540
		// Hole ate 120 bytes of real resp2 head ahead of the embedded close-delimited
		// message; DestStream then hits clean server close (PeerClosed).
		c2End := c2 + 120 + uint32(len(fakeClose))

		clientChunks := []fakeconn.Chunk{
			makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, "POST /v1/c1 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n"),
			makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(10*time.Millisecond), "GET /v1/c2 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n"),
		}
		destChunks := []fakeconn.Chunk{
			makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1+uint32(len(resp1Head))), base.Add(2*time.Millisecond), resp1Head),
			makeGapChunk(fakeconn.FromDest, 3, kernelRespSeq(c2End), base.Add(15*time.Millisecond), fakeClose),
		}

		mocks, err := runClose(t, clientChunks, destChunks)
		if !errors.Is(err, errHTTP1ResyncUnordered) {
			t.Fatalf("recordV2 error = %v, want errHTTP1ResyncUnordered on close-delimited copied_seq mismatch", err)
		}
		if len(mocks) != 0 {
			t.Fatalf("recorded %d wrong mocks on close-delimited mismatch, want 0", len(mocks))
		}
	})

	t.Run("exact_copied_seq_succeeds", func(t *testing.T) {
		base := time.Now().Add(-time.Second)
		realClose := "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\nREAL-CLOSE"
		const c1 uint32 = 1000
		resp1Head := "HTTP/1.1 200 OK\r\nContent-Length: 500\r\n\r\npart1"
		const c2 uint32 = 1540
		c2End := c2 + uint32(len(realClose))

		clientChunks := []fakeconn.Chunk{
			makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, "POST /v1/c1 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n"),
			makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(10*time.Millisecond), "GET /v1/c2 HTTP/1.1\r\nHost: svc.local:80\r\n\r\n"),
		}
		destChunks := []fakeconn.Chunk{
			makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1+uint32(len(resp1Head))), base.Add(2*time.Millisecond), resp1Head),
			makeGapChunk(fakeconn.FromDest, 3, kernelRespSeq(c2End), base.Add(15*time.Millisecond), realClose),
		}

		mocks, err := runClose(t, clientChunks, destChunks)
		if err != nil {
			t.Fatalf("recordV2 error = %v, want nil on honest close-delimited re-align", err)
		}
		if len(mocks) != 1 || mocks[0].Spec.HTTPResp.Body != "REAL-CLOSE" {
			t.Fatalf("mocks = %+v, want single REAL-CLOSE mock", mocks)
		}
	})
}

func TestRecordV2_ConsecutiveHolesDoNotNotifyResyncedMidHole2(t *testing.T) {
	// Exchange 1 hits hole #1, Exchange 2 re-aligns (held in pendingConfirm),
	// Exchange 3 proves its prefix and hits hole #2, and Exchange 4 re-aligns
	// cleanly before EOF. Confirming Exchange 2 inside hole #2's handler must
	// emit Exchange 2 WITHOUT invoking WithResyncedHook (so the connection's
	// unrecorded span stays open across hole #2); WithResyncedHook must fire
	// only once (when Exchange 4 confirms cleanly at EOF).
	base := time.Now().Add(-time.Second)
	supervisor.ResetLeftOutWarningsForTest()

	r1Part := "HTTP/1.1 200 OK\r\nContent-Length: 500\r\n\r\npart1"
	r2 := "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nr2"
	r3Part := "HTTP/1.1 200 OK\r\nContent-Length: 500\r\n\r\npart3"
	r4 := "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nr4"

	const c1 uint32 = 100
	c1Part := c1 + uint32(len(r1Part))
	c2 := c1 + 540
	c2End := c2 + uint32(len(r2))
	c3Part := c2End + uint32(len(r3Part))
	c4 := c2End + 540
	c4End := c4 + uint32(len(r4))

	clientCh := make(chan fakeconn.Chunk, 8)
	destCh := make(chan fakeconn.Chunk, 12)
	clientCh <- makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, "POST /h1 HTTP/1.1\r\nHost: svc.local\r\n\r\n")
	clientCh <- makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(10*time.Millisecond), "GET /h2 HTTP/1.1\r\nHost: svc.local\r\n\r\n")
	clientCh <- makeGapChunk(fakeconn.FromClient, 3, kernelReqSeq(c2End), base.Add(20*time.Millisecond), "POST /h3 HTTP/1.1\r\nHost: svc.local\r\n\r\n")
	clientCh <- makeGapChunk(fakeconn.FromClient, 4, kernelReqSeq(c4), base.Add(30*time.Millisecond), "GET /h4 HTTP/1.1\r\nHost: svc.local\r\n\r\n")
	close(clientCh)

	destCh <- makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1Part), base.Add(2*time.Millisecond), r1Part)
	destCh <- makeGapChunk(fakeconn.FromDest, 3, kernelRespSeq(c2), base.Add(5*time.Millisecond), "tail1")
	destCh <- makeGapChunk(fakeconn.FromDest, 4, kernelRespSeq(c2End), base.Add(12*time.Millisecond), r2)
	destCh <- makeGapChunk(fakeconn.FromDest, 5, kernelRespSeq(c3Part), base.Add(22*time.Millisecond), r3Part)
	destCh <- makeGapChunk(fakeconn.FromDest, 7, kernelRespSeq(c4), base.Add(25*time.Millisecond), "tail3")
	destCh <- makeGapChunk(fakeconn.FromDest, 8, kernelRespSeq(c4End), base.Add(32*time.Millisecond), r4)
	close(destCh)

	resyncCalls := 0
	ctx := supervisor.WithResyncedHook(context.Background(), func() {
		resyncCalls++
	})
	mocksCh := make(chan *models.Mock, 8)
	sess := &supervisor.Session{
		ClientStream: fakeconn.New(clientCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80}),
		DestStream:   fakeconn.New(destCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80}),
		Mocks:        mocksCh,
		Logger:       zap.NewNop(),
		ClientConnID: "consecutive-holes-resync",
		Ctx:          ctx,
	}

	h := New(zap.NewNop()).(*HTTP)
	if err := h.recordV2(ctx, sess); err != nil {
		t.Fatalf("recordV2 error = %v, want nil", err)
	}
	close(mocksCh)
	var bodies []string
	for m := range mocksCh {
		bodies = append(bodies, m.Spec.HTTPResp.Body)
	}
	if len(bodies) != 2 || bodies[0] != "r2" || bodies[1] != "r4" {
		t.Fatalf("emitted bodies = %v, want [r2 r4]", bodies)
	}
	if resyncCalls != 1 {
		t.Fatalf("NotifyResynced called %d times, want exactly 1 (must not close unrecorded span across hole #2)", resyncCalls)
	}
}

func TestRecordV2_ResponseGapBackToBackEmbeddedMessagesAndFramingRule(t *testing.T) {
	// Two back-to-back embedded HTTP/1 messages inside a damaged response body
	// with pipelined requests sent at each embedded boundary. Re-alignment is
	// armed ONLY when the damaged response has a provable Content-Length framed
	// end (which rejects pipelining inside the framed body); chunked, head-cut,
	// and pre-first-byte holes fail closed and name the loss. Plain non-pipelined
	// Content-Length keep-alive still recovers all post-hole exchanges.
	fake1 := "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 12\r\n\r\nFAKE-ANSWER!"
	fake2 := "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 12\r\n\r\nFAKE-SECOND!"
	makeBody := func(tag string, n int) string {
		prefix := "BODY-" + tag + "-"
		if len(prefix) >= n {
			return prefix[:n]
		}
		return prefix + strings.Repeat("x", n-len(prefix))
	}
	makeCLResp := func(body string) string {
		return fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	}
	makeChunkedResp := func(body string) string {
		return fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", len(body), body)
	}
	makeReq := func(p string) string {
		return fmt.Sprintf("GET %s HTTP/1.1\r\nHost: ov.test:8080\r\n\r\n", p)
	}

	type b2bCase struct {
		name     string
		mode     string
		wantErr  bool
		mustKeep []string
		mustLose string
	}
	cases := []b2bCase{
		{name: "chunked", mode: "chunked", wantErr: true, mustKeep: []string{"/ov/b1", "/ov/b2"}, mustLose: "GET ov.test:8080/ov/b3"},
		{name: "chunked_residue", mode: "chunked-residue", wantErr: true, mustKeep: []string{"/ov/b1", "/ov/b2"}, mustLose: "GET ov.test:8080/ov/b3"},
		{name: "headhole", mode: "headhole", wantErr: true, mustKeep: []string{"/ov/b1", "/ov/b2"}, mustLose: "GET ov.test:8080/ov/b3"},
		{name: "firstbyte", mode: "firstbyte", wantErr: true, mustKeep: []string{"/ov/b1", "/ov/b2"}, mustLose: "GET ov.test:8080/ov/b3"},
		{name: "content_length_bound", mode: "cl", wantErr: true, mustKeep: []string{"/ov/b1", "/ov/b2"}, mustLose: "GET ov.test:8080/ov/b3"},
		{name: "chunked_close", mode: "chunked-close", wantErr: true, mustKeep: []string{"/ov/c1", "/ov/c2"}, mustLose: "GET ov.test:8080/ov/c3"},
		{name: "plain_keep", mode: "plain-keep", wantErr: false, mustKeep: []string{"/ov/k1", "/ov/k2", "/ov/k4", "/ov/k5", "/ov/k6"}, mustLose: "GET ov.test:8080/ov/k3"},
		{name: "plain_keep_last", mode: "plain-keep-last", wantErr: false, mustKeep: []string{"/ov/k1", "/ov/k2", "/ov/k4"}, mustLose: "GET ov.test:8080/ov/k3"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := time.Now().Add(-time.Second)
			supervisor.ResetLeftOutWarningsForTest()

			var clientChunks, destChunks []fakeconn.Chunk
			var cSeq, dSeq uint64
			copied := uint32(0x1000)
			step := 0
			nextAt := func() time.Time {
				step++
				return base.Add(time.Duration(step) * time.Millisecond)
			}
			addReq := func(raw string) {
				cSeq++
				clientChunks = append(clientChunks, makeGapChunk(fakeconn.FromClient, cSeq, kernelReqSeq(copied), nextAt(), raw))
			}
			addResp := func(raw string) {
				dSeq++
				copied += uint32(len(raw))
				destChunks = append(destChunks, makeGapChunk(fakeconn.FromDest, dSeq, kernelRespSeq(copied), nextAt(), raw))
			}
			addRespChunks := func(raw string, sz int) {
				for len(raw) > 0 {
					n := min(len(raw), sz)
					addResp(raw[:n])
					raw = raw[n:]
				}
			}
			addHole := func(lost string) {
				dSeq++
				copied += uint32(len(lost))
			}

			wantBodies := map[string]string{}
			if tc.mode == "plain-keep" || tc.mode == "plain-keep-last" {
				n := 6
				if tc.mode == "plain-keep-last" {
					n = 4
				}
				for i := 1; i <= n; i++ {
					p := fmt.Sprintf("/ov/k%d", i)
					sz := 1800 + i
					if i == 3 {
						sz = 128 << 10
					}
					body := makeBody(p, sz)
					wantBodies[p] = body
					addReq(makeReq(p))
					r := makeCLResp(body)
					if i == 3 {
						addResp(r[:32<<10])
						addHole(r[32<<10 : 96<<10])
						addResp(r[96<<10:])
						continue
					}
					addResp(r)
				}
			} else {
				pfx := "/ov/b"
				if tc.mode == "chunked-close" {
					pfx = "/ov/c"
				}
				for i := 1; i <= 2; i++ {
					p := fmt.Sprintf("%s%d", pfx, i)
					body := makeBody(p, 1500+i)
					wantBodies[p] = body
					addReq(makeReq(p))
					addResp(makeCLResp(body))
				}
				p3 := pfx + "3"
				body3 := makeBody(p3, 40000) + fake1 + fake2 + makeBody(p3+"t", 20000)
				wantBodies[p3] = body3
				addReq(makeReq(p3))
				var r3 string
				if strings.HasPrefix(tc.mode, "chunked") {
					r3 = makeChunkedResp(body3)
				} else {
					r3 = makeCLResp(body3)
				}
				x := strings.Index(r3, fake1)
				y := x + len(fake1)
				switch tc.mode {
				case "chunked", "cl", "chunked-close":
					addResp(r3[:8<<10])
					addHole(r3[8<<10 : x])
				case "chunked-residue":
					addResp(r3[:8<<10])
					addHole(r3[8<<10 : 24<<10])
					addRespChunks(r3[24<<10:x], 8<<10)
				case "headhole":
					addResp(r3[:20])
					addHole(r3[20:x])
				case "firstbyte":
					addHole(r3[:x])
				}
				p4, p5 := pfx+"4", pfx+"5"
				wantBodies[p4] = makeBody(p4, 1704)
				wantBodies[p5] = makeBody(p5, 1705)
				addReq(makeReq(p4))
				addResp(r3[x:y])
				addReq(makeReq(p5))
				addResp(r3[y : y+len(fake2)])
				addRespChunks(r3[y+len(fake2):], 8<<10)
				addResp(makeCLResp(wantBodies[p4]))
				addResp(makeCLResp(wantBodies[p5]))
				if tc.mode != "chunked-close" {
					p6 := pfx + "6"
					wantBodies[p6] = makeBody(p6, 1706)
					addReq(makeReq(p6))
					addResp(makeCLResp(wantBodies[p6]))
				}
			}

			mocks, leftOut, _, err := runHTTP1GapRecordV2(t, clientChunks, destChunks)
			if tc.wantErr && err == nil {
				t.Fatalf("expected fail-closed error for %s, got nil (mocks=%d)", tc.name, len(mocks))
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error for %s: %v", tc.name, err)
			}
			gotByPath := map[string]string{}
			for _, m := range mocks {
				if m.Spec.HTTPReq == nil || m.Spec.HTTPResp == nil {
					continue
				}
				u := m.Spec.HTTPReq.URL
				want, ok := wantBodies[u]
				if !ok || m.Spec.HTTPResp.Body != want {
					t.Fatalf("%s emitted WRONG mock for %s: got len=%d body=%q", tc.name, u, len(m.Spec.HTTPResp.Body), m.Spec.HTTPResp.Body[:min(len(m.Spec.HTTPResp.Body), 40)])
				}
				gotByPath[u] = m.Spec.HTTPResp.Body
			}
			for _, keep := range tc.mustKeep {
				if _, ok := gotByPath[keep]; !ok {
					t.Fatalf("%s missing expected mock %s (got=%v)", tc.name, keep, gotByPath)
				}
			}
			sawLost := false
			for _, ev := range leftOut {
				if ev.exchange == tc.mustLose {
					sawLost = true
				}
			}
			if !sawLost {
				t.Fatalf("%s did not name lost exchange %q in leftOut=%+v", tc.name, tc.mustLose, leftOut)
			}
		})
	}
}

func TestRecordV2_ConsecutiveHoleBeforeConfirmingStatusProofFailsClosed(t *testing.T) {
	// Exchange 1 hits a Content-Length hole; Exchange 2 re-aligns and is held
	// in pendingConfirm; Exchange 3 receives only an incomplete status line
	// prefix ("HTTP/1.1 200") before hole #2 strikes. Hole #2 must NOT confirm
	// or emit Exchange 2 — both Exchange 2 and Exchange 3 fail closed and are named.
	base := time.Now().Add(-time.Second)
	supervisor.ResetLeftOutWarningsForTest()

	r1Part := "HTTP/1.1 200 OK\r\nContent-Length: 500\r\n\r\npart1"
	r2 := "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nr2"
	r3Incomplete := "HTTP/1.1 200"

	const c1 uint32 = 100
	c1Part := c1 + uint32(len(r1Part))
	c2 := c1 + 560
	c2End := c2 + uint32(len(r2))
	c3Part := c2End + uint32(len(r3Incomplete))

	clientChunks := []fakeconn.Chunk{
		makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, "POST /u1 HTTP/1.1\r\nHost: svc.local\r\n\r\n"),
		makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(10*time.Millisecond), "GET /u2 HTTP/1.1\r\nHost: svc.local\r\n\r\n"),
		makeGapChunk(fakeconn.FromClient, 3, kernelReqSeq(c2End), base.Add(20*time.Millisecond), "GET /u3 HTTP/1.1\r\nHost: svc.local\r\n\r\n"),
	}
	destChunks := []fakeconn.Chunk{
		makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1Part), base.Add(2*time.Millisecond), r1Part),
		makeGapChunk(fakeconn.FromDest, 3, kernelRespSeq(c2), base.Add(5*time.Millisecond), "tail1"),
		makeGapChunk(fakeconn.FromDest, 4, kernelRespSeq(c2End), base.Add(12*time.Millisecond), r2),
		makeGapChunk(fakeconn.FromDest, 5, kernelRespSeq(c3Part), base.Add(22*time.Millisecond), r3Incomplete),
		// SeqNo 6 dropped: hole #2 interrupts Exchange 3 before its status line completes.
		makeGapChunk(fakeconn.FromDest, 7, kernelRespSeq(c3Part+100), base.Add(25*time.Millisecond), "tail3"),
	}

	mocks, leftOut, _, err := runHTTP1GapRecordV2(t, clientChunks, destChunks)
	if !errors.Is(err, errHTTP1ResyncUnordered) {
		t.Fatalf("recordV2 error = %v, want errHTTP1ResyncUnordered", err)
	}
	if len(mocks) != 0 {
		t.Fatalf("emitted %d mocks (%+v), want 0 (unproven pendingConfirm must not emit on hole #2)", len(mocks), mocks)
	}
	var sawU1, sawU2, sawU3 bool
	for _, ev := range leftOut {
		switch ev.exchange {
		case "POST svc.local/u1":
			sawU1 = true
		case "GET svc.local/u2":
			sawU2 = true
		case "GET svc.local/u3":
			sawU3 = true
		}
	}
	if !sawU1 || !sawU2 || !sawU3 {
		t.Fatalf("leftOut = %+v, want u1, u2, and u3 all named", leftOut)
	}
}

func TestRecordV2_SpilledLargeContentLengthResponseHoleRealignsAndBoundsPipelining(t *testing.T) {
	// Proves the large-body spill and response-gap resync integration: when a large Content-Length response
	// spills >threshold bytes to BodySpill before a capture hole (so finalResp
	// holds only the headers while bodyRead tracks spilled bytes):
	// (a) a non-pipelined follow-up after the full CL end re-aligns cleanly,
	// (b) a pipelined request sent inside the spilled CL body fails closed
	//     with zero wrong mocks (proving head+bodyRead, not len(finalResp), is
	//     passed to damagedResponseMinNextCopiedSeq), and
	// (c) a spill write failure reports a named LeftOutBodySpillFailed exchange.
	origThresh := largeRespSpillThreshold
	largeRespSpillThreshold = 4 << 10
	t.Cleanup(func() { largeRespSpillThreshold = origThresh })

	fake1 := "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 12\r\n\r\nFAKE-ANSWER!"
	fake2 := "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 12\r\n\r\nFAKE-SECOND!"
	body1 := strings.Repeat("S", 16<<10) + fake1 + fake2 + strings.Repeat("T", 16<<10)
	resp1 := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: %d\r\n\r\n%s", len(body1), body1)
	resp2 := "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 7\r\n\r\nafter-2"
	resp3 := "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 7\r\n\r\nafter-3"

	runWithSpill := func(t *testing.T, opener supervisor.BodySpillOpener, clientChunks, destChunks []fakeconn.Chunk) ([]*models.Mock, []gapTestEvent, error) {
		t.Helper()
		clientCh := make(chan fakeconn.Chunk, len(clientChunks))
		for _, c := range clientChunks {
			clientCh <- c
		}
		close(clientCh)
		destCh := make(chan fakeconn.Chunk, len(destChunks))
		for _, c := range destChunks {
			destCh <- c
		}
		close(destCh)
		var leftOut []gapTestEvent
		ctx := supervisor.WithBodySpillOpener(context.Background(), opener)
		ctx = supervisor.WithLeftOutHook(ctx, func(_ models.Kind, exchange, reason string) {
			leftOut = append(leftOut, gapTestEvent{exchange: exchange, reason: reason})
		})
		mocksCh := make(chan *models.Mock, 8)
		sess := &supervisor.Session{
			ClientStream: fakeconn.New(clientCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80}),
			DestStream:   fakeconn.New(destCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80}),
			Mocks:        mocksCh,
			Logger:       zap.NewNop(),
			ClientConnID: "spilled-cl-resync-" + t.Name(),
			Ctx:          ctx,
		}
		h := New(zap.NewNop()).(*HTTP)
		err := h.recordV2(ctx, sess)
		close(mocksCh)
		var mocks []*models.Mock
		for m := range mocksCh {
			mocks = append(mocks, m)
		}
		return mocks, leftOut, err
	}

	t.Run("non_pipelined_spilled_cl_realigns", func(t *testing.T) {
		base := time.Now().Add(-time.Second)
		opener, _ := newTestTempBodySpillOpener(t, 1<<20)
		copied := uint32(0x2000)
		c1 := copied
		pre1 := resp1[:6<<10]
		pre2 := resp1[6<<10 : 12<<10]
		hole := resp1[12<<10 : 20<<10]
		tail := resp1[20<<10:]
		c1Pre1 := c1 + uint32(len(pre1))
		c1Pre2 := c1Pre1 + uint32(len(pre2))
		c1End := c1 + uint32(len(resp1))
		c2End := c1End + uint32(len(resp2))
		c3End := c2End + uint32(len(resp3))

		clientChunks := []fakeconn.Chunk{
			makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, "GET /sp/big1 HTTP/1.1\r\nHost: svc.local\r\n\r\n"),
			makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c1End), base.Add(10*time.Millisecond), "GET /sp/ok2 HTTP/1.1\r\nHost: svc.local\r\n\r\n"),
			makeGapChunk(fakeconn.FromClient, 3, kernelReqSeq(c2End), base.Add(20*time.Millisecond), "GET /sp/ok3 HTTP/1.1\r\nHost: svc.local\r\n\r\n"),
		}
		destChunks := []fakeconn.Chunk{
			makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1Pre1), base.Add(1*time.Millisecond), pre1),
			makeGapChunk(fakeconn.FromDest, 2, kernelRespSeq(c1Pre2), base.Add(2*time.Millisecond), pre2),
			// SeqNo 3 dropped (hole of len(hole) bytes mid-spilled-body).
			makeGapChunk(fakeconn.FromDest, 4, kernelRespSeq(c1End), base.Add(5*time.Millisecond), tail),
			makeGapChunk(fakeconn.FromDest, 5, kernelRespSeq(c2End), base.Add(12*time.Millisecond), resp2),
			makeGapChunk(fakeconn.FromDest, 6, kernelRespSeq(c3End), base.Add(22*time.Millisecond), resp3),
		}
		_ = hole
		mocks, leftOut, err := runWithSpill(t, opener, clientChunks, destChunks)
		if err != nil {
			t.Fatalf("recordV2 error = %v, want nil", err)
		}
		if len(mocks) != 2 || mocks[0].Spec.HTTPResp.Body != "after-2" || mocks[1].Spec.HTTPResp.Body != "after-3" {
			t.Fatalf("mocks = %+v, want [after-2 after-3]", mocks)
		}
		if len(leftOut) != 1 || leftOut[0].exchange != "GET svc.local/sp/big1" {
			t.Fatalf("leftOut = %+v, want [GET svc.local/sp/big1]", leftOut)
		}
	})

	t.Run("pipelined_inside_spilled_cl_fails_closed", func(t *testing.T) {
		base := time.Now().Add(-time.Second)
		opener, _ := newTestTempBodySpillOpener(t, 1<<20)
		x := strings.Index(resp1, fake1)
		y := x + len(fake1)
		c1 := uint32(0x3000)
		pre1 := resp1[:6<<10]
		pre2 := resp1[6<<10 : 12<<10]
		c1Pre1 := c1 + uint32(len(pre1))
		c1Pre2 := c1Pre1 + uint32(len(pre2))
		cx := c1 + uint32(x)
		cy := c1 + uint32(y)
		cyEnd := cy + uint32(len(fake2))
		c1End := c1 + uint32(len(resp1))
		c2End := c1End + uint32(len(resp2))
		c3End := c2End + uint32(len(resp3))

		clientChunks := []fakeconn.Chunk{
			makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, "GET /sp/big1 HTTP/1.1\r\nHost: svc.local\r\n\r\n"),
			makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(cx), base.Add(10*time.Millisecond), "GET /sp/p2 HTTP/1.1\r\nHost: svc.local\r\n\r\n"),
			makeGapChunk(fakeconn.FromClient, 3, kernelReqSeq(cy), base.Add(12*time.Millisecond), "GET /sp/p3 HTTP/1.1\r\nHost: svc.local\r\n\r\n"),
		}
		destChunks := []fakeconn.Chunk{
			makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1Pre1), base.Add(1*time.Millisecond), pre1),
			makeGapChunk(fakeconn.FromDest, 2, kernelRespSeq(c1Pre2), base.Add(2*time.Millisecond), pre2),
			// Hole up to fake1; pipelined p2 at cx, p3 at cy.
			makeGapChunk(fakeconn.FromDest, 4, kernelRespSeq(cy), base.Add(11*time.Millisecond), resp1[x:y]),
			makeGapChunk(fakeconn.FromDest, 5, kernelRespSeq(cyEnd), base.Add(13*time.Millisecond), resp1[y:y+len(fake2)]),
			makeGapChunk(fakeconn.FromDest, 6, kernelRespSeq(c1End), base.Add(14*time.Millisecond), resp1[y+len(fake2):]),
			makeGapChunk(fakeconn.FromDest, 7, kernelRespSeq(c2End), base.Add(15*time.Millisecond), resp2),
			makeGapChunk(fakeconn.FromDest, 8, kernelRespSeq(c3End), base.Add(16*time.Millisecond), resp3),
		}
		mocks, leftOut, err := runWithSpill(t, opener, clientChunks, destChunks)
		if !errors.Is(err, errHTTP1ResyncUnordered) {
			t.Fatalf("recordV2 error = %v, want errHTTP1ResyncUnordered", err)
		}
		if len(mocks) != 0 {
			t.Fatalf("pipelined spilled CL emitted %d wrong mocks", len(mocks))
		}
		if len(leftOut) < 2 || leftOut[0].exchange != "GET svc.local/sp/big1" || leftOut[1].exchange != "GET svc.local/sp/p2" {
			t.Fatalf("leftOut = %+v, want big1 and p2 named", leftOut)
		}
	})

	t.Run("spill_write_failure_names_left_out_exchange", func(t *testing.T) {
		base := time.Now().Add(-time.Second)
		// Tiny 5 KiB spill budget forces BodySpill write failure mid-body.
		opener, _ := newTestTempBodySpillOpener(t, 5<<10)
		clientChunks := []fakeconn.Chunk{
			makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(100), base, "POST /sp/fail?secret=no HTTP/1.1\r\nHost: svc.local\r\n\r\n"),
			makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(100+uint32(len(resp1))), base.Add(10*time.Millisecond), "GET /sp/next HTTP/1.1\r\nHost: svc.local\r\n\r\n"),
		}
		destChunks := []fakeconn.Chunk{
			makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(100+uint32(len(resp1))), base.Add(2*time.Millisecond), resp1),
			makeGapChunk(fakeconn.FromDest, 2, kernelRespSeq(100+uint32(len(resp1)+len(resp2))), base.Add(12*time.Millisecond), resp2),
		}
		mocks, leftOut, err := runWithSpill(t, opener, clientChunks, destChunks)
		if err != nil {
			t.Fatalf("recordV2 error = %v, want nil (connection kept after spill failure)", err)
		}
		if len(mocks) != 1 || mocks[0].Spec.HTTPResp.Body != "after-2" {
			t.Fatalf("mocks = %+v, want [after-2]", mocks)
		}
		if len(leftOut) != 1 || leftOut[0].exchange != "POST svc.local/sp/fail" || !strings.Contains(leftOut[0].reason, supervisor.LeftOutBodySpillFailed) {
			t.Fatalf("leftOut = %+v, want named POST svc.local/sp/fail with %s", leftOut, supervisor.LeftOutBodySpillFailed)
		}
	})
}

type failingOnWriteSpill struct {
	onWrite func()
}

func (f *failingOnWriteSpill) Write(p []byte) (int, error) {
	if f.onWrite != nil {
		f.onWrite()
	}
	return 0, errors.New("injected spill write failure")
}
func (f *failingOnWriteSpill) ReadAt([]byte, int64) (int, error) { return 0, io.EOF }
func (f *failingOnWriteSpill) Size() int64                       { return 0 }
func (f *failingOnWriteSpill) Close() error                      { return nil }

func TestRecordV2_ConfirmingPendingSpillWriteFailureHonorsValidation(t *testing.T) {
	origThresh := largeRespSpillThreshold
	largeRespSpillThreshold = 4 << 10
	t.Cleanup(func() { largeRespSpillThreshold = origThresh })

	resp0Body := strings.Repeat("A", 40)
	resp0 := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(resp0Body), resp0Body)
	resp0Pre := resp0[:len(resp0)-20]
	resp2 := "HTTP/1.1 200 OK\r\nContent-Length: 7\r\n\r\nafter-2"
	resp3Body := strings.Repeat("B", 16<<10)
	resp3 := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(resp3Body), resp3Body)

	for _, abortDest := range []bool{true, false} {
		name := "clean_drain_confirms_pending"
		if abortDest {
			name = "aborted_dest_fails_closed"
		}
		t.Run(name, func(t *testing.T) {
			base := time.Now().Add(-time.Second)
			supervisor.ResetLeftOutWarningsForTest()

			const c1 uint32 = 100
			c1Pre := c1 + uint32(len(resp0Pre))
			c2 := c1 + uint32(len(resp0))
			c2End := c2 + uint32(len(resp2))
			resp3Part1 := resp3[:6<<10]
			resp3Part2 := resp3[6<<10:]
			c3Part1 := c2End + uint32(len(resp3Part1))
			c3End := c2End + uint32(len(resp3))

			clientCh := make(chan fakeconn.Chunk, 8)
			clientCh <- makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, "GET /cf/r1 HTTP/1.1\r\nHost: svc.local\r\n\r\n")
			clientCh <- makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(4*time.Millisecond), "GET /cf/r2 HTTP/1.1\r\nHost: svc.local\r\n\r\n")
			clientCh <- makeGapChunk(fakeconn.FromClient, 3, kernelReqSeq(c2End), base.Add(8*time.Millisecond), "GET /cf/r3 HTTP/1.1\r\nHost: svc.local\r\n\r\n")
			close(clientCh)

			destCh := make(chan fakeconn.Chunk, 8)
			destCh <- makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1Pre), base.Add(1*time.Millisecond), resp0Pre)
			destCh <- makeGapChunk(fakeconn.FromDest, 3, kernelRespSeq(c2End), base.Add(6*time.Millisecond), resp2)
			destCh <- makeGapChunk(fakeconn.FromDest, 4, kernelRespSeq(c3Part1), base.Add(10*time.Millisecond), resp3Part1)
			if !abortDest {
				destCh <- makeGapChunk(fakeconn.FromDest, 5, kernelRespSeq(c3End), base.Add(12*time.Millisecond), resp3Part2)
				close(destCh)
			} else {
				t.Cleanup(func() { close(destCh) })
			}

			mocksCh := make(chan *models.Mock, 8)
			var leftOut []gapTestEvent
			resynced := 0
			sess := &supervisor.Session{
				ClientStream: fakeconn.New(clientCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80}),
				DestStream:   fakeconn.New(destCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80}),
				Mocks:        mocksCh,
				Logger:       zap.NewNop(),
				ClientConnID: "confirm-spill-" + name,
			}
			opener := supervisor.BodySpillOpener(func() (supervisor.BodySpill, error) {
				return &failingOnWriteSpill{
					onWrite: func() {
						if abortDest {
							_ = sess.DestStream.Close()
						}
					},
				}, nil
			})
			ctx := supervisor.WithBodySpillOpener(context.Background(), opener)
			ctx = supervisor.WithLeftOutHook(ctx, func(_ models.Kind, exch, reason string) {
				leftOut = append(leftOut, gapTestEvent{exchange: exch, reason: reason})
			})
			ctx = supervisor.WithResyncedHook(ctx, func() {
				resynced++
			})
			sess.Ctx = ctx

			h := New(zap.NewNop()).(*HTTP)
			if err := h.recordV2(ctx, sess); err != nil {
				t.Fatalf("recordV2 error = %v, want nil", err)
			}
			close(mocksCh)
			var mocks []*models.Mock
			for m := range mocksCh {
				mocks = append(mocks, m)
			}
			if abortDest {
				if len(mocks) != 0 {
					t.Fatalf("aborted confirming spill emitted %d unverified mocks, want 0", len(mocks))
				}
				if resynced != 0 {
					t.Fatalf("aborted confirming spill called NotifyResynced %d times, want 0", resynced)
				}
				sawR2 := false
				for _, ev := range leftOut {
					if ev.exchange == "GET svc.local/cf/r2" {
						sawR2 = true
					}
				}
				if !sawR2 {
					t.Fatalf("expected GET svc.local/cf/r2 left out on aborted confirming spill, got %+v", leftOut)
				}
			} else {
				if len(mocks) != 1 || mocks[0].Spec.HTTPResp.Body != "after-2" {
					t.Fatalf("clean confirming spill mocks = %+v, want [after-2]", mocks)
				}
				if resynced != 1 {
					t.Fatalf("clean confirming spill NotifyResynced = %d, want 1", resynced)
				}
			}
		})
	}
}

func TestGapState_ValidateNextRequestRejectsOneByteBeforeContentLengthEnd(t *testing.T) {
	head := []byte("HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\n")
	preHoleBytes := int64(len(head) + 10)
	const reqCopied = uint32(1000)
	respMaxSeq := kernelRespSeq(reqCopied + uint32(preHoleBytes))

	minNext, ok := damagedResponseMinNextCopiedSeq(kernelReqSeq(reqCopied), respMaxSeq, head, preHoleBytes, "GET")
	if !ok {
		t.Fatal("damagedResponseMinNextCopiedSeq returned ok=false for valid Content-Length head")
	}
	wantMinNext := reqCopied + uint32(len(head)+100)
	if minNext != wantMinNext {
		t.Fatalf("minNext = %d, want %d", minNext, wantMinNext)
	}

	var g http1GapState
	g.commitDestChunk(fakeconn.Chunk{Dir: fakeconn.FromDest, SeqNo: 1, ConnSeq: respMaxSeq})
	g.beginRealign(nil, kernelReqSeq(reqCopied), minNext)

	// One byte before the damaged response's Content-Length end must fail closed.
	early := fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: kernelReqSeq(wantMinNext - 1)}
	if err := g.validateNextRequest(early); !errors.Is(err, errHTTP1ResyncUnordered) {
		t.Fatalf("validateNextRequest(minNext-1) = %v, want %v", err, errHTTP1ResyncUnordered)
	}

	// Exactly at the Content-Length boundary must be accepted.
	exact := fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: kernelReqSeq(wantMinNext)}
	if err := g.validateNextRequest(exact); err != nil {
		t.Fatalf("validateNextRequest(minNext) = %v, want nil", err)
	}
}

func TestRecordV2_ConfirmingPendingScratchSpillWriteFailureHonorsValidation(t *testing.T) {
	prevThresh := largeRespSpillThreshold
	largeRespSpillThreshold = 4 << 10
	t.Cleanup(func() { largeRespSpillThreshold = prevThresh })

	for _, abortDest := range []bool{false, true} {
		name := "clean_dest_confirms_pending"
		if abortDest {
			name = "aborted_dest_read_closed_fails_closed"
		}
		t.Run(name, func(t *testing.T) {
			base := time.Date(2026, 4, 15, 16, 45, 0, 0, time.UTC)
			const c1 = uint32(1000)
			resp0Pre := "HTTP/1.1 200 OK\r\nContent-Length: 40\r\n\r\nhead-only"
			c1Pre := c1 + uint32(len(resp0Pre))
			c2 := c1 + uint32(len("HTTP/1.1 200 OK\r\nContent-Length: 40\r\n\r\n")+40)
			resp2 := "HTTP/1.1 200 OK\r\nContent-Length: 7\r\n\r\nafter-2"
			c2End := c2 + uint32(len(resp2))

			// Chunked response >= 4 KiB spills cleanly into the primary spill,
			// then triggers a scratch spill inside buildHTTPMock to decode the
			// chunked body. Failing the second (scratch) spill exercises the
			// scratchSpillErr confirmation guard.
			chunkPayload := strings.Repeat("Z", 8<<10)
			chunkWire := fmt.Sprintf("%x\r\n%s\r\n", len(chunkPayload), chunkPayload)
			resp3Head := "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n"
			resp3Part1 := resp3Head + chunkWire
			resp3Part2 := "0\r\n\r\n"
			c3Part1 := c2End + uint32(len(resp3Part1))
			c3End := c3Part1 + uint32(len(resp3Part2))

			clientCh := make(chan fakeconn.Chunk, 8)
			clientCh <- makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, "GET /scf/r1 HTTP/1.1\r\nHost: svc.local\r\n\r\n")
			clientCh <- makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(4*time.Millisecond), "GET /scf/r2 HTTP/1.1\r\nHost: svc.local\r\n\r\n")
			clientCh <- makeGapChunk(fakeconn.FromClient, 3, kernelReqSeq(c2End), base.Add(8*time.Millisecond), "GET /scf/r3 HTTP/1.1\r\nHost: svc.local\r\n\r\n")
			close(clientCh)

			destCh := make(chan fakeconn.Chunk, 8)
			destCh <- makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1Pre), base.Add(1*time.Millisecond), resp0Pre)
			destCh <- makeGapChunk(fakeconn.FromDest, 3, kernelRespSeq(c2End), base.Add(6*time.Millisecond), resp2)
			destCh <- makeGapChunk(fakeconn.FromDest, 4, kernelRespSeq(c3Part1), base.Add(10*time.Millisecond), resp3Part1)
			if !abortDest {
				destCh <- makeGapChunk(fakeconn.FromDest, 5, kernelRespSeq(c3End), base.Add(12*time.Millisecond), resp3Part2)
				close(destCh)
			} else {
				t.Cleanup(func() { close(destCh) })
			}

			mocksCh := make(chan *models.Mock, 8)
			var leftOut []gapTestEvent
			resynced := 0
			sess := &supervisor.Session{
				ClientStream: fakeconn.New(clientCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80}),
				DestStream:   fakeconn.New(destCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80}),
				Mocks:        mocksCh,
				Logger:       zap.NewNop(),
				ClientConnID: "confirm-scratch-spill-" + name,
			}

			dir := t.TempDir()
			openCount := 0
			opener := supervisor.BodySpillOpener(func() (supervisor.BodySpill, error) {
				openCount++
				if openCount == 1 {
					f, err := os.CreateTemp(dir, "primary-*.spill")
					if err != nil {
						return nil, err
					}
					if abortDest {
						return &closeDestOnWriteSpill{
							testTempBodySpill: &testTempBodySpill{f: f},
							onFirstWrite: func() {
								_ = sess.DestStream.Close()
							},
						}, nil
					}
					return &testTempBodySpill{f: f}, nil
				}
				return &failingOnWriteSpill{}, nil
			})
			ctx := supervisor.WithBodySpillOpener(context.Background(), opener)
			ctx = supervisor.WithLeftOutHook(ctx, func(_ models.Kind, exch, reason string) {
				leftOut = append(leftOut, gapTestEvent{exchange: exch, reason: reason})
			})
			ctx = supervisor.WithResyncedHook(ctx, func() {
				resynced++
			})
			sess.Ctx = ctx

			h := New(zap.NewNop()).(*HTTP)
			if err := h.recordV2(ctx, sess); err != nil {
				t.Fatalf("recordV2 error = %v, want nil", err)
			}
			close(mocksCh)
			var mocks []*models.Mock
			for m := range mocksCh {
				mocks = append(mocks, m)
			}
			if openCount != 2 {
				t.Fatalf("BodySpill opens = %d, want 2 (primary + scratch)", openCount)
			}
			if abortDest {
				if len(mocks) != 0 {
					t.Fatalf("aborted confirming scratch spill emitted %d unverified mocks, want 0", len(mocks))
				}
				if resynced != 0 {
					t.Fatalf("aborted confirming scratch spill called NotifyResynced %d times, want 0", resynced)
				}
				sawR2 := false
				for _, ev := range leftOut {
					if ev.exchange == "GET svc.local/scf/r2" {
						sawR2 = true
					}
				}
				if !sawR2 {
					t.Fatalf("expected GET svc.local/scf/r2 left out on aborted confirming scratch spill, got %+v", leftOut)
				}
			} else {
				if len(mocks) != 1 || mocks[0].Spec.HTTPResp.Body != "after-2" {
					t.Fatalf("clean confirming scratch spill mocks = %+v, want [after-2]", mocks)
				}
				if resynced != 1 {
					t.Fatalf("clean confirming scratch spill NotifyResynced = %d, want 1", resynced)
				}
				sawR3SpillFail := false
				for _, ev := range leftOut {
					if ev.exchange == "GET svc.local/scf/r3" && strings.HasPrefix(ev.reason, supervisor.LeftOutBodySpillFailed) {
						sawR3SpillFail = true
					}
				}
				if !sawR3SpillFail {
					t.Fatalf("expected GET svc.local/scf/r3 left out with %q, got %+v", supervisor.LeftOutBodySpillFailed, leftOut)
				}
			}
		})
	}
}

type closeDestOnWriteSpill struct {
	*testTempBodySpill
	onFirstWrite func()
	once         sync.Once
}

func (s *closeDestOnWriteSpill) Write(p []byte) (int, error) {
	n, err := s.testTempBodySpill.Write(p)
	if s.onFirstWrite != nil {
		s.once.Do(s.onFirstWrite)
	}
	return n, err
}

func TestRecordV2_ExpectContinueResponseGapFailsClosed(t *testing.T) {
	base := time.Now().Add(-time.Second)

	cases := []struct {
		name         string
		reqPath      string
		wantExchange string
		destChunks   func(c1 uint32) []fakeconn.Chunk
	}{
		{
			name:         "head_gap_before_first_response_chunk",
			reqPath:      "/v1/expect-gap-head?tok=secret-head",
			wantExchange: "POST backend.local:8080/v1/expect-gap-head",
			destChunks: func(c1 uint32) []fakeconn.Chunk {
				resp413 := "HTTP/1.1 413 Payload Too Large\r\nContent-Length: 7\r\n\r\ntoo-big"
				// SeqNo 1 dropped before inspectDestContinueV2 sees any response byte.
				return []fakeconn.Chunk{
					makeGapChunk(fakeconn.FromDest, 2, kernelRespSeq(c1+uint32(len(resp413))), base.Add(10*time.Millisecond), resp413),
				}
			},
		},
		{
			name:         "head_gap_mid_header_never_splices",
			reqPath:      "/v1/expect-gap-split-head?tok=secret-split",
			wantExchange: "POST backend.local:8080/v1/expect-gap-split-head",
			destChunks: func(c1 uint32) []fakeconn.Chunk {
				part1 := "HTTP/1.1 413 Payload Too Large\r\n"
				part2 := "Content-Length: 0\r\n\r\n"
				// SeqNo 2 dropped mid-header during inspectDestContinueV2 header loop.
				return []fakeconn.Chunk{
					makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1+uint32(len(part1))), base.Add(10*time.Millisecond), part1),
					makeGapChunk(fakeconn.FromDest, 3, kernelRespSeq(c1+uint32(len(part1)+len(part2))), base.Add(20*time.Millisecond), part2),
				}
			},
		},
		{
			name:         "early_2xx_body_gap_never_splices",
			reqPath:      "/v1/expect-gap-2xx-body?tok=secret-2xx",
			wantExchange: "POST backend.local:8080/v1/expect-gap-2xx-body",
			destChunks: func(c1 uint32) []fakeconn.Chunk {
				part1 := "HTTP/1.1 200 OK\r\nContent-Length: 10\r\n\r\nABCD"
				part2 := "EFGHIJ"
				// Early 200 without 100 Continue: SeqNo 2 dropped mid-body inside
				// inspectDestContinueV2's 2xx body-drain loop.
				return []fakeconn.Chunk{
					makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1+uint32(len(part1))), base.Add(10*time.Millisecond), part1),
					makeGapChunk(fakeconn.FromDest, 3, kernelRespSeq(c1+uint32(len(part1)+len(part2))), base.Add(20*time.Millisecond), part2),
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const c1 uint32 = 1000
			req := "POST " + tc.reqPath + " HTTP/1.1\r\n" +
				"Host: backend.local:8080\r\n" +
				"Expect: 100-continue\r\n" +
				"Content-Length: 10\r\n\r\n"
			clientChunks := []fakeconn.Chunk{
				makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, req),
			}

			mocks, leftOut, _, err := runHTTP1GapRecordV2(t, clientChunks, tc.destChunks(c1))
			if !errors.Is(err, errHTTP1ResponseGap) {
				t.Fatalf("recordV2 error = %v, want %v (must fail closed on 100-continue response hole)", err, errHTTP1ResponseGap)
			}
			if len(mocks) != 0 {
				t.Fatalf("recorded %d mocks across 100-continue response hole (%+v), want 0", len(mocks), mocks)
			}
			if len(leftOut) != 1 || leftOut[0].exchange != tc.wantExchange {
				t.Fatalf("leftOut = %+v, want [%s]", leftOut, tc.wantExchange)
			}
		})
	}
}

func TestRecordV2_ExpectContinueWhileRealigningOrPendingConfirmFailsClosed(t *testing.T) {
	t.Run("awaiting_realign_fails_closed", func(t *testing.T) {
		base := time.Now().Add(-time.Second)

		req1 := "GET /v1/damaged HTTP/1.1\r\nHost: backend.local:8080\r\n\r\n"
		req2 := "POST /v1/realign-expect?tok=sec HTTP/1.1\r\n" +
			"Host: backend.local:8080\r\n" +
			"Expect: 100-continue\r\n" +
			"Content-Length: 5\r\n\r\n"

		resp1Head := "HTTP/1.1 200 OK\r\nContent-Length: 500\r\n\r\n"
		resp1Part := resp1Head + "part1"
		resp413 := "HTTP/1.1 413 Payload Too Large\r\nContent-Length: 7\r\n\r\ntoo-big"

		const c1 uint32 = 1000
		c1Part := c1 + uint32(len(resp1Part))
		c2 := c1 + uint32(len(resp1Head)+500)
		c2End := c2 + uint32(len(resp413))

		clientChunks := []fakeconn.Chunk{
			makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, req1),
			makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(20*time.Millisecond), req2),
		}
		destChunks := []fakeconn.Chunk{
			makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1Part), base.Add(5*time.Millisecond), resp1Part),
			// SeqNo 2 dropped (response hole mid-exchange 1 -> arms gap.awaitingRealign).
			makeGapChunk(fakeconn.FromDest, 3, kernelRespSeq(c2), base.Add(15*time.Millisecond), "stale-tail"),
			makeGapChunk(fakeconn.FromDest, 4, kernelRespSeq(c2End), base.Add(30*time.Millisecond), resp413),
		}

		mocks, leftOut, _, err := runHTTP1GapRecordV2(t, clientChunks, destChunks)
		if !errors.Is(err, errHTTP1ResyncUnordered) {
			t.Fatalf("recordV2 error = %v, want %v (must fail closed for Expect: 100-continue while awaitingRealign)", err, errHTTP1ResyncUnordered)
		}
		if len(mocks) != 0 {
			t.Fatalf("recorded %d mocks (%+v), want 0", len(mocks), mocks)
		}
		if len(leftOut) != 2 ||
			leftOut[0].exchange != "GET backend.local:8080/v1/damaged" ||
			leftOut[1].exchange != "POST backend.local:8080/v1/realign-expect" {
			t.Fatalf("leftOut = %+v, want [GET backend.local:8080/v1/damaged, POST backend.local:8080/v1/realign-expect]", leftOut)
		}
	})

	t.Run("pending_confirm_fails_closed", func(t *testing.T) {
		base := time.Now().Add(-time.Second)

		req1 := "GET /v1/damaged HTTP/1.1\r\nHost: backend.local:8080\r\n\r\n"
		req2 := "GET /v1/realigned HTTP/1.1\r\nHost: backend.local:8080\r\n\r\n"
		req3 := "POST /v1/confirm-expect?tok=sec HTTP/1.1\r\n" +
			"Host: backend.local:8080\r\n" +
			"Expect: 100-continue\r\n" +
			"Content-Length: 5\r\n\r\n"

		resp1Head := "HTTP/1.1 200 OK\r\nContent-Length: 500\r\n\r\n"
		resp1Part := resp1Head + "part1"
		resp2 := "HTTP/1.1 200 OK\r\nContent-Length: 6\r\n\r\nre-ok2"
		resp413 := "HTTP/1.1 413 Payload Too Large\r\nContent-Length: 7\r\n\r\ntoo-big"

		const c1 uint32 = 1000
		c1Part := c1 + uint32(len(resp1Part))
		c2 := c1 + uint32(len(resp1Head)+500)
		c2End := c2 + uint32(len(resp2))
		c3End := c2End + uint32(len(resp413))

		clientChunks := []fakeconn.Chunk{
			makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, req1),
			makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(20*time.Millisecond), req2),
			makeGapChunk(fakeconn.FromClient, 3, kernelReqSeq(c2End), base.Add(40*time.Millisecond), req3),
		}
		destChunks := []fakeconn.Chunk{
			makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1Part), base.Add(5*time.Millisecond), resp1Part),
			// SeqNo 2 dropped (arms awaitingRealign); Exchange 2 re-aligns into pendingConfirm.
			makeGapChunk(fakeconn.FromDest, 3, kernelRespSeq(c2), base.Add(15*time.Millisecond), "stale-tail"),
			makeGapChunk(fakeconn.FromDest, 4, kernelRespSeq(c2End), base.Add(30*time.Millisecond), resp2),
			makeGapChunk(fakeconn.FromDest, 5, kernelRespSeq(c3End), base.Add(50*time.Millisecond), resp413),
		}

		mocks, leftOut, _, err := runHTTP1GapRecordV2(t, clientChunks, destChunks)
		if !errors.Is(err, errHTTP1ResyncUnordered) {
			t.Fatalf("recordV2 error = %v, want %v (must fail closed for Expect: 100-continue while pendingConfirm != nil)", err, errHTTP1ResyncUnordered)
		}
		if len(mocks) != 0 {
			t.Fatalf("recorded %d mocks (%+v), want 0 (unconfirmed pendingConfirm must not emit)", len(mocks), mocks)
		}
		if len(leftOut) != 3 ||
			leftOut[0].exchange != "GET backend.local:8080/v1/damaged" ||
			leftOut[1].exchange != "GET backend.local:8080/v1/realigned" ||
			leftOut[2].exchange != "POST backend.local:8080/v1/confirm-expect" {
			t.Fatalf("leftOut = %+v, want [damaged, realigned, confirm-expect]", leftOut)
		}
	})
}
