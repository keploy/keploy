// Package heapbound samples live Go heap bytes after garbage collection via
// runtime/metrics so unit tests can enforce constant-memory bounds without
// pulling test-only helpers into production binaries.
//
// It is imported only by _test.go files.
package heapbound

import (
	"fmt"
	"runtime"
	"runtime/metrics"
	"sync"
	"testing"
)

// Snapshot captures live heap metrics from one atomic runtime/metrics.Read
// after two garbage collection cycles.
type Snapshot struct {
	// LiveBytes is /gc/heap/allocs:bytes minus /gc/heap/frees:bytes after two
	// GCs (the first drops sync.Pool victims, the second sweeps them). Unlike
	// /gc/heap/live:bytes, it is immune to benign concurrent GC mark-worker
	// double-counting of shared objects.
	LiveBytes uint64

	// LargeLiveBytes is the exact byte footprint of live large objects
	// (>32 KiB, rounded to 8 KiB pages) computed from the same atomic Read by
	// subtracting all small size-class histogram buckets from LiveBytes.
	LargeLiveBytes uint64

	// MarkedLiveBytes is the runtime's /gc/heap/live:bytes metric (bytes
	// marked by the completed GC cycle).
	MarkedLiveBytes uint64

	// HeapObjectsBytes is /memory/classes/heap/objects:bytes from the same Read.
	HeapObjectsBytes uint64
}

// Sample forces two GC cycles (dropping sync.Pool victims then sweeping them)
// and reads a single consistent runtime/metrics snapshot.
func Sample() Snapshot {
	runtime.GC()
	runtime.GC()

	samples := []metrics.Sample{
		{Name: "/gc/heap/allocs:bytes"},
		{Name: "/gc/heap/frees:bytes"},
		{Name: "/gc/heap/allocs-by-size:bytes"},
		{Name: "/gc/heap/frees-by-size:bytes"},
		{Name: "/gc/heap/live:bytes"},
		{Name: "/memory/classes/heap/objects:bytes"},
	}
	metrics.Read(samples)

	var live uint64
	if allocs, frees := metricUint64(samples[0]), metricUint64(samples[1]); allocs > frees {
		live = allocs - frees
	}

	large := live
	if samples[2].Value.Kind() == metrics.KindFloat64Histogram &&
		samples[3].Value.Kind() == metrics.KindFloat64Histogram {
		allocH := samples[2].Value.Float64Histogram()
		freeH := samples[3].Value.Float64Histogram()
		// Every bucket except the final (+Inf) bucket covers one small size
		// class whose size is Buckets[i+1]-1. Subtracting live small-class
		// bytes leaves exact large-object (>32 KiB) pages.
		var small uint64
		n := len(allocH.Counts) - 1
		if len(freeH.Counts)-1 < n {
			n = len(freeH.Counts) - 1
		}
		for i := 0; i < n; i++ {
			if allocH.Counts[i] > freeH.Counts[i] && i+1 < len(allocH.Buckets) && allocH.Buckets[i+1] >= 1 {
				small += (allocH.Counts[i] - freeH.Counts[i]) * uint64(allocH.Buckets[i+1]-1)
			}
		}
		if large > small {
			large -= small
		} else {
			large = 0
		}
	}

	return Snapshot{
		LiveBytes:        live,
		LargeLiveBytes:   large,
		MarkedLiveBytes:  metricUint64(samples[4]),
		HeapObjectsBytes: metricUint64(samples[5]),
	}
}

func metricUint64(s metrics.Sample) uint64 {
	if s.Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return s.Value.Uint64()
}

// LiveBytes returns LiveBytes from a fresh Sample.
func LiveBytes() uint64 { return Sample().LiveBytes }

// LargeLiveBytes returns LargeLiveBytes from a fresh Sample.
func LargeLiveBytes() uint64 { return Sample().LargeLiveBytes }

// MarkedLiveBytes returns MarkedLiveBytes (/gc/heap/live:bytes) from a fresh Sample.
func MarkedLiveBytes() uint64 { return Sample().MarkedLiveBytes }

// Delta returns after - before, clamping at 0 when after <= before.
func Delta(before, after uint64) uint64 {
	if after <= before {
		return 0
	}
	return after - before
}

// FormatBytes formats bytes as MiB or KiB for concise failure messages.
func FormatBytes(b uint64) string {
	const mib = 1 << 20
	const kib = 1 << 10
	if b >= mib {
		return fmt.Sprintf("%.2f MiB (%d B)", float64(b)/mib, b)
	}
	if b >= kib {
		return fmt.Sprintf("%.1f KiB (%d B)", float64(b)/kib, b)
	}
	return fmt.Sprintf("%d B", b)
}

// AssertDelta fails t when Delta(before, after) exceeds maxBytes.
func AssertDelta(t testing.TB, what string, before, after, maxBytes uint64) {
	t.Helper()
	if got := Delta(before, after); got > maxBytes {
		t.Fatalf("%s: live heap grew by %s (before=%s after=%s), exceeding bound %s",
			what, FormatBytes(got), FormatBytes(before), FormatBytes(after), FormatBytes(maxBytes))
	}
}

// Tracker records live-heap snapshots over a streaming loop relative to a
// baseline captured at NewTracker. All methods are safe for concurrent use.
type Tracker struct {
	mu             sync.Mutex
	base           Snapshot
	peakDelta      uint64
	peakLargeDelta uint64
	samples        []Snapshot
}

// NewTracker captures a baseline Snapshot and returns a Tracker for subsequent
// Record calls.
func NewTracker() *Tracker {
	return &Tracker{base: Sample()}
}

// Base returns the baseline Snapshot captured by NewTracker.
func (tr *Tracker) Base() Snapshot {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.base
}

// Record samples the heap, updates peak deltas above Base, and returns the
// captured Snapshot.
func (tr *Tracker) Record() Snapshot {
	snap := Sample()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.samples = append(tr.samples, snap)
	if d := Delta(tr.base.LiveBytes, snap.LiveBytes); d > tr.peakDelta {
		tr.peakDelta = d
	}
	if d := Delta(tr.base.LargeLiveBytes, snap.LargeLiveBytes); d > tr.peakLargeDelta {
		tr.peakLargeDelta = d
	}
	return snap
}

// PeakDeltaBytes returns the largest LiveBytes growth seen above Base.
func (tr *Tracker) PeakDeltaBytes() uint64 {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.peakDelta
}

// PeakLargeDeltaBytes returns the largest LargeLiveBytes growth seen above Base.
func (tr *Tracker) PeakLargeDeltaBytes() uint64 {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.peakLargeDelta
}

// Samples returns a copy of all recorded Snapshots.
func (tr *Tracker) Samples() []Snapshot {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	out := make([]Snapshot, len(tr.samples))
	copy(out, tr.samples)
	return out
}

// AssertPeak fails t when no samples were recorded or when PeakDeltaBytes
// exceeds maxBytes.
func (tr *Tracker) AssertPeak(t testing.TB, what string, maxBytes uint64) {
	t.Helper()
	tr.mu.Lock()
	n := len(tr.samples)
	peak := tr.peakDelta
	baseLive := tr.base.LiveBytes
	tr.mu.Unlock()
	if n == 0 {
		t.Fatalf("%s: no heap samples were recorded; call Record before asserting peak", what)
		return
	}
	if peak > maxBytes {
		t.Fatalf("%s: peak live heap grew by %s above baseline %s (samples=%d), exceeding bound %s",
			what, FormatBytes(peak), FormatBytes(baseLive), n, FormatBytes(maxBytes))
	}
}

// AssertPeakLarge fails t when no samples were recorded or when
// PeakLargeDeltaBytes exceeds maxBytes.
func (tr *Tracker) AssertPeakLarge(t testing.TB, what string, maxBytes uint64) {
	t.Helper()
	tr.mu.Lock()
	n := len(tr.samples)
	peak := tr.peakLargeDelta
	baseLarge := tr.base.LargeLiveBytes
	tr.mu.Unlock()
	if n == 0 {
		t.Fatalf("%s: no heap samples were recorded; call Record before asserting large peak", what)
		return
	}
	if peak > maxBytes {
		t.Fatalf("%s: peak large live heap grew by %s above baseline %s (samples=%d), exceeding bound %s",
			what, FormatBytes(peak), FormatBytes(baseLarge), n, FormatBytes(maxBytes))
	}
}
