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
	defaultStartHerdWaitCap  = 300 * time.Millisecond
	maxStartHerdArmRetries   = 4
)

// startHerdWaitCap bounds how long a waiting follower waits on an in-flight
// leader before running its own probe directly. Variable only for unit tests
// that verify timeout behavior without sleeping 300 ms; production uses
// defaultStartHerdWaitCap (300 ms).
var startHerdWaitCap = defaultStartHerdWaitCap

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
	// remembered or shared with later callers -- for example a pause-guard
	// refusal that ticked off an earlier pause recording, a miss that depends
	// on mutable parser-local state (bound variables, learn tracker, open
	// cursors), or a miss that skipped an in-flight claim. The leader returns
	// its own finished miss immediately without probing again, and any parked
	// waiters run their own probes directly.
	StartHerdNothingThereDoNotShare
)

// StartHerdMissKey identifies a single call shape for RunStartHerdMiss.
//
// Callers MUST include in CallShape every field that the parser's own full
// matching path compares (command/method/route/table/collection, login/user,
// database, tenant, relevant headers, and request shape/values) AND any
// parser-local state that can turn a miss into a hit (unless such misses
// return StartHerdNothingThereDoNotShare).
type StartHerdMissKey struct {
	// Kind is the protocol recording kind (e.g. models.Mongo, models.PostgresV2,
	// models.REDIS, models.HTTP, models.HTTP2, models.GRPC).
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
	setGenSrc  uint8
	setGen     uint64
	phase      startHerdPhase
	curPause   int
	stageGen   uint64
	outsideRev uint64
	rewinds    uint64
	suppressed bool
	invSeq     uint64
	kindInv    uint64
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
	done        chan struct{}
	outcome     startHerdOutcome
	consecFound int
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
	if db == nil || c == nil {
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
	setGen, hasSetGen := appStartDiskSetGen(db)
	if !hasSetGen || setGen.gen == 0 || !KeptGeneration(setGen.gen) {
		return startHerdSnapshot{}, false
	}

	// Both counters MUST be present and kept on db; a wrapper that omits
	// either cannot observe late batches or give-backs, so never share on it.
	stageGen, hasStage := StagingGenerationOf(db, kind)
	if !hasStage || !KeptGeneration(stageGen) {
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

	var suppressed bool
	if sr, ok := db.(ExactMatchingSuppressedReader); ok {
		suppressed = sr.ExactMatchingSuppressed()
	} else if root != nil {
		if sr, ok := root.(ExactMatchingSuppressedReader); ok {
			suppressed = sr.ExactMatchingSuppressed()
		}
	}

	invSeq, kindInv := c.currentInv(kind)

	return startHerdSnapshot{
		setGenSrc:  setGen.src,
		setGen:     setGen.gen,
		phase:      phase,
		curPause:   curPause,
		stageGen:   stageGen,
		outsideRev: outsideRev,
		rewinds:    rewinds,
		suppressed: suppressed,
		invSeq:     invSeq,
		kindInv:    kindInv,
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
//   - StartHerdNothingThereDoNotShare: miss that ticked off an earlier pause
//     recording, depended on mutable parser state (bound variables, learn
//     tracker, open cursor), or skipped an in-flight claim; NEVER cached or
//     shared, and waiters run their own probes directly.
//   - A leader ALWAYS runs probe AT MOST ONCE and ALWAYS returns its own
//     finished miss even when the store snapshot moved during the probe (a
//     moved snapshot only stops caching/sharing).
//   - When a leader returns StartHerdFound and the hit moved the snapshot,
//     parked waiters are released to run in parallel immediately. For
//     non-moving hits, one follow-up probe coalesces so a 1-recording + N-miss
//     herd scans at most twice, and consecutive hits switch to parallel.
//   - Waiters wait at most 300 ms for an in-flight leader (and at most two
//     waiter rounds), then run their own probe directly.
//   - key.CallShape is always stored as a SHA-256 digest (32 bytes) so raw
//     credentials/headers never remain in cache memory. Cached misses are
//     dropped on restage (WhenRestaged), phase/pause transition, store counter
//     movement, OutsidePauseClaimSet.Release, or InvalidateStartHerdMiss*.
//     Wrappers lacking StagingGenerationOf or OutsidePoolRevision never share.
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
	if key.CallShape == "" {
		return runStartHerdDirect(ctx, probe)
	}
	c, root := startHerdCacheFor(db)
	if c == nil {
		return runStartHerdDirect(ctx, probe)
	}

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
			waitRounds++
			if waitRounds > maxStartHerdWaiterRounds {
				return runStartHerdDirect(ctx, probe)
			}
			continue
		}
		c.pruneIfMovedLocked(snap)
		if _, hit := c.misses[ck]; hit {
			c.mu.Unlock()
			return true, nil
		}
		if existing := c.inFlight[ck]; existing != nil {
			done := existing.done
			c.mu.Unlock()

			waitCap := startHerdWaitCap
			if waitCap <= 0 {
				waitCap = defaultStartHerdWaitCap
			}
			timer := time.NewTimer(waitCap)
			timedOut := false
			if ctx != nil {
				select {
				case <-done:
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
			if timedOut {
				return runStartHerdDirect(ctx, probe)
			}

			switch existing.outcome {
			case startHerdMiss:
				if after, okAfter := startHerdSnapshotOf(db, root, key.Kind, c); okAfter && after == snap {
					return true, nil
				}
				waitRounds++
				if waitRounds > maxStartHerdWaiterRounds {
					return runStartHerdDirect(ctx, probe)
				}
				continue
			case startHerdFoundParallel, startHerdDoNotShare:
				// Hit moved snapshot / consecutive hits / unshareable miss:
				// run this caller's own probe directly in parallel at once.
				return runStartHerdDirect(ctx, probe)
			default:
				// startHerdFoundOnce or startHerdHandover: bounded re-check
				// so a single recording + N misses still coalesces at most
				// twice while never looping unboundedly.
				waitRounds++
				if waitRounds > maxStartHerdWaiterRounds {
					return runStartHerdDirect(ctx, probe)
				}
				continue
			}
		}

		flight := &startHerdFlight{done: make(chan struct{})}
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
