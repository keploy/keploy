package mocknoise

import (
	"fmt"
	"os"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
)

func buildCorr64MiBBody() string {
	const targetBytes = 64 << 20
	var sb strings.Builder
	sb.Grow(targetBytes + 64)
	sb.WriteByte('[')
	for i := 0; sb.Len() < targetBytes; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `{"k":"v%07d","n":%d}`, i, i)
	}
	sb.WriteByte(']')
	return sb.String()
}

func readHeapObjectsBytes() uint64 {
	samples := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(samples)
	if samples[0].Value.Kind() == metrics.KindUint64 {
		return samples[0].Value.Uint64()
	}
	return 0
}

// TestAB_Correlations64MiB is the paired A/B and 512M cgroup benchmark for
// CorrelationsFromMock on a 64 MiB JSON array of small objects.
// Skipped during regular go test runs unless RUN_WP11_AB=1 is set.
func TestAB_Correlations64MiB(t *testing.T) {
	if os.Getenv("RUN_WP11_AB") != "1" {
		t.Skip("set RUN_WP11_AB=1 to run WP11 A/B harness")
	}
	arm := os.Getenv("AB_ARM")
	if arm == "" {
		arm = "unknown"
	}
	run := os.Getenv("AB_RUN")
	if run == "" {
		run = "1"
	}

	reqBody := buildCorr64MiBBody()
	m := mockWithBodies(reqBody, `{"status":"ok"}`)

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	baseHeap := readHeapObjectsBytes()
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
				cur := readHeapObjectsBytes()
				for prev := peakHeap.Load(); cur > prev; prev = peakHeap.Load() {
					if peakHeap.CompareAndSwap(prev, cur) {
						break
					}
				}
			}
		}
	}()

	start := time.Now()
	got := CorrelationsFromMock(zap.NewNop(), m)
	elapsed := time.Since(start)

	close(stop)
	<-done

	endHeap := readHeapObjectsBytes()
	for prev := peakHeap.Load(); endHeap > prev; prev = peakHeap.Load() {
		if peakHeap.CompareAndSwap(prev, endHeap) {
			break
		}
	}
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(reqBody)

	if len(got) != 0 {
		t.Fatalf("want 0 correlations, got %d", len(got))
	}

	totalAllocMiB := float64(after.TotalAlloc-before.TotalAlloc) / (1 << 20)
	var peakDelta uint64
	if p := peakHeap.Load(); p > baseHeap {
		peakDelta = p - baseHeap
	}
	if after.HeapAlloc > before.HeapAlloc && after.HeapAlloc-before.HeapAlloc > peakDelta {
		peakDelta = after.HeapAlloc - before.HeapAlloc
	}
	peakDeltaMiB := float64(peakDelta) / (1 << 20)

	fmt.Printf("AB_CORR64M arm=%s run=%s ms=%.2f total_alloc_mib=%.2f peak_heap_delta_mib=%.2f\n",
		arm, run, float64(elapsed.Microseconds())/1000.0, totalAllocMiB, peakDeltaMiB)
}
