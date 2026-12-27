package integrations

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

const (
	maxStartHerdMissEntries     = 8192
	maxStartHerdSnapshotRetries = 4
	maxStartHerdRawShapeBytes   = 4096
)

// StartHerdMissKey identifies a single call shape for RunStartHerdMiss.
//
// Callers MUST include in CallShape every field that the parser's own full
// matching path compares (command/method/route/table/collection, login/user,
// database, tenant, relevant headers, and request shape/values) so one
// caller's miss can never hide another caller's recording.
type StartHerdMissKey struct {
	// Kind is the protocol recording kind (e.g. models.Mongo, models.PostgresV2,
	// models.REDIS, models.HTTP, models.HTTP2, models.GRPC).
	Kind models.Kind

	// CallShape is the parser's canonical full-comparison key for this call.
	// An empty CallShape disables sharing and runs probe directly.
	CallShape string
}

type startHerdMissSlot struct{}

type startHerdPhase uint8

const (
	startHerdPhaseAppStart startHerdPhase = 1
	startHerdPhaseGap      startHerdPhase = 2
	startHerdPhaseInTest   startHerdPhase = 3
)

type startHerdSnapshot struct {
	setGenSrc    uint8
	setGen       uint64
	phase        startHerdPhase
	curPause     int
	testName     string
	winStartNano int64
	winEndNano   int64
	hasStage     bool
	stageGen     uint64
	hasOutRev    bool
	outsideRev   uint64
	rewinds      uint64
	suppressed   bool
	invSeq       uint64
	kindInv      uint64
}

type startHerdCacheKey struct {
	snap  startHerdSnapshot
	kind  models.Kind
	shape string
}

type startHerdOutcome uint8

const (
	startHerdPending startHerdOutcome = iota
	startHerdMiss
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
	misses       map[startHerdCacheKey]struct{}
	inFlight     map[startHerdCacheKey]*startHerdFlight
	foundSeq     map[startHerdCacheKey]int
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
	var inArm atomic.Bool
	inArm.Store(true)
	WhenRestaged(root, startHerdMissSlot{}, func() {
		c.invalidateAll()
		if !inArm.Load() {
			c.arm(root)
		}
	})
	inArm.Store(false)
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

func (c *startHerdMissCache) pruneIfMovedLocked(src uint8, gen uint64) {
	if c.setGen == 0 {
		c.setGenSrc = src
		c.setGen = gen
		return
	}
	if c.setGenSrc == src && gen < c.setGen {
		return
	}
	if c.setGenSrc != src || c.setGen != gen {
		c.setGenSrc = src
		c.setGen = gen
		c.misses = nil
		c.foundSeq = nil
	}
}

func (c *startHerdMissCache) recordMissLocked(key startHerdCacheKey) {
	if c.isStaleLocked(key.snap, key.kind) {
		return
	}
	c.pruneIfMovedLocked(key.snap.setGenSrc, key.snap.setGen)
	if c.misses == nil {
		c.misses = make(map[startHerdCacheKey]struct{})
	}
	if len(c.misses) >= maxStartHerdMissEntries {
		clear(c.misses)
	}
	c.misses[key] = struct{}{}
	delete(c.foundSeq, key)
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

	stageGen, hasStage := StagingGenerationOf(db, kind)
	if hasStage && !KeptGeneration(stageGen) {
		return startHerdSnapshot{}, false
	}
	outsideRev, hasOutRev := OutsidePoolRevision(db, kind)
	if hasOutRev && !KeptGeneration(outsideRev) {
		return startHerdSnapshot{}, false
	}

	var phase startHerdPhase
	var testName string
	var winStartNano, winEndNano int64
	if sv, exact := SequenceViewOf(db); exact {
		if OutsideTestView(db) {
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
			if sv.Test == "" {
				// Transient TrackerAhead / opening-test handoff: never share.
				return startHerdSnapshot{}, false
			}
			phase = startHerdPhaseInTest
			testName = sv.Test
			if !sv.Start.IsZero() {
				winStartNano = sv.Start.UnixNano()
			}
			if !sv.End.IsZero() {
				winEndNano = sv.End.UnixNano()
			}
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
		if outside {
			if !db.HasFirstTestFired() {
				phase = startHerdPhaseAppStart
			} else {
				phase = startHerdPhaseGap
			}
		} else {
			ws, we := db.CurrentTestWindow()
			if ws.IsZero() && we.IsZero() {
				// Non-exact view with no test name and no window bounds
				// (e.g. per-worker scopedMockDb): never share across scopes.
				return startHerdSnapshot{}, false
			}
			phase = startHerdPhaseInTest
			winStartNano = ws.UnixNano()
			winEndNano = we.UnixNano()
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
		setGenSrc:    setGen.src,
		setGen:       setGen.gen,
		phase:        phase,
		curPause:     curPause,
		testName:     testName,
		winStartNano: winStartNano,
		winEndNano:   winEndNano,
		hasStage:     hasStage,
		stageGen:     stageGen,
		hasOutRev:    hasOutRev,
		outsideRev:   outsideRev,
		rewinds:      rewinds,
		suppressed:   suppressed,
		invSeq:       invSeq,
		kindInv:      kindInv,
	}, true
}

func normalizeStartHerdShape(shape string) string {
	if len(shape) <= maxStartHerdRawShapeBytes {
		return shape
	}
	sum := sha256.Sum256([]byte(shape))
	return "sha256:" + hex.EncodeToString(sum[:])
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
// on db and invalidates in-flight miss probes for db.
func InvalidateStartHerdMissKind(db MockMemDb, kind models.Kind) {
	c, _ := startHerdCacheFor(db)
	if c != nil {
		c.invalidateKind(kind)
	}
}

// RunStartHerdMiss coalesces concurrent cold-miss probes across callers that
// share the same (set + phase + key) so a herd of identical unrecorded calls
// scans the store ONCE instead of N times.
//
// Contract:
//   - Shares ONLY the finding "nothing there" (found == false && err == nil).
//     It NEVER stores or shares a recording or its answer.
//   - key.CallShape MUST include everything the parser's full matching path
//     compares (command/method/route/table/collection, login/user, database,
//     tenant, relevant headers, and request shape/values) so one caller's miss
//     can never hide another caller's recording.
//   - When probe finds a recording (found == true), no miss is cached and
//     every waiting follower runs its own probe against the store (never
//     sharing the leader's recording). After a single hit, one follow-up probe
//     coalesces so a 1-recording + 199-miss herd still scans at most twice;
//     after consecutive hits, waiters run directly in parallel.
//   - When the leader's ctx cancels (or probe returns an error), no miss is
//     cached and leadership is handed over to the next live waiter.
//   - Cached misses are scoped to (set, phase, pause/test, staging generation,
//     outside pool revision, window rewinds, invalidation sequence) and are
//     emptied whenever the set restages (WhenRestaged / next set), the phase
//     changes, a recording is loaded or given back, or InvalidateStartHerdMiss
//     is called. Map size is bounded to 8192 entries per store.
//
// What the caller (leader or waiter) gets back:
//   - (sharedMiss == true, err == nil): confirmed "nothing there" for this
//     key in the current set/phase/revision; take the normal no-match path
//     without repeating the scan.
//   - (sharedMiss == false, err == nil): this caller's own probe found a
//     recording (handled/captured inside probe).
//   - (sharedMiss == false, err != nil): this caller's ctx was cancelled while
//     waiting, or probe returned an error.
func RunStartHerdMiss(
	ctx context.Context,
	db MockMemDb,
	key StartHerdMissKey,
	probe func(ctx context.Context) (found bool, err error),
) (sharedMiss bool, err error) {
	if probe == nil {
		return false, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	if key.CallShape == "" {
		found, perr := probe(ctx)
		if perr != nil {
			return false, perr
		}
		return !found, nil
	}
	c, root := startHerdCacheFor(db)
	if c == nil {
		found, perr := probe(ctx)
		if perr != nil {
			return false, perr
		}
		return !found, nil
	}

	shapeKey := normalizeStartHerdShape(key.CallShape)
	snapshotRetries := 0
	for {
		if ctx != nil && ctx.Err() != nil {
			return false, ctx.Err()
		}
		snap, ok := startHerdSnapshotOf(db, root, key.Kind, c)
		if !ok {
			found, perr := probe(ctx)
			if perr != nil {
				return false, perr
			}
			return !found, nil
		}
		ck := startHerdCacheKey{
			snap:  snap,
			kind:  key.Kind,
			shape: shapeKey,
		}

		c.mu.Lock()
		if c.isStaleLocked(snap, key.Kind) {
			c.mu.Unlock()
			snapshotRetries++
			if snapshotRetries > maxStartHerdSnapshotRetries {
				found, perr := probe(ctx)
				if perr != nil {
					return false, perr
				}
				return !found, nil
			}
			continue
		}
		c.pruneIfMovedLocked(snap.setGenSrc, snap.setGen)
		if _, hit := c.misses[ck]; hit {
			c.mu.Unlock()
			return true, nil
		}
		if existing := c.inFlight[ck]; existing != nil {
			done := existing.done
			c.mu.Unlock()
			if ctx != nil {
				select {
				case <-done:
				case <-ctx.Done():
					return false, ctx.Err()
				}
			} else {
				<-done
			}
			switch existing.outcome {
			case startHerdMiss:
				if after, okAfter := startHerdSnapshotOf(db, root, key.Kind, c); okAfter && after == snap {
					return true, nil
				}
				snapshotRetries++
				if snapshotRetries > maxStartHerdSnapshotRetries {
					found, perr := probe(ctx)
					if perr != nil {
						return false, perr
					}
					return !found, nil
				}
				continue
			case startHerdFoundParallel:
				// Multiple/repeatable recordings exist: run this caller's own
				// probe directly in parallel (never share a recording).
				found, perr := probe(ctx)
				if perr != nil {
					return false, perr
				}
				return !found, nil
			default:
				// startHerdFoundOnce (check whether remaining callers hit a
				// miss after the single recording was taken) or
				// startHerdHandover (leader cancelled/errored/snapshot moved):
				// loop to re-check cache or elect a new leader.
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
		var found bool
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
						if c.foundSeq == nil {
							c.foundSeq = make(map[startHerdCacheKey]int)
						}
						if len(c.foundSeq) >= maxStartHerdMissEntries {
							clear(c.foundSeq)
						}
						n := c.foundSeq[ck] + 1
						c.foundSeq[ck] = n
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
			found, perr = probe(ctx)
			if perr != nil {
				outcome = startHerdHandover
				return
			}
			if found {
				// Return the caller's own found recording even if ctx expired
				// concurrently so an already-claimed mock is never discarded.
				outcome = startHerdFoundOnce
				return
			}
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
				outcome = startHerdHandover
			}
		}()

		if perr != nil {
			return false, perr
		}
		if outcome == startHerdMiss {
			return true, nil
		}
		if outcome == startHerdFoundOnce || outcome == startHerdFoundParallel {
			return false, nil
		}
		snapshotRetries++
		if snapshotRetries > maxStartHerdSnapshotRetries {
			found, perr := probe(ctx)
			if perr != nil {
				return false, perr
			}
			return !found, nil
		}
	}
}
