package http_test

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"go.keploy.io/server/v3/pkg/models"
)

// TestStoreMocksBatched_ReusesSingleZstdEncoder verifies that uploading many
// zstd-compressed batches via StoreMocks allocates only ONE 16 MiB zstd
// history buffer across the entire upload instead of a fresh 16 MiB encoder
// per batch, while every batch decodes cleanly as an independent zstd frame
// carrying the exact mocks.
func TestStoreMocksBatched_ReusesSingleZstdEncoder(t *testing.T) {
	// 10 batches x 500 mocks = 5,000 mocks. Before reusing the zstd encoder,
	// 10 batches allocate >= 160 MiB of 16 MiB fastBase.hist buffers alone.
	// With one reused encoder, total allocations stay well below 100 MiB.
	const totalMocks = 5000
	mocks := make([]*models.Mock, totalMocks)
	base := time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC)
	for i := range mocks {
		mocks[i] = &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    fmt.Sprintf("mock-zstd-reuse-%05d", i),
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    fmt.Sprintf("http://127.0.0.1:8097/item/%d", i),
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Body:       fmt.Sprintf(`{"id":%d,"ok":true}`, i),
				},
				ReqTimestampMock: base.Add(time.Duration(i) * time.Millisecond),
				ResTimestampMock: base.Add(time.Duration(i)*time.Millisecond + time.Microsecond),
			},
		}
	}

	var (
		mu             sync.Mutex
		batchesSeen    int
		decodedNames   []string
		zstdBatchCount int
	)
	zr, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatalf("zstd.NewReader: %v", err)
	}
	defer zr.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/agent/health":
			w.Header().Set("Accept-Encoding", models.MockStreamEncodingZstd)
			w.Header().Set(models.StoreMocksProtocolHeader, models.StoreMocksProtocolBatchedV1)
			w.Header().Set(models.AgentInstanceHeader, "inst-zstd-reuse")
			w.WriteHeader(http.StatusOK)
		case "/agent/storemocks/begin":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(models.AgentInstanceHeader, "inst-zstd-reuse")
			_ = json.NewEncoder(w).Encode(models.StoreMocksBeginResp{
				IsSuccess: true,
				StagingID: "stage-zstd-reuse",
			})
		case "/agent/storemocks/batch":
			var body bytes.Buffer
			if _, copyErr := body.ReadFrom(r.Body); copyErr != nil {
				http.Error(w, copyErr.Error(), http.StatusBadRequest)
				return
			}
			var decSrc *bytes.Reader
			if r.Header.Get("Content-Encoding") == models.MockStreamEncodingZstd {
				raw, decErr := zr.DecodeAll(body.Bytes(), nil)
				if decErr != nil {
					http.Error(w, fmt.Sprintf("zstd decode failed: %v", decErr), http.StatusBadRequest)
					return
				}
				decSrc = bytes.NewReader(raw)
			} else {
				decSrc = bytes.NewReader(body.Bytes())
			}
			dec := gob.NewDecoder(decSrc)
			var hdr models.MockBatchHeader
			if hErr := dec.Decode(&hdr); hErr != nil {
				http.Error(w, fmt.Sprintf("gob header decode: %v", hErr), http.StatusBadRequest)
				return
			}
			names := make([]string, 0, hdr.Count)
			for i := 0; i < hdr.Count; i++ {
				var m models.Mock
				if mErr := dec.Decode(&m); mErr != nil {
					http.Error(w, fmt.Sprintf("gob mock %d decode: %v", i, mErr), http.StatusBadRequest)
					return
				}
				names = append(names, m.Name)
			}
			mu.Lock()
			batchesSeen++
			if r.Header.Get("Content-Encoding") == models.MockStreamEncodingZstd {
				zstdBatchCount++
			}
			decodedNames = append(decodedNames, names...)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(models.AgentInstanceHeader, "inst-zstd-reuse")
			_ = json.NewEncoder(w).Encode(models.StoreMocksBatchResp{IsSuccess: true})
		case "/agent/storemocks/commit":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(models.AgentInstanceHeader, "inst-zstd-reuse")
			_ = json.NewEncoder(w).Encode(models.AgentResp{IsSuccess: true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newClient(t, srv.URL+"/agent")

	runtime.GC()
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)

	if err := client.StoreMocks(context.Background(), mocks, nil); err != nil {
		t.Fatalf("StoreMocks: %v", err)
	}

	runtime.ReadMemStats(&mAfter)
	totalAllocMB := float64(mAfter.TotalAlloc-mBefore.TotalAlloc) / (1024 * 1024)

	mu.Lock()
	gotBatches := batchesSeen
	gotZstd := zstdBatchCount
	gotCount := len(decodedNames)
	firstName, lastName := "", ""
	if gotCount > 0 {
		firstName = decodedNames[0]
		lastName = decodedNames[gotCount-1]
	}
	mu.Unlock()

	t.Logf("ZSTD_REUSE batches=%d zstdBatches=%d decoded=%d totalAllocMB=%.2f",
		gotBatches, gotZstd, gotCount, totalAllocMB)

	if gotBatches != 10 || gotZstd != 10 {
		t.Fatalf("batches=%d zstdBatches=%d; want 10, 10", gotBatches, gotZstd)
	}
	if gotCount != totalMocks || firstName != mocks[0].Name || lastName != mocks[totalMocks-1].Name {
		t.Fatalf("decoded=%d first=%q last=%q; want %d %q %q",
			gotCount, firstName, lastName, totalMocks, mocks[0].Name, mocks[totalMocks-1].Name)
	}
	// Before reuse, 10 batches x 16 MiB zstd hist alone exceeds 160 MiB
	// TotalAlloc (measured ~200+ MiB). With one reused encoder, TotalAlloc
	// across all 10 batches must stay under 100 MiB.
	if totalAllocMB > 100.0 {
		t.Fatalf("StoreMocks TotalAlloc = %.2f MB across %d zstd batches; want <= 100 MB (reusing single zstd encoder)",
			totalAllocMB, gotBatches)
	}
}

// TestStoreMocksBatched_EarlyReplyDoesNotRaceNextBatchBuffer verifies that
// reusing the zstd encoder while giving each batch a fresh send buffer is
// race-free under -race even when the server sends 200 OK before finishing
// reading batch 0's request body while the client encodes and sends batch 1.
func TestStoreMocksBatched_EarlyReplyDoesNotRaceNextBatchBuffer(t *testing.T) {
	// 2 batches (500 + 100 = 600 mocks) with high-entropy payloads so batch 0's
	// wire body stays in flight in net/http's writeLoop after the server replies
	// early before reading the body.
	const totalMocks = 600
	base := time.Date(2026, 12, 27, 5, 0, 0, 0, time.UTC)
	mocks := make([]*models.Mock, totalMocks)
	for i := 0; i < totalMocks; i++ {
		var sb strings.Builder
		sb.Grow(4096)
		for j := 0; j < 256; j++ {
			fmt.Fprintf(&sb, "%08x%08x", uint32(i*2654435761+j*40503), uint32(j*2246822519^i))
		}
		ts := base.Add(time.Duration(i) * time.Millisecond)
		mocks[i] = &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    fmt.Sprintf("mock-early-%04d", i),
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "Http"},
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://127.0.0.1/e/%d", i)},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: sb.String()},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
	}

	var (
		batchCalls atomic.Int32
		wg         sync.WaitGroup
		mu         sync.Mutex
		decoded    int
		decodeErr  error
	)
	batch1Seen := make(chan struct{})
	var closeBatch1Once sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/agent/health":
			w.Header().Set("Accept-Encoding", models.MockStreamEncodingZstd)
			w.Header().Set(models.StoreMocksProtocolHeader, models.StoreMocksProtocolBatchedV1)
			w.Header().Set(models.AgentInstanceHeader, "inst-early-reply")
			w.WriteHeader(http.StatusOK)
		case "/agent/storemocks/begin":
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(models.AgentInstanceHeader, "inst-early-reply")
			_ = json.NewEncoder(w).Encode(models.StoreMocksBeginResp{IsSuccess: true, StagingID: "stg-early-1"})
		case "/agent/storemocks/batch":
			callNum := batchCalls.Add(1)
			if callNum == 1 {
				// Reply 200 OK BEFORE reading the body on a hijacked conn so
				// the client immediately proceeds to encode and send batch 1
				// while batch 0's body bytes are still being transmitted.
				contentLen, _ := strconv.Atoi(r.Header.Get("Content-Length"))
				isZstd := r.Header.Get("Content-Encoding") == models.MockStreamEncodingZstd
				hj, ok := w.(http.Hijacker)
				if !ok {
					http.Error(w, "hijack unsupported", http.StatusInternalServerError)
					return
				}
				conn, brw, err := hj.Hijack()
				if err != nil {
					return
				}
				const replyBody = `{"isSuccess":true}`
				rawResp := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n%s: inst-early-reply\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s",
					models.AgentInstanceHeader, len(replyBody), replyBody)
				_, _ = brw.WriteString(rawResp)
				_ = brw.Flush()

				wg.Add(1)
				go func() {
					defer wg.Done()
					defer conn.Close()
					select {
					case <-batch1Seen:
					case <-time.After(100 * time.Millisecond):
					}
					buf := make([]byte, contentLen)
					if _, rerr := io.ReadFull(brw, buf); rerr != nil {
						return
					}
					var reader io.Reader = bytes.NewReader(buf)
					if isZstd {
						zr, zerr := zstd.NewReader(reader)
						if zerr != nil {
							mu.Lock()
							decodeErr = zerr
							mu.Unlock()
							return
						}
						defer zr.Close()
						reader = zr
					}
					dec := gob.NewDecoder(reader)
					var hdr models.MockBatchHeader
					if herr := dec.Decode(&hdr); herr != nil {
						mu.Lock()
						decodeErr = herr
						mu.Unlock()
						return
					}
					for i := 0; i < hdr.Count; i++ {
						var m models.Mock
						if merr := dec.Decode(&m); merr != nil {
							mu.Lock()
							decodeErr = merr
							mu.Unlock()
							return
						}
					}
					mu.Lock()
					decoded += hdr.Count
					mu.Unlock()
				}()
				return
			}

			closeBatch1Once.Do(func() { close(batch1Seen) })
			var reader io.Reader = r.Body
			if r.Header.Get("Content-Encoding") == models.MockStreamEncodingZstd {
				zr, zerr := zstd.NewReader(r.Body)
				if zerr != nil {
					http.Error(w, zerr.Error(), http.StatusBadRequest)
					return
				}
				defer zr.Close()
				reader = zr
			}
			dec := gob.NewDecoder(reader)
			var hdr models.MockBatchHeader
			if herr := dec.Decode(&hdr); herr != nil {
				http.Error(w, herr.Error(), http.StatusBadRequest)
				return
			}
			for i := 0; i < hdr.Count; i++ {
				var m models.Mock
				if merr := dec.Decode(&m); merr != nil {
					http.Error(w, merr.Error(), http.StatusBadRequest)
					return
				}
			}
			mu.Lock()
			decoded += hdr.Count
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(models.AgentInstanceHeader, "inst-early-reply")
			_ = json.NewEncoder(w).Encode(models.StoreMocksBatchResp{IsSuccess: true})
		case "/agent/storemocks/commit":
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(models.AgentInstanceHeader, "inst-early-reply")
			_ = json.NewEncoder(w).Encode(models.AgentResp{IsSuccess: true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer func() {
		srv.Close()
		wg.Wait()
	}()

	client := newClient(t, srv.URL+"/agent")
	if err := client.StoreMocks(context.Background(), mocks, nil); err != nil {
		t.Fatalf("StoreMocks: %v", err)
	}
	// Close the test server before waiting on hijacked goroutines and reading
	// shared results so no HTTP handler goroutine can outlive the test.
	srv.Close()
	wg.Wait()

	mu.Lock()
	gotErr := decodeErr
	gotDecoded := decoded
	mu.Unlock()
	if gotErr != nil {
		t.Fatalf("batch 0 decode after early reply: %v", gotErr)
	}
	if gotBatches := batchCalls.Load(); gotBatches != 2 {
		t.Fatalf("batchCalls = %d; want 2", gotBatches)
	}
	if gotDecoded < 100 {
		t.Fatalf("decoded = %d; want at least batch 1 (100 mocks)", gotDecoded)
	}
}

type large16MBPayloadSource struct {
	mu           sync.Mutex
	loadCount    int
	heapAtLoad   []uint64
	payloadBytes int
}

func (s *large16MBPayloadSource) LoadPayload(_ context.Context, at models.PayloadAt) (*models.Mock, error) {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	s.mu.Lock()
	s.loadCount++
	s.heapAtLoad = append(s.heapAtLoad, ms.HeapAlloc)
	s.mu.Unlock()

	// Compressible 16 MiB payload so wireBytes is tiny (~2 KiB) while the
	// uncompressed gob+zstd stream exercises the full 16 MiB zstd window.
	chunk := strings.Repeat("0123456789abcdef", s.payloadBytes/16)
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GRPC_EXPORT,
		Name:    at.Name,
		Spec: models.MockSpec{
			GRPCReq: &models.GrpcReq{
				Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/svc.Big/Unary"}},
			},
			GRPCResp: &models.GrpcResp{
				Body: models.GrpcLengthPrefixedMessage{DecodedData: chunk},
			},
		},
	}, nil
}

func (s *large16MBPayloadSource) SetPayloadMutator(models.PayloadMutator) {}
func (s *large16MBPayloadSource) PayloadMutator() models.PayloadMutator   { return nil }

// TestStoreMocksBatched_Large16MBMockDoesNotPinZstdEncoder verifies that
// uploading >8 MiB mocks (such as 16 MiB unary gRPC answers) never keeps a
// 16 MiB zstd encoder history buffer pinned in memory while the next large
// mock is hydrated via WithPayloads, while normal small batches before and
// after still compress and round-trip cleanly.
func TestStoreMocksBatched_Large16MBMockDoesNotPinZstdEncoder(t *testing.T) {
	const payloadBytes = 16 << 20 // 16 MiB

	var (
		mu           sync.Mutex
		decodedNames []string
		decodedSizes map[string]int
	)
	decodedSizes = make(map[string]int)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/agent/health":
			w.Header().Set("Accept-Encoding", models.MockStreamEncodingZstd)
			w.Header().Set(models.StoreMocksProtocolHeader, models.StoreMocksProtocolBatchedV1)
			w.Header().Set(models.AgentInstanceHeader, "inst-large16")
			w.WriteHeader(http.StatusOK)
		case "/agent/storemocks/begin":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(models.AgentInstanceHeader, "inst-large16")
			_ = json.NewEncoder(w).Encode(models.StoreMocksBeginResp{
				IsSuccess: true,
				StagingID: "stage-large16",
			})
		case "/agent/storemocks/batch":
			var body bytes.Buffer
			if _, err := body.ReadFrom(r.Body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var decSrc *bytes.Reader
			if r.Header.Get("Content-Encoding") == models.MockStreamEncodingZstd {
				zr, err := zstd.NewReader(nil)
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				raw, decErr := zr.DecodeAll(body.Bytes(), nil)
				zr.Close()
				if decErr != nil {
					http.Error(w, fmt.Sprintf("zstd decode: %v", decErr), http.StatusBadRequest)
					return
				}
				decSrc = bytes.NewReader(raw)
			} else {
				decSrc = bytes.NewReader(body.Bytes())
			}
			dec := gob.NewDecoder(decSrc)
			var hdr models.MockBatchHeader
			if err := dec.Decode(&hdr); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			for i := 0; i < hdr.Count; i++ {
				var m models.Mock
				if err := dec.Decode(&m); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				mu.Lock()
				decodedNames = append(decodedNames, m.Name)
				if m.Spec.GRPCResp != nil {
					decodedSizes[m.Name] = len(m.Spec.GRPCResp.Body.DecodedData)
				}
				mu.Unlock()
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(models.AgentInstanceHeader, "inst-large16")
			_ = json.NewEncoder(w).Encode(models.StoreMocksBatchResp{IsSuccess: true})
		case "/agent/storemocks/commit":
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(models.AgentInstanceHeader, "inst-large16")
			_ = json.NewEncoder(w).Encode(models.AgentResp{IsSuccess: true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Mix: 1 small batch (500 mocks) to warm any reusable encoder, followed by
	// two 16 MiB on-disk gRPC mocks, followed by 1 small batch (10 mocks).
	src := &large16MBPayloadSource{payloadBytes: payloadBytes}
	var mocks []*models.Mock
	for i := 0; i < 500; i++ {
		mocks = append(mocks, &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    fmt.Sprintf("small-pre-%03d", i),
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: models.Method("GET"), URL: "http://127.0.0.1/p"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			},
		})
	}
	for i := 0; i < 2; i++ {
		big := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GRPC_EXPORT,
			Name:    fmt.Sprintf("grpc-16m-%d", i),
		}
		big.LeavePayloadOnDisk(src, models.PayloadAt{Name: big.Name, Length: payloadBytes})
		mocks = append(mocks, big)
	}
	for i := 0; i < 10; i++ {
		mocks = append(mocks, &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    fmt.Sprintf("small-post-%02d", i),
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: models.Method("GET"), URL: "http://127.0.0.1/q"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			},
		})
	}

	runtime.GC()
	runtime.GC()
	var baseMS runtime.MemStats
	runtime.ReadMemStats(&baseMS)

	client := newClient(t, srv.URL+"/agent")
	if err := client.StoreMocks(context.Background(), mocks, nil); err != nil {
		t.Fatalf("StoreMocks: %v", err)
	}

	src.mu.Lock()
	loads := append([]uint64(nil), src.heapAtLoad...)
	src.mu.Unlock()
	if len(loads) != 2 {
		t.Fatalf("expected 2 large payload loads, got %d", len(loads))
	}
	// At BOTH large-mock hydration points (after the pre-warmed small batch AND
	// after the first 16 MiB batch), the zstd history buffer must NOT be pinned
	// in live heap.
	const maxPinnedDelta = 2 << 20 // 2 MiB ceiling (released delta is ~0.7 MiB)
	for i, h := range loads {
		var delta uint64
		if h > baseMS.HeapAlloc {
			delta = h - baseMS.HeapAlloc
		}
		t.Logf("large mock %d hydration live HeapAlloc delta = %.2f MiB (base=%.2f MiB, atLoad=%.2f MiB)",
			i, float64(delta)/(1<<20), float64(baseMS.HeapAlloc)/(1<<20), float64(h)/(1<<20))
		if delta > maxPinnedDelta {
			t.Fatalf("zstd encoder buffer remained pinned before hydrating 16 MiB mock %d: live HeapAlloc delta = %.2f MiB > 2 MiB",
				i, float64(delta)/(1<<20))
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(decodedNames) != len(mocks) {
		t.Fatalf("decoded %d mocks, want %d", len(decodedNames), len(mocks))
	}
	for i := 0; i < 2; i++ {
		name := fmt.Sprintf("grpc-16m-%d", i)
		if decodedSizes[name] != payloadBytes {
			t.Fatalf("%s decoded size = %d, want %d", name, decodedSizes[name], payloadBytes)
		}
	}
}
