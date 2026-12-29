package routes

import (
	"bytes"
	"io"
	"net/http"
	"runtime"
	"sync"
	"testing"

	"github.com/klauspost/compress/zstd"
	"go.keploy.io/server/v3/pkg/models"
)

func compressZstdPayload(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf, zstd.WithWindowSize(models.MockStreamZstdWindow))
	if err != nil {
		t.Fatalf("zstd.NewWriter: %v", err)
	}
	if _, err := zw.Write(raw); err != nil {
		t.Fatalf("zstd write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zstd close: %v", err)
	}
	return buf.Bytes()
}

// TestStoreMocksBody_ZstdPoolReuseAndErrorDrop verifies that repeated zstd
// /storemocks/batch requests reuse pooled zstd decoders instead of allocating
// ~8-16 MiB per batch, and that corrupt zstd streams drop the poisoned decoder
// without breaking subsequent valid requests.
func TestStoreMocksBody_ZstdPoolReuseAndErrorDrop(t *testing.T) {
	// Create a payload large enough to allocate a full zstd window/history block.
	raw := bytes.Repeat([]byte("{\"find\":\"own\",\"filter\":{\"_id\":2000001},\"value\":\"own-2000001\"}\n"), 4096)
	comp := compressZstdPayload(t, raw)

	decodeOnce := func(payload []byte) ([]byte, error) {
		req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1/storemocks/batch", bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Encoding", models.MockStreamEncodingZstd)
		rc, err := storeMocksBody(req)
		if err != nil {
			return nil, err
		}
		out, rerr := io.ReadAll(rc)
		_ = rc.Close()
		// Close must be idempotent.
		_ = rc.Close()
		return out, rerr
	}

	// Warm one decoder into the pool.
	got, err := decodeOnce(comp)
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("warm decode failed: err=%v len=%d want=%d", err, len(got), len(raw))
	}

	// Measure total allocations across 30 consecutive zstd batches even across
	// explicit GC cycles. Without a GC-resilient decoder cache this allocates
	// ~290 MiB of zstd history/block buffers.
	const batches = 30
	var mBefore, mAfter runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&mBefore)
	for i := 0; i < batches; i++ {
		if i%5 == 0 {
			runtime.GC()
		}
		req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1/storemocks/batch", bytes.NewReader(comp))
		if err != nil {
			t.Fatalf("batch %d req: %v", i, err)
		}
		req.Header.Set("Content-Encoding", models.MockStreamEncodingZstd)
		rc, err := storeMocksBody(req)
		if err != nil {
			t.Fatalf("batch %d storeMocksBody: %v", i, err)
		}
		n, err := io.Copy(io.Discard, rc)
		_ = rc.Close()
		if err != nil || n != int64(len(raw)) {
			t.Fatalf("batch %d copy: err=%v n=%d want=%d", i, err, n, len(raw))
		}
	}
	runtime.ReadMemStats(&mAfter)
	allocMB := float64(mAfter.TotalAlloc-mBefore.TotalAlloc) / (1024 * 1024)
	const maxAllocMB = 15.0
	if allocMB > maxAllocMB {
		t.Fatalf("%d zstd storeMocksBody calls allocated %.1f MiB; want <= %.1f MiB (decoder not reused across GC)", batches, allocMB, maxAllocMB)
	}
	t.Logf("ZSTD_CACHE_30_BATCHES alloc=%.1f MiB (limit=%.1f MiB)", allocMB, maxAllocMB)

	// Releasing decoders on commit must drop idle cache count to 0 immediately.
	releaseStoreMocksZstdDecoders()
	storeMocksZstdCache.mu.Lock()
	idleAfter := len(storeMocksZstdCache.idle)
	storeMocksZstdCache.mu.Unlock()
	if idleAfter != 0 {
		t.Fatalf("idle zstd decoders after release = %d; want 0", idleAfter)
	}

	// Corrupt zstd frame must return an error and drop the decoder cleanly so
	// subsequent valid calls still decode identically.
	corrupt := append([]byte(nil), comp...)
	for i := len(corrupt) / 2; i < len(corrupt); i++ {
		corrupt[i] ^= 0xff
	}
	if _, err := decodeOnce(corrupt); err == nil {
		t.Fatalf("expected error on corrupt zstd payload")
	}
	got2, err := decodeOnce(comp)
	if err != nil || !bytes.Equal(got2, raw) {
		t.Fatalf("post-corrupt decode failed: err=%v len=%d", err, len(got2))
	}

	// Concurrent safety under -race.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 4; i++ {
				out, err := decodeOnce(comp)
				if err != nil || !bytes.Equal(out, raw) {
					t.Errorf("concurrent decode failed: err=%v len=%d", err, len(out))
				}
			}
		}()
	}
	wg.Wait()
}
