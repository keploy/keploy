package integrations

import (
	"context"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

type learnSetCacheKeepSlot struct{}

type integrationsLearnSetStore struct {
	base MockMemDb
}

func (s integrationsLearnSetStore) RecordedSetGen() (uint64, bool) {
	return RecordedSetGenOf(s.base)
}

func (s integrationsLearnSetStore) StagingEpoch() (uint64, bool) {
	return StagingEpochOf(s.base)
}

func (s integrationsLearnSetStore) RulesGen() uint64 {
	return models.MockRulesGeneration()
}

func (s integrationsLearnSetStore) KeptGen(gen uint64) bool {
	return KeptGeneration(gen)
}

func (s integrationsLearnSetStore) WhenRestaged(slot any, release func()) bool {
	return WhenRestaged(s.base, slot, release)
}

// LearnSetCacheFor returns the single per-store mocknoise.LearnSetCache kept
// on the root store beneath db, or nil if db cannot retain store-scoped state.
func LearnSetCacheFor(db MockMemDb) *mocknoise.LearnSetCache {
	base := unwrapShapeScanBase(db)
	if base == nil {
		return nil
	}
	raw, kept := Keep(base, learnSetCacheKeepSlot{}, func() any {
		return mocknoise.NewLearnSetCache(integrationsLearnSetStore{base: base})
	})
	if !kept {
		return nil
	}
	cache, ok := raw.(*mocknoise.LearnSetCache)
	if !ok {
		return nil
	}
	return cache
}

// InspectLearnSetCacheStats returns read-only diagnostics for the store-scoped
// LearnSetCache attached beneath db.
func InspectLearnSetCacheStats(db MockMemDb) mocknoise.LearnSetCacheStats {
	cache := LearnSetCacheFor(db)
	if cache == nil {
		return mocknoise.LearnSetCacheStats{}
	}
	return cache.Stats()
}

// LoadLearnSetForKind loads and caches the immutable whole-set learning
// snapshot for key on the root store beneath db. Straggling heldScopes from an
// older set, drifted staging epochs, or elsewhere views run an uncached direct
// load so they never read or wipe the live set's cache.
func LoadLearnSetForKind(
	ctx context.Context,
	db MockMemDb,
	key mocknoise.LearnSetCacheKey,
	load mocknoise.LearnSetLoader,
) (*mocknoise.LearnSetSnapshot, bool, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if load == nil || (key.Kind == "" && key.Namespace == "") {
		return nil, false, nil
	}
	base := unwrapShapeScanBase(db)
	if base == nil {
		return mocknoise.LoadLearnSetUncached(ctx, load)
	}
	callRec, hasCallRec := RecordedSetGenOf(db)
	callEpoch, hasCallEpoch := StagingEpochOf(db)
	if (hasCallRec && (callRec == 0 || callRec == RestagedGeneration)) ||
		(hasCallEpoch && (callEpoch == 0 || callEpoch == RestagedGeneration)) {
		return nil, false, nil
	}
	if (hasCallRec && !KeptGeneration(callRec)) || (hasCallEpoch && !KeptGeneration(callEpoch)) {
		return mocknoise.LoadLearnSetUncached(ctx, load)
	}
	if hasCallRec && callRec != 0 {
		if baseRec, hasBaseRec := RecordedSetGenOf(base); hasBaseRec && baseRec != 0 && callRec != baseRec {
			return mocknoise.LoadLearnSetUncached(ctx, load)
		}
	}
	if hasCallEpoch && callEpoch != 0 {
		if baseEpoch, hasBaseEpoch := StagingEpochOf(base); hasBaseEpoch && baseEpoch != 0 && callEpoch != baseEpoch {
			return mocknoise.LoadLearnSetUncached(ctx, load)
		}
	}
	cache := LearnSetCacheFor(base)
	if cache == nil {
		return mocknoise.LoadLearnSetUncached(ctx, load)
	}
	var pinnedRecGen uint64
	if db != base && hasCallRec && callRec != 0 {
		pinnedRecGen = callRec
	}
	return cache.GetOrLoadForSet(ctx, pinnedRecGen, key, load)
}

func unwrapLiveLearnSetTarget(db MockMemDb) (target MockMemDb, pinnedRecGen uint64) {
	if db == nil {
		return nil, 0
	}
	base := unwrapShapeScanBase(db)
	if base == nil || base == db {
		return db, 0
	}
	callRec, hasCallRec := RecordedSetGenOf(db)
	callEpoch, hasCallEpoch := StagingEpochOf(db)
	if (hasCallRec && (callRec == 0 || !KeptGeneration(callRec))) ||
		(hasCallEpoch && (callEpoch == 0 || !KeptGeneration(callEpoch))) {
		return db, 0
	}
	if hasCallRec && callRec != 0 {
		if baseRec, hasBaseRec := RecordedSetGenOf(base); hasBaseRec && baseRec != 0 && callRec != baseRec {
			return db, 0
		}
	}
	if hasCallEpoch && callEpoch != 0 {
		if baseEpoch, hasBaseEpoch := StagingEpochOf(base); hasBaseEpoch && baseEpoch != 0 && callEpoch != baseEpoch {
			return db, 0
		}
	}
	// Bind live-set loaders to the root store so a detached singleflight leader
	// never retains or races on Caller 1's per-call heldScope across mid-set
	// window slides, while pinning pinnedRecGen so Set 1 -> Set 2 fails closed.
	return base, callRec
}

// RangeAllRecordedSetLoader builds a mocknoise.LearnSetLoader that scans every
// recording in the current test set (off-heap, masked, used, pause, session,
// and startup) via RangeAllRecordedSetRequestsOnly, filtering by kind (when
// non-empty) and optional accept predicate. Projects each accepted mock to its
// request/metadata half mid-scan and enforces per-key mock count and byte caps
// while loading, stopping early with mocknoise.ErrLearnSetTooLarge so oversized
// sets never buffer unbounded mocks or rescan on subsequent calls. Any ctx
// cancellation, incomplete walk, load error, or nil mock fails closed so
// nothing partial is cached.
func RangeAllRecordedSetLoader(
	db MockMemDb,
	kind models.Kind,
	accept func(*models.Mock) bool,
) mocknoise.LearnSetLoader {
	target, pinnedRecGen := unwrapLiveLearnSetTarget(db)
	return func(ctx context.Context) ([]*models.Mock, bool, error) {
		if ctx != nil && ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if target == nil {
			return nil, false, nil
		}
		if pinnedRecGen != 0 {
			if curRec, okRec := RecordedSetGenOf(target); !okRec || curRec != pinnedRecGen || !KeptGeneration(curRec) {
				return nil, false, nil
			}
		}
		var out []*models.Mock
		var loadErr error
		tooLarge := false
		totalBytes := int64(mocknoise.LearnSetEntryBaseBytes)
		whole, err := RangeAllRecordedSetRequestsOnly(target, func(_ string, load func() (*models.Mock, error)) bool {
			if ctx != nil && ctx.Err() != nil {
				loadErr = ctx.Err()
				return false
			}
			if load == nil {
				loadErr = mocknoise.ErrLearnSetNilMock
				return false
			}
			m, errLoad := load()
			if errLoad != nil {
				loadErr = errLoad
				return false
			}
			if m == nil {
				loadErr = mocknoise.ErrLearnSetNilMock
				return false
			}
			if kind != "" && m.Kind != kind {
				return true
			}
			if accept != nil && !accept(m) {
				return true
			}
			if len(out)+1 > mocknoise.DefaultLearnSetMaxMocksPerKey {
				tooLarge = true
				out = nil
				return false
			}
			pm := mocknoise.ProjectLearnSetMock(m)
			totalBytes += mocknoise.EstimateLearnSetMockBytes(pm)
			if totalBytes > mocknoise.DefaultLearnSetMaxBytesPerKey || totalBytes > mocknoise.DefaultLearnSetMaxTotalBytes {
				tooLarge = true
				out = nil
				return false
			}
			out = append(out, pm)
			return true
		})
		if err != nil {
			return nil, false, err
		}
		if loadErr != nil {
			return nil, false, loadErr
		}
		if ctx != nil && ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if pinnedRecGen != 0 {
			if curRec, okRec := RecordedSetGenOf(target); !okRec || curRec != pinnedRecGen || !KeptGeneration(curRec) {
				return nil, false, nil
			}
		}
		if tooLarge {
			return nil, false, mocknoise.ErrLearnSetTooLarge
		}
		if !whole {
			return nil, false, nil
		}
		return out, true, nil
	}
}
