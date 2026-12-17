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
		select {
		case err := <-doneCh:
			if err != nil {
				t.Fatalf("recordV2 returned %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for recordV2 exit after chunk-1 spill")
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

		var rec *OpenCallRecord
		select {
		case rec = <-obs.onRegister:
		case err := <-doneCh:
			t.Fatalf("recordV2 exited before registering chunk-2 spill: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for chunk-2 spill registration")
		}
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
		select {
		case <-obs.onUnregister:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for unregister after chunk-2 spill")
		}
		close(clientCh)
		close(destCh)
		select {
		case err := <-doneCh:
			if err != nil {
				t.Fatalf("recordV2 returned %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for recordV2 exit after chunk-2 spill")
		}
	})

	t.Run("registered in-memory response with initial body moving to spill preserves exact BodyPrefix without duplication", func(t *testing.T) {
		prevThresh := largeRespSpillThreshold
		largeRespSpillThreshold = 256
		t.Cleanup(func() { largeRespSpillThreshold = prevThresh })

		var seq chunkSeqGen
		clientCh := make(chan fakeconn.Chunk, 4)
		destCh := make(chan fakeconn.Chunk, 8)
		obs := newRecordingOpenCallObserver()
		sess := &supervisor.Session{
			ClientStream: fakeconn.New(clientCh, nil, nil),
			DestStream:   fakeconn.New(destCh, nil, nil),
			Mocks:        make(chan *models.Mock, 4),
			Logger:       zaptest.NewLogger(t),
			ClientConnID: "conn-spill-midbody",
		}
		sess.SetOpenHTTPObserver(obs)

		ctx := supervisor.WithBodySpillOpener(context.Background(), opener)
		h := &HTTP{Logger: zaptest.NewLogger(t)}
		doneCh := make(chan error, 1)
		go func() { doneCh <- h.recordV2(ctx, sess) }()

		reqAt := base
		clientCh <- seq.make(fakeconn.FromClient, "GET /spill-midbody HTTP/1.1\r\nHost: svc.example\r\n\r\n", reqAt)

		// Chunk 1 stays below threshold (256B) and includes both headers and initial
		// chunked body so the call registers in-memory with body bytes already recorded.
		body1 := "5\r\nhello\r\n"
		destCh <- seq.make(fakeconn.FromDest, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n"+body1, reqAt.Add(10*time.Millisecond))

		var rec *OpenCallRecord
		select {
		case rec = <-obs.onRegister:
		case err := <-doneCh:
			t.Fatalf("recordV2 exited before registering mid-body spill: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for mid-body spill registration")
		}
		if got, trunc := rec.BodyPrefix(); string(got) != body1 || trunc {
			t.Fatalf("initial BodyPrefix = (%q, %v), want (%q, false)", string(got), trunc, body1)
		}

		// Chunk 2 pushes the accumulated response over largeRespSpillThreshold (256B)
		// while staying well below openCallBodyPrefixCap (64 KiB), triggering the
		// already-registered mid-body spill transition.
		payload2 := strings.Repeat("z", 300)
		body2 := fmt.Sprintf("%x\r\n%s\r\n", len(payload2), payload2)
		c2At := reqAt.Add(1 * time.Second)
		destCh <- seq.make(fakeconn.FromDest, body2, c2At)
		deadline := time.Now().Add(3 * time.Second)
		for !rec.LastRead().Equal(c2At) && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if !rec.LastRead().Equal(c2At) {
			t.Fatalf("LastRead after mid-body spill = %v, want %v", rec.LastRead(), c2At)
		}
		got, trunc := rec.BodyPrefix()
		want := body1 + body2
		if trunc || string(got) != want {
			t.Fatalf("mid-body spill BodyPrefix = (len=%d trunc=%v %q), want (len=%d trunc=false %q)", len(got), trunc, string(got), len(want), want)
		}

		destCh <- seq.make(fakeconn.FromDest, "0\r\n\r\n", reqAt.Add(2*time.Second))
		select {
		case <-obs.onUnregister:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for unregister after mid-body spill")
		}
		close(clientCh)
		close(destCh)
		select {
		case err := <-doneCh:
			if err != nil {
				t.Fatalf("recordV2 returned %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for recordV2 exit after mid-body spill")
		}
	})

	t.Run("mid-response capture hole unregisters open call and resynced follow-up call still registers and unregisters", func(t *testing.T) {
		clientCh := make(chan fakeconn.Chunk, 8)
		destCh := make(chan fakeconn.Chunk, 8)
		obs := newRecordingOpenCallObserver()
		mocksCh := make(chan *models.Mock, 8)
		sess := &supervisor.Session{
			ClientStream: fakeconn.New(clientCh, nil, nil),
			DestStream:   fakeconn.New(destCh, nil, nil),
			Mocks:        mocksCh,
			Logger:       zaptest.NewLogger(t),
			ClientConnID: "conn-gap-open-call",
		}
		sess.SetOpenHTTPObserver(obs)

		var leftOutCount int
		ctx := supervisor.WithLeftOutHook(context.Background(), func(_ models.Kind, _, _ string) {
			leftOutCount++
		})
		sess.Ctx = ctx

		h := &HTTP{Logger: zaptest.NewLogger(t)}
		doneCh := make(chan error, 1)
		go func() { doneCh <- h.recordV2(ctx, sess) }()

		req1 := "GET /first HTTP/1.1\r\nHost: svc.example\r\n\r\n"
		resp1Part1 := "HTTP/1.1 200 OK\r\nContent-Length: 1000\r\n\r\n" + strings.Repeat("A", 100)
		resp1Residue := strings.Repeat("B", 200)
		req2 := "GET /second HTTP/1.1\r\nHost: svc.example\r\n\r\n"
		resp2Part1 := "HTTP/1.1 200 OK\r\nContent-Length: 10\r\n\r\nhello"
		resp2Part2 := "world"

		const c1 uint32 = 1000
		c1Part1 := c1 + uint32(len(resp1Part1))
		const c2 uint32 = 2041 // c1 + 41-byte head + 1000-byte body
		c2Part1 := c2 + uint32(len(resp2Part1))
		c2End := c2Part1 + uint32(len(resp2Part2))

		clientCh <- makeGapChunk(fakeconn.FromClient, 1, kernelReqSeq(c1), base, req1)
		destCh <- makeGapChunk(fakeconn.FromDest, 1, kernelRespSeq(c1Part1), base.Add(10*time.Millisecond), resp1Part1)

		var rec1 *OpenCallRecord
		select {
		case rec1 = <-obs.onRegister:
		case err := <-doneCh:
			t.Fatalf("recordV2 exited before registering call 1: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for call 1 registration")
		}
		if !strings.Contains(string(rec1.RawReq), "GET /first ") {
			t.Fatalf("call 1 RawReq = %q, want GET /first", string(rec1.RawReq))
		}

		// Mid-response capture hole (SeqNo jumps 1 -> 3) plus residue, followed
		// by req2 and open resp2Part1.
		destCh <- makeGapChunk(fakeconn.FromDest, 3, kernelRespSeq(c2), base.Add(20*time.Millisecond), resp1Residue)
		clientCh <- makeGapChunk(fakeconn.FromClient, 2, kernelReqSeq(c2), base.Add(30*time.Millisecond), req2)
		destCh <- makeGapChunk(fakeconn.FromDest, 4, kernelRespSeq(c2Part1), base.Add(40*time.Millisecond), resp2Part1)

		// Call 1 must unregister when the mid-response hole aborts its read.
		select {
		case <-obs.onUnregister:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for call 1 unregister on mid-response hole")
		}

		// After resync, call 2 must register while its body is still open.
		var rec2 *OpenCallRecord
		select {
		case rec2 = <-obs.onRegister:
		case err := <-doneCh:
			t.Fatalf("recordV2 exited before registering resynced call 2: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for resynced call 2 registration")
		}
		if !strings.Contains(string(rec2.RawReq), "GET /second ") {
			t.Fatalf("call 2 RawReq = %q, want GET /second", string(rec2.RawReq))
		}

		// Finish call 2 and close cleanly so pendingConfirm emits call 2.
		destCh <- makeGapChunk(fakeconn.FromDest, 5, kernelRespSeq(c2End), base.Add(50*time.Millisecond), resp2Part2)
		select {
		case <-obs.onUnregister:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for resynced call 2 unregister")
		}

		close(clientCh)
		close(destCh)
		select {
		case err := <-doneCh:
			if err != nil {
				t.Fatalf("recordV2 returned %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for recordV2 exit after gap resync")
		}
		close(mocksCh)
		var mocks []*models.Mock
		for m := range mocksCh {
			mocks = append(mocks, m)
		}
		if len(mocks) != 1 || mocks[0].Spec.HTTPResp.Body != "helloworld" {
			t.Fatalf("emitted mocks = %d, want 1 resynced mock with body helloworld", len(mocks))
		}
		if leftOutCount != 1 {
			t.Fatalf("leftOutCount = %d, want 1 for damaged call 1", leftOutCount)
		}
	})
}
