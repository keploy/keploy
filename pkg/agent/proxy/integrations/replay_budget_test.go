package integrations

import (
	"context"
	"errors"
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestReplayBudgetSmallBypassAndBoundaries(t *testing.T) {
	const limit = int64(1 << 20) // 1 MiB -> smallBypass = 64 KiB
	b := NewReplayBudget(limit, 4<<20)
	if got := b.SmallBypassBytes(); got != DefaultReplaySmallBypassBytes {
		t.Fatalf("SmallBypassBytes = %d, want %d", got, DefaultReplaySmallBypassBytes)
	}
	if got := b.SpillThresholdBytes(); got != 4<<20 {
		t.Fatalf("SpillThresholdBytes = %d, want %d", got, int64(4<<20))
	}

	// Fill the entire budget so any non-bypass acquire must wait.
	holder, err := b.Acquire(context.Background(), limit)
	if err != nil {
		t.Fatalf("Acquire(limit): %v", err)
	}
	defer holder.Release()
	if got := b.InUseBytes(); got != limit {
		t.Fatalf("InUseBytes = %d, want %d", got, limit)
	}

	// Just at smallBypass (64 KiB): bypasses without blocking.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	lAt, err := b.Acquire(ctx, b.SmallBypassBytes())
	if err != nil {
		t.Fatalf("Acquire(smallBypass) blocked unexpectedly: %v", err)
	}
	if lAt.Held() != 0 {
		t.Fatalf("Acquire(smallBypass).Held = %d, want 0", lAt.Held())
	}
	lAt.Release()

	// One byte above smallBypass (64 KiB + 1): must wait on the semaphore.
	if _, err := b.Acquire(ctx, b.SmallBypassBytes()+1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Acquire(smallBypass+1) err = %v, want context.DeadlineExceeded", err)
	}
}

func TestReplayBudgetConcurrencyBoundAndFIFO(t *testing.T) {
	const (
		limit = int64(4 << 20) // 4 MiB
		reqSz = int64(2 << 20) // 2 MiB -> at most 2 concurrent
		n     = 16
	)
	b := NewReplayBudget(limit, 4<<20)

	var (
		active    atomic.Int64
		maxActive atomic.Int64
		peakInUse atomic.Int64
		wg        sync.WaitGroup
	)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l, err := b.Acquire(context.Background(), reqSz)
			if err != nil {
				t.Errorf("Acquire failed: %v", err)
				return
			}
			defer l.Release()

			cur := active.Add(1)
			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			inUse := b.InUseBytes()
			for {
				prev := peakInUse.Load()
				if inUse <= prev || peakInUse.CompareAndSwap(prev, inUse) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			active.Add(-1)
		}()
	}
	wg.Wait()

	if got := maxActive.Load(); got > 2 {
		t.Fatalf("max concurrent admitted = %d, want <= 2", got)
	}
	if got := peakInUse.Load(); got > limit {
		t.Fatalf("peak InUseBytes = %d, want <= %d", got, limit)
	}
	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("final InUseBytes = %d, want 0", got)
	}
}

func TestReplayBudgetOversizedRunsAloneWithoutDeadlock(t *testing.T) {
	const limit = int64(4 << 20) // 4 MiB
	b := NewReplayBudget(limit, 4<<20)

	// Start two normal holders filling half the budget each.
	h1, err := b.Acquire(context.Background(), 2<<20)
	if err != nil {
		t.Fatalf("h1 Acquire: %v", err)
	}
	h2, err := b.Acquire(context.Background(), 2<<20)
	if err != nil {
		t.Fatalf("h2 Acquire: %v", err)
	}

	var activeNormal atomic.Int64
	activeNormal.Store(2)

	// An oversized 10 MiB request (> 4 MiB limit) waits until both holders exit
	// and then runs strictly alone.
	oversizedDone := make(chan error, 1)
	oversizedRunning := make(chan struct{})
	oversizedRelease := make(chan struct{})
	go func() {
		l, aErr := b.Acquire(context.Background(), 10<<20)
		if aErr != nil {
			oversizedDone <- aErr
			return
		}
		defer l.Release()
		if activeNormal.Load() != 0 {
			oversizedDone <- errors.New("oversized request ran while normal holders were active")
			return
		}
		if l.Held() != limit {
			oversizedDone <- errors.New("oversized request did not clamp held bytes to limit")
			return
		}
		close(oversizedRunning)
		<-oversizedRelease
		oversizedDone <- nil
	}()

	// Wait until the oversized waiter is deterministically queued as FIFO head
	// before spawning the waiter behind it.
	waitForWaiters := func(want int) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			b.mu.Lock()
			n := len(b.waiters)
			b.mu.Unlock()
			if n == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %d queued waiters (got %d)", want, n)
			}
			time.Sleep(time.Millisecond)
		}
	}
	waitForWaiters(1)

	// Queue another normal request behind the oversized one (FIFO).
	behindAcquired := make(chan struct{})
	behindDone := make(chan struct{})
	go func() {
		defer close(behindDone)
		l, aErr := b.Acquire(context.Background(), 1<<20)
		if aErr != nil {
			t.Errorf("behind Acquire: %v", aErr)
			return
		}
		close(behindAcquired)
		l.Release()
	}()
	waitForWaiters(2)

	// Release the two initial holders.
	activeNormal.Add(-1)
	h1.Release()
	activeNormal.Add(-1)
	h2.Release()

	select {
	case <-oversizedRunning:
	case <-time.After(5 * time.Second):
		t.Fatal("oversized request did not run after holders released")
	}

	// While oversized runs, the queued request behind it must NOT enter.
	select {
	case <-behindAcquired:
		t.Fatal("queued request ran concurrently with oversized request")
	case <-time.After(30 * time.Millisecond):
	}

	close(oversizedRelease)
	if err := <-oversizedDone; err != nil {
		t.Fatalf("oversized request failed: %v", err)
	}
	select {
	case <-behindDone:
	case <-time.After(5 * time.Second):
		t.Fatal("queued request behind oversized did not complete")
	}
	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("final InUseBytes = %d, want 0", got)
	}
}

func TestReplayBudgetContextCancelUnblocksWaiterBehind(t *testing.T) {
	const limit = int64(4 << 20)
	b := NewReplayBudget(limit, 4<<20)

	// Hold 2 MiB; 2 MiB remains free.
	h, err := b.Acquire(context.Background(), 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()

	// Head waiter asks for 3 MiB (cannot fit while h holds 2 MiB).
	cctx, cancel := context.WithCancel(context.Background())
	headErr := make(chan error, 1)
	go func() {
		_, aErr := b.Acquire(cctx, 3<<20)
		headErr <- aErr
	}()

	// Wait until head is queued.
	deadline := time.Now().Add(2 * time.Second)
	for {
		b.mu.Lock()
		n := len(b.waiters)
		b.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("head waiter did not enqueue")
		}
		time.Sleep(time.Millisecond)
	}

	// Tail waiter asks for 1 MiB (fits in remaining 2 MiB, blocked only by FIFO head).
	tailDone := make(chan error, 1)
	go func() {
		l, aErr := b.Acquire(context.Background(), 1<<20)
		if aErr != nil {
			tailDone <- aErr
			return
		}
		l.Release()
		tailDone <- nil
	}()

	// Cancel head waiter: tail must immediately proceed without releasing h.
	cancel()
	if err := <-headErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("head err = %v, want context.Canceled", err)
	}
	select {
	case err := <-tailDone:
		if err != nil {
			t.Fatalf("tail err = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("tail waiter stayed blocked after head waiter was cancelled")
	}
}

func TestReplayBudgetConcurrentSoloUpgradersNoDeadlock(t *testing.T) {
	const (
		limit = int64(4 << 20) // 4 MiB
		n     = 16
	)
	b := NewReplayBudget(limit, 4<<20)

	var (
		soloActive    atomic.Int64
		maxSoloActive atomic.Int64
		wg            sync.WaitGroup
	)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			l, err := b.Acquire(ctx, 1<<20) // 4 concurrent holders fill 4 MiB
			if err != nil {
				t.Errorf("Acquire: %v", err)
				return
			}
			defer l.Release()

			// Every holder attempts to grow by another 4 MiB.
			if !l.TryGrow(4 << 20) {
				if err := l.AcquireSolo(ctx); err != nil {
					t.Errorf("AcquireSolo: %v", err)
					return
				}
				cur := soloActive.Add(1)
				for {
					prev := maxSoloActive.Load()
					if cur <= prev || maxSoloActive.CompareAndSwap(prev, cur) {
						break
					}
				}
				l.GrowSolo(4 << 20)
				time.Sleep(2 * time.Millisecond)
				soloActive.Add(-1)
			}
		}()
	}
	wg.Wait()

	if got := maxSoloActive.Load(); got > 1 {
		t.Fatalf("max concurrent solo upgraders = %d, want <= 1", got)
	}
	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("final InUseBytes = %d, want 0", got)
	}
}

func TestReplayBudgetPanicSafeAndShrink(t *testing.T) {
	b := NewReplayBudget(2<<20, 4<<20)
	func() {
		defer func() { _ = recover() }()
		l, err := b.Acquire(context.Background(), 2<<20)
		if err != nil {
			t.Fatal(err)
		}
		defer l.Release()
		if err := l.AcquireSolo(context.Background()); err != nil {
			t.Fatal(err)
		}
		l.Shrink(512 << 10)
		if got := l.Held(); got != (2<<20)-(512<<10) {
			t.Fatalf("Held after Shrink = %d, want %d", got, (2<<20)-(512<<10))
		}
		l.Shrink(100 << 20) // clamping past held must not go negative
		if got := l.Held(); got != 0 {
			t.Fatalf("Held after over-Shrink = %d, want 0", got)
		}
		panic("simulated handler panic")
	}()

	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("InUseBytes after panic = %d, want 0", got)
	}
	// Solo token must also have been released on panic.
	l2 := b.NewDeferredLease()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := l2.AcquireSolo(ctx); err != nil {
		t.Fatalf("AcquireSolo after panic failed: %v", err)
	}
	l2.Release()
	l2.Release() // idempotent double release
}

func TestReplayBudgetTryPromoteSolo(t *testing.T) {
	b := NewReplayBudget(2<<20, 4<<20)
	l1, err := b.Acquire(context.Background(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer l1.Release()

	// Sole active holder promotes non-blockingly.
	if !l1.TryPromoteSolo() {
		t.Fatal("TryPromoteSolo failed for sole active holder")
	}
	if !l1.SoloHeld() {
		t.Fatal("SoloHeld = false after TryPromoteSolo")
	}
	l1.Release()

	// When two holders are active concurrently, neither can promote via TryPromoteSolo.
	a, err := b.Acquire(context.Background(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Release()
	c, err := b.Acquire(context.Background(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	if a.TryPromoteSolo() || c.TryPromoteSolo() {
		t.Fatal("TryPromoteSolo must return false while another holder is active")
	}
}

func TestReplayBudgetTryPromoteSoloRechecksUnderContention(t *testing.T) {
	const limit = int64(4 << 20)
	b := NewReplayBudget(limit, 4<<20)

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for iter := 0; iter < 50; iter++ {
				l, err := b.Acquire(context.Background(), 1<<20)
				if err != nil {
					t.Errorf("Acquire: %v", err)
					return
				}
				if l.TryPromoteSolo() {
					// Immediately after promotion, soloCh must be held by l.
					if !l.SoloHeld() {
						t.Errorf("TryPromoteSolo returned true but SoloHeld is false")
					}
					l.GrowSolo(1 << 20)
				}
				l.Release()
			}
		}()
	}
	wg.Wait()

	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("final InUseBytes = %d, want 0", got)
	}
	// Verify soloCh was never leaked by acquiring and releasing it cleanly.
	probe := b.NewDeferredLease()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := probe.AcquireSolo(ctx); err != nil {
		t.Fatalf("AcquireSolo after contention failed (soloCh leaked): %v", err)
	}
	probe.Release()
}

func TestReplayBudgetFiftyConcurrentWaitersContentionAndCancellation(t *testing.T) {
	const (
		limit        = int64(4 << 20) // 4 MiB
		totalWaiters = 50
	)
	b := NewReplayBudget(limit, 4<<20)

	// Hold the full 4 MiB budget so all 50 waiters enqueue deterministically.
	initial, err := b.Acquire(context.Background(), limit)
	if err != nil {
		t.Fatalf("initial Acquire: %v", err)
	}

	// Spread 15 cancellable waiters across head, middle, and tail of the FIFO
	// queue while 35 waiters run to completion with varied weights including
	// oversized (> limit) solo payloads.
	cancelIndices := map[int]bool{
		0: true, 1: true, 2: true, 7: true, 12: true,
		18: true, 23: true, 25: true, 29: true, 34: true,
		38: true, 42: true, 45: true, 48: true, 49: true,
	}
	cancels := make([]context.CancelFunc, 0, len(cancelIndices))

	var (
		activeHolders atomic.Int64
		peakInUse     atomic.Int64
		succeeded     atomic.Int64
		canceled      atomic.Int64
		wg            sync.WaitGroup
	)

	// Spawn all 50 waiters concurrently while initial holds the full 4 MiB
	// budget, then wait until all 50 are queued before cancelling or releasing.
	for i := 0; i < totalWaiters; i++ {
		wCtx := context.Background()
		if cancelIndices[i] {
			var c context.CancelFunc
			wCtx, c = context.WithCancel(context.Background())
			cancels = append(cancels, c)
		}

		var want int64
		switch {
		case i == 10 || i == 30:
			want = 6 << 20 // oversized > 4 MiB: must run strictly solo
		case i%3 == 0:
			want = 2 << 20
		default:
			want = 1 << 20
		}

		wg.Add(1)
		go func(idx int, ctx context.Context, bytes int64, expectCancel bool) {
			defer wg.Done()
			l, aErr := b.Acquire(ctx, bytes)
			if aErr != nil {
				if expectCancel && errors.Is(aErr, context.Canceled) {
					canceled.Add(1)
					return
				}
				t.Errorf("waiter %d (want=%d, expectCancel=%v): unexpected Acquire err=%v", idx, bytes, expectCancel, aErr)
				return
			}
			defer l.Release()

			curHolders := activeHolders.Add(1)
			inUse := b.InUseBytes()
			for {
				prev := peakInUse.Load()
				if inUse <= prev || peakInUse.CompareAndSwap(prev, inUse) {
					break
				}
			}
			if bytes > limit {
				if curHolders != 1 {
					t.Errorf("oversized waiter %d ran concurrently with %d holders, want 1", idx, curHolders)
				}
				if l.Held() != limit {
					t.Errorf("oversized waiter %d Held=%d, want %d", idx, l.Held(), limit)
				}
			}
			time.Sleep(time.Millisecond)
			activeHolders.Add(-1)
			succeeded.Add(1)
		}(i, wCtx, want, cancelIndices[i])
	}

	// Wait until all 50 waiters are queued.
	deadline := time.Now().Add(5 * time.Second)
	for {
		b.mu.Lock()
		queued := len(b.waiters)
		b.mu.Unlock()
		if queued == totalWaiters {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d queued waiters, got %d", totalWaiters, queued)
		}
		time.Sleep(time.Millisecond)
	}

	// Cancel all 15 chosen waiters while initial still holds the full 4 MiB
	// budget and wait for them to leave b.waiters before releasing initial, so
	// every cancelled waiter deterministically returns context.Canceled and all
	// 35 remaining waiters deterministically succeed.
	for _, fn := range cancels {
		fn()
	}
	wantRemaining := totalWaiters - len(cancelIndices)
	cancelDeadline := time.Now().Add(5 * time.Second)
	for {
		b.mu.Lock()
		queued := len(b.waiters)
		b.mu.Unlock()
		if queued == wantRemaining {
			break
		}
		if time.Now().After(cancelDeadline) {
			t.Fatalf("timed out waiting for cancelled waiters to dequeue: got %d queued, want %d", queued, wantRemaining)
		}
		time.Sleep(time.Millisecond)
	}
	initial.Release()

	doneCh := make(chan struct{})
	go func() {
		wg.Wait()
		close(doneCh)
	}()
	select {
	case <-doneCh:
	case <-time.After(15 * time.Second):
		t.Fatal("50-waiter concurrency test deadlocked or timed out")
	}

	if got := canceled.Load(); got != int64(len(cancelIndices)) {
		t.Fatalf("canceled waiters = %d, want %d", got, len(cancelIndices))
	}
	wantOK := int64(totalWaiters - len(cancelIndices))
	if got := succeeded.Load(); got != wantOK {
		t.Fatalf("succeeded waiters = %d, want %d", got, wantOK)
	}
	if got := peakInUse.Load(); got > limit {
		t.Fatalf("peak InUseBytes = %d, want <= %d", got, limit)
	}
	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("final InUseBytes = %d, want 0 (leaked bytes)", got)
	}
	b.mu.Lock()
	remainingWaiters := len(b.waiters)
	b.mu.Unlock()
	if remainingWaiters != 0 {
		t.Fatalf("remaining queued waiters = %d, want 0 (leaked waiters)", remainingWaiters)
	}

	// Clean post-contention acquire/release proves the semaphore is completely healthy.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	fresh, err := b.Acquire(ctx, limit)
	if err != nil {
		t.Fatalf("post-contention Acquire(limit) failed: %v", err)
	}
	fresh.Release()
	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("InUseBytes after fresh Release = %d, want 0", got)
	}
}

func TestReplayBudgetContextHelpers(t *testing.T) {
	if ReplayBudgetFrom(context.Background()) != nil {
		t.Fatal("ReplayBudgetFrom(Background) != nil")
	}
	if ActiveReplayLeaseFrom(context.Background()) != nil {
		t.Fatal("ActiveReplayLeaseFrom(Background) != nil")
	}
	b := NewReplayBudget(8<<20, 4<<20)
	ctx := WithReplayBudget(context.Background(), b)
	if ReplayBudgetFrom(ctx) != b {
		t.Fatal("ReplayBudgetFrom did not round-trip budget")
	}
	l := b.NewDeferredLease()
	ctx = WithActiveReplayLease(ctx, l)
	if ActiveReplayLeaseFrom(ctx) != l {
		t.Fatal("ActiveReplayLeaseFrom did not round-trip lease")
	}
}

func TestReplayBudgetStallOverBudgetAdmissionAcquire(t *testing.T) {
	const limit = int64(4 << 20)
	b := NewReplayBudget(limit, 4<<20)
	b.stallTimeout = 120 * time.Millisecond

	holder, err := b.Acquire(context.Background(), limit)
	if err != nil {
		t.Fatalf("holder Acquire: %v", err)
	}

	admitted := make(chan *ReplayBudgetLease, 1)
	errCh := make(chan error, 1)
	go func() {
		l, aErr := b.Acquire(context.Background(), limit)
		if aErr != nil {
			errCh <- aErr
			return
		}
		admitted <- l
	}()

	// While holder keeps making forward progress, the waiter must NOT be
	// admitted over budget even past stallTimeout.
	for i := 0; i < 6; i++ {
		time.Sleep(35 * time.Millisecond)
		holder.MarkProgress()
		select {
		case l := <-admitted:
			l.Release()
			holder.Release()
			t.Fatal("waiter was admitted over budget while holder was still making progress")
		case aErr := <-errCh:
			holder.Release()
			t.Fatalf("waiter failed unexpectedly: %v", aErr)
		default:
		}
	}

	// Stop progress: waiter must be admitted over budget after stallTimeout.
	var waiterLease *ReplayBudgetLease
	select {
	case waiterLease = <-admitted:
	case aErr := <-errCh:
		holder.Release()
		t.Fatalf("waiter failed: %v", aErr)
	case <-time.After(2 * time.Second):
		holder.Release()
		t.Fatal("waiter was not admitted over budget after holder stalled")
	}

	if got := b.InUseBytes(); got != 2*limit {
		t.Fatalf("InUseBytes during over-budget admission = %d, want %d", got, 2*limit)
	}
	waiterLease.Release()
	holder.Release()
	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("final InUseBytes = %d, want 0", got)
	}
}

func TestReplayBudgetStallOverBudgetAdmissionAcquireSolo(t *testing.T) {
	const limit = int64(4 << 20)
	b := NewReplayBudget(limit, 4<<20)
	b.stallTimeout = 120 * time.Millisecond

	h1, err := b.Acquire(context.Background(), 2<<20)
	if err != nil {
		t.Fatalf("h1 Acquire: %v", err)
	}
	h2, err := b.Acquire(context.Background(), 2<<20)
	if err != nil {
		t.Fatalf("h2 Acquire: %v", err)
	}

	if err := h1.AcquireSolo(context.Background()); err != nil {
		t.Fatalf("h1 AcquireSolo: %v", err)
	}

	h2SoloDone := make(chan error, 1)
	go func() {
		h2SoloDone <- h2.AcquireSolo(context.Background())
	}()

	// Active progress by h1 keeps h2 waiting on solo.
	for i := 0; i < 6; i++ {
		time.Sleep(35 * time.Millisecond)
		h1.MarkProgress()
		select {
		case sErr := <-h2SoloDone:
			h1.Release()
			h2.Release()
			t.Fatalf("h2 AcquireSolo returned early while h1 was making progress (err=%v)", sErr)
		default:
		}
	}

	// Once h1 stops making progress, h2 must be admitted over budget.
	select {
	case sErr := <-h2SoloDone:
		if sErr != nil {
			h1.Release()
			h2.Release()
			t.Fatalf("h2 AcquireSolo failed: %v", sErr)
		}
	case <-time.After(2 * time.Second):
		h1.Release()
		h2.Release()
		t.Fatal("h2 AcquireSolo did not break stall after stallTimeout")
	}

	if !h2.SoloHeld() {
		t.Fatal("h2.SoloHeld() = false after over-budget solo admission")
	}
	h1.GrowSolo(2 << 20)
	h2.GrowSolo(2 << 20)
	if got := b.InUseBytes(); got != 8<<20 {
		t.Fatalf("InUseBytes = %d, want 8 MiB", got)
	}

	h1.Release()
	h2.Release()
	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("final InUseBytes = %d, want 0", got)
	}

	// Verify solo slot is completely healthy after both over-budget holders released.
	probe := b.NewDeferredLease()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := probe.AcquireSolo(ctx); err != nil {
		t.Fatalf("probe AcquireSolo failed after release: %v", err)
	}
	probe.Release()
}

func TestReplayBudgetPressureAwareParallelUnder75PctAndThrottleAbove(t *testing.T) {
	const (
		limit         = int64(128 << 20)
		pressureLimit = int64(768 << 20) // 75% of 1 GiB pod
	)
	var fakeResident atomic.Int64
	fakeResident.Store(200 << 20) // 200 MiB << 768 MiB

	b := NewReplayBudgetWithPressure(limit, 4<<20, pressureLimit, func() int64 {
		return fakeResident.Load()
	})
	if got := b.PressureLimitBytes(); got != pressureLimit {
		t.Fatalf("PressureLimitBytes = %d, want %d", got, pressureLimit)
	}

	// Below 75% of container limit: 8 concurrent streams grow past 128 MiB in
	// parallel without ever acquiring the solo token.
	leases := make([]*ReplayBudgetLease, 8)
	for i := range leases {
		l, err := b.Acquire(context.Background(), 10<<20)
		if err != nil {
			t.Fatalf("Acquire %d: %v", i, err)
		}
		leases[i] = l
	}
	for i, l := range leases {
		if !l.TryGrow(32 << 20) {
			t.Fatalf("stream %d TryGrow(32MiB) returned false while resident < 75%% (inUse=%d MiB)", i, b.InUseBytes()>>20)
		}
		if l.SoloHeld() {
			t.Fatalf("stream %d unexpectedly acquired solo token below 75%%", i)
		}
	}
	if got := b.InUseBytes(); got != 8*(42<<20) {
		t.Fatalf("InUseBytes = %d, want %d", got, int64(8*(42<<20)))
	}
	if got := b.SoloGrants(); got != 0 {
		t.Fatalf("SoloGrants below 75%% = %d, want 0", got)
	}

	// Cross 75% of container limit: tight budget and solo serialization engage.
	fakeResident.Store(800 << 20)
	if leases[0].TryGrow(16 << 20) {
		t.Fatal("TryGrow succeeded above 75% container limit while inUse > limit")
	}

	// New Acquire must block while resident >= 75% and inUse > 0.
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer shortCancel()
	if _, err := b.Acquire(shortCtx, 16<<20); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Acquire above 75%% err = %v, want context.DeadlineExceeded", err)
	}

	// Release all active leases: even while resident >= 75%, an idle budget
	// (inUse == 0 && soloCount == 0) still admits one turn so replay never hangs.
	for _, l := range leases {
		l.Release()
	}
	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("InUseBytes after release = %d, want 0", got)
	}

	single, err := b.Acquire(context.Background(), 16<<20)
	if err != nil {
		t.Fatalf("idle Acquire above 75%% failed: %v", err)
	}
	secondCtx, secondCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer secondCancel()
	if _, err := b.Acquire(secondCtx, 16<<20); !errors.Is(err, context.DeadlineExceeded) {
		single.Release()
		t.Fatalf("second concurrent Acquire above 75%% err = %v, want context.DeadlineExceeded", err)
	}

	// Drop resident memory back below 75%: queued Acquire wakes immediately on release.
	fakeResident.Store(200 << 20)
	single.Release()
	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("final InUseBytes = %d, want 0", got)
	}
}

func TestReplayBudgetUnboundedHostNeverThrottles(t *testing.T) {
	b := NewReplayBudgetWithPressure(16<<20, 4<<20, math.MaxInt64, nil)
	if got := b.PressureLimitBytes(); got != math.MaxInt64 {
		t.Fatalf("PressureLimitBytes = %d, want MaxInt64", got)
	}

	leases := make([]*ReplayBudgetLease, 8)
	for i := range leases {
		l, err := b.Acquire(context.Background(), 32<<20)
		if err != nil {
			t.Fatalf("unbounded Acquire %d: %v", i, err)
		}
		if !l.TryGrow(32 << 20) {
			t.Fatalf("unbounded TryGrow %d failed", i)
		}
		if l.SoloHeld() {
			t.Fatalf("unbounded lease %d took solo token", i)
		}
		leases[i] = l
	}
	if got := b.InUseBytes(); got != 8*(64<<20) {
		t.Fatalf("InUseBytes = %d, want %d", got, int64(8*(64<<20)))
	}
	if got := b.SoloGrants(); got != 0 {
		t.Fatalf("unbounded SoloGrants = %d, want 0", got)
	}
	for _, l := range leases {
		l.Release()
	}
	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("final InUseBytes = %d, want 0", got)
	}
}

func TestReplayBudgetGrowOrAcquireSoloWakesOnFreedBytes(t *testing.T) {
	const limit = int64(16 << 20)
	b := NewReplayBudget(limit, 4<<20)

	// Holder A holds 8 MiB AND the solo token; Holder B holds 8 MiB (budget full).
	a, err := b.Acquire(context.Background(), 8<<20)
	if err != nil {
		t.Fatalf("a Acquire: %v", err)
	}
	defer a.Release()
	if err := a.AcquireSolo(context.Background()); err != nil {
		t.Fatalf("a AcquireSolo: %v", err)
	}

	lB, err := b.Acquire(context.Background(), 8<<20)
	if err != nil {
		t.Fatalf("b Acquire: %v", err)
	}
	defer lB.Release()

	// Holder B needs 8 MiB more: blocks because budget is full and A holds solo.
	bDone := make(chan error, 1)
	go func() {
		bDone <- lB.GrowOrAcquireSolo(context.Background(), 8<<20)
	}()

	// Wait until B is deterministically enqueued in soloWaiters.
	deadline := time.Now().Add(2 * time.Second)
	for {
		b.mu.Lock()
		n := len(b.soloWaiters)
		b.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Holder B did not enqueue in soloWaiters")
		}
		time.Sleep(time.Millisecond)
	}

	// Free 8 MiB via Shrink on A WITHOUT releasing A's solo token: B must wake
	// immediately from freed budget bytes without taking the solo token.
	a.Shrink(8 << 20)
	select {
	case gErr := <-bDone:
		if gErr != nil {
			t.Fatalf("GrowOrAcquireSolo failed: %v", gErr)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("GrowOrAcquireSolo did not wake on freed budget bytes while solo token stayed held")
	}

	if !a.SoloHeld() {
		t.Fatal("Holder A lost solo token unexpectedly")
	}
	if lB.SoloHeld() {
		t.Fatal("Holder B took solo token even though freed bytes satisfied growth")
	}
	if got := lB.Held(); got != 16<<20 {
		t.Fatalf("Holder B Held = %d, want 16 MiB", got)
	}

	lB.Release()
	a.Release()
	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("final InUseBytes = %d, want 0", got)
	}
}

func TestReplayBudgetReleaseSoloIfWithinBudget(t *testing.T) {
	const limit = int64(16 << 20)
	b := NewReplayBudget(limit, 4<<20)

	l1, err := b.Acquire(context.Background(), 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer l1.Release()
	if err := l1.AcquireSolo(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Grow over budget (20 MiB > 16 MiB): ReleaseSoloIfWithinBudget keeps solo.
	l1.GrowSolo(12 << 20)
	l1.ReleaseSoloIfWithinBudget()
	if !l1.SoloHeld() {
		t.Fatal("ReleaseSoloIfWithinBudget released solo while inUse > limit")
	}

	// Shrink back within budget (12 MiB <= 16 MiB): ReleaseSoloIfWithinBudget
	// releases solo while keeping reserved bytes intact.
	l1.Shrink(8 << 20)
	l1.ReleaseSoloIfWithinBudget()
	if l1.SoloHeld() {
		t.Fatal("ReleaseSoloIfWithinBudget did not release solo once inUse <= limit")
	}
	if got := l1.Held(); got != 12<<20 {
		t.Fatalf("l1.Held = %d, want 12 MiB", got)
	}
	l1.Release()
	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("final InUseBytes = %d, want 0", got)
	}
}

func TestDefaultResidentMemoryBytesPositiveAfterGC(t *testing.T) {
	// Retain a small slice across GC so live heap is guaranteed non-zero.
	keep := make([]byte, 2<<20)
	for i := 0; i < len(keep); i += 4096 {
		keep[i] = byte(i)
	}
	runtime.GC()
	live, cycles := defaultResidentMemoryBytes()
	runtime.KeepAlive(keep)
	if cycles == 0 {
		t.Fatalf("defaultResidentMemoryBytes cycles = %d after runtime.GC(), want > 0", cycles)
	}
	if live <= 0 {
		t.Fatalf("defaultResidentMemoryBytes live = %d after runtime.GC(), want > 0", live)
	}
}

func TestReplayBudgetExpectedResidentLiveMocksAndGCCycle(t *testing.T) {
	t.Run("512MiB pod with 300MiB live mocks throttles once inUse+want reaches 84MiB", func(t *testing.T) {
		const (
			limit         = int64(64 << 20)
			pressureLimit = int64(384 << 20) // 75% of 512 MiB pod
		)
		var (
			live   atomic.Int64
			cycles atomic.Uint64
		)
		live.Store(300 << 20) // 300 MiB loaded mocks
		cycles.Store(5)

		b := newReplayBudgetWithSampleProbe(limit, 4<<20, pressureLimit, func() (int64, uint64) {
			return live.Load(), cycles.Load()
		})

		// First two 32 MiB requests fit under 384 MiB (300 + 32 = 332, 300 + 64 = 364).
		l1, err := b.Acquire(context.Background(), 32<<20)
		if err != nil {
			t.Fatalf("l1 Acquire: %v", err)
		}
		defer l1.Release()
		l2, err := b.Acquire(context.Background(), 32<<20)
		if err != nil {
			t.Fatalf("l2 Acquire: %v", err)
		}
		defer l2.Release()

		// Third request of 20 MiB pushes 300 + 64 + 20 = 384 MiB >= pressureLimit:
		// MUST throttle rather than undercounting via max(live, inUse).
		shortCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		if _, err := b.Acquire(shortCtx, 20<<20); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Acquire pushing 300+64+20=384 MiB err = %v, want DeadlineExceeded", err)
		}
		if l1.TryGrow(20 << 20) {
			t.Fatal("TryGrow pushing 300+64+20=384 MiB succeeded, want false")
		}

		// Shrinking l2 by 20 MiB frees headroom (300 + 44 + 20 = 364 < 384).
		l2.Shrink(20 << 20)
		if !l1.TryGrow(20 << 20) {
			t.Fatal("TryGrow after Shrink failed even though 300+44+20 < 384 MiB")
		}
		l1.Release()
		l2.Release()
		if got := b.InUseBytes(); got != 0 {
			t.Fatalf("final InUseBytes = %d, want 0", got)
		}
	})

	t.Run("mid-decode GC cycle advance does not double-count inUse", func(t *testing.T) {
		const (
			limit         = int64(128 << 20)
			pressureLimit = int64(768 << 20) // 75% of 1 GiB pod
		)
		var (
			live   atomic.Int64
			cycles atomic.Uint64
		)
		live.Store(15 << 20) // 15 MiB baseline
		cycles.Store(10)

		b := newReplayBudgetWithSampleProbe(limit, 4<<20, pressureLimit, func() (int64, uint64) {
			return live.Load(), cycles.Load()
		})

		// 6 streams reserve 50 MiB each -> inUse = 300 MiB (15 + 300 = 315 < 768).
		leases := make([]*ReplayBudgetLease, 6)
		for i := range leases {
			l, err := b.Acquire(context.Background(), 50<<20)
			if err != nil {
				t.Fatalf("stream %d Acquire: %v", i, err)
			}
			leases[i] = l
		}

		// GC completes mid-decode and marks the 300 MiB in-flight buffers live:
		// live jumps from 15 MiB to 315 MiB and gcCycles advances to 11.
		live.Store(315 << 20)
		cycles.Store(11)

		// Growing by another 230 MiB (total inUse = 530 MiB, baseLive = 15 MiB,
		// projected = 545 MiB < 768 MiB) must stay parallel without double-counting
		// live (315) + inUse (300) + 230 = 845 >= 768.
		if !leases[0].TryGrow(230 << 20) {
			t.Fatal("TryGrow(230MiB) failed after mid-decode GC (double-counted inUse)")
		}
		if got := b.SoloGrants(); got != 0 {
			t.Fatalf("SoloGrants = %d, want 0", got)
		}

		// Releasing leases clamps inUseAtGC back to 0.
		for _, l := range leases {
			l.Release()
		}
		b.mu.Lock()
		gotInUseAtGC := b.inUseAtGC
		b.mu.Unlock()
		if gotInUseAtGC != 0 {
			t.Fatalf("inUseAtGC after full release = %d, want 0", gotInUseAtGC)
		}
	})
}

func TestReplayBudgetGrowAndReleaseSoloRespect75PctCeiling(t *testing.T) {
	const (
		limit         = int64(128 << 20)
		pressureLimit = int64(768 << 20) // 75% of 1 GiB pod
	)
	var fakeResident atomic.Int64
	fakeResident.Store(800 << 20) // above 75% container ceiling

	b := NewReplayBudgetWithPressure(limit, 4<<20, pressureLimit, func() int64 {
		return fakeResident.Load()
	})

	// Two small-wire deferred leases (<= 64 KiB bypassed Acquire) try to grow
	// while resident >= 75% AND inUse + delta (32 MiB) <= limit (128 MiB).
	l1 := b.NewDeferredLease()
	defer l1.Release()
	l2 := b.NewDeferredLease()
	defer l2.Release()

	// TryGrow MUST return false above 75% even though 16 MiB <= 128 MiB limit.
	if l1.TryGrow(16 << 20) {
		t.Fatal("TryGrow bypassed 75% container ceiling via inUse+delta <= limit fallback")
	}

	// GrowOrAcquireSolo for l1 must acquire the solo token rather than growing
	// in parallel above 75%.
	if err := l1.GrowOrAcquireSolo(context.Background(), 16<<20); err != nil {
		t.Fatalf("l1 GrowOrAcquireSolo: %v", err)
	}
	if !l1.SoloHeld() {
		t.Fatal("l1 did not acquire solo token above 75% ceiling")
	}
	if got := b.SoloGrants(); got != 1 {
		t.Fatalf("SoloGrants = %d, want 1", got)
	}

	// ReleaseSoloIfWithinBudget MUST keep the solo token while resident >= 75%,
	// even though l1.Held() (16 MiB) <= limit (128 MiB).
	l1.ReleaseSoloIfWithinBudget()
	if !l1.SoloHeld() {
		t.Fatal("ReleaseSoloIfWithinBudget dropped solo token while resident >= 75%")
	}

	// l2 attempting GrowOrAcquireSolo(16 MiB) MUST block because l1 still holds
	// the solo token and resident >= 75% (even though 32 MiB <= 128 MiB limit).
	shortCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if err := l2.GrowOrAcquireSolo(shortCtx, 16<<20); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("l2 GrowOrAcquireSolo above 75%% err = %v, want DeadlineExceeded", err)
	}

	// Once resident drops below 75%, ReleaseSoloIfWithinBudget releases solo
	// while keeping l1's reserved bytes, and l2 can grow in parallel.
	fakeResident.Store(200 << 20)
	l1.ReleaseSoloIfWithinBudget()
	if l1.SoloHeld() {
		t.Fatal("ReleaseSoloIfWithinBudget did not release solo once resident dropped below 75%")
	}
	if got := l1.Held(); got != 16<<20 {
		t.Fatalf("l1.Held = %d, want 16 MiB", got)
	}
	if err := l2.GrowOrAcquireSolo(context.Background(), 16<<20); err != nil {
		t.Fatalf("l2 GrowOrAcquireSolo after pressure cleared: %v", err)
	}
	if l2.SoloHeld() {
		t.Fatal("l2 took solo token even though resident dropped below 75%")
	}

	l2.Release()
	l1.Release()
	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("final InUseBytes = %d, want 0", got)
	}
}

func TestReplayBudgetTimerRechecksPressureHeadroomWhileActiveProgress(t *testing.T) {
	const (
		limit         = int64(64 << 20)
		pressureLimit = int64(384 << 20)
	)
	var fakeResident atomic.Int64
	fakeResident.Store(400 << 20) // above 75%

	b := NewReplayBudgetWithPressure(limit, 4<<20, pressureLimit, func() int64 {
		return fakeResident.Load()
	})
	b.stallTimeout = 30 * time.Millisecond

	// Holder occupies the single turn above 75% and keeps marking progress so
	// stall-timeout over-budget admission never fires.
	holder, err := b.Acquire(context.Background(), 16<<20)
	if err != nil {
		t.Fatalf("holder Acquire: %v", err)
	}
	defer holder.Release()
	if err := holder.AcquireSolo(context.Background()); err != nil {
		t.Fatalf("holder AcquireSolo: %v", err)
	}

	stopProgress := make(chan struct{})
	progressDone := make(chan struct{})
	go func() {
		defer close(progressDone)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopProgress:
				return
			case <-ticker.C:
				holder.MarkProgress()
			}
		}
	}()
	defer func() {
		close(stopProgress)
		<-progressDone
	}()

	// Waiter 1 blocks on Acquire; Waiter 2 blocks on GrowOrAcquireSolo.
	acqDone := make(chan *ReplayBudgetLease, 1)
	acqErr := make(chan error, 1)
	go func() {
		l, aErr := b.Acquire(context.Background(), 16<<20)
		if aErr != nil {
			acqErr <- aErr
			return
		}
		acqDone <- l
	}()

	growLease := b.NewDeferredLease()
	defer growLease.Release()
	growErr := make(chan error, 1)
	go func() {
		growErr <- growLease.GrowOrAcquireSolo(context.Background(), 16<<20)
	}()

	// Wait until both waiters are queued.
	deadline := time.Now().Add(2 * time.Second)
	for {
		b.mu.Lock()
		nW, nS := len(b.waiters), len(b.soloWaiters)
		b.mu.Unlock()
		if nW == 1 && nS == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("waiters did not enqueue: waiters=%d soloWaiters=%d", nW, nS)
		}
		time.Sleep(time.Millisecond)
	}

	// Simulate GC reclaiming memory below 75% while holder stays active and
	// keeps marking progress: both waiters must wake on timer.C re-check.
	fakeResident.Store(100 << 20)

	select {
	case l := <-acqDone:
		defer l.Release()
	case err := <-acqErr:
		t.Fatalf("Acquire failed: %v", err)
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Acquire waiter did not wake after GC dropped resident below 75% while holder marked progress")
	}

	select {
	case err := <-growErr:
		if err != nil {
			t.Fatalf("GrowOrAcquireSolo failed: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("GrowOrAcquireSolo waiter did not wake after GC dropped resident below 75% while holder marked progress")
	}
	if growLease.SoloHeld() {
		t.Fatal("GrowOrAcquireSolo took solo token even though headroom opened via GC")
	}
	if !holder.SoloHeld() {
		t.Fatal("holder unexpectedly lost solo token")
	}
}

func TestReplayBudgetLeaseKeepAlivePreventsSpuriousStallFallback(t *testing.T) {
	// Nil lease KeepAlive must be safe and idempotent.
	var nilLease *ReplayBudgetLease
	stopNil := nilLease.KeepAlive(context.Background())
	stopNil()
	stopNil()

	const limit = int64(64 << 20)
	b := NewReplayBudget(limit, 4<<20)
	b.stallTimeout = 30 * time.Millisecond

	l1, err := b.Acquire(context.Background(), 32<<20)
	if err != nil {
		t.Fatalf("l1 Acquire: %v", err)
	}
	defer l1.Release()
	l2, err := b.Acquire(context.Background(), 32<<20)
	if err != nil {
		t.Fatalf("l2 Acquire: %v", err)
	}
	defer l2.Release()

	// Start KeepAlive while l1 performs local CPU-bound matching longer than
	// stallTimeout; a queued waiter must NOT be admitted over budget.
	stopKA := l1.KeepAlive(context.Background())
	defer stopKA()

	waiterCh := make(chan *ReplayBudgetLease, 1)
	waiterErr := make(chan error, 1)
	go func() {
		l, wErr := b.Acquire(context.Background(), 32<<20)
		if wErr != nil {
			waiterErr <- wErr
			return
		}
		waiterCh <- l
	}()

	// Wait >3x stallTimeout: waiter must stay blocked within the 64 MiB limit.
	select {
	case l := <-waiterCh:
		l.Release()
		t.Fatalf("waiter admitted over budget while KeepAlive was active (inUse=%d)", b.InUseBytes())
	case wErr := <-waiterErr:
		t.Fatalf("waiter Acquire failed: %v", wErr)
	case <-time.After(110 * time.Millisecond):
	}
	if got := b.InUseBytes(); got != limit {
		t.Fatalf("InUseBytes while KeepAlive active = %d, want %d", got, limit)
	}

	// Stopping KeepAlive restores stall-timeout deadlock recovery if holders
	// stop making progress without releasing.
	stopKA()
	stopKA() // idempotent
	select {
	case l := <-waiterCh:
		if got := b.InUseBytes(); got != 96<<20 {
			l.Release()
			t.Fatalf("InUseBytes after stall fallback = %d, want 96 MiB", got)
		}
		l.Release()
	case wErr := <-waiterErr:
		t.Fatalf("waiter Acquire failed after KeepAlive stopped: %v", wErr)
	case <-time.After(500 * time.Millisecond):
		t.Fatal("waiter did not recover via stall fallback after KeepAlive stopped")
	}
}
