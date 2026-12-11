package http

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap/zaptest"
)

func TestOpenCallHookSpillTransitionAndChunks(t *testing.T) {
	oldThresh := largeRespSpillThreshold
	largeRespSpillThreshold = 1024
	t.Cleanup(func() { largeRespSpillThreshold = oldThresh })

	base := time.Date(2026, 6, 15, 13, 0, 0, 0, time.UTC)
	opener := supervisor.BodySpillOpener(func() (supervisor.BodySpill, error) {
		f, err := os.CreateTemp(t.TempDir(), "open-call-spill-*")
		if err != nil {
			return nil, err
		}
		return &testTempBodySpill{f: f}, nil
	})

	t.Run("chunk-1 direct spill exceeding 64 KiB marks bodyTruncated and tracks spilled chunks", func(t *testing.T) {
		var seq chunkSeqGen
		clientCh := make(chan fakeconn.Chunk, 4)
		destCh := make(chan fakeconn.Chunk, 8)
		obs := newRecordingOpenCallObserver()
		sess := &supervisor.Session{
			ClientStream: fakeconn.New(clientCh, nil, nil),
			DestStream:   fakeconn.New(destCh, nil, nil),
			Mocks:        make(chan *models.Mock, 4),
			Logger:       zaptest.NewLogger(t),
			ClientConnID: "conn-spill-c1",
		}
		sess.SetOpenHTTPObserver(obs)

		ctx := supervisor.WithBodySpillOpener(context.Background(), opener)
		h := &HTTP{Logger: zaptest.NewLogger(t)}
		doneCh := make(chan error, 1)
		go func() { doneCh <- h.recordV2(ctx, sess) }()

		reqAt := base
		clientCh <- seq.make(fakeconn.FromClient, "GET /spill-watch HTTP/1.1\r\nHost: svc.example\r\n\r\n", reqAt)

		// Chunk 1 carries headers + >64 KiB chunked body, triggering direct spill
		// transition on chunk 1.
		big := strings.Repeat("x", openCallBodyPrefixCap+256)
		chunk1 := fmt.Sprintf("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", len(big), big)
		c1At := reqAt.Add(10 * time.Millisecond)
		destCh <- seq.make(fakeconn.FromDest, chunk1, c1At)

		var rec *OpenCallRecord
		select {
		case rec = <-obs.onRegister:
		case err := <-doneCh:
			t.Fatalf("recordV2 exited before registering chunk-1 spill: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for chunk-1 spill registration")
		}
		if rec.StatusCode != 200 || !rec.Chunked || rec.HasContentLength {
			t.Fatalf("unexpected metadata: status=%d chunked=%v hasCL=%v", rec.StatusCode, rec.Chunked, rec.HasContentLength)
		}
		body, trunc := rec.BodyPrefix()
		if len(body) != openCallBodyPrefixCap || !trunc {
			t.Fatalf("chunk-1 spill BodyPrefix = (len=%d, trunc=%v), want (%d, true)", len(body), trunc, openCallBodyPrefixCap)
		}
		if !rec.LastRead().Equal(c1At) {
			t.Fatalf("LastRead after chunk 1 = %v, want %v", rec.LastRead(), c1At)
		}

		// Chunk 2 streams through streamSpilledResponseV2 and must update LastRead.
		c2At := reqAt.Add(2 * time.Second)
		destCh <- seq.make(fakeconn.FromDest, "4\r\nmore\r\n", c2At)
		deadline := time.Now().Add(3 * time.Second)
		for !rec.LastRead().Equal(c2At) && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if !rec.LastRead().Equal(c2At) {
			t.Fatalf("LastRead after spilled chunk 2 = %v, want %v", rec.LastRead(), c2At)
		}

		// End chunked response cleanly -> must unregister and emit mock.
		destCh <- seq.make(fakeconn.FromDest, "0\r\n\r\n", reqAt.Add(3*time.Second))
		select {
		case <-obs.onUnregister:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for unregister after spilled response end")
		}
		close(clientCh)
		close(destCh)
		if err := <-doneCh; err != nil {
			t.Fatalf("recordV2 returned %v", err)
		}
		if obs.activeCount() != 0 {
			t.Fatalf("activeCount = %d after spill completion, want 0", obs.activeCount())
		}
	})

	t.Run("headers-only chunk 1 then mid-body spill on chunk 2 marks bodyTruncated", func(t *testing.T) {
		var seq chunkSeqGen
		clientCh := make(chan fakeconn.Chunk, 4)
		destCh := make(chan fakeconn.Chunk, 8)
		obs := newRecordingOpenCallObserver()
		sess := &supervisor.Session{
			ClientStream: fakeconn.New(clientCh, nil, nil),
			DestStream:   fakeconn.New(destCh, nil, nil),
			Mocks:        make(chan *models.Mock, 4),
			Logger:       zaptest.NewLogger(t),
			ClientConnID: "conn-spill-c2",
		}
		sess.SetOpenHTTPObserver(obs)

		ctx := supervisor.WithBodySpillOpener(context.Background(), opener)
		h := &HTTP{Logger: zaptest.NewLogger(t)}
		doneCh := make(chan error, 1)
		go func() { doneCh <- h.recordV2(ctx, sess) }()

		reqAt := base
		clientCh <- seq.make(fakeconn.FromClient, "GET /spill-watch-2 HTTP/1.1\r\nHost: svc.example\r\n\r\n", reqAt)
		destCh <- seq.make(fakeconn.FromDest, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n", reqAt.Add(10*time.Millisecond))

		rec := <-obs.onRegister
		big := strings.Repeat("y", openCallBodyPrefixCap+128)
		c2At := reqAt.Add(1 * time.Second)
		destCh <- seq.make(fakeconn.FromDest, fmt.Sprintf("%x\r\n%s\r\n", len(big), big), c2At)
		deadline := time.Now().Add(3 * time.Second)
		for !rec.LastRead().Equal(c2At) && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		body, trunc := rec.BodyPrefix()
		if len(body) != openCallBodyPrefixCap || !trunc {
			t.Fatalf("chunk-2 spill BodyPrefix = (len=%d, trunc=%v), want (%d, true)", len(body), trunc, openCallBodyPrefixCap)
		}

		destCh <- seq.make(fakeconn.FromDest, "0\r\n\r\n", reqAt.Add(2*time.Second))
		<-obs.onUnregister
		close(clientCh)
		close(destCh)
		if err := <-doneCh; err != nil {
			t.Fatalf("recordV2 returned %v", err)
		}
	})
}
