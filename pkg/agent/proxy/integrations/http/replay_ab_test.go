package http

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type abSliceConn struct {
	data      []byte
	off       int
	chunkSize int
	written   int64
	respHead  [16]byte
	respLen   int
}

func (c *abSliceConn) Read(p []byte) (int, error) {
	if c.off >= len(c.data) {
		return 0, io.EOF
	}
	n := len(c.data) - c.off
	if c.chunkSize > 0 && n > c.chunkSize {
		n = c.chunkSize
	}
	if n > len(p) {
		n = len(p)
	}
	copy(p[:n], c.data[c.off:c.off+n])
	c.off += n
	return n, nil
}

func (c *abSliceConn) Write(p []byte) (int, error) {
	if c.respLen < len(c.respHead) {
		n := copy(c.respHead[c.respLen:], p)
		c.respLen += n
	}
	c.written += int64(len(p))
	return len(p), nil
}

func (c *abSliceConn) Close() error { return nil }
func (c *abSliceConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}
}
func (c *abSliceConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 54321}
}
func (c *abSliceConn) SetDeadline(time.Time) error      { return nil }
func (c *abSliceConn) SetReadDeadline(time.Time) error  { return nil }
func (c *abSliceConn) SetWriteDeadline(time.Time) error { return nil }

func abEnvMeta() (arm, run string) {
	arm = os.Getenv("AB_ARM")
	if arm == "" {
		arm = "unknown"
	}
	run = os.Getenv("AB_RUN")
	if run == "" {
		run = "1"
	}
	return arm, run
}

func abHeapObjectsBytes() uint64 {
	samples := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(samples)
	if samples[0].Value.Kind() == metrics.KindUint64 {
		return samples[0].Value.Uint64()
	}
	return 0
}

func measureHeapAndTime(fn func()) (elapsed time.Duration, totalAllocMiB, peakDeltaMiB float64) {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	baseHeap := abHeapObjectsBytes()
	var peakHeap atomic.Uint64
	peakHeap.Store(baseHeap)

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				cur := abHeapObjectsBytes()
				for prev := peakHeap.Load(); cur > prev; prev = peakHeap.Load() {
					if peakHeap.CompareAndSwap(prev, cur) {
						break
					}
				}
			}
		}
	}()

	start := time.Now()
	fn()
	elapsed = time.Since(start)

	close(stop)
	<-done

	endHeap := abHeapObjectsBytes()
	for prev := peakHeap.Load(); endHeap > prev; prev = peakHeap.Load() {
		if peakHeap.CompareAndSwap(prev, endHeap) {
			break
		}
	}
	runtime.ReadMemStats(&after)

	totalAllocMiB = float64(after.TotalAlloc-before.TotalAlloc) / (1 << 20)
	var peakDelta uint64
	if p := peakHeap.Load(); p > baseHeap {
		peakDelta = p - baseHeap
	}
	if after.HeapAlloc > before.HeapAlloc && after.HeapAlloc-before.HeapAlloc > peakDelta {
		peakDelta = after.HeapAlloc - before.HeapAlloc
	}
	peakDeltaMiB = float64(peakDelta) / (1 << 20)
	return elapsed, totalAllocMiB, peakDeltaMiB
}

func buildABWeaviateBatchBody(reqUUID string, numObjects, dim int) string {
	var sb strings.Builder
	sb.Grow(numObjects * (dim*11 + 64))
	sb.WriteString(`{"requestId":"`)
	sb.WriteString(reqUUID)
	sb.WriteString(`","objects":[`)
	for i := 0; i < numObjects; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `{"class":"Doc","tag":"item-%03d","vector":[`, i)
		for j := 0; j < dim; j++ {
			if j > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, "%.6f", float64((i*dim+j)%10000)/10000.0-0.5)
		}
		sb.WriteString(`]}`)
	}
	sb.WriteString(`]}`)
	return sb.String()
}

func buildABFlatObjectBody(reqUUID string, numKeys int) string {
	var sb strings.Builder
	sb.Grow(numKeys*24 + 64)
	sb.WriteString(`{"requestId":"`)
	sb.WriteString(reqUUID)
	sb.WriteByte('"')
	for i := 0; i < numKeys; i++ {
		fmt.Fprintf(&sb, `,"k%05d":"v%05d"`, i, i)
	}
	sb.WriteByte('}')
	return sb.String()
}

// TestAB_HTTPReplay64MiB benchmarks an end-to-end 64 MiB HTTP/1 Content-Length
// replay through decodeHTTP (read + parse + exact match + response write).
func TestAB_HTTPReplay64MiB(t *testing.T) {
	if os.Getenv("RUN_WP11_AB") != "1" {
		t.Skip("set RUN_WP11_AB=1 to run WP11 A/B harness")
	}
	arm, run := abEnvMeta()

	const bodySize = 64 << 20
	payload := bytes.Repeat([]byte("a"), bodySize)
	hdr := fmt.Appendf(nil, "POST /up HTTP/1.1\r\nHost: example.com\r\nContent-Type: application/octet-stream\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", bodySize)
	respWire := "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok"

	h := &HTTP{Logger: zap.NewNop()}
	db := serveHTTPMock(t, h, string(hdr)+string(payload), respWire)

	var runErr error
	var conn *abSliceConn
	elapsed, totalAllocMiB, peakDeltaMiB := measureHeapAndTime(func() {
		conn = &abSliceConn{data: payload, chunkSize: 32 << 10}
		reqBuf := append([]byte(nil), hdr...)
		runErr = h.decodeHTTP(context.Background(), reqBuf, conn, nil, db, models.OutgoingOptions{})
	})
	runtime.KeepAlive(payload)
	runtime.KeepAlive(db)

	if runErr != nil {
		t.Fatalf("decodeHTTP failed: %v", runErr)
	}
	if !bytes.HasPrefix(conn.respHead[:conn.respLen], []byte("HTTP/1.1 200 OK")) {
		t.Fatalf("unexpected HTTP response head: %q (written=%d)", string(conn.respHead[:conn.respLen]), conn.written)
	}

	fmt.Printf("AB_HTTP64M arm=%s run=%s ms=%.2f total_alloc_mib=%.2f peak_heap_delta_mib=%.2f\n",
		arm, run, float64(elapsed.Microseconds())/1000.0, totalAllocMiB, peakDeltaMiB)
}

// TestAB_HTTPReplaySmall benchmarks small (1 KiB and 32 KiB) HTTP/1 replay
// requests through decodeHTTP.
func TestAB_HTTPReplaySmall(t *testing.T) {
	if os.Getenv("RUN_WP11_AB") != "1" {
		t.Skip("set RUN_WP11_AB=1 to run WP11 A/B harness")
	}
	arm, run := abEnvMeta()

	cases := []struct {
		label string
		size  int
		iters int
	}{
		{label: "AB_HTTP_1k", size: 1 << 10, iters: 1000},
		{label: "AB_HTTP_32k", size: 32 << 10, iters: 400},
	}

	respWire := "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok"
	for _, tc := range cases {
		payload := bytes.Repeat([]byte("b"), tc.size)
		hdr := fmt.Appendf(nil, "POST /items HTTP/1.1\r\nHost: example.com\r\nContent-Type: application/octet-stream\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", tc.size)
		h := &HTTP{Logger: zap.NewNop()}
		db := serveHTTPMock(t, h, string(hdr)+string(payload), respWire)

		// Warmup
		for w := 0; w < 5; w++ {
			conn := &abSliceConn{data: payload, chunkSize: 32 << 10}
			reqBuf := append([]byte(nil), hdr...)
			if err := h.decodeHTTP(context.Background(), reqBuf, conn, nil, db, models.OutgoingOptions{}); err != nil {
				t.Fatalf("%s warmup failed: %v", tc.label, err)
			}
			if !bytes.HasPrefix(conn.respHead[:conn.respLen], []byte("HTTP/1.1 200 OK")) {
				t.Fatalf("%s warmup unexpected response: %q", tc.label, string(conn.respHead[:conn.respLen]))
			}
		}

		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start := time.Now()
		for i := 0; i < tc.iters; i++ {
			conn := &abSliceConn{data: payload, chunkSize: 32 << 10}
			reqBuf := append([]byte(nil), hdr...)
			if err := h.decodeHTTP(context.Background(), reqBuf, conn, nil, db, models.OutgoingOptions{}); err != nil {
				t.Fatalf("%s iter %d failed: %v", tc.label, i, err)
			}
		}
		elapsed := time.Since(start)
		runtime.ReadMemStats(&after)
		runtime.KeepAlive(payload)
		runtime.KeepAlive(db)

		usPerReq := float64(elapsed.Microseconds()) / float64(tc.iters)
		kibPerReq := float64(after.TotalAlloc-before.TotalAlloc) / float64(tc.iters) / 1024.0
		fmt.Printf("%s arm=%s run=%s us_per_req=%.2f kib_per_req=%.2f\n",
			tc.label, arm, run, usPerReq, kibPerReq)
	}
}

// TestAB_CorrelationMatchesFloatArray benchmarks correlationMatches on a
// Weaviate-style POST /v1/batch/objects body with 200 objects x 1536 floats
// (~307k leaves) plus an app-minted UUID correlation.
func TestAB_CorrelationMatchesFloatArray(t *testing.T) {
	if os.Getenv("RUN_WP11_AB") != "1" {
		t.Skip("set RUN_WP11_AB=1 to run WP11 A/B harness")
	}
	arm, run := abEnvMeta()

	const (
		recUUID  = "550e8400-e29b-41d4-a716-446655440000"
		liveUUID = "6ba7b810-9dad-11d1-80b4-00c04fd430c8"
	)
	recBody := buildABWeaviateBatchBody(recUUID, 200, 1536)
	liveBody := []byte(buildABWeaviateBatchBody(liveUUID, 200, 1536))

	m := &models.Mock{
		Name: "weaviate-batch",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://weaviate.local/v1/batch/objects",
				Body:   recBody,
			},
			Correlations: []models.FieldCorrelation{{
				RequestPath:   "body.requestId",
				ResponsePaths: []string{"body.requestId"},
				RecordedValue: recUUID,
				ValueClass:    "uuid",
			}},
		},
	}
	h := &HTTP{Logger: zap.NewNop()}
	candidates := []*models.Mock{m}

	var hits []correlationHit
	elapsed, totalAllocMiB, peakDeltaMiB := measureHeapAndTime(func() {
		hits = h.correlationMatches(liveBody, candidates, true)
	})
	runtime.KeepAlive(recBody)
	runtime.KeepAlive(liveBody)

	if len(hits) != 1 || hits[0].bindings["body.requestId"] != liveUUID {
		t.Fatalf("unexpected hits: len=%d", len(hits))
	}

	fmt.Printf("AB_CORRMATCH_FLOAT_ARRAY arm=%s run=%s ms=%.2f total_alloc_mib=%.2f peak_heap_delta_mib=%.2f\n",
		arm, run, float64(elapsed.Microseconds())/1000.0, totalAllocMiB, peakDeltaMiB)
}

// TestAB_CorrelationMatchesFlatObj benchmarks correlationMatches on a large
// 50,000-key correlated flat JSON object plus an app-minted UUID correlation.
func TestAB_CorrelationMatchesFlatObj(t *testing.T) {
	if os.Getenv("RUN_WP11_AB") != "1" {
		t.Skip("set RUN_WP11_AB=1 to run WP11 A/B harness")
	}
	arm, run := abEnvMeta()

	const (
		recUUID  = "550e8400-e29b-41d4-a716-446655440000"
		liveUUID = "6ba7b810-9dad-11d1-80b4-00c04fd430c8"
	)
	recBody := buildABFlatObjectBody(recUUID, 50000)
	liveBody := []byte(buildABFlatObjectBody(liveUUID, 50000))

	m := &models.Mock{
		Name: "flat-obj-50k",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://api.local/v1/attributes",
				Body:   recBody,
			},
			Correlations: []models.FieldCorrelation{{
				RequestPath:   "body.requestId",
				ResponsePaths: []string{"body.requestId"},
				RecordedValue: recUUID,
				ValueClass:    "uuid",
			}},
		},
	}
	h := &HTTP{Logger: zap.NewNop()}
	candidates := []*models.Mock{m}

	var hits []correlationHit
	elapsed, totalAllocMiB, peakDeltaMiB := measureHeapAndTime(func() {
		hits = h.correlationMatches(liveBody, candidates, true)
	})
	runtime.KeepAlive(recBody)
	runtime.KeepAlive(liveBody)

	if len(hits) != 1 || hits[0].bindings["body.requestId"] != liveUUID {
		t.Fatalf("unexpected hits: len=%d", len(hits))
	}

	fmt.Printf("AB_CORRMATCH_FLAT_OBJ arm=%s run=%s ms=%.2f total_alloc_mib=%.2f peak_heap_delta_mib=%.2f\n",
		arm, run, float64(elapsed.Microseconds())/1000.0, totalAllocMiB, peakDeltaMiB)
}

func buildABSmall1KBJSONBody(reqUUID string, orderIdx int) string {
	var sb strings.Builder
	sb.Grow(1152)
	fmt.Fprintf(&sb,
		`{"requestId":"%s","orderCode":"ORD-%04d","tenant":"acme-corp","region":"us-east-1","channel":"web","currency":"USD","priority":"standard","notes":"customer checkout request payload for small json correlation ab",`,
		reqUUID, orderIdx)
	sb.WriteString(`"customer":{"tier":"gold","country":"US","locale":"en-US","verified":true,"segment":"enterprise"},`)
	sb.WriteString(`"items":[`)
	for i := 0; i < 10; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `{"sku":"SKU-%03d","qty":%d,"unitPrice":%d.50,"taxable":true}`, i+1, i+1, (i+1)*10)
	}
	sb.WriteString(`],"meta":{"source":"checkout-api","version":"2026.1","attempt":1,"flags":["fast","strict","audit"]}}`)
	return sb.String()
}

// TestAB_CorrelationMatchesSmall1KB benchmarks correlationMatches on a ~1 KiB
// JSON body with a changed UUID id against 100 correlated recordings.
func TestAB_CorrelationMatchesSmall1KB(t *testing.T) {
	if os.Getenv("RUN_WP11_AB") != "1" {
		t.Skip("set RUN_WP11_AB=1 to run WP11 A/B harness")
	}
	arm, run := abEnvMeta()

	const (
		numRecordings = 100
		matchIdx      = numRecordings - 1
		iters         = 50
		liveUUID      = "6ba7b810-9dad-11d1-80b4-00c04fd430c8"
	)

	candidates := make([]*models.Mock, numRecordings)
	for i := 0; i < numRecordings; i++ {
		recUUID := fmt.Sprintf("550e8400-e29b-41d4-a716-%012d", i+1)
		candidates[i] = &models.Mock{
			Name: fmt.Sprintf("order-%03d", i),
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://api.local/v1/orders",
					Body:   buildABSmall1KBJSONBody(recUUID, i),
				},
				Correlations: []models.FieldCorrelation{{
					RequestPath:   "body.requestId",
					ResponsePaths: []string{"body.requestId"},
					RecordedValue: recUUID,
					ValueClass:    "uuid",
				}},
			},
		}
	}
	liveBody := []byte(buildABSmall1KBJSONBody(liveUUID, matchIdx))
	if len(liveBody) < 900 || len(liveBody) > 1400 {
		t.Fatalf("unexpected 1 KB fixture size: %d bytes", len(liveBody))
	}

	h := &HTTP{Logger: zap.NewNop()}

	// Warmup
	for w := 0; w < 5; w++ {
		hits := h.correlationMatches(liveBody, candidates, true)
		if len(hits) != 1 || hits[0].mock != candidates[matchIdx] || hits[0].bindings["body.requestId"] != liveUUID {
			t.Fatalf("warmup unexpected hits: len=%d", len(hits))
		}
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	for i := 0; i < iters; i++ {
		hits := h.correlationMatches(liveBody, candidates, true)
		if len(hits) != 1 || hits[0].mock != candidates[matchIdx] {
			t.Fatalf("iter %d unexpected hits: len=%d", i, len(hits))
		}
	}
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(candidates)
	runtime.KeepAlive(liveBody)

	usPerCall := float64(elapsed.Microseconds()) / float64(iters)
	kibPerCall := float64(after.TotalAlloc-before.TotalAlloc) / float64(iters) / 1024.0
	fmt.Printf("AB_CORRMATCH_1K_X100 arm=%s run=%s us_per_req=%.2f kib_per_req=%.2f\n",
		arm, run, usPerCall, kibPerCall)
}

func buildABChunkedWireBody(payload []byte, chunkSize int) []byte {
	var out bytes.Buffer
	numChunks := (len(payload) + chunkSize - 1) / chunkSize
	out.Grow(len(payload) + numChunks*12 + 8)
	for off := 0; off < len(payload); off += chunkSize {
		end := min(off+chunkSize, len(payload))
		fmt.Fprintf(&out, "%x\r\n", end-off)
		out.Write(payload[off:end])
		out.WriteString("\r\n")
	}
	out.WriteString("0\r\n\r\n")
	return out.Bytes()
}

// TestAB_HTTPReplayChunked benchmarks end-to-end Transfer-Encoding: chunked
// HTTP/1 replay uploads through decodeHTTP for both 32 KiB and 64 MiB bodies.
func TestAB_HTTPReplayChunked(t *testing.T) {
	if os.Getenv("RUN_WP11_AB") != "1" {
		t.Skip("set RUN_WP11_AB=1 to run WP11 A/B harness")
	}
	arm, run := abEnvMeta()

	const (
		reqHdr   = "POST /chunked-up HTTP/1.1\r\nHost: example.com\r\nContent-Type: application/octet-stream\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n"
		respWire = "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok"
	)

	t.Run("chunked_32k", func(t *testing.T) {
		const (
			bodySize = 32 << 10
			iters    = 200
		)
		payload := bytes.Repeat([]byte("c"), bodySize)
		wireBody := buildABChunkedWireBody(payload, 8<<10)
		hdr := []byte(reqHdr)
		h := &HTTP{Logger: zap.NewNop()}
		db := serveHTTPMock(t, h, reqHdr+string(wireBody), respWire)

		for w := 0; w < 5; w++ {
			conn := &abSliceConn{data: wireBody, chunkSize: 32 << 10}
			reqBuf := append([]byte(nil), hdr...)
			if err := h.decodeHTTP(context.Background(), reqBuf, conn, nil, db, models.OutgoingOptions{}); err != nil {
				t.Fatalf("chunked_32k warmup failed: %v", err)
			}
			if !bytes.HasPrefix(conn.respHead[:conn.respLen], []byte("HTTP/1.1 200 OK")) {
				t.Fatalf("chunked_32k warmup unexpected response: %q", string(conn.respHead[:conn.respLen]))
			}
		}

		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start := time.Now()
		for i := 0; i < iters; i++ {
			conn := &abSliceConn{data: wireBody, chunkSize: 32 << 10}
			reqBuf := append([]byte(nil), hdr...)
			if err := h.decodeHTTP(context.Background(), reqBuf, conn, nil, db, models.OutgoingOptions{}); err != nil {
				t.Fatalf("chunked_32k iter %d failed: %v", i, err)
			}
		}
		elapsed := time.Since(start)
		runtime.ReadMemStats(&after)
		runtime.KeepAlive(wireBody)
		runtime.KeepAlive(db)

		usPerReq := float64(elapsed.Microseconds()) / float64(iters)
		kibPerReq := float64(after.TotalAlloc-before.TotalAlloc) / float64(iters) / 1024.0
		fmt.Printf("AB_HTTP_CHUNKED_32k arm=%s run=%s us_per_req=%.2f kib_per_req=%.2f\n",
			arm, run, usPerReq, kibPerReq)
	})

	t.Run("chunked_64m", func(t *testing.T) {
		const bodySize = 64 << 20
		payload := bytes.Repeat([]byte("d"), bodySize)
		wireBody := buildABChunkedWireBody(payload, 32<<10)
		hdr := []byte(reqHdr)
		h := &HTTP{Logger: zap.NewNop()}
		db := serveHTTPMock(t, h, reqHdr+string(wireBody), respWire)

		var runErr error
		var conn *abSliceConn
		elapsed, totalAllocMiB, peakDeltaMiB := measureHeapAndTime(func() {
			conn = &abSliceConn{data: wireBody, chunkSize: 32 << 10}
			reqBuf := append([]byte(nil), hdr...)
			runErr = h.decodeHTTP(context.Background(), reqBuf, conn, nil, db, models.OutgoingOptions{})
		})
		runtime.KeepAlive(wireBody)
		runtime.KeepAlive(db)

		if runErr != nil {
			t.Fatalf("chunked_64m decodeHTTP failed: %v", runErr)
		}
		if !bytes.HasPrefix(conn.respHead[:conn.respLen], []byte("HTTP/1.1 200 OK")) {
			t.Fatalf("chunked_64m unexpected response head: %q (written=%d)", string(conn.respHead[:conn.respLen]), conn.written)
		}

		fmt.Printf("AB_HTTP_CHUNKED_64m arm=%s run=%s ms=%.2f total_alloc_mib=%.2f peak_heap_delta_mib=%.2f\n",
			arm, run, float64(elapsed.Microseconds())/1000.0, totalAllocMiB, peakDeltaMiB)
	})
}
