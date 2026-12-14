package manager

import (
	"fmt"
	"math/rand"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

var asgardBody24K = strings.Repeat("x", 24*1024)
var asgardBody64K = strings.Repeat("y", 64*1024)

func makeAsgardMock(at time.Time, payloadBytes int) *models.Mock {
	mk := httpMockAt(at)
	if payloadBytes >= 64*1024 {
		mk.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: asgardBody64K}
	} else {
		mk.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: asgardBody24K}
	}
	return mk
}

// TestAsgardScale_HeldSliceLockExplosion reproduces the Flipkart asgard-20261214
// syncMock death spiral at production scale shape:
//   - thousands of open windows (asgard: 2,900..7,942)
//   - ~25 KiB mocks arriving out-of-order across egress parsers (~500-750/s)
//   - large buffered batches resolved into m.held (asgard L7839: 2,224 mocks
//     entering m.held at held_total=128,392 -> mu_held=1.371s!)
//   - a claimed oldest window blocking fitHoldLocked (asgard L78825..L135147:
//     held_bytes climbed 60.7 MB -> 1,324 MB -> 3,611.5 MB = 56x over MaxHeldBytes).
//
// Red-first expectations on unpatched code:
//  1. held_bytes blows far past MaxHeldBytes (64 MiB) when the oldest window is
//     claimed before entering ResolveKept (or after fitHoldLocked's m.heldBytes > m.pooled
//     guard short-circuits).
//  2. Single ResolveRange m.mu lock hold explodes into hundreds of ms / >1s due to
//     O(B * H) copy() inside holdLocked / unholdLocked.
func TestAsgardScale_HeldSliceLockExplosion(t *testing.T) {
	outCh := make(chan *models.Mock, 4096)
	mapCh := make(chan models.TestMockMapping, 4096)
	doneDrain := make(chan struct{})
	go func() {
		defer close(doneDrain)
		for range outCh {
		}
	}()
	go func() {
		for range mapCh {
		}
	}()
	mgr := openWindowManager(outCh, mapCh)
	mgr.pool = newHoldPool(MaxHeldBytes)
	defer func() {
		mgr.CloseOutChan()
		<-doneDrain
		close(mapCh)
	}()

	// Open 3,000 concurrent windows (matching asgard 6txvw's 2,900-3,836 open windows;
	// rgns5 reached 7,942).
	const numOpen = 3000
	wins := make([]*Window, numOpen)
	winStart := time.Now().Add(-15 * time.Second)
	for i := 0; i < numOpen; i++ {
		wins[i] = mgr.OpenWindow(winStart.Add(time.Duration(i)*time.Millisecond), nil)
	}
	defer func() {
		for _, w := range wins {
			w.Close()
		}
	}()

	// Simulate the exact capture.go pattern: oldest window calls Keep() BEFORE
	// entering ResolveKept (waiting behind lock contention / PodResolveScope).
	if !wins[0].Keep() {
		t.Fatalf("expected oldest window Keep() to succeed initially")
	}

	// Drive 15,000 mocks (~360 MiB at 24 KiB each, 5.6x over 64 MiB MaxHeldBytes)
	// in batches of 1,500 mocks with realistic out-of-order timestamps (matching
	// asgard L7839's 2,224-mock resolve batches).
	const (
		batches      = 10
		batchSize    = 1500
		mockPayload  = 24 * 1024
		staleAge     = 12 * time.Second // past 7s StaleHorizon so mocks move to m.held
	)
	rng := rand.New(rand.NewSource(42))
	var resolveDurs []time.Duration
	var peakHeldBytes int64
	var peakHeldCount int

	for b := 0; b < batches; b++ {
		for i := 0; i < batchSize; i++ {
			// Out-of-order across the window span (multi-connection parser jitter)
			jitter := time.Duration(rng.Intn(8000)) * time.Millisecond
			at := winStart.Add(10*time.Millisecond + jitter)
			mgr.AddMock(makeAsgardMock(at, mockPayload))
		}
		// Trigger a duplicate ResolveRange (past StaleHorizon -> moves buffer into m.held)
		dupStart := winStart.Add(time.Duration(b) * 5 * time.Millisecond)
		t0 := time.Now()
		mgr.ResolveRange(dupStart, dupStart.Add(2*time.Millisecond), "", false, false)
		dur := time.Since(t0)
		resolveDurs = append(resolveDurs, dur)

		mgr.mu.Lock()
		hb := mgr.heldBytes
		hc := mgr.held.len()
		mgr.mu.Unlock()
		if hb > peakHeldBytes {
			peakHeldBytes = hb
		}
		if hc > peakHeldCount {
			peakHeldCount = hc
		}
		t.Logf("batch=%d resolve_dur=%v held_count=%d held_bytes=%.1f MiB (limit=%.1f MiB) open_windows=%d",
			b+1, dur, hc, float64(hb)/(1<<20), float64(MaxHeldBytes)/(1<<20), mgr.OpenWindows())
	}

	// Now measure a kept ResolveRange taking a slice out of m.held.
	takeStart := winStart.Add(2 * time.Second)
	t0 := time.Now()
	mgr.ResolveRange(takeStart, takeStart.Add(50*time.Millisecond), "test-kept-1", true, true)
	takeDur := time.Since(t0)

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	sorted := append([]time.Duration(nil), resolveDurs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	maxDur := sorted[len(sorted)-1]
	p50Dur := sorted[len(sorted)/2]

	t.Logf("SUMMARY: resolve_p50=%v resolve_max=%v take_kept=%v peak_held=%d mocks (%.1f MiB vs 64 MiB limit) heap_inuse=%.1f MiB",
		p50Dur, maxDur, takeDur, peakHeldCount, float64(peakHeldBytes)/(1<<20), float64(ms.HeapInuse)/(1<<20))

	// Target invariants (RED before fix, GREEN after fix):
	// 1) Even if a legacy caller called Keep() before entering ResolveKept and
	//    stalled, the hard OOM backstop keeps held_bytes strictly <= 2*MaxHeldBytes
	//    (never 3.61 GB OOM) with explicit cutDropped loss accounting.
	const maxAllowedBytes = 2 * MaxHeldBytes
	if peakHeldBytes > maxAllowedBytes {
		t.Errorf("HOLD_BUDGET_BYPASSED: peak held_bytes=%.1f MiB exceeded hard ceiling %.1f MiB",
			float64(peakHeldBytes)/(1<<20), float64(maxAllowedBytes)/(1<<20))
	}
	// 2) Median ResolveRange duration must stay bounded (< 25 ms non-race, < 120 ms -race).
	// Using p50 avoids false flakes from a single OS/CFS quota preemption while
	// deterministically catching any O(B*H) slice-copy regression.
	if p50Dur > asgardLockHoldLimit {
		t.Errorf("LOCK_HOLD_EXPLOSION: p50 ResolveRange duration=%v (max=%v) exceeded %v threshold (O(B*H) slice copy under m.mu)", p50Dur, maxDur, asgardLockHoldLimit)
	}
}

// TestAsgardScale_FitHoldShortCircuit reproduces the exact syncMock.go fitHoldLocked
// bug: `over := m.heldBytes > m.pooled && ...` stops shedding the moment m.heldBytes
// drops to or below m.pooled, even when m.heldBytes is still multiples over MaxHeldBytes.
func TestAsgardScale_FitHoldShortCircuit(t *testing.T) {
	outCh := make(chan *models.Mock, 1024)
	mapCh := make(chan models.TestMockMapping, 1024)
	doneDrain := make(chan struct{})
	go func() {
		defer close(doneDrain)
		for range outCh {
		}
	}()
	go func() {
		for range mapCh {
		}
	}()
	mgr := openWindowManager(outCh, mapCh)
	mgr.pool = newHoldPool(MaxHeldBytes)
	defer func() {
		mgr.CloseOutChan()
		<-doneDrain
		close(mapCh)
	}()

	// Open 200 windows; pin w[0] transiently with Keep() so ~96 MiB (> 64 MiB limit,
	// < 128 MiB hardCap) accumulates and is published to mgr.pooled.
	winStart := time.Now().Add(-15 * time.Second)
	wins := make([]*Window, 200)
	for i := range wins {
		wins[i] = mgr.OpenWindow(winStart.Add(time.Duration(i)*10*time.Millisecond), nil)
	}
	defer func() {
		for _, w := range wins {
			w.Close()
		}
	}()
	if !wins[0].Keep() {
		t.Fatal("w[0].Keep failed")
	}

	const mockPayload = 64 * 1024 // 64 KiB
	for i := 0; i < 1500; i++ {   // ~96 MiB: over 64 MiB limit, under 128 MiB hardCap
		at := winStart.Add(time.Duration(i) * time.Millisecond)
		mgr.AddMock(makeAsgardMock(at, mockPayload))
	}
	mgr.ResolveRange(winStart, winStart.Add(time.Millisecond), "", false, false)

	mgr.mu.Lock()
	hbBefore := mgr.heldBytes
	pooledBefore := mgr.pooled
	mgr.mu.Unlock()
	t.Logf("after w[0] pinned burst: held_bytes=%.1f MiB pooled=%.1f MiB",
		float64(hbBefore)/(1<<20), float64(pooledBefore)/(1<<20))
	if hbBefore <= MaxHeldBytes || hbBefore != pooledBefore {
		t.Fatalf("precondition failed: heldBytes=%d pooled=%d want equal and > MaxHeldBytes=%d", hbBefore, pooledBefore, MaxHeldBytes)
	}

	// Unpin w[0] directly (marking it unclaimed, without triggering settlePool)
	// while heldBytes == pooled > MaxHeldBytes, then call fitHoldLocked directly.
	// With the broken `m.heldBytes > m.pooled &&` guard, over() is false and
	// fitHoldLocked gives up 0 windows, leaving heldBytes stuck at ~96 MiB.
	mgr.mu.Lock()
	wins[0].kept = false
	var tally dropTally
	gaveUp := mgr.fitHoldLocked(&tally)
	hbAfter := mgr.heldBytes
	openAfter := len(mgr.open)
	mgr.mu.Unlock()
	t.Logf("after direct fitHoldLocked (heldBytes==pooled): gave_up=%d held_bytes=%.1f MiB (limit=64.0 MiB) open_windows=%d",
		len(gaveUp), float64(hbAfter)/(1<<20), openAfter)

	if len(gaveUp) == 0 || hbAfter > MaxHeldBytes {
		t.Errorf("HOLD_STUCK_OVER_BUDGET: fitHoldLocked gave_up=%d held_bytes=%.1f MiB (MaxHeldBytes=%.1f MiB) when heldBytes==pooled",
			len(gaveUp), float64(hbAfter)/(1<<20), float64(MaxHeldBytes)/(1<<20))
	}
}

// TestAsgardScale_HardCapAccountsAllDroppedMocks verifies that when a pinned
// oldest window triggers fitHoldLocked's 2x MaxHeldBytes OOM hard backstop,
// every dropped mock is accounted for explicitly (never silent): OnDrop fires
// for every dropped mock, m.cutLost covers the dropped span, and an IsStartup
// mock inside extraMocks populates m.startupLost[dest].
func TestAsgardScale_HardCapAccountsAllDroppedMocks(t *testing.T) {
	outCh := make(chan *models.Mock, 1024)
	mapCh := make(chan models.TestMockMapping, 1024)
	doneDrain := make(chan struct{})
	go func() {
		defer close(doneDrain)
		for range outCh {
		}
	}()
	go func() {
		for range mapCh {
		}
	}()
	mgr := openWindowManager(outCh, mapCh)
	mgr.pool = newHoldPool(MaxHeldBytes)
	mgr.SetDestinationOf(func(*models.Mock) string { return "pod-hardcap" }, func() string { return "pod-hardcap" })

	var onDropCount atomic.Int64
	mgr.OnDrop(func(*models.Mock) {
		onDropCount.Add(1)
	})
	defer func() {
		mgr.CloseOutChan()
		<-doneDrain
		close(mapCh)
	}()

	winStart := time.Now().Add(-20 * time.Second)

	// Advance pod-hardcap past StartupMockTestCaseWindow so subsequent mocks
	// are per-test mocks held in m.held rather than startup mocks sent directly.
	boot := winStart.Add(-5 * time.Second)
	for i := 0; i < models.StartupMockTestCaseWindow+1; i++ {
		ts := boot.Add(time.Duration(i) * time.Millisecond)
		mgr.ResolveKeptForDestIfOpen(nil, ts, ts.Add(time.Millisecond), fmt.Sprintf("boot-%d", i), false, "pod-hardcap")
	}

	w0 := mgr.OpenWindow(winStart, nil)
	defer w0.Close()
	if !w0.Keep() {
		t.Fatal("w0.Keep failed")
	}

	// Send one test case for pod-hardcap BEFORE mock #10's timestamp so
	// pod-hardcap has a firstTC (making servedToAnyTest false for mock #10)
	// and mock #10 exercises the extraMocks -> recordStartupLost branch.
	SendTestCaseOf([]*SyncMockManager{mgr}, "pod-hardcap", "tc-1", winStart, winStart.Add(2*time.Millisecond), nil)

	// Phase 1: push 1,500 mocks @ 64 KiB = ~96 MiB (< 128 MiB hardCap) into m.held.
	const phase1Mocks = 1500
	const totalMocks = 2400
	const payloadSz = 64 * 1024
	var startupMock *models.Mock
	for i := 0; i < phase1Mocks; i++ {
		at := winStart.Add(time.Duration(i+2) * time.Millisecond)
		mk := makeAsgardMock(at, payloadSz)
		if i == 10 {
			startupMock = mk
		}
		mgr.AddMock(mk)
	}
	mgr.ResolveRange(winStart, winStart.Add(time.Millisecond), "", false, false)

	// Mark mock #10 as IsStartup once in m.held so it lands in hardCap's extraMocks.
	mgr.mu.Lock()
	heldPhase1 := mgr.held.len()
	startupMock.TestModeInfo.IsStartup = true
	mgr.mu.Unlock()
	if heldPhase1 != phase1Mocks {
		t.Fatalf("expected all %d phase1 mocks to be held in m.held, got %d", phase1Mocks, heldPhase1)
	}

	// Phase 2: push 900 more mocks (~150 MiB total > 2 * 64 MiB hardCap) and resolve
	// to trigger fitHoldLocked's hardCap -> heldCut -> settleLetGo -> cutDroppedItems.
	for i := phase1Mocks; i < totalMocks; i++ {
		at := winStart.Add(time.Duration(i+2) * time.Millisecond)
		mgr.AddMock(makeAsgardMock(at, payloadSz))
	}
	mgr.ResolveRange(winStart, winStart.Add(time.Millisecond), "", false, false)

	mgr.mu.Lock()
	hb := mgr.heldBytes
	heldRemaining := mgr.held.len()
	mgr.mu.Unlock()
	if hb > MaxHeldBytes {
		t.Fatalf("hardCap failed to bound heldBytes: got %.1f MiB > %.1f MiB", float64(hb)/(1<<20), float64(MaxHeldBytes)/(1<<20))
	}
	droppedExpected := int64(totalMocks - heldRemaining)
	if droppedExpected <= 0 || heldRemaining == 0 {
		t.Fatalf("unexpected heldRemaining=%d droppedExpected=%d of %d after hardCap", heldRemaining, droppedExpected, totalMocks)
	}
	if got := onDropCount.Load(); got != droppedExpected {
		t.Fatalf("OnDrop fired %d times, want exact %d (hardCap dropped mocks silently!)", got, droppedExpected)
	}

	// Verify m.cutLost covers the dropped prefix span (kills silent-drop mutant M5).
	if ok, _ := mgr.cutLost.Overlaps(winStart.Add(5*time.Millisecond), winStart.Add(20*time.Millisecond)); !ok {
		t.Fatal("m.cutLost does not cover the hardCap-dropped span (expected coalesced cutLost span)")
	}

	// Verify IsStartup mock #10 inside extraMocks recorded pod-hardcap in m.startupLost (NIT-4).
	mgr.sharedLossMu.Lock()
	_, hasStartupLost := mgr.startupLost["pod-hardcap"]
	mgr.sharedLossMu.Unlock()
	if !hasStartupLost {
		t.Fatal("m.startupLost[pod-hardcap] missing for IsStartup mock inside hardCap extraMocks")
	}
}

// TestAsgardScale_ConcurrentResolveLag simulates the asgard-20261214 concurrent
// ingress + egress traffic shape directly against SyncMockManager:
//   - 60 req/s inbound (p50=135ms), 15% kept / 85% dup
//   - 600 mocks/s outbound at 24 KiB each (~14.4 MB/s) with 50..500ms parser jitter
//   - measures resolve lag (resolve_done - wire_end), mu_held, held_bytes, RSS.
func TestAsgardScale_ConcurrentResolveLag(t *testing.T) {
	outCh := make(chan *models.Mock, 4096)
	mapCh := make(chan models.TestMockMapping, 4096)
	var outDelivered atomic.Int64
	doneDrain := make(chan struct{})
	go func() {
		defer close(doneDrain)
		for range outCh {
			outDelivered.Add(1)
		}
	}()
	go func() {
		for range mapCh {
		}
	}()
	mgr := openWindowManager(outCh, mapCh)
	mgr.pool = newHoldPool(MaxHeldBytes)
	defer func() {
		mgr.CloseOutChan()
		<-doneDrain
		close(mapCh)
	}()

	// Pre-warm with a 10s backlog of open windows + held mocks (matching asgard 6txvw at t=30s)
	// and measure steady-state resolve latency under concurrent AddMock + ResolveKept/ResolveRange.
	const (
		preOpen    = 2000
		preHeld    = 20000 // ~480 MiB if cap bypassed
		payloadSz  = 24 * 1024
		workers    = 16
		itersPerW  = 40
	)
	base := time.Now().Add(-15 * time.Second)
	wins := make([]*Window, preOpen)
	for i := range wins {
		wins[i] = mgr.OpenWindow(base.Add(time.Duration(i)*2*time.Millisecond), nil)
	}
	defer func() {
		for _, w := range wins {
			w.Close()
		}
	}()
	// Pin wins[0] via Keep() to simulate contention between Keep() and ResolveKept()
	_ = wins[0].Keep()

	rng := rand.New(rand.NewSource(99))
	for i := 0; i < preHeld; i++ {
		at := base.Add(time.Duration(rng.Intn(4000)) * time.Millisecond)
		mgr.AddMock(makeAsgardMock(at, payloadSz))
	}
	mgr.ResolveRange(base, base.Add(time.Millisecond), "", false, false)

	var lagMu sync.Mutex
	var lags []time.Duration
	var wg sync.WaitGroup
	stopEgress := make(chan struct{})
	// Egress mock producers: ~600 mocks/sec
	wg.Add(1)
	go func() {
		defer wg.Done()
		lrng := rand.New(rand.NewSource(7))
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stopEgress:
				return
			case <-tick.C:
				for k := 0; k < 6; k++ {
					at := base.Add(time.Duration(lrng.Intn(4000)) * time.Millisecond)
					mgr.AddMock(makeAsgardMock(at, payloadSz))
				}
			}
		}
	}()

	var reqWG sync.WaitGroup
	for w := 0; w < workers; w++ {
		reqWG.Add(1)
		go func(id int) {
			defer reqWG.Done()
			for j := 0; j < itersPerW; j++ {
				wireEnd := time.Now()
				s := base.Add(time.Duration((id*itersPerW+j)%3500) * time.Millisecond)
				if j%5 == 0 {
					mgr.ResolveRange(s, s.Add(20*time.Millisecond), fmt.Sprintf("t-%d-%d", id, j), true, true)
				} else {
					mgr.ResolveRange(s, s.Add(5*time.Millisecond), "", false, false)
				}
				d := time.Since(wireEnd)
				lagMu.Lock()
				lags = append(lags, d)
				lagMu.Unlock()
			}
		}(w)
	}
	reqWG.Wait()
	close(stopEgress)
	wg.Wait()

	sort.Slice(lags, func(i, j int) bool { return lags[i] < lags[j] })
	p50 := lags[len(lags)/2]
	p95 := lags[int(float64(len(lags))*0.95)]
	maxL := lags[len(lags)-1]

	mgr.mu.Lock()
	hb := mgr.heldBytes
	hc := mgr.held.len()
	mgr.mu.Unlock()

	t.Logf("CONCURRENT_SUMMARY: n=%d lag_p50=%v lag_p95=%v lag_max=%v held=%d (%.1f MiB) delivered=%d",
		len(lags), p50, p95, maxL, hc, float64(hb)/(1<<20), outDelivered.Load())

	if p95 > 50*time.Millisecond {
		t.Errorf("CONCURRENT_LAG_TOO_HIGH: resolve lag p95=%v (max=%v) > 50ms", p95, maxL)
	}
	if hb > MaxHeldBytes+40<<20 {
		t.Errorf("CONCURRENT_HOLD_OVER_BUDGET: held_bytes=%.1f MiB > limit", float64(hb)/(1<<20))
	}
}

// TestAsgardScale_Rgns5_128kHeld reproduces the exact Flipkart rgns5 L7839
// measurement: 128,000 held mocks (~3.1 GiB) + 2,224 buffered mocks entering
// m.held in a single ResolveRange -> O(B * H) copy() holds m.mu for hundreds
// of ms to >1s.
func TestAsgardScale_Rgns5_128kHeld(t *testing.T) {
	outCh := make(chan *models.Mock, 4096)
	mapCh := make(chan models.TestMockMapping, 4096)
	doneDrain := make(chan struct{})
	go func() {
		defer close(doneDrain)
		for range outCh {
		}
	}()
	go func() {
		for range mapCh {
		}
	}()
	mgr := openWindowManager(outCh, mapCh)
	mgr.pool = newHoldPool(MaxHeldBytes)
	defer func() {
		mgr.CloseOutChan()
		<-doneDrain
		close(mapCh)
	}()

	winStart := time.Now().Add(-20 * time.Second)
	wins := make([]*Window, 7000)
	for i := range wins {
		wins[i] = mgr.OpenWindow(winStart.Add(time.Duration(i)*time.Millisecond), nil)
	}
	defer func() {
		for _, w := range wins {
			w.Close()
		}
	}()
	if !wins[0].Keep() {
		t.Fatal("w[0].Keep failed")
	}

	// Build up 128,000 held mocks (exact rgns5 L7839 held_total=128,392, held_bytes=3.24 GB).
	rng := rand.New(rand.NewSource(7839))
	const (
		targetHeld = 128000
		chunk      = 16000
	)
	for added := 0; added < targetHeld; added += chunk {
		for i := 0; i < chunk; i++ {
			at := winStart.Add(10*time.Millisecond + time.Duration(rng.Intn(12000))*time.Millisecond)
			mgr.AddMock(makeAsgardMock(at, 24*1024))
		}
		dup := winStart.Add(time.Millisecond)
		mgr.ResolveRange(dup, dup.Add(time.Millisecond), "", false, false)
	}

	// Now measure 3 exact rgns5 L7839 resolves (2,224 buffered mocks each) and
	// take the median so a single CFS quota slice never flakes while O(B*H) fails hard.
	var batchDurs [3]time.Duration
	for r := 0; r < 3; r++ {
		for i := 0; i < 2224; i++ {
			at := winStart.Add(10*time.Millisecond + time.Duration(rng.Intn(12000))*time.Millisecond)
			mgr.AddMock(makeAsgardMock(at, 24*1024))
		}
		t0 := time.Now()
		mgr.ResolveRange(winStart.Add(time.Duration(2+r)*time.Millisecond), winStart.Add(time.Duration(3+r)*time.Millisecond), "", false, false)
		batchDurs[r] = time.Since(t0)
	}
	sort.Slice(batchDurs[:], func(i, j int) bool { return batchDurs[i] < batchDurs[j] })
	l7839Dur := batchDurs[1]

	// And measure ONE kept take out of 130,000 held mocks (like L3232/L4598).
	t1 := time.Now()
	mgr.ResolveRange(winStart.Add(5*time.Second), winStart.Add(5050*time.Millisecond), "test-rgns5", true, true)
	takeDur := time.Since(t1)

	mgr.mu.Lock()
	hb := mgr.heldBytes
	hc := mgr.held.len()
	mgr.mu.Unlock()

	t.Logf("RGNS5_L7839_REPRO: held_count=%d held_bytes=%.1f MiB (limit=64.0 MiB) open_windows=%d batch2224_mu_held=%v kept_take_mu_held=%v",
		hc, float64(hb)/(1<<20), mgr.OpenWindows(), l7839Dur, takeDur)

	if hb > 2*MaxHeldBytes {
		t.Errorf("RGNS5_HOLD_BYPASSED: held_bytes=%.1f MiB vs 2x hard ceiling %.1f MiB", float64(hb)/(1<<20), float64(2*MaxHeldBytes)/(1<<20))
	}
	if l7839Dur > asgardLockHoldLimit {
		t.Errorf("RGNS5_L7839_LOCK_HOLD: batch2224_mu_held=%v > %v", l7839Dur, asgardLockHoldLimit)
	}
}
