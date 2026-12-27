package integrations

import "sync/atomic"

// ExactWalkStopInput captures the invariants required to decide whether an
// exact-match candidate visited during a matcher walk cannot be outranked by
// any subsequent recording in the same walk.
//
// The contract is fail-closed: every boolean precondition defaults to false
// (keep walking). CanStopExactWalk returns true (safe to stop immediately)
// only when every required invariant holds and no forbidding flag is set.
type ExactWalkStopInput struct {
	// ExactMatch must be true only when the candidate matches the live call in
	// every compared field, including marked/noise-checked fields and protocol
	// attributes, never a drifted, fuzzy, or partial fallback.
	ExactMatch bool

	// Unused must be true when the candidate has not yet been marked used in
	// the store or the parser's replay/outside ledgers. When Unused is false
	// (a used recording), CanStopExactWalk returns true only if
	// AllUnusedExhausted is also true and no later tie-breaker is active.
	Unused bool

	// AllUnusedExhausted must be true only when the walk has already proved
	// that no matching unused recording of equal or better scope exists
	// anywhere in the walk (for example, WalkExactKey finished its unused pass
	// with zero unused matches and is now visiting used recordings in winning
	// order).
	AllUnusedExhausted bool

	// BestScope must be true only when no later recording in this walk can
	// occupy a strictly higher-priority scope or rank (for example the open
	// test's own window/mapping, or the minimum achievable present-pause /
	// outside-gap rank).
	BestScope bool

	// RecordedOrder must be true only when the walk visits candidates in
	// canonical winning order for the current pass (recorded order for unused
	// or first-wins passes, or reverse recorded order for newest-recorded used
	// passes) so ties at BestScope keep the first recording met.
	RecordedOrder bool

	// LoginSatisfied must be true only when no later recording can improve
	// login, database, user, or auth/header preference rank for this call.
	LoginSatisfied bool

	// ConnectionSatisfied must be true only when no later recording can
	// improve connection, transaction, or stream binding affinity (for example
	// bound connection and transaction state already agree, or no binding rule
	// applies).
	ConnectionSatisfied bool

	// WholeWalkRequired, when true, forbids early stopping because the caller
	// explicitly requested an unaccelerated full walk (for diagnostics,
	// probing, or fast-vs-full differential oracles).
	WholeWalkRequired bool

	// LaterTieBreakerActive, when true, forbids early stopping because a later
	// equal recording of the same scope could still win via a non-first-wins
	// tie-breaker inside this walk (such as newest timestamp among used reads
	// when walking oldest-first, closest clock distance accumulated in the
	// loop, or higher header-value preference score).
	LaterTieBreakerActive bool
}

// CanStopExactWalk reports whether no later recording in the current walk can
// beat the candidate described by in.
//
// Parsers call this function at their exact-match door for both unused and
// used recordings (inside a test and in pauses) instead of maintaining
// per-protocol early-stop heuristics. Returning true guarantees that stopping
// the walk immediately yields the same winner as completing the full walk.
func CanStopExactWalk(in ExactWalkStopInput) bool {
	if !in.ExactMatch || !in.BestScope || !in.RecordedOrder {
		return false
	}
	if !in.Unused && !in.AllUnusedExhausted {
		return false
	}
	if !in.LoginSatisfied || !in.ConnectionSatisfied {
		return false
	}
	if in.WholeWalkRequired || in.LaterTieBreakerActive {
		return false
	}
	return true
}

// ExactKeyCursor tracks the monotonic prefix of permanently-used recordings
// for one immutable exact-match key slice within a single kept staging
// generation (integrations.KeptGeneration).
//
// Generation and concurrency contract:
//   - Always allocate a fresh ExactKeyCursor per immutable per-generation key
//     slice; pass a nil cursor whenever KeptGeneration(gen) is false or a
//     slice is rebuilt. Never reuse one cursor across different slices.
//   - The state packs (epoch uint32 << 32 | pos uint32) in a single atomic
//     uint64 so RewindTo bumps the epoch and prevents any concurrent
//     FirstUnused scan that started before a store give-back from advancing
//     past the returned recording (zero ABA race).
//
// The zero value is ready to use and safe for concurrent callers.
type ExactKeyCursor struct {
	state atomic.Uint64
}

func packCursorState(epoch, pos uint32) uint64 {
	return (uint64(epoch) << 32) | uint64(pos)
}

func unpackCursorState(v uint64) (epoch, pos uint32) {
	return uint32(v >> 32), uint32(v)
}

// Load returns the current cached cursor index (>= 0).
func (c *ExactKeyCursor) Load() int {
	if c == nil {
		return 0
	}
	_, pos := unpackCursorState(c.state.Load())
	return int(pos)
}

// FirstUnused returns the smallest index i in [0, n] for which isUsed(i) is
// false (or n when every entry is used), advancing the cursor monotonically
// past any permanently-used prefix in amortized O(1) time.
//
// isUsed must reflect permanent consumption in the current generation (never
// per-call skips such as login, header, or transaction mismatch). If RewindTo
// runs concurrently (e.g. a store failed-claim give-back), the epoch bump causes
// this call's CAS publish to be discarded so the returned item is never hidden.
func (c *ExactKeyCursor) FirstUnused(n int, isUsed func(idx int) bool) int {
	if n <= 0 {
		return 0
	}
	var ep uint32
	start := 0
	if c != nil {
		var pos uint32
		ep, pos = unpackCursorState(c.state.Load())
		start = int(pos)
		if start > n {
			// Guard against defensive misuse with a shorter slice: never hide
			// entries if a caller passed a shorter slice than cached pos.
			start = 0
		}
	}
	if isUsed == nil {
		return start
	}
	i := start
	for i < n && isUsed(i) {
		i++
	}
	if c != nil && i > start && i <= int(^uint32(0)) {
		c.advanceInEpoch(ep, uint32(i))
	}
	return i
}

// MarkUsedAt hints that the item at idx was just permanently consumed in the
// store. It advances the cursor from idx to idx+1 using compare-and-swap only
// when idx is at the front of the unused suffix in the current epoch, so
// out-of-order claims (after temporarily skipping an earlier unused item for a
// per-call rule) never hide earlier unconsumed items.
func (c *ExactKeyCursor) MarkUsedAt(idx int) {
	if c == nil || idx < 0 || idx >= int(^uint32(0)) {
		return
	}
	v := c.state.Load()
	ep, pos := unpackCursorState(v)
	if int(pos) != idx {
		return
	}
	c.state.CompareAndSwap(v, packCursorState(ep, pos+1))
}

// RewindTo moves the cursor back to at most idx and increments the epoch so
// any in-flight FirstUnused scan that observed a transient used bit before a
// same-generation store give-back (such as a rolled-back claim) cannot publish
// a stale forward position over idx.
func (c *ExactKeyCursor) RewindTo(idx int) {
	if c == nil {
		return
	}
	var target uint32
	if idx > 0 {
		if uint64(idx) > uint64(^uint32(0)) {
			target = ^uint32(0)
		} else {
			target = uint32(idx)
		}
	}
	for {
		v := c.state.Load()
		ep, pos := unpackCursorState(v)
		newPos := pos
		if target < newPos {
			newPos = target
		}
		if c.state.CompareAndSwap(v, packCursorState(ep+1, newPos)) {
			return
		}
	}
}

func (c *ExactKeyCursor) advanceInEpoch(ep, target uint32) {
	for {
		v := c.state.Load()
		curEp, curPos := unpackCursorState(v)
		if curEp != ep || curPos >= target {
			return
		}
		if c.state.CompareAndSwap(v, packCursorState(curEp, target)) {
			return
		}
	}
}

// ExactKeyUsedOrder controls whether and in what order WalkExactKey visits
// used recordings after every unused recording for the key has been checked
// with zero unused matches.
type ExactKeyUsedOrder uint8

const (
	// UsedNone skips used recordings altogether (standard inside an open test
	// where consumed per-test recordings are not re-served, and mandatory for
	// message-delivery polls such as Kafka fetch, SQS receive, Redis BLPOP,
	// and change streams).
	UsedNone ExactKeyUsedOrder = iota

	// UsedRecordedOrder visits used recordings from index 0 to len(items)-1.
	UsedRecordedOrder

	// UsedNewestFirst visits used recordings in reverse recorded order
	// (len(items)-1 down to 0, i.e. newest recorded first, NOT last answered).
	// Callers whose repeat rule serves the last-answered recording rather than
	// the newest recorded one must track the last-answered recording directly
	// or set LaterTieBreakerActive=true in CanStopExactWalk.
	UsedNewestFirst
)

// ExactWalkAction tells WalkExactKey how to proceed after inspecting one item.
type ExactWalkAction uint8

const (
	// WalkContinue keeps walking. If Phase 1 (unused) finishes with only
	// WalkContinue results, zero unused candidates matched and Phase 2 (used)
	// may run with allUnusedExhausted=true.
	WalkContinue ExactWalkAction = iota

	// WalkMatchKeep records that the caller held a fallback unused match (for
	// example an unused candidate with non-best login or scope that cannot
	// stop early yet). WalkExactKey continues walking remaining unused items
	// in Phase 1 so a better unused item can still win, and suppresses Phase 2
	// (used) so a used recording can never be visited or overwrite the held
	// unused match.
	WalkMatchKeep

	// WalkStop terminates the walk immediately (returned when
	// CanStopExactWalk returns true).
	WalkStop
)

// WalkExactKey walks equal-key recordings in two phases:
//
//  1. Unused phase: starting at cur.FirstUnused (or 0 when wholeWalk is true
//     or cur is nil), visits each unused item in recorded order with
//     unused=true, allUnusedExhausted=false.
//  2. Used phase (only if phase 1 returned neither WalkStop nor WalkMatchKeep,
//     and usedOrder != UsedNone): visits used items in usedOrder with
//     unused=false, allUnusedExhausted=true.
//
// Callbacks that can continue past a match (returning WalkMatchKeep or
// WalkContinue) must keep their best candidate via a strict-improvement check
// (first-wins on tie, unused over used) rather than unconditionally
// overwriting the held pick on every visit.
//
// When wholeWalk is true, cur is neither read nor mutated, letting
// differential tests compare fast cursor+early-stop walks against
// unaccelerated full walks.
func WalkExactKey[T any](
	cur *ExactKeyCursor,
	items []T,
	isUsed func(T) bool,
	usedOrder ExactKeyUsedOrder,
	wholeWalk bool,
	visit func(item T, idx int, unused bool, allUnusedExhausted bool) ExactWalkAction,
) {
	if visit == nil || len(items) == 0 {
		return
	}
	if isUsed == nil {
		isUsed = func(T) bool { return false }
	}

	start := 0
	if !wholeWalk && cur != nil {
		start = cur.FirstUnused(len(items), func(i int) bool { return isUsed(items[i]) })
	}
	heldUnused := false
	for i := start; i < len(items); i++ {
		if isUsed(items[i]) {
			continue
		}
		switch visit(items[i], i, true, false) {
		case WalkStop:
			return
		case WalkMatchKeep:
			heldUnused = true
		}
	}
	if heldUnused {
		return
	}

	switch usedOrder {
	case UsedRecordedOrder:
		for i := 0; i < len(items); i++ {
			if !isUsed(items[i]) {
				continue
			}
			if visit(items[i], i, false, true) == WalkStop {
				return
			}
		}
	case UsedNewestFirst:
		for i := len(items) - 1; i >= 0; i-- {
			if !isUsed(items[i]) {
				continue
			}
			if visit(items[i], i, false, true) == WalkStop {
				return
			}
		}
	}
}
