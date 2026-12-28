package integrations

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

type shapeBucketFallbackSlot[R any] struct{}

type shapeBucketFallbackCall[R any] struct {
	done chan struct{}
	res  R
	err  error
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

// RunShapeBucketSharedFallback runs a singleflight-coalesced fallback pass when
// a ShapeBucketIndex was truncated (Condition d), ensuring 200 concurrent
// callers with the same (kind, shape, live-day-distance, view) share ONE pass
// bounded by AcquireShapeScanStreamSlot instead of 200 concurrent walks. Never
// caches results across calls and never puts a pointer in the coalescing key.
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
	var zero R
	if run == nil {
		return zero, false, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return zero, false, ctx.Err()
	}
	base := unwrapShapeScanBase(db)
	if base == nil {
		res, err := run(ctx)
		return res, false, err
	}
	raw, kept := Keep(base, shapeBucketFallbackSlot[R]{}, func() any {
		return &shapeBucketFallbackCoalescer[R]{}
	})
	if !kept {
		res, err := run(ctx)
		return res, false, err
	}
	fc, ok := raw.(*shapeBucketFallbackCoalescer[R])
	if !ok || fc == nil {
		res, err := run(ctx)
		return res, false, err
	}
	fc.armWhenRestaged(base)

	fk := buildFallbackCoalesceKey(db, base, kind, shapeKey, liveSlots, now, appZone)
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
				// Do not poison healthy waiters with a cancelled/errored leader;
				// retry so a healthy waiter can lead.
				continue
			}
			return inFlight.res, true, nil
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
						call.err = context.Canceled
					}
					fc.mu.Unlock()
					close(call.done)
				}
			}()
			rel, acquired := AcquireShapeScanStreamSlot(ctx, db, kind, shapeBucketFallbackSlots)
			if !acquired {
				err = ctx.Err()
				call.err = err
				return
			}
			defer rel()
			if stats != nil {
				stats.FallbackPasses.Add(1)
			}
			res, err = run(ctx)
			fc.mu.Lock()
			call.res = res
			call.err = err
			if fc.inFlight != nil && fc.inFlight[fk] == call {
				delete(fc.inFlight, fk)
			}
			published = true
			fc.mu.Unlock()
			close(call.done)
		}()
		return res, false, err
	}
	rel, acquired := AcquireShapeScanStreamSlot(ctx, db, kind, shapeBucketFallbackSlots)
	if !acquired {
		return zero, false, ctx.Err()
	}
	defer rel()
	if stats != nil {
		stats.FallbackPasses.Add(1)
	}
	res, err := run(ctx)
	return res, false, err
}

func buildFallbackCoalesceKey(db, base MockMemDb, kind models.Kind, shapeKey string, liveSlots []ShapeBucketSlot, now time.Time, appZone *time.Location) [32]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(kind))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(shapeKey))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(DynamicScopeKeyOf(db)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(appZoneValueKey(appZone, now)))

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
	var pbuf [76]byte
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
		_, _ = h.Write([]byte(sv.Test))
	}
	if OutsideTestView(db) {
		pbuf[63] = 1
	}
	if MarkCallRound(db).BeforeFirstTest() {
		pbuf[64] = 1
	}
	nowDay := int32(0)
	utcDay := int32(0)
	if !now.IsZero() {
		nowDay = dayEpochInLoc(now, appZone)
		utcDay = utcDayEpoch(now)
	}
	binary.LittleEndian.PutUint32(pbuf[68:72], uint32(nowDay))
	binary.LittleEndian.PutUint32(pbuf[72:76], uint32(utcDay))
	_, _ = h.Write(pbuf[:76])

	var sbuf [12]byte
	for _, sl := range liveSlots {
		if sl.Class == ShapeBucketSlotDate || shapeBucketValueHasDateHint(strings.TrimSpace(sl.Value)) {
			pd := ParseShapeBucketDate(sl.Value, 0)
			sbuf[0] = 'D'
			sbuf[1] = pd.Kind
			sbuf[2] = pd.FormatTag
			binary.LittleEndian.PutUint32(sbuf[4:8], uint32(pd.DayEpoch-nowDay))
			_, _ = h.Write(sbuf[:8])
			continue
		}
		if hv, ok := CanonicalShapeBucketHash(sl); ok {
			sbuf[0] = 'V'
			binary.LittleEndian.PutUint64(sbuf[4:12], hv)
			_, _ = h.Write(sbuf[:12])
		} else {
			_, _ = h.Write([]byte{'X', 0})
			_, _ = h.Write([]byte(sl.Value))
		}
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}
