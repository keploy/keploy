package heapbound

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
)

type spyTB struct {
	testing.TB
	fatalMsg string
}

func (s *spyTB) Helper() {}
func (s *spyTB) Fatalf(format string, args ...any) {
	s.fatalMsg = fmt.Sprintf(format, args...)
}

func TestSampleAndTrackerDetectRetainedAndReleasedHeap(t *testing.T) {
	const payload = 4 << 20 // 4 MiB

	tr := NewTracker()
	before := tr.Base()
	if before.LiveBytes == 0 {
		t.Fatalf("expected non-zero baseline LiveBytes, got %+v", before)
	}
	if before.LargeLiveBytes >= before.LiveBytes {
		t.Fatalf("expected LargeLiveBytes (%s) < LiveBytes (%s) because small objects exist on heap",
			FormatBytes(before.LargeLiveBytes), FormatBytes(before.LiveBytes))
	}

	var held Snapshot
	func() {
		buf := make([]byte, payload)
		for i := 0; i < len(buf); i += 4096 {
			buf[i] = byte(i)
		}
		held = tr.Record()
		runtime.KeepAlive(buf)
	}()

	liveDelta := Delta(before.LiveBytes, held.LiveBytes)
	largeDelta := Delta(before.LargeLiveBytes, held.LargeLiveBytes)
	if largeDelta < payload || largeDelta > payload+(1<<20) {
		t.Fatalf("retained 4 MiB slice measured LargeLiveBytes delta %s, want within [4 MiB, 5 MiB]", FormatBytes(largeDelta))
	}
	if liveDelta < payload-(512<<10) {
		t.Fatalf("retained 4 MiB slice measured LiveBytes delta %s, want >= 3.5 MiB", FormatBytes(liveDelta))
	}
	if tr.PeakLargeDeltaBytes() < payload {
		t.Fatalf("Tracker.PeakLargeDeltaBytes=%s, want >= 4 MiB", FormatBytes(tr.PeakLargeDeltaBytes()))
	}

	// Verify AssertPeak and AssertPeakLarge fail when bound is breached.
	spy := &spyTB{TB: t}
	tr.AssertPeak(spy, "retained-leak", 1<<20)
	if !strings.Contains(spy.fatalMsg, "retained-leak") {
		t.Fatalf("expected AssertPeak to fail on 4 MiB leak with 1 MiB bound, got %q", spy.fatalMsg)
	}
	spy2 := &spyTB{TB: t}
	tr.AssertPeakLarge(spy2, "retained-large-leak", 1<<20)
	if !strings.Contains(spy2.fatalMsg, "retained-large-leak") {
		t.Fatalf("expected AssertPeakLarge to fail on 4 MiB leak with 1 MiB bound, got %q", spy2.fatalMsg)
	}

	// After the closure returns, buf is unreachable and live large bytes drop
	// back near baseline.
	after := Sample()
	reclaimedLargeDelta := Delta(before.LargeLiveBytes, after.LargeLiveBytes)
	if reclaimedLargeDelta > 1<<20 {
		t.Fatalf("after releasing 4 MiB slice, LargeLiveBytes delta is still %s (before=%s after=%s)",
			FormatBytes(reclaimedLargeDelta), FormatBytes(before.LargeLiveBytes), FormatBytes(after.LargeLiveBytes))
	}
	if len(tr.Samples()) != 1 {
		t.Fatalf("Samples() len=%d, want 1", len(tr.Samples()))
	}
}

func TestTrackerFailsClosedWhenNoSamplesRecorded(t *testing.T) {
	tr := NewTracker()

	spyPeak := &spyTB{TB: t}
	tr.AssertPeak(spyPeak, "zero-samples-live", 1<<30)
	if !strings.Contains(spyPeak.fatalMsg, "no heap samples were recorded") {
		t.Fatalf("expected AssertPeak to fail closed with 0 samples, got %q", spyPeak.fatalMsg)
	}

	spyLarge := &spyTB{TB: t}
	tr.AssertPeakLarge(spyLarge, "zero-samples-large", 1<<30)
	if !strings.Contains(spyLarge.fatalMsg, "no heap samples were recorded") {
		t.Fatalf("expected AssertPeakLarge to fail closed with 0 samples, got %q", spyLarge.fatalMsg)
	}
}

func TestTrackerConcurrentRecordAndRead(t *testing.T) {
	tr := NewTracker()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = tr.Record()
			_ = tr.PeakDeltaBytes()
			_ = tr.PeakLargeDeltaBytes()
			_ = tr.Samples()
			_ = tr.Base()
		}()
	}
	wg.Wait()
	if got := len(tr.Samples()); got != 4 {
		t.Fatalf("concurrent Samples() len=%d, want 4", got)
	}
}

func TestDeltaAndAssertDeltaBounds(t *testing.T) {
	if got := Delta(100, 50); got != 0 {
		t.Fatalf("Delta(100, 50)=%d, want 0 (must not underflow)", got)
	}
	if got := Delta(100, 100); got != 0 {
		t.Fatalf("Delta(100, 100)=%d, want 0", got)
	}
	if got := Delta(100, 142); got != 42 {
		t.Fatalf("Delta(100, 142)=%d, want 42", got)
	}

	okSpy := &spyTB{TB: t}
	AssertDelta(okSpy, "within-bound", 100, 200, 100)
	if okSpy.fatalMsg != "" {
		t.Fatalf("AssertDelta unexpectedly failed at exact bound: %q", okSpy.fatalMsg)
	}

	failSpy := &spyTB{TB: t}
	AssertDelta(failSpy, "over-bound", 100, 201, 100)
	if !strings.Contains(failSpy.fatalMsg, "over-bound") {
		t.Fatalf("AssertDelta did not fail when over bound: %q", failSpy.fatalMsg)
	}
}
