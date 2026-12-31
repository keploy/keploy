package integrations

import (
	"context"
	"crypto/sha256"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

const (
	maxStartHerdMissEntries  = 8192
	maxStartHerdWaiterRounds = 2
	defaultStartHerdWaitCap  = 1 * time.Second
	defaultStartHerdTotalCap = 2 * time.Second
	maxStartHerdArmRetries   = 4
)

// startHerdWaitCap bounds how long a waiting follower waits on an in-flight
// leader before one waiter takes over as the next leader. Variable only for
// unit tests that verify takeover and timeout behavior without sleeping.
var startHerdWaitCap = defaultStartHerdWaitCap

// startHerdTotalCap bounds a caller's total wait time across leader takeovers
// and handover rounds before checking the miss cache once more and running its
// own probe directly. Variable only for unit tests.
var startHerdTotalCap = defaultStartHerdTotalCap

// StartHerdProbeResult is the explicit three-way outcome a RunStartHerdMiss
// probe must return. Making this its own type forces every wirer to decide
// whether a miss is safe to share.
type StartHerdProbeResult uint8

const (
	// StartHerdFound reports that the probe found and handled a recording.
	StartHerdFound StartHerdProbeResult = iota + 1

	// StartHerdNothingThere reports a pure "nothing there" miss that mutated
	// no external state (no pause-guard tick-offs), skipped no in-flight
	// claims, and depends solely on the store snapshot and key.CallShape.
	// Safe to remember and share within the same snapshot (app start and
	// between-test pauses only).
	StartHerdNothingThere

	// StartHerdNothingThereDoNotShare reports a miss that must NOT be
	// remembered or shared with later callers -- for example EVERY pause-guard
	// refusal with Reason == OutsidePauseRefuseEarlierUnused (also when
	// TickedOff is empty), any refusal that ticked off an earlier pause
	// recording, a miss that depends on mutable parser-local state (bound
	// variables, learn tracker, open cursors), a miss that a consume can turn
	// into a hit (such as an equal-tie refusal), a scan that stopped at a
	// time/count budget limit or hit an incomplete index or read error, or a
	// miss that skipped an in-flight claim. The leader returns its own
	// finished miss immediately without probing again, and any parked waiters
	// run their own probes directly.
	StartHerdNothingThereDoNotShare
)

// StartHerdProbeResultFromPauseDecision maps a final OutsidePauseDecision into
// the three-way StartHerdProbeResult for RunStartHerdMiss so every protocol
// parser applies the same sharing rules:
//   - OutsidePauseServe with non-nil Mock returns StartHerdFound (the caller
//     must still confirm the store claim succeeded before returning Found).
//   - EVERY OutsidePauseRefuse with Reason == OutsidePauseRefuseEarlierUnused
//     (including when TickedOff is empty, such as after a tick-off race) or
//     any non-empty TickedOff returns StartHerdNothingThereDoNotShare.
//   - OutsidePauseRefuse with Reason == OutsidePauseRefuseAllUsed or
//     OutsidePauseRefuseNoPresentPause (and empty TickedOff) returns
//     StartHerdNothingThere.
//   - OutsidePauseAsToday, OutsidePauseFallbackReleased,
//     OutsidePauseRefuseInOpenTestDisallowed, or any unknown action/reason
//     fails closed with StartHerdNothingThereDoNotShare.
func StartHerdProbeResultFromPauseDecision[T any](dec OutsidePauseDecision[T]) StartHerdProbeResult {
	switch dec.Action {
	case OutsidePauseServe:
		if dec.Mock != nil {
			return StartHerdFound
		}
		return StartHerdNothingThereDoNotShare
	case OutsidePauseRefuse:
		if dec.TickedOff != "" || dec.Reason == OutsidePauseRefuseEarlierUnused {
			return StartHerdNothingThereDoNotShare
		}
		switch dec.Reason {
		case OutsidePauseRefuseAllUsed, OutsidePauseRefuseNoPresentPause:
			return StartHerdNothingThere
		default:
			return StartHerdNothingThereDoNotShare
		}
	default:
		return StartHerdNothingThereDoNotShare
	}
}

// StartHerdMissKey identifies a single call shape for RunStartHerdMiss.
//
// Callers MUST include in CallShape every field that the parser's own full
// matching path compares (command/method/route/table/collection, login/user,
// database, tenant, relevant headers, connection state such as role, search
// path, open transaction, prepared statements, and request shape/values) AND
// any parser-local state that can turn a miss into a hit (unless such misses
// return StartHerdNothingThereDoNotShare). Join distinct parts of CallShape
// unambiguously (for example with length prefixes or escaping) so distinct
// tuples cannot collide on a delimiter.
type StartHerdMissKey struct {
	// Kind is the exact protocol recording kind the recordings of this call
	// carry in the store (e.g. models.Mongo, models.PostgresV3, models.REDIS,
	// models.HTTP, models.HTTP2, models.GRPC_EXPORT). Kind must match the
	// recordings' exact Kind in the store; a call that can be answered from
	// two kinds must not share. The helper refuses to share for an empty Kind
	// or a Kind that has no staged recordings in the store.
	Kind models.Kind

	// CallShape is the parser's canonical full-comparison key for this call.
	// An empty CallShape disables sharing and runs probe directly.
	// Always hashed with SHA-256 before storing so raw credentials/headers
	// never stay in cache memory.
	CallShape string
}

type startHerdMissSlot struct{}

type startHerdPhase uint8

const (
	startHerdPhaseAppStart startHerdPhase = 1
	startHerdPhaseGap      startHerdPhase = 2
)

type startHerdSnapshot struct {
	setGenSrc         uint8
	setGen            uint64
	phase             startHerdPhase
	curPause          int
	stageGen          uint64
	outsideRev        uint64
	rewinds           uint64
	deliveredFakesVer uint64
	invSeq            uint64
	kindInv           uint64
}

type startHerdCacheKey struct {
	snap  startHerdSnapshot
	kind  models.Kind
	shape [32]byte
}

// startHerdHitKey tracks consecutive non-moving hits by set, phase, pause,
// kind, and shape hash (excluding moving generations).
type startHerdHitKey struct {
	setGenSrc uint8
	setGen    uint64
	phase     startHerdPhase
	curPause  int
	kind      models.Kind
	shape     [32]byte
}

type startHerdOutcome uint8

const (
	startHerdPending startHerdOutcome = iota
	startHerdMiss
	startHerdDoNotShare
	startHerdFoundOnce
	startHerdFoundParallel
	startHerdHandover
)

type startHerdFlight struct {
	startedAt    time.Time
	done         chan struct{}
	missReady    chan struct{}
	missSignaled bool
	outcome      startHerdOutcome
	consecFound  int
}

type startHerdMissCache struct {
	armOnce      sync.Once
	mu           sync.Mutex
	invSeq       uint64
	kindInv      map[models.Kind]uint64
	setGenSrc    uint8
	setGen       uint64
	curPhase     startHerdPhase
	curPause     int
	misses       map[startHerdCacheKey]struct{}
	inFlight     map[startHerdCacheKey]*startHerdFlight
	foundSeq     map[startHerdHitKey]int
	beforeCommit func(StartHerdMissKey)
}

type startHerdWindowRewindReader interface {
	WindowRewinds() (uint64, time.Time)
}

type startHerdCallViewGoneTeller interface {
	CallViewGoneWhy() string
}

type startHerdRoundMovedTeller interface {
	Moved() string
}

type startHerdStagedKindChecker interface {
	HasStagedKind(kind models.Kind) bool
}

func startHerdCacheFor(db MockMemDb) (*startHerdMissCache, MockMemDb) {
	if db == nil {
		return nil, nil
	}
	root := unwrapRootMockMemDb(db)
	if root == nil {
		return nil, nil
	}
	v, ok := Keep(root, startHerdMissSlot{}, func() any {
		return &startHerdMissCache{}
	})
	if !ok {
		return nil, root
	}
	c, _ := v.(*startHerdMissCache)
	if c == nil {
		return nil, root
	}
	c.armOnce.Do(func() {
		c.arm(root)
	})
	return c, root
}

func (c *startHerdMissCache) arm(root MockMemDb) {
	for tries := 0; tries < maxStartHerdArmRetries; tries++ {
		var inArm atomic.Bool
		var firedWhileArming atomic.Bool
		inArm.Store(true)
		WhenRestaged(root, startHerdMissSlot{}, func() {
			c.invalidateAll()
			if inArm.Load() {
				firedWhileArming.Store(true)
				return
			}
			c.arm(root)
		})
		inArm.Store(false)
		if !firedWhileArming.Load() {
			return
		}
	}
}

func (c *startHerdMissCache) currentInv(kind models.Kind) (uint64, uint64) {
	c.mu.Lock()
	inv := c.invSeq
	kInv := c.kindInv[kind]
	c.mu.Unlock()
	return inv, kInv
}

func (c *startHerdMissCache) invalidateAll() {
	c.mu.Lock()
	c.invSeq++
	c.misses = nil
	c.foundSeq = nil
	c.mu.Unlock()
}

func (c *startHerdMissCache) invalidateKind(kind models.Kind) {
	if kind == "" {
		c.invalidateAll()
		return
	}
	c.mu.Lock()
	if c.kindInv == nil {
		c.kindInv = make(map[models.Kind]uint64)
	}
	c.kindInv[kind]++
	for k := range c.misses {
		if k.kind == kind {
			delete(c.misses, k)
		}
	}
	for k := range c.foundSeq {
		if k.kind == kind {
			delete(c.foundSeq, k)
		}
	}
	c.mu.Unlock()
}

func (c *startHerdMissCache) isStaleLocked(snap startHerdSnapshot, kind models.Kind) bool {
	if snap.invSeq != c.invSeq || snap.kindInv != c.kindInv[kind] {
		return true
	}
	if c.setGen != 0 && snap.setGenSrc == c.setGenSrc && snap.setGen < c.setGen {
		return true
	}
	return false
}

func (c *startHerdMissCache) pruneIfMovedLocked(snap startHerdSnapshot) {
	if c.setGen == 0 {
		c.setGenSrc = snap.setGenSrc
		c.setGen = snap.setGen
		c.curPhase = snap.phase
		c.curPause = snap.curPause
		return
	}
	if c.setGenSrc == snap.setGenSrc && snap.setGen < c.setGen {
		return
	}
	if c.setGenSrc != snap.setGenSrc || c.setGen != snap.setGen {
		c.setGenSrc = snap.setGenSrc
		c.setGen = snap.setGen
		c.curPhase = snap.phase
		c.curPause = snap.curPause
		c.misses = nil
		c.foundSeq = nil
		return
	}
	// Drop stale entries from an earlier phase or pause within the same set.
	if c.curPhase != snap.phase || c.curPause != snap.curPause {
		c.curPhase = snap.phase
		c.curPause = snap.curPause
		for k := range c.misses {
			if k.snap.phase != snap.phase || k.snap.curPause != snap.curPause {
				delete(c.misses, k)
			}
		}
		for k := range c.foundSeq {
			if k.phase != snap.phase || k.curPause != snap.curPause {
				delete(c.foundSeq, k)
			}
		}
	}
}

func (c *startHerdMissCache) recordMissLocked(key startHerdCacheKey) {
	if c.isStaleLocked(key.snap, key.kind) {
		return
	}
	c.pruneIfMovedLocked(key.snap)
	if c.misses == nil {
		c.misses = make(map[startHerdCacheKey]struct{})
	}
	if len(c.misses) >= maxStartHerdMissEntries {
		clear(c.misses)
	}
	c.misses[key] = struct{}{}
	delete(c.foundSeq, startHerdHitKeyOf(key))
	if active := c.inFlight[key]; active != nil && !active.missSignaled {
		active.missSignaled = true
		close(active.missReady)
	}
}

func startHerdHitKeyOf(ck startHerdCacheKey) startHerdHitKey {
	return startHerdHitKey{
		setGenSrc: ck.snap.setGenSrc,
		setGen:    ck.snap.setGen,
		phase:     ck.snap.phase,
		curPause:  ck.snap.curPause,
		kind:      ck.kind,
		shape:     ck.shape,
	}
}

func startHerdSnapshotOf(db, root MockMemDb, kind models.Kind, c *startHerdMissCache) (startHerdSnapshot, bool) {
	if db == nil || c == nil || kind == "" {
		return startHerdSnapshot{}, false
	}
	if UnheldWhy(db) != "" {
		return startHerdSnapshot{}, false
	}
	if gone, ok := db.(startHerdCallViewGoneTeller); ok && gone.CallViewGoneWhy() != "" {
		return startHerdSnapshot{}, false
	}
	if moved, ok := db.(startHerdRoundMovedTeller); ok && moved.Moved() != "" {
		return startHerdSnapshot{}, false
	}
	if chk, ok := db.(startHerdStagedKindChecker); ok {
		if !chk.HasStagedKind(kind) {
			return startHerdSnapshot{}, false
		}
	} else if root != nil {
		if chk, ok := root.(startHerdStagedKindChecker); ok && !chk.HasStagedKind(kind) {
			return startHerdSnapshot{}, false
		}
	}
	setGen, hasSetGen := appStartDiskSetGen(db)
	if !hasSetGen || setGen.gen == 0 || !KeptGeneration(setGen.gen) {
		return startHerdSnapshot{}, false
	}

	// Both counters MUST be present, non-zero, and kept on db; a wrapper that
	// omits either or a kind with no staged recordings cannot observe late
	// batches or give-backs, so never share on it.
	stageGen, hasStage := StagingGenerationOf(db, kind)
	if !hasStage || stageGen == 0 || !KeptGeneration(stageGen) {
		return startHerdSnapshot{}, false
	}
	outsideRev, hasOutRev := OutsidePoolRevision(db, kind)
	if !hasOutRev || !KeptGeneration(outsideRev) {
		return startHerdSnapshot{}, false
	}

	// Sharing is restricted strictly to app start and between-test pauses:
	// NEVER share inside an open test (eliminates in-test variable-binding /
	// revision-only staleness by construction).
	var phase startHerdPhase
	if _, exact := SequenceViewOf(db); exact {
		if !OutsideTestView(db) {
			return startHerdSnapshot{}, false
		}
		call := MarkCallRound(db)
		if call.BeforeFirstTest() {
			phase = startHerdPhaseAppStart
		} else if call.Read() {
			phase = startHerdPhaseGap
		} else if !db.HasFirstTestFired() {
			phase = startHerdPhaseAppStart
		} else {
			phase = startHerdPhaseGap
		}
	} else {
		if t, ok := db.(TrackerAheadTeller); ok && t.TrackerAhead() {
			return startHerdSnapshot{}, false
		}
		outside := !db.IsTestWindowActive()
		if v, ok := db.(OutsideTestViewer); ok {
			if ov, decided := v.OutsideTestView(); decided {
				outside = ov
			}
		}
		if !outside {
			return startHerdSnapshot{}, false
		}
		if !db.HasFirstTestFired() {
			phase = startHerdPhaseAppStart
		} else {
			phase = startHerdPhaseGap
		}
	}

	curPause := -1
	if p, _, ok := CurrentPauseIndex(db); ok {
		curPause = p
	}

	var rewinds uint64
	if rw, ok := db.(startHerdWindowRewindReader); ok {
		rewinds, _ = rw.WindowRewinds()
	} else if root != nil {
		if rw, ok := root.(startHerdWindowRewindReader); ok {
			rewinds, _ = rw.WindowRewinds()
		}
	}

	var deliveredFakesVer uint64
	if df := DeliveredPIIMaskedFakes(db); df != nil {
		deliveredFakesVer = df.Version()
	} else if root != nil {
		if df := DeliveredPIIMaskedFakes(root); df != nil {
			deliveredFakesVer = df.Version()
		}
	}

	invSeq, kindInv := c.currentInv(kind)

	return startHerdSnapshot{
		setGenSrc:         setGen.src,
		setGen:            setGen.gen,
		phase:             phase,
		curPause:          curPause,
		stageGen:          stageGen,
		outsideRev:        outsideRev,
		rewinds:           rewinds,
		deliveredFakesVer: deliveredFakesVer,
		invSeq:            invSeq,
		kindInv:           kindInv,
	}, true
}

func runStartHerdDirect(
	ctx context.Context,
	probe func(ctx context.Context) (StartHerdProbeResult, error),
) (sharedMiss bool, err error) {
	res, perr := probe(ctx)
	if perr != nil {
		return false, perr
	}
	return res != StartHerdFound, nil
}

// runStartHerdDirectAndMaybeStore checks the miss map once more before
// invoking probe directly and, if probe ends in a clean StartHerdNothingThere
// under an unchanged snapshot, commits the miss so waiting and later callers
// can share it.
func runStartHerdDirectAndMaybeStore(
	ctx context.Context,
	db, root MockMemDb,
	key StartHerdMissKey,
	c *startHerdMissCache,
	shapeHash [32]byte,
	probe func(ctx context.Context) (StartHerdProbeResult, error),
) (sharedMiss bool, err error) {
	if ctx != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	snapBefore, okBefore := startHerdSnapshotOf(db, root, key.Kind, c)
	var ckBefore startHerdCacheKey
	if okBefore {
		ckBefore = startHerdCacheKey{
			snap:  snapBefore,
			kind:  key.Kind,
			shape: shapeHash,
		}
		c.mu.Lock()
		if !c.isStaleLocked(snapBefore, key.Kind) {
			c.pruneIfMovedLocked(snapBefore)
			if _, hit := c.misses[ckBefore]; hit {
				c.mu.Unlock()
				return true, nil
			}
		}
		c.mu.Unlock()
	}
	res, perr := probe(ctx)
	if perr != nil {
		return false, perr
	}
	if res == StartHerdNothingThere && (ctx == nil || ctx.Err() == nil) && okBefore {
		if after, okAfter := startHerdSnapshotOf(db, root, key.Kind, c); okAfter && after == snapBefore {
			c.mu.Lock()
			if !c.isStaleLocked(snapBefore, key.Kind) {
				c.recordMissLocked(ckBefore)
			}
			c.mu.Unlock()
		}
	}
	return res != StartHerdFound, nil
}

// InvalidateStartHerdMiss empties all cached "nothing there" entries for db
// and invalidates any in-flight miss probes so a recording loaded or given
// back meanwhile is immediately visible to subsequent callers.
func InvalidateStartHerdMiss(db MockMemDb) {
	c, _ := startHerdCacheFor(db)
	if c != nil {
		c.invalidateAll()
	}
}

// InvalidateStartHerdMissKind empties cached "nothing there" entries for kind
// on db and invalidates in-flight miss probes for kind on db.
func InvalidateStartHerdMissKind(db MockMemDb, kind models.Kind) {
	c, _ := startHerdCacheFor(db)
	if c != nil {
		c.invalidateKind(kind)
	}
}

// RunStartHerdMiss coalesces concurrent cold-miss probes across callers that
// share the same (set + start/pause phase + key) so a herd of identical
// unrecorded calls scans the store ONCE instead of N times.
//
// Contract:
//   - Shares ONLY the pure finding "nothing there" (StartHerdNothingThere with
//     err == nil) at app start and in pauses between tests. It NEVER shares
//     inside an open test, and NEVER stores or shares a recording or answer.
//   - Probes MUST return one of three explicit StartHerdProbeResult values:
//   - StartHerdFound: probe found and handled a recording; returns (false, nil).
//   - StartHerdNothingThere: pure miss with no external state mutation, no
//     skipped live claims, and no mutable parser-local dependency; cached
//     and shared ONLY if the store snapshot did not move while probing.
//   - StartHerdNothingThereDoNotShare: miss that must NEVER be cached or
//     shared (waiters run their own probes directly). EVERY pause-guard
//     refusal with Reason == OutsidePauseRefuseEarlierUnused is DoNotShare,
//     also when TickedOff is empty; use StartHerdProbeResultFromPauseDecision
//     to map pause decisions instead of checking TickedOff directly.
//   - Wirer contract points (every parser wiring MUST satisfy all seven):
//     1. A consume moves no counter of the snapshot (only Revision moves). Any
//     miss that a consume can turn into a hit (for example "two recordings
//     fit equally, refused") MUST return StartHerdNothingThereDoNotShare.
//     2. A scan that stopped at a time or count budget limit, an incomplete
//     index, or a disk/store read error is NOT "nothing there"; return
//     StartHerdNothingThereDoNotShare (or the error).
//     3. An ordinary read between tests MUST keep its WHOLE decision inside
//     probe, including any released fallback answer and its notice when
//     the pause guard refuses; otherwise the pause refusal is stored and
//     reads that the released version answers are refused.
//     4. probe MUST NOT sleep the recorded delay or write the response on the
//     wire while other callers are parked behind the leader; match/claim
//     inside probe and apply delay/write after RunStartHerdMiss returns.
//     5. After a shared miss, every out-variable probe would have populated
//     (closest recording, mismatch reason, diagnostics) remains empty, and
//     sharedMiss == true does not distinguish own miss from shared miss.
//     6. Connection state that affects matching belongs in key.CallShape:
//     role, search path, open transaction, prepared statements (else return
//     StartHerdNothingThereDoNotShare).
//     7. Join the parts of key.CallShape unambiguously (for example with
//     length prefixes or escaping) so distinct tuples cannot collide.
//   - A leader ALWAYS runs probe AT MOST ONCE and ALWAYS returns its own
//     finished miss even when the store snapshot moved during the probe (a
//     moved snapshot only stops caching/sharing).
//   - When a leader returns StartHerdFound and the hit moved the snapshot,
//     parked waiters are released to run in parallel immediately. For
//     non-moving hits, one follow-up probe coalesces so a 1-recording + N-miss
//     herd scans at most twice, and consecutive hits switch to parallel.
//   - On a per-leader wait timeout (1 s), ONE waiter takes over as the
//     next leader while the remaining waiters wait on for it, bounded by one
//     total wait deadline of 2 s per caller and at most two handover rounds
//     (checked before waiting). New callers arriving behind an in-flight
//     leader older than the takeover cap do not wait on it and take over
//     immediately. Timed-out callers check the miss map once more before
//     scanning directly, and a clean direct NothingThere under an unchanged
//     snapshot is stored too.
//   - key.CallShape is always stored as a SHA-256 digest (32 bytes) so raw
//     credentials/headers never remain in cache memory. Cached misses are
//     dropped on restage (WhenRestaged), phase/pause transition, store counter
//     movement, OutsidePauseClaimSet.Release, failed store claim rollbacks, or
//     InvalidateStartHerdMiss*. Wrappers lacking StagingGenerationOf or
//     OutsidePoolRevision, or kinds with no staged recordings, never share.
//
// Return values:
//   - (sharedMiss == true, err == nil): confirmed "nothing there" (either this
//     caller's own finished miss or a shared cached miss for the same snapshot).
//   - (sharedMiss == false, err == nil): this caller's own probe returned
//     StartHerdFound.
//   - (sharedMiss == false, err != nil): this caller's ctx was cancelled while
//     waiting, or probe returned an error.
func RunStartHerdMiss(
	ctx context.Context,
	db MockMemDb,
	key StartHerdMissKey,
	probe func(ctx context.Context) (StartHerdProbeResult, error),
) (sharedMiss bool, err error) {
	if probe == nil {
		return false, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	if key.CallShape == "" || key.Kind == "" {
		return runStartHerdDirect(ctx, probe)
	}
	c, root := startHerdCacheFor(db)
	if c == nil {
		return runStartHerdDirect(ctx, probe)
	}

	waitCap := startHerdWaitCap
	if waitCap <= 0 {
		waitCap = defaultStartHerdWaitCap
	}
	totalCap := startHerdTotalCap
	if totalCap <= 0 {
		totalCap = defaultStartHerdTotalCap
	}
	if totalCap < waitCap {
		totalCap = waitCap
	}
	totalDeadline := time.Now().Add(totalCap)

	shapeHash := sha256.Sum256([]byte(key.CallShape))
	waitRounds := 0
	for {
		if ctx != nil && ctx.Err() != nil {
			return false, ctx.Err()
		}
		snap, ok := startHerdSnapshotOf(db, root, key.Kind, c)
		if !ok {
			return runStartHerdDirect(ctx, probe)
		}
		ck := startHerdCacheKey{
			snap:  snap,
			kind:  key.Kind,
			shape: shapeHash,
		}

		c.mu.Lock()
		if c.isStaleLocked(snap, key.Kind) {
			c.mu.Unlock()
			if waitRounds >= maxStartHerdWaiterRounds || !time.Now().Before(totalDeadline) {
				return runStartHerdDirectAndMaybeStore(ctx, db, root, key, c, shapeHash, probe)
			}
			waitRounds++
			continue
		}
		c.pruneIfMovedLocked(snap)
		if _, hit := c.misses[ck]; hit {
			c.mu.Unlock()
			return true, nil
		}
		now := time.Now()
		if existing := c.inFlight[ck]; existing != nil && now.Sub(existing.startedAt) < waitCap {
			if waitRounds >= maxStartHerdWaiterRounds || !now.Before(totalDeadline) {
				c.mu.Unlock()
				return runStartHerdDirectAndMaybeStore(ctx, db, root, key, c, shapeHash, probe)
			}
			remFlight := waitCap - now.Sub(existing.startedAt)
			remTotal := totalDeadline.Sub(now)
			waitDur := remFlight
			if remTotal < waitDur {
				waitDur = remTotal
			}
			done := existing.done
			var missReady <-chan struct{}
			if !existing.missSignaled {
				missReady = existing.missReady
			}
			c.mu.Unlock()

			timer := time.NewTimer(waitDur)
			timedOut := false
			wokeByMiss := false
			if ctx != nil {
				select {
				case <-done:
				case <-missReady:
					wokeByMiss = true
				case <-timer.C:
					timedOut = true
				case <-ctx.Done():
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					return false, ctx.Err()
				}
			} else {
				select {
				case <-done:
				case <-missReady:
					wokeByMiss = true
				case <-timer.C:
					timedOut = true
				}
			}
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			if wokeByMiss {
				continue
			}
			if timedOut {
				if !time.Now().Before(totalDeadline) {
					return runStartHerdDirectAndMaybeStore(ctx, db, root, key, c, shapeHash, probe)
				}
				// Re-enter under c.mu: check c.misses first; if existing is
				// still aged >= waitCap, ONE waiter replaces c.inFlight[ck]
				// and takes over as leader while the remaining waiters wait on
				// for the new leader.
				continue
			}

			switch existing.outcome {
			case startHerdMiss:
				if after, okAfter := startHerdSnapshotOf(db, root, key.Kind, c); okAfter && after == snap {
					return true, nil
				}
				waitRounds++
				continue
			case startHerdFoundParallel, startHerdDoNotShare:
				// Hit moved snapshot / consecutive hits / unshareable miss:
				// run this caller's own probe directly in parallel at once.
				return runStartHerdDirect(ctx, probe)
			default:
				// startHerdFoundOnce or startHerdHandover: bounded re-check
				// (checked before waiting at the top of the loop) so a single
				// recording + N misses still coalesces at most twice while
				// never exceeding maxStartHerdWaiterRounds waits.
				waitRounds++
				continue
			}
		}

		// No active flight or existing flight has aged past waitCap: become
		// the leader (replacing any hanging/aged flight so new callers never
		// stall behind it).
		flight := &startHerdFlight{
			startedAt: now,
			done:      make(chan struct{}),
			missReady: make(chan struct{}),
		}
		if c.inFlight == nil {
			c.inFlight = make(map[startHerdCacheKey]*startHerdFlight)
		}
		c.inFlight[ck] = flight
		c.mu.Unlock()

		outcome := startHerdHandover
		var res StartHerdProbeResult
		var perr error
		func() {
			defer func() {
				c.mu.Lock()
				if c.inFlight[ck] == flight {
					delete(c.inFlight, ck)
				}
				switch outcome {
				case startHerdMiss:
					if c.isStaleLocked(ck.snap, ck.kind) {
						outcome = startHerdHandover
					} else {
						c.recordMissLocked(ck)
					}
				case startHerdFoundOnce:
					if !c.isStaleLocked(ck.snap, ck.kind) {
						hk := startHerdHitKeyOf(ck)
						if c.foundSeq == nil {
							c.foundSeq = make(map[startHerdHitKey]int)
						}
						if len(c.foundSeq) >= maxStartHerdMissEntries {
							clear(c.foundSeq)
						}
						n := c.foundSeq[hk] + 1
						c.foundSeq[hk] = n
						flight.consecFound = n
						if n >= 2 {
							outcome = startHerdFoundParallel
						}
					}
				}
				flight.outcome = outcome
				c.mu.Unlock()
				close(flight.done)
			}()

			res, perr = probe(ctx)
			if perr != nil {
				outcome = startHerdHandover
				return
			}
			switch res {
			case StartHerdFound:
				// Return the caller's own found recording even if ctx expired
				// concurrently. If this hit moved the snapshot (e.g. a
				// start-up delete door bumped StagingGenerationByKind), release
				// parked waiters in parallel at once so N recordings never
				// serialize 1-by-1.
				if after, okAfter := startHerdSnapshotOf(db, root, key.Kind, c); !okAfter || after != snap {
					outcome = startHerdFoundParallel
				} else {
					outcome = startHerdFoundOnce
				}
			case StartHerdNothingThere:
				if ctx != nil && ctx.Err() != nil {
					perr = ctx.Err()
					outcome = startHerdHandover
					return
				}
				if after, okAfter := startHerdSnapshotOf(db, root, key.Kind, c); okAfter && after == snap {
					outcome = startHerdMiss
					c.mu.Lock()
					hook := c.beforeCommit
					c.mu.Unlock()
					if hook != nil {
						hook(key)
					}
				} else {
					// Snapshot moved while probing: do NOT cache or share this
					// miss with waiters, but the leader STILL returns its own
					// finished miss immediately without probing a second time.
					outcome = startHerdHandover
				}
			default:
				// StartHerdNothingThereDoNotShare (or uninitialized zero
				// value): never cache or share; waiters run their own probes
				// directly, and leader returns its finished miss once.
				if ctx != nil && ctx.Err() != nil {
					perr = ctx.Err()
					outcome = startHerdHandover
					return
				}
				outcome = startHerdDoNotShare
			}
		}()

		// Leader ALWAYS returns its own finished result and NEVER loops back
		// to invoke probe(ctx) a second time.
		if perr != nil {
			return false, perr
		}
		return res != StartHerdFound, nil
	}
}
