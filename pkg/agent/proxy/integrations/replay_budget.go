package integrations

import (
	"context"
	"sync"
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

	defaultChunkedInitReserveCap int64 = 16 << 20
	minChunkedInitReserveBytes   int64 = 4 << 20
)

type budgetWaiter struct {
	want  int64
	ready chan struct{}
}

type soloWaiter struct {
	lease *ReplayBudgetLease
	ready chan struct{}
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

	mu           sync.Mutex
	inUse        int64
	waiters      []*budgetWaiter
	soloCount    int
	soloWaiters  []*soloWaiter
	lastProgress time.Time
	stallTimeout time.Duration // internal test-only override; 0 uses DefaultReplayStallTimeout
}

// NewReplayBudget returns a ReplayBudget with the given in-flight byte limit
// and spill threshold. Non-positive limits default to 128 MiB; non-positive
// spill thresholds default to DefaultReplaySpillThresholdBytes.
func NewReplayBudget(limitBytes, spillThresholdBytes int64) *ReplayBudget {
	if limitBytes <= 0 {
		limitBytes = 128 << 20
	}
	if spillThresholdBytes <= 0 {
		spillThresholdBytes = DefaultReplaySpillThresholdBytes
	}
	bypass := DefaultReplaySmallBypassBytes
	if quarter := limitBytes / 4; quarter < bypass {
		bypass = quarter
	}
	return &ReplayBudget{
		limit:          limitBytes,
		smallBypass:    bypass,
		spillThreshold: spillThresholdBytes,
		lastProgress:   time.Now(),
	}
}

func (b *ReplayBudget) effectiveStallTimeoutLocked() time.Duration {
	if b.stallTimeout > 0 {
		return b.stallTimeout
	}
	return DefaultReplayStallTimeout
}

// MarkProgress records forward progress by an active lease holder so waiters
// do not trigger no-progress over-budget admission while transfers are moving.
func (b *ReplayBudget) MarkProgress() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.lastProgress = time.Now()
	b.mu.Unlock()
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

// ChunkedInitReserveBytes returns the initial reservation size used when an
// unknown-length chunked replay body crosses SmallBypassBytes.
func (b *ReplayBudget) ChunkedInitReserveBytes() int64 {
	if b == nil {
		return 0
	}
	want := b.limit / 4
	if want < minChunkedInitReserveBytes {
		want = minChunkedInitReserveBytes
	}
	if want > defaultChunkedInitReserveCap {
		want = defaultChunkedInitReserveCap
	}
	if want > b.limit {
		want = b.limit
	}
	if want <= 0 {
		return 1
	}
	return want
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

// Acquire reserves min(bytes, b.limit) bytes from b, blocking in FIFO order
// until capacity is available or ctx is cancelled. Requests at or below
// SmallBypassBytes return a 0-byte lease immediately.
func (b *ReplayBudget) Acquire(ctx context.Context, bytes int64) (*ReplayBudgetLease, error) {
	if b == nil || bytes <= b.smallBypass {
		return &ReplayBudgetLease{budget: b}, nil
	}
	want := bytes
	if want > b.limit {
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
	if len(b.waiters) == 0 && b.inUse+want <= b.limit {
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
				b.inUse -= want
				b.lastProgress = time.Now()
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
			break
		}
	}
}

func (b *ReplayBudget) notifyWaitersLocked() {
	for len(b.waiters) > 0 {
		head := b.waiters[0]
		if b.inUse+head.want > b.limit {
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
}

func (b *ReplayBudget) notifySoloWaitersLocked() {
	for b.soloCount == 0 && len(b.soloWaiters) > 0 {
		head := b.soloWaiters[0]
		b.soloWaiters[0] = nil
		b.soloWaiters = b.soloWaiters[1:]
		if head.lease.released {
			close(head.ready)
			continue
		}
		b.soloCount++
		head.lease.soloHeld = true
		b.lastProgress = time.Now()
		close(head.ready)
	}
	if len(b.soloWaiters) == 0 {
		b.soloWaiters = b.soloWaiters[:0]
	}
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
// active transfers are advancing.
func (l *ReplayBudgetLease) MarkProgress() {
	if l == nil || l.budget == nil {
		return
	}
	b := l.budget
	b.mu.Lock()
	if !l.released && (l.held > 0 || l.soloHeld) {
		b.lastProgress = time.Now()
	}
	b.mu.Unlock()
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
	if want > b.limit {
		want = b.limit
	}
	if err := b.acquireRaw(ctx, want); err != nil {
		return err
	}
	b.mu.Lock()
	if l.released {
		b.inUse -= want
		b.lastProgress = time.Now()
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
// headroom. Returns true on success or if delta <= 0 / lease has no budget.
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
	if b.inUse+delta <= b.limit {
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
	b.soloCount++
	l.soloHeld = true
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
		b.soloCount++
		l.soloHeld = true
		b.lastProgress = time.Now()
		b.mu.Unlock()
		return nil
	}
	w := &soloWaiter{lease: l, ready: make(chan struct{})}
	b.soloWaiters = append(b.soloWaiters, w)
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
			b.soloCount++
			l.soloHeld = true
			b.lastProgress = now
			b.mu.Unlock()
			return nil
		}
	}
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
// queued waiters.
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
		b.inUse -= give
		b.lastProgress = time.Now()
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
		b.inUse -= give
		b.notifyWaitersLocked()
	}
	if releaseSolo {
		b.soloCount--
		b.notifySoloWaitersLocked()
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
