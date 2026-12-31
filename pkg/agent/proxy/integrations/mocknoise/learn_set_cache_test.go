package mocknoise

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/models/postgres"
)

const testLearnSetElsewhereGen uint64 = ^uint64(0) - 1

type testLearnSetStore struct {
	mu           sync.Mutex
	recGen       uint64
	epoch        uint64
	rulesGen     uint64
	restaged     map[any]func()
	onWhenRestag func(slot any, release func(), register func())
}

func newTestLearnSetStore() *testLearnSetStore {
	return &testLearnSetStore{
		recGen:   1,
		epoch:    1,
		rulesGen: 1,
		restaged: make(map[any]func()),
	}
}

func (s *testLearnSetStore) RecordedSetGen() (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recGen, true
}

func (s *testLearnSetStore) StagingEpoch() (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.epoch, true
}

func (s *testLearnSetStore) RulesGen() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rulesGen
}

func (s *testLearnSetStore) KeptGen(gen uint64) bool {
	return gen < testLearnSetElsewhereGen
}

func (s *testLearnSetStore) WhenRestaged(slot any, release func()) bool {
	s.mu.Lock()
	hook := s.onWhenRestag
	s.mu.Unlock()
	register := func() {
		s.mu.Lock()
		if s.recGen == 0 {
			s.mu.Unlock()
			release()
			return
		}
		if s.restaged == nil {
			s.restaged = make(map[any]func())
		}
		s.restaged[slot] = release
		s.mu.Unlock()
	}
	if hook != nil {
		hook(slot, release, register)
		return true
	}
	register()
	return true
}

func (s *testLearnSetStore) setWhenRestagedHook(fn func(slot any, release func(), register func())) {
	s.mu.Lock()
	s.onWhenRestag = fn
	s.mu.Unlock()
}

func (s *testLearnSetStore) fireMidSetSlide() {
	s.mu.Lock()
	s.epoch++
	cbs := s.drainLocked()
	s.mu.Unlock()
	for _, fn := range cbs {
		fn()
	}
}

func (s *testLearnSetStore) advanceSet() {
	s.mu.Lock()
	s.recGen++
	s.epoch++
	cbs := s.drainLocked()
	s.mu.Unlock()
	for _, fn := range cbs {
		fn()
	}
}

func (s *testLearnSetStore) advanceRules() {
	s.mu.Lock()
	s.rulesGen++
	s.mu.Unlock()
}

func (s *testLearnSetStore) closeStore() {
	s.mu.Lock()
	s.recGen = 0
	s.epoch = 0
	cbs := s.drainLocked()
	s.mu.Unlock()
	for _, fn := range cbs {
		fn()
	}
}

func (s *testLearnSetStore) drainLocked() []func() {
	cbs := make([]func(), 0, len(s.restaged))
	for _, fn := range s.restaged {
		cbs = append(cbs, fn)
	}
	s.restaged = make(map[any]func())
	return cbs
}

func makeLearnSetTestMocks(prefix string, n int) []*models.Mock {
	out := make([]*models.Mock, n)
	for i := 0; i < n; i++ {
		out[i] = &models.Mock{
			Name: fmt.Sprintf("%s-%d", prefix, i+1),
			Kind: models.GENERIC,
		}
	}
	return out
}

func TestLearnSetCache_Caller1CancelDoesNotStop199Waiters(t *testing.T) {
	store := newTestLearnSetStore()
	cache := NewLearnSetCache(store)
	key := LearnSetCacheKey{Kind: models.GENERIC, Namespace: "redis"}

	entered := make(chan struct{})
	release := make(chan struct{})
	var loads atomic.Int64
	loader := func(ctx context.Context) ([]*models.Mock, bool, error) {
		loads.Add(1)
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
		return makeLearnSetTestMocks("rec", 5), true, nil
	}

	caller1Ctx, cancel1 := context.WithCancel(context.Background())
	c1Err := make(chan error, 1)
	go func() {
		_, _, err := cache.GetOrLoad(caller1Ctx, key, loader)
		c1Err <- err
	}()
	<-entered

	const waiters = 199
	var wg sync.WaitGroup
	results := make([]*LearnSetSnapshot, waiters)
	errs := make([]error, waiters)
	for i := 0; i < waiters; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			snap, ok, err := cache.GetOrLoad(context.Background(), key, loader)
			if err != nil {
				errs[idx] = err
				return
			}
			if !ok || snap == nil || snap.Len() != 5 {
				errs[idx] = fmt.Errorf("waiter %d got ok=%v snap=%v", idx, ok, snap)
				return
			}
			results[idx] = snap
		}(i)
	}

	// Give waiters a moment to join the singleflight call, then cancel caller 1.
	time.Sleep(20 * time.Millisecond)
	cancel1()
	if err := <-c1Err; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller 1 expected context.Canceled, got %v", err)
	}

	// Release the detached load; all 199 waiters MUST receive the same snapshot.
	close(release)
	wg.Wait()

	if loads.Load() != 1 {
		t.Fatalf("expected 1 loader call across 200 callers, got %d", loads.Load())
	}
	first := results[0]
	for i := 0; i < waiters; i++ {
		if errs[i] != nil {
			t.Fatalf("waiter %d failed after caller 1 cancel: %v", i, errs[i])
		}
		if results[i] != first {
			t.Fatalf("waiter %d received different snapshot pointer", i)
		}
	}
	st := cache.Stats()
	if st.Builds != 1 || st.Entries != 1 || st.TotalMocks != 5 || st.ActiveLoads != 0 {
		t.Fatalf("unexpected stats after coalesced load: %+v", st)
	}
}

func TestLearnSetCache_FailedIncompleteNilOrPanickingLoadNeverKept(t *testing.T) {
	store := newTestLearnSetStore()
	cache := NewLearnSetCache(store)
	key := LearnSetCacheKey{Kind: models.GENERIC, Namespace: "grpc"}

	boom := errors.New("disk read failed")
	attempt := 0
	loader := func(_ context.Context) ([]*models.Mock, bool, error) {
		attempt++
		switch attempt {
		case 1:
			return nil, false, boom
		case 2:
			return makeLearnSetTestMocks("partial", 2), false, nil
		case 3:
			return []*models.Mock{{Name: "ok-1"}, nil}, true, nil
		case 4:
			panic("unexpected decoder crash")
		default:
			return makeLearnSetTestMocks("good", 3), true, nil
		}
	}

	if snap, ok, err := cache.GetOrLoad(context.Background(), key, loader); !errors.Is(err, boom) || ok || snap != nil {
		t.Fatalf("attempt 1 expected boom error, got snap=%v ok=%v err=%v", snap, ok, err)
	}
	if st := cache.Stats(); st.Entries != 0 {
		t.Fatalf("failed load must not cache, got %+v", st)
	}

	if snap, ok, err := cache.GetOrLoad(context.Background(), key, loader); err != nil || ok || snap != nil {
		t.Fatalf("attempt 2 incomplete load must fail closed, got snap=%v ok=%v err=%v", snap, ok, err)
	}
	if st := cache.Stats(); st.Entries != 0 {
		t.Fatalf("incomplete load must not cache, got %+v", st)
	}

	if snap, ok, err := cache.GetOrLoad(context.Background(), key, loader); !errors.Is(err, ErrLearnSetNilMock) || ok || snap != nil {
		t.Fatalf("attempt 3 nil-element slice must return ErrLearnSetNilMock, got snap=%v ok=%v err=%v", snap, ok, err)
	}
	if st := cache.Stats(); st.Entries != 0 {
		t.Fatalf("nil-element load must not cache, got %+v", st)
	}

	if snap, ok, err := cache.GetOrLoad(context.Background(), key, loader); !errors.Is(err, ErrLearnSetLoadPanicked) || ok || snap != nil {
		t.Fatalf("attempt 4 panic must return ErrLearnSetLoadPanicked, got snap=%v ok=%v err=%v", snap, ok, err)
	}
	if st := cache.Stats(); st.Entries != 0 || st.ActiveLoads != 0 {
		t.Fatalf("panicking load must not cache or leak activeLoads, got %+v", st)
	}

	snap, ok, err := cache.GetOrLoad(context.Background(), key, loader)
	if err != nil || !ok || snap == nil || snap.Len() != 3 {
		t.Fatalf("attempt 5 recovery load failed: snap=%v ok=%v err=%v", snap, ok, err)
	}
	snap2, ok2, err2 := cache.GetOrLoad(context.Background(), key, loader)
	if err2 != nil || !ok2 || snap2 != snap || attempt != 5 {
		t.Fatalf("expected warm hit on attempt 6, got attempt=%d same=%v err=%v", attempt, snap2 == snap, err2)
	}
}

func TestLearnSetCache_SetRulesCloseAndImmutableSnapshot(t *testing.T) {
	store := newTestLearnSetStore()
	cache := NewLearnSetCache(store)
	key := LearnSetCacheKey{Kind: models.GENERIC, Namespace: "aerospike"}

	backing := makeLearnSetTestMocks("set1", 2)
	var loads atomic.Int64
	snap1, ok, err := cache.GetOrLoad(context.Background(), key, func(_ context.Context) ([]*models.Mock, bool, error) {
		loads.Add(1)
		return backing, true, nil
	})
	if err != nil || !ok || snap1.Len() != 2 || snap1.SetGen() != 1 {
		t.Fatalf("set 1 load failed: snap=%+v ok=%v err=%v", snap1, ok, err)
	}

	// Mutating loader's original slice must never mutate the cached snapshot.
	backing[0] = &models.Mock{Name: "mutated"}
	if snap1.At(0).Name != "set1-1" {
		t.Fatalf("snapshot was mutated via caller slice: got %q", snap1.At(0).Name)
	}

	// AsSource must visit every recording cleanly with zero mutation.
	var names []string
	whole, srcErr := snap1.AsSource()(func(name string, load func() (*models.Mock, error)) bool {
		m, lErr := load()
		if lErr != nil || m == nil {
			t.Fatalf("AsSource load failed: m=%v err=%v", m, lErr)
		}
		names = append(names, name)
		return true
	})
	if srcErr != nil || !whole || len(names) != 2 || names[0] != "set1-1" || names[1] != "set1-2" {
		t.Fatalf("unexpected AsSource output: whole=%v err=%v names=%v", whole, srcErr, names)
	}

	// Mid-set window slide keeps snapshot cached (1 load total).
	store.fireMidSetSlide()
	snapSlide, ok, err := cache.GetOrLoad(context.Background(), key, func(_ context.Context) ([]*models.Mock, bool, error) {
		loads.Add(1)
		return makeLearnSetTestMocks("unexpected", 1), true, nil
	})
	if err != nil || !ok || snapSlide != snap1 || loads.Load() != 1 {
		t.Fatalf("mid-set slide rebuilt snapshot: loads=%d same=%v", loads.Load(), snapSlide == snap1)
	}

	// Advancing set drops Set 1 immediately and loads Set 2.
	store.advanceSet()
	if st := cache.Stats(); st.Entries != 0 || st.TotalMocks != 0 || st.TotalBytes != 0 {
		t.Fatalf("set advance must empty cache immediately, got %+v", st)
	}
	snap2, ok, err := cache.GetOrLoad(context.Background(), key, func(_ context.Context) ([]*models.Mock, bool, error) {
		loads.Add(1)
		return makeLearnSetTestMocks("set2", 3), true, nil
	})
	if err != nil || !ok || snap2.Len() != 3 || snap2.SetGen() != 2 || loads.Load() != 2 {
		t.Fatalf("set 2 load failed: snap=%+v ok=%v err=%v loads=%d", snap2, ok, err, loads.Load())
	}

	// Advancing rules drops Set 2's snapshot on next lookup and rebuilds.
	store.advanceRules()
	snap3, ok, err := cache.GetOrLoad(context.Background(), key, func(_ context.Context) ([]*models.Mock, bool, error) {
		loads.Add(1)
		return makeLearnSetTestMocks("rules2", 4), true, nil
	})
	if err != nil || !ok || snap3.Len() != 4 || snap3.RulesGen() != 2 || loads.Load() != 3 {
		t.Fatalf("rules advance rebuild failed: snap=%+v ok=%v err=%v loads=%d", snap3, ok, err, loads.Load())
	}

	// Store close drops immediately and fails closed on subsequent loads.
	store.closeStore()
	if st := cache.Stats(); st.Entries != 0 || st.TotalMocks != 0 || st.TotalBytes != 0 {
		t.Fatalf("closeStore must empty cache immediately, got %+v", st)
	}
	if snapClosed, okClosed, errClosed := cache.GetOrLoad(context.Background(), key, func(_ context.Context) ([]*models.Mock, bool, error) {
		loads.Add(1)
		return makeLearnSetTestMocks("closed", 1), true, nil
	}); errClosed != nil || okClosed || snapClosed != nil {
		t.Fatalf("closed store must fail closed, got snap=%v ok=%v err=%v", snapClosed, okClosed, errClosed)
	}
}

func TestLearnSetCache_SetChangesMidLoadCancelsStaleAndLoadsNewSet(t *testing.T) {
	store := newTestLearnSetStore()
	cache := NewLearnSetCache(store)
	key := LearnSetCacheKey{Kind: models.GENERIC, Namespace: "mysql"}

	entered := make(chan struct{})
	var loadNum atomic.Int64
	var staleCanceled atomic.Bool
	loader := func(ctx context.Context) ([]*models.Mock, bool, error) {
		n := loadNum.Add(1)
		if n == 1 {
			close(entered)
			<-ctx.Done()
			staleCanceled.Store(true)
			return nil, false, ctx.Err()
		}
		return makeLearnSetTestMocks("set2", 2), true, nil
	}

	done := make(chan *LearnSetSnapshot, 1)
	go func() {
		snap, ok, err := cache.GetOrLoad(context.Background(), key, loader)
		if err != nil || !ok {
			done <- nil
			return
		}
		done <- snap
	}()

	<-entered
	// Advance set while load 1 is in flight: load 1 must be cancelled and the
	// caller must retry onto Set 2 seamlessly.
	store.advanceSet()

	snap := <-done
	if snap == nil || snap.SetGen() != 2 || snap.Len() != 2 || snap.At(0).Name != "set2-1" {
		t.Fatalf("expected caller to recover onto Set 2 after mid-load set advance, got %+v", snap)
	}
	if !staleCanceled.Load() {
		t.Fatalf("expected stale Set 1 loader context to be cancelled on set advance")
	}
}

func TestLearnSetCache_AsyncAndSyncWhenRestagedAndPostRegStaleness(t *testing.T) {
	t.Run("async_slide_during_register_still_drops_on_close", func(t *testing.T) {
		store := newTestLearnSetStore()
		cache := NewLearnSetCache(store)
		key := LearnSetCacheKey{Kind: models.GENERIC, Namespace: "hbase"}
		if _, ok, err := cache.GetOrLoad(context.Background(), key, func(_ context.Context) ([]*models.Mock, bool, error) {
			return makeLearnSetTestMocks("hb", 2), true, nil
		}); err != nil || !ok {
			t.Fatalf("initial load failed: ok=%v err=%v", ok, err)
		}

		var firedOnce atomic.Bool
		store.setWhenRestagedHook(func(_ any, _ func(), register func()) {
			register()
			if firedOnce.CompareAndSwap(false, true) {
				done := make(chan struct{})
				go func() {
					defer close(done)
					store.fireMidSetSlide()
				}()
				<-done
			}
		})
		store.fireMidSetSlide()
		store.setWhenRestagedHook(nil)

		store.closeStore()
		if st := cache.Stats(); st.Entries != 0 || st.TotalBytes != 0 {
			t.Fatalf("snapshot leaked across closeStore after async slide during WhenRestaged: %+v", st)
		}
	})

	t.Run("sync_sameset_reentry_fails_closed_on_close", func(t *testing.T) {
		store := newTestLearnSetStore()
		cache := NewLearnSetCache(store)
		key := LearnSetCacheKey{Kind: models.GENERIC, Namespace: "zk"}
		if _, ok, err := cache.GetOrLoad(context.Background(), key, func(_ context.Context) ([]*models.Mock, bool, error) {
			return makeLearnSetTestMocks("zk", 2), true, nil
		}); err != nil || !ok {
			t.Fatalf("initial load failed: ok=%v err=%v", ok, err)
		}

		var calls atomic.Int32
		store.setWhenRestagedHook(func(_ any, release func(), _ func()) {
			if calls.Add(1) <= 10 {
				release()
			}
		})
		store.fireMidSetSlide()
		store.setWhenRestagedHook(nil)
		store.closeStore()
		if st := cache.Stats(); st.Entries != 0 || st.TotalBytes != 0 {
			t.Fatalf("snapshot leaked after sync sameSet WhenRestaged: %+v", st)
		}
	})

	t.Run("post_registration_set_and_rules_move_drops_stale", func(t *testing.T) {
		store := newTestLearnSetStore()
		cache := NewLearnSetCache(store)
		key := LearnSetCacheKey{Kind: models.GENERIC, Namespace: "sqls"}
		if _, ok, err := cache.GetOrLoad(context.Background(), key, func(_ context.Context) ([]*models.Mock, bool, error) {
			return makeLearnSetTestMocks("sqls", 2), true, nil
		}); err != nil || !ok {
			t.Fatalf("initial load failed: ok=%v err=%v", ok, err)
		}

		var bumped atomic.Bool
		store.setWhenRestagedHook(func(_ any, _ func(), register func()) {
			register()
			if bumped.CompareAndSwap(false, true) {
				store.mu.Lock()
				store.recGen++
				store.epoch++
				store.mu.Unlock()
			}
		})
		store.fireMidSetSlide()
		store.setWhenRestagedHook(nil)
		if st := cache.Stats(); st.Entries != 0 || st.TotalBytes != 0 {
			t.Fatalf("Set 1 snapshot survived post-registration set advance: %+v", st)
		}
	})

	t.Run("leader_needRearm_runs_before_waking_waiter", func(t *testing.T) {
		store := newTestLearnSetStore()
		cache := NewLearnSetCache(store)
		key := LearnSetCacheKey{Kind: models.GENERIC, Namespace: "http2"}

		entered := make(chan struct{})
		release := make(chan struct{})
		loader := func(_ context.Context) ([]*models.Mock, bool, error) {
			close(entered)
			<-release
			return makeLearnSetTestMocks("h2", 2), true, nil
		}

		lDone := make(chan *LearnSetSnapshot, 1)
		go func() {
			s, _, _ := cache.GetOrLoad(context.Background(), key, loader)
			lDone <- s
		}()
		<-entered

		var rearmDone atomic.Bool
		var waiterSawRearmed atomic.Bool
		wDone := make(chan *LearnSetSnapshot, 1)
		go func() {
			s, _, _ := cache.GetOrLoad(context.Background(), key, loader)
			waiterSawRearmed.Store(rearmDone.Load())
			wDone <- s
		}()
		time.Sleep(20 * time.Millisecond)

		cache.mu.Lock()
		cache.hooked = false
		cache.mu.Unlock()

		store.setWhenRestagedHook(func(_ any, _ func(), register func()) {
			time.Sleep(30 * time.Millisecond)
			register()
			rearmDone.Store(true)
		})
		close(release)

		wSnap := <-wDone
		lSnap := <-lDone
		if wSnap == nil || lSnap != wSnap {
			t.Fatalf("leader/waiter mismatch: l=%v w=%v", lSnap, wSnap)
		}
		if !waiterSawRearmed.Load() {
			t.Fatalf("waiter woke up before leader finished needRearm")
		}
		store.setWhenRestagedHook(nil)
		store.closeStore()
		if st := cache.Stats(); st.Entries != 0 || st.TotalBytes != 0 {
			t.Fatalf("snapshot leaked after leader needRearm: %+v", st)
		}
	})
}

func TestLearnSetCache_LimitsEvictionAndCaps(t *testing.T) {
	store := newTestLearnSetStore()
	cache := NewLearnSetCacheWithLimits(store, LearnSetCacheLimits{
		MaxKeys:            2,
		MaxMocksPerKey:     3,
		MaxBytesPerKey:     8192,
		MaxTotalBytes:      16384,
		MaxConcurrentLoads: 2,
	})

	// Exceeding MaxMocksPerKey returns typed ErrLearnSetTooLarge and remembers
	// it per set generation (no snapshot entry cached, subsequent calls scan 0).
	var overCalls atomic.Int64
	overKey := LearnSetCacheKey{Kind: models.GENERIC, Namespace: "over"}
	for i := 0; i < 5; i++ {
		snap, ok, err := cache.GetOrLoad(context.Background(), overKey, func(_ context.Context) ([]*models.Mock, bool, error) {
			overCalls.Add(1)
			return makeLearnSetTestMocks("big", 4), true, nil
		})
		if !errors.Is(err, ErrLearnSetTooLarge) || ok || snap != nil {
			t.Fatalf("over-cap call %d must return ErrLearnSetTooLarge, got snap=%v ok=%v err=%v", i, snap, ok, err)
		}
	}
	if overCalls.Load() != 1 {
		t.Fatalf("expected over-cap key to scan once per set generation, got %d", overCalls.Load())
	}
	if st := cache.Stats(); st.Entries != 0 || st.TooLargeKeys != 1 {
		t.Fatalf("over-cap load must remember too-large without caching snapshot, got %+v", st)
	}

	// Inserting 3 keys into MaxKeys=2 evicts oldest cleanly.
	for i := 1; i <= 3; i++ {
		k := LearnSetCacheKey{Kind: models.GENERIC, Namespace: fmt.Sprintf("ns-%d", i)}
		if _, ok, err := cache.GetOrLoad(context.Background(), k, func(_ context.Context) ([]*models.Mock, bool, error) {
			return makeLearnSetTestMocks(k.Namespace, 2), true, nil
		}); err != nil || !ok {
			t.Fatalf("load %s failed: ok=%v err=%v", k.Namespace, ok, err)
		}
	}
	st := cache.Stats()
	if st.Entries != 2 || st.TotalMocks != 4 {
		t.Fatalf("expected FIFO cap Entries=2 TotalMocks=4, got %+v", st)
	}
}

func TestLearnSetCache_R2Regressions(t *testing.T) {
	t.Run("S1_byte_cap_accounts_Mongo_MySQL_PG_BodyRaw_and_StoredSize", func(t *testing.T) {
		store := newTestLearnSetStore()
		cache := NewLearnSetCacheWithLimits(store, LearnSetCacheLimits{
			MaxKeys:        4,
			MaxMocksPerKey: 100,
			MaxBytesPerKey: 4096,
			MaxTotalBytes:  8192,
		})
		big := string(make([]byte, 5000))

		cases := []struct {
			name string
			mock *models.Mock
		}{
			{
				name: "mongo_opmsg",
				mock: &models.Mock{
					Name: "mongo-big",
					Kind: models.Mongo,
					Spec: models.MockSpec{
						MongoRequests: []models.MongoRequest{
							{Message: &models.MongoOpMessage{Sections: []string{big}}},
						},
					},
				},
			},
			{
				name: "http_bodyraw",
				mock: &models.Mock{
					Name: "http-raw",
					Kind: models.HTTP,
					Spec: models.MockSpec{
						HTTPReq: &models.HTTPReq{BodyRaw: []byte(big)},
					},
				},
			},
			{
				name: "grpc_req_payload",
				mock: &models.Mock{
					Name: "grpc-big-req",
					Kind: models.GRPC_EXPORT,
					Spec: models.MockSpec{
						GRPCReq: &models.GrpcReq{
							Body: models.GrpcLengthPrefixedMessage{DecodedData: big},
						},
					},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				k := LearnSetCacheKey{Kind: tc.mock.Kind, Namespace: tc.name}
				snap, ok, err := cache.GetOrLoad(context.Background(), k, func(_ context.Context) ([]*models.Mock, bool, error) {
					return []*models.Mock{tc.mock}, true, nil
				})
				if !errors.Is(err, ErrLearnSetTooLarge) || ok || snap != nil {
					t.Fatalf("%s: expected ErrLearnSetTooLarge, got snap=%v ok=%v err=%v (est=%d)",
						tc.name, snap, ok, err, EstimateLearnSetMockBytes(tc.mock))
				}
			})
		}
	})

	t.Run("S2_WhenRestaged_panic_or_false_never_leaks_unhooked_snapshot", func(t *testing.T) {
		t.Run("when_restaged_returns_false", func(t *testing.T) {
			store := &falseWhenRestagedStore{testLearnSetStore: newTestLearnSetStore()}
			cache := NewLearnSetCache(store)
			key := LearnSetCacheKey{Kind: models.GENERIC, Namespace: "no-hook"}
			_, _, _ = cache.GetOrLoad(context.Background(), key, func(_ context.Context) ([]*models.Mock, bool, error) {
				return makeLearnSetTestMocks("nh", 2), true, nil
			})
			if st := cache.Stats(); st.Entries != 0 || st.TotalBytes != 0 {
				t.Fatalf("WhenRestaged()==false must not retain unhooked snapshots, got %+v", st)
			}
		})

		t.Run("when_restaged_panics_during_needRearm", func(t *testing.T) {
			store := newTestLearnSetStore()
			cache := NewLearnSetCache(store)
			key := LearnSetCacheKey{Kind: models.GENERIC, Namespace: "panic-hook"}

			entered := make(chan struct{})
			release := make(chan struct{})
			goDone := make(chan struct{})
			go func() {
				defer close(goDone)
				_, _, _ = cache.GetOrLoad(context.Background(), key, func(_ context.Context) ([]*models.Mock, bool, error) {
					close(entered)
					<-release
					return makeLearnSetTestMocks("ph", 2), true, nil
				})
			}()
			<-entered
			cache.mu.Lock()
			cache.hooked = false
			cache.mu.Unlock()
			store.setWhenRestagedHook(func(_ any, _ func(), _ func()) {
				panic("boom in WhenRestaged")
			})
			close(release)
			<-goDone
			store.setWhenRestagedHook(nil)
			store.closeStore()
			if st := cache.Stats(); st.Entries != 0 || st.TotalBytes != 0 {
				t.Fatalf("WhenRestaged panic left unhooked snapshot leaked across closeStore: %+v", st)
			}
		})
	})

	t.Run("S3_double_set_advance_Set1_to_Set2_to_Set3_cancels_Set2_inFlight", func(t *testing.T) {
		store := newTestLearnSetStore()
		cache := NewLearnSetCache(store)
		key := LearnSetCacheKey{Kind: models.GENERIC, Namespace: "double-advance"}

		entered1 := make(chan struct{})
		entered2 := make(chan struct{})
		var loadNum atomic.Int64
		var load2Canceled atomic.Bool
		loader := func(ctx context.Context) ([]*models.Mock, bool, error) {
			switch loadNum.Add(1) {
			case 1:
				close(entered1)
				<-ctx.Done()
				return nil, false, ctx.Err()
			case 2:
				close(entered2)
				<-ctx.Done()
				load2Canceled.Store(true)
				return nil, false, ctx.Err()
			default:
				return makeLearnSetTestMocks("set3", 2), true, nil
			}
		}

		done := make(chan *LearnSetSnapshot, 1)
		go func() {
			s, ok, err := cache.GetOrLoad(context.Background(), key, loader)
			if err != nil || !ok {
				done <- nil
				return
			}
			done <- s
		}()

		<-entered1
		store.advanceSet() // Set 1 -> Set 2
		<-entered2
		store.advanceSet() // Set 2 -> Set 3 (must cancel load 2!)

		select {
		case snap := <-done:
			if snap == nil || snap.SetGen() != 3 || snap.At(0).Name != "set3-1" {
				t.Fatalf("expected Set 3 snapshot after double advance, got %+v", snap)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out: Set 2 retry load was unhooked and never cancelled on Set 3 advance")
		}
		if !load2Canceled.Load() {
			t.Fatalf("expected Set 2 loader context to be cancelled on Set 3 advance")
		}
	})

	t.Run("S6_LoadLearnSetUncached_recovers_panicking_loader", func(t *testing.T) {
		snap, ok, err := LoadLearnSetUncached(context.Background(), func(_ context.Context) ([]*models.Mock, bool, error) {
			panic("uncached loader crash")
		})
		if !errors.Is(err, ErrLearnSetLoadPanicked) || ok || snap != nil {
			t.Fatalf("expected ErrLearnSetLoadPanicked, got snap=%v ok=%v err=%v", snap, ok, err)
		}
	})
}

type falseWhenRestagedStore struct {
	*testLearnSetStore
}

func (f *falseWhenRestagedStore) WhenRestaged(_ any, _ func()) bool {
	return false
}

func TestLearnSetCache_R3Regressions(t *testing.T) {
	t.Run("S1_request_only_estimation_deep_bind_budget_tail_and_form_filecontents", func(t *testing.T) {
		store := newTestLearnSetStore()
		cache := NewLearnSetCacheWithLimits(store, LearnSetCacheLimits{
			MaxKeys:        8,
			MaxMocksPerKey: 100,
			MaxBytesPerKey: 4096,
			MaxTotalBytes:  16384,
		})
		big := string(make([]byte, 5000))
		manySections := make([]string, 2050)
		manySections[2049] = big

		// Deeply nested request bind value (depth > 8) inside PostgresV3.Query.BindValues.
		var deep any = big
		for i := 0; i < 10; i++ {
			deep = []any{deep}
		}

		cases := []struct {
			name string
			mock *models.Mock
		}{
			{
				name: "pgv3_query_bind_values_deep",
				mock: &models.Mock{
					Name: "pgv3-big-req",
					Kind: models.PostgresV3,
					Spec: models.MockSpec{
						PostgresV3: &models.PostgresV3Spec{
							Type: models.PostgresV3TypeQuery,
							Query: &models.PostgresV3QuerySpec{
								SQLNormalized: "SELECT $1",
								BindValues:    models.PostgresV3Cells{{Value: deep}},
							},
						},
					},
				},
			},
			{
				name: "mongo_2050_sections_tail",
				mock: &models.Mock{
					Name: "mongo-tail",
					Kind: models.Mongo,
					Spec: models.MockSpec{
						MongoRequests: []models.MongoRequest{
							{Message: &models.MongoOpMessage{Sections: manySections}},
						},
					},
				},
			},
			{
				name: "http_req_form_filecontents",
				mock: &models.Mock{
					Name: "http-form-file",
					Kind: models.HTTP,
					Spec: models.MockSpec{
						HTTPReq: &models.HTTPReq{
							Form: []models.FormData{
								{Key: "upload", FileNames: []string{"big.bin"}, FileContents: [][]byte{[]byte(big)}},
							},
						},
					},
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				k := LearnSetCacheKey{Kind: tc.mock.Kind, Namespace: tc.name}
				var scans atomic.Int64
				for call := 0; call < 5; call++ {
					snap, ok, err := cache.GetOrLoad(context.Background(), k, func(_ context.Context) ([]*models.Mock, bool, error) {
						scans.Add(1)
						return []*models.Mock{tc.mock}, true, nil
					})
					if !errors.Is(err, ErrLearnSetTooLarge) || ok || snap != nil {
						t.Fatalf("%s call %d: expected ErrLearnSetTooLarge, got snap=%v ok=%v err=%v (est=%d)",
							tc.name, call, snap, ok, err, EstimateLearnSetMockBytes(tc.mock))
					}
				}
				if scans.Load() != 1 {
					t.Fatalf("%s: expected 1 scan across 5 calls, got %d", tc.name, scans.Load())
				}
			})
		}

		// Parked StoredSize and response payloads must be stripped and never counted.
		t.Run("parked_responses_and_StoredSize_never_charged_or_retained", func(t *testing.T) {
			bigResp := string(make([]byte, 1<<20))
			m := &models.Mock{
				Name: "http-1mib-resp",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{"operation": "POST /orders"},
					HTTPReq:  &models.HTTPReq{URL: "/orders", Body: `{"id":1}`},
					HTTPResp: &models.HTTPResp{
						Body: bigResp,
						StreamBody: []models.HTTPStreamChunk{
							{Data: []models.HTTPStreamDataField{{Key: "data", Value: bigResp}}},
						},
					},
					GRPCResp: &models.GrpcResp{
						Trailers: models.GrpcHeaders{OrdinaryHeaders: map[string]string{"x-big": bigResp}},
					},
				},
			}
			m.SetStoredSize(2 << 20)
			k := LearnSetCacheKey{Kind: models.HTTP, Namespace: "resp-stripped"}
			snap, ok, err := cache.GetOrLoad(context.Background(), k, func(_ context.Context) ([]*models.Mock, bool, error) {
				return []*models.Mock{m}, true, nil
			})
			if err != nil || !ok || snap == nil || snap.Len() != 1 {
				t.Fatalf("expected small request with 1MiB response to cache cleanly, got snap=%v ok=%v err=%v (est=%d)",
					snap, ok, err, EstimateLearnSetMockBytes(m))
			}
			got := snap.At(0)
			if got.Spec.HTTPResp != nil || got.Spec.GRPCResp != nil || got.StoredSize() != 0 {
				t.Fatalf("cached snapshot retained response payload or StoredSize: httpResp=%v grpcResp=%v stored=%d",
					got.Spec.HTTPResp != nil, got.Spec.GRPCResp != nil, got.StoredSize())
			}
			if snap.ByteSize() >= 4096 {
				t.Fatalf("snapshot byte size charged response/StoredSize: %d", snap.ByteSize())
			}
		})
	})

	t.Run("typed_too_large_remembered_per_set_gen_streaming_early_stop_and_resets_on_Set2", func(t *testing.T) {
		store := newTestLearnSetStore()
		lim := LearnSetCacheLimits{
			MaxKeys:        4,
			MaxMocksPerKey: 100,
			MaxBytesPerKey: 4096,
			MaxTotalBytes:  8192,
		}
		cache := NewLearnSetCacheWithLimits(store, lim)
		key := LearnSetCacheKey{Kind: models.HTTP, Namespace: "stream-over"}

		reqChunk := string(make([]byte, 1200))
		var scans atomic.Int64
		var decoded atomic.Int64
		bigSrc := func(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
			scans.Add(1)
			for i := 0; i < 50; i++ {
				idx := i
				cont := visit(fmt.Sprintf("big-%d", idx), func() (*models.Mock, error) {
					decoded.Add(1)
					return &models.Mock{
						Name: fmt.Sprintf("big-%d", idx),
						Kind: models.HTTP,
						Spec: models.MockSpec{
							HTTPReq: &models.HTTPReq{URL: "/big", Body: reqChunk},
						},
					}, nil
				})
				if !cont {
					return true, nil
				}
			}
			return true, nil
		}

		loader := NewLearnSetSourceLoader(bigSrc, nil, lim)
		for i := 0; i < 200; i++ {
			snap, ok, err := cache.GetOrLoad(context.Background(), key, loader)
			if !errors.Is(err, ErrLearnSetTooLarge) || ok || snap != nil {
				t.Fatalf("call %d: expected ErrLearnSetTooLarge, got snap=%v ok=%v err=%v", i, snap, ok, err)
			}
		}
		if scans.Load() != 1 {
			t.Fatalf("expected 1 scan across 200 calls for oversized set, got %d", scans.Load())
		}
		if decoded.Load() >= 10 {
			t.Fatalf("expected streaming early stop well before 50 mocks, decoded=%d", decoded.Load())
		}
		if st := cache.Stats(); st.Builds != 1 || st.TooLargeKeys != 1 || st.Entries != 0 {
			t.Fatalf("unexpected stats after 200 oversized calls: %+v", st)
		}

		// Transient incomplete load (complete=false, err=nil) must NOT be cached as too-large.
		transKey := LearnSetCacheKey{Kind: models.HTTP, Namespace: "transient"}
		var transScans atomic.Int64
		for i := 0; i < 3; i++ {
			snap, ok, err := cache.GetOrLoad(context.Background(), transKey, func(_ context.Context) ([]*models.Mock, bool, error) {
				transScans.Add(1)
				return nil, false, nil
			})
			if err != nil || ok || snap != nil {
				t.Fatalf("transient call %d: got snap=%v ok=%v err=%v", i, snap, ok, err)
			}
		}
		if transScans.Load() != 3 {
			t.Fatalf("transient incomplete load was mistakenly cached: scans=%d", transScans.Load())
		}

		// Advancing Set 1 -> Set 2 clears tooLarge so Set 2 loads cleanly.
		store.advanceSet()
		snap2, ok2, err2 := cache.GetOrLoad(context.Background(), key, func(_ context.Context) ([]*models.Mock, bool, error) {
			return makeLearnSetTestMocks("set2", 2), true, nil
		})
		if err2 != nil || !ok2 || snap2 == nil || snap2.SetGen() != 2 || snap2.Len() != 2 {
			t.Fatalf("Set 2 after Set 1 ErrLearnSetTooLarge failed: snap=%v ok=%v err=%v", snap2, ok2, err2)
		}
		if st := cache.Stats(); st.TooLargeKeys != 0 || st.Entries != 1 {
			t.Fatalf("Set 2 stats should have TooLargeKeys=0 Entries=1, got %+v", st)
		}
	})

	t.Run("S2_needRearm_set_advances_to_Set2_never_returns_stale_Set1", func(t *testing.T) {
		store := newTestLearnSetStore()
		cache := NewLearnSetCache(store)
		key := LearnSetCacheKey{Kind: models.GENERIC, Namespace: "rearm-stale"}

		entered := make(chan struct{})
		release := make(chan struct{})
		var loadNum atomic.Int64
		loader := func(_ context.Context) ([]*models.Mock, bool, error) {
			if loadNum.Add(1) == 1 {
				close(entered)
				<-release
				return makeLearnSetTestMocks("set1", 1), true, nil
			}
			return makeLearnSetTestMocks("set2", 2), true, nil
		}

		done := make(chan *LearnSetSnapshot, 1)
		go func() {
			s, ok, err := cache.GetOrLoad(context.Background(), key, loader)
			if err != nil || !ok {
				done <- nil
				return
			}
			done <- s
		}()

		<-entered
		// Force needRearm=true on publish, and during needRearm's WhenRestaged
		// advance the store from Set 1 -> Set 2 while clearing Set 1.
		cache.mu.Lock()
		cache.hooked = false
		cache.mu.Unlock()
		var advanced atomic.Bool
		store.setWhenRestagedHook(func(_ any, _ func(), register func()) {
			if advanced.CompareAndSwap(false, true) {
				store.mu.Lock()
				store.recGen = 2
				store.epoch = 2
				store.mu.Unlock()
				cache.Reset()
			}
			register()
		})
		close(release)

		snap := <-done
		store.setWhenRestagedHook(nil)
		if snap == nil || snap.SetGen() != 2 || snap.At(0).Name != "set2-1" {
			t.Fatalf("needRearm returned stale Set 1 after Set 2 became live: got %+v", snap)
		}
	})
}

func TestLearnSetCache_R4Regressions(t *testing.T) {
	t.Run("S1_Variables_and_Clocks_large_payloads_rejected_with_ErrLearnSetTooLarge", func(t *testing.T) {
		store := newTestLearnSetStore()
		cache := NewLearnSetCacheWithLimits(store, LearnSetCacheLimits{
			MaxKeys:        8,
			MaxMocksPerKey: 100,
			MaxBytesPerKey: 4096,
			MaxTotalBytes:  16384,
		})
		big := string(make([]byte, 5000))

		cases := []struct {
			name string
			mock *models.Mock
		}{
			{
				name: "variables_recorded_large",
				mock: &models.Mock{
					Name: "var-big",
					Kind: models.HTTP,
					Spec: models.MockSpec{
						HTTPReq: &models.HTTPReq{URL: "/tok", Body: `{"a":1}`},
						Variables: models.MockVariables{
							"tok": {Recorded: big},
						},
					},
				},
			},
			{
				name: "variables_byform_why_large",
				mock: &models.Mock{
					Name: "var-byform",
					Kind: models.HTTP,
					Spec: models.MockSpec{
						HTTPReq: &models.HTTPReq{URL: "/ts", Body: `{"a":1}`},
						Variables: models.MockVariables{
							"ts": {
								Recorded: "2026-12-30",
								ByForm: map[string]models.ClockOffset{
									"body.ts": {Why: big},
								},
							},
						},
					},
				},
			},
			{
				name: "clocks_why_large",
				mock: &models.Mock{
					Name: "clock-big",
					Kind: models.HTTP,
					Spec: models.MockSpec{
						HTTPReq: &models.HTTPReq{URL: "/clk", Body: `{"a":1}`},
						Clocks: map[string]models.ClockOffset{
							"body.at": {Why: big},
						},
					},
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				k := LearnSetCacheKey{Kind: models.HTTP, Namespace: tc.name}
				var scans atomic.Int64
				for call := 0; call < 5; call++ {
					snap, ok, err := cache.GetOrLoad(context.Background(), k, func(_ context.Context) ([]*models.Mock, bool, error) {
						scans.Add(1)
						return []*models.Mock{tc.mock}, true, nil
					})
					if !errors.Is(err, ErrLearnSetTooLarge) || ok || snap != nil {
						t.Fatalf("%s call %d: expected ErrLearnSetTooLarge, got snap=%v ok=%v err=%v (est=%d)",
							tc.name, call, snap, ok, err, EstimateLearnSetMockBytes(tc.mock))
					}
				}
				if scans.Load() != 1 {
					t.Fatalf("%s: expected 1 scan across 5 calls, got %d", tc.name, scans.Load())
				}
			})
		}
	})

	t.Run("L1_post_acquire_cancel_never_underflows_ActiveLoads", func(t *testing.T) {
		store := newTestLearnSetStore()
		cache := NewLearnSetCacheWithLimits(store, LearnSetCacheLimits{
			MaxConcurrentLoads: 1,
		})
		// Hold the sole semaphore slot, cancel loadCtx before runLeader acquires it
		// OR race post-acquire cancel directly, and verify ActiveLoads stays 0.
		for iter := 0; iter < 50; iter++ {
			k1 := LearnSetCacheKey{Kind: models.GENERIC, Namespace: fmt.Sprintf("a-%d", iter)}
			k2 := LearnSetCacheKey{Kind: models.GENERIC, Namespace: fmt.Sprintf("b-%d", iter)}
			entered := make(chan struct{})
			release := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, _, _ = cache.GetOrLoad(context.Background(), k1, func(ctx context.Context) ([]*models.Mock, bool, error) {
					close(entered)
					select {
					case <-release:
					case <-ctx.Done():
						return nil, false, ctx.Err()
					}
					return makeLearnSetTestMocks("a", 1), true, nil
				})
			}()
			<-entered
			go func() {
				defer wg.Done()
				_, _, _ = cache.GetOrLoad(context.Background(), k2, func(_ context.Context) ([]*models.Mock, bool, error) {
					return makeLearnSetTestMocks("b", 1), true, nil
				})
			}()
			time.Sleep(time.Millisecond)
			close(release)
			cache.Reset()
			wg.Wait()
			if st := cache.Stats(); st.ActiveLoads < 0 {
				t.Fatalf("iter %d: ActiveLoads underflowed to %d", iter, st.ActiveLoads)
			}
		}
		if st := cache.Stats(); st.ActiveLoads != 0 {
			t.Fatalf("expected ActiveLoads=0 after drain, got %+v", st)
		}
	})

	t.Run("L2_PostgresV3_nonUTC_timestamps_and_7level_JSONB_cache_cleanly", func(t *testing.T) {
		store := newTestLearnSetStore()
		cache := NewLearnSetCache(store)
		loc, err := time.LoadLocation("America/New_York")
		if err != nil {
			loc = time.FixedZone("EDT", -4*3600)
		}
		binds := make(models.PostgresV3Cells, 80)
		for i := range binds {
			binds[i] = models.PostgresV3Cell{Value: time.Date(2026, 12, 30, 12, 0, i%60, 0, loc)}
		}
		var nested any = "leaf-ok"
		for i := 0; i < 7; i++ {
			nested = map[string]any{"k": nested}
		}
		binds = append(binds, models.PostgresV3Cell{Value: nested})

		m := &models.Mock{
			Name: "pgv3-valid",
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeQuery,
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "SELECT $1",
						BindValues:    binds,
					},
				},
			},
		}
		k := LearnSetCacheKey{Kind: models.PostgresV3, Namespace: "pg-valid"}
		snap, ok, err := cache.GetOrLoad(context.Background(), k, func(_ context.Context) ([]*models.Mock, bool, error) {
			return []*models.Mock{m}, true, nil
		})
		if err != nil || !ok || snap == nil || snap.Len() != 1 {
			t.Fatalf("valid PostgresV3 with 80 non-UTC timestamps and 7-level JSONB failed: snap=%v ok=%v err=%v", snap, ok, err)
		}
	})

	t.Run("T1_200_concurrent_callers_oversized_one_scan_all_ErrLearnSetTooLarge", func(t *testing.T) {
		store := newTestLearnSetStore()
		lim := LearnSetCacheLimits{
			MaxKeys:        4,
			MaxMocksPerKey: 100,
			MaxBytesPerKey: 4096,
			MaxTotalBytes:  8192,
		}
		cache := NewLearnSetCacheWithLimits(store, lim)
		key := LearnSetCacheKey{Kind: models.HTTP, Namespace: "conc-over"}
		big := string(make([]byte, 5000))
		var scans atomic.Int64
		loader := func(_ context.Context) ([]*models.Mock, bool, error) {
			scans.Add(1)
			time.Sleep(10 * time.Millisecond)
			return []*models.Mock{{
				Name: "over",
				Kind: models.HTTP,
				Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Body: big}},
			}}, true, nil
		}

		const callers = 200
		var wg sync.WaitGroup
		errs := make([]error, callers)
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				snap, ok, err := cache.GetOrLoad(context.Background(), key, loader)
				if ok || snap != nil {
					errs[idx] = fmt.Errorf("expected nil snap/ok=false, got snap=%v ok=%v", snap, ok)
					return
				}
				errs[idx] = err
			}(i)
		}
		wg.Wait()
		for i := 0; i < callers; i++ {
			if !errors.Is(errs[i], ErrLearnSetTooLarge) {
				t.Fatalf("caller %d expected ErrLearnSetTooLarge, got %v", i, errs[i])
			}
		}
		if scans.Load() != 1 {
			t.Fatalf("expected 1 scan across 200 concurrent callers, got %d", scans.Load())
		}
		if st := cache.Stats(); st.Builds != 1 || st.TooLargeKeys != 1 || st.Entries != 0 {
			t.Fatalf("unexpected stats: %+v", st)
		}
	})

	t.Run("T2_ProjectLearnSetMock_strips_all_9_response_families_without_mutating_caller", func(t *testing.T) {
		origResp := &models.PostgresV3Response{}
		origSE := &models.PostgresV3SideEffects{}
		orig := &models.Mock{
			Name: "all-9",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:             &models.HTTPReq{URL: "/a", Body: "req"},
				HTTPResp:            &models.HTTPResp{Body: "resp"},
				HTTP2Resp:           &models.HTTP2Resp{Body: "h2resp"},
				GenericResponses:    []models.Payload{{}},
				GRPCResp:            &models.GrpcResp{Body: models.GrpcLengthPrefixedMessage{DecodedData: "g"}},
				DNSResp:             &models.DNSResp{Answers: []string{"1.2.3.4"}},
				MongoResponses:      []models.MongoResponse{{}},
				MySQLResponses:      []mysql.Response{{}},
				PostgresResponsesV2: []postgres.Response{{}},
				PostgresV3: &models.PostgresV3Spec{
					Type:      models.PostgresV3TypeQuery,
					Catalog:   &models.PostgresV3CatalogSpec{},
					Data:      &models.PostgresV3DataSpec{Table: "t"},
					Generator: &models.PostgresV3GeneratorSpec{},
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "SELECT 1",
						Response:      origResp,
						SideEffects:   origSE,
					},
				},
			},
		}
		orig.SetStoredSize(1 << 20)

		proj := ProjectLearnSetMock(orig)
		if proj.Spec.HTTPResp != nil || proj.Spec.HTTP2Resp != nil ||
			len(proj.Spec.GenericResponses) != 0 || proj.Spec.GRPCResp != nil ||
			proj.Spec.DNSResp != nil || len(proj.Spec.MongoResponses) != 0 ||
			len(proj.Spec.MySQLResponses) != 0 || len(proj.Spec.PostgresResponsesV2) != 0 ||
			proj.Spec.PostgresV3.Catalog != nil || proj.Spec.PostgresV3.Data != nil ||
			proj.Spec.PostgresV3.Generator != nil || proj.Spec.PostgresV3.Query.Response != nil ||
			proj.Spec.PostgresV3.Query.SideEffects != nil || proj.StoredSize() != 0 {
			t.Fatalf("ProjectLearnSetMock retained response data: %+v", proj.Spec)
		}
		if orig.Spec.PostgresV3.Query.Response != origResp || orig.Spec.PostgresV3.Query.SideEffects != origSE {
			t.Fatalf("ProjectLearnSetMock mutated caller's original PostgresV3QuerySpec")
		}
	})

	t.Run("T3_tooLarge_lifecycle_transient_errors_not_cached_and_midSetSlide_stays_armed", func(t *testing.T) {
		store := newTestLearnSetStore()
		cache := NewLearnSetCache(store)

		transientErrs := []struct {
			name   string
			loader LearnSetLoader
		}{
			{"nil_mock", func(_ context.Context) ([]*models.Mock, bool, error) { return []*models.Mock{nil}, true, nil }},
			{"panic", func(_ context.Context) ([]*models.Mock, bool, error) { panic("boom") }},
			{"io_err", func(_ context.Context) ([]*models.Mock, bool, error) { return nil, false, errors.New("io fail") }},
		}
		for _, tc := range transientErrs {
			k := LearnSetCacheKey{Kind: models.HTTP, Namespace: "tr-" + tc.name}
			var calls atomic.Int64
			for i := 0; i < 3; i++ {
				_, _, _ = cache.GetOrLoad(context.Background(), k, func(ctx context.Context) ([]*models.Mock, bool, error) {
					calls.Add(1)
					return tc.loader(ctx)
				})
			}
			if calls.Load() != 3 {
				t.Fatalf("%s: transient failure was cached (calls=%d)", tc.name, calls.Load())
			}
		}

		// Remembered tooLarge survives mid-set slide while staying armed, then drops on closeStore/rulesGen/Reset.
		k := LearnSetCacheKey{Kind: models.HTTP, Namespace: "tl-life"}
		_, _, err := cache.GetOrLoad(context.Background(), k, func(_ context.Context) ([]*models.Mock, bool, error) {
			return nil, false, ErrLearnSetTooLarge
		})
		if !errors.Is(err, ErrLearnSetTooLarge) {
			t.Fatalf("expected ErrLearnSetTooLarge, got %v", err)
		}
		store.fireMidSetSlide()
		if st := cache.Stats(); st.TooLargeKeys != 1 {
			t.Fatalf("mid-set slide should preserve TooLargeKeys=1, got %+v", st)
		}
		store.advanceRules()
		store.fireMidSetSlide()
		if st := cache.Stats(); st.TooLargeKeys != 0 {
			t.Fatalf("rulesGen advance should clear TooLargeKeys, got %+v", st)
		}
		// Re-populate tooLarge and verify mid-set slide keeps hook armed so closeStore clears it.
		_, _, _ = cache.GetOrLoad(context.Background(), k, func(_ context.Context) ([]*models.Mock, bool, error) {
			return nil, false, ErrLearnSetTooLarge
		})
		store.fireMidSetSlide()
		store.closeStore()
		if st := cache.Stats(); st.TooLargeKeys != 0 {
			t.Fatalf("closeStore after mid-set slide leaked TooLargeKeys: %+v", st)
		}
	})
}

func TestLearnSetCache_R5Regressions(t *testing.T) {
	t.Run("S1_nested_time_slice_respects_budget_and_fails_closed_fast", func(t *testing.T) {
		// Deterministic clockless budget check: 100 time.Time leaves must exhaust
		// a 10-node budget and depth > 24 must fail closed even on a time.Time leaf.
		smallBudget := 10
		if _, ok := estimateReflectBytes(reflect.ValueOf(make([]time.Time, 100)), 0, &smallBudget); ok {
			t.Fatalf("expected []time.Time(100) to exhaust 10-node budget, remaining=%d", smallBudget)
		}
		depthBudget := 100
		if _, ok := estimateReflectBytes(reflect.ValueOf(time.Now()), 25, &depthBudget); ok {
			t.Fatalf("expected time.Time at depth 25 to fail closed")
		}

		// Nested [][]time.Time with shared inner slice must hit the node budget
		// promptly instead of executing hundreds of millions of reflect iterations.
		inner := make([]time.Time, 10_000)
		outer := make([][]time.Time, 2_000)
		for i := range outer {
			outer[i] = inner
		}
		m := &models.Mock{
			Name: "pgv3-time-bomb",
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeQuery,
					Query: &models.PostgresV3QuerySpec{
						BindValues: models.PostgresV3Cells{{Value: outer}},
					},
				},
			},
		}
		est := EstimateLearnSetMockBytes(m)
		if est <= DefaultLearnSetMaxBytesPerKey {
			t.Fatalf("expected nested [][]time.Time to fail closed > %d, got %d", DefaultLearnSetMaxBytesPerKey, est)
		}
	})

	t.Run("S2_empty_Mongo_MySQL_PostgresV2_Packets_rejected_with_ErrLearnSetTooLarge", func(t *testing.T) {
		store := newTestLearnSetStore()
		cache := NewLearnSetCacheWithLimits(store, LearnSetCacheLimits{
			MaxKeys:        8,
			MaxMocksPerKey: 100,
			MaxBytesPerKey: 4096,
			MaxTotalBytes:  16384,
		})
		cases := []struct {
			name string
			mock *models.Mock
		}{
			{
				name: "empty_mongo_requests",
				mock: &models.Mock{
					Name: "mongo-empty",
					Kind: models.Mongo,
					Spec: models.MockSpec{
						MongoRequests: make([]models.MongoRequest, 200),
					},
				},
			},
			{
				name: "empty_mysql_requests",
				mock: &models.Mock{
					Name: "mysql-empty",
					Kind: models.MySQL,
					Spec: models.MockSpec{
						MySQLRequests: make([]mysql.Request, 200),
					},
				},
			},
			{
				name: "empty_postgresv2_packets",
				mock: &models.Mock{
					Name: "pgv2-empty",
					Kind: models.PostgresV2,
					Spec: models.MockSpec{
						PostgresRequestsV2: []postgres.Request{
							{PacketBundle: postgres.PacketBundle{Packets: make([]postgres.Packet, 200)}},
						},
					},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				k := LearnSetCacheKey{Kind: tc.mock.Kind, Namespace: tc.name}
				var scans atomic.Int64
				for call := 0; call < 3; call++ {
					snap, ok, err := cache.GetOrLoad(context.Background(), k, func(_ context.Context) ([]*models.Mock, bool, error) {
						scans.Add(1)
						return []*models.Mock{tc.mock}, true, nil
					})
					if !errors.Is(err, ErrLearnSetTooLarge) || ok || snap != nil {
						t.Fatalf("%s call %d: expected ErrLearnSetTooLarge, got snap=%v ok=%v err=%v (est=%d)",
							tc.name, call, snap, ok, err, EstimateLearnSetMockBytes(tc.mock))
					}
				}
				if scans.Load() != 1 {
					t.Fatalf("%s: expected 1 scan across 3 calls, got %d", tc.name, scans.Load())
				}
			})
		}
	})

	t.Run("L1_empty_ClockOffset_exact_struct_size_and_cyclic_pointer_fail_closed", func(t *testing.T) {
		clocks := make(map[string]models.ClockOffset, 20)
		for i := 0; i < 20; i++ {
			clocks[fmt.Sprintf("k%02d", i)] = models.ClockOffset{}
		}
		m := &models.Mock{
			Name: "clk-20",
			Kind: models.HTTP,
			Spec: models.MockSpec{Clocks: clocks},
		}
		if est := EstimateLearnSetMockBytes(m); est < 20*312 {
			t.Fatalf("expected 20 ClockOffset entries to charge >= %d B, got %d B", 20*312, est)
		}

		type cyclicNode struct{ Next *cyclicNode }
		cyc := &cyclicNode{}
		cyc.Next = cyc
		mCyc := &models.Mock{
			Name: "pgv3-cyclic",
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeQuery,
					Query: &models.PostgresV3QuerySpec{
						BindValues: models.PostgresV3Cells{{Value: cyc}},
					},
				},
			},
		}
		if est := EstimateLearnSetMockBytes(mCyc); est <= DefaultLearnSetMaxBytesPerKey {
			t.Fatalf("expected cyclic pointer to fail closed > %d, got %d", DefaultLearnSetMaxBytesPerKey, est)
		}
	})
}
