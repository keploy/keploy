package http

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils/stall"
	"go.uber.org/zap"
)

// TestRecordV2_IdlePendingClearedAndPassThroughGuard verifies that HTTP/1.1
// connections clear supervisor pending work on skipped/passthrough/duplicate
// exchanges (surviving 90s+ silence and recording subsequent calls), that a
// genuinely hung recordable request is still retired as StatusHung and opens
// an orphan suppression window, and that a connection carrying only
// passed-through calls never suppresses tests when retired.
func TestRecordV2_IdlePendingClearedAndPassThroughGuard(t *testing.T) {
	waitConsumed := func(t *testing.T, fc *fakeconn.FakeConn, want int64) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); fc.Consumed() < want; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("consumed %d/%d bytes before timeout", fc.Consumed(), want)
			}
		}
	}
	advanceIdle := func(t *testing.T, clk *stall.ManualClock, done <-chan struct{}, d time.Duration) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); clk.Pending() == 0; time.Sleep(time.Millisecond) {
			select {
			case <-done:
				return
			default:
			}
			if time.Now().After(deadline) {
				t.Fatal("supervisor watchdog did not arm its timer")
			}
		}
		clk.Advance(d)
		for deadline := time.Now().Add(5 * time.Second); clk.Pending() == 0; time.Sleep(time.Millisecond) {
			select {
			case <-done:
				return
			default:
			}
			if time.Now().After(deadline) {
				return
			}
		}
		clk.Advance(d)
	}

	startSupervised := func(t *testing.T, opts models.OutgoingOptions, connID string) (
		cCh, dCh chan fakeconn.Chunk,
		c, d *fakeconn.FakeConn,
		sv *supervisor.Supervisor,
		clk *stall.ManualClock,
		pendingCleared *atomic.Int32,
		spans *syncMock.Spans,
		mocks chan *models.Mock,
		resCh chan supervisor.Result,
		resDone chan struct{},
		unrec *syncMock.UnrecordedConn,
	) {
		t.Helper()
		cCh = make(chan fakeconn.Chunk, 16)
		dCh = make(chan fakeconn.Chunk, 16)
		port := 8080
		if opts.DstCfg != nil && opts.DstCfg.Port != 0 {
			port = int(opts.DstCfg.Port)
		}
		local := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9001}
		remote := &net.TCPAddr{IP: net.IPv4(10, 0, 0, 5), Port: port}
		c = fakeconn.New(cCh, local, remote)
		d = fakeconn.New(dCh, local, remote)
		clk = &stall.ManualClock{}
		sv = supervisor.New(supervisor.Config{
			Logger:     zap.NewNop(),
			HangBudget: 60 * time.Second,
			Clock:      clk,
		})
		spans = &syncMock.Spans{}
		mocks = make(chan *models.Mock, 8)
		pendingCleared = &atomic.Int32{}
		h := New(zap.NewNop()).(*HTTP)
		sess := &supervisor.Session{
			ClientStream: c,
			DestStream:   d,
			Mocks:        mocks,
			Orphans:      spans,
			Logger:       zap.NewNop(),
			ClientConnID: connID,
			DestConnID:   connID + "-dst",
			Opts:         opts,
			OnPendingCleared: func() {
				pendingCleared.Add(1)
				sv.ClearPendingWork()
			},
		}
		// Mirror proxy_v2.go: whole-conn skip mutes OpenOrphanWindow via Session,
		// while retiring on a per-request skipped call uses StopFromNextBytes so
		// the skipped call suppresses nothing and any subsequent bytes still open
		// an orphan window.
		unrecorded := syncMock.NewUnrecordedConn(sess.OpenOrphanWindow, 50*time.Millisecond, 10*time.Millisecond)
		sess.OnStop = func(at time.Time) {
			if sess.StoppedOnSkippedCall() {
				unrecorded.StopFromNextBytes()
				return
			}
			unrecorded.Stop(at)
		}
		sv.SessionOnAbort = func() {
			sess.StoppedAt()
			_ = c.Close()
			_ = d.Close()
		}
		ctx, cancel := context.WithCancel(context.Background())
		resCh = make(chan supervisor.Result, 1)
		resDone = make(chan struct{})
		go func() {
			defer close(resDone)
			resCh <- sv.Run(ctx, h.recordV2, sess)
		}()
		t.Cleanup(func() {
			cancel()
			_ = c.Close()
			_ = d.Close()
			clk.Pass()
			select {
			case <-resDone:
			case <-time.After(5 * time.Second):
			}
			unrecorded.End()
		})
		return cCh, dCh, c, d, sv, clk, pendingCleared, spans, mocks, resCh, resDone, unrecorded
	}

	otlpReq := []byte("POST /v1/traces HTTP/1.1\r\nHost: otel:4318\r\nContent-Type: application/x-protobuf\r\nContent-Length: 4\r\n\r\n\x0a\x02\x01\x02")
	otlpResp := []byte("HTTP/1.1 200 OK\r\nContent-Type: application/x-protobuf\r\nContent-Length: 0\r\n\r\n")
	apiReq := []byte("GET /api/orders/1 HTTP/1.1\r\nHost: api:8080\r\n\r\n")
	apiResp := []byte("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 11\r\n\r\n{\"ok\":true}")

	t.Run("skipped builtin otlp export survives 90s idle and records later call", func(t *testing.T) {
		opts := models.OutgoingOptions{
			DstCfg: &models.ConditionalDstCfg{Addr: "otel", Port: 4318},
		}
		cCh, dCh, c, d, sv, clk, pendingCleared, _, mocks, resCh, resDone, _ := startSupervised(t, opts, "http1-idle-otlp")
		t0 := time.Unix(2_000_020_000, 0)

		sv.MarkPendingWork()
		sv.BumpActivity()
		cCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, Bytes: otlpReq, ReadAt: t0, WrittenAt: t0, ConnSeq: 1}
		dCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, Bytes: otlpResp, ReadAt: t0.Add(time.Millisecond), WrittenAt: t0.Add(time.Millisecond), ConnSeq: 2}
		waitConsumed(t, c, int64(len(otlpReq)))
		waitConsumed(t, d, int64(len(otlpResp)))

		for deadline := time.Now().Add(2 * time.Second); pendingCleared.Load() == 0; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("OnPendingCleared was not called after skipped HTTP/1.1 OTLP export")
			}
		}
		if len(mocks) != 0 {
			t.Fatalf("skipped OTLP export emitted %d mocks, want 0", len(mocks))
		}

		advanceIdle(t, clk, resDone, 90*time.Second)
		select {
		case r := <-resCh:
			t.Fatalf("idle HTTP/1.1 connection retired after skipped OTLP export: status=%v err=%v", r.Status, r.Err)
		default:
		}

		sv.MarkPendingWork()
		sv.BumpActivity()
		cCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, Bytes: apiReq, ReadAt: t0.Add(95 * time.Second), WrittenAt: t0.Add(95 * time.Second), ConnSeq: 3}
		dCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, Bytes: apiResp, ReadAt: t0.Add(95*time.Second + time.Millisecond), WrittenAt: t0.Add(95*time.Second + time.Millisecond), ConnSeq: 4}
		select {
		case got := <-mocks:
			if got == nil || got.Kind != models.HTTP {
				t.Fatalf("follow-up mock = %+v, want HTTP mock", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for follow-up HTTP/1.1 mock after 90s idle")
		}
		close(cCh)
		close(dCh)
		if r := <-resCh; r.Status != supervisor.StatusOK {
			t.Fatalf("supervisor status = %v (err=%v), want StatusOK", r.Status, r.Err)
		}
	})

	t.Run("recordOne duplicate skip survives 90s idle and records later call", func(t *testing.T) {
		opts := models.OutgoingOptions{
			DstCfg: &models.ConditionalDstCfg{Addr: "api", Port: 8080},
			PassThroughPorts: []models.PassThroughRule{
				{Port: 8080, Path: "/healthz", Mode: models.PassThroughRecordOne},
			},
		}
		cCh, dCh, c, d, sv, clk, pendingCleared, _, mocks, resCh, resDone, _ := startSupervised(t, opts, "http1-idle-recordone")
		t0 := time.Unix(2_000_021_000, 0)
		hcReq := []byte("GET /healthz HTTP/1.1\r\nHost: api:8080\r\n\r\n")
		hcResp := []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")

		// First call records the single representative mock.
		sv.MarkPendingWork()
		sv.BumpActivity()
		cCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, Bytes: hcReq, ReadAt: t0, WrittenAt: t0, ConnSeq: 1}
		dCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, Bytes: hcResp, ReadAt: t0.Add(time.Millisecond), WrittenAt: t0.Add(time.Millisecond), ConnSeq: 2}
		select {
		case got := <-mocks:
			if got == nil || got.Kind != models.HTTP {
				t.Fatalf("first recordOne mock = %+v, want HTTP", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for first recordOne mock")
		}
		// Wait for call 1's EmitMock -> OnPendingCleared before snapshotting
		// clearedBefore so call 2's duplicate drop cannot be masked by call 1.
		for deadline := time.Now().Add(2 * time.Second); pendingCleared.Load() < 1; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("call 1 did not clear pending work")
			}
		}

		// Second call is dropped as a duplicate; must still clear pending work.
		clearedBefore := pendingCleared.Load()
		sv.MarkPendingWork()
		sv.BumpActivity()
		cCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, Bytes: hcReq, ReadAt: t0.Add(time.Second), WrittenAt: t0.Add(time.Second), ConnSeq: 3}
		dCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, Bytes: hcResp, ReadAt: t0.Add(time.Second + time.Millisecond), WrittenAt: t0.Add(time.Second + time.Millisecond), ConnSeq: 4}
		waitConsumed(t, c, int64(2*len(hcReq)))
		waitConsumed(t, d, int64(2*len(hcResp)))
		for deadline := time.Now().Add(2 * time.Second); pendingCleared.Load() <= clearedBefore; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("OnPendingCleared was not called after recordOne duplicate drop")
			}
		}
		if len(mocks) != 0 {
			t.Fatalf("duplicate recordOne call emitted %d mocks, want 0", len(mocks))
		}

		advanceIdle(t, clk, resDone, 90*time.Second)
		select {
		case r := <-resCh:
			t.Fatalf("idle HTTP/1.1 connection retired after recordOne duplicate: status=%v err=%v", r.Status, r.Err)
		default:
		}

		sv.MarkPendingWork()
		sv.BumpActivity()
		cCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, Bytes: apiReq, ReadAt: t0.Add(95 * time.Second), WrittenAt: t0.Add(95 * time.Second), ConnSeq: 5}
		dCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, Bytes: apiResp, ReadAt: t0.Add(95*time.Second + time.Millisecond), WrittenAt: t0.Add(95*time.Second + time.Millisecond), ConnSeq: 6}
		select {
		case got := <-mocks:
			if got == nil || got.Kind != models.HTTP {
				t.Fatalf("follow-up mock = %+v, want HTTP", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for follow-up HTTP mock after recordOne idle")
		}
		close(cCh)
		close(dCh)
		if r := <-resCh; r.Status != supervisor.StatusOK {
			t.Fatalf("supervisor status = %v (err=%v), want StatusOK", r.Status, r.Err)
		}
	})

	t.Run("unanswered real request still retires as hung and opens orphan span", func(t *testing.T) {
		opts := models.OutgoingOptions{
			DstCfg: &models.ConditionalDstCfg{Addr: "api", Port: 8080},
		}
		cCh, _, c, _, sv, clk, pendingCleared, spans, _, resCh, resDone, _ := startSupervised(t, opts, "http1-real-hang")
		t0 := time.Unix(2_000_022_000, 0)

		sv.MarkPendingWork()
		sv.BumpActivity()
		cCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, Bytes: apiReq, ReadAt: t0, WrittenAt: t0, ConnSeq: 1}
		waitConsumed(t, c, int64(len(apiReq)))

		if pendingCleared.Load() != 0 {
			t.Fatalf("OnPendingCleared fired %d times while request is unanswered, want 0", pendingCleared.Load())
		}

		advanceIdle(t, clk, resDone, 90*time.Second)
		select {
		case r := <-resCh:
			if r.Status != supervisor.StatusHung {
				t.Fatalf("supervisor status = %v (err=%v), want StatusHung", r.Status, r.Err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("unanswered HTTP/1.1 request did not retire as StatusHung")
		}
		now := time.Now()
		if over, _ := spans.Overlaps(now.Add(-time.Minute), now.Add(time.Minute)); !over {
			t.Fatal("retired recordable HTTP/1.1 connection did not open an orphan suppression span")
		}
	})

	t.Run("hung skipped call retires without suppressing then later real call opens orphan span", func(t *testing.T) {
		opts := models.OutgoingOptions{
			DstCfg: &models.ConditionalDstCfg{Addr: "otel", Port: 4318},
		}
		cCh, _, c, _, sv, clk, _, spans, _, resCh, resDone, unrec := startSupervised(t, opts, "http1-pt-only-hang")
		t0 := time.Unix(2_000_023_000, 0)

		// First call on the connection is a passed-through POST /v1/traces that
		// hangs until retirement.
		sv.MarkPendingWork()
		sv.BumpActivity()
		cCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, Bytes: otlpReq, ReadAt: t0, WrittenAt: t0, ConnSeq: 1}
		waitConsumed(t, c, int64(len(otlpReq)))

		advanceIdle(t, clk, resDone, 90*time.Second)
		select {
		case r := <-resCh:
			if r.Status != supervisor.StatusHung {
				t.Fatalf("supervisor status = %v (err=%v), want StatusHung", r.Status, r.Err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("hung exporter connection did not retire as StatusHung")
		}
		now := time.Now()
		if over, _ := spans.Overlaps(now.Add(-time.Minute), now.Add(time.Minute)); over {
			t.Fatal("hung skipped call opened an orphan span at retirement")
		}

		// After retirement, a real call arrives on the retired pooled connection:
		// UnrecordedConn.Note must open an orphan window covering it.
		laterAt := time.Now()
		unrec.Note(laterAt)
		if over, _ := spans.Overlaps(laterAt.Add(-time.Second), laterAt.Add(time.Second)); !over {
			t.Fatal("later real call after skipped-call retirement was not covered by an orphan span")
		}
		unrec.End()
	})

	t.Run("skipped call then real upload cut in body still opens orphan span", func(t *testing.T) {
		opts := models.OutgoingOptions{
			DstCfg: &models.ConditionalDstCfg{Addr: "otel", Port: 4318},
		}
		cCh, dCh, c, d, sv, clk, _, spans, _, resCh, resDone, _ := startSupervised(t, opts, "http1-cut-body")
		t0 := time.Unix(2_000_023_500, 0)

		// Call 1: skipped OTLP export completes normally.
		sv.MarkPendingWork()
		sv.BumpActivity()
		cCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, Bytes: otlpReq, ReadAt: t0, WrittenAt: t0, ConnSeq: 1}
		dCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, Bytes: otlpResp, ReadAt: t0.Add(time.Millisecond), WrittenAt: t0.Add(time.Millisecond), ConnSeq: 2}
		waitConsumed(t, c, int64(len(otlpReq)))
		waitConsumed(t, d, int64(len(otlpResp)))

		// Call 2: real upload sends full headers + only part of Content-Length
		// body, then stalls (never completes body read). Because header
		// classification resets currentCallSkipped on the real request head,
		// retirement must open an orphan span.
		partialUpload := []byte("POST /api/upload HTTP/1.1\r\nHost: otel:4318\r\nContent-Length: 100\r\n\r\npartial")
		sv.MarkPendingWork()
		sv.BumpActivity()
		cCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, Bytes: partialUpload, ReadAt: t0.Add(time.Second), WrittenAt: t0.Add(time.Second), ConnSeq: 3}
		waitConsumed(t, c, int64(len(otlpReq)+len(partialUpload)))

		advanceIdle(t, clk, resDone, 90*time.Second)
		select {
		case r := <-resCh:
			if r.Status != supervisor.StatusHung {
				t.Fatalf("supervisor status = %v (err=%v), want StatusHung", r.Status, r.Err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("stalled partial upload did not retire as StatusHung")
		}
		now := time.Now()
		if over, _ := spans.Overlaps(now.Add(-time.Minute), now.Add(time.Minute)); !over {
			t.Fatal("real upload cut in body after skipped call failed to open an orphan span")
		}
	})

	t.Run("shared connection with passthrough then hung real call still suppresses", func(t *testing.T) {
		opts := models.OutgoingOptions{
			DstCfg: &models.ConditionalDstCfg{Addr: "otel", Port: 4318},
		}
		cCh, dCh, c, d, sv, clk, _, spans, _, resCh, resDone, _ := startSupervised(t, opts, "http1-shared-hang")
		t0 := time.Unix(2_000_024_000, 0)

		// Call 1: skipped OTLP export completes.
		sv.MarkPendingWork()
		sv.BumpActivity()
		cCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, Bytes: otlpReq, ReadAt: t0, WrittenAt: t0, ConnSeq: 1}
		dCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, Bytes: otlpResp, ReadAt: t0.Add(time.Millisecond), WrittenAt: t0.Add(time.Millisecond), ConnSeq: 2}
		waitConsumed(t, c, int64(len(otlpReq)))
		waitConsumed(t, d, int64(len(otlpResp)))

		// Call 2: real recordable call on the SAME connection hangs.
		sv.MarkPendingWork()
		sv.BumpActivity()
		cCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, Bytes: apiReq, ReadAt: t0.Add(time.Second), WrittenAt: t0.Add(time.Second), ConnSeq: 3}
		waitConsumed(t, c, int64(len(otlpReq)+len(apiReq)))

		advanceIdle(t, clk, resDone, 90*time.Second)
		select {
		case r := <-resCh:
			if r.Status != supervisor.StatusHung {
				t.Fatalf("supervisor status = %v (err=%v), want StatusHung", r.Status, r.Err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("shared connection with hung real call did not retire as StatusHung")
		}
		now := time.Now()
		if over, _ := spans.Overlaps(now.Add(-time.Minute), now.Add(time.Minute)); !over {
			t.Fatal("shared connection that carried a hung recordable call failed to open an orphan span")
		}
	})

	t.Run("port skip plus host off first real call hangs still opens orphan span", func(t *testing.T) {
		opts := models.OutgoingOptions{
			DstCfg: &models.ConditionalDstCfg{Addr: "10.0.0.5:443", Port: 443},
			PassThroughPorts: []models.PassThroughRule{
				{Port: 443, Mode: models.PassThroughSkip},
			},
			PassThroughHosts: []models.PassThroughRule{
				{Host: "api.openai.com", Mode: models.PassThroughOff},
			},
		}
		cCh := make(chan fakeconn.Chunk, 16)
		dCh := make(chan fakeconn.Chunk, 16)
		local := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9001}
		remote := &net.TCPAddr{IP: net.IPv4(10, 0, 0, 5), Port: 443}
		c := fakeconn.New(cCh, local, remote)
		d := fakeconn.New(dCh, local, remote)
		clk := &stall.ManualClock{}
		sv := supervisor.New(supervisor.Config{
			Logger:     zap.NewNop(),
			HangBudget: 60 * time.Second,
			Clock:      clk,
		})
		spans := &syncMock.Spans{}
		h := New(zap.NewNop()).(*HTTP)
		sess := &supervisor.Session{
			ClientStream: c,
			DestStream:   d,
			Mocks:        make(chan *models.Mock, 8),
			Orphans:      spans,
			Logger:       zap.NewNop(),
			ClientConnID: "http1-port-skip-host-off-hang",
			DestConnID:   "http1-port-skip-host-off-hang-dst",
			Opts:         opts,
			OnPendingCleared: func() {
				sv.ClearPendingWork()
			},
		}
		// Pre-arm whole-conn skip to prove the second guard in HTTP header
		// classification clears bit 0 when a host-off recordable request arrives.
		sess.NoteWholeConnPassThroughSkip()
		unrecorded := syncMock.NewUnrecordedConn(sess.OpenOrphanWindow, 50*time.Millisecond, 10*time.Millisecond)
		sess.OnStop = func(at time.Time) {
			if sess.StoppedOnSkippedCall() {
				unrecorded.StopFromNextBytes()
				return
			}
			unrecorded.Stop(at)
		}
		sv.SessionOnAbort = func() {
			sess.StoppedAt()
			_ = c.Close()
			_ = d.Close()
		}
		ctx, cancel := context.WithCancel(context.Background())
		resCh := make(chan supervisor.Result, 1)
		resDone := make(chan struct{})
		go func() {
			defer close(resDone)
			resCh <- sv.Run(ctx, h.recordV2, sess)
		}()
		t.Cleanup(func() {
			cancel()
			_ = c.Close()
			_ = d.Close()
			clk.Pass()
			unrecorded.End()
			<-resDone
		})

		t0 := time.Unix(2_000_025_000, 0)
		realReq := []byte("POST /v1/chat/completions HTTP/1.1\r\nHost: api.openai.com\r\nContent-Length: 2\r\n\r\n{}")
		sv.MarkPendingWork()
		sv.BumpActivity()
		cCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, Bytes: realReq, ReadAt: t0, WrittenAt: t0, ConnSeq: 1}
		waitConsumed(t, c, int64(len(realReq)))

		advanceIdle(t, clk, resDone, 90*time.Second)
		select {
		case r := <-resCh:
			if r.Status != supervisor.StatusHung {
				t.Fatalf("supervisor status = %v (err=%v), want StatusHung", r.Status, r.Err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("hung first real call under port-skip + host-off did not retire as StatusHung")
		}
		now := time.Now()
		if over, _ := spans.Overlaps(now.Add(-time.Minute), now.Add(time.Minute)); !over {
			t.Fatal("hung first real call under port-skip + host-off failed to open an orphan span")
		}
	})
}
