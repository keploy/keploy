package mocknoise

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

type startServeTestStore struct {
	mu      sync.RWMutex
	byKey   map[string][]string
	byName  map[string]*models.Mock
	claimed map[string]bool
	loads   atomic.Int64
	ranges  atomic.Int64
	active  atomic.Bool
}

func newStartServeTestStore() *startServeTestStore {
	s := &startServeTestStore{
		byKey:   make(map[string][]string),
		byName:  make(map[string]*models.Mock),
		claimed: make(map[string]bool),
	}
	s.active.Store(true)
	return s
}

func (s *startServeTestStore) add(name string, m *models.Mock, keys ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m.Name = name
	s.byName[name] = m
	for _, k := range keys {
		s.byKey[k] = append(s.byKey[k], name)
	}
}

func (s *startServeTestStore) rangeByKey(key string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	s.ranges.Add(1)
	if !s.active.Load() {
		return false, nil
	}
	s.mu.RLock()
	names := s.byKey[key]
	s.mu.RUnlock()
	for _, name := range names {
		n := name
		keep := visit(n, func() (*models.Mock, error) {
			return s.loadByName(n)
		})
		if !keep {
			break
		}
	}
	return true, nil
}

func (s *startServeTestStore) loadByName(name string) (*models.Mock, error) {
	s.loads.Add(1)
	s.mu.RLock()
	m := s.byName[name]
	s.mu.RUnlock()
	return m, nil
}

func (s *startServeTestStore) claimOnce(rec *models.Mock) (*models.Mock, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.claimed[rec.Name] {
		return nil, false, nil
	}
	s.claimed[rec.Name] = true
	return rec, true, nil
}

func (s *startServeTestStore) claimRepeatable(rec *models.Mock) (*models.Mock, bool, error) {
	return rec, true, nil
}

func makeStartMock(name, shape, customer, seq, opDetail, jwt string) *models.Mock {
	return &models.Mock{
		Name: name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"shape":     shape,
				"customer":  customer,
				"seq":       seq,
				"op_detail": opDetail,
				"auth_jwt":  jwt,
			},
		},
	}
}

// TestStartServe_Row1_CollidingCounterWithCustomerWHO verifies that when a
// live request carries a monotonic request counter that collides with ANOTHER
// customer's recording alongside its own recorded customer WHO (e.g. ZooKeeper
// startcoll-: 300 calls across 30,000 recordings), the colliding counter NEVER
// rules out the customer's recording and NEVER serves the wrong customer.
func TestStartServe_Row1_CollidingCounterWithCustomerWHO(t *testing.T) {
	const (
		totalRecordings = 30000
		liveCalls       = 300
	)
	store := newStartServeTestStore()
	for i := 1; i <= totalRecordings; i++ {
		name := fmt.Sprintf("zk-rec-%05d", i)
		cust := fmt.Sprintf("cust-zk-%05d", i)
		seq := fmt.Sprintf("%d", i)
		m := makeStartMock(name, "zk:get:/app/cfg", cust, seq, "get", "")
		// Index both the request counter and the customer identity (plus shared shape).
		store.add(name, m, seq, cust, "zk:get:/app/cfg")
	}

	idx := NewStartServeIndex()
	defer idx.Close()

	var (
		rightCnt   atomic.Int64
		wrongCnt   atomic.Int64
		refusedCnt atomic.Int64
		start      = make(chan struct{})
		wg         sync.WaitGroup
	)
	wg.Add(liveCalls)
	for i := 1; i <= liveCalls; i++ {
		callNum := i
		go func() {
			defer wg.Done()
			<-start
			// Customer callNum sends a shifted counter that belongs to a DIFFERENT customer!
			cust := fmt.Sprintf("cust-zk-%05d", callNum)
			collidingCounter := fmt.Sprintf("%d", callNum+1000)
			wantName := fmt.Sprintf("zk-rec-%05d", callNum)

			res, err := StartServe(context.Background(), idx, StartServeSpec{
				ShapeKey: "zk:get:/app/cfg",
				// Counter is placed FIRST so any counter-first exclusion bug fails loudly.
				Keys: []string{collidingCounter, cust, "zk:get:/app/cfg"},
				LiveWHO: StartWHOSet{
					Complete: true,
					Places:   []StartWHOPlace{{Path: "customer", Value: cust}},
				},
				RangeByKey: store.rangeByKey,
				LoadByName: store.loadByName,
				Same: func(rec *models.Mock) bool {
					return rec.Spec.Metadata["shape"] == "zk:get:/app/cfg" &&
						rec.Spec.Metadata["op_detail"] == "get"
				},
				RecWHO: func(rec *models.Mock) StartWHOSet {
					return StartWHOSet{
						Complete: true,
						Places:   []StartWHOPlace{{Path: "customer", Value: rec.Spec.Metadata["customer"]}},
					}
				},
				Claim: store.claimOnce,
			})
			if err != nil {
				refusedCnt.Add(1)
				return
			}
			if !res.Hit || res.Fallback || res.Mock == nil {
				refusedCnt.Add(1)
				return
			}
			if res.Mock.Name == wantName {
				rightCnt.Add(1)
			} else {
				wrongCnt.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if rightCnt.Load() != liveCalls || wrongCnt.Load() != 0 || refusedCnt.Load() != 0 {
		t.Fatalf("Row1 colliding counter: right=%d/%d wrong=%d refused=%d",
			rightCnt.Load(), liveCalls, wrongCnt.Load(), refusedCnt.Load())
	}
	// Each call probes collidingCounter (1 load, rejected by WHO) + cust (1 load, served).
	// Shared shape key ("zk:get:/app/cfg") has 30,000 postings and MUST be skipped with 0 decodes.
	if loads := store.loads.Load(); loads > 2*liveCalls {
		t.Fatalf("Row1 colliding counter loaded %d recordings (want <= %d; wide shape key must not decode)", loads, 2*liveCalls)
	}
}

// TestStartServe_Row26_300ConcurrentCallsCounts verifies Row 26: 300 concurrent
// similar calls across 5,000 startup recordings with raw UUID keys -> 300/300
// right, 0 wrong, <=300 loads (1.0/call), <=1 build, under -race.
func TestStartServe_Row26_300ConcurrentCallsCounts(t *testing.T) {
	const (
		poolSize = 5000
		calls    = 300
	)
	store := newStartServeTestStore()
	for i := 1; i <= poolSize; i++ {
		name := fmt.Sprintf("m-start-%05d", i)
		rawID := fmt.Sprintf("33333333-3333-4333-8333-%012d", i)
		email := fmt.Sprintf("boot-%05d@start.test", i)
		m := makeStartMock(name, "bootstrap_config", email, "", "read", "")
		store.add(name, m, rawID, email, "bootstrap_config")
	}

	idx := NewStartServeIndex()
	defer idx.Close()

	var (
		rightCnt atomic.Int64
		wrongCnt atomic.Int64
		start    = make(chan struct{})
		wg       sync.WaitGroup
	)
	wg.Add(calls)
	for i := 0; i < calls; i++ {
		k := i
		go func() {
			defer wg.Done()
			<-start
			recNum := (k*13)%poolSize + 1
			rawID := fmt.Sprintf("33333333-3333-4333-8333-%012d", recNum)
			email := fmt.Sprintf("boot-%05d@start.test", recNum)
			wantName := fmt.Sprintf("m-start-%05d", recNum)

			res, err := StartServe(context.Background(), idx, StartServeSpec{
				ShapeKey: "bootstrap_config",
				Keys:     []string{rawID, email, "bootstrap_config"},
				LiveWHO: StartWHOSet{
					Complete: true,
					Places:   []StartWHOPlace{{Path: "email", Value: email}},
				},
				RangeByKey: store.rangeByKey,
				LoadByName: store.loadByName,
				Same: func(rec *models.Mock) bool {
					return rec.Spec.Metadata["shape"] == "bootstrap_config"
				},
				RecWHO: func(rec *models.Mock) StartWHOSet {
					return StartWHOSet{
						Complete: true,
						Places:   []StartWHOPlace{{Path: "email", Value: rec.Spec.Metadata["customer"]}},
					}
				},
				Claim: store.claimRepeatable,
			})
			if err != nil || !res.Hit || res.Fallback || res.Mock == nil {
				wrongCnt.Add(1)
				return
			}
			if res.Mock.Name == wantName {
				rightCnt.Add(1)
			} else {
				wrongCnt.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if rightCnt.Load() != calls || wrongCnt.Load() != 0 {
		t.Fatalf("Row26: right=%d/%d wrong=%d", rightCnt.Load(), calls, wrongCnt.Load())
	}
	// Deduplicating candidate name across rawID + email must keep loads <= 1 per call!
	if loads := store.loads.Load(); loads > calls {
		t.Fatalf("Row26: loads=%d want <= %d", loads, calls)
	}
}

// TestStartServe_Row27_WrongWHOOrCompleteCompareDisagrees verifies Row 27:
// a key-matched single recording is served ONLY when BOTH Same(rec) AND every
// WHO place (including >256B Bearer JWT without truncation) agree.
func TestStartServe_Row27_WrongWHOOrCompleteCompareDisagrees(t *testing.T) {
	jwtAlice := "Bearer " + strings.Repeat("a", 300)
	jwtAliceTailDiff := "Bearer " + strings.Repeat("a", 299) + "b"

	t.Run("raw_id_collision_wrong_jwt_over_256b", func(t *testing.T) {
		store := newStartServeTestStore()
		m := makeStartMock("m-alice", "cfg", "alice@start.test", "", "read_primary", jwtAlice)
		store.add("m-alice", m, "44444444-4444-4444-8444-000000000001")

		res, err := StartServe(context.Background(), NewStartServeIndex(), StartServeSpec{
			ShapeKey: "cfg",
			Keys:     []string{"44444444-4444-4444-8444-000000000001"},
			LiveWHO: StartWHOSet{
				Complete: true,
				Places: []StartWHOPlace{
					{Path: "email", Value: "alice@start.test"},
					{Path: "auth_jwt", Value: jwtAliceTailDiff},
				},
			},
			RangeByKey: store.rangeByKey,
			Same:       func(*models.Mock) bool { return true },
			RecWHO: func(rec *models.Mock) StartWHOSet {
				return StartWHOSet{
					Complete: true,
					Places: []StartWHOPlace{
						{Path: "email", Value: rec.Spec.Metadata["customer"]},
						{Path: "auth_jwt", Value: rec.Spec.Metadata["auth_jwt"]},
					},
				}
			},
			Claim: store.claimRepeatable,
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if res.Hit || !res.Fallback || res.Mock != nil {
			t.Fatalf("served wrong customer on >256B JWT tail diff: got %+v", res)
		}
	})

	t.Run("complete_compare_disagrees", func(t *testing.T) {
		store := newStartServeTestStore()
		m := makeStartMock("m-v1", "cfg", "alice@start.test", "", "read_primary", jwtAlice)
		store.add("m-v1", m, "44444444-4444-4444-8444-000000000002")

		res, err := StartServe(context.Background(), NewStartServeIndex(), StartServeSpec{
			ShapeKey: "cfg",
			Keys:     []string{"44444444-4444-4444-8444-000000000002"},
			LiveWHO: StartWHOSet{
				Complete: true,
				Places:   []StartWHOPlace{{Path: "email", Value: "alice@start.test"}},
			},
			RangeByKey: store.rangeByKey,
			Same: func(rec *models.Mock) bool {
				return rec.Spec.Metadata["op_detail"] == "write_replica"
			},
			RecWHO: func(rec *models.Mock) StartWHOSet {
				return StartWHOSet{
					Complete: true,
					Places:   []StartWHOPlace{{Path: "email", Value: rec.Spec.Metadata["customer"]}},
				}
			},
			Claim: store.claimRepeatable,
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if res.Hit || !res.Fallback || res.Mock != nil {
			t.Fatalf("served despite Same(rec)==false: got %+v", res)
		}
	})

	t.Run("missing_rec_who_place_disagrees", func(t *testing.T) {
		store := newStartServeTestStore()
		m := makeStartMock("m-owned", "cfg", "alice@start.test", "", "read", "")
		store.add("m-owned", m, "44444444-4444-4444-8444-000000000003")

		res, err := StartServe(context.Background(), NewStartServeIndex(), StartServeSpec{
			ShapeKey:   "cfg",
			Keys:       []string{"44444444-4444-4444-8444-000000000003"},
			LiveWHO:    StartWHOSet{Complete: true},
			RangeByKey: store.rangeByKey,
			Same:       func(*models.Mock) bool { return true },
			RecWHO: func(rec *models.Mock) StartWHOSet {
				return StartWHOSet{
					Complete: true,
					Places:   []StartWHOPlace{{Path: "email", Value: rec.Spec.Metadata["customer"]}},
				}
			},
			Claim: store.claimRepeatable,
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if res.Hit || !res.Fallback {
			t.Fatalf("served customer-owned mock to WHO-less live call: got %+v", res)
		}
	})
}

// TestStartServe_Row28_UnreadableWHONotAgreed verifies Row 28: any unreadable
// WHO set (Complete=false, >4096B, NUL, invalid UTF-8, duplicate path, empty
// path) counts as NOT agreed and fails closed even if a sibling mock agrees.
func TestStartServe_Row28_UnreadableWHONotAgreed(t *testing.T) {
	badSets := []struct {
		name string
		set  StartWHOSet
	}{
		{name: "incomplete", set: StartWHOSet{Complete: false}},
		{name: "oversized_4097b", set: StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: strings.Repeat("a", 4097)}}}},
		{name: "nul_in_value", set: StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: "a\x00b"}}}},
		{name: "invalid_utf8_value", set: StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: "a\xffb"}}}},
		{name: "duplicate_path", set: StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: "a@x"}, {Path: "email", Value: "b@x"}}}},
		{name: "empty_path", set: StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "", Value: "a@x"}}}},
	}

	for _, tc := range badSets {
		t.Run("rec_"+tc.name, func(t *testing.T) {
			store := newStartServeTestStore()
			m := makeStartMock("m-bad", "cfg", "alice@start.test", "", "read", "")
			store.add("m-bad", m, "k-unreadable")

			res, err := StartServe(context.Background(), NewStartServeIndex(), StartServeSpec{
				ShapeKey: "cfg",
				Keys:     []string{"k-unreadable"},
				LiveWHO: StartWHOSet{
					Complete: true,
					Places:   []StartWHOPlace{{Path: "email", Value: "alice@start.test"}},
				},
				RangeByKey: store.rangeByKey,
				Same:       func(*models.Mock) bool { return true },
				RecWHO:     func(*models.Mock) StartWHOSet { return tc.set },
				Claim:      store.claimRepeatable,
			})
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if res.Hit || !res.Fallback {
				t.Fatalf("unreadable RecWHO (%s) served: %+v", tc.name, res)
			}
		})

		t.Run("live_"+tc.name, func(t *testing.T) {
			store := newStartServeTestStore()
			m := makeStartMock("m-good", "cfg", "alice@start.test", "", "read", "")
			store.add("m-good", m, "k-good")

			res, err := StartServe(context.Background(), NewStartServeIndex(), StartServeSpec{
				ShapeKey:   "cfg",
				Keys:       []string{"k-good"},
				LiveWHO:    tc.set,
				RangeByKey: store.rangeByKey,
				Same:       func(*models.Mock) bool { return true },
				RecWHO: func(*models.Mock) StartWHOSet {
					return StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: "alice@start.test"}}}
				},
				Claim: store.claimRepeatable,
			})
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if res.Hit || !res.Fallback {
				t.Fatalf("unreadable LiveWHO (%s) served: %+v", tc.name, res)
			}
			if store.loads.Load() != 0 {
				t.Fatalf("unreadable LiveWHO should fail closed before loading recordings, got %d loads", store.loads.Load())
			}
		})
	}

	// Sibling unreadable candidate on the same narrow key must also fail closed.
	t.Run("sibling_unreadable_prevents_gambling", func(t *testing.T) {
		store := newStartServeTestStore()
		m1 := makeStartMock("m-good", "cfg", "alice@start.test", "", "read", "")
		m2 := makeStartMock("m-unreadable", "cfg", "unknown", "", "read", "")
		store.add("m-good", m1, "k-shared")
		store.add("m-unreadable", m2, "k-shared")

		res, err := StartServe(context.Background(), NewStartServeIndex(), StartServeSpec{
			ShapeKey: "cfg",
			Keys:     []string{"k-shared"},
			LiveWHO: StartWHOSet{
				Complete: true,
				Places:   []StartWHOPlace{{Path: "email", Value: "alice@start.test"}},
			},
			RangeByKey: store.rangeByKey,
			Same:       func(*models.Mock) bool { return true },
			RecWHO: func(rec *models.Mock) StartWHOSet {
				if rec.Name == "m-unreadable" {
					return StartWHOSet{Complete: false}
				}
				return StartWHOSet{
					Complete: true,
					Places:   []StartWHOPlace{{Path: "email", Value: rec.Spec.Metadata["customer"]}},
				}
			},
			Claim: store.claimRepeatable,
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if res.Hit || !res.Fallback {
			t.Fatalf("served m-good despite unreadable sibling on same key: %+v", res)
		}
	})
}

// TestStartServe_Row29_AmbiguousFallbackOncePerShape verifies Row 29: when 2
// candidates remain across 300 concurrent callers, ALL 300 fall back, the
// ambiguous probe runs ONCE (not 300x), and DoShapeOnce runs the fallback
// builder at most ONCE per shape under -race.
func TestStartServe_Row29_AmbiguousFallbackOncePerShape(t *testing.T) {
	const conc = 300
	store := newStartServeTestStore()
	m1 := makeStartMock("m-amb-1", "shape-amb", "alice@start.test", "", "read", "")
	m2 := makeStartMock("m-amb-2", "shape-amb", "alice@start.test", "", "read", "")
	store.add("m-amb-1", m1, "66666666-6666-4666-8666-000000000001")
	store.add("m-amb-2", m2, "66666666-6666-4666-8666-000000000001")

	idx := NewStartServeIndex()
	defer idx.Close()

	var (
		fallbackCnt atomic.Int64
		hitCnt      atomic.Int64
		buildCnt    atomic.Int64
		start       = make(chan struct{})
		wg          sync.WaitGroup
	)
	wg.Add(conc)
	for i := 0; i < conc; i++ {
		go func() {
			defer wg.Done()
			<-start
			res, err := StartServe(context.Background(), idx, StartServeSpec{
				ShapeKey: "shape-amb",
				Keys:     []string{"66666666-6666-4666-8666-000000000001"},
				LiveWHO: StartWHOSet{
					Complete: true,
					Places:   []StartWHOPlace{{Path: "email", Value: "alice@start.test"}},
				},
				RangeByKey: store.rangeByKey,
				LoadByName: store.loadByName,
				Same:       func(*models.Mock) bool { return true },
				RecWHO: func(rec *models.Mock) StartWHOSet {
					return StartWHOSet{
						Complete: true,
						Places:   []StartWHOPlace{{Path: "email", Value: rec.Spec.Metadata["customer"]}},
					}
				},
				Claim: store.claimRepeatable,
			})
			if err != nil {
				return
			}
			if res.Hit {
				hitCnt.Add(1)
				return
			}
			if res.Fallback {
				fallbackCnt.Add(1)
				_ = idx.DoShapeOnce(context.Background(), "shape-amb", func(context.Context) error {
					buildCnt.Add(1)
					return nil
				})
			}
		}()
	}
	close(start)
	wg.Wait()

	if fallbackCnt.Load() != conc || hitCnt.Load() != 0 {
		t.Fatalf("Row29: fallback=%d/%d hit=%d", fallbackCnt.Load(), conc, hitCnt.Load())
	}
	if builds := buildCnt.Load(); builds != 1 {
		t.Fatalf("Row29: DoShapeOnce ran %d builds across %d callers (want 1)", builds, conc)
	}
	if loads := store.loads.Load(); loads > 2 {
		t.Fatalf("Row29: ambiguous 300-caller wave loaded %d candidates (want <= 2, coalesced once)", loads)
	}
}

// TestStartServe_TruncatedWalkAndDoShapeOnceCtx verifies:
//   - When >64 candidates exist across combined narrow keys, StartServe fails
//     closed to Fallback rather than serving from a truncated walk.
//   - DoShapeOnce lets a canceled waiter unblock without poisoning leader/others
//     and retries cleanly after an error.
func TestStartServe_TruncatedWalkAndDoShapeOnceCtx(t *testing.T) {
	t.Run("truncated_65_candidates_fails_closed", func(t *testing.T) {
		store := newStartServeTestStore()
		// Two narrow keys of 40 postings each = 80 distinct postings (> 64 cap).
		// Only posting #1 matches; candidates 65..80 are unseen -> MUST fallback.
		for i := 1; i <= 40; i++ {
			cust := fmt.Sprintf("other-%02d@x", i)
			if i == 1 {
				cust = "alice@start.test"
			}
			store.add(fmt.Sprintf("ka-%02d", i), makeStartMock(fmt.Sprintf("ka-%02d", i), "cfg", cust, "", "read", ""), "keyA")
		}
		for i := 1; i <= 40; i++ {
			store.add(fmt.Sprintf("kb-%02d", i), makeStartMock(fmt.Sprintf("kb-%02d", i), "cfg", fmt.Sprintf("other-b-%02d@x", i), "", "read", ""), "keyB")
		}

		res, err := StartServe(context.Background(), NewStartServeIndex(), StartServeSpec{
			ShapeKey: "cfg",
			Keys:     []string{"keyA", "keyB"},
			LiveWHO: StartWHOSet{
				Complete: true,
				Places:   []StartWHOPlace{{Path: "email", Value: "alice@start.test"}},
			},
			RangeByKey: store.rangeByKey,
			Same:       func(*models.Mock) bool { return true },
			RecWHO: func(rec *models.Mock) StartWHOSet {
				return StartWHOSet{
					Complete: true,
					Places:   []StartWHOPlace{{Path: "email", Value: rec.Spec.Metadata["customer"]}},
				}
			},
			Claim: store.claimRepeatable,
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if res.Hit || !res.Fallback {
			t.Fatalf("served from truncated >64 candidate walk: %+v", res)
		}
	})

	t.Run("do_shape_once_error_retry_and_ctx_cancel", func(t *testing.T) {
		idx := NewStartServeIndex()
		defer idx.Close()

		boom := errors.New("transient")
		var attempts atomic.Int64
		if err := idx.DoShapeOnce(context.Background(), "s1", func(context.Context) error {
			attempts.Add(1)
			return boom
		}); !errors.Is(err, boom) {
			t.Fatalf("want boom error, got %v", err)
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		var leaderDone sync.WaitGroup
		leaderDone.Add(1)
		var leaderErr error
		go func() {
			defer leaderDone.Done()
			leaderErr = idx.DoShapeOnce(context.Background(), "s1", func(ctx context.Context) error {
				attempts.Add(1)
				close(entered)
				<-release
				return ctx.Err()
			})
		}()
		<-entered

		waiterCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := idx.DoShapeOnce(waiterCtx, "s1", func(context.Context) error {
			t.Error("canceled waiter must not run fn")
			return nil
		}); !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled for canceled waiter, got %v", err)
		}

		close(release)
		leaderDone.Wait()
		if leaderErr != nil {
			t.Fatalf("leader should succeed cleanly, got %v", leaderErr)
		}
		if attempts.Load() != 2 {
			t.Fatalf("want 2 attempts (1 failed + 1 succeeded), got %d", attempts.Load())
		}
		// Third call sees cached completion -> 0 extra attempts.
		if err := idx.DoShapeOnce(context.Background(), "s1", func(context.Context) error {
			attempts.Add(1)
			return nil
		}); err != nil || attempts.Load() != 2 {
			t.Fatalf("cached DoShapeOnce ran again: err=%v attempts=%d", err, attempts.Load())
		}
	})
}
