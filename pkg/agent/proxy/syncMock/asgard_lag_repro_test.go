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
		batches     = 10
		batchSize   = 1500
		mockPayload = 24 * 1024
		staleAge    = 12 * time.Second // past 7s StaleHorizon so mocks move to m.held
	)
	rng := rand.New(rand.NewSource(42))
	var resolveDurs []time.Duration
	var resolveOps []uint64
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
		mgr.mu.Lock()
		opsBefore := mgr.held.workOps()
		mgr.mu.Unlock()
		t0 := time.Now()
		mgr.ResolveRange(dupStart, dupStart.Add(2*time.Millisecond), "", false, false)
		dur := time.Since(t0)
		resolveDurs = append(resolveDurs, dur)

		mgr.mu.Lock()
		hb := mgr.heldBytes
		hc := mgr.held.len()
		opsDelta := mgr.held.workOps() - opsBefore
		mgr.mu.Unlock()
		resolveOps = append(resolveOps, opsDelta)
		if hb > peakHeldBytes {
			peakHeldBytes = hb
		}
		if hc > peakHeldCount {
			peakHeldCount = hc
		}
		t.Logf("batch=%d resolve_dur=%v tree_ops=%d held_count=%d held_bytes=%.1f MiB (limit=%.1f MiB) open_windows=%d",
			b+1, dur, opsDelta, hc, float64(hb)/(1<<20), float64(MaxHeldBytes)/(1<<20), mgr.OpenWindows())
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

	var maxBatchOps uint64
	for _, op := range resolveOps {
		if op > maxBatchOps {
			maxBatchOps = op
		}
	}

	t.Logf("SUMMARY: resolve_p50=%v resolve_max=%v max_batch_tree_ops=%d take_kept=%v peak_held=%d mocks (%.1f MiB vs 64 MiB limit) heap_inuse=%.1f MiB",
		p50Dur, maxDur, maxBatchOps, takeDur, peakHeldCount, float64(peakHeldBytes)/(1<<20), float64(ms.HeapInuse)/(1<<20))

	// Target invariants (RED before fix, GREEN after fix):
	// 1) Even if a legacy caller called Keep() before entering ResolveKept and
	//    stalled, the hard OOM backstop keeps held_bytes strictly <= 2*MaxHeldBytes
	//    (never 3.61 GB OOM) with explicit cutDropped loss accounting.
	const maxAllowedBytes = 2 * MaxHeldBytes
	if peakHeldBytes > maxAllowedBytes {
		t.Errorf("HOLD_BUDGET_BYPASSED: peak held_bytes=%.1f MiB exceeded hard ceiling %.1f MiB",
			float64(peakHeldBytes)/(1<<20), float64(maxAllowedBytes)/(1<<20))
	}
	// 2) Held-tree work per batch stays O(B * log H) with small bounded leaves
	//    rather than O(B * H) flat-slice shifts, AND whole-resolve lock hold
	//    stays within asgardLockHoldLimit (25ms in !race builds) so uncounted
	//    work under m.mu (mockSize, buffer scan, holdLocked) cannot regress.
	const maxAllowedBatchOps = uint64(batchSize) * 256
	if maxBatchOps > maxAllowedBatchOps {
		t.Errorf("LOCK_HOLD_EXPLOSION: max batch tree ops=%d exceeded %d ceiling (O(B*H) slice copy under m.mu)", maxBatchOps, maxAllowedBatchOps)
	}
	if p50Dur > asgardLockHoldLimit {
		t.Errorf("LOCK_HOLD_EXPLOSION: resolve p50=%v exceeded %v ceiling (excessive work under m.mu)", p50Dur, asgardLockHoldLimit)
	}
	func() {
		mgr.mu.Lock()
		defer mgr.mu.Unlock()
		verifyHeldTreeInvariants(t, &mgr.held)
	}()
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
		preOpen   = 2000
		preHeld   = 20000 // ~480 MiB if cap bypassed
		payloadSz = 24 * 1024
		workers   = 16
		itersPerW = 40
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
	var egressAdded atomic.Uint64
	var wg sync.WaitGroup
	stopEgress := make(chan struct{})
	mgr.mu.Lock()
	opsBefore := mgr.held.workOps()
	heldMin := base
	if mgr.held.root != nil {
		heldMin = mgr.held.root.minAt
	}
	mgr.mu.Unlock()
	heldSpanMs := int(base.Add(4000*time.Millisecond).Sub(heldMin) / time.Millisecond)
	if heldSpanMs < 50 {
		heldSpanMs = 50
	}
	// Egress mock producers: ~600 mocks/sec (emit an initial burst immediately
	// so concurrent resolves always race with live egress even on fast CPUs).
	wg.Add(1)
	go func() {
		defer wg.Done()
		lrng := rand.New(rand.NewSource(7))
		emitBurst := func() {
			for k := 0; k < 6; k++ {
				at := base.Add(time.Duration(lrng.Intn(4000)) * time.Millisecond)
				mgr.AddMock(makeAsgardMock(at, payloadSz))
				egressAdded.Add(1)
			}
		}
		emitBurst()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stopEgress:
				return
			case <-tick.C:
				emitBurst()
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
				s := heldMin.Add(time.Duration((id*itersPerW+j)%heldSpanMs) * time.Millisecond)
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

	var hb int64
	var hc int
	var opsDelta uint64
	func() {
		mgr.mu.Lock()
		defer mgr.mu.Unlock()
		hb = mgr.heldBytes
		hc = mgr.held.len()
		opsDelta = mgr.held.workOps() - opsBefore
		verifyHeldTreeInvariants(t, &mgr.held)
	}()

	events := uint64(len(lags)) + egressAdded.Load()
	maxConcurrentOps := events * 256
	t.Logf("CONCURRENT_SUMMARY: n=%d egress=%d tree_ops=%d (limit=%d) lag_p50=%v lag_p95=%v lag_max=%v held=%d (%.1f MiB) delivered=%d",
		len(lags), egressAdded.Load(), opsDelta, maxConcurrentOps, p50, p95, maxL, hc, float64(hb)/(1<<20), outDelivered.Load())

	if opsDelta == 0 {
		t.Errorf("CONCURRENT_TREE_OPS_ZERO: concurrent resolves exercised 0 heldTree ops (n=%d egress=%d)", len(lags), egressAdded.Load())
	}
	if opsDelta > maxConcurrentOps {
		t.Errorf("CONCURRENT_TREE_OPS_TOO_HIGH: tree_ops=%d > %d (n=%d egress=%d)", opsDelta, maxConcurrentOps, len(lags), egressAdded.Load())
	}
	if p95 > asgardConcurrentLagLimit {
		t.Errorf("CONCURRENT_LAG_TOO_HIGH: p95=%v > %v", p95, asgardConcurrentLagLimit)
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

	// Measure 3 exact rgns5 L7839 resolves (2,224 buffered mocks each).
	// Assert BOTH bounded heldTree algorithmic work (node visits + element
	// shifts) and whole-lock-hold latency (strict 25ms in !race, generous
	// backstop under -race) so tree and non-tree regressions under m.mu fail.
	const batchCount = 2224
	var batchDurs [3]time.Duration
	var batchOps [3]uint64
	for r := 0; r < 3; r++ {
		for i := 0; i < batchCount; i++ {
			at := winStart.Add(10*time.Millisecond + time.Duration(rng.Intn(12000))*time.Millisecond)
			mgr.AddMock(makeAsgardMock(at, 24*1024))
		}
		mgr.mu.Lock()
		opsBefore := mgr.held.workOps()
		mgr.mu.Unlock()
		t0 := time.Now()
		mgr.ResolveRange(winStart.Add(time.Duration(2+r)*time.Millisecond), winStart.Add(time.Duration(3+r)*time.Millisecond), "", false, false)
		batchDurs[r] = time.Since(t0)
		mgr.mu.Lock()
		batchOps[r] = mgr.held.workOps() - opsBefore
		mgr.mu.Unlock()
	}
	sort.Slice(batchDurs[:], func(i, j int) bool { return batchDurs[i] < batchDurs[j] })
	l7839Dur := batchDurs[1]
	var maxBatchOps uint64
	for _, op := range batchOps {
		if op > maxBatchOps {
			maxBatchOps = op
		}
	}

	// And measure ONE kept take out of held mocks (like L3232/L4598).
	mgr.mu.Lock()
	takeOpsBefore := mgr.held.workOps()
	mgr.mu.Unlock()
	t1 := time.Now()
	mgr.ResolveRange(winStart.Add(5*time.Second), winStart.Add(5050*time.Millisecond), "test-rgns5", true, true)
	takeDur := time.Since(t1)

	var hb int64
	var hc int
	var takeOps uint64
	func() {
		mgr.mu.Lock()
		defer mgr.mu.Unlock()
		hb = mgr.heldBytes
		hc = mgr.held.len()
		takeOps = mgr.held.workOps() - takeOpsBefore
		verifyHeldTreeInvariants(t, &mgr.held)
	}()

	t.Logf("RGNS5_L7839_REPRO: held_count=%d held_bytes=%.1f MiB (limit=64.0 MiB) open_windows=%d batch2224_mu_held=%v batch2224_tree_ops=%v kept_take_mu_held=%v kept_take_tree_ops=%d",
		hc, float64(hb)/(1<<20), mgr.OpenWindows(), l7839Dur, batchOps, takeDur, takeOps)

	if hb > 2*MaxHeldBytes {
		t.Errorf("RGNS5_HOLD_BYPASSED: held_bytes=%.1f MiB vs 2x hard ceiling %.1f MiB", float64(hb)/(1<<20), float64(2*MaxHeldBytes)/(1<<20))
	}
	const maxBatchOpsLimit = uint64(batchCount) * 256
	if maxBatchOps > maxBatchOpsLimit {
		t.Errorf("RGNS5_L7839_TREE_OPS: max batch2224_tree_ops=%d > %d (expected O(B * log H) bounded leaf work)", maxBatchOps, maxBatchOpsLimit)
	}
	const maxTakeOpsLimit = 512
	if takeOps > maxTakeOpsLimit {
		t.Errorf("RGNS5_L7839_TAKE_OPS: kept_take_tree_ops=%d > %d (expected O(log H + K))", takeOps, maxTakeOpsLimit)
	}
	if l7839Dur > asgardLockHoldLimit {
		t.Errorf("RGNS5_L7839_LOCK_HOLD: batch2224_mu_held=%v > %v (expected O(B * log H) under m.mu)", l7839Dur, asgardLockHoldLimit)
	}
}

// TestAsgardScale_MultiManagerPoolHardCap verifies that fitHoldLocked's 2x
// hard OOM backstop caps total held bytes across ALL managers sharing one pool,
// not K * 2 * pool.limit when K managers each have a pinned oldest window.
func TestAsgardScale_MultiManagerPoolHardCap(t *testing.T) {
	const (
		numMgrs   = 8
		poolLimit = 1 << 20 // 1 MiB pool -> 2 MiB process-wide hard ceiling
		payloadSz = 24 * 1024
	)
	pool := newHoldPool(poolLimit)
	mgrs := make([]*SyncMockManager, numMgrs)
	outs := make([]chan *models.Mock, numMgrs)
	maps := make([]chan models.TestMockMapping, numMgrs)
	var dropTotal atomic.Int64
	var drainWG sync.WaitGroup
	base := time.Now().Add(-20 * time.Second)
	for i := range mgrs {
		outs[i] = make(chan *models.Mock, 1024)
		maps[i] = make(chan models.TestMockMapping, 1024)
		drainWG.Add(1)
		go func(ch chan *models.Mock) {
			defer drainWG.Done()
			for range ch {
			}
		}(outs[i])
		go func(ch chan models.TestMockMapping) {
			for range ch {
			}
		}(maps[i])
		m := openWindowManager(outs[i], maps[i])
		m.pool = pool
		m.OnDrop(func(*models.Mock) { dropTotal.Add(1) })
		// Advance past startup mock window so per-test mocks are held.
		for j := 0; j < models.StartupMockTestCaseWindow+1; j++ {
			ts := base.Add(-5*time.Second + time.Duration(j)*time.Millisecond)
			m.ResolveRange(ts, ts.Add(time.Millisecond), fmt.Sprintf("boot-%d-%d", i, j), true, false)
		}
		w := m.OpenWindow(base, nil)
		if !w.Keep() {
			t.Fatalf("mgr %d: Keep failed", i)
		}
		defer w.Close()
		mgrs[i] = m
	}
	defer func() {
		for i, m := range mgrs {
			m.CloseOutChan()
			close(maps[i])
		}
		drainWG.Wait()
	}()

	var peakPool int64
	for round := 0; round < 30; round++ {
		for i, m := range mgrs {
			for k := 0; k < 20; k++ {
				at := base.Add(time.Duration(round*100+k) * time.Millisecond)
				m.AddMock(makeAsgardMock(at, payloadSz))
			}
			m.ResolveRange(base.Add(-time.Second), base.Add(-999*time.Millisecond), "", false, false)
			var sum int64
			for _, om := range mgrs {
				om.mu.Lock()
				sum += om.heldBytes
				om.mu.Unlock()
			}
			if sum > peakPool {
				peakPool = sum
			}
			_ = i
		}
	}

	var endPool int64
	for _, m := range mgrs {
		m.mu.Lock()
		endPool += m.heldBytes
		m.mu.Unlock()
	}
	t.Logf("MULTI_MGR_HARDCAP: mgrs=%d limit=%d KiB peak_pool=%d KiB end_pool=%d KiB drops=%d",
		numMgrs, poolLimit>>10, peakPool>>10, endPool>>10, dropTotal.Load())
	// Single-batch overshoot margin: at most 2*poolLimit + 1 batch (~512 KiB).
	if peakPool > 2*poolLimit+512<<10 {
		t.Fatalf("process-wide pool hard cap exceeded: peak=%d KiB > 2*limit (%d KiB)", peakPool>>10, (2*poolLimit)>>10)
	}
	if endPool > 2*poolLimit {
		t.Fatalf("end pool held bytes exceeded 2*limit: end=%d KiB > %d KiB", endPool>>10, (2*poolLimit)>>10)
	}
	if dropTotal.Load() == 0 {
		t.Fatalf("expected OnDrop to fire for hard-cap cuts, got 0")
	}
}

// TestAsgardScale_CrossManagerResolveDoesNotPinAcrossLockWait verifies that
// resolving a window opened on m1 against a different manager m2 does not pin
// w.kept on m1 while blocked waiting for m2.mu: m1 stays free to give up w at
// its normal 1x pool limit.
func TestAsgardScale_CrossManagerResolveDoesNotPinAcrossLockWait(t *testing.T) {
	const poolLimit = 256 << 10 // 256 KiB
	out1 := make(chan *models.Mock, 1024)
	out2 := make(chan *models.Mock, 1024)
	map1 := make(chan models.TestMockMapping, 1024)
	map2 := make(chan models.TestMockMapping, 1024)
	var drainWG sync.WaitGroup
	for _, ch := range []chan *models.Mock{out1, out2} {
		drainWG.Add(1)
		go func(c chan *models.Mock) {
			defer drainWG.Done()
			for range c {
			}
		}(ch)
	}
	go func() {
		for range map1 {
		}
	}()
	go func() {
		for range map2 {
		}
	}()

	m1 := openWindowManager(out1, map1)
	m2 := openWindowManager(out2, map2)
	m1.pool = newHoldPool(poolLimit)
	m2.pool = newHoldPool(poolLimit)
	defer func() {
		m1.CloseOutChan()
		m2.CloseOutChan()
		close(map1)
		close(map2)
		drainWG.Wait()
	}()

	base := time.Now().Add(-20 * time.Second)
	for j := 0; j < models.StartupMockTestCaseWindow+1; j++ {
		ts := base.Add(-5*time.Second + time.Duration(j)*time.Millisecond)
		m1.ResolveRange(ts, ts.Add(time.Millisecond), fmt.Sprintf("boot1-%d", j), true, false)
		m2.ResolveRange(ts, ts.Add(time.Millisecond), fmt.Sprintf("boot2-%d", j), true, false)
	}

	w1 := m1.OpenWindow(base, nil)
	defer w1.Close()

	// Block m2.mu, then launch a cross-manager ResolveKeptIfOpen(w1, ...) on m2.
	m2.mu.Lock()
	resCh := make(chan bool, 1)
	go func() {
		resCh <- m2.ResolveKeptIfOpen(w1, base, base.Add(time.Second), "cross-tc", false)
	}()
	// Give the goroutine time to block on m2.mu.Lock().
	time.Sleep(25 * time.Millisecond)

	// Flood m1 past its 1x poolLimit: because w1 is NOT pinned while waiting on
	// m2.mu, m1 must give up w1 normally at 1x limit without climbing to 2x.
	var peakM1 int64
	for i := 0; i < 60; i++ {
		m1.AddMock(makeAsgardMock(base.Add(time.Duration(i)*time.Millisecond), 24*1024))
		m1.ResolveRange(base.Add(-time.Second), base.Add(-999*time.Millisecond), "", false, false)
		m1.mu.Lock()
		if m1.heldBytes > peakM1 {
			peakM1 = m1.heldBytes
		}
		m1.mu.Unlock()
	}

	if !w1.LeftOut() {
		m2.mu.Unlock()
		<-resCh
		t.Fatalf("w1 was pinned across m2.mu wait (peakM1=%d KiB, expected give-up at 1x limit=%d KiB)", peakM1>>10, poolLimit>>10)
	}
	m2.mu.Unlock()
	if kept := <-resCh; kept {
		t.Fatalf("ResolveKeptIfOpen returned true for a window already given up during m2.mu wait")
	}
	if peakM1 > poolLimit+64<<10 {
		t.Fatalf("m1 held bytes climbed above 1x limit while w1 waited on m2.mu: peak=%d KiB > %d KiB", peakM1>>10, poolLimit>>10)
	}
}

// TestAsgardScale_HardCapDoesNotOverRevokeUnrelatedTestCase is a red-first
// regression test for F1: when fitHoldLocked's 2x hard cap drops oldest held
// mocks, each dropped mock goes through the single per-mock heldCut -> cutDropped
// path rather than a coalesced [oldest, newest] span. A complete earlier test
// case K1 and a later test case K3 whose windows contain NO dropped mock must
// NOT be revoked or left out, while K2 (whose window holds a dropped mock) IS
// left out.
func TestAsgardScale_HardCapDoesNotOverRevokeUnrelatedTestCase(t *testing.T) {
	const poolLimit = 256 << 10 // 256 KiB -> hard cap 512 KiB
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
	mgr.pool = newHoldPool(poolLimit)
	mgr.SetRevokeCapable(true)
	defer func() {
		mgr.CloseOutChan()
		<-doneDrain
		close(mapCh)
	}()

	base := time.Now().Add(-30 * time.Second)
	for j := 0; j < models.StartupMockTestCaseWindow+1; j++ {
		ts := base.Add(-5*time.Second + time.Duration(j)*time.Millisecond)
		mgr.ResolveRange(ts, ts.Add(time.Millisecond), fmt.Sprintf("boot-%d", j), true, false)
	}

	// Pin oldest window to trigger hard cap.
	pin := mgr.OpenWindow(base, nil)
	if !pin.Keep() {
		t.Fatal("pin.Keep failed")
	}
	defer pin.Close()

	// K1: complete earlier test case resolved and sent over [base+500ms, base+510ms].
	// No dropped mock will fall inside [base+500ms, base+510ms].
	k1Start, k1End := base.Add(500*time.Millisecond), base.Add(510*time.Millisecond)
	mgr.AddMock(makeAsgardMock(k1Start.Add(2*time.Millisecond), 1024))
	mgr.ResolveRange(k1Start, k1End, "k1", true, true)
	if !mgr.SendingTestCase("k1", k1Start, k1End) {
		t.Fatal("k1 was not sent")
	}

	// Flood 60 stale per-test mocks (24 KiB each = ~1.4 MiB > 512 KiB hard cap)
	// strictly outside K1 [500ms..510ms] and K3 [700ms..710ms].
	var droppedAt time.Time
	for i := 0; i < 60; i++ {
		at := base.Add(time.Duration(i*20) * time.Millisecond)
		if !at.Before(k1Start) && !at.After(k1End) {
			at = k1Start.Add(-5 * time.Millisecond)
		}
		k3Start, k3End := base.Add(700*time.Millisecond), base.Add(710*time.Millisecond)
		if !at.Before(k3Start) && !at.After(k3End) {
			at = k3Start.Add(-5 * time.Millisecond)
		}
		if i == 2 {
			droppedAt = at
		}
		mgr.AddMock(makeAsgardMock(at, 24*1024))
	}
	mgr.ResolveRange(base.Add(-2*time.Second), base.Add(-1999*time.Millisecond), "", false, false)

	// K1 must NOT be revoked (no dropped mock fell in its window).
	if mgr.WasMockDroppedForTC("k1") {
		t.Fatal("F1 regression: complete test case k1 (no dropped mock in its window) was over-revoked by hard-cap drop")
	}

	// K3: later test case inside [base, base+1200ms] whose window [700ms..710ms]
	// holds NO dropped mock must NOT be left out.
	k3Start, k3End := base.Add(700*time.Millisecond), base.Add(710*time.Millisecond)
	if !mgr.SendingTestCase("k3", k3Start, k3End) {
		t.Fatal("F1 regression: test case k3 (no dropped mock in its window) was over-left-out by hard-cap drop")
	}

	// K2: test case whose window DOES hold a dropped mock MUST be left out.
	if mgr.SendingTestCase("k2", droppedAt.Add(-time.Millisecond), droppedAt.Add(time.Millisecond)) {
		t.Fatal("test case k2 covering a dropped mock was NOT left out")
	}
}
