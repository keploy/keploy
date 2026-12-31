package integrations

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

var errShapeBucketFallbackPanicked = errors.New("shape bucket shared fallback panicked")

// ShapeBucketFallbackOpts carries caller-specific identity and view options
// that distinguish exact live calls in RunShapeBucketSharedFallbackWithOpts
// and BuildShapeBucketExactFallbackKey.
type ShapeBucketFallbackOpts struct {
	LoginHash        uint64
	Database         string
	ExtraKey         string
	CurPause         int
	HasCurPause      bool
	PresentPauseOnly bool
	ExcludeOutside   bool
	// IsNothingThere reports whether a run result represents "nothing there"
	// (negative/miss proof) that may safely be shared across waiting callers
	// with the exact same live key. When nil, defaults to the zero value of R.
	// Any result for which IsNothingThere returns false is NEVER shared with
	// waiting callers so a claimed recording is never handed to two callers.
	IsNothingThere func(any) bool
}

type shapeBucketFallbackSlot[R any] struct{}

type shapeBucketFallbackCall[R any] struct {
	done          chan struct{}
	sharedNothing bool
	res           R
	err           error
	ctxCancelled  bool
}

type shapeBucketFallbackCoalescer[R any] struct {
	mu       sync.Mutex
	hooked   bool
	inFlight map[[32]byte]*shapeBucketFallbackCall[R]
}

func (fc *shapeBucketFallbackCoalescer[R]) clear() {
	fc.mu.Lock()
	fc.hooked = false
	fc.inFlight = nil
	fc.mu.Unlock()
}

func (fc *shapeBucketFallbackCoalescer[R]) armWhenRestaged(base MockMemDb) {
	fc.mu.Lock()
	if fc.hooked {
		fc.mu.Unlock()
		return
	}
	fc.hooked = true
	fc.mu.Unlock()
	WhenRestaged(base, shapeBucketFallbackSlot[R]{}, func() {
		fc.clear()
	})
}

func isFallbackNothingThere[R any](res R, pred func(any) bool) bool {
	if pred != nil {
		return pred(res)
	}
	switch v := any(res).(type) {
	case nil:
		return true
	case *models.Mock:
		return v == nil
	case string:
		return v == ""
	case bool:
		return !v
	case int:
		return v == 0
	case int64:
		return v == 0
	case uint64:
		return v == 0
	case []string:
		return len(v) == 0
	}
	rv := reflect.ValueOf(&res).Elem()
	return rv.IsZero()
}

func isContextCancelErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// RunShapeBucketSharedFallback coalesces concurrent identical fallback calls
// ONLY when the leader proves "nothing there" (zero value of R). It NEVER
// shares a non-zero result (such as a claimed recording) across callers, uses
// an exact live-value coalescing key (no lossy day-distance or canonical number
// folding), and NEVER holds an AcquireShapeScanStreamSlot while run executes.
//
// Contract for run:
//   - run manages its own store stream slot (if any); this helper holds NO
//     stream slot while calling run so nested stream acquisition can never hang.
//   - run must not recursively invoke RunShapeBucketSharedFallback on the same
//     exact key.
//   - If ctx cancels mid-run while run returns a nil error (as store streamers
//     do on early stop), ctx.Err() is recorded so surviving waiters retry
//     instead of receiving a truncated shared "nothing there".
func RunShapeBucketSharedFallback[R any](
	ctx context.Context,
	db MockMemDb,
	kind models.Kind,
	shapeKey string,
	liveSlots []ShapeBucketSlot,
	now time.Time,
	appZone *time.Location,
	stats *ShapeBucketStats,
	run func(ctx context.Context) (R, error),
) (R, bool, error) {
	return RunShapeBucketSharedFallbackWithOpts(
		ctx,
		db,
		kind,
		shapeKey,
		liveSlots,
		now,
		appZone,
		ShapeBucketFallbackOpts{},
		stats,
		run,
	)
}

// RunShapeBucketSharedFallbackWithOpts is the full-options form of
// RunShapeBucketSharedFallback, encoding login, database, pause/view flags,
// and an optional IsNothingThere predicate in the exact fallback key.
func RunShapeBucketSharedFallbackWithOpts[R any](
	ctx context.Context,
	db MockMemDb,
	kind models.Kind,
	shapeKey string,
	liveSlots []ShapeBucketSlot,
	now time.Time,
	appZone *time.Location,
	fbOpts ShapeBucketFallbackOpts,
	stats *ShapeBucketStats,
	run func(ctx context.Context) (R, error),
) (R, bool, error) {
	var zero R
	if run == nil {
		return zero, false, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return zero, false, ctx.Err()
	}
	runDirect := func() (R, bool, error) {
		if stats != nil {
			stats.FallbackPasses.Add(1)
		}
		res, err := run(ctx)
		if err == nil && isFallbackNothingThere(res, fbOpts.IsNothingThere) && ctx != nil && ctx.Err() != nil {
			err = ctx.Err()
		}
		return res, false, err
	}
	base := unwrapShapeScanBase(db)
	if base == nil || shapeBucketBypassedOn(db, base) {
		return runDirect()
	}
	raw, kept := Keep(base, shapeBucketFallbackSlot[R]{}, func() any {
		return &shapeBucketFallbackCoalescer[R]{}
	})
	if !kept {
		return runDirect()
	}
	fc, ok := raw.(*shapeBucketFallbackCoalescer[R])
	if !ok || fc == nil {
		return runDirect()
	}
	fc.armWhenRestaged(base)

	fk := BuildShapeBucketExactFallbackKey(db, kind, shapeKey, liveSlots, now, appZone, fbOpts)
	for round := 0; round <= maxShapeScanWaitRetries; round++ {
		fc.mu.Lock()
		if inFlight, exists := fc.inFlight[fk]; exists {
			fc.mu.Unlock()
			if stats != nil {
				stats.SingleflightWaits.Add(1)
			}
			if ctx != nil {
				select {
				case <-inFlight.done:
				case <-ctx.Done():
					return zero, false, ctx.Err()
				}
			} else {
				<-inFlight.done
			}
			if ctx != nil && ctx.Err() != nil {
				return zero, false, ctx.Err()
			}
			if inFlight.err != nil {
				if inFlight.ctxCancelled {
					// Leader's own ctx ended while this waiter is still alive:
					// retry so a healthy waiter can lead.
					continue
				}
				// Real non-cancellation error from the leader: return it
				// directly instead of launching 200 independent failing passes.
				return zero, false, inFlight.err
			}
			if inFlight.sharedNothing {
				return inFlight.res, true, nil
			}
			// Leader found a non-empty result (e.g. claimed a recording).
			// NEVER share a recording across callers: run directly so this
			// caller finds and claims its own distinct recording.
			return runDirect()
		}
		call := &shapeBucketFallbackCall[R]{done: make(chan struct{})}
		if fc.inFlight == nil {
			fc.inFlight = make(map[[32]byte]*shapeBucketFallbackCall[R], 4)
		}
		fc.inFlight[fk] = call
		fc.mu.Unlock()

		var (
			res       R
			err       error
			published bool
		)
		func() {
			defer func() {
				if !published {
					fc.mu.Lock()
					if fc.inFlight != nil && fc.inFlight[fk] == call {
						delete(fc.inFlight, fk)
					}
					if call.err == nil {
						call.err = errShapeBucketFallbackPanicked
					}
					fc.mu.Unlock()
					close(call.done)
				}
			}()
			// Intentionally hold NO AcquireShapeScanStreamSlot while run(ctx)
			// executes so a parser walk that takes a stream slot cannot hang.
			if stats != nil {
				stats.FallbackPasses.Add(1)
			}
			res, err = run(ctx)
			nothingThere := err == nil && isFallbackNothingThere(res, fbOpts.IsNothingThere)
			if err == nil && nothingThere && ctx != nil && ctx.Err() != nil {
				err = ctx.Err()
				nothingThere = false
			}
			fc.mu.Lock()
			if nothingThere {
				call.sharedNothing = true
				call.res = res
			}
			call.err = err
			call.ctxCancelled = err != nil && isContextCancelErr(err)
			if fc.inFlight != nil && fc.inFlight[fk] == call {
				delete(fc.inFlight, fk)
			}
			published = true
			fc.mu.Unlock()
			close(call.done)
		}()
		return res, false, err
	}
	return runDirect()
}

func writeLenPrefixedBytes(h interface{ Write([]byte) (int, error) }, s string) {
	var lbuf [4]byte
	binary.LittleEndian.PutUint32(lbuf[:], uint32(len(s)))
	_, _ = h.Write(lbuf[:])
	if len(s) > 0 {
		_, _ = h.Write([]byte(s))
	}
}

func writeFallbackViewCoords(h interface{ Write([]byte) (int, error) }, db, base MockMemDb, kind models.Kind, shapeKey string, now time.Time, appZone *time.Location) {
	writeLenPrefixedBytes(h, string(kind))
	writeLenPrefixedBytes(h, shapeKey)
	writeLenPrefixedBytes(h, DynamicScopeKeyOf(db))
	writeLenPrefixedBytes(h, appZoneValueKey(appZone, now))

	recGen, hasRec := RecordedSetGenOf(db)
	if (!hasRec || recGen == 0) && base != nil && base != db {
		recGen, hasRec = RecordedSetGenOf(base)
	}
	stageEpoch, hasEpoch := StagingEpochOf(db)
	if (!hasEpoch || stageEpoch == 0) && base != nil && base != db {
		stageEpoch, hasEpoch = StagingEpochOf(base)
	}
	stageGen, hasStage, outsideRev, hasOutRev := captureShapeScanKindCoords(db, kind, true)
	curPause, _, hasPause := CurrentPauseIndex(db)
	var ws, we int64
	if db != nil {
		s, e := db.CurrentTestWindow()
		if !s.IsZero() {
			ws = s.UnixNano()
		}
		if !e.IsZero() {
			we = e.UnixNano()
		}
	}
	var pbuf [84]byte
	binary.LittleEndian.PutUint64(pbuf[0:8], recGen)
	binary.LittleEndian.PutUint64(pbuf[8:16], models.MockRulesGeneration())
	binary.LittleEndian.PutUint64(pbuf[16:24], stageEpoch)
	binary.LittleEndian.PutUint64(pbuf[24:32], stageGen)
	binary.LittleEndian.PutUint64(pbuf[32:40], outsideRev)
	binary.LittleEndian.PutUint64(pbuf[40:48], uint64(ws))
	binary.LittleEndian.PutUint64(pbuf[48:56], uint64(we))
	binary.LittleEndian.PutUint32(pbuf[56:60], uint32(curPause))
	if hasPause {
		pbuf[60] = 1
	}
	if hasRec {
		pbuf[61] |= 1
	}
	if hasEpoch {
		pbuf[61] |= 2
	}
	if hasStage {
		pbuf[61] |= 4
	}
	if hasOutRev {
		pbuf[61] |= 8
	}
	if sv, ok := SequenceViewOf(db); ok && sv.Test != "" {
		pbuf[62] = 1
		writeLenPrefixedBytes(h, sv.Test)
	}
	if OutsideTestView(db) {
		pbuf[63] = 1
	}
	if MarkCallRound(db).BeforeFirstTest() {
		pbuf[64] = 1
	}
	nowDay := int32(0)
	utcDay := int32(0)
	nowQuarter := int64(0)
	if !now.IsZero() {
		nowDay = dayEpochInLoc(now, appZone)
		utcDay = utcDayEpoch(now)
		nowQuarter = now.UTC().Unix() / shapeBucketDateQuarterSeconds
	}
	binary.LittleEndian.PutUint32(pbuf[68:72], uint32(nowDay))
	binary.LittleEndian.PutUint32(pbuf[72:76], uint32(utcDay))
	binary.LittleEndian.PutUint64(pbuf[76:84], uint64(nowQuarter))
	_, _ = h.Write(pbuf[:84])
}

// BuildShapeBucketExactFallbackKey builds a collision-free SHA-256 key over the
// exact view coordinates, caller options (login, database, pause/view flags),
// replay clock 15-minute bucket, and EVERY live slot's exact field name, class,
// flags, length, and raw value bytes. It never folds numbers or day distances,
// so two distinct live calls never collide onto the same key.
func BuildShapeBucketExactFallbackKey(
	db MockMemDb,
	kind models.Kind,
	shapeKey string,
	liveSlots []ShapeBucketSlot,
	now time.Time,
	appZone *time.Location,
	fbOpts ShapeBucketFallbackOpts,
) [32]byte {
	base := unwrapShapeScanBase(db)
	h := sha256.New()
	writeFallbackViewCoords(h, db, base, kind, shapeKey, now, appZone)

	var obuf [16]byte
	binary.LittleEndian.PutUint64(obuf[0:8], fbOpts.LoginHash)
	binary.LittleEndian.PutUint32(obuf[8:12], uint32(fbOpts.CurPause))
	if fbOpts.HasCurPause {
		obuf[12] |= 1
	}
	if fbOpts.PresentPauseOnly {
		obuf[12] |= 2
	}
	if fbOpts.ExcludeOutside {
		obuf[12] |= 4
	}
	_, _ = h.Write(obuf[:])
	writeLenPrefixedBytes(h, fbOpts.Database)
	writeLenPrefixedBytes(h, fbOpts.ExtraKey)

	var nbuf [4]byte
	binary.LittleEndian.PutUint32(nbuf[:], uint32(len(liveSlots)))
	_, _ = h.Write(nbuf[:])
	var meta [2]byte
	for _, sl := range liveSlots {
		writeLenPrefixedBytes(h, sl.FieldName)
		meta[0] = byte(sl.Class)
		meta[1] = 0
		if sl.IsNullOrAbsent {
			meta[1] |= 1
		}
		if sl.CaseInsensitive {
			meta[1] |= 2
		}
		if sl.TrimBlank {
			meta[1] |= 4
		}
		_, _ = h.Write(meta[:])
		writeLenPrefixedBytes(h, sl.Value)
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func buildFallbackViewShapeKey(db, base MockMemDb, kind models.Kind, shapeKey, viewTag string, now time.Time, appZone *time.Location) [32]byte {
	h := sha256.New()
	writeFallbackViewCoords(h, db, base, kind, shapeKey, now, appZone)
	writeLenPrefixedBytes(h, viewTag)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// ShapeBucketBatchMatchResult holds the read-only candidate names discovered
// for one caller during RunShapeBucketBatchedFallback. It NEVER carries a
// claimed *models.Mock; each caller claims its own recording afterward.
type ShapeBucketBatchMatchResult struct {
	CandidateNames []string
	NothingThere   bool
	SharedPass     bool
}

type shapeBucketBatchSlot struct{}

type shapeBucketFactKey struct {
	typ  reflect.Type
	fnPC uintptr
}

type shapeBucketBatchWaiter struct {
	exactLiveKey [32]byte
	factKey      shapeBucketFactKey
	extractFacts func(m *models.Mock) any
	match        func(m *models.Mock, facts any, hasFacts bool) bool
	mu           sync.Mutex // synchronizes cancel vs safeBatchMatch so match NEVER runs post-return
	cancelled    atomic.Bool
	names        []string
	predErr      error
}

func (w *shapeBucketBatchWaiter) markCancelled() {
	w.mu.Lock()
	w.cancelled.Store(true)
	w.mu.Unlock()
}

func (w *shapeBucketBatchWaiter) safeExtract(m *models.Mock) (facts any, ok bool, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cancelled.Load() || w.extractFacts == nil {
		return nil, false, nil
	}
	defer func() {
		if r := recover(); r != nil {
			facts = nil
			ok = false
			err = errShapeBucketFallbackPanicked
		}
	}()
	return w.extractFacts(m), true, nil
}

func (w *shapeBucketBatchWaiter) safeMatch(m *models.Mock, facts any, hasFacts bool) (matched bool, skipped bool, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cancelled.Load() {
		return false, true, nil
	}
	defer func() {
		if r := recover(); r != nil {
			matched = false
			err = errShapeBucketFallbackPanicked
		}
	}()
	return w.match(m, facts, hasFacts), false, nil
}

type shapeBucketBatchWave struct {
	runCh       chan struct{}
	done        chan struct{}
	claimed     bool
	handedOff   bool
	liveWaiters int
	waiters     []*shapeBucketBatchWaiter
	err         error
	ctxErr      bool
}

type shapeBucketBatchViewState struct {
	active  bool
	pending *shapeBucketBatchWave
}

type shapeBucketBatcher struct {
	mu     sync.Mutex
	hooked bool
	views  map[[32]byte]*shapeBucketBatchViewState
}

func (b *shapeBucketBatcher) clear() {
	b.mu.Lock()
	b.hooked = false
	b.views = nil
	b.mu.Unlock()
}

func (b *shapeBucketBatcher) armWhenRestaged(base MockMemDb) {
	b.mu.Lock()
	if b.hooked {
		b.mu.Unlock()
		return
	}
	b.hooked = true
	b.mu.Unlock()
	WhenRestaged(base, shapeBucketBatchSlot{}, func() {
		b.clear()
	})
}

func safeBatchMatch(fn func(*models.Mock, any, bool) bool, m *models.Mock, facts any, hasFacts bool) (matched bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			matched = false
			err = errShapeBucketFallbackPanicked
		}
	}()
	return fn(m, facts, hasFacts), nil
}

func safeBatchExtract(fn func(*models.Mock) any, m *models.Mock) (facts any, err error) {
	defer func() {
		if r := recover(); r != nil {
			facts = nil
			err = errShapeBucketFallbackPanicked
		}
	}()
	return fn(m), nil
}

// RunShapeBucketBatchedFallbackWithFacts is the once-per-recording companion to
// RunShapeBucketBatchedFallback: inside each wave, extractFacts(m) runs ONCE
// per streamed recording m (never W times for W concurrent waiters), and every
// waiter's match(m, facts) reads those precomputed recording-only facts.
func RunShapeBucketBatchedFallbackWithFacts[F any](
	ctx context.Context,
	db MockMemDb,
	kind models.Kind,
	shapeKey string,
	viewTag string,
	exactLiveKey [32]byte,
	now time.Time,
	appZone *time.Location,
	stats *ShapeBucketStats,
	stream func(ctx context.Context, visit func(m *models.Mock) bool) error,
	extractFacts func(m *models.Mock) F,
	match func(m *models.Mock, facts F) bool,
) (ShapeBucketBatchMatchResult, error) {
	if stream == nil || match == nil {
		return ShapeBucketBatchMatchResult{}, nil
	}
	var (
		factKey    shapeBucketFactKey
		extractAny func(m *models.Mock) any
	)
	if extractFacts != nil {
		factKey = shapeBucketFactKey{
			typ:  reflect.TypeOf((*F)(nil)).Elem(),
			fnPC: reflect.ValueOf(extractFacts).Pointer(),
		}
		extractAny = func(m *models.Mock) any {
			return extractFacts(m)
		}
	}
	matchAny := func(m *models.Mock, raw any, hasFacts bool) bool {
		var f F
		if hasFacts {
			if raw != nil {
				if typed, ok := raw.(F); ok {
					f = typed
				} else if extractFacts != nil {
					f = extractFacts(m)
				}
			}
		} else if extractFacts != nil {
			f = extractFacts(m)
		}
		return match(m, f)
	}
	return runShapeBucketBatchedFallbackInternal(
		ctx, db, kind, shapeKey, viewTag, exactLiveKey, now, appZone, stats,
		stream, factKey, extractAny, matchAny,
	)
}

// RunShapeBucketBatchedFallback serves ALL waiting callers for the same
// (db, kind, shapeKey, viewTag, view) in ONE shared read-only streaming pass
// even when every waiting caller carries DIFFERENT live values (e.g. 200
// concurrent callers with 200 different never-recorded e-mails on an
// over-limit index).
//
// Invariants:
//   - Never shares a claimed recording: returns ONLY read-only CandidateNames
//     (copied per caller) or NothingThere=true when zero recordings matched.
//   - Evaluates each caller's own exact predicate match(m) without lossy value
//     hashing (deduplicating only non-zero identical exactLiveKey waiters).
//   - Never invokes a cancelled caller's match(m) after returning ctx.Err().
//   - If the leader's ctx cancels mid-stream (even when stream returns nil on
//     early stop), never publishes truncated NothingThere to surviving waiters.
//   - Holds NO AcquireShapeScanStreamSlot while stream or match runs so a
//     caller's stream that acquires a slot can never deadlock.
func RunShapeBucketBatchedFallback(
	ctx context.Context,
	db MockMemDb,
	kind models.Kind,
	shapeKey string,
	viewTag string,
	exactLiveKey [32]byte,
	now time.Time,
	appZone *time.Location,
	stats *ShapeBucketStats,
	stream func(ctx context.Context, visit func(m *models.Mock) bool) error,
	match func(m *models.Mock) bool,
) (ShapeBucketBatchMatchResult, error) {
	if stream == nil || match == nil {
		return ShapeBucketBatchMatchResult{}, nil
	}
	return runShapeBucketBatchedFallbackInternal(
		ctx, db, kind, shapeKey, viewTag, exactLiveKey, now, appZone, stats,
		stream, shapeBucketFactKey{}, nil, func(m *models.Mock, _ any, _ bool) bool { return match(m) },
	)
}

func runShapeBucketBatchedFallbackInternal(
	ctx context.Context,
	db MockMemDb,
	kind models.Kind,
	shapeKey string,
	viewTag string,
	exactLiveKey [32]byte,
	now time.Time,
	appZone *time.Location,
	stats *ShapeBucketStats,
	stream func(ctx context.Context, visit func(m *models.Mock) bool) error,
	factKey shapeBucketFactKey,
	extractFacts func(m *models.Mock) any,
	match func(m *models.Mock, facts any, hasFacts bool) bool,
) (ShapeBucketBatchMatchResult, error) {
	if stream == nil || match == nil {
		return ShapeBucketBatchMatchResult{}, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return ShapeBucketBatchMatchResult{}, ctx.Err()
	}

	runDirect := func() (ShapeBucketBatchMatchResult, error) {
		if stats != nil {
			stats.FallbackPasses.Add(1)
		}
		var names []string
		var predErr error
		err := stream(ctx, func(m *models.Mock) bool {
			if ctx != nil && ctx.Err() != nil {
				return false
			}
			if m == nil {
				return true
			}
			var facts any
			hasFacts := false
			if extractFacts != nil {
				f, eErr := safeBatchExtract(extractFacts, m)
				if eErr != nil {
					predErr = eErr
					return false
				}
				facts = f
				hasFacts = true
			}
			ok, perr := safeBatchMatch(match, m, facts, hasFacts)
			if perr != nil {
				predErr = perr
				return false
			}
			if ok {
				names = append(names, m.Name)
			}
			return true
		})
		if err == nil && ctx != nil && ctx.Err() != nil {
			err = ctx.Err()
		}
		if err != nil {
			return ShapeBucketBatchMatchResult{}, err
		}
		if predErr != nil {
			return ShapeBucketBatchMatchResult{}, predErr
		}
		return ShapeBucketBatchMatchResult{
			CandidateNames: names,
			NothingThere:   len(names) == 0,
			SharedPass:     false,
		}, nil
	}

	base := unwrapShapeScanBase(db)
	if base == nil || shapeBucketBypassedOn(db, base) {
		return runDirect()
	}
	raw, kept := Keep(base, shapeBucketBatchSlot{}, func() any {
		return &shapeBucketBatcher{}
	})
	if !kept {
		return runDirect()
	}
	b, ok := raw.(*shapeBucketBatcher)
	if !ok || b == nil {
		return runDirect()
	}
	b.armWhenRestaged(base)

	vk := buildFallbackViewShapeKey(db, base, kind, shapeKey, viewTag, now, appZone)

	for round := 0; round <= maxShapeScanWaitRetries; round++ {
		if ctx != nil && ctx.Err() != nil {
			return ShapeBucketBatchMatchResult{}, ctx.Err()
		}
		w := &shapeBucketBatchWaiter{
			exactLiveKey: exactLiveKey,
			factKey:      factKey,
			extractFacts: extractFacts,
			match:        match,
		}

		b.mu.Lock()
		if b.views == nil {
			b.views = make(map[[32]byte]*shapeBucketBatchViewState, 4)
		}
		vs := b.views[vk]
		if vs == nil {
			vs = &shapeBucketBatchViewState{}
			b.views[vk] = vs
		}

		var (
			wave   *shapeBucketBatchWave
			isLead bool
		)
		if !vs.active {
			vs.active = true
			wave = &shapeBucketBatchWave{
				done:        make(chan struct{}),
				claimed:     true,
				handedOff:   true,
				liveWaiters: 1,
				waiters:     []*shapeBucketBatchWaiter{w},
			}
			isLead = true
			b.mu.Unlock()
		} else {
			if vs.pending == nil {
				vs.pending = &shapeBucketBatchWave{
					runCh: make(chan struct{}),
					done:  make(chan struct{}),
				}
			}
			wave = vs.pending
			wave.waiters = append(wave.waiters, w)
			wave.liveWaiters++
			b.mu.Unlock()

			if stats != nil {
				stats.SingleflightWaits.Add(1)
			}
			cancelledBeforeStart := false
			if ctx != nil {
				select {
				case <-wave.runCh:
				case <-ctx.Done():
					cancelledBeforeStart = true
				}
			} else {
				<-wave.runCh
			}
			if cancelledBeforeStart || (ctx != nil && ctx.Err() != nil) {
				w.markCancelled()
				b.releaseCancelledBatchWaiter(vs, wave)
				if ctx != nil {
					return ShapeBucketBatchMatchResult{}, ctx.Err()
				}
				return ShapeBucketBatchMatchResult{}, context.Canceled
			}

			b.mu.Lock()
			if !wave.claimed {
				wave.claimed = true
				isLead = true
			}
			b.mu.Unlock()
		}

		if isLead {
			b.executeWave(ctx, vs, wave, stats, stream)
		} else {
			if ctx != nil {
				select {
				case <-wave.done:
				case <-ctx.Done():
					w.markCancelled()
					return ShapeBucketBatchMatchResult{}, ctx.Err()
				}
			} else {
				<-wave.done
			}
		}

		if ctx != nil && ctx.Err() != nil {
			return ShapeBucketBatchMatchResult{}, ctx.Err()
		}
		if wave.err != nil {
			if wave.ctxErr && !isLead {
				// Leader's own ctx cancelled while this waiter is still alive:
				// retry so a surviving waiter can lead.
				continue
			}
			return ShapeBucketBatchMatchResult{}, wave.err
		}
		if w.predErr != nil {
			return ShapeBucketBatchMatchResult{}, w.predErr
		}
		var namesCopy []string
		if len(w.names) > 0 {
			namesCopy = append([]string(nil), w.names...)
		}
		return ShapeBucketBatchMatchResult{
			CandidateNames: namesCopy,
			NothingThere:   len(namesCopy) == 0,
			SharedPass:     len(wave.waiters) > 1,
		}, nil
	}
	return runDirect()
}

func (b *shapeBucketBatcher) promoteNextLocked(vs *shapeBucketBatchViewState) *shapeBucketBatchWave {
	if vs.pending != nil && vs.pending.liveWaiters > 0 {
		next := vs.pending
		vs.pending = nil
		next.handedOff = true
		vs.active = true
		return next
	}
	vs.pending = nil
	vs.active = false
	return nil
}

func (b *shapeBucketBatcher) releaseCancelledBatchWaiter(vs *shapeBucketBatchViewState, wave *shapeBucketBatchWave) {
	b.mu.Lock()
	if wave.liveWaiters > 0 {
		wave.liveWaiters--
	}
	var next *shapeBucketBatchWave
	if wave.liveWaiters == 0 && wave.handedOff && !wave.claimed {
		wave.claimed = true
		next = b.promoteNextLocked(vs)
	}
	b.mu.Unlock()
	if next != nil {
		close(next.runCh)
	}
}

func (b *shapeBucketBatcher) executeWave(
	ctx context.Context,
	vs *shapeBucketBatchViewState,
	wave *shapeBucketBatchWave,
	stats *ShapeBucketStats,
	stream func(ctx context.Context, visit func(m *models.Mock) bool) error,
) {
	completed := false
	defer func() {
		b.mu.Lock()
		if !completed {
			wave.err = errShapeBucketFallbackPanicked
		}
		next := b.promoteNextLocked(vs)
		b.mu.Unlock()
		close(wave.done)
		if next != nil {
			close(next.runCh)
		}
	}()

	type groupDedupKey struct {
		live [32]byte
		fact shapeBucketFactKey
	}
	type uniqueGroup struct {
		key     [32]byte
		factKey shapeBucketFactKey
		waiters []*shapeBucketBatchWaiter
		names   []string
		predErr error
	}
	var (
		zeroKey     [32]byte
		zeroFactKey shapeBucketFactKey
	)
	byKey := make(map[groupDedupKey]int, len(wave.waiters))
	groups := make([]uniqueGroup, 0, len(wave.waiters))
	var extractOrder []shapeBucketFactKey
	extractByKey := make(map[shapeBucketFactKey][]*shapeBucketBatchWaiter, 2)
	for _, w := range wave.waiters {
		if w.cancelled.Load() {
			continue
		}
		if w.extractFacts != nil && w.factKey != zeroFactKey {
			if _, exists := extractByKey[w.factKey]; !exists {
				extractOrder = append(extractOrder, w.factKey)
			}
			extractByKey[w.factKey] = append(extractByKey[w.factKey], w)
		}
		if w.exactLiveKey != zeroKey {
			dk := groupDedupKey{live: w.exactLiveKey, fact: w.factKey}
			if idx, ok := byKey[dk]; ok {
				groups[idx].waiters = append(groups[idx].waiters, w)
				continue
			}
			byKey[dk] = len(groups)
		}
		groups = append(groups, uniqueGroup{
			key:     w.exactLiveKey,
			factKey: w.factKey,
			waiters: []*shapeBucketBatchWaiter{w},
		})
	}

	if stats != nil {
		stats.FallbackPasses.Add(1)
	}
	type extractedFact struct {
		val any
		ok  bool
	}
	failedFactKeys := make(map[shapeBucketFactKey]error)
	// Hold NO AcquireShapeScanStreamSlot across stream/match (B10/SBI-9).
	streamErr := stream(ctx, func(m *models.Mock) bool {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		if m == nil {
			return true
		}
		var perKeyFacts map[shapeBucketFactKey]extractedFact
		if len(extractOrder) > 0 {
			perKeyFacts = make(map[shapeBucketFactKey]extractedFact, len(extractOrder))
			for _, fk := range extractOrder {
				if _, failed := failedFactKeys[fk]; failed {
					continue
				}
				for _, ew := range extractByKey[fk] {
					if ew.cancelled.Load() {
						continue
					}
					f, extracted, eErr := ew.safeExtract(m)
					if eErr != nil {
						failedFactKeys[fk] = eErr
						for gi := range groups {
							if groups[gi].factKey == fk && groups[gi].predErr == nil {
								groups[gi].predErr = eErr
							}
						}
						break
					}
					if extracted {
						perKeyFacts[fk] = extractedFact{val: f, ok: true}
						break
					}
				}
			}
		}
		for gi := range groups {
			g := &groups[gi]
			if g.predErr != nil {
				continue
			}
			var (
				facts    any
				hasFacts bool
			)
			if g.factKey != zeroFactKey && perKeyFacts != nil {
				if ef, ok := perKeyFacts[g.factKey]; ok {
					facts = ef.val
					hasFacts = ef.ok
				}
			}
			for _, w := range g.waiters {
				if w.cancelled.Load() {
					continue
				}
				ok, skipped, perr := w.safeMatch(m, facts, hasFacts)
				if skipped {
					continue
				}
				if perr != nil {
					g.predErr = perr
					break
				}
				if ok {
					g.names = append(g.names, m.Name)
				}
				break
			}
		}
		return true
	})

	// If the leader's ctx cancelled mid-stream, many stream implementations
	// stop early and return nil. Never publish truncated NothingThere to
	// surviving waiters: record ctx.Err() so surviving waiters retry cleanly.
	if streamErr == nil && ctx != nil && ctx.Err() != nil {
		streamErr = ctx.Err()
	}
	if streamErr != nil {
		wave.err = streamErr
		wave.ctxErr = isContextCancelErr(streamErr)
		completed = true
		return
	}
	for gi := range groups {
		g := &groups[gi]
		for _, w := range g.waiters {
			w.predErr = g.predErr
			if g.predErr == nil && len(g.names) > 0 {
				w.names = g.names
			}
		}
	}
	completed = true
}
