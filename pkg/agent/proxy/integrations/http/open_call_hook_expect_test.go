package http

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap/zaptest"
)

func TestOpenCallHookPrefetchedExpect100Continue(t *testing.T) {
	base := time.Date(2026, 6, 15, 13, 30, 0, 0, time.UTC)
	var seq chunkSeqGen
	clientCh := make(chan fakeconn.Chunk, 4)
	destCh := make(chan fakeconn.Chunk, 8)
	mocksCh := make(chan *models.Mock, 4)

	obs := newRecordingOpenCallObserver()
	sess := &supervisor.Session{
		ClientStream: fakeconn.New(clientCh, nil, nil),
		DestStream:   fakeconn.New(destCh, nil, nil),
		Mocks:        mocksCh,
		Logger:       zaptest.NewLogger(t),
		ClientConnID: "conn-expect-100",
	}
	sess.SetOpenHTTPObserver(obs)

	h := &HTTP{Logger: zaptest.NewLogger(t)}
	doneCh := make(chan error, 1)
	go func() { doneCh <- h.recordV2(context.Background(), sess) }()

	// Client sends an Expect: 100-continue POST head and waits for 100 Continue.
	reqAt := base
	clientCh <- seq.make(fakeconn.FromClient, "POST /v1/stream HTTP/1.1\r\nHost: svc.example\r\nExpect: 100-continue\r\nContent-Length: 5\r\n\r\n", reqAt)

	// Server answers early with a 200 chunked open response (no 100 Continue),
	// populating prefetchedResp before readMessageV2OrStopWithOpenTracker runs.
	// Client then transmits its 5-byte body (ConnSeq 3 > ConnSeq 2) so
	// inspectDestContinueV2 exits peekEitherStream in full-duplex mode and
	// hands the prefetched 200 response to readMessageV2OrStopWithOpenTracker.
	headAt := reqAt.Add(20 * time.Millisecond)
	destCh <- seq.make(fakeconn.FromDest, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nearly\r\n", headAt)
	clientCh <- seq.make(fakeconn.FromClient, "hello", headAt.Add(5*time.Millisecond))

	var rec *OpenCallRecord
	select {
	case rec = <-obs.onRegister:
	case err := <-doneCh:
		t.Fatalf("recordV2 exited before prefetched open response registered: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for prefetched open response registration")
	}
	if rec.StatusCode != 200 || !rec.Chunked || rec.HasContentLength {
		t.Fatalf("unexpected prefetched metadata: status=%d chunked=%v hasCL=%v", rec.StatusCode, rec.Chunked, rec.HasContentLength)
	}
	if body, trunc := rec.BodyPrefix(); string(body) != "5\r\nearly\r\n" || trunc {
		t.Fatalf("prefetched BodyPrefix = (%q, %v), want (%q, false)", string(body), trunc, "5\r\nearly\r\n")
	}

	// Send second chunk and verify LastRead + BodyPrefix update without
	// corrupting chunked framing (proving frame.body was not double-fed).
	chunk2At := reqAt.Add(500 * time.Millisecond)
	destCh <- seq.make(fakeconn.FromDest, "4\r\nnext\r\n", chunk2At)
	deadline := time.Now().Add(3 * time.Second)
	for !rec.LastRead().Equal(chunk2At) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !rec.LastRead().Equal(chunk2At) {
		t.Fatalf("LastRead after chunk 2 = %v, want %v", rec.LastRead(), chunk2At)
	}
	if body, trunc := rec.BodyPrefix(); string(body) != "5\r\nearly\r\n4\r\nnext\r\n" || trunc {
		t.Fatalf("BodyPrefix after chunk 2 = (%q, %v), want (%q, false)", string(body), trunc, "5\r\nearly\r\n4\r\nnext\r\n")
	}

	// Finish chunked response cleanly -> must unregister and record the full mock.
	destCh <- seq.make(fakeconn.FromDest, "0\r\n\r\n", reqAt.Add(time.Second))
	select {
	case <-obs.onUnregister:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for prefetched response unregister")
	}
	close(clientCh)
	close(destCh)
	if err := <-doneCh; err != nil {
		t.Fatalf("recordV2 returned %v", err)
	}
	if regs, unregs, active := obs.counts(); regs != 1 || unregs != 1 || active != 0 {
		t.Fatalf("counts = (regs=%d unregs=%d active=%d), want (1, 1, 0)", regs, unregs, active)
	}
	select {
	case m := <-mocksCh:
		if m.Spec.HTTPResp == nil || m.Spec.HTTPResp.Body != "earlynext" {
			t.Fatalf("recorded response body = %q, want %q", m.Spec.HTTPResp.Body, "earlynext")
		}
	default:
		t.Fatal("expected recorded mock for completed prefetched chunked response")
	}
}
