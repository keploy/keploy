package integrations

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

type learnSetTestRangeDB struct {
	*shapeRefusalSetWideTestDB
	rangeMu    sync.Mutex
	mocks      []*models.Mock
	rangeWhole bool
	rangeErr   error
	loadErrAt  int
	nilAt      int
	rangeCalls atomic.Int64
}

func newLearnSetTestRangeDB(mocks []*models.Mock) *learnSetTestRangeDB {
	return &learnSetTestRangeDB{
		shapeRefusalSetWideTestDB: newShapeRefusalSetWideTestDB(3),
		mocks:                     mocks,
		rangeWhole:                true,
		loadErrAt:                 -1,
		nilAt:                     -1,
	}
}

func (d *learnSetTestRangeDB) RangeAllRecordedSetRequestsOnly(_ MockMemDb, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	d.rangeCalls.Add(1)
	d.rangeMu.Lock()
	mocks := append([]*models.Mock(nil), d.mocks...)
	whole := d.rangeWhole
	rErr := d.rangeErr
	errAt := d.loadErrAt
	nilAt := d.nilAt
	d.rangeMu.Unlock()
	if rErr != nil {
		return false, rErr
	}
	for i, m := range mocks {
		idx := i
		rec := m
		cont := visit(rec.Name, func() (*models.Mock, error) {
			if errAt == idx {
				return nil, errors.New("mock disk read failed")
			}
			if nilAt == idx {
				return nil, nil
			}
			return rec, nil
		})
		if !cont {
			return true, nil
		}
	}
	return whole, nil
}

func TestLoadLearnSetForKind_SinglePerStoreRetryAndOlderHeldScopeIsolation(t *testing.T) {
	mocks := []*models.Mock{
		{Name: "redis-1", Kind: models.REDIS},
		{Name: "http-1", Kind: models.HTTP},
		{Name: "redis-2", Kind: models.REDIS},
	}
	db := newLearnSetTestRangeDB(mocks)
	db.startTest(0)
	key := mocknoise.LearnSetCacheKey{Kind: models.REDIS}

	// Load fails once -> never cached; next call succeeds and caches.
	db.rangeMu.Lock()
	db.loadErrAt = 1
	db.rangeMu.Unlock()
	if snap, ok, err := LoadLearnSetForKind(context.Background(), db, key, RangeAllRecordedSetLoader(db, models.REDIS, nil)); err == nil || ok || snap != nil {
		t.Fatalf("expected error on failed mock load, got snap=%v ok=%v err=%v", snap, ok, err)
	}
	if st := InspectLearnSetCacheStats(db); st.Entries != 0 {
		t.Fatalf("failed RangeAllRecordedSetLoader must not cache, got %+v", st)
	}

	db.rangeMu.Lock()
	db.loadErrAt = -1
	db.rangeMu.Unlock()
	snap1, ok, err := LoadLearnSetForKind(context.Background(), db, key, RangeAllRecordedSetLoader(db, models.REDIS, nil))
	if err != nil || !ok || snap1 == nil || snap1.Len() != 2 {
		t.Fatalf("expected 2 Redis mocks on recovery load, got snap=%v ok=%v err=%v", snap1, ok, err)
	}
	if snap1.At(0).Name != "redis-1" || snap1.At(1).Name != "redis-2" {
		t.Fatalf("unexpected Redis mock names: %s, %s", snap1.At(0).Name, snap1.At(1).Name)
	}

	// Second call across test start hits cache without re-ranging.
	db.startTest(1)
	beforeCalls := db.rangeCalls.Load()
	snapHit, ok, err := LoadLearnSetForKind(context.Background(), db, key, RangeAllRecordedSetLoader(db, models.REDIS, nil))
	if err != nil || !ok || snapHit != snap1 || db.rangeCalls.Load() != beforeCalls {
		t.Fatalf("expected warm hit across test start: same=%v calls=%d->%d", snapHit == snap1, beforeCalls, db.rangeCalls.Load())
	}

	// Advance to Set 2 and verify older-set heldScope does not read or wipe Set 2.
	db.mu.Lock()
	db.recGen++
	db.epoch++
	db.mocks = []*models.Mock{{Name: "redis-set2", Kind: models.REDIS}}
	db.mu.Unlock()
	db.fireMidSetWindowSlide()

	snap2, ok, err := LoadLearnSetForKind(context.Background(), db, key, RangeAllRecordedSetLoader(db, models.REDIS, nil))
	if err != nil || !ok || snap2 == nil || snap2.Len() != 1 || snap2.At(0).Name != "redis-set2" {
		t.Fatalf("Set 2 load failed: snap=%v ok=%v err=%v", snap2, ok, err)
	}

	olderHeld := &shapeRefusalHeldScopeDB{
		shapeRefusalTestDB: db.shapeRefusalTestDB,
		ownRecGen:          1,
		ownEpoch:           1,
	}
	callsBeforeOlder := db.rangeCalls.Load()
	olderSnap, okOlder, errOlder := LoadLearnSetForKind(context.Background(), olderHeld, key, func(_ context.Context) ([]*models.Mock, bool, error) {
		return []*models.Mock{{Name: "older-only", Kind: models.REDIS}}, true, nil
	})
	if errOlder != nil || !okOlder || olderSnap == nil || olderSnap.At(0).Name != "older-only" {
		t.Fatalf("older heldScope direct load failed: snap=%v ok=%v err=%v", olderSnap, okOlder, errOlder)
	}
	// Set 2 cache must remain intact and warm.
	snap2Again, ok2, err2 := LoadLearnSetForKind(context.Background(), db, key, RangeAllRecordedSetLoader(db, models.REDIS, nil))
	if err2 != nil || !ok2 || snap2Again != snap2 || db.rangeCalls.Load() != callsBeforeOlder {
		t.Fatalf("older heldScope disturbed Set 2 warm cache: same=%v calls=%d->%d", snap2Again == snap2, callsBeforeOlder, db.rangeCalls.Load())
	}

	// Closing store empties cache immediately.
	db.closeStore()
	if st := InspectLearnSetCacheStats(db); st.Entries != 0 || st.TotalBytes != 0 || st.TotalMocks != 0 {
		t.Fatalf("closeStore leaked LearnSetCache entries: %+v", st)
	}
}

func TestRangeAllRecordedSetLoader_MidScanCapAndHeldScopeBaseUnwrap(t *testing.T) {
	t.Run("S5_mid_scan_cap_stops_walk_before_decoding_excess_mocks", func(t *testing.T) {
		// Create a store claiming 60,000 mocks (> DefaultLearnSetMaxMocksPerKey=50,000).
		// Mid-scan cap enforcement must stop the walk at 50,001 instead of decoding all 60,000.
		const total = mocknoise.DefaultLearnSetMaxMocksPerKey + 1000
		var decoded atomic.Int64
		db := &streamingCapTestDB{
			shapeRefusalSetWideTestDB: newShapeRefusalSetWideTestDB(2),
			total:                     total,
			decoded:                   &decoded,
		}
		db.startTest(0)
		key := mocknoise.LearnSetCacheKey{Kind: models.REDIS}
		for call := 0; call < 50; call++ {
			snap, ok, err := LoadLearnSetForKind(context.Background(), db, key, RangeAllRecordedSetLoader(db, models.REDIS, nil))
			if !errors.Is(err, mocknoise.ErrLearnSetTooLarge) || ok || snap != nil {
				t.Fatalf("call %d: expected ErrLearnSetTooLarge on >MaxMocksPerKey, got snap=%v ok=%v err=%v", call, snap, ok, err)
			}
		}
		if got := decoded.Load(); got > int64(mocknoise.DefaultLearnSetMaxMocksPerKey+2) {
			t.Fatalf("RangeAllRecordedSetLoader decoded %d mocks across 50 calls (want 1 scan <= %d)",
				got, mocknoise.DefaultLearnSetMaxMocksPerKey+2)
		}
		if st := InspectLearnSetCacheStats(db); st.Builds != 1 || st.TooLargeKeys != 1 {
			t.Fatalf("expected 1 build and 1 remembered too-large key, got %+v", st)
		}
	})

	t.Run("S4_heldScope_epoch_drift_unwraps_root_and_checks_callEpoch", func(t *testing.T) {
		db := newLearnSetTestRangeDB([]*models.Mock{{Name: "r-1", Kind: models.REDIS}})
		db.startTest(0)
		// Create a heldScope with matching recGen=1 but drifted epoch != baseEpoch.
		driftedHeld := &shapeRefusalHeldScopeDB{
			shapeRefusalTestDB: db.shapeRefusalTestDB,
			ownRecGen:          1,
			ownEpoch:           db.StagingEpoch() + 99,
		}
		key := mocknoise.LearnSetCacheKey{Kind: models.REDIS}
		var customCalls atomic.Int64
		snap, ok, err := LoadLearnSetForKind(context.Background(), driftedHeld, key, func(_ context.Context) ([]*models.Mock, bool, error) {
			customCalls.Add(1)
			return []*models.Mock{{Name: "drifted", Kind: models.REDIS}}, true, nil
		})
		if err != nil || !ok || snap == nil || snap.At(0).Name != "drifted" {
			t.Fatalf("drifted heldScope uncached load failed: snap=%v ok=%v err=%v", snap, ok, err)
		}
		// Must NOT have polluted the root cache!
		if st := InspectLearnSetCacheStats(db); st.Entries != 0 {
			t.Fatalf("drifted-epoch heldScope polluted root LearnSetCache: %+v", st)
		}
	})

	t.Run("S3_heldScope_pinned_Set1_fails_closed_after_Set1_to_Set2_advance", func(t *testing.T) {
		db := newLearnSetTestRangeDB([]*models.Mock{{Name: "set1-rec", Kind: models.REDIS}})
		db.startTest(0)
		// HeldScope is live on Set 1 when RangeAllRecordedSetLoader(h) is constructed,
		// unwrapping cleanly to root db with pinnedRecGen=1.
		h := &learnSetHeldScopeStub{
			MockMemDb: db,
			base:      db,
			ownRecGen: db.RecordedSetGen(),
			ownEpoch:  db.StagingEpoch(),
		}
		loader := RangeAllRecordedSetLoader(h, models.REDIS, nil)

		// Now root advances Set 1 -> Set 2 and h becomes RestagedGeneration.
		db.mu.Lock()
		db.recGen++
		db.epoch++
		db.mocks = []*models.Mock{{Name: "set2-rec", Kind: models.REDIS}}
		db.mu.Unlock()
		db.fireMidSetWindowSlide()
		h.ownRecGen = RestagedGeneration
		h.ownEpoch = RestagedGeneration

		// Both direct loader execution (uncached fallback) AND LoadLearnSetForKind
		// must fail closed rather than serving Set 2 to the Set-1 heldScope.
		if snapDirect, okDirect, errDirect := mocknoise.LoadLearnSetUncached(context.Background(), loader); errDirect != nil || okDirect || snapDirect != nil {
			t.Fatalf("pinned Set-1 loader returned Set-2 mocks via uncached path: snap=%+v ok=%v err=%v", snapDirect, okDirect, errDirect)
		}
		key := mocknoise.LearnSetCacheKey{Kind: models.REDIS}
		snap, ok, err := LoadLearnSetForKind(context.Background(), h, key, loader)
		if err != nil || ok || snap != nil {
			t.Fatalf("restaged Set-1 heldScope received Set-2 data: snap=%+v ok=%v err=%v", snap, ok, err)
		}
	})

	t.Run("L4_nil_load_callback_fails_closed_with_ErrLearnSetNilMock", func(t *testing.T) {
		db := &nilLoadCallbackRangeDB{shapeRefusalSetWideTestDB: newShapeRefusalSetWideTestDB(2)}
		db.startTest(0)
		key := mocknoise.LearnSetCacheKey{Kind: models.REDIS}
		snap, ok, err := LoadLearnSetForKind(context.Background(), db, key, RangeAllRecordedSetLoader(db, models.REDIS, nil))
		if !errors.Is(err, mocknoise.ErrLearnSetNilMock) || ok || snap != nil {
			t.Fatalf("expected ErrLearnSetNilMock on nil load callback, got snap=%v ok=%v err=%v", snap, ok, err)
		}
	})
}

type nilLoadCallbackRangeDB struct {
	*shapeRefusalSetWideTestDB
}

func (d *nilLoadCallbackRangeDB) RangeAllRecordedSetRequestsOnly(_ MockMemDb, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	visit("nil-cb", nil)
	return true, nil
}

type learnSetHeldScopeStub struct {
	MockMemDb
	base      *learnSetTestRangeDB
	ownRecGen uint64
	ownEpoch  uint64
}

func (s *learnSetHeldScopeStub) RecordedSetGen() uint64   { return s.ownRecGen }
func (s *learnSetHeldScopeStub) StagingEpoch() uint64     { return s.ownEpoch }
func (s *learnSetHeldScopeStub) RootMockMemDb() MockMemDb { return s.base }

type streamingCapTestDB struct {
	*shapeRefusalSetWideTestDB
	total   int
	decoded *atomic.Int64
}

func (d *streamingCapTestDB) RangeAllRecordedSetRequestsOnly(_ MockMemDb, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	for i := 0; i < d.total; i++ {
		idx := i
		cont := visit("m", func() (*models.Mock, error) {
			d.decoded.Add(1)
			return &models.Mock{Name: "m", Kind: models.REDIS, Spec: models.MockSpec{Metadata: map[string]string{"i": string(rune('a' + idx%26))}}}, nil
		})
		if !cont {
			return true, nil
		}
	}
	return true, nil
}
