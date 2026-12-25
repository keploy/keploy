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
