package mocknoise

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func TestStartServe_R2_ResetAndCloseUnblockWaitersAndFenceEpoch(t *testing.T) {
	t.Run("reset_mid_probe_unblocks_waiter_and_fences_stale_ambiguous", func(t *testing.T) {
		idx := NewStartServeIndex()
		defer idx.Close()

		store := newStartServeTestStore()
		m1 := makeStartMock("m1", "cfg", "alice@x", "", "read", "")
		m2 := makeStartMock("m2", "cfg", "alice@x", "", "read", "")
		store.add("m1", m1, "k1")
		store.add("m2", m2, "k1")

		leaderEntered := make(chan struct{})
		releaseLeader := make(chan struct{})
		var gateOnce sync.Once

		specGen1 := StartServeSpec{
			ShapeKey: "cfg",
			Keys:     []string{"k1"},
			LiveWHO:  StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: "alice@x"}}},
			RangeByKey: func(key string, visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
				gateOnce.Do(func() {
					close(leaderEntered)
					<-releaseLeader
				})
				return store.rangeByKey(key, visit)
			},
			Same: func(*models.Mock) bool { return true },
			RecWHO: func(rec *models.Mock) StartWHOSet {
				return StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: rec.Spec.Metadata["customer"]}}}
			},
			Claim: store.claimRepeatable,
		}

		var leaderWG sync.WaitGroup
		leaderWG.Add(1)
		go func() {
			defer leaderWG.Done()
			_, _ = StartServe(context.Background(), idx, specGen1)
		}()
		<-leaderEntered

		// Waiter blocks on Gen-1 flight.
		waiterDone := make(chan StartServeResult, 1)
		storeGen2 := newStartServeTestStore()
		mGen2 := makeStartMock("m-gen2-only", "cfg", "alice@x", "", "read", "")
		storeGen2.add("m-gen2-only", mGen2, "k1")

		go func() {
			res, _ := StartServe(context.Background(), idx, StartServeSpec{
				ShapeKey:   "cfg",
				Keys:       []string{"k1"},
				LiveWHO:    StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: "alice@x"}}},
				RangeByKey: storeGen2.rangeByKey,
				Same:       func(*models.Mock) bool { return true },
				RecWHO: func(rec *models.Mock) StartWHOSet {
					return StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: rec.Spec.Metadata["customer"]}}}
				},
				Claim: storeGen2.claimRepeatable,
			})
			waiterDone <- res
		}()

		// Give waiter a moment to enter waitOrStartProbe on Gen-1 flight.
		time.Sleep(15 * time.Millisecond)

		// Restage resets idx BEFORE Gen-1 leader exits: waiter MUST NOT hang!
		idx.Reset()

		select {
		case res := <-waiterDone:
			if !res.Hit || res.Mock == nil || res.Mock.Name != "m-gen2-only" {
				t.Fatalf("Gen-2 waiter after Reset should serve m-gen2-only, got %+v", res)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("waiter hung permanently after Reset() mid-probe")
		}

		// Now release Gen-1 leader (which saw 2 ambiguous mocks in Gen-1).
		// It MUST NOT poison Gen-2's ambiguousKeys!
		close(releaseLeader)
		leaderWG.Wait()

		res2, err := StartServe(context.Background(), idx, StartServeSpec{
			ShapeKey:   "cfg",
			Keys:       []string{"k1"},
			LiveWHO:    StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: "alice@x"}}},
			RangeByKey: storeGen2.rangeByKey,
			Same:       func(*models.Mock) bool { return true },
			RecWHO: func(rec *models.Mock) StartWHOSet {
				return StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: rec.Spec.Metadata["customer"]}}}
			},
			Claim: storeGen2.claimRepeatable,
		})
		if err != nil || !res2.Hit || res2.Mock == nil || res2.Mock.Name != "m-gen2-only" {
			t.Fatalf("stale Gen-1 ambiguous result poisoned Gen-2: res=%+v err=%v", res2, err)
		}
	})

	t.Run("do_shape_once_panic_unblocks_waiters_and_allows_retry", func(t *testing.T) {
		idx := NewStartServeIndex()
		defer idx.Close()

		entered := make(chan struct{})
		release := make(chan struct{})
		leaderDone := make(chan bool, 1)
		go func() {
			recovered := false
			defer func() {
				if r := recover(); r != nil {
					recovered = true
				}
				leaderDone <- recovered
			}()
			_ = idx.DoShapeOnce(context.Background(), "s-panic", func(context.Context) error {
				close(entered)
				<-release
				panic("boom")
			})
		}()
		<-entered

		waiterDone := make(chan error, 1)
		var waiterRan atomic.Int64
		go func() {
			waiterDone <- idx.DoShapeOnce(context.Background(), "s-panic", func(context.Context) error {
				waiterRan.Add(1)
				return nil
			})
		}()
		time.Sleep(15 * time.Millisecond)
		close(release)

		if !<-leaderDone {
			t.Fatal("expected leader panic to be recovered")
		}
		select {
		case err := <-waiterDone:
			if err != nil || waiterRan.Load() != 1 {
				t.Fatalf("waiter after leader panic should succeed once, got err=%v ran=%d", err, waiterRan.Load())
			}
		case <-time.After(3 * time.Second):
			t.Fatal("waiter hung permanently after DoShapeOnce panic")
		}
	})

	t.Run("do_shape_once_stale_gen1_never_poisons_gen2", func(t *testing.T) {
		idx := NewStartServeIndex()
		defer idx.Close()

		entered := make(chan struct{})
		release := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = idx.DoShapeOnce(context.Background(), "s-epoch", func(context.Context) error {
				close(entered)
				<-release
				return nil
			})
		}()
		<-entered
		idx.Reset()
		close(release)
		wg.Wait()

		var gen2Runs atomic.Int64
		if err := idx.DoShapeOnce(context.Background(), "s-epoch", func(context.Context) error {
			gen2Runs.Add(1)
			return nil
		}); err != nil || gen2Runs.Load() != 1 {
			t.Fatalf("stale Gen-1 DoShapeOnce poisoned Gen-2: err=%v gen2Runs=%d", err, gen2Runs.Load())
		}
	})

	t.Run("do_shape_once_persistent_error_shared_without_stampede", func(t *testing.T) {
		idx := NewStartServeIndex()
		defer idx.Close()

		boom := errors.New("persistent")
		var calls atomic.Int64
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once

		const conc = 64
		var wg sync.WaitGroup
		wg.Add(conc)
		for i := 0; i < conc; i++ {
			go func() {
				defer wg.Done()
				_ = idx.DoShapeOnce(context.Background(), "s-err", func(context.Context) error {
					calls.Add(1)
					once.Do(func() {
						close(entered)
						<-release
					})
					return boom
				})
			}()
		}
		<-entered
		time.Sleep(15 * time.Millisecond)
		close(release)
		wg.Wait()

		if got := calls.Load(); got > 2 {
			t.Fatalf("DoShapeOnce error wave stampeded: got %d calls across %d waiters (want <= 2)", got, conc)
		}
		// Subsequent call retries cleanly after the wave failed.
		if err := idx.DoShapeOnce(context.Background(), "s-err", func(context.Context) error {
			calls.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("later retry should succeed, got %v", err)
		}
	})
}

func TestStartServe_R2_ProbeKeyIncludesLiveWHOAndLenPrefix(t *testing.T) {
	t.Run("ambiguous_tenant_alpha_never_blocks_unique_tenant_beta", func(t *testing.T) {
		store := newStartServeTestStore()
		store.add("a1", makeStartMock("a1", "cfg", "alpha", "", "read", ""), "shared-route")
		store.add("a2", makeStartMock("a2", "cfg", "alpha", "", "read", ""), "shared-route")
		store.add("b1", makeStartMock("b1", "cfg", "beta", "", "read", ""), "shared-route")

		idx := NewStartServeIndex()
		defer idx.Close()

		makeSpec := func(tenant string) StartServeSpec {
			return StartServeSpec{
				ShapeKey:   "cfg",
				Keys:       []string{"shared-route"},
				LiveWHO:    StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "tenant", Value: tenant}}},
				RangeByKey: store.rangeByKey,
				Same:       func(*models.Mock) bool { return true },
				RecWHO: func(rec *models.Mock) StartWHOSet {
					return StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "tenant", Value: rec.Spec.Metadata["customer"]}}}
				},
				Claim: store.claimRepeatable,
			}
		}

		resAlpha, err := StartServe(context.Background(), idx, makeSpec("alpha"))
		if err != nil || resAlpha.Hit || !resAlpha.Fallback {
			t.Fatalf("alpha (2 matches) must fallback, got res=%+v err=%v", resAlpha, err)
		}
		resBeta, err := StartServe(context.Background(), idx, makeSpec("beta"))
		if err != nil || !resBeta.Hit || resBeta.Mock == nil || resBeta.Mock.Name != "b1" {
			t.Fatalf("beta (1 unique match) was falsely blocked by alpha ambiguity: res=%+v err=%v", resBeta, err)
		}
	})

	t.Run("length_prefixed_probe_key_prevents_nul_collision", func(t *testing.T) {
		who := StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: "a@x"}}}
		k1 := buildStartProbeKey("a\x00b", "", []string{"c"}, nil, false, who)
		k2 := buildStartProbeKey("a", "", []string{"b", "c"}, nil, false, who)
		if k1 == k2 {
			t.Fatalf("probe keys collided across NUL boundary: %q", k1)
		}
	})

	t.Run("over_8_keys_still_coalesce_ambiguous_wave", func(t *testing.T) {
		store := newStartServeTestStore()
		keys := make([]string, 12)
		for i := range keys {
			keys[i] = fmt.Sprintf("k-%02d", i)
		}
		store.add("m1", makeStartMock("m1", "cfg12", "alice", "", "read", ""), keys...)
		store.add("m2", makeStartMock("m2", "cfg12", "alice", "", "read", ""), keys...)

		idx := NewStartServeIndex()
		defer idx.Close()

		const conc = 64
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(conc)
		for i := 0; i < conc; i++ {
			go func() {
				defer wg.Done()
				<-start
				_, _ = StartServe(context.Background(), idx, StartServeSpec{
					ShapeKey:   "cfg12",
					Keys:       keys,
					LiveWHO:    StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: "alice"}}},
					RangeByKey: store.rangeByKey,
					Same:       func(*models.Mock) bool { return true },
					RecWHO: func(rec *models.Mock) StartWHOSet {
						return StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: rec.Spec.Metadata["customer"]}}}
					},
					Claim: store.claimRepeatable,
				})
			}()
		}
		close(start)
		wg.Wait()

		if loads := store.loads.Load(); loads > 2 {
			t.Fatalf("12-key ambiguous wave failed to coalesce: loads=%d want <= 2", loads)
		}
	})
}

func TestStartServe_R2_RandomParity_500Rounds(t *testing.T) {
	rng := rand.New(rand.NewSource(20261230))
	for round := 0; round < 500; round++ {
		store := newStartServeTestStore()
		nMocks := 1 + rng.Intn(12)
		allMocks := make([]*models.Mock, 0, nMocks)
		recWHOByName := make(map[string]StartWHOSet, nMocks)
		recSameByName := make(map[string]bool, nMocks)

		liveCust := fmt.Sprintf("c-%d", rng.Intn(3))
		liveSeq := fmt.Sprintf("s-%d", rng.Intn(4))
		liveKeys := []string{liveSeq, liveCust}
		liveWHO := StartWHOSet{
			Complete: true,
			Places:   []StartWHOPlace{{Path: "customer", Value: liveCust}},
		}

		for i := 0; i < nMocks; i++ {
			name := fmt.Sprintf("r%d-m%d", round, i)
			cust := fmt.Sprintf("c-%d", rng.Intn(3))
			seq := fmt.Sprintf("s-%d", rng.Intn(4))
			m := makeStartMock(name, "parity", cust, seq, "op", "")
			store.add(name, m, seq, cust)
			allMocks = append(allMocks, m)
			same := rng.Intn(4) != 0
			recSameByName[name] = same
			complete := rng.Intn(10) != 0
			recWHOByName[name] = StartWHOSet{
				Complete: complete,
				Places:   []StartWHOPlace{{Path: "customer", Value: cust}},
			}
		}

		// Ground-truth oracle over every mock reachable by any live key.
		var oracleMatches []*models.Mock
		oracleUnreadable := false
		for _, m := range allMocks {
			if m.Spec.Metadata["seq"] != liveSeq && m.Spec.Metadata["customer"] != liveCust {
				continue
			}
			if !recSameByName[m.Name] {
				continue
			}
			rw := recWHOByName[m.Name]
			if !startWHOSetValid(rw) {
				oracleUnreadable = true
				break
			}
			if startWHOAgree(liveWHO, rw) {
				oracleMatches = append(oracleMatches, m)
			}
		}

		idx := NewStartServeIndex()
		res, err := StartServe(context.Background(), idx, StartServeSpec{
			ShapeKey:   "parity",
			Keys:       liveKeys,
			LiveWHO:    liveWHO,
			RangeByKey: store.rangeByKey,
			Same:       func(rec *models.Mock) bool { return recSameByName[rec.Name] },
			RecWHO:     func(rec *models.Mock) StartWHOSet { return recWHOByName[rec.Name] },
			Claim:      store.claimRepeatable,
		})
		idx.Close()
		if err != nil {
			t.Fatalf("round %d unexpected err: %v", round, err)
		}

		wantHit := !oracleUnreadable && len(oracleMatches) == 1
		if res.Hit != wantHit {
			t.Fatalf("round %d parity mismatch: got Hit=%v Fallback=%v wantHit=%v (oracleMatches=%d unreadable=%v)",
				round, res.Hit, res.Fallback, wantHit, len(oracleMatches), oracleUnreadable)
		}
		if wantHit && (res.Mock == nil || res.Mock.Name != oracleMatches[0].Name) {
			t.Fatalf("round %d wrong mock: got %v want %s", round, res.Mock, oracleMatches[0].Name)
		}
	}
}

// TestStartServe_NothingFits_300Calls_OneBuild verifies the fast-miss path
// when nothing fits (e.g. SQS startmem-/startcoll- and Pulsar startcoll-):
// 300 concurrent calls across 5,000 recordings where NO recording matches ->
// 300/300 fallback, 0 wrong serves, 0 wide-key decodes (<=0 loads for absent
// keys; <=300 loads for colliding counters), and <=1 fallback index build via
// DoShapeOnce under -race.
func TestStartServe_NothingFits_300Calls_OneBuild(t *testing.T) {
	const (
		poolSize = 5000
		calls    = 300
	)
	store := newStartServeTestStore()
	for i := 1; i <= poolSize; i++ {
		name := fmt.Sprintf("rec-%05d", i)
		cust := fmt.Sprintf("recorded-%05d@start.test", i)
		seq := fmt.Sprintf("seq-%05d", i)
		m := makeStartMock(name, "sqs:send:orders", cust, seq, "send", "")
		store.add(name, m, seq, cust, "sqs:send:orders")
	}

	t.Run("absent_keys_zero_loads_one_build", func(t *testing.T) {
		idx := NewStartServeIndex()
		defer idx.Close()
		store.loads.Store(0)

		var (
			fallbackCnt atomic.Int64
			hitCnt      atomic.Int64
			buildCnt    atomic.Int64
			start       = make(chan struct{})
			wg          sync.WaitGroup
		)
		wg.Add(calls)
		for i := 1; i <= calls; i++ {
			k := i
			go func() {
				defer wg.Done()
				<-start
				liveID := fmt.Sprintf("fresh-uuid-%05d", k)
				liveCust := fmt.Sprintf("unrecorded-%05d@start.test", k)
				res, err := StartServe(context.Background(), idx, StartServeSpec{
					ShapeKey:   "sqs:send:orders",
					Keys:       []string{liveID, liveCust, "sqs:send:orders"},
					LiveWHO:    StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: liveCust}}},
					RangeByKey: store.rangeByKey,
					Same:       func(*models.Mock) bool { return true },
					RecWHO: func(rec *models.Mock) StartWHOSet {
						return StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: rec.Spec.Metadata["customer"]}}}
					},
					Claim: store.claimOnce,
				})
				if err != nil || res.Hit {
					hitCnt.Add(1)
					return
				}
				if res.Fallback {
					fallbackCnt.Add(1)
					_ = idx.DoShapeOnce(context.Background(), "sqs:send:orders", func(context.Context) error {
						buildCnt.Add(1)
						return nil
					})
				}
			}()
		}
		close(start)
		wg.Wait()

		if fallbackCnt.Load() != calls || hitCnt.Load() != 0 {
			t.Fatalf("absent-key miss wave: fallback=%d/%d hit=%d", fallbackCnt.Load(), calls, hitCnt.Load())
		}
		if loads := store.loads.Load(); loads != 0 {
			t.Fatalf("absent-key miss wave decoded %d recordings (want 0)", loads)
		}
		if builds := buildCnt.Load(); builds != 1 {
			t.Fatalf("absent-key miss wave ran %d fallback builds (want 1)", builds)
		}
	})

	t.Run("colliding_counter_unrecorded_customer_bounded_loads_one_build", func(t *testing.T) {
		idx := NewStartServeIndex()
		defer idx.Close()
		store.loads.Store(0)

		var (
			fallbackCnt atomic.Int64
			hitCnt      atomic.Int64
			buildCnt    atomic.Int64
			start       = make(chan struct{})
			wg          sync.WaitGroup
		)
		wg.Add(calls)
		for i := 1; i <= calls; i++ {
			k := i
			go func() {
				defer wg.Done()
				<-start
				collidingSeq := fmt.Sprintf("seq-%05d", k)
				strangerCust := fmt.Sprintf("stranger-%05d@start.test", k)
				res, err := StartServe(context.Background(), idx, StartServeSpec{
					ShapeKey:   "sqs:send:orders",
					Keys:       []string{collidingSeq, strangerCust, "sqs:send:orders"},
					LiveWHO:    StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: strangerCust}}},
					RangeByKey: store.rangeByKey,
					Same:       func(*models.Mock) bool { return true },
					RecWHO: func(rec *models.Mock) StartWHOSet {
						return StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: rec.Spec.Metadata["customer"]}}}
					},
					Claim: store.claimOnce,
				})
				if err != nil || res.Hit {
					hitCnt.Add(1)
					return
				}
				if res.Fallback {
					fallbackCnt.Add(1)
					_ = idx.DoShapeOnce(context.Background(), "sqs:send:orders", func(context.Context) error {
						buildCnt.Add(1)
						return nil
					})
				}
			}()
		}
		close(start)
		wg.Wait()

		if fallbackCnt.Load() != calls || hitCnt.Load() != 0 {
			t.Fatalf("colliding-counter miss wave: fallback=%d/%d hit=%d", fallbackCnt.Load(), calls, hitCnt.Load())
		}
		if loads := store.loads.Load(); loads > calls {
			t.Fatalf("colliding-counter miss wave decoded %d recordings (want <= %d)", loads, calls)
		}
		if builds := buildCnt.Load(); builds != 1 {
			t.Fatalf("colliding-counter miss wave ran %d fallback builds (want 1)", builds)
		}
	})
}

// TestStartServe_EqualByKeyFirst_LastOf2000 verifies that when the byte-for-byte
// equal recording sits LAST among 2,000 recordings on the same shape (after
// 1,999 earlier unclear/different recordings), StartServe finds and serves the
// equal recording #1999 in O(1) (1 load) via ExactKey OR unique scalar key,
// never stopping at an earlier recording r0 after a 64-item cap.
func TestStartServe_EqualByKeyFirst_LastOf2000(t *testing.T) {
	const total = 2000
	store := newStartServeTestStore()
	for i := 0; i < total; i++ {
		name := fmt.Sprintf("r%d", i)
		tok := fmt.Sprintf("tok_p2k_%04d_abc", i)
		m := makeStartMock(name, "pulsar:orders", tok, fmt.Sprintf("%d", i), "exact", "")
		// Index every recording under shared shape key (2,000 postings), a
		// 64-wide unclear bucket (causing truncation if scanned before ExactKey),
		// its own token key, and its exact-call hash key.
		keys := []string{"pulsar:orders", tok, "exact:" + tok}
		if i < 64 || i == total-1 {
			keys = append(keys, "bucket:unclear65")
		}
		store.add(name, m, keys...)
	}

	targetTok := "tok_p2k_1999_abc"

	t.Run("exact_key_first_beats_65_unclear_bucket", func(t *testing.T) {
		idx := NewStartServeIndex()
		defer idx.Close()
		store.loads.Store(0)

		res, err := StartServe(context.Background(), idx, StartServeSpec{
			ShapeKey:   "pulsar:orders",
			ExactKey:   "exact:" + targetTok,
			Keys:       []string{"pulsar:orders", "bucket:unclear65", targetTok},
			LiveWHO:    StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "token", Value: targetTok}}},
			RangeByKey: store.rangeByKey,
			Same: func(rec *models.Mock) bool {
				return rec.Spec.Metadata["shape"] == "pulsar:orders"
			},
			ExactEqual: func(rec *models.Mock) bool {
				return rec.Spec.Metadata["customer"] == targetTok
			},
			RecWHO: func(rec *models.Mock) StartWHOSet {
				return StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "token", Value: rec.Spec.Metadata["customer"]}}}
			},
			Claim: store.claimOnce,
		})
		if err != nil || !res.Hit || res.Fallback || res.Mock == nil || res.Mock.Name != "r1999" {
			t.Fatalf("ExactKey must find last recording r1999 of 2000, got res=%+v err=%v", res, err)
		}
		if loads := store.loads.Load(); loads != 1 {
			t.Fatalf("ExactKey lookup loaded %d recordings (want 1)", loads)
		}
	})

	t.Run("scalar_token_key_finds_last_of_2000_in_one_load", func(t *testing.T) {
		idx := NewStartServeIndex()
		defer idx.Close()
		store.loads.Store(0)

		res, err := StartServe(context.Background(), idx, StartServeSpec{
			ShapeKey:   "pulsar:orders",
			Keys:       []string{"pulsar:orders", targetTok},
			LiveWHO:    StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "token", Value: targetTok}}},
			RangeByKey: store.rangeByKey,
			Same: func(rec *models.Mock) bool {
				return rec.Spec.Metadata["shape"] == "pulsar:orders"
			},
			RecWHO: func(rec *models.Mock) StartWHOSet {
				return StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "token", Value: rec.Spec.Metadata["customer"]}}}
			},
			Claim: store.claimRepeatable,
		})
		if err != nil || !res.Hit || res.Fallback || res.Mock == nil || res.Mock.Name != "r1999" {
			t.Fatalf("scalar token key must find last recording r1999 of 2000, got res=%+v err=%v", res, err)
		}
		if loads := store.loads.Load(); loads != 1 {
			t.Fatalf("scalar token lookup loaded %d recordings (want 1)", loads)
		}
	})
}

// TestStartServe_ResetRaceAndLeaderCancelNoPoison verifies under -race:
//   - Reset() firing concurrently with finishProbe(err/completed) and with a
//     panicking DoShapeOnce leader produces zero data races and never leaks a
//     stale Gen-1 error/result to Gen-2 waiters.
//   - A leader whose ctx cancels inside RangeByKey (returning context.Canceled)
//     never poisons healthy concurrent waiters waiting on the same probeKey.
func TestStartServe_ResetRaceAndLeaderCancelNoPoison(t *testing.T) {
	t.Run("reset_race_with_finish_probe_error_no_race_and_no_stale_error", func(t *testing.T) {
		sentinel := errors.New("gen1-transient-error")
		for iter := 0; iter < 16; iter++ {
			idx := NewStartServeIndex()
			storeGen2 := newStartServeTestStore()
			mGen2 := makeStartMock("m-gen2", "cfg-race", "alice@x", "", "read", "")
			storeGen2.add("m-gen2", mGen2, "k-race")

			leaderEntered := make(chan struct{})
			releaseLeader := make(chan struct{})
			var once sync.Once

			var lwg sync.WaitGroup
			lwg.Add(1)
			go func() {
				defer lwg.Done()
				_, _ = StartServe(context.Background(), idx, StartServeSpec{
					ShapeKey: "cfg-race",
					Keys:     []string{"k-race"},
					LiveWHO:  StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: "alice@x"}}},
					RangeByKey: func(string, func(string, func() (*models.Mock, error)) bool) (bool, error) {
						once.Do(func() {
							close(leaderEntered)
							<-releaseLeader
						})
						return false, sentinel
					},
					Same:   func(*models.Mock) bool { return true },
					RecWHO: func(*models.Mock) StartWHOSet { return StartWHOSet{Complete: true} },
				})
			}()
			<-leaderEntered

			waiterResCh := make(chan struct {
				res StartServeResult
				err error
			}, 1)
			go func() {
				res, err := StartServe(context.Background(), idx, StartServeSpec{
					ShapeKey:   "cfg-race",
					Keys:       []string{"k-race"},
					LiveWHO:    StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: "alice@x"}}},
					RangeByKey: storeGen2.rangeByKey,
					Same:       func(*models.Mock) bool { return true },
					RecWHO: func(rec *models.Mock) StartWHOSet {
						return StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: rec.Spec.Metadata["customer"]}}}
					},
					Claim: storeGen2.claimRepeatable,
				})
				waiterResCh <- struct {
					res StartServeResult
					err error
				}{res, err}
			}()
			time.Sleep(2 * time.Millisecond)

			// Fire Reset() and release Gen-1 leader concurrently to maximize overlap
			// between unlocked waiter reads and finishProbe writes.
			idx.Reset()
			close(releaseLeader)

			got := <-waiterResCh
			lwg.Wait()
			idx.Close()

			if got.err != nil {
				t.Fatalf("iter %d: stale Gen-1 error leaked to Gen-2 waiter: %v", iter, got.err)
			}
			if !got.res.Hit || got.res.Mock == nil || got.res.Mock.Name != "m-gen2" {
				t.Fatalf("iter %d: Gen-2 waiter should serve m-gen2 after Reset, got %+v", iter, got.res)
			}
		}
	})

	t.Run("reset_race_with_do_shape_once_panic_no_race", func(t *testing.T) {
		for iter := 0; iter < 16; iter++ {
			idx := NewStartServeIndex()
			entered := make(chan struct{})
			release := make(chan struct{})
			var lwg sync.WaitGroup
			lwg.Add(1)
			go func() {
				defer lwg.Done()
				defer func() { _ = recover() }()
				_ = idx.DoShapeOnce(context.Background(), "s-race-panic", func(context.Context) error {
					close(entered)
					<-release
					panic("gen1-panic")
				})
			}()
			<-entered

			waiterDone := make(chan error, 1)
			go func() {
				waiterDone <- idx.DoShapeOnce(context.Background(), "s-race-panic", func(context.Context) error {
					return nil
				})
			}()
			time.Sleep(2 * time.Millisecond)

			idx.Reset()
			close(release)
			if err := <-waiterDone; err != nil {
				t.Fatalf("iter %d: waiter after Reset+panic failed: %v", iter, err)
			}
			lwg.Wait()
			idx.Close()
		}
	})

	t.Run("leader_ctx_canceled_inside_range_never_poisons_healthy_waiters", func(t *testing.T) {
		idx := NewStartServeIndex()
		defer idx.Close()

		store := newStartServeTestStore()
		m := makeStartMock("m-healthy", "cfg-cancel", "alice@x", "", "read", "")
		store.add("m-healthy", m, "k-cancel")

		leaderCtx, cancelLeader := context.WithCancel(context.Background())
		entered := make(chan struct{})
		release := make(chan struct{})

		var lwg sync.WaitGroup
		lwg.Add(1)
		var leaderErr error
		go func() {
			defer lwg.Done()
			_, leaderErr = StartServe(leaderCtx, idx, StartServeSpec{
				ShapeKey: "cfg-cancel",
				Keys:     []string{"k-cancel"},
				LiveWHO:  StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: "alice@x"}}},
				RangeByKey: func(string, func(string, func() (*models.Mock, error)) bool) (bool, error) {
					close(entered)
					<-release
					return false, leaderCtx.Err()
				},
				Same:   func(*models.Mock) bool { return true },
				RecWHO: func(*models.Mock) StartWHOSet { return StartWHOSet{Complete: true} },
			})
		}()
		<-entered

		const waiters = 16
		var hits, poisoned atomic.Int64
		var wg sync.WaitGroup
		wg.Add(waiters)
		for i := 0; i < waiters; i++ {
			go func() {
				defer wg.Done()
				res, err := StartServe(context.Background(), idx, StartServeSpec{
					ShapeKey:   "cfg-cancel",
					Keys:       []string{"k-cancel"},
					LiveWHO:    StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: "alice@x"}}},
					RangeByKey: store.rangeByKey,
					Same:       func(*models.Mock) bool { return true },
					RecWHO: func(rec *models.Mock) StartWHOSet {
						return StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: rec.Spec.Metadata["customer"]}}}
					},
					Claim: store.claimRepeatable,
				})
				if err != nil {
					poisoned.Add(1)
					return
				}
				if res.Hit && res.Mock != nil && res.Mock.Name == "m-healthy" {
					hits.Add(1)
				}
			}()
		}
		time.Sleep(15 * time.Millisecond)
		cancelLeader()
		close(release)
		lwg.Wait()
		wg.Wait()

		if !errors.Is(leaderErr, context.Canceled) {
			t.Fatalf("expected leader to get context.Canceled, got %v", leaderErr)
		}
		if poisoned.Load() != 0 || hits.Load() != waiters {
			t.Fatalf("leader cancel poisoned healthy waiters: hits=%d/%d poisoned=%d", hits.Load(), waiters, poisoned.Load())
		}
	})

	// Step 2 LoadByName deadline exceeded on leader must never poison healthy waiters.
	t.Run("leader_deadline_exceeded_in_step2_load_never_poisons_waiters", func(t *testing.T) {
		idx := NewStartServeIndex()
		defer idx.Close()

		store := newStartServeTestStore()
		m := makeStartMock("m-step2-healthy", "cfg-s2-deadline", "alpha", "", "read", "")
		store.add("m-step2-healthy", m, "k-s2")

		leaderCtx, cancelLeader := context.WithDeadline(context.Background(), time.Now().Add(time.Hour))
		defer cancelLeader()

		entered := make(chan struct{})
		release := make(chan struct{})
		var leaderErr error
		var lwg sync.WaitGroup
		lwg.Add(1)
		go func() {
			defer lwg.Done()
			_, leaderErr = StartServe(leaderCtx, idx, StartServeSpec{
				ShapeKey: "cfg-s2-deadline",
				Keys:     []string{"k-s2"},
				LiveWHO:  StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: "alpha"}}},
				RangeByKey: func(key string, visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
					return store.rangeByKey(key, visit)
				},
				LoadByName: func(name string) (*models.Mock, error) {
					close(entered)
					<-release
					return nil, context.DeadlineExceeded
				},
				Same: func(*models.Mock) bool { return true },
				RecWHO: func(rec *models.Mock) StartWHOSet {
					return StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: rec.Spec.Metadata["customer"]}}}
				},
			})
		}()
		<-entered

		const waiters = 8
		var hits, poisoned atomic.Int64
		var wg sync.WaitGroup
		wg.Add(waiters)
		for i := 0; i < waiters; i++ {
			go func() {
				defer wg.Done()
				res, err := StartServe(context.Background(), idx, StartServeSpec{
					ShapeKey:   "cfg-s2-deadline",
					Keys:       []string{"k-s2"},
					LiveWHO:    StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: "alpha"}}},
					RangeByKey: store.rangeByKey,
					LoadByName: store.loadByName,
					Same:       func(*models.Mock) bool { return true },
					RecWHO: func(rec *models.Mock) StartWHOSet {
						return StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: rec.Spec.Metadata["customer"]}}}
					},
					Claim: store.claimRepeatable,
				})
				if err != nil {
					poisoned.Add(1)
					return
				}
				if res.Hit && res.Mock != nil && res.Mock.Name == "m-step2-healthy" {
					hits.Add(1)
				}
			}()
		}
		time.Sleep(10 * time.Millisecond)
		close(release)
		lwg.Wait()
		wg.Wait()

		if !errors.Is(leaderErr, context.DeadlineExceeded) {
			t.Fatalf("expected leader to get context.DeadlineExceeded, got %v", leaderErr)
		}
		if poisoned.Load() != 0 || hits.Load() != waiters {
			t.Fatalf("Step 2 deadline exceeded poisoned waiters: hits=%d/%d poisoned=%d", hits.Load(), waiters, poisoned.Load())
		}
	})

	// Three-form customer value parity across plain word, word+digits, short
	// hex/alnum, and high-entropy UUID: same customer serves, different refuses.
	t.Run("three_form_customer_parity", func(t *testing.T) {
		forms := []struct {
			name string
			rec  string
			same string
			diff string
		}{
			{name: "word", rec: "alpha", same: "alpha", diff: "beta"},
			{name: "word_digits", rec: "customer1", same: "customer1", diff: "customer2"},
			{name: "short_alnum", rec: "a1b2", same: "a1b2", diff: "c3d4"},
			{name: "uuid", rec: "f47ac10b-58cc-4372-a567-0e02b2c3d479", same: "f47ac10b-58cc-4372-a567-0e02b2c3d479", diff: "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"},
		}
		for _, tc := range forms {
			t.Run(tc.name, func(t *testing.T) {
				idx := NewStartServeIndex()
				defer idx.Close()
				store := newStartServeTestStore()
				rec := makeStartMock("rec-"+tc.name, "shape-"+tc.name, tc.rec, "", "read", "")
				store.add(rec.Name, rec, "k-form-"+tc.name)

				run := func(live string) StartServeResult {
					res, err := StartServe(context.Background(), idx, StartServeSpec{
						ShapeKey:   "shape-" + tc.name,
						Keys:       []string{"k-form-" + tc.name},
						LiveWHO:    StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "id", Value: live}}},
						RangeByKey: store.rangeByKey,
						LoadByName: store.loadByName,
						Same:       func(*models.Mock) bool { return true },
						RecWHO: func(m *models.Mock) StartWHOSet {
							return StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "id", Value: m.Spec.Metadata["customer"]}}}
						},
						Claim: store.claimRepeatable,
					})
					if err != nil {
						t.Fatalf("StartServe(%s): %v", live, err)
					}
					return res
				}

				if got := run(tc.same); !got.Hit || got.Mock == nil || got.Mock.Name != rec.Name {
					t.Fatalf("%s same customer %q got %+v, want hit %s", tc.name, tc.same, got, rec.Name)
				}
				// Shared key with different customer must NEVER serve the recorded mock.
				if got := run(tc.diff); got.Hit || got.Mock != nil {
					t.Fatalf("%s different customer %q got %+v, must never hit", tc.name, tc.diff, got)
				}
				// When keyed by customer value with FastNoMatchWhenEmpty, an
				// unrecorded customer proves FastNoMatch with 0 decodes.
				resMiss, err := StartServe(context.Background(), idx, StartServeSpec{
					ShapeKey:             "shape-miss-" + tc.name,
					Keys:                 []string{"k-cust-" + tc.diff},
					FastNoMatchWhenEmpty: true,
					LiveWHO:              StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "id", Value: tc.diff}}},
					RangeByKey:           store.rangeByKey,
					LoadByName:           store.loadByName,
					Same:                 func(*models.Mock) bool { return true },
					RecWHO: func(m *models.Mock) StartWHOSet {
						return StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "id", Value: m.Spec.Metadata["customer"]}}}
					},
				})
				if err != nil || !resMiss.FastNoMatch || resMiss.Hit || resMiss.Fallback {
					t.Fatalf("%s absent customer %q got (%+v, %v), want FastNoMatch=true Hit=false Fallback=false", tc.name, tc.diff, resMiss, err)
				}
			})
		}
	})
}

func TestStartServe_GuardKeys_FastNoMatch_300Callers(t *testing.T) {
	t.Run("300_concurrent_callers_empty_guards_zero_decodes_and_memoized", func(t *testing.T) {
		idx := NewStartServeIndex()
		defer idx.Close()

		store := newStartServeTestStore()
		for i := 0; i < 200; i++ {
			m := makeStartMock(fmt.Sprintf("m-%03d", i), "shape-guard", fmt.Sprintf("cust-%03d", i), "", "read", "")
			store.add(m.Name, m, fmt.Sprintf("k:cust-%03d", i))
		}

		var guardProbes atomic.Int64
		var keyProbes atomic.Int64
		guardKeys := []string{"g:redacted", "g:masked", "g:overflow"}
		rangeFn := func(key string, visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
			if key == "g:redacted" || key == "g:masked" || key == "g:overflow" {
				guardProbes.Add(1)
			} else {
				keyProbes.Add(1)
			}
			return store.rangeByKey(key, visit)
		}

		const callers = 300
		startCh := make(chan struct{})
		var fastCount, badCount atomic.Int64
		var wg sync.WaitGroup
		wg.Add(callers)
		for i := 0; i < callers; i++ {
			go func() {
				defer wg.Done()
				<-startCh
				res, err := StartServe(context.Background(), idx, StartServeSpec{
					ShapeKey:   "shape-guard",
					ExactKey:   "eq:unrecorded",
					Keys:       []string{"k:unrecorded"},
					GuardKeys:  guardKeys,
					LiveWHO:    StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: "nobody@x"}}},
					RangeByKey: rangeFn,
					Same:       func(*models.Mock) bool { return true },
					RecWHO:     func(*models.Mock) StartWHOSet { return StartWHOSet{Complete: true} },
				})
				if err != nil || !res.FastNoMatch || res.Hit || res.Fallback {
					badCount.Add(1)
					return
				}
				fastCount.Add(1)
			}()
		}
		close(startCh)
		wg.Wait()

		if badCount.Load() != 0 || fastCount.Load() != callers {
			t.Fatalf("got fast=%d/%d bad=%d", fastCount.Load(), callers, badCount.Load())
		}
		if store.loads.Load() != 0 {
			t.Fatalf("FastNoMatch decoded %d mocks, want 0", store.loads.Load())
		}
		if guardProbes.Load() > int64(len(guardKeys)) {
			t.Fatalf("guard keys probed %d times across %d callers, want <= %d (memoized once per staged set)", guardProbes.Load(), callers, len(guardKeys))
		}
		if keyProbes.Load() > 4 {
			t.Fatalf("key probes across 300 identical callers = %d, want <= 4 (coalesced)", keyProbes.Load())
		}

		// After Reset() + adding a recording into a guard bucket, StartServe
		// must fall back cleanly instead of returning stale FastNoMatch.
		idx.Reset()
		maskedRec := makeStartMock("m-masked", "shape-guard", "masked", "", "read", "")
		store.add(maskedRec.Name, maskedRec, "g:masked")

		resAfter, err := StartServe(context.Background(), idx, StartServeSpec{
			ShapeKey:   "shape-guard",
			ExactKey:   "eq:unrecorded",
			Keys:       []string{"k:unrecorded"},
			GuardKeys:  guardKeys,
			LiveWHO:    StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: "nobody@x"}}},
			RangeByKey: rangeFn,
			Same:       func(*models.Mock) bool { return true },
			RecWHO:     func(*models.Mock) StartWHOSet { return StartWHOSet{Complete: true} },
		})
		if err != nil || resAfter.FastNoMatch || resAfter.Hit || !resAfter.Fallback {
			t.Fatalf("non-empty guard key must return Fallback=true FastNoMatch=false, got (%+v, %v)", resAfter, err)
		}
	})

	t.Run("repeated_list_paths_agree_in_order_and_reject_swap_or_nonlist_dup", func(t *testing.T) {
		idx := NewStartServeIndex()
		defer idx.Close()

		store := newStartServeTestStore()
		rec := makeStartMock("m-list", "shape-list", "alice", "", "read", "")
		store.add(rec.Name, rec, "k:list")

		recWHO := StartWHOSet{
			Complete: true,
			Places: []StartWHOPlace{
				{Path: "filters[].field", Value: "customer_id"},
				{Path: "filters[].value", Value: "alice@start.test"},
				{Path: "filters[].field", Value: "status"},
				{Path: "filters[].value", Value: "open"},
			},
		}
		run := func(live StartWHOSet) StartServeResult {
			res, err := StartServe(context.Background(), idx, StartServeSpec{
				ShapeKey:   "shape-list",
				Keys:       []string{"k:list"},
				LiveWHO:    live,
				RangeByKey: store.rangeByKey,
				LoadByName: store.loadByName,
				Same:       func(*models.Mock) bool { return true },
				RecWHO:     func(*models.Mock) StartWHOSet { return recWHO },
				Claim:      store.claimRepeatable,
			})
			if err != nil {
				t.Fatalf("StartServe: %v", err)
			}
			return res
		}

		// Identical repeated [] paths in order -> Hit!
		if got := run(recWHO); !got.Hit || got.Mock == nil || got.Mock.Name != rec.Name {
			t.Fatalf("identical repeated list paths got %+v, want Hit %s", got, rec.Name)
		}
		// Swapped list element values -> must NOT hit!
		swapped := StartWHOSet{
			Complete: true,
			Places: []StartWHOPlace{
				{Path: "filters[].field", Value: "customer_id"},
				{Path: "filters[].value", Value: "open"},
				{Path: "filters[].field", Value: "status"},
				{Path: "filters[].value", Value: "alice@start.test"},
			},
		}
		if got := run(swapped); got.Hit || got.Mock != nil {
			t.Fatalf("swapped repeated list values must not hit, got %+v", got)
		}
		// Different customer value in list -> must NOT hit!
		diffCust := StartWHOSet{
			Complete: true,
			Places: []StartWHOPlace{
				{Path: "filters[].field", Value: "customer_id"},
				{Path: "filters[].value", Value: "bob@start.test"},
				{Path: "filters[].field", Value: "status"},
				{Path: "filters[].value", Value: "open"},
			},
		}
		if got := run(diffCust); got.Hit || got.Mock != nil {
			t.Fatalf("different customer in list must not hit, got %+v", got)
		}
		// Duplicate non-list path (no "[]") MUST still fail closed to Fallback!
		dupScalar := StartWHOSet{
			Complete: true,
			Places: []StartWHOPlace{
				{Path: "email", Value: "alice@start.test"},
				{Path: "email", Value: "bob@start.test"},
			},
		}
		if got := run(dupScalar); got.Hit || !got.Fallback {
			t.Fatalf("duplicate non-list path must fail closed to Fallback, got %+v", got)
		}
	})

	t.Run("unindexed_guard_key_falls_back_safely", func(t *testing.T) {
		idx := NewStartServeIndex()
		defer idx.Close()

		res, err := StartServe(context.Background(), idx, StartServeSpec{
			ShapeKey:  "shape-unidx",
			Keys:      []string{"k:miss"},
			GuardKeys: []string{"g:redacted"},
			LiveWHO:   StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: "nobody@x"}}},
			RangeByKey: func(key string, _ func(string, func() (*models.Mock, error)) bool) (bool, error) {
				if key == "g:redacted" {
					return false, nil
				}
				return true, nil
			},
			Same:   func(*models.Mock) bool { return true },
			RecWHO: func(*models.Mock) StartWHOSet { return StartWHOSet{Complete: true} },
		})
		if err != nil || res.FastNoMatch || !res.Fallback {
			t.Fatalf("unindexed guard key must fall back, got (%+v, %v)", res, err)
		}
	})
}

func TestStartServe_EmptyGuardKeyNeverFastNoMatch(t *testing.T) {
	cases := []struct {
		name                 string
		guardKeys            []string
		fastNoMatchWhenEmpty bool
	}{
		{"single_empty_guard_key_flag_false", []string{""}, false},
		{"mixed_empty_guard_key_flag_false", []string{"g:redacted", ""}, false},
		{"single_empty_guard_key_flag_true", []string{""}, true},
		{"nil_guard_keys_flag_false", nil, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			idx := NewStartServeIndex()
			defer idx.Close()

			spec := StartServeSpec{
				ShapeKey:             "cfg-empty-guard",
				Keys:                 []string{"k:miss"},
				GuardKeys:            tc.guardKeys,
				FastNoMatchWhenEmpty: tc.fastNoMatchWhenEmpty,
				LiveWHO:              StartWHOSet{Complete: true, Places: []StartWHOPlace{{Path: "email", Value: "alice@x"}}},
				RangeByKey: func(_ string, _ func(string, func() (*models.Mock, error)) bool) (bool, error) {
					return true, nil
				},
				RecWHO: func(_ *models.Mock) StartWHOSet { return StartWHOSet{Complete: true} },
				Same:   func(_ *models.Mock) bool { return false },
			}

			for call := 1; call <= 2; call++ {
				res, err := StartServe(context.Background(), idx, spec)
				if err != nil {
					t.Fatalf("call %d unexpected err: %v", call, err)
				}
				if res.FastNoMatch {
					t.Fatalf("call %d: empty/missing guard key must NEVER return or memoize FastNoMatch=true, got %+v", call, res)
				}
				if !res.Fallback {
					t.Fatalf("call %d: expected Fallback=true, got %+v", call, res)
				}
			}
		})
	}
}
