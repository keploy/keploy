package proxy

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/testutil/heapbound"
	"go.uber.org/zap"
)

func makeHTTPReplayMock(name, path, reqBody, respBody string, reqEncoding string, wireContentLen int, at time.Time) *models.Mock {
	hdr := map[string]string{
		"Host":         "upstream",
		"Content-Type": "application/json",
	}
	if wireContentLen > 0 {
		hdr["Content-Length"] = strconv.Itoa(wireContentLen)
	} else {
		hdr["Content-Length"] = strconv.Itoa(len(reqBody))
	}
	if reqEncoding != "" {
		hdr["Content-Encoding"] = reqEncoding
	}
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": models.HTTPClient},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("POST"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://upstream" + path,
				Header:     hdr,
				Body:       reqBody,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header: map[string]string{
					"Content-Type":   "application/json",
					"Content-Length": strconv.Itoa(len(respBody)),
				},
				Body: respBody,
			},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
	}
	m.TestModeInfo.Lifetime = models.LifetimePerTest
	m.TestModeInfo.LifetimeDerived = true
	return m
}

func jsonPayloadOfSize(tag string, totalBytes int) string {
	prefix := fmt.Sprintf(`{"tag":%q,"pad":"`, tag)
	suffix := `"}`
	padLen := totalBytes - len(prefix) - len(suffix)
	if padLen < 0 {
		padLen = 0
	}
	return prefix + strings.Repeat("a", padLen) + suffix
}

// mediumEntropyJSONPayload builds a deterministic JSON document of roughly
// totalBytes whose varied tokens compress ~3:1-4:1 so compressed wire bodies
// exceed DefaultReplaySmallBypassBytes (64 KiB).
func mediumEntropyJSONPayload(tag string, totalBytes int) string {
	var buf strings.Builder
	buf.Grow(totalBytes + 128)
	fmt.Fprintf(&buf, `{"tag":%q,"rows":[`, tag)
	x := uint64(0x9e3779b97f4a7c15) ^ uint64(len(tag))
	for i := 0; i < len(tag); i++ {
		x = x*31 + uint64(tag[i])
	}
	for i := 0; buf.Len() < totalBytes-48; i++ {
		if i > 0 {
			buf.WriteByte(',')
		}
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		fmt.Fprintf(&buf, `{"id":%d,"k":"%016x","v":"r-%d-%08x"}`, i, x, i, uint32(x))
	}
	buf.WriteString(`]}`)
	return buf.String()
}

func compressBody(t *testing.T, enc string, plain []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	switch enc {
	case "gzip":
		gw := gzip.NewWriter(&buf)
		if _, err := gw.Write(plain); err != nil {
			t.Fatal(err)
		}
		if err := gw.Close(); err != nil {
			t.Fatal(err)
		}
	case "br":
		bw := brotli.NewWriterLevel(&buf, brotli.BestSpeed)
		if _, err := bw.Write(plain); err != nil {
			t.Fatal(err)
		}
		if err := bw.Close(); err != nil {
			t.Fatal(err)
		}
	case "zstd":
		zw, err := zstd.NewWriter(nil)
		if err != nil {
			t.Fatal(err)
		}
		out := zw.EncodeAll(plain, nil)
		_ = zw.Close()
		return out
	case "zstd-streaming":
		// Flush mid-stream so the zstd frame header omits FrameContentSize
		// (HasFCS == false), exercising the unknown-size streaming path.
		zw, err := zstd.NewWriter(&buf)
		if err != nil {
			t.Fatal(err)
		}
		half := len(plain) / 2
		if _, err := zw.Write(plain[:half]); err != nil {
			t.Fatal(err)
		}
		if err := zw.Flush(); err != nil {
			t.Fatal(err)
		}
		if _, err := zw.Write(plain[half:]); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("unsupported encoding %q", enc)
	}
	return buf.Bytes()
}

func sendRawHTTPAndReadResponse(t *testing.T, conn net.Conn, raw []byte) (int, string) {
	t.Helper()
	if _, err := conn.Write(raw); err != nil {
		t.Fatalf("write request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return resp.StatusCode, string(body)
}

// TestHTTPReplayBudgetBoundariesThroughRealDecoderAndStore exercises every
// admission threshold (smallBypass, in-flight budget B, and oversized > B)
// just below and just above each boundary through real Proxy.handleConnection
// -> Proxy.serveConnection -> scopedFor -> MockManager with separate two-test
// ServeExactTest staging, verifying both matching and clean misses.
func TestHTTPReplayBudgetBoundariesThroughRealDecoderAndStore(t *testing.T) {
	const budgetBytes = int64(256 << 10) // 256 KiB -> smallBypass = 64 KiB
	base := time.Now().Add(-time.Minute)

	sizes := []struct {
		name string
		size int
	}{
		{"below_small_bypass", int(integrations.DefaultReplaySmallBypassBytes) - 1},
		{"above_small_bypass", int(integrations.DefaultReplaySmallBypassBytes) + 1},
		{"below_budget_B", int(budgetBytes) - 1},
		{"above_budget_B_runs_alone", int(budgetBytes) + 1},
	}

	for _, sz := range sizes {
		t.Run(sz.name, func(t *testing.T) {
			equalBody := jsonPayloadOfSize("eq-"+sz.name, sz.size)
			diffBody := jsonPayloadOfSize("diff-"+sz.name, sz.size)
			test2Body := jsonPayloadOfSize("t2-"+sz.name, sz.size)

			m1 := makeHTTPReplayMock("m1-"+sz.name, "/upload", equalBody, `{"ok":"m1"}`, "", 0, base)
			m2 := makeHTTPReplayMock("m2-"+sz.name, "/other", test2Body, `{"ok":"m2"}`, "", 0, base.Add(time.Second))

			cfg := config.New()
			cfg.Agent.Mode = models.MODE_TEST
			p := New(zap.NewNop(), fakeDestInfo{dest: ipv4Dest(t, "10.96.0.20:80")}, cfg)
			p.nsswitchData = []byte("preseeded-by-test")
			p.Integrations = map[integrations.IntegrationType]integrations.Integrations{
				integrations.HTTP: httpint.New(zap.NewNop()),
			}
			p.integrationsPriority = []ParserPriority{{Priority: 1, ParserType: integrations.HTTP}}
			budget := integrations.NewReplayBudget(budgetBytes, 128<<10)
			p.replayBudgetOnce.Do(func() { p.replayBudget = budget })
			if err := p.Mock(context.Background(), models.OutgoingOptions{DisableMysqlAutoDetect: true, Mocking: true}); err != nil {
				t.Fatalf("p.Mock: %v", err)
			}
			t.Cleanup(p.getMockManager().Close)

			// Stage Test 1 separately via ServeExactTest.
			p.getMockManager().ServeExactTest("test-1", []*models.Mock{m1})

			sendViaProxy := func(raw string) (int, string) {
				t.Helper()
				app, src := acceptedConn(t)
				done := make(chan error, 1)
				go func() { done <- p.handleConnection(context.Background(), src) }()
				code, respBody := sendRawHTTPAndReadResponse(t, app, []byte(raw))
				_ = app.Close()
				<-done
				return code, respBody
			}

			// 1. Test 1's equal body: served via Proxy.serveConnection + scopedFor.
			rawEq := fmt.Sprintf("POST /upload HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(equalBody), equalBody)
			code, respBody := sendViaProxy(rawEq)
			if code != 200 || respBody != `{"ok":"m1"}` {
				t.Fatalf("test-1 equal body: got status=%d body=%q, want 200 {\"ok\":\"m1\"}", code, respBody)
			}
			if got := budget.InUseBytes(); got != 0 {
				t.Fatalf("budget leaked after test-1 equal request: InUseBytes=%d", got)
			}

			// 2. Test 1 different body at the same size: misses cleanly (502) and releases budget.
			rawDiff := fmt.Sprintf("POST /upload HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(diffBody), diffBody)
			code2, _ := sendViaProxy(rawDiff)
			if code2 != 502 {
				t.Fatalf("test-1 different body: got status=%d, want 502 miss", code2)
			}
			if got := budget.InUseBytes(); got != 0 {
				t.Fatalf("budget leaked after test-1 miss: InUseBytes=%d", got)
			}

			// 3. Stage Test 2 separately via ServeExactTest: Test 2's own mock serves cleanly.
			p.getMockManager().ServeExactTest("test-2", []*models.Mock{m2})
			rawT2 := fmt.Sprintf("POST /other HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(test2Body), test2Body)
			code3, resp3 := sendViaProxy(rawT2)
			if code3 != 200 || resp3 != `{"ok":"m2"}` {
				t.Fatalf("test-2 body: got status=%d body=%q, want 200 {\"ok\":\"m2\"}", code3, resp3)
			}
			if got := budget.InUseBytes(); got != 0 {
				t.Fatalf("budget leaked after test-2 request: InUseBytes=%d", got)
			}
		})
	}
}

// TestHTTPReplayBudgetConcurrentContentLengthAndChunked verifies that concurrent
// large Content-Length and chunked HTTP/1 requests are admitted under the
// byte-weighted semaphore without deadlock, never fail valid replays, and
// release 100% of their leases and buffers before idle keep-alive wait.
func TestHTTPReplayBudgetConcurrentContentLengthAndChunked(t *testing.T) {
	const (
		nConns      = 12
		bodyBytes   = 512 << 10 // 512 KiB each (6 MiB total across 12 conns)
		budgetBytes = 1 << 20   // 1 MiB -> at most 2 concurrent Content-Length bodies
	)

	for _, chunked := range []bool{false, true} {
		mode := "content_length"
		if chunked {
			mode = "chunked"
		}
		t.Run(mode, func(t *testing.T) {
			base := time.Now().Add(-time.Minute)
			mocks := make([]*models.Mock, nConns)
			bodies := make([]string, nConns)
			for i := 0; i < nConns; i++ {
				bodies[i] = jsonPayloadOfSize(fmt.Sprintf("%s-%d", mode, i), bodyBytes)
				mocks[i] = makeHTTPReplayMock(
					fmt.Sprintf("mock-%d", i),
					fmt.Sprintf("/item/%d", i),
					bodies[i],
					fmt.Sprintf(`{"id":%d}`, i),
					"",
					0,
					base.Add(time.Duration(i)*time.Millisecond),
				)
				if chunked {
					// Chunked requests carry no Content-Length header on the wire.
					delete(mocks[i].Spec.HTTPReq.Header, "Content-Length")
				}
			}
			mm := NewMockManager(nil, nil, zap.NewNop())
			mm.SetMocksWithWindow(mocks, nil, base.Add(-time.Second), base.Add(10*time.Second))

			budget := integrations.NewReplayBudget(budgetBytes, 4<<20)
			ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), budget), 30*time.Second)
			defer cancel()

			var (
				peakInUse atomic.Int64
				wg        sync.WaitGroup
			)
			stopSample := make(chan struct{})
			go func() {
				for {
					select {
					case <-stopSample:
						return
					default:
						cur := budget.InUseBytes()
						for {
							prev := peakInUse.Load()
							if cur <= prev || peakInUse.CompareAndSwap(prev, cur) {
								break
							}
						}
						time.Sleep(time.Millisecond)
					}
				}
			}()

			for i := 0; i < nConns; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					client, server := net.Pipe()
					done := make(chan error, 1)
					go func() {
						done <- httpint.New(zap.NewNop()).MockOutgoing(ctx, server, &models.ConditionalDstCfg{Addr: "upstream:80"}, mm, models.OutgoingOptions{})
					}()

					var raw bytes.Buffer
					if !chunked {
						fmt.Fprintf(&raw, "POST /item/%d HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
							idx, len(bodies[idx]), bodies[idx])
					} else {
						fmt.Fprintf(&raw, "POST /item/%d HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n", idx)
						b := bodies[idx]
						for off := 0; off < len(b); off += 32 << 10 {
							end := off + (32 << 10)
							if end > len(b) {
								end = len(b)
							}
							fmt.Fprintf(&raw, "%x\r\n%s\r\n", end-off, b[off:end])
						}
						raw.WriteString("0\r\n\r\n")
					}

					code, respBody := sendRawHTTPAndReadResponse(t, client, raw.Bytes())
					want := fmt.Sprintf(`{"id":%d}`, idx)
					if code != 200 || respBody != want {
						t.Errorf("conn %d: status=%d body=%q, want 200 %q", idx, code, respBody, want)
					}
					_ = client.Close()
					<-done
				}(i)
			}
			wg.Wait()
			close(stopSample)

			if peakInUse.Load() == 0 {
				t.Fatalf("%s: peak InUseBytes = 0, expected non-zero budget accounting", mode)
			}
			if peakInUse.Load() > budgetBytes {
				t.Fatalf("%s: peak InUseBytes = %d, want <= %d", mode, peakInUse.Load(), budgetBytes)
			}
			if got := budget.InUseBytes(); got != 0 {
				t.Fatalf("final InUseBytes = %d, want 0", got)
			}
		})
	}
}

// TestHTTPReplayBudgetCompressedDecompressionReserving exercises concurrent
// gzip, brotli, zstd (with FCS), and streaming zstd (no FCS) request
// decompression with realistic medium-entropy JSON payloads (wire > 64 KiB)
// under a tight replay byte budget (including a single body inflating above B)
// and verifies exact responses, zero deadlocks, zero leaked budget bytes, and
// bounded retained live heap.
func TestHTTPReplayBudgetCompressedDecompressionReserving(t *testing.T) {
	const (
		nConns      = 8
		plainBytes  = 512 << 10 // 512 KiB inflated each (4 MiB total)
		budgetBytes = 1 << 20   // 1 MiB budget
	)

	cases := []struct {
		name     string
		compress string
		header   string
	}{
		{"gzip", "gzip", "gzip"},
		{"br", "br", "br"},
		{"zstd", "zstd", "zstd"},
		{"zstd_streaming", "zstd-streaming", "zstd"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := time.Now().Add(-time.Minute)
			mocks := make([]*models.Mock, nConns)
			wires := make([][]byte, nConns)
			for i := 0; i < nConns; i++ {
				plain := mediumEntropyJSONPayload(fmt.Sprintf("%s-%d", tc.name, i), plainBytes)
				wires[i] = compressBody(t, tc.compress, []byte(plain))
				if int64(len(wires[i])) <= integrations.DefaultReplaySmallBypassBytes {
					t.Fatalf("%s fixture %d wire=%d, want > %d (medium-entropy wire above smallBypass)",
						tc.name, i, len(wires[i]), integrations.DefaultReplaySmallBypassBytes)
				}
				mocks[i] = makeHTTPReplayMock(
					fmt.Sprintf("mock-%s-%d", tc.name, i),
					fmt.Sprintf("/comp/%d", i),
					plain,
					fmt.Sprintf(`{"enc":%q,"id":%d}`, tc.name, i),
					tc.header,
					len(wires[i]),
					base.Add(time.Duration(i)*time.Millisecond),
				)
			}
			// Also add one oversized body > budgetBytes (1.5 MiB inflated under 1 MiB budget).
			bigPlain := mediumEntropyJSONPayload("big-"+tc.name, 1536<<10)
			bigWire := compressBody(t, tc.compress, []byte(bigPlain))
			mocks = append(mocks, makeHTTPReplayMock(
				"mock-big-"+tc.name,
				"/comp/big",
				bigPlain,
				`{"big":true}`,
				tc.header,
				len(bigWire),
				base.Add(time.Second),
			))

			mm := NewMockManager(nil, nil, zap.NewNop())
			mm.SetMocksWithWindow(mocks, nil, base.Add(-time.Second), base.Add(10*time.Second))

			budget := integrations.NewReplayBudget(budgetBytes, 4<<20)
			ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), budget), 30*time.Second)
			defer cancel()

			before := heapbound.Sample()

			var wg sync.WaitGroup
			for i := 0; i < nConns; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					client, server := net.Pipe()
					done := make(chan error, 1)
					go func() {
						done <- httpint.New(zap.NewNop()).MockOutgoing(ctx, server, &models.ConditionalDstCfg{Addr: "upstream:80"}, mm, models.OutgoingOptions{})
					}()
					var raw bytes.Buffer
					fmt.Fprintf(&raw, "POST /comp/%d HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Encoding: %s\r\nContent-Length: %d\r\n\r\n",
						idx, tc.header, len(wires[idx]))
					raw.Write(wires[idx])
					code, respBody := sendRawHTTPAndReadResponse(t, client, raw.Bytes())
					want := fmt.Sprintf(`{"enc":%q,"id":%d}`, tc.name, idx)
					if code != 200 || respBody != want {
						t.Errorf("conn %d (%s): status=%d body=%q, want 200 %q", idx, tc.name, code, respBody, want)
					}
					_ = client.Close()
					<-done
				}(i)
			}
			// Run the oversized compressed request concurrently too.
			wg.Add(1)
			go func() {
				defer wg.Done()
				client, server := net.Pipe()
				done := make(chan error, 1)
				go func() {
					done <- httpint.New(zap.NewNop()).MockOutgoing(ctx, server, &models.ConditionalDstCfg{Addr: "upstream:80"}, mm, models.OutgoingOptions{})
				}()
				var raw bytes.Buffer
				fmt.Fprintf(&raw, "POST /comp/big HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Encoding: %s\r\nContent-Length: %d\r\n\r\n",
					tc.header, len(bigWire))
				raw.Write(bigWire)
				code, respBody := sendRawHTTPAndReadResponse(t, client, raw.Bytes())
				if code != 200 || respBody != `{"big":true}` {
					t.Errorf("big (%s): status=%d body=%q, want 200 {\"big\":true}", tc.name, code, respBody)
				}
				_ = client.Close()
				<-done
			}()
			wg.Wait()

			if got := budget.InUseBytes(); got != 0 {
				t.Fatalf("%s: final InUseBytes = %d, want 0", tc.name, got)
			}
			after := heapbound.Sample()
			retained := heapbound.Delta(before.LargeLiveBytes, after.LargeLiveBytes)
			if retained > 2<<20 {
				t.Fatalf("%s: retained large live heap = %s after all requests completed, want <= 2 MiB",
					tc.name, heapbound.FormatBytes(retained))
			}
		})
	}
}

// TestHTTPReplayKeepAliveReleasesBudgetBeforeNextRequest verifies that an idle
// keep-alive connection releases its replay byte lease immediately after
// writing its answer, before the next request arrives, so sibling connections
// are never starved.
func TestHTTPReplayKeepAliveReleasesBudgetBeforeNextRequest(t *testing.T) {
	const (
		bodyBytes   = 256 << 10
		budgetBytes = 256 << 10 // exact fit for 1 request at a time
	)
	base := time.Now().Add(-time.Minute)
	b1 := jsonPayloadOfSize("ka-1", bodyBytes)
	b2 := jsonPayloadOfSize("ka-2", bodyBytes)
	m1 := makeHTTPReplayMock("m1", "/ka/1", b1, `{"n":1}`, "", 0, base)
	m2 := makeHTTPReplayMock("m2", "/ka/2", b2, `{"n":2}`, "", 0, base.Add(time.Millisecond))
	mm := NewMockManager(nil, nil, zap.NewNop())
	mm.SetMocksWithWindow([]*models.Mock{m1, m2}, nil, base.Add(-time.Second), base.Add(10*time.Second))

	budget := integrations.NewReplayBudget(budgetBytes, 4<<20)
	ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), budget), 10*time.Second)
	defer cancel()

	// Conn 1 sends /ka/1 and stays OPEN idle (keep-alive).
	c1, s1 := net.Pipe()
	done1 := make(chan error, 1)
	go func() {
		done1 <- httpint.New(zap.NewNop()).MockOutgoing(ctx, s1, &models.ConditionalDstCfg{Addr: "upstream:80"}, mm, models.OutgoingOptions{})
	}()
	raw1 := fmt.Sprintf("POST /ka/1 HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(b1), b1)
	code1, resp1 := sendRawHTTPAndReadResponse(t, c1, []byte(raw1))
	if code1 != 200 || resp1 != `{"n":1}` {
		t.Fatalf("conn1: status=%d body=%q", code1, resp1)
	}

	// While conn 1 sits idle waiting for a second keep-alive request, conn 2
	// MUST be able to acquire the full 256 KiB budget immediately.
	c2, s2 := net.Pipe()
	done2 := make(chan error, 1)
	go func() {
		done2 <- httpint.New(zap.NewNop()).MockOutgoing(ctx, s2, &models.ConditionalDstCfg{Addr: "upstream:80"}, mm, models.OutgoingOptions{})
	}()
	raw2 := fmt.Sprintf("POST /ka/2 HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(b2), b2)
	code2, resp2 := sendRawHTTPAndReadResponse(t, c2, []byte(raw2))
	if code2 != 200 || resp2 != `{"n":2}` {
		t.Fatalf("conn2 while conn1 idle: status=%d body=%q", code2, resp2)
	}

	_ = c1.Close()
	_ = c2.Close()
	<-done1
	<-done2
	if got := budget.InUseBytes(); got != 0 {
		t.Fatalf("final InUseBytes = %d, want 0", got)
	}
}

func TestDeclaredDecompressedSize(t *testing.T) {
	plain := bytes.Repeat([]byte("hello-world-"), 10000) // 120,000 bytes
	gz := compressBody(t, "gzip", plain)
	if got := pkg.DeclaredDecompressedSize("gzip", gz, pkg.MaxDecompressedSize); got != int64(len(plain)) {
		t.Fatalf("gzip DeclaredDecompressedSize = %d, want %d", got, len(plain))
	}
	if got := pkg.DeclaredDecompressedSize("gzip", gz, 1024); got != 1024 {
		t.Fatalf("gzip clamped DeclaredDecompressedSize = %d, want 1024", got)
	}
	zs := compressBody(t, "zstd", plain)
	if got := pkg.DeclaredDecompressedSize("zstd", zs, pkg.MaxDecompressedSize); got != int64(len(plain)) {
		t.Fatalf("zstd DeclaredDecompressedSize = %d, want %d", got, len(plain))
	}
	zsStream := compressBody(t, "zstd-streaming", plain)
	if got := pkg.DeclaredDecompressedSize("zstd", zsStream, pkg.MaxDecompressedSize); got != 0 {
		t.Fatalf("streaming zstd DeclaredDecompressedSize = %d, want 0", got)
	}
	br := compressBody(t, "br", plain)
	if got := pkg.DeclaredDecompressedSize("br", br, pkg.MaxDecompressedSize); got != 0 {
		t.Fatalf("br DeclaredDecompressedSize = %d, want 0", got)
	}
}

// TestHTTPReplayBudgetOneCallFeedsAnotherNoDeadlock verifies that when an app
// POSTs a 70 MiB body to a converter and streams the 70 MiB response body
// directly into a second S3 PUT with Content-Length under a 128 MiB budget,
// releasing the first call's replay byte lease after matching and before
// writing its first answer byte lets the second call proceed immediately with
// zero hang and zero stall wait.
func TestHTTPReplayBudgetOneCallFeedsAnotherNoDeadlock(t *testing.T) {
	const (
		payloadBytes = 70 << 20  // 70 MiB (70 + 70 = 140 MiB > 128 MiB)
		budgetBytes  = 128 << 20 // shipped 128 MiB budget
	)
	base := time.Now().Add(-time.Minute)

	// Build deterministic 70 MiB input and converted output bodies.
	inBody := jsonPayloadOfSize("convert-in", payloadBytes)
	outBody := jsonPayloadOfSize("convert-out", payloadBytes)

	mConvert := makeHTTPReplayMock("convert", "/convert", inBody, outBody, "", 0, base)
	mPut := makeHTTPReplayMock("s3-put", "/s3/object", outBody, `{"etag":"ok"}`, "", 0, base.Add(time.Millisecond))
	mPut.Spec.HTTPReq.Method = models.Method("PUT")

	mm := NewMockManager(nil, nil, zap.NewNop())
	mm.SetMocksWithWindow([]*models.Mock{mConvert, mPut}, nil, base.Add(-time.Second), base.Add(10*time.Second))

	budget := integrations.NewReplayBudget(budgetBytes, 4<<20)
	ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), budget), 30*time.Second)
	defer cancel()

	// Conn 1: POST /convert (70 MiB request -> 70 MiB response) over backpressured net.Pipe.
	c1, s1 := net.Pipe()
	done1 := make(chan error, 1)
	go func() {
		done1 <- httpint.New(zap.NewNop()).MockOutgoing(ctx, s1, &models.ConditionalDstCfg{Addr: "converter:80"}, mm, models.OutgoingOptions{})
	}()

	// Write POST /convert in a goroutine because net.Pipe is unbuffered and
	// the server won't start writing the answer until the full request arrives.
	req1Head := fmt.Sprintf("POST /convert HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", len(inBody))
	write1Err := make(chan error, 1)
	go func() {
		if _, err := io.WriteString(c1, req1Head); err != nil {
			write1Err <- err
			return
		}
		_, err := io.WriteString(c1, inBody)
		write1Err <- err
	}()
	if err := <-write1Err; err != nil {
		t.Fatalf("write POST /convert: %v", err)
	}

	// Read ONLY the response headers of POST /convert; the 70 MiB response body
	// is still blocked in writeMockResponseBefore on s1.
	br1 := bufio.NewReader(c1)
	resp1, err := http.ReadResponse(br1, nil)
	if err != nil {
		t.Fatalf("read /convert response head: %v", err)
	}
	defer func() { _ = resp1.Body.Close() }()
	if resp1.StatusCode != 200 || resp1.ContentLength != int64(len(outBody)) {
		t.Fatalf("/convert response: status=%d contentLength=%d, want 200 %d", resp1.StatusCode, resp1.ContentLength, len(outBody))
	}

	// Lease MUST ALREADY be released before the first answer byte was written!
	if got := budget.InUseBytes(); got != 0 {
		t.Fatalf("InUseBytes after reading /convert response head = %d, want 0 (lease held during answer write)", got)
	}

	// Now open Conn 2 (PUT /s3/object with Content-Length: 70 MiB) and stream
	// resp1.Body directly into Conn 2 while Conn 1 is still writing its answer.
	c2, s2 := net.Pipe()
	done2 := make(chan error, 1)
	go func() {
		done2 <- httpint.New(zap.NewNop()).MockOutgoing(ctx, s2, &models.ConditionalDstCfg{Addr: "s3:80"}, mm, models.OutgoingOptions{})
	}()

	req2Head := fmt.Sprintf("PUT /s3/object HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", len(outBody))
	if _, err := io.WriteString(c2, req2Head); err != nil {
		t.Fatalf("write PUT head: %v", err)
	}
	if _, err := io.Copy(c2, resp1.Body); err != nil {
		t.Fatalf("stream /convert answer into PUT /s3/object: %v", err)
	}

	resp2, err := http.ReadResponse(bufio.NewReader(c2), nil)
	if err != nil {
		t.Fatalf("read PUT /s3/object response: %v", err)
	}
	resp2Body, err := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if err != nil {
		t.Fatalf("read PUT response body: %v", err)
	}
	if resp2.StatusCode != 200 || string(resp2Body) != `{"etag":"ok"}` {
		t.Fatalf("PUT /s3/object: status=%d body=%q, want 200 {\"etag\":\"ok\"}", resp2.StatusCode, string(resp2Body))
	}

	_ = c1.Close()
	_ = c2.Close()
	<-done1
	<-done2
	if got := budget.InUseBytes(); got != 0 {
		t.Fatalf("final InUseBytes = %d, want 0", got)
	}
}

// TestHTTPReplayBudgetMultiWriterTwoChunkedUploads verifies that when an app
// feeds one stream through io.MultiWriter into two concurrent uploads whose
// combined size exceeds the replay budget (both chunked AcquireSolo and
// Content-Length Acquire paths), the 1-second no-progress over-budget admission
// breaks the cycle cleanly and InUseBytes returns to 0.
func TestHTTPReplayBudgetMultiWriterTwoChunkedUploads(t *testing.T) {
	const (
		budgetBytes = 10 << 20 // 10 MiB strict in-flight budget
		uploadBytes = 6 << 20  // 6 MiB each -> 12 MiB combined (> 10 MiB)
	)

	for _, chunked := range []bool{true, false} {
		mode := "chunked_acquire_solo"
		if !chunked {
			mode = "content_length_acquire"
		}
		t.Run(mode, func(t *testing.T) {
			base := time.Now().Add(-time.Minute)
			body := jsonPayloadOfSize("multiwriter-"+mode, uploadBytes)
			m1 := makeHTTPReplayMock("mw-1", "/upload/a", body, `{"dst":"a"}`, "", 0, base)
			m2 := makeHTTPReplayMock("mw-2", "/upload/b", body, `{"dst":"b"}`, "", 0, base.Add(time.Millisecond))
			if chunked {
				delete(m1.Spec.HTTPReq.Header, "Content-Length")
				delete(m2.Spec.HTTPReq.Header, "Content-Length")
			}

			mm := NewMockManager(nil, nil, zap.NewNop())
			mm.SetMocksWithWindow([]*models.Mock{m1, m2}, nil, base.Add(-time.Second), base.Add(10*time.Second))

			// Use the real shipped 1-second stall timeout (no test override).
			budget := integrations.NewReplayBudget(budgetBytes, 4<<20)
			ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), budget), 15*time.Second)
			defer cancel()

			c1, s1 := net.Pipe()
			c2, s2 := net.Pipe()
			done1 := make(chan error, 1)
			done2 := make(chan error, 1)
			go func() {
				done1 <- httpint.New(zap.NewNop()).MockOutgoing(ctx, s1, &models.ConditionalDstCfg{Addr: "upstream:80"}, mm, models.OutgoingOptions{})
			}()
			go func() {
				done2 <- httpint.New(zap.NewNop()).MockOutgoing(ctx, s2, &models.ConditionalDstCfg{Addr: "upstream:80"}, mm, models.OutgoingOptions{})
			}()

			if chunked {
				if _, err := io.WriteString(c1, "POST /upload/a HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n"); err != nil {
					t.Fatalf("write head 1: %v", err)
				}
				if _, err := io.WriteString(c2, "POST /upload/b HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n"); err != nil {
					t.Fatalf("write head 2: %v", err)
				}
				mw := io.MultiWriter(c1, c2)
				const step = 64 << 10
				for off := 0; off < len(body); off += step {
					end := off + step
					if end > len(body) {
						end = len(body)
					}
					frame := fmt.Sprintf("%x\r\n%s\r\n", end-off, body[off:end])
					if _, err := io.WriteString(mw, frame); err != nil {
						t.Fatalf("MultiWriter chunk write at %d: %v", off, err)
					}
				}
				if _, err := io.WriteString(mw, "0\r\n\r\n"); err != nil {
					t.Fatalf("MultiWriter terminator: %v", err)
				}
			} else {
				if _, err := fmt.Fprintf(c1, "POST /upload/a HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", len(body)); err != nil {
					t.Fatalf("write head 1: %v", err)
				}
				if _, err := fmt.Fprintf(c2, "POST /upload/b HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", len(body)); err != nil {
					t.Fatalf("write head 2: %v", err)
				}
				mw := io.MultiWriter(c1, c2)
				const step = 64 << 10
				for off := 0; off < len(body); off += step {
					end := off + step
					if end > len(body) {
						end = len(body)
					}
					if _, err := io.WriteString(mw, body[off:end]); err != nil {
						t.Fatalf("MultiWriter body write at %d: %v", off, err)
					}
				}
			}

			resp1, err := http.ReadResponse(bufio.NewReader(c1), nil)
			if err != nil {
				t.Fatalf("read resp1: %v", err)
			}
			b1, _ := io.ReadAll(resp1.Body)
			_ = resp1.Body.Close()
			if resp1.StatusCode != 200 || string(b1) != `{"dst":"a"}` {
				t.Fatalf("resp1: status=%d body=%q", resp1.StatusCode, string(b1))
			}

			resp2, err := http.ReadResponse(bufio.NewReader(c2), nil)
			if err != nil {
				t.Fatalf("read resp2: %v", err)
			}
			b2, _ := io.ReadAll(resp2.Body)
			_ = resp2.Body.Close()
			if resp2.StatusCode != 200 || string(b2) != `{"dst":"b"}` {
				t.Fatalf("resp2: status=%d body=%q", resp2.StatusCode, string(b2))
			}

			_ = c1.Close()
			_ = c2.Close()
			<-done1
			<-done2

			if got := budget.InUseBytes(); got != 0 {
				t.Fatalf("%s: final InUseBytes = %d, want 0", mode, got)
			}
		})
	}
}

// TestHTTPReplayBudgetFourWorkers32MiBIn512MiBPod verifies that a 512 MiB pod
// resolves a 64 MiB in-flight budget (384 MiB pressure limit) and that 4
// concurrent workers each streaming a 32 MiB POST's 32 MiB answer directly
// into a 32 MiB PUT over backpressured net.Pipe() finish cleanly with zero
// deadlock and InUseBytes == 0.
func TestHTTPReplayBudgetFourWorkers32MiBIn512MiBPod(t *testing.T) {
	resolved := resolveReplayMemoryBudgetWith(
		nil,
		func() (int64, string, bool) { return 512 << 20, "cgroup-v2", true },
		func() (int64, bool) { return 0, false },
		func() int64 { return math.MaxInt64 },
	)
	if resolved.InFlightBytes != 64<<20 {
		t.Fatalf("512 MiB pod InFlightBytes = %d MiB, want 64 MiB", resolved.InFlightBytes>>20)
	}
	if resolved.PressureLimitBytes != 384<<20 {
		t.Fatalf("512 MiB pod PressureLimitBytes = %d MiB, want 384 MiB", resolved.PressureLimitBytes>>20)
	}

	const (
		nWorkers  = 4
		bodyBytes = 32 << 20 // 32 MiB per worker; 2 workers = 64 MiB fills strict budget
	)
	base := time.Now().Add(-time.Minute)
	mocks := make([]*models.Mock, 0, nWorkers*2)
	inBodies := make([]string, nWorkers)
	outBodies := make([]string, nWorkers)
	for i := 0; i < nWorkers; i++ {
		inBodies[i] = jsonPayloadOfSize(fmt.Sprintf("worker-in-%d", i), bodyBytes)
		outBodies[i] = jsonPayloadOfSize(fmt.Sprintf("worker-out-%d", i), bodyBytes)
		mConvert := makeHTTPReplayMock(
			fmt.Sprintf("worker-convert-%d", i),
			fmt.Sprintf("/worker/%d/convert", i),
			inBodies[i],
			outBodies[i],
			"",
			0,
			base.Add(time.Duration(2*i)*time.Millisecond),
		)
		mPut := makeHTTPReplayMock(
			fmt.Sprintf("worker-put-%d", i),
			fmt.Sprintf("/worker/%d/put", i),
			outBodies[i],
			fmt.Sprintf(`{"worker":%d,"etag":"ok"}`, i),
			"",
			0,
			base.Add(time.Duration(2*i+1)*time.Millisecond),
		)
		mPut.Spec.HTTPReq.Method = models.Method("PUT")
		mocks = append(mocks, mConvert, mPut)
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	mm.SetMocksWithWindow(mocks, nil, base.Add(-time.Second), base.Add(10*time.Second))

	// Use strict 64 MiB byte budget so 2 x 32 MiB fills 100% of the budget,
	// deterministically regressing the converter->PUT deadlock across 4 workers.
	budget := integrations.NewReplayBudget(resolved.InFlightBytes, resolved.SpillThresholdBytes)
	if raceDetectorEnabled {
		// Under -race, matching two 32 MiB JSON bodies can exceed the 1s
		// default stall timeout without stalling; keep the 64 MiB byte cap
		// strict while giving -race headroom.
		budget.SetStallTimeout(5 * time.Second)
	}
	ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), budget), 45*time.Second)
	defer cancel()

	var (
		peakInUse      atomic.Int64
		wg             sync.WaitGroup
		answersReadyWg sync.WaitGroup
	)
	answersReadyWg.Add(nWorkers)
	startStream := make(chan struct{})

	stopSample := make(chan struct{})
	go func() {
		for {
			select {
			case <-stopSample:
				return
			default:
				cur := budget.InUseBytes()
				for {
					prev := peakInUse.Load()
					if cur <= prev || peakInUse.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(time.Millisecond)
			}
		}
	}()

	for i := 0; i < nWorkers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			markedReady := false
			markReady := func() {
				if !markedReady {
					markedReady = true
					answersReadyWg.Done()
				}
			}
			defer markReady()

			// Call 1: POST /worker/<idx>/convert (32 MiB request -> 32 MiB response).
			c1, s1 := net.Pipe()
			done1 := make(chan error, 1)
			go func() {
				done1 <- httpint.New(zap.NewNop()).MockOutgoing(ctx, s1, &models.ConditionalDstCfg{Addr: "converter:80"}, mm, models.OutgoingOptions{})
			}()

			head1 := fmt.Sprintf("POST /worker/%d/convert HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", idx, len(inBodies[idx]))
			write1Err := make(chan error, 1)
			go func() {
				if _, err := io.WriteString(c1, head1); err != nil {
					write1Err <- err
					return
				}
				_, err := io.WriteString(c1, inBodies[idx])
				write1Err <- err
			}()
			if err := <-write1Err; err != nil {
				t.Errorf("worker %d write convert: %v", idx, err)
				_ = c1.Close()
				<-done1
				return
			}

			resp1, err := http.ReadResponse(bufio.NewReader(c1), nil)
			if err != nil {
				t.Errorf("worker %d read convert resp head: %v", idx, err)
				_ = c1.Close()
				<-done1
				return
			}
			if resp1.StatusCode != 200 || resp1.ContentLength != int64(len(outBodies[idx])) {
				_ = resp1.Body.Close()
				t.Errorf("worker %d convert resp: status=%d contentLength=%d, want 200 %d", idx, resp1.StatusCode, resp1.ContentLength, len(outBodies[idx]))
				_ = c1.Close()
				<-done1
				return
			}

			// Pause here while s1 is actively blocked mid-write streaming the
			// 32 MiB answer over unbuffered net.Pipe() so the test verifies all
			// 4 POST leases were released BEFORE response streaming completes.
			markReady()
			select {
			case <-startStream:
			case <-ctx.Done():
				_ = resp1.Body.Close()
				_ = c1.Close()
				<-done1
				return
			}

			// Call 2: PUT /worker/<idx>/put streaming Call 1's 32 MiB answer
			// directly over backpressured net.Pipe() while s1 is still writing.
			c2, s2 := net.Pipe()
			done2 := make(chan error, 1)
			go func() {
				done2 <- httpint.New(zap.NewNop()).MockOutgoing(ctx, s2, &models.ConditionalDstCfg{Addr: "s3:80"}, mm, models.OutgoingOptions{})
			}()

			head2 := fmt.Sprintf("PUT /worker/%d/put HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", idx, len(outBodies[idx]))
			if _, err := io.WriteString(c2, head2); err != nil {
				_ = resp1.Body.Close()
				t.Errorf("worker %d write put head: %v", idx, err)
				_ = c1.Close()
				_ = c2.Close()
				<-done1
				<-done2
				return
			}
			if _, err := io.Copy(c2, resp1.Body); err != nil {
				_ = resp1.Body.Close()
				t.Errorf("worker %d stream convert->put: %v", idx, err)
				_ = c1.Close()
				_ = c2.Close()
				<-done1
				<-done2
				return
			}
			_ = resp1.Body.Close()

			resp2, err := http.ReadResponse(bufio.NewReader(c2), nil)
			if err != nil {
				t.Errorf("worker %d read put resp: %v", idx, err)
				_ = c1.Close()
				_ = c2.Close()
				<-done1
				<-done2
				return
			}
			resp2Body, _ := io.ReadAll(resp2.Body)
			_ = resp2.Body.Close()
			want := fmt.Sprintf(`{"worker":%d,"etag":"ok"}`, idx)
			if resp2.StatusCode != 200 || string(resp2Body) != want {
				t.Errorf("worker %d put resp: status=%d body=%q, want 200 %q", idx, resp2.StatusCode, string(resp2Body), want)
			}
			_ = c1.Close()
			_ = c2.Close()
			<-done1
			<-done2
		}(i)
	}

	answersReady := make(chan struct{})
	go func() {
		answersReadyWg.Wait()
		close(answersReady)
	}()
	select {
	case <-answersReady:
	case <-ctx.Done():
		close(startStream)
		wg.Wait()
		close(stopSample)
		t.Fatalf("timed out waiting for 4 convert responses to begin streaming: %v", ctx.Err())
	}
	if inUseMidWrite := budget.InUseBytes(); inUseMidWrite != 0 {
		close(startStream)
		wg.Wait()
		close(stopSample)
		t.Fatalf("InUseBytes while 4 x 32 MiB answers are paused mid-write = %d, want 0 (POST lease not released before response write)", inUseMidWrite)
	}
	close(startStream)

	wg.Wait()
	close(stopSample)

	peak := peakInUse.Load()
	if peak == 0 {
		t.Fatal("peak InUseBytes = 0, expected non-zero budget accounting")
	}
	if peak > resolved.InFlightBytes {
		t.Fatalf("peak InUseBytes = %d MiB, want <= %d MiB (over-budget stall fallback engaged)", peak>>20, resolved.InFlightBytes>>20)
	}
	if got := budget.InUseBytes(); got != 0 {
		t.Fatalf("final InUseBytes = %d, want 0", got)
	}
}

func TestHTTPReplayBudgetStuckClientAndCompressedSoloNeverDeadlock(t *testing.T) {
	const (
		podBytes   = int64(512 << 20)
		budgetCap  = int64(64 << 20)
		reqBytes   = 32 << 20
		smallChunk = 1024
	)

	t.Run("stuck_client_plus_three_normal_clients_stay_within_64mib", func(t *testing.T) {
		resolved := resolveReplayMemoryBudgetWith(
			nil,
			func() (int64, string, bool) { return podBytes, "cgroup-v2", true },
			func() (int64, bool) { return 0, false },
			func() int64 { return math.MaxInt64 },
		)
		if resolved.InFlightBytes != budgetCap {
			t.Fatalf("resolved InFlightBytes = %d, want %d", resolved.InFlightBytes, budgetCap)
		}

		const nNormal = 3
		baseTime := time.Now().Add(-time.Minute)
		normalBody := `{"kind":"normal","pad":"` + strings.Repeat("n", reqBytes-30) + `"}`
		var mocks []*models.Mock
		for i := 0; i < nNormal; i++ {
			mocks = append(mocks, makeHTTPReplayMock(
				fmt.Sprintf("normal-%d", i),
				fmt.Sprintf("/normal/%d", i),
				normalBody,
				fmt.Sprintf(`{"ok":true,"worker":%d}`, i),
				"",
				len(normalBody),
				baseTime.Add(time.Duration(i)*time.Second),
			))
		}

		mm := NewMockManager(nil, nil, zap.NewNop())
		mm.SetMocksWithWindow(mocks, nil, baseTime.Add(-time.Second), baseTime.Add(10*time.Second))

		budget := integrations.NewReplayBudget(resolved.InFlightBytes, resolved.SpillThresholdBytes)
		if raceDetectorEnabled {
			budget.SetStallTimeout(5 * time.Second)
		}
		ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), budget), 45*time.Second)
		defer cancel()

		var peakInUse atomic.Int64
		stopSample := make(chan struct{})
		sampleDone := make(chan struct{})
		go func() {
			defer close(sampleDone)
			for {
				select {
				case <-stopSample:
					return
				default:
					cur := budget.InUseBytes()
					for {
						prev := peakInUse.Load()
						if cur <= prev || peakInUse.CompareAndSwap(prev, cur) {
							break
						}
					}
					time.Sleep(time.Millisecond)
				}
			}
		}()

		// Stuck client declares a 32 MiB body, sends only 1 KiB, and stops
		// sending forever (never closes until the test releases it).
		stuckC, stuckS := net.Pipe()
		stuckDone := make(chan error, 1)
		go func() {
			stuckDone <- httpint.New(zap.NewNop()).MockOutgoing(ctx, stuckS, &models.ConditionalDstCfg{Addr: "upstream:80"}, mm, models.OutgoingOptions{})
		}()
		stuckHead := fmt.Sprintf("POST /stuck HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", reqBytes)
		if _, err := io.WriteString(stuckC, stuckHead+strings.Repeat("x", smallChunk)); err != nil {
			t.Fatalf("write stuck prefix: %v", err)
		}

		// Wait until the stuck client has acquired its 32 MiB lease.
		waitDeadline := time.Now().Add(5 * time.Second)
		for budget.InUseBytes() < reqBytes {
			if time.Now().After(waitDeadline) {
				_ = stuckC.Close()
				<-stuckDone
				close(stopSample)
				<-sampleDone
				t.Fatalf("stuck client did not acquire 32 MiB lease (inUse=%d)", budget.InUseBytes())
			}
			time.Sleep(5 * time.Millisecond)
		}

		// Three normal 32 MiB clients run concurrently while the stuck client
		// stays paused mid-body. All three must finish 200 OK within <= 64 MiB.
		var wg sync.WaitGroup
		for i := 0; i < nNormal; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				c, s := net.Pipe()
				done := make(chan error, 1)
				go func() {
					done <- httpint.New(zap.NewNop()).MockOutgoing(ctx, s, &models.ConditionalDstCfg{Addr: "upstream:80"}, mm, models.OutgoingOptions{})
				}()
				reqHead := fmt.Sprintf("POST /normal/%d HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", idx, len(normalBody))
				writeErr := make(chan error, 1)
				go func() {
					if _, err := io.WriteString(c, reqHead); err != nil {
						writeErr <- err
						return
					}
					_, err := io.WriteString(c, normalBody)
					writeErr <- err
				}()
				if err := <-writeErr; err != nil {
					t.Errorf("normal worker %d write: %v", idx, err)
					_ = c.Close()
					<-done
					return
				}
				resp, err := http.ReadResponse(bufio.NewReader(c), nil)
				if err != nil {
					t.Errorf("normal worker %d read resp: %v", idx, err)
					_ = c.Close()
					<-done
					return
				}
				body, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				want := fmt.Sprintf(`{"ok":true,"worker":%d}`, idx)
				if resp.StatusCode != 200 || string(body) != want {
					t.Errorf("normal worker %d got %d %q, want 200 %q", idx, resp.StatusCode, string(body), want)
				}
				_ = c.Close()
				<-done
			}(i)
		}
		wg.Wait()

		// Now close the stuck client and verify its lease returns cleanly.
		_ = stuckC.Close()
		<-stuckDone
		close(stopSample)
		<-sampleDone

		if peak := peakInUse.Load(); peak > budgetCap {
			t.Fatalf("peak InUseBytes = %d MiB, want <= %d MiB", peak>>20, budgetCap>>20)
		}
		if got := budget.InUseBytes(); got != 0 {
			t.Fatalf("final InUseBytes = %d, want 0", got)
		}
	})

	t.Run("stuck_client_plus_compressed_grow_solo_never_deadlocks", func(t *testing.T) {
		// Regression test: if a compressed request holds >smallBypass and waits
		// in decompressLiveRequestBody -> GrowOrAcquireSolo while another 32 MiB
		// client is stuck mid-body, no background timer may keep lastProgress
		// alive and prevent stall-timeout recovery.
		const (
			plainBytes  = 36 << 20
			tightBudget = int64(34 << 20)
		)
		baseTime := time.Now().Add(-time.Minute)

		plainJSON := `{"kind":"comp","data":"` + strings.Repeat("a", plainBytes-30) + `"}`
		var gzBuf bytes.Buffer
		gzw, err := gzip.NewWriterLevel(&gzBuf, gzip.BestSpeed)
		if err != nil {
			t.Fatalf("gzip writer: %v", err)
		}
		if _, err := io.WriteString(gzw, plainJSON); err != nil {
			t.Fatalf("gzip write: %v", err)
		}
		if err := gzw.Close(); err != nil {
			t.Fatalf("gzip close: %v", err)
		}
		gzWire := gzBuf.Bytes()

		normalSmall := `{"kind":"ok","pad":"` + strings.Repeat("b", (2<<20)-30) + `"}`
		mocks := []*models.Mock{
			makeHTTPReplayMock("comp-0", "/comp", plainJSON, `{"comp":true}`, "gzip", len(gzWire), baseTime),
			makeHTTPReplayMock("norm-0", "/norm/0", normalSmall, `{"norm":0}`, "", len(normalSmall), baseTime.Add(time.Second)),
			makeHTTPReplayMock("norm-1", "/norm/1", normalSmall, `{"norm":1}`, "", len(normalSmall), baseTime.Add(2*time.Second)),
		}

		mm := NewMockManager(nil, nil, zap.NewNop())
		mm.SetMocksWithWindow(mocks, nil, baseTime.Add(-time.Second), baseTime.Add(10*time.Second))

		budget := integrations.NewReplayBudget(tightBudget, 4<<20)
		budget.SetStallTimeout(150 * time.Millisecond)
		ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), budget), 20*time.Second)
		defer cancel()

		// Stuck client holds 32 MiB mid-body forever.
		stuckC, stuckS := net.Pipe()
		stuckDone := make(chan error, 1)
		go func() {
			stuckDone <- httpint.New(zap.NewNop()).MockOutgoing(ctx, stuckS, &models.ConditionalDstCfg{Addr: "upstream:80"}, mm, models.OutgoingOptions{})
		}()
		stuckHead := fmt.Sprintf("POST /stuck2 HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", reqBytes)
		if _, err := io.WriteString(stuckC, stuckHead+strings.Repeat("z", smallChunk)); err != nil {
			t.Fatalf("write stuck2 prefix: %v", err)
		}
		waitDeadline := time.Now().Add(5 * time.Second)
		for budget.InUseBytes() < reqBytes {
			if time.Now().After(waitDeadline) {
				_ = stuckC.Close()
				<-stuckDone
				t.Fatalf("stuck2 did not acquire 32 MiB lease (inUse=%d)", budget.InUseBytes())
			}
			time.Sleep(5 * time.Millisecond)
		}

		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			c, s := net.Pipe()
			done := make(chan error, 1)
			go func() {
				done <- httpint.New(zap.NewNop()).MockOutgoing(ctx, s, &models.ConditionalDstCfg{Addr: "upstream:80"}, mm, models.OutgoingOptions{})
			}()
			head := fmt.Sprintf("POST /comp HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Encoding: gzip\r\nContent-Length: %d\r\n\r\n", len(gzWire))
			writeErr := make(chan error, 1)
			go func() {
				if _, err := io.WriteString(c, head); err != nil {
					writeErr <- err
					return
				}
				_, err := c.Write(gzWire)
				writeErr <- err
			}()
			if err := <-writeErr; err != nil {
				t.Errorf("comp write: %v", err)
				_ = c.Close()
				<-done
				return
			}
			resp, err := http.ReadResponse(bufio.NewReader(c), nil)
			if err != nil {
				t.Errorf("comp read resp: %v", err)
				_ = c.Close()
				<-done
				return
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != 200 || string(body) != `{"comp":true}` {
				t.Errorf("comp resp = %d %q, want 200 {\"comp\":true}", resp.StatusCode, string(body))
			}
			_ = c.Close()
			<-done
		}()
		for i := 0; i < 2; i++ {
			go func(idx int) {
				defer wg.Done()
				c, s := net.Pipe()
				done := make(chan error, 1)
				go func() {
					done <- httpint.New(zap.NewNop()).MockOutgoing(ctx, s, &models.ConditionalDstCfg{Addr: "upstream:80"}, mm, models.OutgoingOptions{})
				}()
				head := fmt.Sprintf("POST /norm/%d HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", idx, len(normalSmall))
				writeErr := make(chan error, 1)
				go func() {
					if _, err := io.WriteString(c, head); err != nil {
						writeErr <- err
						return
					}
					_, err := io.WriteString(c, normalSmall)
					writeErr <- err
				}()
				if err := <-writeErr; err != nil {
					t.Errorf("norm %d write: %v", idx, err)
					_ = c.Close()
					<-done
					return
				}
				resp, err := http.ReadResponse(bufio.NewReader(c), nil)
				if err != nil {
					t.Errorf("norm %d read resp: %v", idx, err)
					_ = c.Close()
					<-done
					return
				}
				body, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				want := fmt.Sprintf(`{"norm":%d}`, idx)
				if resp.StatusCode != 200 || string(body) != want {
					t.Errorf("norm %d resp = %d %q, want 200 %q", idx, resp.StatusCode, string(body), want)
				}
				_ = c.Close()
				<-done
			}(i)
		}

		finished := make(chan struct{})
		go func() {
			wg.Wait()
			close(finished)
		}()
		select {
		case <-finished:
		case <-ctx.Done():
			_ = stuckC.Close()
			<-stuckDone
			t.Fatalf("compressed + normal clients deadlocked behind stuck client: %v", ctx.Err())
		}

		_ = stuckC.Close()
		<-stuckDone
		if got := budget.InUseBytes(); got != 0 {
			t.Fatalf("final InUseBytes = %d, want 0", got)
		}
	})
}
