package mocknoise

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

type r9RestageStore struct {
	mu       sync.Mutex
	gen      uint64
	rulesGen uint64
	hooks    []func()
}

func (s *r9RestageStore) RecordedSetGen() (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen, s.gen != 0
}

func (s *r9RestageStore) StagingEpoch() (uint64, bool) { return 0, false }

func (s *r9RestageStore) RulesGen() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rulesGen
}

func (s *r9RestageStore) KeptGen(gen uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return gen != 0 && gen == s.gen
}

func (s *r9RestageStore) WhenRestaged(_ any, release func()) bool {
	s.mu.Lock()
	s.hooks = append(s.hooks, release)
	s.mu.Unlock()
	return true
}

func (s *r9RestageStore) advance(gen uint64) {
	s.mu.Lock()
	s.gen = gen
	hooks := append([]func(){}, s.hooks...)
	s.hooks = nil
	s.mu.Unlock()
	for _, h := range hooks {
		if h != nil {
			h()
		}
	}
}

func TestCollectForLearn_517f81d_S1ToS4AndParity(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
	})

	t.Run("S1_StaleSetGenCannotPoisonNewerSetGen", func(t *testing.T) {
		cache := NewLearnCollectCache()
		mSet1 := makeCollectTestMock("m-set1-http", `{"cust":"set1-alice"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mSet2Redis := makeCollectTestMock("m-set2-redis", `{"cust":"set2-redis"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mSet2Redis.Kind = models.GENERIC
		mSet2HTTP := makeCollectTestMock("m-set2-http", `{"cust":"set2-bob"}`, t0.Add(12*time.Second), models.LifetimePerTest)

		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		var aCalls atomic.Int32

		doneA := make(chan bool, 1)
		go func() {
			_, ok := CollectForLearn(LearnCollectRequest{
				Cache:          cache,
				SetGen:         1,
				Kind:           models.HTTP,
				Scope:          ScopeOpenTest,
				ShapeKey:       "POST:/items",
				WindowSchedule: sched,
				CurrentStart:   t0.Add(10 * time.Second),
				CurrentEnd:     t0.Add(20 * time.Second),
				FirstTestStart: t0.Add(10 * time.Second),
				Source: func(visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
					if aCalls.Add(1) == 1 {
						once.Do(func() { close(started) })
						<-release
					}
					visit(mSet1.Name, func() (*models.Mock, error) { return mSet1, nil })
					return true, nil
				},
				ShapeOf: func(*models.Mock) (string, bool) { return "POST:/items", true },
				Fields:  simpleJSONCollectFields,
			})
			doneA <- ok
		}()

		<-started
		// Advance SetGen to 2 on a different key while SetGen=1 HTTP load is in flight.
		recsB, okB := CollectForLearn(LearnCollectRequest{
			Cache:          cache,
			SetGen:         2,
			Kind:           models.GENERIC,
			CacheNamespace: "redis",
			Scope:          ScopeOpenTest,
			ShapeKey:       "GET:k",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{mSet2Redis}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "GET:k", true },
			Fields:         simpleJSONCollectFields,
		})
		if !okB || len(recsB) != 1 || recsB[0].mock.Name != "m-set2-redis" {
			t.Fatalf("SetGen=2 redis scan failed: ok=%v len=%d", okB, len(recsB))
		}

		close(release)
		if okA := <-doneA; okA {
			t.Fatalf("S1: stale SetGen=1 caller must fail closed after SetGen advanced to 2")
		}

		// SetGen=2 HTTP caller MUST see m-set2-http, NEVER Set 1's m-set1-http.
		recsC, okC := CollectForLearn(LearnCollectRequest{
			Cache:          cache,
			SetGen:         2,
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{mSet2HTTP}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		})
		if !okC || len(recsC) != 1 || recsC[0].mock.Name != "m-set2-http" {
			got := ""
			if len(recsC) > 0 && recsC[0].mock != nil {
				got = recsC[0].mock.Name
			}
			t.Fatalf("S1: SetGen=2 HTTP caller poisoned by Set 1: ok=%v len=%d got=%q", okC, len(recsC), got)
		}
	})

	t.Run("S2_CachedSourceNilMockFailsClosed", func(t *testing.T) {
		cache := NewLearnCollectCache()
		m2 := makeCollectTestMock("m2-t2", `{"k":"v2"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		recs, known, ok := CollectForLearnWithKnown(LearnCollectRequest{
			Cache:          cache,
			SetGen:         10,
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source: func(visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
				if !visit("m1-t1", func() (*models.Mock, error) { return nil, nil }) {
					return true, nil
				}
				visit(m2.Name, func() (*models.Mock, error) { return m2, nil })
				return true, nil
			},
			ShapeOf: func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:  simpleJSONCollectFields,
		})
		if ok || len(recs) != 0 {
			t.Fatalf("S2: nil mock on cached Source must fail closed; got ok=%v len=%d", ok, len(recs))
		}
		if _, comp := known("m2-t2", "v1"); comp {
			t.Fatalf("S2: nil mock failure must report known comp=false")
		}
	})

	t.Run("S3_DifferingCapsIsolation_And_ForeignKindSkipsShapeOf", func(t *testing.T) {
		all := make([]*models.Mock, 30)
		for i := range all {
			all[i] = makeCollectTestMock(
				fmt.Sprintf("m-c-%02d", i),
				fmt.Sprintf(`{"k":"v-%02d"}`, i),
				t0.Add(12*time.Second),
				models.LifetimePerTest,
			)
		}
		cache := NewLearnCollectCache()
		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once

		doneSmall := make(chan bool, 1)
		go func() {
			_, ok := CollectForLearn(LearnCollectRequest{
				Cache:              cache,
				SetGen:             20,
				Kind:               models.HTTP,
				Scope:              ScopeOpenTest,
				ShapeKey:           "POST:/items",
				WindowSchedule:     sched,
				CurrentStart:       t0.Add(10 * time.Second),
				CurrentEnd:         t0.Add(20 * time.Second),
				FirstTestStart:     t0.Add(10 * time.Second),
				MaxTotalRecordings: 5,
				Source: func(visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
					once.Do(func() { close(started) })
					<-release
					return sliceCollectSource(all, true, nil)(visit)
				},
				ShapeOf: func(*models.Mock) (string, bool) { return "POST:/items", true },
				Fields:  simpleJSONCollectFields,
			})
			doneSmall <- ok
		}()

		<-started
		doneDefault := make(chan int, 1)
		go func() {
			recs, ok := CollectForLearn(LearnCollectRequest{
				Cache:          cache,
				SetGen:         20,
				Kind:           models.HTTP,
				Scope:          ScopeOpenTest,
				ShapeKey:       "POST:/items",
				WindowSchedule: sched,
				CurrentStart:   t0.Add(10 * time.Second),
				CurrentEnd:     t0.Add(20 * time.Second),
				FirstTestStart: t0.Add(10 * time.Second),
				Source:         sliceCollectSource(all, true, nil),
				ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
				Fields:         simpleJSONCollectFields,
			})
			if !ok {
				doneDefault <- -1
				return
			}
			doneDefault <- len(recs)
		}()

		// Give caller 2 time to enter GetOrLoad before releasing caller 1.
		time.Sleep(15 * time.Millisecond)
		close(release)

		if okSmall := <-doneSmall; okSmall {
			t.Fatalf("S3: MaxTotalRecordings=5 on 30 mocks must return complete=false")
		}
		if got2 := <-doneDefault; got2 != len(all) {
			t.Fatalf("S3: concurrent default-cap caller poisoned by small-cap caller: got %d want %d", got2, len(all))
		}
		recs3, ok3 := CollectForLearn(LearnCollectRequest{
			Cache:          cache,
			SetGen:         20,
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource(all, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		})
		if !ok3 || len(recs3) != len(all) {
			t.Fatalf("S3: subsequent default-cap caller poisoned by small-cap markCapped: ok=%v len=%d", ok3, len(recs3))
		}

		// Foreign Kind must never be passed to req.ShapeOf.
		pgMock := makeCollectTestMock("m-pg", `{"k":"pg"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		pgMock.Kind = models.PostgresV2
		httpMock := makeCollectTestMock("m-http", `{"k":"http"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		var sawForeign atomic.Bool
		recsK, okK := CollectForLearn(LearnCollectRequest{
			Cache:          NewLearnCollectCache(),
			SetGen:         21,
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{pgMock, httpMock}, true, nil),
			ShapeOf: func(m *models.Mock) (string, bool) {
				if m.Kind != models.HTTP {
					sawForeign.Store(true)
				}
				return "POST:/items", true
			},
			Fields: simpleJSONCollectFields,
		})
		if !okK || len(recsK) != 1 || sawForeign.Load() {
			t.Fatalf("S3: ShapeOf must not be called on foreign Kind: ok=%v len=%d sawForeign=%v", okK, len(recsK), sawForeign.Load())
		}
	})

	t.Run("S4_ExternalSetCacheRestageClearsDerivedNoSet2Lockout", func(t *testing.T) {
		st := &r9RestageStore{gen: 1}
		shared := NewLearnSetCache(st)
		eng := &Engine{collectCache: NewLearnCollectCache()}
		mGen := makeCollectTestMock("m-gen", `{"k":"v"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mGen.Kind = models.GENERIC

		// Fill all 16 namespaces in Set 1.
		for i := 0; i < maxLearnCollectCacheEntriesPerSet; i++ {
			recs, ok := CollectForLearn(LearnCollectRequest{
				Engine:         eng,
				SetCache:       shared,
				Kind:           models.GENERIC,
				CacheNamespace: fmt.Sprintf("ns-%d", i),
				Scope:          ScopeOpenTest,
				ShapeKey:       "OP",
				WindowSchedule: sched,
				CurrentStart:   t0.Add(10 * time.Second),
				CurrentEnd:     t0.Add(20 * time.Second),
				FirstTestStart: t0.Add(10 * time.Second),
				Source:         sliceCollectSource([]*models.Mock{mGen}, true, nil),
				ShapeOf:        func(*models.Mock) (string, bool) { return "OP", true },
				Fields:         simpleJSONCollectFields,
			})
			if !ok || len(recs) != 1 {
				t.Fatalf("S4 Set 1 ns-%d failed: ok=%v len=%d", i, ok, len(recs))
			}
		}

		// Restage to Set 2 and call a brand-new namespace ns-16.
		st.advance(2)
		recs2, ok2 := CollectForLearn(LearnCollectRequest{
			Engine:         eng,
			SetCache:       shared,
			Kind:           models.GENERIC,
			CacheNamespace: "ns-16",
			Scope:          ScopeOpenTest,
			ShapeKey:       "OP",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{mGen}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "OP", true },
			Fields:         simpleJSONCollectFields,
		})
		if !ok2 || len(recs2) != 1 {
			t.Fatalf("S4: Set 2 ns-16 locked out by Set 1 derived entries: ok=%v len=%d", ok2, len(recs2))
		}
	})

	t.Run("L1_L2_JSONBudgetExactFloatNilAndNewlineParity", func(t *testing.T) {
		// L1a: 170 float64(1e20) encodes to 3,741 bytes (> 1024), must fail pre-check.
		floats := make([]any, 170)
		for i := range floats {
			floats[i] = float64(1e20)
		}
		rem := maxCollectJSONNodes
		bud := 1024
		if checkCollectJSONShape(floats, 0, &rem, &bud) {
			t.Fatalf("L1a: 170 float64(1e20) must exceed 1024-byte pre-check budget")
		}

		// L1b: nil []any encodes as "null" (4B), so {"a":null} is 10B (> 8B).
		rem2 := maxCollectJSONNodes
		bud2 := 8
		if checkCollectJSONShape(map[string]any{"a": ([]any)(nil)}, 0, &rem2, &bud2) {
			t.Fatalf("L1b: nil slice encodes as 4-byte null; map must exceed 8-byte pre-check")
		}

		// L2: \n escapes to 2 bytes (\n), not 6 bytes (\u000a), matching raw JSON parity.
		nlVal := strings.Repeat("\n", 2000)
		if _, ok := marshalBoundedJSON(map[string]any{"k": nlVal}, 4010); !ok {
			t.Fatalf("L2: 2000 newlines encode to 4008 bytes <= 4010; must succeed for raw/decoded parity")
		}
	})
}
