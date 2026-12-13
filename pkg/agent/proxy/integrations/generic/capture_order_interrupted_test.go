package generic

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// TestMergeByCapture_FailsClosedWhenOrderCheckInterrupted verifies the generic
// sibling of mysql's overlap-order check: when Session.Order is set and the
// opposing stream ends (fakeconn.ErrClosed, clean EOF before end) or Order
// refuses (changed == nil) or flags a new capture loss while waiting to place
// a response captured after an in-flight request, mergeByCapture must fail
// closed (marking capture loss + generic_capture_order_interrupted and leaving
// out the unconfirmed exchange) rather than pairing req1 with resp2.
func TestMergeByCapture_FailsClosedWhenOrderCheckInterrupted(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{
		"client_closed_while_order_waits",
		"read_deadline_while_order_waits",
		"clean_eof_order_flags_loss",
		"clean_eof_with_bytes_owed",
		"order_refuses_with_nil_changed",
		"order_flags_loss_mid_wait",
	} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			clientCh := make(chan fakeconn.Chunk, 8)
			destCh := make(chan fakeconn.Chunk, 8)
			sess, mocksCh := newV2Session(t, clientCh, destCh)
			mgr := syncMock.New(nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			// Sequence layout:
			//   1: req0, 2: resp0 (healthy exchange)
			//   3: req1, (resp1 dropped!), 4: req2 in-flight, 5: resp2
			const (
				seqReq0  = 1
				seqResp0 = 2
				seqReq1  = 3
				seqResp2 = 5
			)
			req0Bytes := []byte("req0")
			resp0Bytes := []byte("resp0")
			req1Bytes := []byte("req1")
			resp2Bytes := []byte("resp2")
			throughReq1 := int64(len(req0Bytes) + len(req1Bytes))

			waiting := make(chan struct{})
			changed := make(chan struct{})
			refused := make(chan struct{})
			var waitClosed bool
			var refusedClosed bool
			var midWaitReleased atomic.Bool

			core, logs := observer.New(zapcore.DebugLevel)
			sess.Ctx = syncMock.NewContext(ctx, mgr)
			sess.Mgr = mgr
			sess.Orphans = &syncMock.Spans{}
			sess.Logger = zap.New(core)
			sess.Order = func(dir fakeconn.Direction, seq uint32) (int64, bool, <-chan struct{}) {
				if dir == fakeconn.FromDest {
					if seq == seqReq0 {
						return 0, true, nil
					}
					return int64(len(resp0Bytes)), true, nil
				}
				if seq < seqResp2 {
					return int64(len(req0Bytes)), true, nil
				}
				switch mode {
				case "clean_eof_order_flags_loss":
					sess.MarkCaptureLoss()
					return throughReq1, true, nil
				case "clean_eof_with_bytes_owed":
					// Order confirms req2 (4 more bytes) was captured before
					// seqResp2, but client stream ends cleanly after req1.
					return throughReq1 + 4, true, nil
				case "order_refuses_with_nil_changed":
					if !refusedClosed {
						refusedClosed = true
						close(refused)
					}
					return 0, false, nil
				case "order_flags_loss_mid_wait":
					if midWaitReleased.Load() {
						return throughReq1, true, nil
					}
				}
				if !waitClosed {
					waitClosed = true
					close(waiting)
				}
				return 0, false, changed
			}

			done := make(chan error, 1)
			go func() { done <- dispatch(t, sess) }()

			now := time.Now()
			clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: seqReq0, Bytes: req0Bytes, ReadAt: now}
			destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seqResp0, Bytes: resp0Bytes, ReadAt: now.Add(time.Millisecond), WrittenAt: now.Add(time.Millisecond)}
			clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: seqReq1, Bytes: req1Bytes, ReadAt: now.Add(2 * time.Millisecond)}
			destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seqResp2, Bytes: resp2Bytes, ReadAt: now.Add(4 * time.Millisecond), WrittenAt: now.Add(4 * time.Millisecond)}

			switch mode {
			case "client_closed_while_order_waits":
				select {
				case <-waiting:
				case <-time.After(3 * time.Second):
					t.Fatal("mergeByCapture never waited on Order for seqResp2")
				}
				_ = sess.ClientStream.Close()
				close(destCh)
			case "read_deadline_while_order_waits":
				select {
				case <-waiting:
				case <-time.After(3 * time.Second):
					t.Fatal("mergeByCapture never waited on Order for seqResp2")
				}
				_ = sess.ClientStream.SetReadDeadline(time.Now().Add(10 * time.Millisecond))
				close(destCh)
			case "clean_eof_order_flags_loss", "clean_eof_with_bytes_owed":
				close(clientCh)
				close(destCh)
			case "order_refuses_with_nil_changed":
				// Keep clientCh open until Order refuses for seqResp2 so
				// placed() exercises the live refusal branch before the
				// opposing stream ends.
				select {
				case <-refused:
				case <-time.After(3 * time.Second):
					t.Fatal("mergeByCapture never asked Order for seqResp2")
				}
				close(clientCh)
				close(destCh)
			case "order_flags_loss_mid_wait":
				select {
				case <-waiting:
				case <-time.After(3 * time.Second):
					t.Fatal("mergeByCapture never waited on Order for seqResp2")
				}
				// Mirror the real relay sequence: MarkCaptureLoss happens on
				// the relay goroutine BEFORE noteReleased closes `changed`, so
				// placed() sees HasCaptureLoss() already true on wake.
				sess.MarkCaptureLoss()
				midWaitReleased.Store(true)
				close(changed)
				close(clientCh)
				close(destCh)
			}

			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("Generic RecordOutgoing returned unexpected err: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Generic RecordOutgoing did not exit")
			}
			close(mocksCh)
			var got []*models.Mock
			for m := range mocksCh {
				got = append(got, m)
			}
			for _, p := range pairsOf(got) {
				if p == "req1|resp2" {
					t.Fatalf("emitted wrong mis-paired mock %q on %s", p, mode)
				}
			}
			if !sess.HasCaptureLoss() {
				t.Fatalf("expected sess.HasCaptureLoss() == true on %s", mode)
			}
			if mgr.MocksLeftOut() == 0 {
				t.Fatalf("expected mgr.MocksLeftOut() > 0 on %s, got 0", mode)
			}
			sawLeftOutReason := false
			for _, entry := range logs.All() {
				if entry.Message != supervisor.LeftOutWarnMsg && entry.Message != supervisor.LeftOutDebugMsg {
					continue
				}
				var hasKind, hasReason bool
				for _, f := range entry.Context {
					if f.Key == "kind" && f.String == string(models.GENERIC) {
						hasKind = true
					}
					if f.Key == "reason" && strings.Contains(f.String, leftOutCaptureOrderInterrupted) {
						hasReason = true
					}
				}
				if hasKind && hasReason {
					sawLeftOutReason = true
				}
			}
			if !sawLeftOutReason {
				t.Fatalf("expected ReportLeftOut log with reason %q on %s; logs=%v", leftOutCaptureOrderInterrupted, mode, logs.All())
			}
		})
	}
}

// TestMergeByCapture_ImmediateInterruptKeepsHealthyExchange verifies that when
// mergeByCapture fails closed immediately after emitting req1 (on Order refusal
// or capture loss for resp2), the interruption is delivered in-band after req1
// so the pairer still records the earlier healthy req0|resp0 exchange and
// leaves out only the interrupted req1 exchange (no false loss on req0|resp0
// and no silent loss on req1).
func TestMergeByCapture_ImmediateInterruptKeepsHealthyExchange(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{
		"refusal_first_look",
		"capture_loss_first_look",
		"clean_eof_bytes_owed",
		"preexisting_incomplete_mark",
	} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			clientCh := make(chan fakeconn.Chunk, 8)
			destCh := make(chan fakeconn.Chunk, 8)
			sess, mocksCh := newV2Session(t, clientCh, destCh)
			mgr := syncMock.New(nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			const (
				seqReq0  = 1
				seqResp0 = 2
				seqReq1  = 3
				seqResp2 = 5
			)
			req0Bytes := []byte("req0")
			resp0Bytes := []byte("resp0")
			req1Bytes := []byte("req1")
			resp2Bytes := []byte("resp2")
			throughReq1 := int64(len(req0Bytes) + len(req1Bytes))

			req1Seen := make(chan struct{})
			var req1Notified bool

			core, logs := observer.New(zapcore.DebugLevel)
			sess.Ctx = syncMock.NewContext(ctx, mgr)
			sess.Mgr = mgr
			sess.Orphans = &syncMock.Spans{}
			sess.Logger = zap.New(core)
			sess.Order = func(dir fakeconn.Direction, seq uint32) (int64, bool, <-chan struct{}) {
				if dir == fakeconn.FromDest {
					if seq == seqReq0 {
						return 0, true, nil
					}
					if seq == seqReq1 && !req1Notified {
						req1Notified = true
						close(req1Seen)
					}
					return int64(len(resp0Bytes)), true, nil
				}
				if seq < seqResp2 {
					return int64(len(req0Bytes)), true, nil
				}
				switch mode {
				case "refusal_first_look":
					return 0, false, nil
				case "capture_loss_first_look":
					sess.MarkCaptureLoss()
					return throughReq1, true, nil
				case "clean_eof_bytes_owed":
					return throughReq1 + 4, true, nil
				case "preexisting_incomplete_mark":
					// Simulates supervisor retirement or relay tee drop setting
					// MarkMockIncomplete before mergeByCapture interrupts:
					// ReportStoppedOn must still fire for req1 and compose both
					// reasons rather than leaving req1 silently dropped.
					return 0, false, nil
				}
				return 0, false, nil
			}

			done := make(chan error, 1)
			go func() { done <- dispatch(t, sess) }()

			now := time.Now()
			clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: seqReq0, Bytes: req0Bytes, ReadAt: now}
			destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seqResp0, Bytes: resp0Bytes, ReadAt: now.Add(time.Millisecond), WrittenAt: now.Add(time.Millisecond)}
			clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: seqReq1, Bytes: req1Bytes, ReadAt: now.Add(2 * time.Millisecond)}

			// Wait until mergeByCapture has examined req1 (ordering it ahead of
			// resp2) before delivering resp2 and closing the streams, so resp2
			// triggers an immediate fail-closed while req1 is in flight on out.
			select {
			case <-req1Seen:
			case <-time.After(3 * time.Second):
				t.Fatal("mergeByCapture never examined req1")
			}
			if mode == "preexisting_incomplete_mark" {
				// Wait until healthy req0|resp0 has been emitted (flushed by
				// req1), then install a pre-existing incomplete mark before
				// resp2 triggers the ordering interruption.
				select {
				case m := <-mocksCh:
					if p := pairsOf([]*models.Mock{m}); len(p) != 1 || p[0] != "req0|resp0" {
						t.Fatalf("unexpected first mock %v, want [req0|resp0]", p)
					}
					mocksCh <- m
				case <-time.After(3 * time.Second):
					t.Fatal("healthy req0|resp0 was not emitted after req1")
				}
				sess.MarkMockIncomplete("earlier_tee_drop")
			}
			destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seqResp2, Bytes: resp2Bytes, ReadAt: now.Add(4 * time.Millisecond), WrittenAt: now.Add(4 * time.Millisecond)}
			close(clientCh)
			close(destCh)

			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("Generic RecordOutgoing returned unexpected err: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Generic RecordOutgoing did not exit")
			}
			close(mocksCh)
			var got []*models.Mock
			for m := range mocksCh {
				got = append(got, m)
			}
			pairs := pairsOf(got)
			if len(pairs) != 1 || pairs[0] != "req0|resp0" {
				t.Fatalf("pairs = %v, want [req0|resp0] (healthy exchange must be preserved and req1|resp2 never emitted) on %s", pairs, mode)
			}
			if !sess.HasCaptureLoss() {
				t.Fatalf("expected sess.HasCaptureLoss() == true on %s", mode)
			}
			if mgr.MocksLeftOut() != 1 {
				t.Fatalf("expected mgr.MocksLeftOut() == 1 (only interrupted req1), got %d on %s", mgr.MocksLeftOut(), mode)
			}
			sawLeftOutReason := false
			for _, entry := range logs.All() {
				if entry.Message != supervisor.LeftOutWarnMsg && entry.Message != supervisor.LeftOutDebugMsg {
					continue
				}
				var hasKind, hasReason bool
				for _, f := range entry.Context {
					if f.Key == "kind" && f.String == string(models.GENERIC) {
						hasKind = true
					}
					if f.Key == "reason" && strings.Contains(f.String, leftOutCaptureOrderInterrupted) {
						hasReason = true
					}
				}
				if hasKind && hasReason {
					sawLeftOutReason = true
				}
			}
			if !sawLeftOutReason {
				t.Fatalf("expected ReportLeftOut log with reason %q on %s; logs=%v", leftOutCaptureOrderInterrupted, mode, logs.All())
			}
			if mode == "preexisting_incomplete_mark" {
				sawPreexisting := false
				for _, entry := range logs.All() {
					if entry.Message != supervisor.LeftOutWarnMsg && entry.Message != supervisor.LeftOutDebugMsg {
						continue
					}
					for _, f := range entry.Context {
						if f.Key == "reason" && strings.Contains(f.String, "earlier_tee_drop") && strings.Contains(f.String, leftOutCaptureOrderInterrupted) {
							sawPreexisting = true
						}
					}
				}
				if !sawPreexisting {
					t.Fatalf("expected ReportStoppedOn to compose preexisting mark with %q; logs=%v", leftOutCaptureOrderInterrupted, logs.All())
				}
			}
		})
	}
}

// TestMergeByCapture_NormalStopPipelinedInFlightNoLoss verifies that a normal
// recording stop (ctx cancel) while a chunk is still in flight on the opposing
// stream records every exchange with zero false loss once Order confirms and
// the streams end with clean io.EOF.
func TestMergeByCapture_NormalStopPipelinedInFlightNoLoss(t *testing.T) {
	t.Parallel()
	clientCh := make(chan fakeconn.Chunk, 8)
	destCh := make(chan fakeconn.Chunk, 8)
	sess, mocksCh := newV2Session(t, clientCh, destCh)
	mgr := syncMock.New(nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	reqs, resps := exchangeChunks(2)
	order := newCaptureOrder(append(append([]fakeconn.Chunk(nil), reqs...), resps...))
	waiting := make(chan struct{})
	var waitNotified bool
	sess.Ctx = syncMock.NewContext(ctx, mgr)
	sess.RecordingDone = ctx.Done()
	sess.Mgr = mgr
	sess.Orphans = &syncMock.Spans{}
	sess.Order = func(dir fakeconn.Direction, seq uint32) (int64, bool, <-chan struct{}) {
		end, ok, ch := order.StreamedBefore(dir, seq)
		if dir == fakeconn.FromClient && seq == resps[1].ConnSeq && !ok && !waitNotified {
			waitNotified = true
			close(waiting)
		}
		return end, ok, ch
	}
	sess.Logger = zap.NewNop()

	done := make(chan error, 1)
	go func() { done <- dispatch(t, sess) }()

	order.putOn(clientCh, reqs[0])
	order.putOn(destCh, resps[0])
	// resp1 arrives while req1 is still in flight; wait until mergeByCapture
	// actually parks on Order for resp1, then cancel recording and deliver req1.
	order.putOn(destCh, resps[1])
	select {
	case <-waiting:
	case <-time.After(3 * time.Second):
		t.Fatal("mergeByCapture never waited on Order for resp1")
	}
	cancel()
	order.putOn(clientCh, reqs[1])
	close(clientCh)
	close(destCh)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Generic RecordOutgoing returned err=%v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Generic RecordOutgoing did not exit")
	}
	close(mocksCh)
	var got []*models.Mock
	for m := range mocksCh {
		got = append(got, m)
	}
	pairs := pairsOf(got)
	if len(pairs) != 2 || pairs[0] != "req0|resp0" || pairs[1] != "req1|resp1" {
		t.Fatalf("pairs = %v, want [req0|resp0 req1|resp1]", pairs)
	}
	if sess.HasCaptureLoss() {
		t.Fatal("unexpected HasCaptureLoss on normal stop with all bytes delivered")
	}
	if mgr.MocksLeftOut() != 0 {
		t.Fatalf("unexpected MocksLeftOut=%d on normal stop", mgr.MocksLeftOut())
	}
}

// TestMergeByCapture_AnswerInFlightLeftOut verifies that when capture ordering
// is interrupted on a client head (req2) while the pairer holds an in-flight
// request with part of its answer (req1|resp1a), the partial answer is never
// recorded as a mock: only the earlier healthy exchange (req0|resp0) is
// emitted, and req1|resp1a is left out and reported with
// generic_capture_order_interrupted.
func TestMergeByCapture_AnswerInFlightLeftOut(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{
		"refuse_first_look",
		"capture_loss_first_look",
		"clean_eof_bytes_owed",
		"dest_closed_while_waiting",
	} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			clientCh := make(chan fakeconn.Chunk, 16)
			destCh := make(chan fakeconn.Chunk, 16)
			sess, mocksCh := newV2Session(t, clientCh, destCh)
			mgr := syncMock.New(nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			core, logs := observer.New(zapcore.DebugLevel)
			spans := &syncMock.Spans{}
			sess.Ctx = syncMock.NewContext(ctx, mgr)
			sess.Mgr = mgr
			sess.Orphans = spans
			sess.Logger = zap.New(core)

			resp1aAsked := make(chan struct{})
			waiting := make(chan struct{})
			changed := make(chan struct{})
			var askOnce, waitOnce sync.Once

			sess.Order = func(dir fakeconn.Direction, seq uint32) (int64, bool, <-chan struct{}) {
				if dir == fakeconn.FromClient {
					if seq == 4 {
						askOnce.Do(func() { close(resp1aAsked) })
						return int64(len("req0req1")), true, nil
					}
					return int64(len("req0")), true, nil
				}
				switch seq {
				case 1:
					return 0, true, nil
				case 3:
					return int64(len("resp0")), true, nil
				}
				switch mode {
				case "refuse_first_look":
					return 0, false, nil
				case "capture_loss_first_look":
					sess.MarkCaptureLoss()
					return int64(len("resp0resp1a")), true, nil
				case "clean_eof_bytes_owed":
					return int64(len("resp0resp1aresp1b")), true, nil
				}
				waitOnce.Do(func() { close(waiting) })
				return 0, false, changed
			}

			done := make(chan error, 1)
			go func() { done <- dispatch(t, sess) }()

			base := time.Now().Add(-5 * time.Second)
			mkChunk := func(dir fakeconn.Direction, body string, seq uint32) fakeconn.Chunk {
				at := base.Add(time.Duration(seq) * 100 * time.Millisecond)
				c := fakeconn.Chunk{Dir: dir, Bytes: []byte(body), ConnSeq: seq, ReadAt: at}
				if dir == fakeconn.FromDest {
					c.WrittenAt = at
				}
				return c
			}
			req0 := mkChunk(fakeconn.FromClient, "req0", 1)
			resp0 := mkChunk(fakeconn.FromDest, "resp0", 2)
			req1 := mkChunk(fakeconn.FromClient, "req1", 3)
			resp1a := mkChunk(fakeconn.FromDest, "resp1a", 4)
			clientCh <- req0
			destCh <- resp0
			clientCh <- req1
			destCh <- resp1a

			select {
			case <-resp1aAsked:
			case <-time.After(5 * time.Second):
				t.Fatal("mergeByCapture never asked Order about resp1a")
			}

			clientCh <- mkChunk(fakeconn.FromClient, "req2", 6)
			if mode == "dest_closed_while_waiting" {
				select {
				case <-waiting:
				case <-time.After(5 * time.Second):
					t.Fatal("mergeByCapture never waited on Order for req2")
				}
				_ = sess.DestStream.Close()
			} else {
				close(destCh)
			}
			close(clientCh)

			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("Generic RecordOutgoing returned err=%v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Generic RecordOutgoing did not return")
			}
			cancel()
			close(mocksCh)
			var got []*models.Mock
			for m := range mocksCh {
				got = append(got, m)
			}
			pairs := pairsOf(got)
			for _, p := range pairs {
				if strings.HasPrefix(p, "req1|") || strings.Contains(p, "req2") {
					t.Fatalf("recorded partial or mis-paired mock %q (pairs=%v) on %s", p, pairs, mode)
				}
			}
			if len(pairs) != 1 || pairs[0] != "req0|resp0" {
				t.Fatalf("pairs = %v, want exactly [req0|resp0] on %s", pairs, mode)
			}
			if !sess.HasCaptureLoss() {
				t.Fatalf("expected sess.HasCaptureLoss() == true on %s", mode)
			}
			if n := mgr.MocksLeftOut(); n != 1 {
				t.Fatalf("MocksLeftOut = %d, want 1 (req1|resp1a) on %s", n, mode)
			}
			sawLeftOutReason := false
			for _, entry := range logs.All() {
				if entry.Message != supervisor.LeftOutWarnMsg && entry.Message != supervisor.LeftOutDebugMsg {
					continue
				}
				var hasKind, hasReason bool
				for _, f := range entry.Context {
					if f.Key == "kind" && f.String == string(models.GENERIC) {
						hasKind = true
					}
					if f.Key == "reason" && strings.Contains(f.String, leftOutCaptureOrderInterrupted) {
						hasReason = true
					}
				}
				if hasKind && hasReason {
					sawLeftOutReason = true
				}
			}
			if !sawLeftOutReason {
				t.Fatalf("expected ReportLeftOut log with reason %q on %s; logs=%v", leftOutCaptureOrderInterrupted, mode, logs.All())
			}
			if ok, _ := spans.Overlaps(req1.ReadAt, resp1a.WrittenAt); !ok {
				t.Fatalf("expected req1|resp1a window to overlap a left-out span on %s", mode)
			}
			if ok, _ := spans.Overlaps(req0.ReadAt, resp0.WrittenAt); ok {
				t.Fatalf("healthy req0|resp0 window must not overlap a left-out span on %s", mode)
			}
		})
	}
}
