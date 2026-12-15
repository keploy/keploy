package http

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

var errTestSpillCap = errors.New("test spill cap exceeded")

type testTempBodySpill struct {
	mu          sync.Mutex
	f           *os.File
	size        int64
	maxBytes    int64
	closed      *atomic.Int64
	onWrite     func(total int64)
	onWriteFail func()
}

func (s *testTempBodySpill) Write(p []byte) (int, error) {
	s.mu.Lock()
	if s.f == nil {
		s.mu.Unlock()
		return 0, os.ErrClosed
	}
	if s.maxBytes > 0 && int64(len(p)) > s.maxBytes-s.size {
		cb := s.onWriteFail
		s.mu.Unlock()
		if cb != nil {
			cb()
		}
		return 0, errTestSpillCap
	}
	n, err := s.f.WriteAt(p, s.size)
	s.size += int64(n)
	total := s.size
	cb := s.onWrite
	s.mu.Unlock()
	if err == nil && cb != nil {
		cb(total)
	}
	return n, err
}

func (s *testTempBodySpill) ReadAt(p []byte, off int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil {
		return 0, os.ErrClosed
	}
	if off < 0 {
		return 0, os.ErrInvalid
	}
	if len(p) == 0 {
		if off >= s.size {
			return 0, io.EOF
		}
		return 0, nil
	}
	if off >= s.size {
		return 0, io.EOF
	}
	shortEOF := false
	if rem := s.size - off; int64(len(p)) > rem {
		p = p[:rem]
		shortEOF = true
	}
	n, err := s.f.ReadAt(p, off)
	if err == nil && shortEOF {
		return n, io.EOF
	}
	return n, err
}

func (s *testTempBodySpill) Size() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.size
}

func (s *testTempBodySpill) Close() error {
	s.mu.Lock()
	f := s.f
	s.f = nil
	closed := s.closed
	s.mu.Unlock()
	if f != nil {
		if closed != nil {
			closed.Add(1)
		}
		return f.Close()
	}
	return nil
}

func newTestTempBodySpillOpener(t *testing.T, maxBytes int64) (supervisor.BodySpillOpener, *atomic.Int64) {
	t.Helper()
	dir := t.TempDir()
	var opened atomic.Int64
	opener := func() (supervisor.BodySpill, error) {
		f, err := os.CreateTemp(dir, "body-*.spill")
		if err != nil {
			return nil, err
		}
		opened.Add(1)
		return &testTempBodySpill{f: f, maxBytes: maxBytes}, nil
	}
	return opener, &opened
}

func TestRecordV2LargeHTTP1ResponseSpillBoundedMemoryAndKeepAlive(t *testing.T) {
	const (
		bodySize  = 80 << 20
		chunkSize = 64 << 10
	)
	clientCh := make(chan fakeconn.Chunk, 8)
	destCh := make(chan fakeconn.Chunk, 8)
	cFake := fakeconn.New(clientCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 51000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80})
	dFake := fakeconn.New(destCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 51000}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80})

	opener, opened := newTestTempBodySpillOpener(t, 0)
	mocks := make(chan *models.Mock, 4)
	sess := &supervisor.Session{
		ClientStream: cFake,
		DestStream:   dFake,
		Mocks:        mocks,
		Logger:       zap.NewNop(),
		ClientConnID: "large-cl",
		DestConnID:   "large-cl-dst",
		Ctx:          supervisor.WithBodySpillOpener(context.Background(), opener),
	}
	h := New(zap.NewNop()).(*HTTP)

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	wantHasher := sha256.New()
	var midHeap int64
	doneProd := make(chan struct{})
	var prodWG sync.WaitGroup
	prodWG.Add(1)
	t.Cleanup(func() {
		close(doneProd)
		prodWG.Wait()
	})
	send := func(ch chan<- fakeconn.Chunk, c fakeconn.Chunk) bool {
		select {
		case ch <- c:
			return true
		case <-doneProd:
			return false
		}
	}
	go func() {
		defer prodWG.Done()
		defer close(clientCh)
		defer close(destCh)
		now := time.Now()
		if !send(clientCh, fakeconn.Chunk{
			Dir:       fakeconn.FromClient,
			ConnSeq:   1,
			Bytes:     []byte("POST /v1/boot/config HTTP/1.1\r\nHost: 10.0.0.2:80\r\nContent-Length: 2\r\n\r\n{}"),
			ReadAt:    now,
			WrittenAt: now,
			SeqNo:     1,
		}) {
			return
		}
		head := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", bodySize)
		if !send(destCh, fakeconn.Chunk{
			Dir:       fakeconn.FromDest,
			ConnSeq:   2,
			Bytes:     []byte(head),
			ReadAt:    now.Add(time.Millisecond),
			WrittenAt: now.Add(time.Millisecond),
			SeqNo:     1,
		}) {
			return
		}
		rem := bodySize
		seq := uint64(2)
		for rem > 0 {
			n := min(rem, chunkSize)
			buf := bytes.Repeat([]byte{byte('a' + (seq % 26))}, n)
			wantHasher.Write(buf)
			if !send(destCh, fakeconn.Chunk{
				Dir:       fakeconn.FromDest,
				ConnSeq:   2,
				Bytes:     buf,
				ReadAt:    now.Add(2 * time.Millisecond),
				WrittenAt: now.Add(2 * time.Millisecond),
				SeqNo:     seq,
			}) {
				return
			}
			seq++
			rem -= n
			if rem == bodySize/2 {
				runtime.GC()
				var mid runtime.MemStats
				runtime.ReadMemStats(&mid)
				midHeap = int64(mid.HeapAlloc) - int64(before.HeapAlloc)
			}
		}
		// Follow-up keep-alive exchange on the SAME connection after the 80 MiB body.
		if !send(clientCh, fakeconn.Chunk{
			Dir:       fakeconn.FromClient,
			ConnSeq:   3,
			Bytes:     []byte("GET /v1/boot/followup HTTP/1.1\r\nHost: 10.0.0.2:80\r\n\r\n"),
			ReadAt:    now.Add(5 * time.Millisecond),
			WrittenAt: now.Add(5 * time.Millisecond),
			SeqNo:     2,
		}) {
			return
		}
		send(destCh, fakeconn.Chunk{
			Dir:       fakeconn.FromDest,
			ConnSeq:   4,
			Bytes:     []byte("HTTP/1.1 200 OK\r\nContent-Length: 9\r\n\r\nfollowup!"),
			ReadAt:    now.Add(6 * time.Millisecond),
			WrittenAt: now.Add(6 * time.Millisecond),
			SeqNo:     seq,
		})
	}()

	if err := h.recordV2(context.Background(), sess); err != nil {
		t.Fatalf("recordV2: %v", err)
	}
	prodWG.Wait()
	if opened.Load() == 0 {
		t.Fatal("expected BodySpillOpener to be invoked")
	}
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	totalAllocDelta := after.TotalAlloc - before.TotalAlloc
	t.Logf("midHeapDelta=%d MiB totalAllocDelta=%d MiB", midHeap>>20, totalAllocDelta>>20)
	if midHeap > 24<<20 {
		t.Fatalf("mid-stream HeapAlloc delta = %d MiB, want <= 24 MiB", midHeap>>20)
	}
	if totalAllocDelta > 260<<20 {
		t.Fatalf("TotalAlloc delta = %d MiB, want <= 260 MiB", totalAllocDelta>>20)
	}

	close(mocks)
	var got []*models.Mock
	for m := range mocks {
		got = append(got, m)
	}
	if len(got) != 2 {
		t.Fatalf("got %d mocks, want 2", len(got))
	}
	if len(got[0].Spec.HTTPResp.Body) != bodySize {
		t.Fatalf("mock[0] body len = %d, want %d", len(got[0].Spec.HTTPResp.Body), bodySize)
	}
	gotHash := sha256.Sum256([]byte(got[0].Spec.HTTPResp.Body))
	if hex.EncodeToString(gotHash[:]) != hex.EncodeToString(wantHasher.Sum(nil)) {
		t.Fatal("mock[0] 80 MiB body sha256 mismatch")
	}
	if got[1].Spec.HTTPResp.Body != "followup!" || !strings.HasSuffix(got[1].Spec.HTTPReq.URL, "/v1/boot/followup") {
		t.Fatalf("mock[1] = (%q, %q), want (/v1/boot/followup, followup!)", got[1].Spec.HTTPReq.URL, got[1].Spec.HTTPResp.Body)
	}
}

func TestRecordV2LargeSpilledChunkedAndGzipKeepAlive(t *testing.T) {
	origThresh := largeRespSpillThreshold
	largeRespSpillThreshold = 32 << 10 // 32 KiB threshold for fast chunked+gzip spill test
	t.Cleanup(func() { largeRespSpillThreshold = origThresh })

	// Use pseudo-random incompressible data so the gzipped wire body exceeds
	// the 32 KiB spill threshold and actually streams through BodySpill.
	plain := make([]byte, 64<<10)
	var rng uint64 = 0x517cc1b727220a95
	for i := range plain {
		rng ^= rng << 13
		rng ^= rng >> 7
		rng ^= rng << 17
		plain[i] = byte(rng)
	}
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	if _, err := gw.Write(plain); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	gzBytes := gzBuf.Bytes()

	// Build a chunked wire body with trailing next-response bytes packed into
	// the SAME final chunk to prove exact keep-alive boundary consumption!
	var wire bytes.Buffer
	wire.WriteString("HTTP/1.1 200 OK\r\nContent-Encoding: gzip\r\nTransfer-Encoding: chunked\r\n\r\n")
	for off := 0; off < len(gzBytes); {
		n := min(len(gzBytes)-off, 4096)
		fmt.Fprintf(&wire, "%x\r\n", n)
		wire.Write(gzBytes[off : off+n])
		wire.WriteString("\r\n")
		off += n
	}
	wire.WriteString("0\r\n\r\n")
	secondResp := []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
	wire.Write(secondResp)

	clientCh := make(chan fakeconn.Chunk, 8)
	destCh := make(chan fakeconn.Chunk, 8)
	cFake := fakeconn.New(clientCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 51001}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80})
	dFake := fakeconn.New(destCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 51001}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80})

	opener, opened := newTestTempBodySpillOpener(t, 0)
	mocks := make(chan *models.Mock, 4)
	sess := &supervisor.Session{
		ClientStream: cFake,
		DestStream:   dFake,
		Mocks:        mocks,
		Logger:       zap.NewNop(),
		ClientConnID: "large-chunked-gzip",
		DestConnID:   "large-chunked-gzip-dst",
		Ctx:          supervisor.WithBodySpillOpener(context.Background(), opener),
	}
	h := New(zap.NewNop()).(*HTTP)

	doneProd := make(chan struct{})
	var prodWG sync.WaitGroup
	prodWG.Add(1)
	t.Cleanup(func() {
		close(doneProd)
		prodWG.Wait()
	})
	send := func(ch chan<- fakeconn.Chunk, c fakeconn.Chunk) bool {
		select {
		case ch <- c:
			return true
		case <-doneProd:
			return false
		}
	}
	go func() {
		defer prodWG.Done()
		defer close(clientCh)
		defer close(destCh)
		now := time.Now()
		if !send(clientCh, fakeconn.Chunk{
			Dir:       fakeconn.FromClient,
			ConnSeq:   1,
			Bytes:     []byte("POST /v1/chunked HTTP/1.1\r\nHost: api.internal:80\r\nContent-Length: 0\r\n\r\n"),
			ReadAt:    now,
			WrittenAt: now,
			SeqNo:     1,
		}) {
			return
		}
		raw := wire.Bytes()
		seq := uint64(1)
		for off := 0; off < len(raw); {
			n := min(len(raw)-off, 10000)
			if !send(destCh, fakeconn.Chunk{
				Dir:       fakeconn.FromDest,
				ConnSeq:   2,
				Bytes:     append([]byte(nil), raw[off:off+n]...),
				ReadAt:    now.Add(time.Millisecond),
				WrittenAt: now.Add(time.Millisecond),
				SeqNo:     seq,
			}) {
				return
			}
			seq++
			off += n
		}
		// Pipelined second request (ConnSeq 1 <= response ConnSeq 2) so the
		// trailing second response packed into the final chunk of response 1
		// is legitimately captured after request 2 and proves exact mid-chunk
		// chunked-body boundary consumption.
		send(clientCh, fakeconn.Chunk{
			Dir:       fakeconn.FromClient,
			ConnSeq:   1,
			Bytes:     []byte("GET /v1/next HTTP/1.1\r\nHost: api.internal:80\r\n\r\n"),
			ReadAt:    now.Add(2 * time.Millisecond),
			WrittenAt: now.Add(2 * time.Millisecond),
			SeqNo:     2,
		})
	}()

	if err := h.recordV2(context.Background(), sess); err != nil {
		t.Fatalf("recordV2: %v", err)
	}
	prodWG.Wait()
	if opened.Load() == 0 {
		t.Fatal("expected BodySpillOpener to be invoked for spilled chunked+gzip response")
	}
	close(mocks)
	var got []*models.Mock
	for m := range mocks {
		got = append(got, m)
	}
	if len(got) != 2 {
		t.Fatalf("got %d mocks, want 2", len(got))
	}
	if got[0].Spec.HTTPResp.Body != string(plain) {
		t.Fatalf("mock[0] decoded chunked+gzip len=%d, want %d", len(got[0].Spec.HTTPResp.Body), len(plain))
	}
	if got[1].Spec.HTTPResp.Body != "ok" || !strings.HasSuffix(got[1].Spec.HTTPReq.URL, "/v1/next") {
		t.Fatalf("mock[1] = (%q, %q), want (/v1/next, ok)", got[1].Spec.HTTPReq.URL, got[1].Spec.HTTPResp.Body)
	}
}

func TestRecordV2NoOpenerLargeResponseStaysInRAMAndKeepAlive(t *testing.T) {
	origThresh := largeRespSpillThreshold
	largeRespSpillThreshold = 8 << 10
	t.Cleanup(func() { largeRespSpillThreshold = origThresh })

	ls := newLeftOutSession(t)
	body := bytes.Repeat([]byte("R"), 64<<10)
	t0 := time.Date(2026, 12, 10, 1, 0, 0, 0, time.UTC)

	var prodWG sync.WaitGroup
	prodWG.Add(1)
	go func() {
		defer prodWG.Done()
		defer ls.closeReq()
		defer ls.closeResp()
		ls.sendReq([]byte("GET /big-ram HTTP/1.1\r\nHost: ram.local\r\n\r\n"), t0, t0)
		ls.sendResp([]byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n", len(body))), t0.Add(time.Millisecond), t0.Add(time.Millisecond))
		ls.sendResp(body, t0.Add(2*time.Millisecond), t0.Add(2*time.Millisecond))
		ls.sendReq([]byte("GET /after-ram HTTP/1.1\r\nHost: ram.local\r\n\r\n"), t0.Add(3*time.Millisecond), t0.Add(3*time.Millisecond))
		ls.sendResp([]byte("HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nalive"), t0.Add(4*time.Millisecond), t0.Add(4*time.Millisecond))
	}()

	if err := ls.h.recordV2(context.Background(), ls.sess); err != nil {
		t.Fatalf("recordV2 without opener: %v", err)
	}
	prodWG.Wait()
	close(ls.mocks)
	var got []*models.Mock
	for m := range ls.mocks {
		got = append(got, m)
	}
	if len(got) != 2 {
		t.Fatalf("got %d mocks, want 2 (no opener must stay in RAM and keep recording)", len(got))
	}
	if len(got[0].Spec.HTTPResp.Body) != len(body) {
		t.Fatalf("mock[0] len = %d, want %d", len(got[0].Spec.HTTPResp.Body), len(body))
	}
	if got[1].Spec.HTTPResp.Body != "alive" || !strings.HasSuffix(got[1].Spec.HTTPReq.URL, "/after-ram") {
		t.Fatalf("mock[1] = (%q, %q), want (/after-ram, alive)", got[1].Spec.HTTPReq.URL, got[1].Spec.HTTPResp.Body)
	}
	if ls.mgr.MocksLeftOut() != 0 {
		t.Fatalf("MocksLeftOut = %d, want 0", ls.mgr.MocksLeftOut())
	}
}

func TestRecordV2SpillWriteFailureDrainsAndKeepsConnection(t *testing.T) {
	origThresh := largeRespSpillThreshold
	largeRespSpillThreshold = 4 << 10
	t.Cleanup(func() { largeRespSpillThreshold = origThresh })

	buildChunked := func(payload []byte, chunkSz int) []byte {
		var b bytes.Buffer
		for off := 0; off < len(payload); off += chunkSz {
			end := min(off+chunkSz, len(payload))
			fmt.Fprintf(&b, "%x\r\n", end-off)
			b.Write(payload[off:end])
			b.WriteString("\r\n")
		}
		b.WriteString("0\r\n\r\n")
		return b.Bytes()
	}

	payload := bytes.Repeat([]byte("S"), 32<<10)

	cases := []struct {
		name           string
		chunked        bool
		closeDelimited bool
		cutAfterBytes  int
		failSecondOpen bool
		packNextResp   bool
		expectFollowUp bool
	}{
		{name: "content-length-write-limit", chunked: false, expectFollowUp: true},
		{name: "chunked-write-limit-packed-next", chunked: true, packNextResp: true, expectFollowUp: true},
		{name: "scratch-spill-unchunk-limit", chunked: true, failSecondOpen: true, expectFollowUp: true},
		{name: "close-delimited-mid", closeDelimited: true, expectFollowUp: false},
		{name: "content-length-cut-after-fail", cutAfterBytes: 12 << 10, expectFollowUp: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ls := newLeftOutSession(t)
			dir := t.TempDir()
			var opened, closed atomic.Int64
			opener := func() (supervisor.BodySpill, error) {
				n := opened.Add(1)
				f, err := os.CreateTemp(dir, "spill-*.bin")
				if err != nil {
					return nil, err
				}
				var capBytes int64
				if tc.failSecondOpen {
					if n >= 2 {
						capBytes = 2 << 10 // fail the scratch unchunk spill in readResponseBodyExact
					}
				} else {
					capBytes = 6 << 10 // fail mid-body write
				}
				return &testTempBodySpill{f: f, maxBytes: capBytes, closed: &closed}, nil
			}
			ls.sess.Ctx = supervisor.WithBodySpillOpener(context.Background(), opener)

			t0 := time.Date(2026, 12, 10, 1, 5, 0, 0, time.UTC)
			var respWire []byte
			switch {
			case tc.chunked:
				respWire = append([]byte("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n"), buildChunked(payload, 4096)...)
			case tc.closeDelimited:
				respWire = append([]byte("HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n"), payload...)
			case tc.cutAfterBytes > 0:
				respWire = append([]byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n", len(payload))), payload[:tc.cutAfterBytes]...)
			default:
				respWire = append([]byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n", len(payload))), payload...)
			}
			followResp := []byte("HTTP/1.1 200 OK\r\nContent-Length: 9\r\n\r\nkept-conn")
			if tc.packNextResp {
				respWire = append(respWire, followResp...)
			}

			var prodWG sync.WaitGroup
			prodWG.Add(1)
			go func() {
				defer prodWG.Done()
				defer ls.closeReq()
				defer ls.closeResp()
				ls.sendReq([]byte("GET /overspill HTTP/1.1\r\nHost: spill.local\r\n\r\n"), t0, t0)
				if tc.packNextResp {
					// Pipelined request before the packed trailing response so ConnSeq orders req2 <= resp2.
					ls.sendReq([]byte("GET /after-spill-fail HTTP/1.1\r\nHost: spill.local\r\n\r\n"), t0.Add(time.Millisecond), t0.Add(time.Millisecond))
				}
				for off := 0; off < len(respWire); off += 4096 {
					end := min(off+4096, len(respWire))
					at := t0.Add(time.Duration(off/4096+2) * time.Millisecond)
					ls.sendResp(append([]byte(nil), respWire[off:end]...), at, at)
				}
				if tc.closeDelimited {
					ls.sess.MarkPeerEnded(fakeconn.FromDest, false)
				}
				if tc.expectFollowUp && !tc.packNextResp {
					ls.sendReq([]byte("GET /after-spill-fail HTTP/1.1\r\nHost: spill.local\r\n\r\n"), t0.Add(50*time.Millisecond), t0.Add(50*time.Millisecond))
					ls.sendResp(followResp, t0.Add(51*time.Millisecond), t0.Add(51*time.Millisecond))
				}
			}()

			err := ls.h.recordV2(context.Background(), ls.sess)
			prodWG.Wait()
			if err != nil {
				t.Fatalf("recordV2 returned error %v; spill failure must drain and keep connection alive", err)
			}
			close(ls.mocks)
			var got []*models.Mock
			for m := range ls.mocks {
				got = append(got, m)
			}
			if tc.expectFollowUp {
				if len(got) != 1 {
					t.Fatalf("got %d mocks, want 1 (only the follow-up exchange)", len(got))
				}
				if got[0].Spec.HTTPResp.Body != "kept-conn" || !strings.HasSuffix(got[0].Spec.HTTPReq.URL, "/after-spill-fail") {
					t.Fatalf("follow-up mock = (%q, %q), want (/after-spill-fail, kept-conn)", got[0].Spec.HTTPReq.URL, got[0].Spec.HTTPResp.Body)
				}
			} else if len(got) != 0 {
				t.Fatalf("got %d mocks, want 0 (stream ended after spill failure)", len(got))
			}
			if ls.mgr.MocksLeftOut() != 1 {
				t.Fatalf("MocksLeftOut = %d, want 1", ls.mgr.MocksLeftOut())
			}
			if opened.Load() == 0 || opened.Load() != closed.Load() {
				t.Fatalf("spill leak: opened=%d closed=%d", opened.Load(), closed.Load())
			}
			foundSpillReason := false
			for _, entry := range ls.logs.All() {
				for _, f := range entry.Context {
					if f.Key == "reason" {
						if strings.Contains(f.String, "http decode error") {
							t.Fatalf("spill failure misreported as decode error: %q", f.String)
						}
						if strings.Contains(f.String, supervisor.LeftOutBodySpillFailed) {
							foundSpillReason = true
						}
					}
				}
			}
			if !foundSpillReason {
				t.Fatalf("expected ReportLeftOut reason containing %q", supervisor.LeftOutBodySpillFailed)
			}
		})
	}
}

func TestRecordV2InheritsSessionBodySpillOpener(t *testing.T) {
	origThresh := largeRespSpillThreshold
	largeRespSpillThreshold = 16 << 10
	t.Cleanup(func() { largeRespSpillThreshold = origThresh })

	opened := 0
	sessCtx := supervisor.WithBodySpillOpener(context.Background(), func() (supervisor.BodySpill, error) {
		opened++
		return nil, nil // keep in memory, proving custom opener ran
	})

	clientCh := make(chan fakeconn.Chunk, 2)
	destCh := make(chan fakeconn.Chunk, 2)
	cFake := fakeconn.New(clientCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 51002}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80})
	dFake := fakeconn.New(destCh, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 51002}, &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 80})

	mocks := make(chan *models.Mock, 2)
	sess := &supervisor.Session{
		ClientStream: cFake,
		DestStream:   dFake,
		Mocks:        mocks,
		Logger:       zap.NewNop(),
		ClientConnID: "inherit-opener",
		DestConnID:   "inherit-opener-dst",
		Ctx:          sessCtx,
	}
	h := New(zap.NewNop()).(*HTTP)

	body := bytes.Repeat([]byte("z"), 32<<10)
	now := time.Now()
	clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 1, Bytes: []byte("GET /big HTTP/1.1\r\nHost: x\r\n\r\n"), ReadAt: now, WrittenAt: now, SeqNo: 1}
	destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 2, Bytes: append([]byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n", len(body))), body...), ReadAt: now, WrittenAt: now, SeqNo: 1}
	close(clientCh)
	close(destCh)

	// Pass unwrapped context.Background() to recordV2; opener on sess.Ctx MUST still run.
	if err := h.recordV2(context.Background(), sess); err != nil {
		t.Fatalf("recordV2: %v", err)
	}
	if opened != 1 {
		t.Fatalf("session BodySpillOpener called %d times, want 1", opened)
	}
}

func TestHasDigestHeaderCoversAmzCRC32(t *testing.T) {
	hdr := http.Header{}
	hdr.Set("X-Amz-Crc32", "123456")
	if !hasDigestHeader(hdr) {
		t.Fatal("hasDigestHeader missed X-Amz-Crc32")
	}
	plain := http.Header{}
	plain.Set("Content-Type", "application/json")
	if hasDigestHeader(plain) {
		t.Fatal("hasDigestHeader false positive on Content-Type")
	}
}

func TestOpenAtStopAfterHeadWithSpillReportsPartialBody(t *testing.T) {
	sess := &supervisor.Session{}
	sess.MarkPeerEndedBy(fakeconn.FromClient, false, supervisor.EndAtStop)
	now := time.Now()
	req := []byte("GET /big HTTP/1.1\r\nHost: x\r\n\r\n")
	headOnly := []byte("HTTP/1.1 200 OK\r\nContent-Length: 10000000\r\n\r\n")

	f := openAtStopAfterHeadWithSpill(sess, req, headOnly, 5<<20, now.Add(-5*time.Second), now)
	if f == nil {
		t.Fatal("expected non-nil fault")
	}
	if !strings.Contains(f.Observed, "part of the body") {
		t.Fatalf("Observed = %q, want substring 'part of the body'", f.Observed)
	}
}

func TestUntrustedContentLengthDoesNotPreallocate100MiB(t *testing.T) {
	// preallocateMsg must not grow to 100 MiB on an untrusted Content-Length header.
	msg := []byte("HTTP/1.1 200 OK\r\nContent-Length: 104857600\r\n\r\n")
	preallocateMsg(&msg, len(msg), 100<<20)
	if cap(msg) >= int(largeRespSpillThreshold) {
		t.Fatalf("preallocateMsg grew cap to %d, want < %d", cap(msg), largeRespSpillThreshold)
	}

	// readResponseBodyExact on a truncated 100 MiB Content-Length response with
	// only 100 bytes available must neither allocate 100 MiB nor pin a huge backing array.
	resp := &http.Response{
		StatusCode:    http.StatusOK,
		ContentLength: 100 << 20,
		Body:          io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("a"), 100))),
	}
	body, err := readResponseBodyExact(context.Background(), resp, http.MethodGet, false, 200)
	if err != nil {
		t.Fatalf("readResponseBodyExact(truncated fallback): %v", err)
	}
	if len(body) != 100 || cap(body) > 64<<10 {
		t.Fatalf("body len=%d cap=%d, want len=100 small cap", len(body), cap(body))
	}
}

func TestDechunkedAtSpillLongExtension(t *testing.T) {
	opener, _ := newTestTempBodySpillOpener(t, 0)
	sp, err := opener()
	if err != nil {
		t.Fatalf("open spill: %v", err)
	}
	defer func() { _ = sp.Close() }()

	// First chunk has a >300-byte chunk extension (exercises fallback past 256 B probe);
	// second chunk has a short header (exercises fast 256 B probe).
	longExt := strings.Repeat("x", 320)
	var wire bytes.Buffer
	fmt.Fprintf(&wire, "10;ext=%s\r\n", longExt)
	c1Start := wire.Len()
	wire.WriteString("0123456789abcdef\r\n")
	wire.WriteString("5\r\n")
	c2Start := wire.Len()
	wire.WriteString("hello\r\n0\r\n\r\n")

	if _, err := sp.Write(wire.Bytes()); err != nil {
		t.Fatalf("spill write: %v", err)
	}
	ends := []int{c1Start + 8, c1Start + 16, c2Start + 3, wire.Len()}
	got, ok := dechunkedAtSpill(sp, ends)
	if !ok {
		t.Fatal("dechunkedAtSpill returned ok=false")
	}
	want := []int{8, 16, 19, 21}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("dechunkedAtSpill = %v, want %v", got, want)
	}
}

func TestDecodedAtReaderEarlyEOFAndLargeSubFeed(t *testing.T) {
	// 1. Repeated terminal offsets (such as a trailing 0\r\n\r\n chunk after a
	// completed compressed stream) must match decodedAt across all encodings.
	for _, enc := range []string{"gzip", "br", "zstd"} {
		z := compressedPieces(t, enc, []string{"hello\n", "world\n"})
		data := []byte(z[0] + z[1])
		ends := []int{len(z[0]), len(data), len(data)}
		want, wantOK := decodedAt(enc, data, ends)
		got, gotOK := decodedAtReader(enc, bytes.NewReader(data), ends)
		if !wantOK || !gotOK || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s early-EOF: got=(%v,%v) want=(%v,%v)", enc, got, gotOK, want, wantOK)
		}
	}

	// 2. Build a deterministic incompressible 96 KiB payload whose brotli wire
	// stream is > 32 KiB, exercising decodedAtReader's >32 KiB sub-feed loop
	// and verifying exact parity with decodedAt, plus verifying trailing bytes
	// past the end of the brotli frame return ok=false cleanly without blocking.
	raw := make([]byte, 96<<10)
	var x uint64 = 0x9e3779b97f4a7c15
	for i := range raw {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		raw[i] = byte(x)
	}
	var brBuf bytes.Buffer
	bw := brotli.NewWriter(&brBuf)
	_, _ = bw.Write(raw)
	_ = bw.Close()
	brWire := brBuf.Bytes()
	if len(brWire) <= 32<<10 {
		t.Fatalf("expected incompressible brotli wire > 32 KiB, got %d", len(brWire))
	}

	brEnds := []int{len(brWire) / 3, len(brWire), len(brWire)}
	wantBr, wantBrOK := decodedAt("br", brWire, brEnds)
	gotBr, gotBrOK := decodedAtReader("br", bytes.NewReader(brWire), brEnds)
	if !wantBrOK || !gotBrOK || !reflect.DeepEqual(gotBr, wantBr) {
		t.Fatalf("br >32 KiB sub-feed: got=(%v,%v) want=(%v,%v)", gotBr, gotBrOK, wantBr, wantBrOK)
	}
	if gotBr[len(gotBr)-1] != len(raw) {
		t.Fatalf("br final decoded offset = %d, want %d", gotBr[len(gotBr)-1], len(raw))
	}

	// Trailing bytes past a completed brotli frame must return ok=false without hanging.
	padded := append(append([]byte(nil), brWire...), bytes.Repeat([]byte("P"), 4096)...)
	if _, ok := decodedAtReader("br", bytes.NewReader(padded), []int{len(brWire) - (32 << 10), len(padded)}); ok {
		t.Fatal("decodedAtReader accepted trailing garbage past brotli frame")
	}

	// 3. A corrupt >32 KiB stream must return ok=false cleanly without blocking.
	bad := bytes.Repeat([]byte("not-gzip"), 6<<10)
	if _, ok := decodedAtReader("gzip", bytes.NewReader(bad), []int{len(bad)}); ok {
		t.Fatal("decodedAtReader accepted corrupt >32 KiB gzip stream")
	}
}

func TestSpilledResponsePreservesAnswerMarks(t *testing.T) {
	sseBody := bytes.Repeat([]byte("data: {\"tick\":1}\n\n"), 4096) // 73,728 bytes

	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	_, _ = gw.Write(sseBody)
	_ = gw.Close()
	gzWire := gzBuf.Bytes()

	// Pseudo-random incompressible 80 KiB payload so compressed wire chunks > 32 KiB
	// exercise decodedAtReader's >32 KiB sub-feed loop end-to-end.
	incomp := make([]byte, 80<<10)
	var rng uint64 = 0x123456789abcdef0
	for i := range incomp {
		rng ^= rng << 13
		rng ^= rng >> 7
		rng ^= rng << 17
		incomp[i] = byte(rng)
	}
	var bigGzBuf bytes.Buffer
	bigGW := gzip.NewWriter(&bigGzBuf)
	_, _ = bigGW.Write(incomp)
	_ = bigGW.Close()
	bigGzWire := bigGzBuf.Bytes()

	// Brotli and zstd flushed piece-by-piece for multi-mark compression parity.
	lines := make([]string, 16)
	for i := range lines {
		lines[i] = fmt.Sprintf("event: msg-%02d\ndata: %s\n\n", i, strings.Repeat("abcdefgh", 128))
	}
	brPieces := compressedPieces(t, "br", lines)
	zstdPieces := compressedPieces(t, "zstd", lines)
	var brTotal, zstdTotal int
	for _, p := range brPieces {
		brTotal += len(p)
	}
	for _, p := range zstdPieces {
		zstdTotal += len(p)
	}

	buildChunked := func(payload []byte, chunkSz int) []byte {
		var b bytes.Buffer
		for off := 0; off < len(payload); off += chunkSz {
			end := min(off+chunkSz, len(payload))
			fmt.Fprintf(&b, "%x\r\n", end-off)
			b.Write(payload[off:end])
			b.WriteString("\r\n")
		}
		b.WriteString("0\r\n\r\n")
		return b.Bytes()
	}

	sliceChunks := func(raw []byte, step int) [][]byte {
		var out [][]byte
		for off := 0; off < len(raw); off += step {
			end := min(off+step, len(raw))
			out = append(out, append([]byte(nil), raw[off:end]...))
		}
		return out
	}

	chunkedPiecesWithTrailingZero := func(pieces []string) [][]byte {
		out := make([][]byte, 0, len(pieces)+1)
		for _, p := range pieces {
			out = append(out, []byte(fmt.Sprintf("%x\r\n%s\r\n", len(p), p)))
		}
		// Separate terminating chunk after compressed stream end exercises early-EOF marks.
		out = append(out, []byte("0\r\n\r\n"))
		return out
	}

	brCLChunks := make([][]byte, 0, len(brPieces)+1)
	brCLChunks = append(brCLChunks, []byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nContent-Encoding: br\r\nContent-Length: %d\r\n\r\n", brTotal)))
	for _, p := range brPieces {
		brCLChunks = append(brCLChunks, []byte(p))
	}

	zstdCLChunks := make([][]byte, 0, len(zstdPieces)+1)
	zstdCLChunks = append(zstdCLChunks, []byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nContent-Encoding: zstd\r\nContent-Length: %d\r\n\r\n", zstdTotal)))
	for _, p := range zstdPieces {
		zstdCLChunks = append(zstdCLChunks, []byte(p))
	}

	cases := []struct {
		name   string
		chunks [][]byte
	}{
		{
			name: "content-length-sse",
			chunks: append([][]byte{
				[]byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nContent-Length: %d\r\n\r\n", len(sseBody))),
			}, sliceChunks(sseBody, 4096)...),
		},
		{
			name: "chunked-mid-chunk-cuts",
			chunks: append([][]byte{
				[]byte("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n"),
			}, sliceChunks(buildChunked(sseBody, 5000), 3333)...),
		},
		{
			name: "gzip-content-length",
			chunks: append([][]byte{
				[]byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Encoding: gzip\r\nContent-Length: %d\r\n\r\n", len(gzWire))),
			}, sliceChunks(gzWire, 64)...),
		},
		{
			name: "gzip-chunked",
			chunks: append([][]byte{
				[]byte("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Encoding: gzip\r\nTransfer-Encoding: chunked\r\n\r\n"),
			}, sliceChunks(buildChunked(gzWire, 90), 53)...),
		},
		{
			name: "gzip-large-write-over-32kib",
			chunks: append([][]byte{
				[]byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: application/octet-stream\r\nContent-Encoding: gzip\r\nContent-Length: %d\r\n\r\n", len(bigGzWire))),
			}, sliceChunks(bigGzWire, 45<<10)...),
		},
		{
			name:   "brotli-content-length",
			chunks: brCLChunks,
		},
		{
			name: "brotli-chunked-trailing-zero",
			chunks: append([][]byte{
				[]byte("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nContent-Encoding: br\r\nTransfer-Encoding: chunked\r\n\r\n"),
			}, chunkedPiecesWithTrailingZero(brPieces)...),
		},
		{
			name:   "zstd-content-length",
			chunks: zstdCLChunks,
		},
		{
			name: "zstd-chunked-trailing-zero",
			chunks: append([][]byte{
				[]byte("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nContent-Encoding: zstd\r\nTransfer-Encoding: chunked\r\n\r\n"),
			}, chunkedPiecesWithTrailingZero(zstdPieces)...),
		},
		{
			name: "split-header-and-100-continue",
			chunks: append([][]byte{
				[]byte("HTTP/1.1 100 Continue\r\n\r\n"),
				[]byte("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n"),
				[]byte(fmt.Sprintf("Content-Length: %d\r\n\r\n", len(sseBody))),
			}, sliceChunks(sseBody, 4096)...),
		},
	}

	prev := largeRespSpillThreshold
	t.Cleanup(func() { largeRespSpillThreshold = prev })

	runOne := func(t *testing.T, thresh int64, withSpill bool, chunks [][]byte) (*models.HTTPAnswerMarks, string) {
		t.Helper()
		largeRespSpillThreshold = thresh
		clientCh := make(chan fakeconn.Chunk, 8)
		destCh := make(chan fakeconn.Chunk, 8)
		src := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 51020}
		dst := &net.TCPAddr{IP: net.IPv4(10, 0, 0, 4), Port: 80}
		mocks := make(chan *models.Mock, 4)
		sessCtx := context.Background()
		var opened *atomic.Int64
		if withSpill {
			var opener supervisor.BodySpillOpener
			opener, opened = newTestTempBodySpillOpener(t, 0)
			sessCtx = supervisor.WithBodySpillOpener(sessCtx, opener)
		}
		sess := &supervisor.Session{
			ClientStream: fakeconn.New(clientCh, src, dst),
			DestStream:   fakeconn.New(destCh, src, dst),
			Mocks:        mocks,
			Logger:       zap.NewNop(),
			ClientConnID: "marks-parity",
			DestConnID:   "marks-parity-dst",
			Ctx:          sessCtx,
		}
		h := New(zap.NewNop()).(*HTTP)
		t0 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
		doneProd := make(chan struct{})
		var prodWG sync.WaitGroup
		prodWG.Add(1)
		t.Cleanup(func() {
			close(doneProd)
			prodWG.Wait()
		})
		send := func(ch chan<- fakeconn.Chunk, c fakeconn.Chunk) bool {
			select {
			case ch <- c:
				return true
			case <-doneProd:
				return false
			}
		}
		go func() {
			defer prodWG.Done()
			defer close(clientCh)
			defer close(destCh)
			if !send(clientCh, fakeconn.Chunk{
				Dir: fakeconn.FromClient, ConnSeq: 1, SeqNo: 1, ReadAt: t0, WrittenAt: t0,
				Bytes: []byte("GET /events HTTP/1.1\r\nHost: feed.local\r\n\r\n"),
			}) {
				return
			}
			for i, ch := range chunks {
				at := t0.Add(time.Duration(i+1) * 100 * time.Millisecond)
				if !send(destCh, fakeconn.Chunk{
					Dir: fakeconn.FromDest, ConnSeq: uint32(i + 2), SeqNo: uint64(i + 1),
					ReadAt: at, WrittenAt: at, Bytes: ch,
				}) {
					return
				}
			}
		}()
		if err := h.recordV2(context.Background(), sess); err != nil {
			t.Fatalf("recordV2(thresh=%d): %v", thresh, err)
		}
		prodWG.Wait()
		if withSpill && opened.Load() == 0 {
			t.Fatalf("expected BodySpillOpener to be invoked (thresh=%d)", thresh)
		}
		close(mocks)
		m := <-mocks
		if m == nil || m.Spec.HTTPResp == nil {
			t.Fatalf("missing recorded mock (thresh=%d)", thresh)
		}
		return m.Spec.HTTPResp.Marks, m.Spec.HTTPResp.Body
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inMemMarks, inMemBody := runOne(t, 1<<62, false, tc.chunks)
			spilledMarks, spilledBody := runOne(t, 128, true, tc.chunks)
			if spilledBody != inMemBody {
				t.Fatalf("body mismatch: spilled len=%d inMem len=%d", len(spilledBody), len(inMemBody))
			}
			if inMemMarks == nil || len(inMemMarks.Writes) < 2 {
				t.Fatalf("expected non-trivial in-memory marks, got %+v", inMemMarks)
			}
			if !reflect.DeepEqual(spilledMarks, inMemMarks) {
				t.Fatalf("spilled marks mismatch:\n got: %+v\nwant: %+v", spilledMarks, inMemMarks)
			}
		})
	}
}

func TestMaybeStartRespSpillPreservesHeadLenForMarks(t *testing.T) {
	// Directly exercises maybeStartRespSpill (pre-accumulated *msg containing a
	// full header + prefix, as from a prefetched final response or post-stop
	// retry) and verifies answerMarksSpilled matches in-memory answerMarks
	// byte-for-byte, proving rs.headLen is preserved.
	prev := largeRespSpillThreshold
	largeRespSpillThreshold = 128
	t.Cleanup(func() { largeRespSpillThreshold = prev })

	bodyParts := [][]byte{
		bytes.Repeat([]byte("a"), 256),
		bytes.Repeat([]byte("b"), 512),
		bytes.Repeat([]byte("c"), 512),
	}
	totalBody := len(bodyParts[0]) + len(bodyParts[1]) + len(bodyParts[2])
	head := []byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nContent-Length: %d\r\n\r\n", totalBody))

	t0 := time.Date(2026, 12, 10, 1, 15, 0, 0, time.UTC)
	run := func(withSpill bool) *models.HTTPAnswerMarks {
		msg := append(append([]byte(nil), head...), bodyParts[0]...)
		writes := []respWrite{{end: len(msg), at: t0}}
		destCh := make(chan fakeconn.Chunk, 4)
		for i, part := range bodyParts[1:] {
			at := t0.Add(time.Duration(i+1) * 100 * time.Millisecond)
			destCh <- fakeconn.Chunk{
				Dir: fakeconn.FromDest, ConnSeq: uint32(i + 2), SeqNo: uint64(i + 2),
				ReadAt: at, WrittenAt: at, Bytes: part,
			}
		}
		close(destCh)
		src := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 51030}
		dst := &net.TCPAddr{IP: net.IPv4(10, 0, 0, 5), Port: 80}
		stream := fakeconn.New(destCh, src, dst)
		ctx := context.Background()
		if withSpill {
			opener, _ := newTestTempBodySpillOpener(t, 0)
			ctx = supervisor.WithBodySpillOpener(ctx, opener)
		}
		rs := &respSpillState{}
		defer rs.close()
		frame := &messageFrame{response: true, reqMethod: http.MethodGet, body: chunkedBody{response: true}}
		if _, err := readResponseV2OrStopWithOpenTracker(ctx, stream, &msg, rs, frame, &writes, nil, nil, false, nil, nil); err != nil {
			t.Fatalf("readResponseV2OrStopWithOpenTracker(withSpill=%v): %v", withSpill, err)
		}
		if withSpill {
			if !rs.active || rs.spill == nil {
				t.Fatal("expected maybeStartRespSpill to activate spill")
			}
			return answerMarksSpilled(msg, rs.spill, writes, "", totalBody)
		}
		return answerMarks(msg, writes, "", totalBody)
	}

	want := run(false)
	got := run(true)
	if want == nil || len(want.Writes) != 3 {
		t.Fatalf("unexpected in-memory marks: %+v", want)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("maybeStartRespSpill marks mismatch:\n got: %+v\nwant: %+v", got, want)
	}
}

func assertSpillLeftOutReason(t *testing.T, ls *leftOutSession) {
	t.Helper()
	foundSpillReason := false
	for _, entry := range ls.logs.All() {
		for _, f := range entry.Context {
			if f.Key == "reason" {
				if strings.Contains(f.String, "http decode error") {
					t.Fatalf("spill failure misreported as decode error: %q", f.String)
				}
				if strings.Contains(f.String, supervisor.LeftOutBodySpillFailed) {
					foundSpillReason = true
				}
			}
		}
	}
	if !foundSpillReason {
		t.Fatalf("expected ReportLeftOut reason containing %q", supervisor.LeftOutBodySpillFailed)
	}
}

func openAtStopEmittedCount(h *HTTP, sess *supervisor.Session) int {
	key, _ := openAtStopSessionKey(sess)
	h.openAtStop.mu.Lock()
	defer h.openAtStop.mu.Unlock()
	if c, ok := h.openAtStop.sessions[key]; ok {
		return c.emitted
	}
	return 0
}

func TestRecordV2SpillWriteFailureOnFaultAndOpenAtStopPaths(t *testing.T) {
	origThresh := largeRespSpillThreshold
	largeRespSpillThreshold = 4 << 10
	t.Cleanup(func() { largeRespSpillThreshold = origThresh })

	origQuiet := openAtStopAfterHeadQuiet
	openAtStopAfterHeadQuiet = 10 * time.Millisecond
	t.Cleanup(func() { openAtStopAfterHeadQuiet = origQuiet })

	t.Run("held-at-stop-primary-spill-failed", func(t *testing.T) {
		ls := newLeftOutSession(t)
		dir := t.TempDir()
		var opened, closed atomic.Int64
		writeFailed := make(chan struct{})
		var failOnce sync.Once
		opener := func() (supervisor.BodySpill, error) {
			opened.Add(1)
			f, err := os.CreateTemp(dir, "primary-fail-*.spill")
			if err != nil {
				return nil, err
			}
			return &testTempBodySpill{
				f:        f,
				maxBytes: 6 << 10,
				closed:   &closed,
				onWriteFail: func() {
					failOnce.Do(func() { close(writeFailed) })
				},
			}, nil
		}
		ls.sess.Ctx = supervisor.WithBodySpillOpener(context.Background(), opener)

		t0 := time.Now().Add(-5 * time.Second)
		stopAt := t0.Add(time.Second)
		bodyPart1 := bytes.Repeat([]byte("A"), 8<<10)
		bodyPart2 := bytes.Repeat([]byte("B"), 24<<10)
		totalBody := len(bodyPart1) + len(bodyPart2)

		var prodWG sync.WaitGroup
		prodWG.Add(1)
		go func() {
			defer prodWG.Done()
			defer ls.closeReq()
			defer ls.closeResp()
			ls.sendReq([]byte("GET /held-primary-fail HTTP/1.1\r\nHost: spill.local\r\n\r\n"), t0, t0)
			ls.sendResp([]byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n", totalBody)), t0.Add(time.Millisecond), t0.Add(time.Millisecond))
			ls.sendResp(bodyPart1, t0.Add(2*time.Millisecond), t0.Add(2*time.Millisecond))

			select {
			case <-writeFailed:
			case <-time.After(5 * time.Second):
				return
			}
			// Give the parser a moment to park on PeekOrStop before firing NoteStop.
			time.Sleep(25 * time.Millisecond)
			ls.mgr.NoteStop(stopAt)
			ls.sess.DestStream.NoteCapturedThrough(stopAt.Add(time.Millisecond))
			// Hold the connection quiet long enough for bodyHeldAtStop to evaluate
			// the held-at-stop guard while activeRespSpill.spillErr != nil.
			time.Sleep(50 * time.Millisecond)

			ls.sendResp(bodyPart2, stopAt.Add(10*time.Millisecond), stopAt.Add(10*time.Millisecond))
			ls.sendReq([]byte("GET /after-held-primary-fail HTTP/1.1\r\nHost: spill.local\r\n\r\n"), stopAt.Add(20*time.Millisecond), stopAt.Add(20*time.Millisecond))
			ls.sendResp([]byte("HTTP/1.1 200 OK\r\nContent-Length: 9\r\n\r\nkept-conn"), stopAt.Add(21*time.Millisecond), stopAt.Add(21*time.Millisecond))
		}()

		if err := ls.h.recordV2(context.Background(), ls.sess); err != nil {
			t.Fatalf("recordV2: %v", err)
		}
		prodWG.Wait()
		close(ls.mocks)
		var got []*models.Mock
		for m := range ls.mocks {
			got = append(got, m)
		}
		if len(got) != 1 || got[0].Spec.Fault != nil || got[0].Spec.HTTPResp.Body != "kept-conn" {
			t.Fatalf("got %d mocks (%+v), want only follow-up kept-conn mock with no OpenAtStop mock", len(got), got)
		}
		if ls.mgr.MocksLeftOut() != 1 {
			t.Fatalf("MocksLeftOut = %d, want 1", ls.mgr.MocksLeftOut())
		}
		assertSpillLeftOutReason(t, ls)
		if gotEmitted := openAtStopEmittedCount(ls.h, ls.sess); gotEmitted != 0 {
			t.Fatalf("openAtStop emitted = %d, want 0", gotEmitted)
		}
		if opened.Load() == 0 || opened.Load() != closed.Load() {
			t.Fatalf("spill leak: opened=%d closed=%d", opened.Load(), closed.Load())
		}
	})

	t.Run("held-at-stop-scratch-spill-failed-releases-slot", func(t *testing.T) {
		ls := newLeftOutSession(t)
		dir := t.TempDir()
		var opened, closed atomic.Int64
		primaryReady := make(chan struct{})
		scratchFailed := make(chan struct{})
		var primaryOnce, scratchOnce sync.Once
		opener := func() (supervisor.BodySpill, error) {
			n := opened.Add(1)
			f, err := os.CreateTemp(dir, "held-scratch-*.spill")
			if err != nil {
				return nil, err
			}
			sp := &testTempBodySpill{f: f, closed: &closed}
			if n == 1 {
				sp.onWrite = func(total int64) {
					if total >= 12<<10 {
						primaryOnce.Do(func() { close(primaryReady) })
					}
				}
			} else {
				sp.maxBytes = 2 << 10
				sp.onWriteFail = func() {
					scratchOnce.Do(func() { close(scratchFailed) })
				}
			}
			return sp, nil
		}
		ls.sess.Ctx = supervisor.WithBodySpillOpener(context.Background(), opener)

		t0 := time.Now().Add(-5 * time.Second)
		stopAt := t0.Add(time.Second)
		chunkPayload := bytes.Repeat([]byte("C"), 12<<10)
		chunkWire := []byte(fmt.Sprintf("%x\r\n%s\r\n", len(chunkPayload), chunkPayload))

		var prodWG sync.WaitGroup
		prodWG.Add(1)
		go func() {
			defer prodWG.Done()
			defer ls.closeReq()
			defer ls.closeResp()
			ls.sendReq([]byte("GET /held-scratch-fail HTTP/1.1\r\nHost: spill.local\r\n\r\n"), t0, t0)
			ls.sendResp([]byte("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n"), t0.Add(time.Millisecond), t0.Add(time.Millisecond))
			ls.sendResp(chunkWire, t0.Add(2*time.Millisecond), t0.Add(2*time.Millisecond))

			select {
			case <-primaryReady:
			case <-time.After(5 * time.Second):
				return
			}
			ls.mgr.NoteStop(stopAt)
			ls.sess.DestStream.NoteCapturedThrough(stopAt.Add(time.Millisecond))

			select {
			case <-scratchFailed:
			case <-time.After(5 * time.Second):
				return
			}
			// Finish the held response late and follow with another exchange.
			ls.sendResp([]byte("0\r\n\r\n"), stopAt.Add(10*time.Millisecond), stopAt.Add(10*time.Millisecond))
			ls.sendReq([]byte("GET /after-held-scratch-fail HTTP/1.1\r\nHost: spill.local\r\n\r\n"), stopAt.Add(20*time.Millisecond), stopAt.Add(20*time.Millisecond))
			ls.sendResp([]byte("HTTP/1.1 200 OK\r\nContent-Length: 9\r\n\r\nkept-conn"), stopAt.Add(21*time.Millisecond), stopAt.Add(21*time.Millisecond))
		}()

		if err := ls.h.recordV2(context.Background(), ls.sess); err != nil {
			t.Fatalf("recordV2: %v", err)
		}
		prodWG.Wait()
		close(ls.mocks)
		var got []*models.Mock
		for m := range ls.mocks {
			got = append(got, m)
		}
		if len(got) != 1 || got[0].Spec.Fault != nil || got[0].Spec.HTTPResp.Body != "kept-conn" || !strings.HasSuffix(got[0].Spec.HTTPReq.URL, "/after-held-scratch-fail") {
			t.Fatalf("got %d mocks (%+v), want only follow-up kept-conn mock", len(got), got)
		}
		if ls.mgr.MocksLeftOut() != 1 {
			t.Fatalf("MocksLeftOut = %d, want 1", ls.mgr.MocksLeftOut())
		}
		assertSpillLeftOutReason(t, ls)
		if gotEmitted := openAtStopEmittedCount(ls.h, ls.sess); gotEmitted != 0 {
			t.Fatalf("openAtStop emitted = %d, want 0 (failed spill must not consume open-at-stop slot)", gotEmitted)
		}
		if opened.Load() != 2 || closed.Load() != 2 {
			t.Fatalf("spill open/close mismatch: opened=%d closed=%d, want 2/2", opened.Load(), closed.Load())
		}
	})

	t.Run("stream-ended-open-at-stop-scratch-spill-failed-releases-slot", func(t *testing.T) {
		ls := newLeftOutSession(t)
		dir := t.TempDir()
		var opened, closed atomic.Int64
		opener := func() (supervisor.BodySpill, error) {
			n := opened.Add(1)
			f, err := os.CreateTemp(dir, "ended-scratch-*.spill")
			if err != nil {
				return nil, err
			}
			var capBytes int64
			if n >= 2 {
				capBytes = 2 << 10
			}
			return &testTempBodySpill{f: f, maxBytes: capBytes, closed: &closed}, nil
		}
		ls.sess.Ctx = supervisor.WithBodySpillOpener(context.Background(), opener)

		t0 := time.Now().Add(-5 * time.Second)
		stopAt := t0.Add(time.Second)
		chunkPayload := bytes.Repeat([]byte("E"), 12<<10)
		chunkWire := []byte(fmt.Sprintf("%x\r\n%s\r\n", len(chunkPayload), chunkPayload))

		ls.sendReq([]byte("GET /ended-open-at-stop HTTP/1.1\r\nHost: spill.local\r\n\r\n"), t0, t0)
		ls.sendResp([]byte("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n"), t0.Add(time.Millisecond), t0.Add(time.Millisecond))
		ls.sendResp(chunkWire, t0.Add(2*time.Millisecond), t0.Add(2*time.Millisecond))
		ls.mgr.NoteStop(stopAt)
		ls.sess.MarkPeerEndedBy(fakeconn.FromClient, false, supervisor.EndAtStop)
		ls.closeReq()
		ls.closeResp()

		if err := ls.h.recordV2(context.Background(), ls.sess); err != nil {
			t.Fatalf("recordV2: %v", err)
		}
		close(ls.mocks)
		var got []*models.Mock
		for m := range ls.mocks {
			got = append(got, m)
		}
		if len(got) != 0 {
			t.Fatalf("got %d mocks, want 0 (stream-ended open-at-stop scratch spill failed)", len(got))
		}
		if ls.mgr.MocksLeftOut() != 1 {
			t.Fatalf("MocksLeftOut = %d, want 1", ls.mgr.MocksLeftOut())
		}
		assertSpillLeftOutReason(t, ls)
		if gotEmitted := openAtStopEmittedCount(ls.h, ls.sess); gotEmitted != 0 {
			t.Fatalf("openAtStop emitted = %d, want 0 (failed stream-ended open-at-stop spill must release slot)", gotEmitted)
		}
		if opened.Load() != 2 || closed.Load() != 2 {
			t.Fatalf("spill open/close mismatch: opened=%d closed=%d, want 2/2", opened.Load(), closed.Load())
		}
	})

	t.Run("stopped-reading-in-trailer-scratch-spill-failed", func(t *testing.T) {
		ls := newLeftOutSession(t)
		dir := t.TempDir()
		var opened, closed atomic.Int64
		opener := func() (supervisor.BodySpill, error) {
			n := opened.Add(1)
			f, err := os.CreateTemp(dir, "trailer-scratch-*.spill")
			if err != nil {
				return nil, err
			}
			var capBytes int64
			if n >= 2 {
				capBytes = 2 << 10
			}
			return &testTempBodySpill{f: f, maxBytes: capBytes, closed: &closed}, nil
		}
		ls.sess.Ctx = supervisor.WithBodySpillOpener(context.Background(), opener)

		t0 := time.Date(2026, 12, 10, 1, 20, 0, 0, time.UTC)
		chunkPayload := bytes.Repeat([]byte("T"), 12<<10)
		// Include terminating 0\r\n without the final trailer CRLF so
		// RespSpillInTrailer is true when the client stops reading.
		chunkWire := []byte(fmt.Sprintf("%x\r\n%s\r\n0\r\n", len(chunkPayload), chunkPayload))

		ls.sendReq([]byte("GET /stopped-in-trailer HTTP/1.1\r\nHost: spill.local\r\n\r\n"), t0, t0)
		ls.sendResp([]byte("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n"), t0.Add(time.Millisecond), t0.Add(time.Millisecond))
		ls.sendResp(chunkWire, t0.Add(2*time.Millisecond), t0.Add(2*time.Millisecond))
		ls.sess.MarkPeerEndedBy(fakeconn.FromClient, false, supervisor.EndMayBeFault)
		ls.sess.MarkEndedWhereClientStopped()
		ls.closeReq()
		ls.closeResp()

		if err := ls.h.recordV2(context.Background(), ls.sess); err != nil {
			t.Fatalf("recordV2: %v", err)
		}
		close(ls.mocks)
		var got []*models.Mock
		for m := range ls.mocks {
			got = append(got, m)
		}
		if len(got) != 0 {
			t.Fatalf("got %d mocks (first=%+v), want 0 (scratch spill failure must not be swallowed into an empty FaultStoppedReading mock)", len(got), got[0])
		}
		if ls.mgr.MocksLeftOut() != 1 {
			t.Fatalf("MocksLeftOut = %d, want 1", ls.mgr.MocksLeftOut())
		}
		assertSpillLeftOutReason(t, ls)
		if opened.Load() != 2 || closed.Load() != 2 {
			t.Fatalf("spill open/close mismatch: opened=%d closed=%d, want 2/2", opened.Load(), closed.Load())
		}
	})
}

func TestOpenAtStopSlotReleasedExactlyOnceOnSpillFailure(t *testing.T) {
	origThresh := largeRespSpillThreshold
	largeRespSpillThreshold = 4 << 10
	t.Cleanup(func() { largeRespSpillThreshold = origThresh })
	origQuiet := openAtStopAfterHeadQuiet
	openAtStopAfterHeadQuiet = 10 * time.Millisecond
	t.Cleanup(func() { openAtStopAfterHeadQuiet = origQuiet })

	takeForeignSlot := func(t *testing.T, ls *leftOutSession) any {
		t.Helper()
		key, perConn := openAtStopSessionKey(ls.sess)
		if perConn {
			t.Fatalf("need session-wide open-at-stop key; got perConn")
		}
		if !ls.h.takeOpenAtStopSlot(key) {
			t.Fatalf("could not reserve foreign open-at-stop slot")
		}
		return key
	}

	emittedForKey := func(h *HTTP, key any) int {
		h.openAtStop.mu.Lock()
		defer h.openAtStop.mu.Unlock()
		if c, ok := h.openAtStop.sessions[key]; ok {
			return c.emitted
		}
		return -1
	}

	t.Run("stream-ended-scratch-fail-foreign-slot-kept", func(t *testing.T) {
		ls := newLeftOutSession(t)
		dir := t.TempDir()
		var opened, closed atomic.Int64
		ls.sess.Ctx = supervisor.WithBodySpillOpener(context.Background(), func() (supervisor.BodySpill, error) {
			n := opened.Add(1)
			f, err := os.CreateTemp(dir, "slot-ended-*.spill")
			if err != nil {
				return nil, err
			}
			var capBytes int64
			if n >= 2 {
				capBytes = 2 << 10
			}
			return &testTempBodySpill{f: f, maxBytes: capBytes, closed: &closed}, nil
		})
		t0 := time.Now().Add(-5 * time.Second)
		stopAt := t0.Add(time.Second)
		payload := bytes.Repeat([]byte("E"), 12<<10)
		ls.sendReq([]byte("GET /slot-ended HTTP/1.1\r\nHost: spill.local\r\n\r\n"), t0, t0)
		ls.sendResp([]byte("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n"), t0.Add(time.Millisecond), t0.Add(time.Millisecond))
		ls.sendResp([]byte(fmt.Sprintf("%x\r\n%s\r\n", len(payload), payload)), t0.Add(2*time.Millisecond), t0.Add(2*time.Millisecond))
		ls.mgr.NoteStop(stopAt)
		ls.sess.MarkPeerEndedBy(fakeconn.FromClient, false, supervisor.EndAtStop)
		key := takeForeignSlot(t, ls)
		ls.closeReq()
		ls.closeResp()

		if err := ls.h.recordV2(context.Background(), ls.sess); err != nil {
			t.Fatalf("recordV2: %v", err)
		}
		close(ls.mocks)
		n := 0
		for range ls.mocks {
			n++
		}
		if n != 0 || ls.mgr.MocksLeftOut() != 1 {
			t.Fatalf("mocks=%d leftOut=%d, want 0/1", n, ls.mgr.MocksLeftOut())
		}
		if got := emittedForKey(ls.h, key); got != 1 {
			t.Fatalf("openAtStop emitted = %d, want 1 (foreign slot preserved, failed exchange slot released once)", got)
		}
		if opened.Load() != closed.Load() {
			t.Fatalf("spill leak opened=%d closed=%d", opened.Load(), closed.Load())
		}
	})

	t.Run("held-at-stop-scratch-fail-foreign-slot-kept", func(t *testing.T) {
		ls := newLeftOutSession(t)
		dir := t.TempDir()
		var opened, closed atomic.Int64
		primaryReady := make(chan struct{})
		scratchFailed := make(chan struct{})
		var primaryOnce, scratchOnce sync.Once
		ls.sess.Ctx = supervisor.WithBodySpillOpener(context.Background(), func() (supervisor.BodySpill, error) {
			n := opened.Add(1)
			f, err := os.CreateTemp(dir, "slot-held-*.spill")
			if err != nil {
				return nil, err
			}
			sp := &testTempBodySpill{f: f, closed: &closed}
			if n == 1 {
				sp.onWrite = func(total int64) {
					if total >= 12<<10 {
						primaryOnce.Do(func() { close(primaryReady) })
					}
				}
			} else {
				sp.maxBytes = 2 << 10
				sp.onWriteFail = func() { scratchOnce.Do(func() { close(scratchFailed) }) }
			}
			return sp, nil
		})
		t0 := time.Now().Add(-5 * time.Second)
		stopAt := t0.Add(time.Second)
		payload := bytes.Repeat([]byte("C"), 12<<10)
		var key any
		keyReady := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer ls.closeReq()
			defer ls.closeResp()
			ls.sendReq([]byte("GET /slot-held HTTP/1.1\r\nHost: spill.local\r\n\r\n"), t0, t0)
			ls.sendResp([]byte("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n"), t0.Add(time.Millisecond), t0.Add(time.Millisecond))
			ls.sendResp([]byte(fmt.Sprintf("%x\r\n%s\r\n", len(payload), payload)), t0.Add(2*time.Millisecond), t0.Add(2*time.Millisecond))
			select {
			case <-primaryReady:
			case <-time.After(5 * time.Second):
				close(keyReady)
				return
			}
			ls.mgr.NoteStop(stopAt)
			k, perConn := openAtStopSessionKey(ls.sess)
			if !perConn && ls.h.takeOpenAtStopSlot(k) {
				key = k
			}
			close(keyReady)
			ls.sess.DestStream.NoteCapturedThrough(stopAt.Add(time.Millisecond))
			select {
			case <-scratchFailed:
			case <-time.After(5 * time.Second):
				return
			}
			ls.sendResp([]byte("0\r\n\r\n"), stopAt.Add(10*time.Millisecond), stopAt.Add(10*time.Millisecond))
			ls.sendReq([]byte("GET /slot-after-held HTTP/1.1\r\nHost: spill.local\r\n\r\n"), stopAt.Add(20*time.Millisecond), stopAt.Add(20*time.Millisecond))
			ls.sendResp([]byte("HTTP/1.1 200 OK\r\nContent-Length: 9\r\n\r\nkept-conn"), stopAt.Add(21*time.Millisecond), stopAt.Add(21*time.Millisecond))
		}()
		if err := ls.h.recordV2(context.Background(), ls.sess); err != nil {
			t.Fatalf("recordV2: %v", err)
		}
		wg.Wait()
		<-keyReady
		close(ls.mocks)
		var got []*models.Mock
		for m := range ls.mocks {
			got = append(got, m)
		}
		if key == nil {
			t.Fatalf("foreign slot not taken")
		}
		if len(got) != 1 || got[0].Spec.HTTPResp.Body != "kept-conn" || ls.mgr.MocksLeftOut() != 1 {
			t.Fatalf("mocks=%d leftOut=%d, want 1 follow-up and 1 left out", len(got), ls.mgr.MocksLeftOut())
		}
		if em := emittedForKey(ls.h, key); em != 1 {
			t.Fatalf("openAtStop emitted = %d, want 1 (foreign slot preserved, failed exchange slot released once)", em)
		}
		if opened.Load() != closed.Load() {
			t.Fatalf("spill leak opened=%d closed=%d", opened.Load(), closed.Load())
		}
	})

	t.Run("non-open-at-stop-fault-scratch-fail-keeps-prior-slot", func(t *testing.T) {
		ls := newLeftOutSession(t)
		dir := t.TempDir()
		var opened, closed atomic.Int64
		firstHeadSent := make(chan struct{})
		ls.sess.Ctx = supervisor.WithBodySpillOpener(context.Background(), func() (supervisor.BodySpill, error) {
			n := opened.Add(1)
			f, err := os.CreateTemp(dir, "slot-non-oas-*.spill")
			if err != nil {
				return nil, err
			}
			var capBytes int64
			if n >= 2 {
				capBytes = 2 << 10
			}
			return &testTempBodySpill{f: f, maxBytes: capBytes, closed: &closed}, nil
		})
		t0 := time.Now().Add(-5 * time.Second)
		stopAt := t0.Add(time.Second)
		chunkPayload := bytes.Repeat([]byte("T"), 12<<10)
		chunkWire := []byte(fmt.Sprintf("%x\r\n%s\r\n0\r\n", len(chunkPayload), chunkPayload))

		var key any
		keyReady := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer ls.closeReq()
			defer ls.closeResp()
			// Exchange 1: held at stop with small body so openAtStopKey is set
			// and 1 open-at-stop slot is genuinely consumed on this connection.
			ls.sendReq([]byte("GET /first-oas HTTP/1.1\r\nHost: spill.local\r\n\r\n"), t0, t0)
			ls.sendResp([]byte("HTTP/1.1 200 OK\r\nContent-Length: 10\r\n\r\npart1"), t0.Add(time.Millisecond), t0.Add(time.Millisecond))
			close(firstHeadSent)
			time.Sleep(20 * time.Millisecond)
			ls.mgr.NoteStop(stopAt)
			k, perConn := openAtStopSessionKey(ls.sess)
			if !perConn {
				key = k
			}
			close(keyReady)
			ls.sess.DestStream.NoteCapturedThrough(stopAt.Add(time.Millisecond))
			// Wait for Exchange 1's open-at-stop mock to be emitted, then finish
			// Exchange 1's wire body and send Exchange 2, which hits a non-open-at-stop
			// partAnswerFault (client stopped reading in trailer) with scratch spill failure.
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				if key != nil && emittedForKey(ls.h, key) >= 1 {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			ls.sendResp([]byte("part2"), stopAt.Add(10*time.Millisecond), stopAt.Add(10*time.Millisecond))
			ls.sendReq([]byte("GET /second-part-fault HTTP/1.1\r\nHost: spill.local\r\n\r\n"), stopAt.Add(20*time.Millisecond), stopAt.Add(20*time.Millisecond))
			ls.sendResp([]byte("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n"), stopAt.Add(21*time.Millisecond), stopAt.Add(21*time.Millisecond))
			ls.sendResp(chunkWire, stopAt.Add(22*time.Millisecond), stopAt.Add(22*time.Millisecond))
			ls.sess.MarkPeerEndedBy(fakeconn.FromClient, false, supervisor.EndMayBeFault)
			ls.sess.MarkEndedWhereClientStopped()
		}()
		<-firstHeadSent
		if err := ls.h.recordV2(context.Background(), ls.sess); err != nil {
			t.Fatalf("recordV2: %v", err)
		}
		wg.Wait()
		<-keyReady
		close(ls.mocks)
		var got []*models.Mock
		for m := range ls.mocks {
			got = append(got, m)
		}
		if key == nil {
			t.Fatalf("expected session-wide open-at-stop key")
		}
		if len(got) != 1 || !strings.HasSuffix(got[0].Spec.HTTPReq.URL, "/first-oas") {
			t.Fatalf("mocks = %d, want 1 (/first-oas open-at-stop mock)", len(got))
		}
		if ls.mgr.MocksLeftOut() != 1 {
			t.Fatalf("MocksLeftOut = %d, want 1 (Exchange 2 scratch spill failure)", ls.mgr.MocksLeftOut())
		}
		if em := emittedForKey(ls.h, key); em != 1 {
			t.Fatalf("openAtStop emitted = %d, want 1 (non-open-at-stop fault scratch failure must not release prior open-at-stop slot)", em)
		}
		if opened.Load() != 2 || closed.Load() != 2 {
			t.Fatalf("spill open/close mismatch: opened=%d closed=%d, want 2/2", opened.Load(), closed.Load())
		}
	})
}

func TestReadResponseV2OrStop_MalformedHeaderConsumesPeekedChunk(t *testing.T) {
	badResp := []byte("HTTP/1.1 200 OK\r\nContent-Length: 5\r\nContent-Length: 10\r\n\r\nhello")

	t.Run("after_append_from_stream", func(t *testing.T) {
		// A response whose headers fail parseHeaders must defer the parse
		// error to frame.end so the peeked chunk is consumed from stream
		// before returning, matching readMessageV2OrStopWithHook.
		destCh := make(chan fakeconn.Chunk, 2)
		destCh <- fakeconn.Chunk{
			Dir:   fakeconn.FromDest,
			SeqNo: 1,
			Bytes: badResp,
		}
		close(destCh)
		src := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 51040}
		dst := &net.TCPAddr{IP: net.IPv4(10, 0, 0, 5), Port: 80}
		stream := fakeconn.New(destCh, src, dst)

		var msg []byte
		rs := &respSpillState{}
		defer rs.close()
		frame := &messageFrame{response: true, reqMethod: http.MethodGet, body: chunkedBody{response: true}}

		_, err := readResponseV2OrStopWithOpenTracker(context.Background(), stream, &msg, rs, frame, nil, nil, nil, false, nil, nil)
		if err == nil {
			t.Fatal("expected parse error for conflicting Content-Length headers, got nil")
		}
		if _, perr := stream.Peek(); !errors.Is(perr, io.EOF) {
			t.Fatalf("stream.Peek() after malformed header error = %v, want io.EOF (peeked chunk must be consumed)", perr)
		}
	})

	t.Run("prepopulated_msg_defers_parse_error", func(t *testing.T) {
		msg := append([]byte(nil), badResp...)
		rs := &respSpillState{}
		defer rs.close()
		frame := &messageFrame{response: true, reqMethod: http.MethodGet, body: chunkedBody{response: true}}

		transitioned, done, err := maybeStartRespSpillWithOpenTracker(context.Background(), &msg, rs, frame, false, nil, time.Time{})
		if transitioned || done || err != nil {
			t.Fatalf("maybeStartRespSpillWithOpenTracker(badResp) = (%v, %v, %v), want (false, false, nil)", transitioned, done, err)
		}
	})
}
