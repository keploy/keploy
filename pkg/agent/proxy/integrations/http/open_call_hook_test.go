package http

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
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
	"go.uber.org/zap/zaptest"
)

type chunkSeqGen struct {
	conn   uint64
	client uint64
	dest   uint64
}

func (g *chunkSeqGen) make(dir fakeconn.Direction, body string, ts time.Time) fakeconn.Chunk {
	g.conn++
	var dirSeq uint64
	if dir == fakeconn.FromClient {
		g.client++
		dirSeq = g.client
	} else {
		g.dest++
		dirSeq = g.dest
	}
	return fakeconn.Chunk{
		Dir:       dir,
		ConnSeq:   fakeconn.ConnSeqOf(g.conn),
		SeqNo:     dirSeq,
		Bytes:     []byte(body),
		ReadAt:    ts,
		WrittenAt: ts,
	}
}

type recordingOpenCallObserver struct {
	mu            sync.Mutex
	active        map[*OpenCallRecord]struct{}
	registrations []*OpenCallRecord
	unregistered  int
	onRegister    chan *OpenCallRecord
	onUnregister  chan struct{}
}

func newRecordingOpenCallObserver() *recordingOpenCallObserver {
	return &recordingOpenCallObserver{
		active:       make(map[*OpenCallRecord]struct{}),
		onRegister:   make(chan *OpenCallRecord, 16),
		onUnregister: make(chan struct{}, 16),
	}
}

func (o *recordingOpenCallObserver) RegisterOpenHTTP(rec *OpenCallRecord) func() {
	o.mu.Lock()
	o.active[rec] = struct{}{}
	o.registrations = append(o.registrations, rec)
	o.mu.Unlock()
	select {
	case o.onRegister <- rec:
	default:
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			o.mu.Lock()
			delete(o.active, rec)
			o.unregistered++
			o.mu.Unlock()
			select {
			case o.onUnregister <- struct{}{}:
			default:
			}
		})
	}
}

func (o *recordingOpenCallObserver) activeCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.active)
}

func (o *recordingOpenCallObserver) counts() (regs, unregs, active int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.registrations), o.unregistered, len(o.active)
}

func runOpenHookByteIdenticalScenario(t *testing.T, withHook bool) ([]byte, int, int) {
	t.Helper()
	quietOld := openAtStopAfterHeadQuiet
	openAtStopAfterHeadQuiet = 2 * time.Second
	t.Cleanup(func() { openAtStopAfterHeadQuiet = quietOld })

	base := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	var seq chunkSeqGen
	clientCh := make(chan fakeconn.Chunk, 16)
	destCh := make(chan fakeconn.Chunk, 16)
	localAddr := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 41000}
	remoteAddr := &net.TCPAddr{IP: net.IPv4(198, 51, 100, 20), Port: 8080}
	clientFC := fakeconn.New(clientCh, localAddr, remoteAddr)
	destFC := fakeconn.New(destCh, localAddr, remoteAddr)
	destFC.SetCapturedPast(func(time.Time) (bool, <-chan struct{}) { return true, nil })

	mgr := syncMock.New(zap.NewNop())
	mocksCh := make(chan *models.Mock, 16)
	sess := &supervisor.Session{
		ClientStream: clientFC,
		DestStream:   destFC,
		Mocks:        mocksCh,
		Logger:       zaptest.NewLogger(t),
		ClientConnID: "conn-byte-identical",
		DestConnID:   "dest-byte-identical",
		Mgr:          mgr,
	}

	var obs *recordingOpenCallObserver
	if withHook {
		obs = newRecordingOpenCallObserver()
		sess.SetOpenHTTPObserver(obs)
	}

	h := &HTTP{Logger: zaptest.NewLogger(t)}
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- h.recordV2(context.Background(), sess)
	}()

	// Exchange 1: single-chunk complete response (must never register).
	req1At := base
	clientCh <- seq.make(fakeconn.FromClient, "GET /v1/config HTTP/1.1\r\nHost: cfg.example\r\n\r\n", req1At)
	destCh <- seq.make(fakeconn.FromDest, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok", req1At.Add(50*time.Millisecond))

	// Exchange 2: multi-chunk response that finishes normally before stop
	// (registers on head, updates on chunk 2, unregisters on end).
	req2At := base.Add(1 * time.Second)
	clientCh <- seq.make(fakeconn.FromClient, "GET /v1/items HTTP/1.1\r\nHost: cfg.example\r\n\r\n", req2At)
	destCh <- seq.make(fakeconn.FromDest, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n", req2At.Add(50*time.Millisecond))
	var readerDone chan struct{}
	if obs != nil {
		var rec *OpenCallRecord
		select {
		case rec = <-obs.onRegister:
		case err := <-doneCh:
			t.Fatalf("recordV2 exited before exchange 2 registered: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for exchange 2 registration")
		}
		readerDone = make(chan struct{})
		go func() {
			defer close(readerDone)
			for i := 0; i < 20; i++ {
				_ = rec.LastRead()
				_, _ = rec.BodyPrefix()
				_, _ = rec.Session.EndedAtHole(fakeconn.FromDest)
				_ = rec.Session.IsMockIncomplete()
			}
		}()
	}
	destCh <- seq.make(fakeconn.FromDest, "5\r\nhello\r\n0\r\n\r\n", req2At.Add(100*time.Millisecond))
	if obs != nil {
		select {
		case <-obs.onUnregister:
		case err := <-doneCh:
			t.Fatalf("recordV2 exited before exchange 2 unregistered: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for exchange 2 unregistration")
		}
		select {
		case <-readerDone:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for concurrent observer reader goroutine")
		}
	}

	// Exchange 3: open chunked watch held across recording stop (stop's own
	// OpenAtStop AfterHead hold must still be saved identically).
	req3At := base.Add(2 * time.Second)
	clientCh <- seq.make(fakeconn.FromClient, "GET /v1/watch?watch=true HTTP/1.1\r\nHost: cfg.example\r\n\r\n", req3At)
	destCh <- seq.make(fakeconn.FromDest, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n6\r\nready\n\r\n", req3At.Add(50*time.Millisecond))
	if obs != nil {
		select {
		case <-obs.onRegister:
		case err := <-doneCh:
			t.Fatalf("recordV2 exited before exchange 3 registered: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for exchange 3 registration")
		}
	} else {
		waitMocks := func(n int) {
			deadline := time.After(5 * time.Second)
			for len(mocksCh) < n {
				select {
				case err := <-doneCh:
					t.Fatalf("recordV2 exited early while waiting for %d mocks (got %d): %v", n, len(mocksCh), err)
				case <-deadline:
					t.Fatalf("timed out waiting for %d mocks (got %d)", n, len(mocksCh))
				default:
					time.Sleep(5 * time.Millisecond)
				}
			}
		}
		waitMocks(2)
		deadline := time.Now().Add(5 * time.Second)
		for len(destCh) > 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Trigger recording stop 10s after the watch's last byte (well past the 2s quiet window).
	stopAt := req3At.Add(10 * time.Second)
	sess.SetStopBegunAt(func() time.Time { return stopAt })
	mgr.NoteStop(stopAt)

	deadline := time.After(5 * time.Second)
	for len(mocksCh) < 3 {
		select {
		case err := <-doneCh:
			t.Fatalf("recordV2 exited early before open-at-stop mock (withHook=%v, got %d): %v", withHook, len(mocksCh), err)
		case <-deadline:
			t.Fatalf("timed out waiting for stop-time open-at-stop mock (withHook=%v, got %d)", withHook, len(mocksCh))
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}

	close(clientCh)
	close(destCh)
	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("RecordV2(withHook=%v) returned error: %v", withHook, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("RecordV2(withHook=%v) did not return after stream close", withHook)
	}

	close(mocksCh)
	var mocks []*models.Mock
	for m := range mocksCh {
		// Normalize wall-clock Created (time.Now().Unix()) so comparisons
		// across second boundaries remain strictly deterministic.
		m.Spec.Created = 0
		mocks = append(mocks, m)
	}
	if len(mocks) != 3 {
		t.Fatalf("withHook=%v: emitted %d mocks, want 3", withHook, len(mocks))
	}
	watchMock := mocks[2]
	if watchMock.Spec.Fault == nil || watchMock.Spec.Fault.Kind != models.FaultTimeout || !watchMock.Spec.Fault.OpenAtStop || !watchMock.Spec.Fault.AfterHead {
		t.Fatalf("withHook=%v: third mock fault = %+v, want OpenAtStop AfterHead timeout", withHook, watchMock.Spec.Fault)
	}

	raw, err := json.Marshal(mocks)
	if err != nil {
		t.Fatalf("marshal mocks: %v", err)
	}
	if obs != nil {
		regs, unregs, active := obs.counts()
		if active != 0 {
			t.Fatalf("hook leaked %d active registrations after RecordV2 exit", active)
		}
		return raw, regs, unregs
	}
	return raw, 0, 0
}

func TestOpenCallHookLiveRecordingByteIdenticalAndPreservesOpenAtStop(t *testing.T) {
	offBytes, _, _ := runOpenHookByteIdenticalScenario(t, false)
	onBytes, regs, unregs := runOpenHookByteIdenticalScenario(t, true)

	if !bytes.Equal(offBytes, onBytes) {
		t.Fatalf("live recording output differs with open-call hook enabled:\nOFF: %s\nON:  %s", offBytes, onBytes)
	}
	if regs != 2 || unregs != 2 {
		t.Fatalf("observer registrations=%d unregistrations=%d, want 2 and 2", regs, unregs)
	}
}

func TestOpenCallHookLifecycleMetadataAndUnregisterPaths(t *testing.T) {
	base := time.Date(2026, 6, 15, 11, 0, 0, 0, time.UTC)

	t.Run("partial head, 1xx interim, chunked body updates, and cap", func(t *testing.T) {
		var seq chunkSeqGen
		clientCh := make(chan fakeconn.Chunk, 8)
		destCh := make(chan fakeconn.Chunk, 16)
		localAddr := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 11), Port: 42000}
		remoteAddr := &net.TCPAddr{IP: net.IPv4(198, 51, 100, 21), Port: 9443}
		clientFC := fakeconn.New(clientCh, localAddr, remoteAddr)
		destFC := fakeconn.New(destCh, localAddr, remoteAddr)
		if destFC.IsClosed() {
			t.Fatal("fresh FakeConn reported IsClosed=true")
		}

		obs := newRecordingOpenCallObserver()
		sess := &supervisor.Session{
			ClientStream: clientFC,
			DestStream:   destFC,
			Mocks:        make(chan *models.Mock, 8),
			Logger:       zaptest.NewLogger(t),
			ClientConnID: "conn-meta",
			Opts:         models.OutgoingOptions{TLS: true},
		}
		sess.SetOpenHTTPObserver(obs)

		h := &HTTP{Logger: zaptest.NewLogger(t)}
		doneCh := make(chan error, 1)
		go func() { doneCh <- h.recordV2(context.Background(), sess) }()

		reqAt := base
		clientCh <- seq.make(fakeconn.FromClient, "GET /stream HTTP/1.1\r\nHost: svc.example\r\n\r\n", reqAt)
		// 1xx interim alone must not register.
		destCh <- seq.make(fakeconn.FromDest, "HTTP/1.1 103 Early Hints\r\nLink: </a.css>; rel=preload\r\n\r\n", reqAt.Add(10*time.Millisecond))
		// Partial 200 status/headers (no CRLFCRLF yet) must not register.
		destCh <- seq.make(fakeconn.FromDest, "HTTP/1.1 200 OK\r\nTransfer-Encoding: ", reqAt.Add(20*time.Millisecond))
		time.Sleep(20 * time.Millisecond)
		if regs, _, _ := obs.counts(); regs != 0 {
			t.Fatalf("registered %d calls before final head was complete, want 0", regs)
		}

		// Finish final response head with initial chunked bytes.
		headAt := reqAt.Add(30 * time.Millisecond)
		destCh <- seq.make(fakeconn.FromDest, "chunked\r\n\r\n5\r\nfirst\r\n", headAt)
		var rec *OpenCallRecord
		select {
		case rec = <-obs.onRegister:
		case err := <-doneCh:
			t.Fatalf("recordV2 exited before registration: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for registration after response head completed")
		}
		if rec.StatusCode != 200 || !rec.Chunked || rec.HasContentLength || rec.ContentLength != -1 {
			t.Fatalf("unexpected framing metadata: status=%d chunked=%v hasCL=%v cl=%d", rec.StatusCode, rec.Chunked, rec.HasContentLength, rec.ContentLength)
		}
		if !rec.TLS || rec.DestPort != 9443 || rec.ConnID != "conn-meta" || !rec.ReqTimestamp.Equal(reqAt) {
			t.Fatalf("unexpected connection metadata: tls=%v port=%d connID=%q reqTs=%v", rec.TLS, rec.DestPort, rec.ConnID, rec.ReqTimestamp)
		}
		if !rec.LastRead().Equal(headAt) {
			t.Fatalf("LastRead = %v, want %v", rec.LastRead(), headAt)
		}
		if body, trunc := rec.BodyPrefix(); string(body) != "5\r\nfirst\r\n" || trunc {
			t.Fatalf("initial BodyPrefix = (%q, %v), want (%q, false)", string(body), trunc, "5\r\nfirst\r\n")
		}

		chunk2At := reqAt.Add(2 * time.Second)
		bigPayload := strings.Repeat("a", openCallBodyPrefixCap+128)
		chunk2 := "10080\r\n" + bigPayload + "\r\n"
		destCh <- seq.make(fakeconn.FromDest, chunk2, chunk2At)
		deadline := time.Now().Add(3 * time.Second)
		for !rec.LastRead().Equal(chunk2At) && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if !rec.LastRead().Equal(chunk2At) {
			t.Fatalf("LastRead after chunk 2 = %v, want %v", rec.LastRead(), chunk2At)
		}
		body, trunc := rec.BodyPrefix()
		if len(body) != openCallBodyPrefixCap || !trunc {
			t.Fatalf("BodyPrefix after overflow = (len=%d, trunc=%v), want (%d, true)", len(body), trunc, openCallBodyPrefixCap)
		}

		close(clientCh)
		close(destCh)
		select {
		case <-obs.onUnregister:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for unregister on EOF")
		}
		select {
		case err := <-doneCh:
			_ = err
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for recordV2 exit on truncated chunked EOF")
		}
		if obs.activeCount() != 0 {
			t.Fatalf("activeCount = %d after EOF, want 0", obs.activeCount())
		}
		_ = destFC.Close()
		if !destFC.IsClosed() {
			t.Fatal("closed FakeConn reported IsClosed=false")
		}
	})

	t.Run("dual Transfer-Encoding chunked and Content-Length flags HasContentLength", func(t *testing.T) {
		var seq chunkSeqGen
		clientCh := make(chan fakeconn.Chunk, 4)
		destCh := make(chan fakeconn.Chunk, 4)
		obs := newRecordingOpenCallObserver()
		sess := &supervisor.Session{
			ClientStream: fakeconn.New(clientCh, nil, nil),
			DestStream:   fakeconn.New(destCh, nil, nil),
			Mocks:        make(chan *models.Mock, 4),
			Logger:       zaptest.NewLogger(t),
			ClientConnID: "conn-dual",
		}
		sess.SetOpenHTTPObserver(obs)
		h := &HTTP{Logger: zaptest.NewLogger(t)}
		doneCh := make(chan error, 1)
		go func() { doneCh <- h.recordV2(context.Background(), sess) }()

		clientCh <- seq.make(fakeconn.FromClient, "GET /dual HTTP/1.1\r\nHost: svc.example\r\n\r\n", base)
		destCh <- seq.make(fakeconn.FromDest, "HTTP/1.1 200 OK\r\nContent-Length: 42\r\nTransfer-Encoding: chunked\r\n\r\n", base.Add(10*time.Millisecond))
		var rec *OpenCallRecord
		select {
		case rec = <-obs.onRegister:
		case err := <-doneCh:
			t.Fatalf("recordV2 exited before registering dual-header call: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for dual-header registration")
		}
		if !rec.Chunked || !rec.HasContentLength || rec.ContentLength != -1 {
			t.Fatalf("dual header flags = (chunked=%v hasCL=%v cl=%d), want (true, true, -1)", rec.Chunked, rec.HasContentLength, rec.ContentLength)
		}
		destCh <- seq.make(fakeconn.FromDest, "0\r\n\r\n", base.Add(20*time.Millisecond))
		select {
		case <-obs.onUnregister:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for dual-header unregistration")
		}
		close(clientCh)
		close(destCh)
		select {
		case err := <-doneCh:
			if err != nil {
				t.Fatalf("RecordV2 returned %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for dual-header recordV2 exit")
		}
	})

	t.Run("head-only responses (204, HEAD, 101) never register", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			req  string
			resp string
		}{
			{"204", "GET /empty HTTP/1.1\r\nHost: svc.example\r\n\r\n", "HTTP/1.1 204 No Content\r\n\r\n"},
			{"HEAD", "HEAD /meta HTTP/1.1\r\nHost: svc.example\r\n\r\n", "HTTP/1.1 200 OK\r\nContent-Length: 999\r\n\r\n"},
			{"101", "GET /ws HTTP/1.1\r\nHost: svc.example\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n", "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var seq chunkSeqGen
				clientCh := make(chan fakeconn.Chunk, 4)
				destCh := make(chan fakeconn.Chunk, 4)
				obs := newRecordingOpenCallObserver()
				sess := &supervisor.Session{
					ClientStream: fakeconn.New(clientCh, nil, nil),
					DestStream:   fakeconn.New(destCh, nil, nil),
					Mocks:        make(chan *models.Mock, 4),
					Logger:       zaptest.NewLogger(t),
					ClientConnID: "conn-" + tc.name,
				}
				sess.SetOpenHTTPObserver(obs)
				h := &HTTP{Logger: zaptest.NewLogger(t)}
				doneCh := make(chan error, 1)
				go func() { doneCh <- h.recordV2(context.Background(), sess) }()

				clientCh <- seq.make(fakeconn.FromClient, tc.req, base)
				destCh <- seq.make(fakeconn.FromDest, tc.resp, base.Add(time.Millisecond))
				close(clientCh)
				close(destCh)
				select {
				case err := <-doneCh:
					if err != nil {
						t.Fatalf("RecordV2(%s) returned %v", tc.name, err)
					}
				case <-time.After(3 * time.Second):
					t.Fatalf("timed out waiting for RecordV2(%s) exit", tc.name)
				}
				if regs, _, _ := obs.counts(); regs != 0 {
					t.Fatalf("%s registered %d times, want 0", tc.name, regs)
				}
			})
		}
	})

	t.Run("observer precedence and typed-nil rejection", func(t *testing.T) {
		var sessHits, defHits atomic.Int32
		mk := func(c *atomic.Int32) OpenCallObserver {
			return openCallObserverFunc(func(*OpenCallRecord) func() {
				c.Add(1)
				return func() {}
			})
		}
		h := &HTTP{Logger: zap.NewNop()}
		sess := &supervisor.Session{}

		var typedNil *recordingOpenCallObserver
		SetDefaultOpenCallObserver(typedNil)
		t.Cleanup(func() { SetDefaultOpenCallObserver(nil) })
		if got := h.openCallObserverFor(sess); got != nil {
			t.Fatalf("typed-nil default observer resolved to %T, want nil", got)
		}
		sess.SetOpenHTTPObserver(typedNil)
		if got := h.openCallObserverFor(sess); got != nil {
			t.Fatalf("typed-nil session observer resolved to %T, want nil", got)
		}

		SetDefaultOpenCallObserver(mk(&defHits))

		h.openCallObserverFor(sess).RegisterOpenHTTP(&OpenCallRecord{})
		if defHits.Load() != 1 {
			t.Fatalf("default hits = %d, want 1", defHits.Load())
		}

		sess.SetOpenHTTPObserver(mk(&sessHits))
		h.openCallObserverFor(sess).RegisterOpenHTTP(&OpenCallRecord{})
		if sessHits.Load() != 1 || defHits.Load() != 1 {
			t.Fatalf("session=%d default=%d, want 1 and 1", sessHits.Load(), defHits.Load())
		}
		sess.SetOpenHTTPObserver(nil)
		if sess.OpenHTTPObserver() != nil {
			t.Fatal("clearing Session.SetOpenHTTPObserver(nil) did not return nil")
		}
	})
}

func TestOpenCallHookContainsObserverPanic(t *testing.T) {
	base := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name string
		obs  OpenCallObserver
	}{
		{
			name: "panic in RegisterOpenHTTP",
			obs: openCallObserverFunc(func(*OpenCallRecord) func() {
				panic("observer register boom")
			}),
		},
		{
			name: "panic in unregister",
			obs: openCallObserverFunc(func(*OpenCallRecord) func() {
				return func() { panic("observer unregister boom") }
			}),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seq chunkSeqGen
			clientCh := make(chan fakeconn.Chunk, 8)
			destCh := make(chan fakeconn.Chunk, 8)
			mocksCh := make(chan *models.Mock, 8)
			sess := &supervisor.Session{
				ClientStream: fakeconn.New(clientCh, nil, nil),
				DestStream:   fakeconn.New(destCh, nil, nil),
				Mocks:        mocksCh,
				Logger:       zaptest.NewLogger(t),
				ClientConnID: "conn-panic",
			}
			sess.SetOpenHTTPObserver(tc.obs)

			h := &HTTP{Logger: zaptest.NewLogger(t)}
			doneCh := make(chan error, 1)
			go func() { doneCh <- h.recordV2(context.Background(), sess) }()

			// Exchange 1 triggers registration (and unregister on completion).
			clientCh <- seq.make(fakeconn.FromClient, "GET /first HTTP/1.1\r\nHost: svc.example\r\n\r\n", base)
			destCh <- seq.make(fakeconn.FromDest, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n", base.Add(10*time.Millisecond))
			destCh <- seq.make(fakeconn.FromDest, "5\r\nhello\r\n0\r\n\r\n", base.Add(20*time.Millisecond))

			// Exchange 2 on the same keep-alive connection must still be recorded.
			clientCh <- seq.make(fakeconn.FromClient, "GET /second HTTP/1.1\r\nHost: svc.example\r\n\r\n", base.Add(100*time.Millisecond))
			destCh <- seq.make(fakeconn.FromDest, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok", base.Add(110*time.Millisecond))

			close(clientCh)
			close(destCh)
			select {
			case err := <-doneCh:
				if err != nil {
					t.Fatalf("recordV2 returned error after observer panic: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for recordV2 exit after observer panic")
			}
			close(mocksCh)
			var got []*models.Mock
			for m := range mocksCh {
				got = append(got, m)
			}
			if len(got) != 2 {
				t.Fatalf("recorded %d mocks after observer panic, want 2", len(got))
			}
			if got[0].Spec.HTTPReq.URL != "/first" || got[1].Spec.HTTPReq.URL != "/second" {
				t.Fatalf("recorded URLs = [%q, %q], want [/first, /second]", got[0].Spec.HTTPReq.URL, got[1].Spec.HTTPReq.URL)
			}
		})
	}
}

type openCallObserverFunc func(*OpenCallRecord) func()

func (f openCallObserverFunc) RegisterOpenHTTP(rec *OpenCallRecord) func() { return f(rec) }
