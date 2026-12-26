package integrations

import (
	"context"
	"math"
	"runtime/metrics"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultReplaySmallBypassBytes is the default request-body size at or
	// below which replay calls bypass the in-flight byte semaphore so small
	// control/health calls are never delayed by large concurrent transfers.
	DefaultReplaySmallBypassBytes int64 = 64 << 10

	// DefaultReplaySpillThresholdBytes is the default payload spill threshold
	// (4 MiB), exposed on ReplayBudget so parsers share one consistent knob.
	DefaultReplaySpillThresholdBytes int64 = 4 << 20

	// DefaultReplayStallTimeout is how long a waiter waits without any active
	// lease holder making progress before being admitted over budget so
	// application-mediated dependencies (such as io.MultiWriter across two
	// concurrent uploads) cannot deadlock.
	DefaultReplayStallTimeout = 1 * time.Second
)

// ResidentMemoryProbe returns the process's live resident memory footprint in
// bytes for container-pressure-aware admission.
type ResidentMemoryProbe func() int64

type residentMemorySampleProbe func() (liveBytes int64, gcCycles uint64)

func defaultResidentMemoryBytes() (int64, uint64) {
	var s [6]metrics.Sample
	s[0].Name = "/memory/classes/total:bytes"
	s[1].Name = "/memory/classes/heap/released:bytes"
	s[2].Name = "/memory/classes/heap/free:bytes"
	s[3].Name = "/memory/classes/heap/objects:bytes"
	s[4].Name = "/gc/heap/live:bytes"
	s[5].Name = "/gc/cycles/total:gc-cycles"
	metrics.Read(s[:])
	for i := range s {
		if s[i].Value.Kind() != metrics.KindUint64 {
			return 0, 0
		}
	}
	total := s[0].Value.Uint64()
	released := s[1].Value.Uint64()
	free := s[2].Value.Uint64()
	objects := s[3].Value.Uint64()
	live := s[4].Value.Uint64()
	cycles := s[5].Value.Uint64()

	// Subtract free heap spans (reusable without growing RSS) and unmarked
	// heap objects (dead garbage from transient buffer doublings that the next
	// GC reclaims), matching memoryguard's held metric so transient doubling
	// garbage does not falsely trigger serialization below 75% of container limit.
	var unmarked uint64
	if cycles > 0 && objects > live {
		unmarked = objects - live
	}
	reclaimable := released
	if free > math.MaxUint64-reclaimable {
		return 0, cycles
	}
	reclaimable += free
	if unmarked > math.MaxUint64-reclaimable {
		return 0, cycles
	}
	reclaimable += unmarked
	if total <= reclaimable {
		return 0, cycles
	}
	used := total - reclaimable
	if used > math.MaxInt64 {
		return math.MaxInt64, cycles
	}
	return int64(used), cycles
}

type budgetWaiter struct {
	want  int64
	ready chan struct{}
}

type soloWaiter struct {
	lease          *ReplayBudgetLease
	wantGrow       int64
	grantedByBytes bool
	grantedSolo    bool
	ready          chan struct{}
}

// ReplayBudget enforces a shared in-flight payload byte budget across replay
// connections via a FIFO-fair byte-weighted admission semaphore.
//
// Invariants:
//   - Initial admission (Acquire) clamps the wait weight to min(bytes, limit),
//     so a single payload larger than the budget waits until all other budgeted
//     work completes and runs strictly alone rather than deadlocking or failing.
//   - Incremental growth after initial admission (unknown-length chunked bodies
//     or compressed payload inflation) uses non-blocking TryGrow first and falls
//     back to serialized AcquireSolo + GrowSolo when contended. Because Acquire
//     never acquires the solo slot and a solo holder never blocks on Acquire,
//     the internal wait-for graph is acyclic.
//   - Application-mediated cycles (such as an app fanning one stream via
//     io.MultiWriter into two concurrent uploads) are broken by admitting a
//     waiter over budget once it has waited at least stallTimeout (default 1s)
//     and no active lease holder has made progress for at least stallTimeout.
//     Over-budget leases remain fully accounted so InUseBytes returns to 0 on
//     Release.
//   - Every lease Release is idempotent and panic-safe when deferred.
type ReplayBudget struct {
	limit          int64
	smallBypass    int64
	spillThreshold int64
	pressureLimit  int64 // 0 = strict byte budget; math.MaxInt64 = unbounded (no throttling); (0, MaxInt64) = container pressure ceiling
	residentProbe  residentMemorySampleProbe
	soloGrants     atomic.Int64
	admissionWaits atomic.Int64
	waiterCount    atomic.Int32

	mu           sync.Mutex
	inUse        int64
	lastGCCycle  uint64
	inUseAtGC    int64
	waiters      []*budgetWaiter
	soloCount    int
	soloWaiters  []*soloWaiter
	lastProgress time.Time
	stallTimeout time.Duration // internal test-only override; 0 uses DefaultReplayStallTimeout
}

// NewReplayBudget returns a ReplayBudget with the given in-flight byte limit
// and spill threshold in strict deterministic byte-budget mode. Non-positive
// limits default to 128 MiB; non-positive spill thresholds default to
// DefaultReplaySpillThresholdBytes.
func NewReplayBudget(limitBytes, spillThresholdBytes int64) *ReplayBudget {
	return NewReplayBudgetWithPressure(limitBytes, spillThresholdBytes, 0, nil)
}

// NewReplayBudgetWithPressure returns a ReplayBudget configured with an
// optional container resident-memory pressure threshold:
//   - pressureLimitBytes <= 0: strict byte-budget mode (always enforces
//     limitBytes deterministically).
//   - pressureLimitBytes == math.MaxInt64: unbounded host mode (no container
//     limit known; admits and decodes in parallel as on main while still
//     tracking InUseBytes and SpillThresholdBytes).
//   - 0 < pressureLimitBytes < math.MaxInt64: container-pressure mode; bodies
//     are admitted and decoded in parallel while expected resident memory stays
//     below pressureLimitBytes (75% of the container limit), engaging tight
//     admission and solo serialization only once memory is at risk.
//
// When probe is nil in container-pressure mode, a lock-free runtime/metrics
// probe is used.
func NewReplayBudgetWithPressure(limitBytes, spillThresholdBytes, pressureLimitBytes int64, probe ResidentMemoryProbe) *ReplayBudget {
	var sampleProbe residentMemorySampleProbe
	if probe != nil {
		sampleProbe = func() (int64, uint64) {
			return probe(), 0
		}
	}
	return newReplayBudgetWithSampleProbe(limitBytes, spillThresholdBytes, pressureLimitBytes, sampleProbe)
}

func newReplayBudgetWithSampleProbe(limitBytes, spillThresholdBytes, pressureLimitBytes int64, probe residentMemorySampleProbe) *ReplayBudget {
	if limitBytes <= 0 {
		limitBytes = 128 << 20
	}
	if spillThresholdBytes <= 0 {
		spillThresholdBytes = DefaultReplaySpillThresholdBytes
	}
	if pressureLimitBytes < 0 {
		pressureLimitBytes = 0
	}
	if pressureLimitBytes > 0 && pressureLimitBytes < math.MaxInt64 && probe == nil {
		probe = defaultResidentMemoryBytes
	}
	var initGCCycle uint64
	if pressureLimitBytes > 0 && pressureLimitBytes < math.MaxInt64 && probe != nil {
		_, initGCCycle = probe()
	}
	bypass := DefaultReplaySmallBypassBytes
	if quarter := limitBytes / 4; quarter < bypass {
		bypass = quarter
	}
	return &ReplayBudget{
		limit:          limitBytes,
		smallBypass:    bypass,
		spillThreshold: spillThresholdBytes,
		pressureLimit:  pressureLimitBytes,
		residentProbe:  probe,
		lastGCCycle:    initGCCycle,
		lastProgress:   time.Now(),
	}
}

// PressureLimitBytes returns the configured container pressure watermark in
// bytes (0 in strict byte-budget mode, math.MaxInt64 when unbounded).
func (b *ReplayBudget) PressureLimitBytes() int64 {
	if b == nil {
		return 0
	}
	return b.pressureLimit
}

// SoloGrants returns the total number of times the solo expansion token has
// been granted on this budget.
func (b *ReplayBudget) SoloGrants() int64 {
	if b == nil {
		return 0
	}
	return b.soloGrants.Load()
}

// AdmissionWaits returns the total number of times a caller blocked waiting
// for replay-budget admission or growth capacity.
func (b *ReplayBudget) AdmissionWaits() int64 {
	if b == nil {
		return 0
	}
	return b.admissionWaits.Load()
}

func (b *ReplayBudget) grantSoloLocked(l *ReplayBudgetLease) {
	b.soloCount++
	l.soloHeld = true
	b.soloGrants.Add(1)
}

func (b *ReplayBudget) releaseInUseLocked(delta int64) {
	if delta <= 0 {
		return
	}
	b.inUse -= delta
	if b.inUse < 0 {
		b.inUse = 0
	}
	if b.inUseAtGC > b.inUse {
		b.inUseAtGC = b.inUse
	}
}

func (b *ReplayBudget) expectedResidentBytesLocked(want int64) int64 {
	var (
		live     int64
		gcCycles uint64
	)
	if b.residentProbe != nil {
		live, gcCycles = b.residentProbe()
	}
	if live < 0 {
		live = 0
	}
	if gcCycles > b.lastGCCycle {
		b.lastGCCycle = gcCycles
		b.inUseAtGC = b.inUse
	}
	baseLive := live - b.inUseAtGC
	if baseLive < 0 {
		baseLive = 0
	}
	projected := baseLive
	if b.inUse > 0 {
		if projected > math.MaxInt64-b.inUse {
			return math.MaxInt64
		}
		projected += b.inUse
	}
	if want > 0 {
		if projected > math.MaxInt64-want {
			return math.MaxInt64
		}
		projected += want
	}
	return projected
}

func (b *ReplayBudget) underPressureLimitLocked(want int64) bool {
	if b.pressureLimit <= 0 {
		return false
	}
	if b.pressureLimit == math.MaxInt64 {
		return true
	}
	return b.expectedResidentBytesLocked(want) < b.pressureLimit
}

func (b *ReplayBudget) canAdmitAcquireLocked(want int64) bool {
	if b.pressureLimit <= 0 {
		return b.inUse+want <= b.limit
	}
	if b.underPressureLimitLocked(want) {
		return true
	}
	// Memory is at or above 75% of the container limit: still allow one active
	// turn when idle so replay always makes forward progress.
	return b.inUse == 0 && b.soloCount == 0
}

func (b *ReplayBudget) canAdmitGrowLocked(delta int64) bool {
	if b.pressureLimit <= 0 {
		return b.inUse+delta <= b.limit
	}
	return b.underPressureLimitLocked(delta)
}

func (b *ReplayBudget) effectiveStallTimeoutLocked() time.Duration {
	if b.stallTimeout > 0 {
		return b.stallTimeout
	}
	return DefaultReplayStallTimeout
}

// MarkProgress records forward progress by an active lease holder so waiters
// do not trigger no-progress over-budget admission while transfers are moving.
// When no waiters are queued, this is a single lock-free atomic load.
func (b *ReplayBudget) MarkProgress() {
	if b == nil || b.waiterCount.Load() == 0 {
		return
	}
	b.mu.Lock()
	b.lastProgress = time.Now()
	b.mu.Unlock()
}

func (b *ReplayBudget) syncWaiterCountLocked() {
	b.waiterCount.Store(int32(len(b.waiters) + len(b.soloWaiters)))
}

// LimitBytes returns the configured in-flight byte ceiling.
func (b *ReplayBudget) LimitBytes() int64 {
	if b == nil {
		return 0
	}
	return b.limit
}

// SmallBypassBytes returns the payload threshold at or below which Acquire
// returns immediately without contending on the semaphore.
func (b *ReplayBudget) SmallBypassBytes() int64 {
	if b == nil {
		return 0
	}
	return b.smallBypass
}

// SpillThresholdBytes returns the configured payload spill threshold in bytes.
func (b *ReplayBudget) SpillThresholdBytes() int64 {
	if b == nil {
		return DefaultReplaySpillThresholdBytes
	}
	return b.spillThreshold
}

// InUseBytes returns the bytes currently reserved across all active leases.
func (b *ReplayBudget) InUseBytes() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	n := b.inUse
	b.mu.Unlock()
	return n
}

// NewDeferredLease returns a 0-byte lease bound to b that can later grow via
// AcquireInto, TryGrow, or AcquireSolo/GrowSolo, and always cleans up on
// Release.
func (b *ReplayBudget) NewDeferredLease() *ReplayBudgetLease {
	return &ReplayBudgetLease{budget: b}
}

// TryAcquire reserves min(bytes, b.limit) bytes from b without blocking when
// capacity or container headroom is immediately available and no FIFO waiters
// are queued. Callers use this fast path to avoid spawning cancellation
// watchers on uncontended requests.
func (b *ReplayBudget) TryAcquire(bytes int64) (*ReplayBudgetLease, bool) {
	if b == nil || bytes <= b.smallBypass {
		return &ReplayBudgetLease{budget: b}, true
	}
	want := bytes
	if b.pressureLimit <= 0 && want > b.limit {
		want = b.limit
	}
	b.mu.Lock()
	if len(b.waiters) == 0 && b.canAdmitAcquireLocked(want) {
		b.inUse += want
		b.lastProgress = time.Now()
		b.mu.Unlock()
		return &ReplayBudgetLease{budget: b, held: want}, true
	}
	b.mu.Unlock()
	return nil, false
}

// Acquire reserves min(bytes, b.limit) bytes from b, blocking in FIFO order
// until capacity is available or ctx is cancelled. Requests at or below
// SmallBypassBytes return a 0-byte lease immediately.
func (b *ReplayBudget) Acquire(ctx context.Context, bytes int64) (*ReplayBudgetLease, error) {
	if b == nil || bytes <= b.smallBypass {
		return &ReplayBudgetLease{budget: b}, nil
	}
	want := bytes
	if b.pressureLimit <= 0 && want > b.limit {
		want = b.limit
	}
	if err := b.acquireRaw(ctx, want); err != nil {
		return nil, err
	}
	return &ReplayBudgetLease{budget: b, held: want}, nil
}

func (b *ReplayBudget) acquireRaw(ctx context.Context, want int64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	b.mu.Lock()
	if len(b.waiters) == 0 && b.canAdmitAcquireLocked(want) {
		b.inUse += want
		b.lastProgress = time.Now()
		b.mu.Unlock()
		return nil
	}
	if err := ctx.Err(); err != nil {
		b.mu.Unlock()
		return err
	}
	w := &budgetWaiter{want: want, ready: make(chan struct{})}
	b.waiters = append(b.waiters, w)
	b.syncWaiterCountLocked()
	b.admissionWaits.Add(1)
	waitStart := time.Now()
	stall := b.effectiveStallTimeoutLocked()
	b.mu.Unlock()

	timer := time.NewTimer(stall)
	defer timer.Stop()

	for {
		select {
		case <-w.ready:
			return nil
		case <-ctx.Done():
			b.mu.Lock()
			select {
			case <-w.ready:
				// Granted concurrently with cancellation: return the weight now
				// and wake any waiters queued behind us.
				b.releaseInUseLocked(want)
				b.lastProgress = time.Now()
				b.notifySoloWaitersLocked()
				b.notifyWaitersLocked()
			default:
				b.removeWaiterLocked(w)
				b.notifyWaitersLocked()
			}
			b.mu.Unlock()
			return ctx.Err()
		case <-timer.C:
			b.mu.Lock()
			select {
			case <-w.ready:
				b.mu.Unlock()
				return nil
			default:
			}
			// Re-check pressure/budget headroom: if GC reclaimed resident
			// memory below the container pressure threshold while an active
			// holder kept marking progress, wake eligible waiters now.
			b.notifyWaitersLocked()
			select {
			case <-w.ready:
				b.mu.Unlock()
				return nil
			default:
			}
			now := time.Now()
			if waitRem := stall - now.Sub(waitStart); waitRem > 0 {
				b.mu.Unlock()
				timer.Reset(waitRem)
				continue
			}
			if progRem := stall - now.Sub(b.lastProgress); progRem > 0 {
				b.mu.Unlock()
				timer.Reset(progRem)
				continue
			}
			// No active holder made progress for stallTimeout while this waiter
			// waited at least stallTimeout: admit over budget cleanly to break
			// application-mediated cycles.
			b.removeWaiterLocked(w)
			b.inUse += want
			b.lastProgress = now
			b.mu.Unlock()
			return nil
		}
	}
}

func (b *ReplayBudget) removeWaiterLocked(w *budgetWaiter) {
	for i, cur := range b.waiters {
		if cur == w {
			copy(b.waiters[i:], b.waiters[i+1:])
			b.waiters[len(b.waiters)-1] = nil
			b.waiters = b.waiters[:len(b.waiters)-1]
			b.syncWaiterCountLocked()
			break
		}
	}
}

func (b *ReplayBudget) removeSoloWaiterLocked(w *soloWaiter) {
	for i, cur := range b.soloWaiters {
		if cur == w {
			copy(b.soloWaiters[i:], b.soloWaiters[i+1:])
			b.soloWaiters[len(b.soloWaiters)-1] = nil
			b.soloWaiters = b.soloWaiters[:len(b.soloWaiters)-1]
			b.syncWaiterCountLocked()
			break
		}
	}
}

func (b *ReplayBudget) notifyWaitersLocked() {
	for len(b.waiters) > 0 {
		head := b.waiters[0]
		if !b.canAdmitAcquireLocked(head.want) {
			break
		}
		b.inUse += head.want
		b.lastProgress = time.Now()
		b.waiters[0] = nil
		b.waiters = b.waiters[1:]
		close(head.ready)
	}
	if len(b.waiters) == 0 {
		b.waiters = b.waiters[:0]
	}
	b.syncWaiterCountLocked()
}

func (b *ReplayBudget) notifySoloWaitersLocked() {
	// First wake any growth waiters whose requested bytes can now be satisfied
	// directly from freed budget capacity (or because resident memory dropped
	// below the container pressure threshold), without taking the solo token.
	for len(b.soloWaiters) > 0 {
		head := b.soloWaiters[0]
		if head.lease.released {
			b.soloWaiters[0] = nil
			b.soloWaiters = b.soloWaiters[1:]
			close(head.ready)
			continue
		}
		if head.wantGrow > 0 && b.canAdmitGrowLocked(head.wantGrow) {
			b.soloWaiters[0] = nil
			b.soloWaiters = b.soloWaiters[1:]
			b.inUse += head.wantGrow
			head.lease.held += head.wantGrow
			head.grantedByBytes = true
			b.lastProgress = time.Now()
			close(head.ready)
			continue
		}
		break
	}
	for b.soloCount == 0 && len(b.soloWaiters) > 0 {
		head := b.soloWaiters[0]
		b.soloWaiters[0] = nil
		b.soloWaiters = b.soloWaiters[1:]
		if head.lease.released {
			close(head.ready)
			continue
		}
		b.grantSoloLocked(head.lease)
		head.grantedSolo = true
		if head.wantGrow > 0 {
			b.inUse += head.wantGrow
			head.lease.held += head.wantGrow
		}
		b.lastProgress = time.Now()
		close(head.ready)
	}
	if len(b.soloWaiters) == 0 {
		b.soloWaiters = b.soloWaiters[:0]
	}
	b.syncWaiterCountLocked()
}

// ReplayBudgetLease holds reserved bytes on a ReplayBudget for one replay turn.
type ReplayBudgetLease struct {
	budget   *ReplayBudget
	held     int64
	soloHeld bool
	released bool
}

// Budget returns the ReplayBudget this lease belongs to, or nil.
func (l *ReplayBudgetLease) Budget() *ReplayBudget {
	if l == nil {
		return nil
	}
	return l.budget
}

// Held returns the byte weight currently charged by this lease.
func (l *ReplayBudgetLease) Held() int64 {
	if l == nil || l.budget == nil {
		return 0
	}
	b := l.budget
	b.mu.Lock()
	n := l.held
	b.mu.Unlock()
	return n
}

// SoloHeld reports whether this lease currently owns the serialized solo
// expansion token.
func (l *ReplayBudgetLease) SoloHeld() bool {
	if l == nil || l.budget == nil {
		return false
	}
	b := l.budget
	b.mu.Lock()
	s := l.soloHeld
	b.mu.Unlock()
	return s
}

// MarkProgress records forward progress on this lease when it is an active
// non-zero holder so waiters do not trigger stall over-budget admission while
// active transfers are advancing. When no waiters are queued, this is a single
// lock-free atomic load.
func (l *ReplayBudgetLease) MarkProgress() {
	if l == nil || l.budget == nil || l.budget.waiterCount.Load() == 0 {
		return
	}
	b := l.budget
	b.mu.Lock()
	if !l.released && (l.held > 0 || l.soloHeld) {
		b.lastProgress = time.Now()
	}
	b.mu.Unlock()
}

func noopKeepAlive() {}

// KeepAlive marks progress periodically while the lease holder executes local
// CPU-bound work (decompression or mock matching) after the request payload
// has been completely read from the client. It prevents the stall-timeout
// fallback from admitting waiters over budget during legitimate heavy matching
// under CPU contention or -race while preserving deadlock recovery during
// network reads. Call the returned stop function as soon as the CPU phase
// ends; safe on nil leases and safe to call multiple times.
func (l *ReplayBudgetLease) KeepAlive(ctx context.Context) func() {
	if l == nil || l.budget == nil {
		return noopKeepAlive
	}
	b := l.budget
	b.mu.Lock()
	if l.released || (l.held == 0 && !l.soloHeld) {
		b.mu.Unlock()
		return noopKeepAlive
	}
	stall := b.effectiveStallTimeoutLocked()
	b.lastProgress = time.Now()
	b.mu.Unlock()

	interval := stall / 3
	if interval < 5*time.Millisecond {
		interval = 5 * time.Millisecond
	}
	if interval > 250*time.Millisecond {
		interval = 250 * time.Millisecond
	}

	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	var stopOnce sync.Once
	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		var ctxDone <-chan struct{}
		if ctx != nil {
			ctxDone = ctx.Done()
		}
		for {
			select {
			case <-stopCh:
				return
			case <-ctxDone:
				return
			case <-ticker.C:
				l.MarkProgress()
			}
		}
	}()
	return func() {
		stopOnce.Do(func() {
			close(stopCh)
			<-doneCh
		})
	}
}

// TryAcquireInitial reserves bytes into a deferred 0-byte lease without
// blocking when capacity or container headroom is immediately available.
func (l *ReplayBudgetLease) TryAcquireInitial(bytes int64) bool {
	if l == nil || l.budget == nil || bytes <= l.budget.smallBypass {
		return true
	}
	b := l.budget
	want := bytes
	if b.pressureLimit <= 0 && want > b.limit {
		want = b.limit
	}
	b.mu.Lock()
	if l.released {
		b.mu.Unlock()
		return false
	}
	if l.held > 0 {
		b.mu.Unlock()
		return true
	}
	if len(b.waiters) == 0 && b.canAdmitAcquireLocked(want) {
		b.inUse += want
		l.held = want
		b.lastProgress = time.Now()
		b.mu.Unlock()
		return true
	}
	b.mu.Unlock()
	return false
}

// AcquireInitial performs initial FIFO admission into a deferred 0-byte lease
// (no-op if the lease already holds bytes or bytes <= SmallBypassBytes).
func (l *ReplayBudgetLease) AcquireInitial(ctx context.Context, bytes int64) error {
	if l == nil || l.budget == nil || bytes <= l.budget.smallBypass {
		return nil
	}
	b := l.budget
	b.mu.Lock()
	alreadyHeld := l.held > 0 || l.released
	b.mu.Unlock()
	if alreadyHeld {
		return nil
	}
	want := bytes
	if b.pressureLimit <= 0 && want > b.limit {
		want = b.limit
	}
	if err := b.acquireRaw(ctx, want); err != nil {
		return err
	}
	b.mu.Lock()
	if l.released {
		b.releaseInUseLocked(want)
		b.lastProgress = time.Now()
		b.notifySoloWaitersLocked()
		b.notifyWaitersLocked()
		b.mu.Unlock()
		return context.Canceled
	}
	l.held += want
	b.lastProgress = time.Now()
	b.mu.Unlock()
	return nil
}

// TryGrow non-blockingly adds delta bytes to the lease if the budget has free
// headroom or expected resident memory is below the container pressure limit.
// Returns true on success or if delta <= 0 / lease has no budget.
func (l *ReplayBudgetLease) TryGrow(delta int64) bool {
	if l == nil || l.budget == nil || delta <= 0 {
		return true
	}
	b := l.budget
	b.mu.Lock()
	if l.released {
		b.mu.Unlock()
		return false
	}
	if b.canAdmitGrowLocked(delta) {
		b.inUse += delta
		l.held += delta
		b.lastProgress = time.Now()
		b.mu.Unlock()
		return true
	}
	b.mu.Unlock()
	return false
}

// TryPromoteSolo attempts to take the solo expansion token without blocking
// when this lease is the sole active holder on its ReplayBudget
// (b.inUse == l.held). That avoids aborting and re-decoding a single-flight
// stream during temporary slice-growth spikes while preserving exact
// concurrency bounds and acyclic deadlock safety.
func (l *ReplayBudgetLease) TryPromoteSolo() bool {
	if l == nil || l.budget == nil {
		return false
	}
	b := l.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	if l.released {
		return false
	}
	if l.soloHeld {
		return true
	}
	if b.inUse != l.held || b.soloCount > 0 || len(b.soloWaiters) > 0 {
		return false
	}
	b.grantSoloLocked(l)
	b.lastProgress = time.Now()
	return true
}

// AcquireSolo acquires the serialized expansion token (respecting ctx.Done())
// so an already-admitted turn whose size exceeds free budget can complete
// without AB-BA deadlock or spurious refusal. If no active holder makes
// progress for stallTimeout while this waiter waits at least stallTimeout,
// the waiter is admitted over budget cleanly to break application-mediated
// cycles (such as io.MultiWriter across two concurrent chunked uploads).
func (l *ReplayBudgetLease) AcquireSolo(ctx context.Context) error {
	if l == nil || l.budget == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	b := l.budget
	b.mu.Lock()
	if l.released {
		b.mu.Unlock()
		return context.Canceled
	}
	if l.soloHeld {
		b.mu.Unlock()
		return nil
	}
	if err := ctx.Err(); err != nil {
		b.mu.Unlock()
		return err
	}
	if b.soloCount == 0 && len(b.soloWaiters) == 0 {
		b.grantSoloLocked(l)
		b.lastProgress = time.Now()
		b.mu.Unlock()
		return nil
	}
	w := &soloWaiter{lease: l, ready: make(chan struct{})}
	b.soloWaiters = append(b.soloWaiters, w)
	b.syncWaiterCountLocked()
	waitStart := time.Now()
	stall := b.effectiveStallTimeoutLocked()
	b.mu.Unlock()

	timer := time.NewTimer(stall)
	defer timer.Stop()

	for {
		select {
		case <-w.ready:
			b.mu.Lock()
			released := l.released
			b.mu.Unlock()
			if released {
				return context.Canceled
			}
			return nil
		case <-ctx.Done():
			b.mu.Lock()
			select {
			case <-w.ready:
				if l.soloHeld {
					l.soloHeld = false
					b.soloCount--
					b.lastProgress = time.Now()
					b.notifySoloWaitersLocked()
				}
			default:
				b.removeSoloWaiterLocked(w)
				b.notifySoloWaitersLocked()
			}
			b.mu.Unlock()
			return ctx.Err()
		case <-timer.C:
			b.mu.Lock()
			select {
			case <-w.ready:
				released := l.released
				b.mu.Unlock()
				if released {
					return context.Canceled
				}
				return nil
			default:
			}
			if l.released {
				b.removeSoloWaiterLocked(w)
				b.notifySoloWaitersLocked()
				b.mu.Unlock()
				return context.Canceled
			}
			now := time.Now()
			if waitRem := stall - now.Sub(waitStart); waitRem > 0 {
				b.mu.Unlock()
				timer.Reset(waitRem)
				continue
			}
			if progRem := stall - now.Sub(b.lastProgress); progRem > 0 {
				b.mu.Unlock()
				timer.Reset(progRem)
				continue
			}
			// Stalled with no active holder progress for stallTimeout: admit
			// over budget cleanly so cyclic app writers finish.
			b.removeSoloWaiterLocked(w)
			b.grantSoloLocked(l)
			b.lastProgress = now
			b.mu.Unlock()
			return nil
		}
	}
}

// GrowOrAcquireSolo grows an already-admitted lease by delta bytes, waiting
// for EITHER freed budget bytes (or resident memory dropping below the
// container pressure limit) OR the single solo expansion token, whichever
// becomes available first. When granted via freed bytes, the solo token is not
// taken. If no active holder makes progress for stallTimeout while this waiter
// waits at least stallTimeout, the waiter is admitted over budget cleanly to
// break application-mediated cycles.
func (l *ReplayBudgetLease) GrowOrAcquireSolo(ctx context.Context, delta int64) error {
	if l == nil || l.budget == nil || delta <= 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	b := l.budget
	b.mu.Lock()
	if l.released {
		b.mu.Unlock()
		return context.Canceled
	}
	if l.soloHeld {
		b.inUse += delta
		l.held += delta
		b.lastProgress = time.Now()
		b.mu.Unlock()
		return nil
	}
	if b.canAdmitGrowLocked(delta) {
		b.inUse += delta
		l.held += delta
		b.lastProgress = time.Now()
		b.mu.Unlock()
		return nil
	}
	if err := ctx.Err(); err != nil {
		b.mu.Unlock()
		return err
	}
	if b.soloCount == 0 && len(b.soloWaiters) == 0 {
		b.grantSoloLocked(l)
		b.inUse += delta
		l.held += delta
		b.lastProgress = time.Now()
		b.mu.Unlock()
		return nil
	}
	w := &soloWaiter{lease: l, wantGrow: delta, ready: make(chan struct{})}
	b.soloWaiters = append(b.soloWaiters, w)
	b.syncWaiterCountLocked()
	b.admissionWaits.Add(1)
	waitStart := time.Now()
	stall := b.effectiveStallTimeoutLocked()
	b.mu.Unlock()

	timer := time.NewTimer(stall)
	defer timer.Stop()

	for {
		select {
		case <-w.ready:
			b.mu.Lock()
			released := l.released
			b.mu.Unlock()
			if released {
				return context.Canceled
			}
			return nil
		case <-ctx.Done():
			b.mu.Lock()
			select {
			case <-w.ready:
				if !l.released {
					if w.grantedByBytes {
						b.releaseInUseLocked(delta)
						l.held -= delta
						b.lastProgress = time.Now()
					} else if w.grantedSolo {
						b.releaseInUseLocked(delta)
						l.held -= delta
						if l.soloHeld {
							l.soloHeld = false
							b.soloCount--
						}
						b.lastProgress = time.Now()
					}
					b.notifySoloWaitersLocked()
					b.notifyWaitersLocked()
				}
			default:
				b.removeSoloWaiterLocked(w)
				b.notifySoloWaitersLocked()
			}
			b.mu.Unlock()
			return ctx.Err()
		case <-timer.C:
			b.mu.Lock()
			select {
			case <-w.ready:
				released := l.released
				b.mu.Unlock()
				if released {
					return context.Canceled
				}
				return nil
			default:
			}
			if l.released {
				b.removeSoloWaiterLocked(w)
				b.notifySoloWaitersLocked()
				b.mu.Unlock()
				return context.Canceled
			}
			// Re-check pressure/budget headroom: if GC reclaimed resident
			// memory below the container pressure threshold while an active
			// holder kept marking progress, wake eligible growth waiters now.
			b.notifySoloWaitersLocked()
			select {
			case <-w.ready:
				released := l.released
				b.mu.Unlock()
				if released {
					return context.Canceled
				}
				return nil
			default:
			}
			now := time.Now()
			if waitRem := stall - now.Sub(waitStart); waitRem > 0 {
				b.mu.Unlock()
				timer.Reset(waitRem)
				continue
			}
			if progRem := stall - now.Sub(b.lastProgress); progRem > 0 {
				b.mu.Unlock()
				timer.Reset(progRem)
				continue
			}
			b.removeSoloWaiterLocked(w)
			b.grantSoloLocked(l)
			b.inUse += delta
			l.held += delta
			b.lastProgress = now
			b.mu.Unlock()
			return nil
		}
	}
}

// ReleaseSoloIfWithinBudget releases the lease's solo expansion token while
// keeping its reserved bytes intact when budget bytes are sufficient (or
// resident memory is below the container pressure threshold), waking any
// queued waiters. When over budget under active memory pressure, the solo
// token stays held until Release.
func (l *ReplayBudgetLease) ReleaseSoloIfWithinBudget() {
	if l == nil || l.budget == nil {
		return
	}
	b := l.budget
	b.mu.Lock()
	if !l.released && l.soloHeld {
		if b.canAdmitGrowLocked(0) {
			l.soloHeld = false
			b.soloCount--
			b.lastProgress = time.Now()
			b.notifySoloWaitersLocked()
			b.notifyWaitersLocked()
		}
	}
	b.mu.Unlock()
}

// GrowSolo charges delta additional bytes against b.inUse while holding the
// solo expansion token so new arrivals wait until inUse falls below the limit.
func (l *ReplayBudgetLease) GrowSolo(delta int64) {
	if l == nil || l.budget == nil || delta <= 0 {
		return
	}
	b := l.budget
	b.mu.Lock()
	if !l.released {
		b.inUse += delta
		l.held += delta
		b.lastProgress = time.Now()
	}
	b.mu.Unlock()
}

// Shrink immediately returns up to delta bytes from this lease and wakes
// queued growth and admission waiters.
func (l *ReplayBudgetLease) Shrink(delta int64) {
	if l == nil || l.budget == nil || delta <= 0 {
		return
	}
	b := l.budget
	b.mu.Lock()
	if !l.released && l.held > 0 {
		give := delta
		if give > l.held {
			give = l.held
		}
		l.held -= give
		b.releaseInUseLocked(give)
		b.lastProgress = time.Now()
		b.notifySoloWaitersLocked()
		b.notifyWaitersLocked()
	}
	b.mu.Unlock()
}

// Release returns all bytes and any solo token held by this lease and wakes
// queued waiters. Safe to call multiple times or on a nil lease.
func (l *ReplayBudgetLease) Release() {
	if l == nil || l.budget == nil {
		return
	}
	b := l.budget
	b.mu.Lock()
	if l.released {
		b.mu.Unlock()
		return
	}
	l.released = true
	give := l.held
	l.held = 0
	releaseSolo := l.soloHeld
	l.soloHeld = false
	if give > 0 || releaseSolo {
		b.lastProgress = time.Now()
	}
	if give > 0 {
		b.releaseInUseLocked(give)
	}
	if releaseSolo {
		b.soloCount--
	}
	if give > 0 || releaseSolo {
		b.notifySoloWaitersLocked()
		b.notifyWaitersLocked()
	}
	b.mu.Unlock()
}

type replayBudgetCtxKey struct{}

// WithReplayBudget returns a context carrying b for replay parsers.
func WithReplayBudget(ctx context.Context, b *ReplayBudget) context.Context {
	if b == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, replayBudgetCtxKey{}, b)
}

// ReplayBudgetFrom returns the ReplayBudget attached to ctx, or nil.
func ReplayBudgetFrom(ctx context.Context) *ReplayBudget {
	if ctx == nil {
		return nil
	}
	b, _ := ctx.Value(replayBudgetCtxKey{}).(*ReplayBudget)
	return b
}

type activeReplayLeaseCtxKey struct{}

// WithActiveReplayLease marks ctx with the outer request turn's active lease so
// nested matching helpers avoid re-acquiring the same ReplayBudget.
func WithActiveReplayLease(ctx context.Context, l *ReplayBudgetLease) context.Context {
	if l == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, activeReplayLeaseCtxKey{}, l)
}

// ActiveReplayLeaseFrom returns the active ReplayBudgetLease on ctx, or nil.
func ActiveReplayLeaseFrom(ctx context.Context) *ReplayBudgetLease {
	if ctx == nil {
		return nil
	}
	l, _ := ctx.Value(activeReplayLeaseCtxKey{}).(*ReplayBudgetLease)
	return l
}
