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

// TestRecordV2_OpenAnsweredStreamsSurviveIdleAndUnansweredStillHang verifies
// that open HTTP/1.1 streaming connections whose final response headers have
// been received (chunked SSE, close-delimited SSE, and upgraded WebSocket
// connections) clear supervisor pending work and survive 90s+ silence, while
// genuinely unanswered requests (no response bytes, 100 Continue only, or
// incomplete response headers) still retire as StatusHung.
func TestRecordV2_OpenAnsweredStreamsSurviveIdleAndUnansweredStillHang(t *testing.T) {
	waitConsumed := func(t *testing.T, fc *fakeconn.FakeConn, want int64) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); fc.Consumed() < want; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("consumed %d/%d bytes before timeout", fc.Consumed(), want)
			}
		}
	}
	waitPendingCleared := func(t *testing.T, cleared *atomic.Int32, want int32) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); cleared.Load() < want; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("OnPendingCleared reached %d, want >= %d", cleared.Load(), want)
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

	startSupervised := func(t *testing.T, connID string) (
		cCh, dCh chan fakeconn.Chunk,
		c, d *fakeconn.FakeConn,
		sv *supervisor.Supervisor,
		clk *stall.ManualClock,
		pendingCleared *atomic.Int32,
		mocks chan *models.Mock,
		resCh chan supervisor.Result,
		resDone chan struct{},
		sess *supervisor.Session,
	) {
		t.Helper()
		cCh = make(chan fakeconn.Chunk, 16)
		dCh = make(chan fakeconn.Chunk, 16)
		local := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9001}
		remote := &net.TCPAddr{IP: net.IPv4(10, 0, 0, 5), Port: 8080}
		c = fakeconn.New(cCh, local, remote)
		d = fakeconn.New(dCh, local, remote)
		clk = &stall.ManualClock{}
		sv = supervisor.New(supervisor.Config{
			Logger:     zap.NewNop(),
			HangBudget: 60 * time.Second,
			Clock:      clk,
		})
		mocks = make(chan *models.Mock, 8)
		pendingCleared = &atomic.Int32{}
		h := New(zap.NewNop()).(*HTTP)
		sess = &supervisor.Session{
			ClientStream: c,
			DestStream:   d,
			Mocks:        mocks,
			Logger:       zap.NewNop(),
			ClientConnID: connID,
			DestConnID:   connID + "-dst",
			OnPendingCleared: func() {
				pendingCleared.Add(1)
				sv.ClearPendingWork()
			},
		}
		sv.SessionOnAbort = func() {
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
			case <-time.After(2 * time.Second):
				t.Error("supervised parser did not stop cleanly")
			}
		})
		return cCh, dCh, c, d, sv, clk, pendingCleared, mocks, resCh, resDone, sess
	}

	t.Run("http1_chunked_sse_survives_120s_silence", func(t *testing.T) {
		cCh, dCh, c, d, sv, clk, pendingCleared, mocks, resCh, resDone, _ := startSupervised(t, "http1-sse-chunked")
		t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

		req := []byte("GET /events HTTP/1.1\r\nHost: api.example:8080\r\nAccept: text/event-stream\r\n\r\n")
		respHead := []byte("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\nc\r\ndata: ping\n\n\r\n")

		sv.MarkPendingWork()
		cCh <- fakeconn.Chunk{Bytes: req, ReadAt: t0, WrittenAt: t0, ConnSeq: 1}
		waitConsumed(t, c, int64(len(req)))

		beforeClear := pendingCleared.Load()
		dCh <- fakeconn.Chunk{Bytes: respHead, ReadAt: t0.Add(time.Millisecond), WrittenAt: t0.Add(time.Millisecond), ConnSeq: 2}
		waitConsumed(t, d, int64(len(respHead)))
		waitPendingCleared(t, pendingCleared, beforeClear+1)

		advanceIdle(t, clk, resDone, 120*time.Second)
		select {
		case res := <-resCh:
			t.Fatalf("HTTP/1.1 chunked SSE connection retired during 120s silence: %+v", res)
		default:
		}

		// Finish the chunked stream after the 120s silence and verify it records.
		tail := []byte("c\r\ndata: pong\n\n\r\n0\r\n\r\n")
		dCh <- fakeconn.Chunk{Bytes: tail, ReadAt: t0.Add(121 * time.Second), WrittenAt: t0.Add(121 * time.Second), ConnSeq: 4}
		select {
		case m := <-mocks:
			if m == nil {
				t.Fatal("expected recorded SSE mock, got nil")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for completed SSE mock after 120s silence")
		}

		close(cCh)
		close(dCh)
		clk.Pass()
		res := <-resCh
		if res.Status != supervisor.StatusOK {
			t.Fatalf("final status = %v, want StatusOK", res.Status)
		}
	})

	t.Run("http1_close_delimited_sse_survives_120s_silence", func(t *testing.T) {
		cCh, dCh, c, d, sv, clk, pendingCleared, mocks, resCh, resDone, sess := startSupervised(t, "http1-sse-close")
		t0 := time.Date(2026, 12, 27, 10, 5, 0, 0, time.UTC)

		req := []byte("GET /events HTTP/1.1\r\nHost: api.example:8080\r\n\r\n")
		respHead := []byte("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\ndata: first\n\n")

		sv.MarkPendingWork()
		cCh <- fakeconn.Chunk{Bytes: req, ReadAt: t0, WrittenAt: t0, ConnSeq: 1}
		waitConsumed(t, c, int64(len(req)))

		beforeClear := pendingCleared.Load()
		dCh <- fakeconn.Chunk{Bytes: respHead, ReadAt: t0.Add(time.Millisecond), WrittenAt: t0.Add(time.Millisecond), ConnSeq: 2}
		waitConsumed(t, d, int64(len(respHead)))
		waitPendingCleared(t, pendingCleared, beforeClear+1)

		advanceIdle(t, clk, resDone, 120*time.Second)
		select {
		case res := <-resCh:
			t.Fatalf("HTTP/1.1 close-delimited SSE connection retired during 120s silence: %+v", res)
		default:
		}

		sess.MarkPeerEndedBy(fakeconn.FromDest, false, supervisor.EndMayBeFault)
		close(dCh)
		select {
		case m := <-mocks:
			if m == nil {
				t.Fatal("expected recorded close-delimited SSE mock, got nil")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for close-delimited SSE mock")
		}

		close(cCh)
		clk.Pass()
		res := <-resCh
		if res.Status != supervisor.StatusOK {
			t.Fatalf("final status = %v, want StatusOK", res.Status)
		}
	})

	t.Run("http1_websocket_survives_120s_silence_after_client_frame", func(t *testing.T) {
		cCh, dCh, c, d, sv, clk, pendingCleared, mocks, resCh, resDone, _ := startSupervised(t, "http1-ws")
		t0 := time.Date(2026, 12, 27, 10, 10, 0, 0, time.UTC)

		req := []byte("GET /ws HTTP/1.1\r\nHost: api.example:8080\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
		resp := []byte("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n")

		sv.MarkPendingWork()
		cCh <- fakeconn.Chunk{Bytes: req, ReadAt: t0, WrittenAt: t0, ConnSeq: 1}
		dCh <- fakeconn.Chunk{Bytes: resp, ReadAt: t0.Add(time.Millisecond), WrittenAt: t0.Add(time.Millisecond), ConnSeq: 2}
		select {
		case <-mocks:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for 101 Switching Protocols mock")
		}
		waitConsumed(t, d, int64(len(resp)))

		// Client sends a WebSocket frame after upgrade, then stays silent for 120s.
		wsFrame := []byte{0x81, 0x04, 'p', 'i', 'n', 'g'}
		beforeClear := pendingCleared.Load()
		sv.MarkPendingWork()
		cCh <- fakeconn.Chunk{Bytes: wsFrame, ReadAt: t0.Add(2 * time.Millisecond), WrittenAt: t0.Add(2 * time.Millisecond), ConnSeq: 3}
		waitConsumed(t, c, int64(len(req)+len(wsFrame)))
		waitPendingCleared(t, pendingCleared, beforeClear+1)

		advanceIdle(t, clk, resDone, 120*time.Second)
		select {
		case res := <-resCh:
			t.Fatalf("upgraded WebSocket connection retired during 120s silence: %+v", res)
		default:
		}

		close(cCh)
		close(dCh)
		clk.Pass()
		res := <-resCh
		if res.Status != supervisor.StatusOK {
			t.Fatalf("final status = %v, want StatusOK", res.Status)
		}
	})

	t.Run("unanswered_100_continue_and_partial_headers_still_retire_as_hung", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			resp []byte
		}{
			{name: "no_response_bytes"},
			{name: "only_100_continue", resp: []byte("HTTP/1.1 100 Continue\r\n\r\n")},
			{name: "incomplete_response_headers", resp: []byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\n")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cCh, dCh, c, d, sv, clk, _, _, resCh, resDone, _ := startSupervised(t, "http1-hung-"+tc.name)
				t0 := time.Date(2026, 12, 27, 10, 15, 0, 0, time.UTC)

				req := []byte("GET /slow HTTP/1.1\r\nHost: api.example:8080\r\n\r\n")
				sv.MarkPendingWork()
				cCh <- fakeconn.Chunk{Bytes: req, ReadAt: t0, WrittenAt: t0, ConnSeq: 1}
				waitConsumed(t, c, int64(len(req)))

				if len(tc.resp) > 0 {
					dCh <- fakeconn.Chunk{Bytes: tc.resp, ReadAt: t0.Add(time.Millisecond), WrittenAt: t0.Add(time.Millisecond), ConnSeq: 2}
					waitConsumed(t, d, int64(len(tc.resp)))
				}

				advanceIdle(t, clk, resDone, 120*time.Second)
				select {
				case res := <-resCh:
					if res.Status != supervisor.StatusHung {
						t.Fatalf("status = %v, want StatusHung", res.Status)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("expected unanswered HTTP/1.1 request to retire as StatusHung")
				}
			})
		}
	})

	t.Run("hang_after_headers_stop_and_client_close", func(t *testing.T) {
		startWithStop := func(t *testing.T, connID string) (
			cCh, dCh chan fakeconn.Chunk,
			c, d *fakeconn.FakeConn,
			sv *supervisor.Supervisor,
			clk *stall.ManualClock,
			pendingCleared *atomic.Int32,
			mgr *syncMock.SyncMockManager,
			recordingDone chan struct{},
			mocks chan *models.Mock,
			resCh chan supervisor.Result,
			resDone chan struct{},
			sess *supervisor.Session,
		) {
			t.Helper()
			cCh = make(chan fakeconn.Chunk, 16)
			dCh = make(chan fakeconn.Chunk, 16)
			local := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9001}
			remote := &net.TCPAddr{IP: net.IPv4(10, 0, 0, 5), Port: 8080}
			c = fakeconn.New(cCh, local, remote)
			d = fakeconn.New(dCh, local, remote)
			clk = &stall.ManualClock{}
			sv = supervisor.New(supervisor.Config{
				Logger:     zap.NewNop(),
				HangBudget: 60 * time.Second,
				Clock:      clk,
			})
			mocks = make(chan *models.Mock, 8)
			pendingCleared = &atomic.Int32{}
			mgr = syncMock.New(nil)
			recordingDone = make(chan struct{})
			h := New(zap.NewNop()).(*HTTP)
			sess = &supervisor.Session{
				ClientStream:  c,
				DestStream:    d,
				Mocks:         mocks,
				Mgr:           mgr,
				RecordingDone: recordingDone,
				Logger:        zap.NewNop(),
				ClientConnID:  connID,
				DestConnID:    connID + "-dst",
				OnPendingCleared: func() {
					pendingCleared.Add(1)
					sv.ClearPendingWork()
				},
			}
			sv.SessionOnAbort = func() {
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
				case <-time.After(2 * time.Second):
					t.Error("supervised parser did not stop cleanly")
				}
			})
			return cCh, dCh, c, d, sv, clk, pendingCleared, mgr, recordingDone, mocks, resCh, resDone, sess
		}

		t.Run("framed_hang_after_headers_emits_open_at_stop_without_blocking", func(t *testing.T) {
			cCh, dCh, c, d, sv, clk, pendingCleared, mgr, recordingDone, mocks, resCh, resDone, _ := startWithStop(t, "http1-hang-after-head-stop")
			t0 := time.Date(2026, 12, 27, 11, 20, 0, 0, time.UTC)

			req := []byte("GET /hang-body HTTP/1.1\r\nHost: api.example:8080\r\n\r\n")
			respHead := []byte("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\nc\r\ndata: ping\n\n\r\n")

			sv.MarkPendingWork()
			cCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, Bytes: req, ReadAt: t0, WrittenAt: t0, ConnSeq: 1}
			waitConsumed(t, c, int64(len(req)))

			beforeClear := pendingCleared.Load()
			dCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, Bytes: respHead, ReadAt: t0.Add(time.Millisecond), WrittenAt: t0.Add(time.Millisecond), ConnSeq: 2}
			waitConsumed(t, d, int64(len(respHead)))
			waitPendingCleared(t, pendingCleared, beforeClear+1)

			advanceIdle(t, clk, resDone, 120*time.Second)
			select {
			case res := <-resCh:
				t.Fatalf("HTTP/1.1 hung-after-headers stream retired early: %+v", res)
			default:
			}

			mgr.NoteStop(t0.Add(125 * time.Second))
			d.NoteCapturedThrough(t0.Add(126 * time.Second))
			close(recordingDone)

			select {
			case m := <-mocks:
				if m == nil || m.Spec.Fault == nil || !m.Spec.Fault.OpenAtStop || !m.Spec.Fault.AfterHead {
					t.Fatalf("expected OpenAtStop+AfterHead mock, got %+v", m)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for HTTP/1.1 OpenAtStop+AfterHead mock at stop")
			}

			close(cCh)
			close(dCh)
			clk.Pass()
			select {
			case res := <-resCh:
				if res.Status != supervisor.StatusOK {
					t.Fatalf("final status = %v, want StatusOK", res.Status)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("HTTP/1.1 parser blocked at recording stop")
			}
		})

		t.Run("hang_after_headers_client_close_records_stopped_reading", func(t *testing.T) {
			cCh, dCh, c, d, sv, clk, pendingCleared, _, _, mocks, resCh, resDone, sess := startWithStop(t, "http1-hang-after-head-client-close")
			t0 := time.Date(2026, 12, 27, 11, 25, 0, 0, time.UTC)

			req := []byte("GET /hang-cl HTTP/1.1\r\nHost: api.example:8080\r\n\r\n")
			respHead := []byte("HTTP/1.1 200 OK\r\nContent-Length: 20\r\n\r\n01234")

			sv.MarkPendingWork()
			cCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, Bytes: req, ReadAt: t0, WrittenAt: t0, ConnSeq: 1}
			waitConsumed(t, c, int64(len(req)))

			beforeClear := pendingCleared.Load()
			dCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, Bytes: respHead, ReadAt: t0.Add(time.Millisecond), WrittenAt: t0.Add(time.Millisecond), ConnSeq: 2}
			waitConsumed(t, d, int64(len(respHead)))
			waitPendingCleared(t, pendingCleared, beforeClear+1)

			advanceIdle(t, clk, resDone, 120*time.Second)
			select {
			case res := <-resCh:
				t.Fatalf("HTTP/1.1 hung-after-headers stream retired early: %+v", res)
			default:
			}

			sess.MarkPeerEndedBy(fakeconn.FromClient, false, supervisor.EndMayBeFault)
			close(cCh)
			close(dCh)
			clk.Pass()

			select {
			case m := <-mocks:
				if m == nil || m.Spec.Fault == nil || m.Spec.Fault.Kind != models.FaultStoppedReading || !m.Spec.Fault.AfterHead || m.Spec.Fault.BodyBytes != 5 || m.Spec.Fault.ContentLength != 20 || !m.Spec.Fault.AppEndedFirst {
					t.Fatalf("expected FaultStoppedReading(AfterHead,5/20,AppEndedFirst), got %+v", m)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for FaultStoppedReading mock on client close")
			}

			select {
			case res := <-resCh:
				if res.Status != supervisor.StatusOK {
					t.Fatalf("final status = %v, want StatusOK", res.Status)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("HTTP/1.1 parser blocked after client close")
			}
		})
	})
}
