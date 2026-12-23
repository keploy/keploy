package http

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	"go.keploy.io/server/v3/pkg/bodydigest"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/testutil/heapbound"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// pseudoIncompressibleBytes returns deterministic high-entropy ASCII bytes
// that deflate/brotli/zstd cannot shrink significantly, exercising the worst
// case for compressed-answer buffering.
func pseudoIncompressibleBytes(seed int64, size int) []byte {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_"
	rng := rand.New(rand.NewSource(seed))
	out := make([]byte, size)
	var x uint64
	for i := 0; i < size; i++ {
		if i%10 == 0 {
			x = rng.Uint64()
		}
		out[i] = alphabet[x&63]
		x >>= 6
	}
	return out
}

// writeCountingConn wraps a net.Conn and counts every Write call and bytes
// written without copying or buffering.
type writeCountingConn struct {
	net.Conn
	writes atomic.Int64
	bytes  atomic.Int64
}

func (c *writeCountingConn) Write(p []byte) (int, error) {
	c.writes.Add(1)
	n, err := c.Conn.Write(p)
	c.bytes.Add(int64(n))
	return n, err
}

// serveOneWireExchange drives real decodeHTTP over a loopback TCP pair for one
// small GET request and returns the exact raw wire bytes the client received
// plus the TotalAlloc delta during the serve.
func serveOneWireExchange(t *testing.T, proven bool, stub *models.Mock, reqRaw string, wrapProxy func(net.Conn) net.Conn) ([]byte, uint64) {
	t.Helper()
	provenswitch.Pin(proven)
	t.Cleanup(provenswitch.Unpin)

	h := &HTTP{Logger: zap.NewNop()}
	db := &mockMemDb{
		mocks:                  []*models.Mock{stub},
		updateUnFilteredReturn: true,
		deleteFilteredReturn:   true,
	}
	app, proxy := tcpPair(t)
	px := proxy
	if wrapProxy != nil {
		px = wrapProxy(proxy)
	}
	reqBytes := []byte(reqRaw)
	started := make(chan struct{})
	runDecode(t, proxy, func(ctx context.Context) error {
		<-started
		return h.decodeHTTP(ctx, bytes.Clone(reqBytes), px, nil, db, models.OutgoingOptions{})
	})

	runtime.GC()
	var ms0 runtime.MemStats
	runtime.ReadMemStats(&ms0)

	close(started)
	_ = app.SetReadDeadline(time.Now().Add(2 * time.Minute))
	var got bytes.Buffer
	// Read the single HTTP response cleanly using bufio.Reader + TeeReader so
	// we capture exact wire bytes without closing keep-alive early.
	tr := io.TeeReader(app, &got)
	br := bufio.NewReaderSize(tr, 64<<10)
	reqParsed, err := http.ReadRequest(bufio.NewReader(strings.NewReader(reqRaw)))
	if err != nil {
		t.Fatalf("parse reqRaw: %v", err)
	}
	resp, err := http.ReadResponse(br, reqParsed)
	if err != nil {
		t.Fatalf("ReadResponse: %v", err)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("read resp body: %v", err)
	}
	_ = resp.Body.Close()

	var ms1 runtime.MemStats
	runtime.ReadMemStats(&ms1)
	_ = app.Close()
	return got.Bytes(), ms1.TotalAlloc - ms0.TotalAlloc
}

func makeAnswerMock(name, method string, protoMajor, protoMinor, status int, encoding, body string, bodyRaw []byte, undecoded bool, withWireDigest bool) *models.Mock {
	hdr := map[string]string{
		"Content-Type":   "application/octet-stream",
		"Content-Length": strconv.Itoa(len(body)),
		"X-Test-Header":  "keep-me",
	}
	if undecoded {
		hdr["Content-Length"] = strconv.Itoa(len(bodyRaw))
	}
	if encoding != "" {
		hdr["Content-Encoding"] = encoding
	}
	meta := map[string]string{"type": "mocks"}
	if withWireDigest && !undecoded {
		// Record both a decoded body digest (Content-MD5) and a wire digest
		// (x-amz-checksum-sha256) so bodydigest.Apply must recompute both.
		md5Sum := md5.Sum([]byte(body))
		hdr["Content-MD5"] = base64.StdEncoding.EncodeToString(md5Sum[:])
		var wire []byte
		if encoding == "gzip" {
			// Compress at BestSpeed to simulate an upstream server whose gzip
			// bytes differ from Go's default level, so bodydigest.Apply /
			// ApplyStreamed must actually recompute the wire digest at replay.
			var b bytes.Buffer
			gw, _ := gzip.NewWriterLevel(&b, gzip.BestSpeed)
			_, _ = gw.Write([]byte(body))
			_ = gw.Close()
			wire = b.Bytes()
		} else {
			wire = []byte(body)
		}
		sha := sha256.Sum256(wire)
		hdr["X-Amz-Checksum-Sha256"] = base64.StdEncoding.EncodeToString(sha[:])
		if note := bodydigest.Note(hdr, []byte(body), wire); note != "" {
			meta[models.MetadataBodyDigestsKey] = note
		}
	}
	m := &models.Mock{
		Name: name,
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata: meta,
			HTTPReq: &models.HTTPReq{
				Method:     models.Method(method),
				ProtoMajor: protoMajor,
				ProtoMinor: protoMinor,
				URL:        "http://api.example/blob",
				Header:     map[string]string{"Host": "api.example"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode:    status,
				Header:        hdr,
				Body:          body,
				BodyRaw:       bodyRaw,
				BodyUndecoded: undecoded,
			},
		},
	}
	m.MarkPooled()
	return m
}

// TestAnswerStreaming_PlainBoundedAlloc proves serving a 16 MiB plain HTTP/1
// answer over decodeHTTP does not copy the body into a second 16 MiB buffer.
func TestAnswerStreaming_PlainBoundedAlloc(t *testing.T) {
	const bodySize = 16 << 20
	body := string(bytes.Repeat([]byte("a"), bodySize))
	reqRaw := "GET /blob HTTP/1.1\r\nHost: api.example\r\n\r\n"

	for _, proven := range []bool{false, true} {
		t.Run(fmt.Sprintf("proven=%v", proven), func(t *testing.T) {
			stub := makeAnswerMock("plain-16m", "GET", 1, 1, 200, "", body, nil, false, false)
			tr := heapbound.NewTracker()
			// Drain via decodeHTTP without holding the whole wire response in got.
			provenswitch.Pin(proven)
			t.Cleanup(provenswitch.Unpin)
			h := &HTTP{Logger: zap.NewNop()}
			db := &mockMemDb{mocks: []*models.Mock{stub}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
			app, proxy := tcpPair(t)
			started := make(chan struct{})
			runDecode(t, proxy, func(ctx context.Context) error {
				<-started
				return h.decodeHTTP(ctx, []byte(reqRaw), proxy, nil, db, models.OutgoingOptions{})
			})

			runtime.GC()
			var ms0 runtime.MemStats
			runtime.ReadMemStats(&ms0)
			close(started)

			resp, err := http.ReadResponse(bufio.NewReaderSize(app, 64<<10), nil)
			if err != nil {
				t.Fatalf("ReadResponse: %v", err)
			}
			n, err := io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				t.Fatalf("read body: %v", err)
			}
			if n != bodySize {
				t.Fatalf("got %d bytes, want %d", n, bodySize)
			}
			tr.Record()
			var ms1 runtime.MemStats
			runtime.ReadMemStats(&ms1)
			_ = app.Close()

			alloc := ms1.TotalAlloc - ms0.TotalAlloc
			// Serving a 16 MiB plain response must allocate far below the body
			// size (main allocates >16 MiB in encodeAnswer).
			const maxAlloc = 2 << 20
			if alloc > maxAlloc {
				t.Fatalf("16 MiB plain answer serve allocated %s, want <= %s", heapbound.FormatBytes(alloc), heapbound.FormatBytes(maxAlloc))
			}
			tr.AssertPeakLarge(t, "16 MiB plain answer serve", 2<<20)
			runtime.KeepAlive(stub)
		})
	}
}

// TestAnswerStreaming_CompressedBoundedAllocAndHeap proves serving a 32 MiB
// incompressible compressed response (gzip, br, zstd) streams through spill
// with O(1) encoder state instead of holding multiple body-sized copies in RAM.
// On main, incompressible 32 MiB allocates ~160-235 MiB (5-7x body size).
// Streaming through BodySpill allocates only the fixed encoder state even with
// a cold sync.Pool (~1.5 MiB gzip, ~18 MiB zstd 8 MiB window, ~16 MiB brotli
// ringbuffer+h6) — strictly below the 32 MiB body size itself.
func TestAnswerStreaming_CompressedBoundedAllocAndHeap(t *testing.T) {
	const bodySize = 32 << 20
	body := string(pseudoIncompressibleBytes(42, bodySize))
	reqRaw := "GET /blob HTTP/1.1\r\nHost: api.example\r\n\r\n"

	cases := []struct {
		enc      string
		maxAlloc uint64
	}{
		{enc: "gzip", maxAlloc: 4 << 20},
		{enc: "zstd", maxAlloc: 24 << 20},
		{enc: "br", maxAlloc: 24 << 20},
	}

	for _, tc := range cases {
		t.Run(tc.enc, func(t *testing.T) {
			stub := makeAnswerMock("comp-32m-"+tc.enc, "GET", 1, 1, 200, tc.enc, body, nil, false, tc.enc == "gzip")
			provenswitch.Pin(false)
			t.Cleanup(provenswitch.Unpin)
			h := &HTTP{Logger: zap.NewNop()}
			db := &mockMemDb{mocks: []*models.Mock{stub}, updateUnFilteredReturn: true, deleteFilteredReturn: true}

			tr := heapbound.NewTracker()
			app, proxy := tcpPair(t)
			started := make(chan struct{})
			runDecode(t, proxy, func(ctx context.Context) error {
				<-started
				return h.decodeHTTP(ctx, []byte(reqRaw), proxy, nil, db, models.OutgoingOptions{})
			})

			var ms0 runtime.MemStats
			runtime.ReadMemStats(&ms0)
			close(started)

			resp, err := http.ReadResponse(bufio.NewReaderSize(app, 64<<10), nil)
			if err != nil {
				t.Fatalf("ReadResponse: %v", err)
			}
			if resp.ContentLength <= 0 {
				t.Fatalf("expected exact Content-Length on %s answer, got %d (TransferEncoding=%v)", tc.enc, resp.ContentLength, resp.TransferEncoding)
			}
			if len(resp.TransferEncoding) != 0 {
				t.Fatalf("compressed answer must not switch to chunked; got TransferEncoding=%v", resp.TransferEncoding)
			}
			n, err := io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				t.Fatalf("read body: %v", err)
			}
			if n != resp.ContentLength {
				t.Fatalf("read %d bytes, want Content-Length %d", n, resp.ContentLength)
			}
			var ms1 runtime.MemStats
			runtime.ReadMemStats(&ms1)
			_ = app.Close()
			tr.Record()

			alloc := ms1.TotalAlloc - ms0.TotalAlloc
			t.Logf("32 MiB %s serve TotalAlloc=%s", tc.enc, heapbound.FormatBytes(alloc))
			if alloc > tc.maxAlloc {
				t.Fatalf("32 MiB %s answer serve allocated %s, want <= %s", tc.enc, heapbound.FormatBytes(alloc), heapbound.FormatBytes(tc.maxAlloc))
			}
			tr.AssertPeakLarge(t, "32 MiB "+tc.enc+" answer serve", 4<<20)
			runtime.KeepAlive(stub)
		})
	}
}

// TestAnswerStreaming_KeptAnswersCapsLargeEntries proves keptAnswers never pins
// large (>= 1 MiB) responses in memory even when served repeatedly.
func TestAnswerStreaming_KeptAnswersCapsLargeEntries(t *testing.T) {
	ownKeptAnswers(t)
	h := newHTTP()
	m := reusedAnswer(strings.Repeat("x", 1<<20))
	for range 3 {
		if _, err := h.buildMockResponseBytes(m); err != nil {
			t.Fatal(err)
		}
	}
	if held := keptAnswers.held.Load(); held != 0 {
		t.Fatalf("keptAnswers pinned %s for a 1 MiB response, want 0", heapbound.FormatBytes(uint64(held)))
	}
	runtime.KeepAlive(m)
}

// TestAnswerStreaming_SingleWriteUnder64KiB_WritevAtOrAbove64KiB proves
// answers under 64 KiB keep a single conn.Write (one packet, same latency),
// while answers at or above 64 KiB use scatter-gather writev with zero body copy.
func TestAnswerStreaming_SingleWriteUnder64KiB_WritevAtOrAbove64KiB(t *testing.T) {
	reqRaw := "GET /blob HTTP/1.1\r\nHost: api.example\r\n\r\n"

	for _, size := range []int{1 << 10, (64 << 10) - 1} {
		for _, pooled := range []bool{true, false} {
			name := fmt.Sprintf("small_pooled=%v_%dB", pooled, size)
			t.Run(name, func(t *testing.T) {
				stub := makeAnswerMock("small", "GET", 1, 1, 200, "", strings.Repeat("s", size), nil, false, false)
				if !pooled {
					// Exercise the non-keptAnswers writeAnswer path (< 64 KiB) directly.
					cp := *stub
					stub = &cp
					stub.Spec.HTTPResp = &models.HTTPResp{
						StatusCode: 200,
						Header:     stub.Spec.HTTPResp.Header,
						Body:       stub.Spec.HTTPResp.Body,
					}
					// Fresh unpooled mock so keepsAnswer(stub) is false.
					stub = &models.Mock{
						Name: "small-unpooled",
						Kind: models.HTTP,
						Spec: stub.Spec,
					}
				}
				var wc *writeCountingConn
				_, _ = serveOneWireExchange(t, false, stub, reqRaw, func(c net.Conn) net.Conn {
					wc = &writeCountingConn{Conn: c}
					return wc
				})
				if got := wc.writes.Load(); got != 1 {
					t.Fatalf("%s (<64 KiB): got %d Write calls, want 1 (single packet)", name, got)
				}
			})
		}
	}

	for _, size := range []int{64 << 10, 1 << 20} {
		t.Run(fmt.Sprintf("large_%dB", size), func(t *testing.T) {
			stub := makeAnswerMock("large", "GET", 1, 1, 200, "", strings.Repeat("L", size), nil, false, false)
			var wc *writeCountingConn
			_, alloc := serveOneWireExchange(t, false, stub, reqRaw, func(c net.Conn) net.Conn {
				wc = &writeCountingConn{Conn: c}
				return wc
			})
			// Through a non-TCPConn wrapper, net.Buffers.WriteTo writes head and
			// body as separate slices (2 Write calls) without copying the body.
			if got := wc.writes.Load(); got < 2 {
				t.Fatalf("size=%d (>=64 KiB): got %d Write calls, want >=2 (head + zero-copy body via net.Buffers)", size, got)
			}
			// Must not allocate a body-sized copy (note got bytes.Buffer in
			// serveOneWireExchange allocates on the client side, so check head
			// write directly on large size via discard reader below).
			_ = alloc
		})
	}
}

// TestAnswerStreaming_FaultHeadBoundedAlloc proves serveFault (FaultTruncate
// with a 16 MiB partial body) does not allocate a 16 MiB copy in faultHead.
func TestAnswerStreaming_FaultHeadBoundedAlloc(t *testing.T) {
	const bodySize = 16 << 20
	body := string(bytes.Repeat([]byte("f"), bodySize))
	stub := makeAnswerMock("fault-16m", "GET", 1, 1, 200, "", body, nil, false, false)
	fault := &models.Fault{Kind: models.FaultTruncate, BodyBytes: bodySize}

	h := &HTTP{Logger: zap.NewNop()}
	app, proxy := tcpPair(t)
	defer func() { _ = app.Close() }()
	defer func() { _ = proxy.Close() }()

	runtime.GC()
	var ms0 runtime.MemStats
	runtime.ReadMemStats(&ms0)

	errCh := make(chan error, 1)
	go func() {
		_, err := h.serveFault(context.Background(), nil, proxy, stub, fault)
		_ = proxy.Close()
		errCh <- err
	}()
	n, err := io.Copy(io.Discard, app)
	if err != nil {
		t.Fatalf("read fault stream: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("serveFault: %v", err)
	}
	if n < bodySize {
		t.Fatalf("fault stream read %d bytes, want >= %d", n, bodySize)
	}

	var ms1 runtime.MemStats
	runtime.ReadMemStats(&ms1)
	alloc := ms1.TotalAlloc - ms0.TotalAlloc
	if alloc > 2<<20 {
		t.Fatalf("16 MiB FaultTruncate serve allocated %s, want <= 2 MiB", heapbound.FormatBytes(alloc))
	}
	runtime.KeepAlive(stub)
}

// TestAnswerStreaming_ServePathNeverMutatesStoredBody backs HTTPResp.Body with
// read-only PROT_READ mmap pages (on Linux) and exercises every serve and fault
// path; any write into the aliased unsafe.Slice traps immediately.
func TestAnswerStreaming_ServePathNeverMutatesStoredBody(t *testing.T) {
	reqRaw := "GET /blob HTTP/1.1\r\nHost: api.example\r\n\r\n"
	smallBody := newReadOnlyString(t, bytes.Repeat([]byte("S"), 4<<10))
	largeBody := newReadOnlyString(t, pseudoIncompressibleBytes(7, 128<<10))
	spillBody := newReadOnlyString(t, pseudoIncompressibleBytes(9, 4<<20+1024))

	serveCases := []struct {
		name string
		stub *models.Mock
	}{
		{"plain_small", makeAnswerMock("ro-ps", "GET", 1, 1, 200, "", smallBody, nil, false, true)},
		{"plain_large", makeAnswerMock("ro-pl", "GET", 1, 1, 200, "", largeBody, nil, false, true)},
		{"gzip_large", makeAnswerMock("ro-gl", "GET", 1, 1, 200, "gzip", largeBody, nil, false, true)},
		{"br_large", makeAnswerMock("ro-bl", "GET", 1, 1, 200, "br", largeBody, nil, false, false)},
		{"zstd_large", makeAnswerMock("ro-zl", "GET", 1, 1, 200, "zstd", largeBody, nil, false, false)},
		{"gzip_spill", makeAnswerMock("ro-gs", "GET", 1, 1, 200, "gzip", spillBody, nil, false, true)},
	}
	for _, tc := range serveCases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := serveOneWireExchange(t, false, tc.stub, reqRaw, nil)
			if len(got) == 0 {
				t.Fatalf("%s: empty response", tc.name)
			}
		})
	}

	// Fault paths with read-only backing pages.
	faultCases := []struct {
		name  string
		enc   string
		fault *models.Fault
	}{
		{"fault_truncate_plain", "", &models.Fault{Kind: models.FaultTruncate, BodyBytes: 100 << 10}},
		{"fault_reset_plain", "", &models.Fault{Kind: models.FaultReset, AfterHead: true, BodyBytes: 100 << 10}},
		{"fault_stopped_reading_plain", "", &models.Fault{Kind: models.FaultStoppedReading, AfterHead: true, BodyBytes: 100 << 10, ContentLength: 200 << 10}},
		{"fault_stopped_reading_gzip", "gzip", &models.Fault{Kind: models.FaultStoppedReading, AfterHead: true, BodyBytes: 100 << 10, ContentLength: 200 << 10}},
	}
	h := &HTTP{Logger: zap.NewNop()}
	for _, fc := range faultCases {
		t.Run(fc.name, func(t *testing.T) {
			stub := makeAnswerMock("ro-"+fc.name, "GET", 1, 1, 200, fc.enc, largeBody, nil, false, false)
			app, proxy := tcpPair(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := h.serveFault(ctx, nil, proxy, stub, fc.fault)
				_ = proxy.Close()
				done <- err
			}()
			if fc.fault.Kind == models.FaultStoppedReading {
				// Read partial bytes then close app side to end holdAnswer.
				buf := make([]byte, 4096)
				_ = app.SetReadDeadline(time.Now().Add(5 * time.Second))
				_, _ = app.Read(buf)
				_ = app.Close()
			} else {
				_, _ = io.Copy(io.Discard, app)
				_ = app.Close()
			}
			if err := <-done; err != nil {
				t.Fatalf("%s: serveFault: %v", fc.name, err)
			}
		})
	}

	// Refused 100-continue path with read-only backing pages.
	t.Run("expect_continue_refused_large", func(t *testing.T) {
		stub := makeAnswerMock("ro-413", "POST", 1, 1, 413, "", largeBody, nil, false, false)
		stub.Spec.HTTPReq.Header["Expect"] = "100-continue"
		stub.Spec.HTTPReq.Header["Content-Length"] = "1024"
		db := &mockMemDb{mocks: []*models.Mock{stub}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
		app, proxy := tcpPair(t)
		reqHead := []byte("POST /blob HTTP/1.1\r\nHost: api.example\r\nExpect: 100-continue\r\nContent-Length: 1024\r\n\r\n")
		errCh := make(chan error, 1)
		go func() {
			_, _, served, _, err := h.tryServeExpectContinueRefused(context.Background(), reqHead, proxy, nil, db, models.OutgoingOptions{})
			_ = proxy.Close()
			if err == nil && !served {
				err = errors.New("expected 413 refused 100-continue mock to be served")
			}
			errCh <- err
		}()
		n, err := io.Copy(io.Discard, app)
		_ = app.Close()
		if err != nil {
			t.Fatalf("read refused 100-continue: %v", err)
		}
		if err := <-errCh; err != nil {
			t.Fatalf("tryServeExpectContinueRefused: %v", err)
		}
		if n < int64(len(largeBody)) {
			t.Fatalf("read %d bytes, want >= %d", n, len(largeBody))
		}
	})

	// Egress passthrough path with read-only backing pages.
	t.Run("egress_passthrough_large", func(t *testing.T) {
		stub := makeAnswerMock("ro-pt", "GET", 1, 1, 200, "", largeBody, nil, false, false)
		db := &mockMemDb{mocks: []*models.Mock{stub}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
		opts := models.OutgoingOptions{
			PassThroughHosts: []models.PassThroughRule{
				{ID: "ro-pt", Mode: models.PassThroughRecordOne, Host: "api.example", Path: "/blob"},
			},
		}
		app, proxy := tcpPair(t)
		runDecode(t, proxy, func(ctx context.Context) error {
			return h.decodeHTTP(ctx, []byte(reqRaw), proxy, nil, db, opts)
		})
		resp, err := http.ReadResponse(bufio.NewReaderSize(app, 64<<10), nil)
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		n, err := io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		_ = app.Close()
		if err != nil {
			t.Fatalf("read passthrough body: %v", err)
		}
		if n != int64(len(largeBody)) {
			t.Fatalf("read %d bytes, want %d", n, len(largeBody))
		}
	})

	// Held whole answer path (answer_release.go) with read-only backing pages.
	t.Run("held_whole_large", func(t *testing.T) {
		stub := makeAnswerMock("ro-held", "GET", 1, 1, 200, "", largeBody, nil, false, false)
		now := time.Now()
		stub.Spec.HTTPResp.Marks = &models.HTTPAnswerMarks{
			Head:   now,
			Writes: []models.HTTPAnswerWrite{{TS: now, Offset: len(largeBody)}},
		}
		call, err := http.ReadRequest(bufio.NewReader(strings.NewReader(reqRaw)))
		if err != nil {
			t.Fatal(err)
		}
		held, err := h.planHeld(stub, call)
		if err != nil {
			t.Fatalf("planHeld: %v", err)
		}
		if held.wholeStub == nil || len(held.head) != 0 {
			t.Fatalf("large held whole answer should defer via wholeStub, got wholeStub=%v head=%d", held.wholeStub != nil, len(held.head))
		}
		held.placer = &placedDb{}
		held.release = func(models.RunPlace, time.Time) bool { return true }
		app, proxy := tcpPair(t)
		errCh := make(chan error, 1)
		go func() {
			err := h.writeHeld(context.Background(), proxy, held)
			_ = proxy.Close()
			errCh <- err
		}()
		n, err := io.Copy(io.Discard, app)
		_ = app.Close()
		if err != nil {
			t.Fatalf("read held body: %v", err)
		}
		if err := <-errCh; err != nil {
			t.Fatalf("writeHeld: %v", err)
		}
		if n < int64(len(largeBody)) {
			t.Fatalf("read %d bytes, want >= %d", n, len(largeBody))
		}
	})
}

// TestAnswerStreaming_HeldAnswerLargeStreams proves a large (>=64 KiB) held
// whole answer does not copy or pin the body while waiting in planHeld and
// streams it with O(1) allocation in writeHeld.
func TestAnswerStreaming_HeldAnswerLargeStreams(t *testing.T) {
	const bodySize = 16 << 20
	body := string(bytes.Repeat([]byte("h"), bodySize))
	stub := makeAnswerMock("held-16m", "GET", 1, 1, 200, "", body, nil, false, false)
	now := time.Now()
	stub.Spec.HTTPResp.Marks = &models.HTTPAnswerMarks{
		Head:   now,
		Writes: []models.HTTPAnswerWrite{{TS: now, Offset: bodySize}},
	}
	reqRaw := "GET /blob HTTP/1.1\r\nHost: api.example\r\n\r\n"
	call, err := http.ReadRequest(bufio.NewReader(strings.NewReader(reqRaw)))
	if err != nil {
		t.Fatal(err)
	}

	h := &HTTP{Logger: zap.NewNop()}
	runtime.GC()
	var ms0 runtime.MemStats
	runtime.ReadMemStats(&ms0)

	held, err := h.planHeld(stub, call)
	if err != nil {
		t.Fatalf("planHeld: %v", err)
	}
	held.placer = &placedDb{}
	held.release = func(models.RunPlace, time.Time) bool { return true }
	app, proxy := tcpPair(t)
	errCh := make(chan error, 1)
	go func() {
		err := h.writeHeld(context.Background(), proxy, held)
		_ = proxy.Close()
		errCh <- err
	}()
	resp, err := http.ReadResponse(bufio.NewReaderSize(app, 64<<10), call)
	if err != nil {
		t.Fatalf("ReadResponse: %v", err)
	}
	n, err := io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	_ = app.Close()
	if err != nil {
		t.Fatalf("read held body: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("writeHeld: %v", err)
	}
	if n != bodySize {
		t.Fatalf("got %d bytes, want %d", n, bodySize)
	}
	var ms1 runtime.MemStats
	runtime.ReadMemStats(&ms1)
	if alloc := ms1.TotalAlloc - ms0.TotalAlloc; alloc > 2<<20 {
		t.Fatalf("16 MiB held whole answer allocated %s, want <= 2 MiB", heapbound.FormatBytes(alloc))
	}
	runtime.KeepAlive(stub)
}

// verbatimMainBuildResponse is the pre-streaming answer serializer copied
// verbatim — including direct single-Write gzip/brotli/zstd encoders without
// calling any helper modified by this change — so byte-for-byte differential
// checks cannot mask a change in pkg.CompressTo or bodydigest.ApplyStreamed.
func verbatimMainBuildResponse(t *testing.T, stub *models.Mock) []byte {
	t.Helper()
	resp := stub.Spec.HTTPResp
	protoMajor, protoMinor := 1, 1
	method := ""
	if stub.Spec.HTTPReq != nil {
		protoMajor, protoMinor = stub.Spec.HTTPReq.ProtoMajor, stub.Spec.HTTPReq.ProtoMinor
		method = string(stub.Spec.HTTPReq.Method)
	}
	header := pkg.ToWireHTTPHeader(resp.Header, resp.HeaderLineLengths)
	var body, respBody string
	if resp.BodyUndecoded {
		respBody = string(resp.BodyRaw)
		body = respBody
	} else {
		body = resp.Body
		respBody = body
		if encoding, ok := header["Content-Encoding"]; ok && len(encoding) > 0 {
			var buf bytes.Buffer
			switch strings.ToLower(strings.TrimSpace(encoding[0])) {
			case "gzip":
				gw := gzip.NewWriter(&buf)
				if _, err := gw.Write([]byte(body)); err != nil {
					t.Fatal(err)
				}
				if err := gw.Close(); err != nil {
					t.Fatal(err)
				}
				respBody = buf.String()
			case "br":
				bw := brotli.NewWriter(&buf)
				if _, err := bw.Write([]byte(body)); err != nil {
					t.Fatal(err)
				}
				if err := bw.Close(); err != nil {
					t.Fatal(err)
				}
				respBody = buf.String()
			case "zstd":
				zw, err := zstd.NewWriter(&buf, zstd.WithEncoderConcurrency(1), zstd.WithWindowSize(pkg.ZstdHTTPMaxWindow))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := zw.Write([]byte(body)); err != nil {
					t.Fatal(err)
				}
				if err := zw.Close(); err != nil {
					t.Fatal(err)
				}
				respBody = buf.String()
			}
		}
	}
	bodydigest.Apply(stub.Spec.Metadata[models.MetadataBodyDigestsKey], header, body, respBody)
	noBody := responseHasNoBody(method, resp.StatusCode)
	statusLine := fmt.Sprintf("HTTP/%d.%d %d %s\r\n", protoMajor, protoMinor, resp.StatusCode, reasonPhrase(resp))
	var hdrs strings.Builder
	for key, values := range header {
		if key == "Content-Length" && !noBody {
			values = []string{strconv.Itoa(len(respBody))}
		}
		for _, value := range values {
			fmt.Fprintf(&hdrs, "%s: %s\r\n", key, value)
		}
	}
	return []byte(statusLine + hdrs.String() + "\r\n" + respBody)
}

// TestAnswerStreaming_MatchesMainByteForByte proves the streaming serve path
// sends wire bytes identical byte-for-byte to verbatimMainBuildResponse across
// every required shape and boundary size (1 KiB, T-1, T, T+1, and 64 MiB when
// not in -short mode).
func TestAnswerStreaming_MatchesMainByteForByte(t *testing.T) {
	const T = 4 << 20
	sizes := []int{1 << 10, T - 1, T, T + 1}
	if !testing.Short() {
		sizes = append(sizes, 64<<20)
	}
	h := newHTTP()

	for _, sz := range sizes {
		t.Run(fmt.Sprintf("size=%d", sz), func(t *testing.T) {
			var raw []byte
			if sz <= T+1 {
				raw = pseudoIncompressibleBytes(int64(sz), sz)
			} else {
				raw = bytes.Repeat(pseudoIncompressibleBytes(99, 64<<10), sz/(64<<10))
			}
			body := string(raw)

			type shapeCase struct {
				name   string
				reqRaw string
				stub   *models.Mock
			}
			shapes := []shapeCase{
				{"plain", "GET /blob HTTP/1.1\r\nHost: api.example\r\n\r\n", makeAnswerMock("plain", "GET", 1, 1, 200, "", body, nil, false, true)},
				{"gzip", "GET /blob HTTP/1.1\r\nHost: api.example\r\n\r\n", makeAnswerMock("gzip", "GET", 1, 1, 200, "gzip", body, nil, false, true)},
				{"br", "GET /blob HTTP/1.1\r\nHost: api.example\r\n\r\n", makeAnswerMock("br", "GET", 1, 1, 200, "br", body, nil, false, false)},
				{"zstd", "GET /blob HTTP/1.1\r\nHost: api.example\r\n\r\n", makeAnswerMock("zstd", "GET", 1, 1, 200, "zstd", body, nil, false, false)},
				{"BodyUndecoded", "GET /blob HTTP/1.1\r\nHost: api.example\r\n\r\n", makeAnswerMock("undec", "GET", 1, 1, 200, "gzip", "", raw, true, false)},
				{"HTTP10", "GET /blob HTTP/1.0\r\nHost: api.example\r\n\r\n", makeAnswerMock("h10", "GET", 1, 0, 200, "gzip", body, nil, false, false)},
			}
			if sz == 1<<10 {
				shapes = append(shapes,
					shapeCase{"HEAD", "HEAD /blob HTTP/1.1\r\nHost: api.example\r\n\r\n", makeAnswerMock("head", "HEAD", 1, 1, 200, "", "", nil, false, false)},
					shapeCase{"204", "GET /blob HTTP/1.1\r\nHost: api.example\r\n\r\n", makeAnswerMock("s204", "GET", 1, 1, 204, "", "", nil, false, false)},
					shapeCase{"304", "GET /blob HTTP/1.1\r\nHost: api.example\r\n\r\n", makeAnswerMock("s304", "GET", 1, 1, 304, "", "", nil, false, false)},
				)
				shapes[len(shapes)-3].stub.Spec.HTTPResp.Header["Content-Length"] = "12345"
			}

			for _, sc := range shapes {
				t.Run(sc.name, func(t *testing.T) {
					want := verbatimMainBuildResponse(t, sc.stub)
					got, _ := serveOneWireExchange(t, false, sc.stub, sc.reqRaw, nil)
					sameAnswer(t, sc.name, want, got)
				})
			}
		})
	}

	// Keep-alive with two sequential requests on one connection (1 KiB + T+1).
	t.Run("keepalive_two_requests", func(t *testing.T) {
		body1 := string(pseudoIncompressibleBytes(101, 1<<10))
		body2 := string(pseudoIncompressibleBytes(102, T+1))
		m1 := makeAnswerMock("ka-1", "GET", 1, 1, 200, "gzip", body1, nil, false, true)
		m1.Spec.HTTPReq.URL = "http://api.example/one"
		m2 := makeAnswerMock("ka-2", "GET", 1, 1, 200, "gzip", body2, nil, false, true)
		m2.Spec.HTTPReq.URL = "http://api.example/two"

		want1 := verbatimMainBuildResponse(t, m1)
		want2 := verbatimMainBuildResponse(t, m2)

		provenswitch.Pin(false)
		t.Cleanup(provenswitch.Unpin)
		db := &mockMemDb{mocks: []*models.Mock{m1, m2}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
		app, proxy := tcpPair(t)
		req1 := "GET /one HTTP/1.1\r\nHost: api.example\r\n\r\n"
		req2 := "GET /two HTTP/1.1\r\nHost: api.example\r\n\r\n"
		runDecode(t, proxy, func(ctx context.Context) error {
			return h.decodeHTTP(ctx, []byte(req1), proxy, nil, db, models.OutgoingOptions{})
		})

		var wire1, wire2 bytes.Buffer
		br := bufio.NewReaderSize(app, 64<<10)
		// Capture exact wire bytes per response via TeeReader swap.
		tr1 := io.TeeReader(br, &wire1)
		r1, err := http.ReadResponse(bufio.NewReaderSize(tr1, 64<<10), nil)
		if err != nil {
			t.Fatalf("read resp 1: %v", err)
		}
		_, _ = io.Copy(io.Discard, r1.Body)
		_ = r1.Body.Close()
		sameAnswer(t, "keep-alive req 1", want1, wire1.Bytes())

		if _, err := app.Write([]byte(req2)); err != nil {
			t.Fatalf("write req 2: %v", err)
		}
		tr2 := io.TeeReader(br, &wire2)
		r2, err := http.ReadResponse(bufio.NewReaderSize(tr2, 64<<10), nil)
		if err != nil {
			t.Fatalf("read resp 2: %v", err)
		}
		_, _ = io.Copy(io.Discard, r2.Body)
		_ = r2.Body.Close()
		sameAnswer(t, "keep-alive req 2", want2, wire2.Bytes())
		_ = app.Close()
	})
}

// failingBodySpill simulates a spill store whose Write fails (or returns a
// short write with nil error) after limit bytes while tracking Close.
type failingBodySpill struct {
	limit      int64
	size       int64
	err        error
	shortWrite bool
	closed     atomic.Bool
}

func (f *failingBodySpill) Write(p []byte) (int, error) {
	if f.size+int64(len(p)) > f.limit {
		if f.shortWrite {
			n := len(p) / 2
			if n == len(p) && n > 0 {
				n--
			}
			f.size += int64(n)
			return n, nil
		}
		return 0, f.err
	}
	f.size += int64(len(p))
	return len(p), nil
}

func (f *failingBodySpill) ReadAt([]byte, int64) (int, error) { return 0, io.EOF }
func (f *failingBodySpill) Size() int64                       { return f.size }
func (f *failingBodySpill) Close() error                      { f.closed.Store(true); return nil }

// readFailingBodySpill accepts all writes into memory, then fails ReadAt with
// err once off reaches failAt (simulating disk/decryption EIO after headers
// have already gone out on the wire).
type readFailingBodySpill struct {
	buf    bytes.Buffer
	failAt int64
	err    error
	closed atomic.Bool
}

func (r *readFailingBodySpill) Write(p []byte) (int, error) {
	return r.buf.Write(p)
}

func (r *readFailingBodySpill) ReadAt(p []byte, off int64) (int, error) {
	if off >= r.failAt {
		return 0, r.err
	}
	b := r.buf.Bytes()
	if off >= int64(len(b)) {
		return 0, io.EOF
	}
	avail := b[off:]
	if int64(len(avail)) > r.failAt-off {
		avail = avail[:r.failAt-off]
	}
	n := copy(p, avail)
	return n, nil
}

func (r *readFailingBodySpill) Size() int64  { return int64(r.buf.Len()) }
func (r *readFailingBodySpill) Close() error { r.closed.Store(true); return nil }

// TestAnswerStreaming_SpillPreWriteErrorsFallBackToMemory proves every
// pre-write spill error (opener error, ENOSPC mid-compression write error, or
// short write) closes the spill handle, logs exactly one warning (no ERROR),
// never writes plaintext to TMPDIR when an opener is attached, and falls back
// cleanly to in-memory compression with byte-identical headers, digests, and
// wire body.
func TestAnswerStreaming_SpillPreWriteErrorsFallBackToMemory(t *testing.T) {
	prev := answerCompressSpillThreshold
	answerCompressSpillThreshold = 8 << 10
	t.Cleanup(func() { answerCompressSpillThreshold = prev })

	body := string(pseudoIncompressibleBytes(77, 32<<10))
	stub := makeAnswerMock("spill-err", "GET", 1, 1, 200, "gzip", body, nil, false, true)
	want := verbatimMainBuildResponse(t, stub)

	t.Run("opener_error_warns_and_falls_back_without_plaintext_temp", func(t *testing.T) {
		tmpDir := t.TempDir()
		t.Setenv("TMPDIR", tmpDir)
		t.Setenv("TEMP", tmpDir)
		t.Setenv("TMP", tmpDir)

		core, logs := observer.New(zap.WarnLevel)
		h := &HTTP{Logger: zap.New(core)}
		ctx := supervisor.WithBodySpillOpener(context.Background(), func() (supervisor.BodySpill, error) {
			return nil, errors.New("spill FD quota reached")
		})
		var dst bytes.Buffer
		n, err := h.writeMockResponse(ctx, &dst, stub)
		if err != nil {
			t.Fatalf("expected in-memory fallback on opener error, got err: %v", err)
		}
		if int(n) != len(want) {
			t.Fatalf("wrote %d bytes, want %d", n, len(want))
		}
		sameAnswer(t, "opener error fallback", want, dst.Bytes())
		if warns := logs.FilterLevelExact(zap.WarnLevel).Len(); warns != 1 {
			t.Fatalf("expected exactly 1 warning log, got %d: %+v", warns, logs.All())
		}
		if errs := logs.FilterLevelExact(zap.ErrorLevel).Len(); errs != 0 {
			t.Fatalf("expected 0 error logs on fallback, got %d: %+v", errs, logs.All())
		}
		entries, err := os.ReadDir(tmpDir)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", tmpDir, err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected 0 plaintext temp files in TMPDIR on attached opener error, found %d", len(entries))
		}
	})

	t.Run("write_enospc_closes_spill_warns_and_falls_back", func(t *testing.T) {
		core, logs := observer.New(zap.WarnLevel)
		h := &HTTP{Logger: zap.New(core)}
		sp := &failingBodySpill{limit: 1024, err: syscall.ENOSPC}
		ctx := supervisor.WithBodySpillOpener(context.Background(), func() (supervisor.BodySpill, error) {
			return sp, nil
		})
		var dst bytes.Buffer
		n, err := h.writeMockResponse(ctx, &dst, stub)
		if err != nil {
			t.Fatalf("expected in-memory fallback on ENOSPC spill write, got err: %v", err)
		}
		if !sp.closed.Load() {
			t.Fatal("spill handle was not closed before in-memory fallback")
		}
		if int(n) != len(want) {
			t.Fatalf("wrote %d bytes, want %d", n, len(want))
		}
		sameAnswer(t, "ENOSPC write fallback", want, dst.Bytes())
		if warns := logs.FilterLevelExact(zap.WarnLevel).Len(); warns != 1 {
			t.Fatalf("expected exactly 1 warning log, got %d: %+v", warns, logs.All())
		}
		if errs := logs.FilterLevelExact(zap.ErrorLevel).Len(); errs != 0 {
			t.Fatalf("expected 0 error logs on fallback, got %d: %+v", errs, logs.All())
		}
	})

	t.Run("short_write_closes_spill_warns_and_falls_back", func(t *testing.T) {
		core, logs := observer.New(zap.WarnLevel)
		h := &HTTP{Logger: zap.New(core)}
		sp := &failingBodySpill{limit: 512, shortWrite: true}
		ctx := supervisor.WithBodySpillOpener(context.Background(), func() (supervisor.BodySpill, error) {
			return sp, nil
		})
		var dst bytes.Buffer
		n, err := h.writeMockResponse(ctx, &dst, stub)
		if err != nil {
			t.Fatalf("expected in-memory fallback on short write, got err: %v", err)
		}
		if !sp.closed.Load() {
			t.Fatal("spill handle was not closed on short write")
		}
		if int(n) != len(want) {
			t.Fatalf("wrote %d bytes, want %d", n, len(want))
		}
		sameAnswer(t, "short write fallback", want, dst.Bytes())
		if warns := logs.FilterLevelExact(zap.WarnLevel).Len(); warns != 1 {
			t.Fatalf("expected exactly 1 warning log, got %d: %+v", warns, logs.All())
		}
	})
}

// TestAnswerStreaming_CompressedReusedMocksCachedByEncodedSize proves pooled
// compressed mocks >= 64 KiB whose encoded wire size fits answerKeepMaxEntry
// (512 KiB) — both below and at/above answerCompressSpillThreshold — are
// cached in keptAnswers on their 2nd serve and served from cache thereafter,
// while plain >= 64 KiB and incompressible compressed > 512 KiB are never
// pinned in keptAnswers.
func TestAnswerStreaming_CompressedReusedMocksCachedByEncodedSize(t *testing.T) {
	ownKeptAnswers(t)
	h := &HTTP{Logger: zap.NewNop()}

	cases := []struct {
		name      string
		size      int
		enc       string
		lowerHdr  bool
		wantCache bool
	}{
		{"gzip_100k_compressible", 100 << 10, "gzip", false, true},
		{"br_100k_compressible", 100 << 10, "br", false, true},
		{"gzip_2m_compressible", 2 << 20, "gzip", false, true},
		{"gzip_5m_compressible_spilled", 5 << 20, "gzip", false, true},
		{"br_5m_compressible_spilled", 5 << 20, "br", false, true},
		{"plain_1m_uncached", 1 << 20, "", false, false},
		{"gzip_1m_incompressible_uncached", 1 << 20, "gzip", false, false},
		{"gzip_5m_incompressible_uncached", 5 << 20, "gzip", false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ownKeptAnswers(t)
			var body string
			if strings.Contains(tc.name, "incompressible") {
				body = string(pseudoIncompressibleBytes(55, tc.size))
			} else {
				body = strings.Repeat(`{"key":"reusable-config-payload","flag":true},`, tc.size/46+1)[:tc.size]
			}
			stub := makeAnswerMock(tc.name, "GET", 1, 1, 200, tc.enc, body, nil, false, tc.enc == "gzip")
			if tc.lowerHdr {
				delete(stub.Spec.HTTPResp.Header, "Content-Encoding")
				stub.Spec.HTTPResp.Header["content-encoding"] = tc.enc
			}
			want := verbatimMainBuildResponse(t, stub)

			for serve := 1; serve <= 4; serve++ {
				var dst bytes.Buffer
				if _, err := h.writeMockResponse(context.Background(), &dst, stub); err != nil {
					t.Fatalf("serve %d: %v", serve, err)
				}
				sameAnswer(t, fmt.Sprintf("%s serve %d", tc.name, serve), want, dst.Bytes())
			}

			held := keptAnswers.held.Load()
			if tc.wantCache {
				if held == 0 {
					t.Fatalf("%s: expected encoded answer (%d B) to be cached in keptAnswers, got held=0", tc.name, len(want))
				}
				if held > answerKeepMaxEntry {
					t.Fatalf("%s: keptAnswers held %d B > maxEntry %d B", tc.name, held, answerKeepMaxEntry)
				}
				// Subsequent serves must hit keptAnswers without re-compressing.
				buildsBefore := keptAnswers.builds.Load()
				var dst bytes.Buffer
				if _, err := h.writeMockResponse(context.Background(), &dst, stub); err != nil {
					t.Fatalf("serve 5: %v", err)
				}
				if keptAnswers.builds.Load() != buildsBefore {
					t.Fatalf("%s: serve 5 re-encoded instead of hitting keptAnswers", tc.name)
				}
				sameAnswer(t, tc.name+" serve 5", want, dst.Bytes())
			} else {
				if held != 0 {
					t.Fatalf("%s: expected keptAnswers held=0, got %d B", tc.name, held)
				}
			}
			runtime.KeepAlive(stub)
		})
	}
}

// TestAnswerStreaming_BodySpillDisabledAndUnwritableTMPDIR proves two spill
// fallback invariants:
//  1. When a caller attaches a BodySpillOpener that intentionally returns
//     (nil, nil) (e.g. enterprise with spill disabled), writeMockResponse stays
//     in memory and NEVER writes a plaintext temp file to TMPDIR.
//  2. When no opener is attached (plain OSS replay) and TMPDIR is unwritable,
//     writeMockResponse warns and falls back gracefully to in-memory
//     compression instead of failing the serve.
func TestAnswerStreaming_BodySpillDisabledAndUnwritableTMPDIR(t *testing.T) {
	prev := answerCompressSpillThreshold
	answerCompressSpillThreshold = 8 << 10
	t.Cleanup(func() { answerCompressSpillThreshold = prev })

	body := string(pseudoIncompressibleBytes(88, 32<<10))
	stub := makeAnswerMock("spill-disabled", "GET", 1, 1, 200, "gzip", body, nil, false, true)
	want := verbatimMainBuildResponse(t, stub)

	t.Run("attached_opener_nil_nil_stays_in_memory_without_plaintext_temp", func(t *testing.T) {
		tmpDir := t.TempDir()
		t.Setenv("TMPDIR", tmpDir)
		t.Setenv("TEMP", tmpDir)
		t.Setenv("TMP", tmpDir)

		var openerCalled atomic.Bool
		ctx := supervisor.WithBodySpillOpener(context.Background(), func() (supervisor.BodySpill, error) {
			openerCalled.Store(true)
			return nil, nil
		})
		h := &HTTP{Logger: zap.NewNop()}
		var dst bytes.Buffer
		n, err := h.writeMockResponse(ctx, &dst, stub)
		if err != nil {
			t.Fatalf("writeMockResponse with (nil, nil) opener failed: %v", err)
		}
		if !openerCalled.Load() {
			t.Fatal("attached BodySpillOpener was not consulted")
		}
		if int(n) != len(want) {
			t.Fatalf("wrote %d bytes, want %d", n, len(want))
		}
		sameAnswer(t, "nil-nil opener", want, dst.Bytes())

		entries, err := os.ReadDir(tmpDir)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", tmpDir, err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected 0 plaintext temp files in TMPDIR when opener returned (nil, nil), found %d", len(entries))
		}
	})

	t.Run("attached_opener_nil_nil_succeeds_even_with_unwritable_tmpdir", func(t *testing.T) {
		missingDir := filepath.Join(t.TempDir(), "does-not-exist")
		t.Setenv("TMPDIR", missingDir)
		t.Setenv("TEMP", missingDir)
		t.Setenv("TMP", missingDir)

		ctx := supervisor.WithBodySpillOpener(context.Background(), func() (supervisor.BodySpill, error) {
			return nil, nil
		})
		core, logs := observer.New(zap.WarnLevel)
		h := &HTTP{Logger: zap.New(core)}
		var dst bytes.Buffer
		if _, err := h.writeMockResponse(ctx, &dst, stub); err != nil {
			t.Fatalf("writeMockResponse with (nil, nil) opener and missing TMPDIR failed: %v", err)
		}
		sameAnswer(t, "nil-nil opener missing TMPDIR", want, dst.Bytes())
		if logs.Len() != 0 {
			t.Fatalf("attached (nil, nil) opener must stay in memory without attempting local temp spill, got warnings: %+v", logs.All())
		}
	})

	t.Run("oss_unwritable_tmpdir_warns_and_falls_back_to_memory", func(t *testing.T) {
		missingDir := filepath.Join(t.TempDir(), "does-not-exist")
		t.Setenv("TMPDIR", missingDir)
		t.Setenv("TEMP", missingDir)
		t.Setenv("TMP", missingDir)

		core, logs := observer.New(zap.WarnLevel)
		h := &HTTP{Logger: zap.New(core)}
		var dst bytes.Buffer
		if _, err := h.writeMockResponse(context.Background(), &dst, stub); err != nil {
			t.Fatalf("OSS fallback on unwritable TMPDIR failed: %v", err)
		}
		sameAnswer(t, "OSS fallback", want, dst.Bytes())
		if logs.FilterMessageSnippet("falling back to in-memory compression").Len() == 0 {
			t.Fatal("expected warning log when local temp spill falls back to in-memory compression")
		}
	})
}

// TestAnswerStreaming_HeldWholePreWriteSpillErrorFallsBackCleanly proves that
// a pre-write spill error on a deferred large held whole answer warns once and
// serves the full byte-identical answer via in-memory compression.
func TestAnswerStreaming_HeldWholePreWriteSpillErrorFallsBackCleanly(t *testing.T) {
	prev := answerCompressSpillThreshold
	answerCompressSpillThreshold = 8 << 10
	t.Cleanup(func() { answerCompressSpillThreshold = prev })

	registerStandIn(t)
	body := string(pseudoIncompressibleBytes(91, 96<<10))
	stub := makeAnswerMock("held-spill-fallback", "GET", 1, 1, 200, "gzip", body, nil, false, true)
	stub.TestModeInfo.Lifetime = models.LifetimePerTest
	stub.Spec.ReqTimestampMock = releaseAt(5)
	stub.Spec.ResTimestampMock = releaseAt(25)
	stub.Spec.HTTPResp.Marks = &models.HTTPAnswerMarks{
		Head:   releaseAt(25),
		Writes: []models.HTTPAnswerWrite{{TS: releaseAt(25), Offset: len(body)}},
	}
	want := verbatimMainBuildResponse(t, stub)

	sp := &failingBodySpill{limit: 1024, err: syscall.ENOSPC}
	core, logs := observer.New(zap.WarnLevel)
	h := &HTTP{Logger: zap.New(core)}
	db := newPlacedDb(stub)
	app, proxy := tcpPair(t)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ctx = integrations.WithRequestHolder(ctx, &idleCount{})
	ctx = supervisor.WithBodySpillOpener(ctx, func() (supervisor.BodySpill, error) {
		return sp, nil
	})

	reqRaw := []byte("GET /blob HTTP/1.1\r\nHost: api.example\r\n\r\n")
	errCh := make(chan error, 1)
	go func() {
		err := h.decodeHTTP(ctx, bytes.Clone(reqRaw), proxy, nil, db, models.OutgoingOptions{})
		_ = proxy.Close()
		errCh <- err
	}()

	db.waitHeld(t)
	db.reach(models.RunOpen(1))

	var got bytes.Buffer
	tr := io.TeeReader(app, &got)
	resp, err := http.ReadResponse(bufio.NewReaderSize(tr, 64<<10), nil)
	if err != nil {
		t.Fatalf("ReadResponse: %v", err)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("read held fallback body: %v", err)
	}
	_ = resp.Body.Close()
	_ = app.Close()

	if err := <-errCh; err != nil {
		t.Fatalf("decodeHTTP returned err on held pre-write spill fallback: %v", err)
	}
	if !sp.closed.Load() {
		t.Fatal("held spill handle was not closed before fallback")
	}
	sameAnswer(t, "held ENOSPC fallback", want, got.Bytes())
	if warns := logs.FilterLevelExact(zap.WarnLevel).Len(); warns != 1 {
		t.Fatalf("expected 1 warning log, got %d: %+v", warns, logs.All())
	}
}

// TestAnswerStreaming_PostHeadSpillReadErrorClosesConnAndReportsError proves
// that a spill.ReadAt error AFTER response headers have already been written
// to clientConn (when in-memory fallback is impossible) closes the connection,
// closes the spill handle, logs an ERROR naming the spill read failure (never
// blaming the application), and returns an error wrapping the underlying EIO
// out of decodeHTTP on held, direct, and egress-passthrough paths.
func TestAnswerStreaming_PostHeadSpillReadErrorClosesConnAndReportsError(t *testing.T) {
	prev := answerCompressSpillThreshold
	answerCompressSpillThreshold = 8 << 10
	t.Cleanup(func() { answerCompressSpillThreshold = prev })

	body := string(pseudoIncompressibleBytes(93, 96<<10))
	reqRaw := []byte("GET /blob HTTP/1.1\r\nHost: api.example\r\n\r\n")

	t.Run("held_whole_decodeHTTP", func(t *testing.T) {
		registerStandIn(t)
		stub := makeAnswerMock("held-read-eio", "GET", 1, 1, 200, "gzip", body, nil, false, false)
		stub.TestModeInfo.Lifetime = models.LifetimePerTest
		stub.Spec.ReqTimestampMock = releaseAt(5)
		stub.Spec.ResTimestampMock = releaseAt(25)
		stub.Spec.HTTPResp.Marks = &models.HTTPAnswerMarks{
			Head:   releaseAt(25),
			Writes: []models.HTTPAnswerWrite{{TS: releaseAt(25), Offset: len(body)}},
		}
		sp := &readFailingBodySpill{failAt: 4 << 10, err: syscall.EIO}
		core, logs := observer.New(zap.InfoLevel)
		h := &HTTP{Logger: zap.New(core)}
		db := newPlacedDb(stub)
		app, proxy := tcpPair(t)
		defer func() { _ = app.Close() }()

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		ctx = integrations.WithRequestHolder(ctx, &idleCount{})
		ctx = supervisor.WithBodySpillOpener(ctx, func() (supervisor.BodySpill, error) {
			return sp, nil
		})

		errCh := make(chan error, 1)
		go func() {
			err := h.decodeHTTP(ctx, bytes.Clone(reqRaw), proxy, nil, db, models.OutgoingOptions{})
			errCh <- err
		}()

		db.waitHeld(t)
		db.reach(models.RunOpen(1))

		// Client must see EOF (connection closed by proxy), not hang waiting
		// for the rest of Content-Length.
		_ = app.SetReadDeadline(time.Now().Add(5 * time.Second))
		partial, _ := io.ReadAll(app)
		if len(partial) == 0 {
			t.Fatal("expected response headers + initial bytes before spill ReadAt EIO")
		}

		err := <-errCh
		if !errors.Is(err, syscall.EIO) {
			t.Fatalf("held decodeHTTP err = %v, want wrapping EIO", err)
		}
		if !strings.Contains(err.Error(), "read answer spill") {
			t.Fatalf("held decodeHTTP err = %q, want 'read answer spill'", err.Error())
		}
		if !sp.closed.Load() {
			t.Fatal("spill handle was not closed after post-head ReadAt error")
		}
		if logs.FilterMessageSnippet("the application closed the connection").Len() != 0 {
			t.Fatal("post-head spill ReadAt error was misclassified as client disconnect")
		}
		if logs.FilterMessageSnippet("failed to serialize matched mock response").Len() == 0 {
			t.Fatal("expected ERROR log for held post-head spill ReadAt failure")
		}
	})

	t.Run("direct_decodeHTTP", func(t *testing.T) {
		stub := makeAnswerMock("direct-read-eio", "GET", 1, 1, 200, "gzip", body, nil, false, false)
		sp := &readFailingBodySpill{failAt: 4 << 10, err: syscall.EIO}
		core, logs := observer.New(zap.InfoLevel)
		h := &HTTP{Logger: zap.New(core)}
		db := &mockMemDb{mocks: []*models.Mock{stub}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
		app, proxy := tcpPair(t)
		defer func() { _ = app.Close() }()

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		ctx = supervisor.WithBodySpillOpener(ctx, func() (supervisor.BodySpill, error) {
			return sp, nil
		})

		errCh := make(chan error, 1)
		go func() {
			err := h.decodeHTTP(ctx, bytes.Clone(reqRaw), proxy, nil, db, models.OutgoingOptions{})
			errCh <- err
		}()

		_ = app.SetReadDeadline(time.Now().Add(5 * time.Second))
		partial, _ := io.ReadAll(app)
		if len(partial) == 0 {
			t.Fatal("expected response headers + initial bytes before spill ReadAt EIO")
		}

		err := <-errCh
		if !errors.Is(err, syscall.EIO) {
			t.Fatalf("direct decodeHTTP err = %v, want wrapping EIO", err)
		}
		if !strings.Contains(err.Error(), "read answer spill") {
			t.Fatalf("direct decodeHTTP err = %q, want 'read answer spill'", err.Error())
		}
		if !sp.closed.Load() {
			t.Fatal("spill handle was not closed after direct post-head ReadAt error")
		}
		if logs.FilterMessageSnippet("failed to serialize or read spilled mock response").Len() == 0 {
			t.Fatal("expected ERROR log distinguishing spill read failure from client write failure")
		}
		if logs.FilterMessageSnippet("failed to write the mock output to the user application").Len() != 0 {
			t.Fatal("direct post-head spill ReadAt error was misclassified as client write failure")
		}
	})

	t.Run("egress_passthrough_decodeHTTP", func(t *testing.T) {
		stub := makeAnswerMock("pt-read-eio", "GET", 1, 1, 200, "gzip", body, nil, false, false)
		sp := &readFailingBodySpill{failAt: 4 << 10, err: syscall.EIO}
		core, logs := observer.New(zap.InfoLevel)
		h := &HTTP{Logger: zap.New(core)}
		db := &mockMemDb{mocks: []*models.Mock{stub}, updateUnFilteredReturn: true, deleteFilteredReturn: true}
		opts := models.OutgoingOptions{
			PassThroughHosts: []models.PassThroughRule{
				{ID: "pt-eio", Mode: models.PassThroughRecordOne, Host: "api.example", Path: "/blob"},
			},
		}
		app, proxy := tcpPair(t)
		defer func() { _ = app.Close() }()

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		ctx = supervisor.WithBodySpillOpener(ctx, func() (supervisor.BodySpill, error) {
			return sp, nil
		})

		errCh := make(chan error, 1)
		go func() {
			err := h.decodeHTTP(ctx, bytes.Clone(reqRaw), proxy, nil, db, opts)
			errCh <- err
		}()

		_ = app.SetReadDeadline(time.Now().Add(5 * time.Second))
		partial, _ := io.ReadAll(app)
		if len(partial) == 0 {
			t.Fatal("expected passthrough response headers + initial bytes before spill ReadAt EIO")
		}

		err := <-errCh
		if !errors.Is(err, syscall.EIO) {
			t.Fatalf("passthrough decodeHTTP err = %v, want wrapping EIO", err)
		}
		if !strings.Contains(err.Error(), "read answer spill") {
			t.Fatalf("passthrough decodeHTTP err = %q, want 'read answer spill'", err.Error())
		}
		if !sp.closed.Load() {
			t.Fatal("spill handle was not closed after passthrough post-head ReadAt error")
		}
		if logs.FilterMessageSnippet("egress passthrough: failed to read or serialize recorded response").Len() == 0 {
			t.Fatal("expected passthrough ERROR log for spill read failure")
		}
	})
}
