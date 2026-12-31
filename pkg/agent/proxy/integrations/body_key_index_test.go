package integrations

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/rand"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type bodyKeyTestStore struct {
	MockMemDb
	mu           sync.Mutex
	keep         map[any]any
	restageHooks map[any]func()
	recGen       uint64
	stageEpoch   uint64
	stageGen     uint64
	outsideRev   uint64
	beforeFirst  bool
	closed       bool
	curPause     int
	sched        *models.WindowSchedule
	byName       map[string]*models.Mock
	spent        map[string]bool
	diskReads    atomic.Int64
}

func newBodyKeyTestStore() *bodyKeyTestStore {
	return &bodyKeyTestStore{
		keep:         make(map[any]any),
		restageHooks: make(map[any]func()),
		recGen:       1,
		stageEpoch:   1,
		stageGen:     1,
		outsideRev:   1,
		byName:       make(map[string]*models.Mock),
		spent:        make(map[string]bool),
	}
}

func (s *bodyKeyTestStore) markSpent(name string) {
	s.mu.Lock()
	s.spent[name] = true
	s.stageGen++
	s.outsideRev++
	s.mu.Unlock()
}

func (s *bodyKeyTestStore) isSpent(name string) bool {
	s.mu.Lock()
	v := s.spent[name]
	s.mu.Unlock()
	return v
}

func (s *bodyKeyTestStore) Keep(slot any, mk func() any) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, false
	}
	if v, ok := s.keep[slot]; ok {
		return v, true
	}
	v := mk()
	s.keep[slot] = v
	return v, true
}

func (s *bodyKeyTestStore) WhenRestaged(slot any, fn func()) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		fn()
		return
	}
	s.restageHooks[slot] = fn
	s.mu.Unlock()
}

func (s *bodyKeyTestStore) restage() {
	s.mu.Lock()
	s.recGen++
	s.stageEpoch++
	s.outsideRev++
	hooks := make([]func(), 0, len(s.restageHooks))
	for _, fn := range s.restageHooks {
		hooks = append(hooks, fn)
	}
	s.restageHooks = make(map[any]func())
	s.mu.Unlock()
	for _, fn := range hooks {
		fn()
	}
}

func (s *bodyKeyTestStore) RecordedSetGen() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recGen
}

func (s *bodyKeyTestStore) StagingEpoch() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stageEpoch
}

func (s *bodyKeyTestStore) StructuralStagingGeneration() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stageEpoch
}

func (s *bodyKeyTestStore) StagingGeneration() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stageGen
}

func (s *bodyKeyTestStore) StagingGenerationByKind(models.Kind) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stageGen
}

func (s *bodyKeyTestStore) MockSpent(name string) bool { return s.isSpent(name) }

func (s *bodyKeyTestStore) OutsidePoolRevision(models.Kind) (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.outsideRev, true
}

func (s *bodyKeyTestStore) BeforeFirstTest() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.beforeFirst
}

var _ RunPlacer = (*bodyKeyTestStore)(nil)

func (s *bodyKeyTestStore) RunPlace() models.RunPlace {
	s.mu.Lock()
	defer s.mu.Unlock()
	return models.RunPlace{
		Windows: s.sched,
		Reached: s.curPause * 2,
	}
}

func (s *bodyKeyTestStore) RunPlaceChanged() <-chan struct{} { return nil }
func (s *bodyKeyTestStore) IdleUntilRunPlaceChanges(<-chan struct{}, func() func()) (func(), bool) {
	return nil, false
}
func (s *bodyKeyTestStore) OpenTestRecordings() []*models.Mock    { return nil }
func (s *bodyKeyTestStore) ClaimHold(string) bool                 { return false }
func (s *bodyKeyTestStore) IsTestWindowActive() bool              { return false }
func (s *bodyKeyTestStore) GetTestWindow() (time.Time, time.Time) { return time.Time{}, time.Time{} }

func (s *bodyKeyTestStore) LoadWindowMockByName(_ models.Kind, targetName string) (*models.Mock, error) {
	s.diskReads.Add(1)
	s.mu.Lock()
	m := s.byName[targetName]
	s.mu.Unlock()
	return m, nil
}

func makeBodyKeyMock(name, body string, ts time.Time) *models.Mock {
	return &models.Mock{
		Name: name,
		Kind: models.HTTP2,
		Spec: models.MockSpec{
			ReqTimestampMock: ts,
			HTTP2Req: &models.HTTP2Req{
				Method:    "POST",
				URL:       "/own/find",
				Authority: "orders.svc:443",
				Body:      body,
			},
		},
	}
}

func extractTestJSONBodyKey(m *models.Mock) BodyKeyExtracted {
	if m == nil || m.Spec.HTTP2Req == nil {
		return BodyKeyExtracted{Skip: true}
	}
	body := []byte(m.Spec.HTTP2Req.Body)
	kr := ComputeCanonicalJSONBodyKey([]byte("POST:/own/find"), body, BodyKeyJSONOpts{})
	if !kr.OK {
		return BodyKeyExtracted{Unindexed: true, RecUnix: m.Spec.ReqTimestampMock.UnixNano()}
	}
	rawSum := sha256.Sum256(body)
	tplHash := sha256.New()
	_, _ = tplHash.Write(kr.FullSHA256[:])
	_, _ = tplHash.Write(kr.DateWeekdayHash[:])
	var td [32]byte
	tplHash.Sum(td[:0])
	return BodyKeyExtracted{
		PrimaryKey:      kr.PrimaryKey,
		HasCoarseKey:    kr.NonOpaqueIDCount > 0,
		CoarseKey:       kr.CoarseKey,
		RawHash:         binary.LittleEndian.Uint64(rawSum[:8]),
		HasTemplateHash: true,
		TemplateHash:    td,
		RecUnix:         m.Spec.ReqTimestampMock.UnixNano(),
	}
}

func TestBodyKeyIndex_TableSizesShapesCollisionAndCap(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	t.Run("single_body_sizes_1900_7600_30000_disk_read_counter", func(t *testing.T) {
		for _, n := range []int{1900, 7600, 30000} {
			t.Run(fmt.Sprintf("n=%d", n), func(t *testing.T) {
				store := newBodyKeyTestStore()
				mocks := make([]*models.Mock, n)
				for i := 0; i < n; i++ {
					status := "open"
					if i%2 == 1 {
						status = "closed"
					}
					body := fmt.Sprintf(
						`{"request_id":"req-%07d","filters":[{"field":"created_at","op":"gte","value":"2026-12-28"},{"field":"status","op":"eq","value":"%s"}]}`,
						2000000+i, status,
					)
					mk := makeBodyKeyMock(fmt.Sprintf("rec-%05d", i), body, baseTime.Add(time.Duration(i)*time.Millisecond))
					mocks[i] = mk
					store.byName[mk.Name] = mk
				}

				var stats BodyKeyStats
				core, logs := observer.New(zap.DebugLevel)
				logger := zap.New(core)
				var streamPasses atomic.Int64

				cfg := BodyKeyConfig{
					Kind:     models.HTTP2,
					ViewTag:  "read",
					RouteKey: fmt.Sprintf("POST:/own/find:%d", n),
					Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
						streamPasses.Add(1)
						for _, m := range mocks {
							if !visit(m) {
								return nil
							}
						}
						return nil
					},
					Extract: extractTestJSONBodyKey,
					Stats:   &stats,
					Logger:  logger,
				}

				// Build in ONE pass via WrapStreamWithBodyKeyBuilder (no extra walk on call 1).
				wrapped := WrapStreamWithBodyKeyBuilder(store, cfg)
				if err := wrapped(ctx, func(*models.Mock) bool { return true }); err != nil {
					t.Fatalf("wrapped build(n=%d): %v", n, err)
				}
				if streamPasses.Load() != 1 {
					t.Fatalf("n=%d: want 1 single-pass stream build, got %d", n, streamPasses.Load())
				}

				idx, ok := GetBodyKeyIndex(store, cfg)
				if !ok || idx == nil {
					t.Fatalf("GetBodyKeyIndex(n=%d) missed after single-pass build", n)
				}
				if idx.IsOverCap() || idx.EstimatedBytes() > DefaultBodyKeyMaxRouteBytes {
					t.Fatalf("n=%d must fit within 4 MiB route cap: overCap=%v est=%d", n, idx.IsOverCap(), idx.EstimatedBytes())
				}

				// 1,300 sequential calls with real consumption: disk reads strictly
				// bounded (<=64/call, actual <=2/call), each call advances through
				// unused recordings in order, then falls back to earliest rep once spent.
				const calls = 1300
				openCount := n / 2
				for i := 0; i < calls; i++ {
					beforeReads := store.diskReads.Load()
					idx2, ok2, err2 := LoadBodyKeyIndex(ctx, store, cfg)
					if err2 != nil || !ok2 || idx2 != idx {
						t.Fatalf("cached load %d failed: ok=%v err=%v", i, ok2, err2)
					}
					live := []byte(fmt.Sprintf(
						`{"request_id":"req-%07d","filters":[{"field":"created_at","op":"gte","value":"2026-12-28"},{"field":"status","op":"eq","value":"open"}]}`,
						9000000+i,
					))
					kr := ComputeCanonicalJSONBodyKey([]byte("POST:/own/find"), live, BodyKeyJSONOpts{})
					res := idx2.Lookup(BodyKeyQuery{PrimaryKey: kr.PrimaryKey}, store.isSpent, &stats, logger)
					if res.Fallback || !res.HitPrimary {
						t.Fatalf("n=%d call %d: want primary hit without fallback, got %+v", n, i, res)
					}
					if res.BucketCount != openCount {
						t.Fatalf("n=%d call %d: want bucket count %d, got %d", n, i, openCount, res.BucketCount)
					}
					loaded, truncated, lErr := LoadBodyKeyCandidates(ctx, store, idx2, res.CandidatePositions, BodyKeyLoadOpts{
						Limit: MaxBodyKeyLoadLimit,
						Stats: &stats,
					})
					if lErr != nil || truncated || len(loaded) == 0 {
						t.Fatalf("n=%d call %d: load failed len=%d truncated=%v err=%v", n, i, len(loaded), truncated, lErr)
					}
					var picked *models.Mock
					for _, cand := range loaded {
						if !store.isSpent(cand.Name) {
							picked = cand
							break
						}
					}
					if picked == nil {
						picked = loaded[0]
					}
					wantName := "rec-00000"
					if i < openCount {
						wantName = fmt.Sprintf("rec-%05d", i*2)
					}
					if picked.Name != wantName {
						t.Fatalf("n=%d call %d: want %s, got %s (loaded=%d)", n, i, wantName, picked.Name, len(loaded))
					}
					callReads := store.diskReads.Load() - beforeReads
					if callReads > MaxBodyKeyLoadLimit {
						t.Fatalf("n=%d call %d: disk reads %d exceeded cap %d", n, i, callReads, MaxBodyKeyLoadLimit)
					}
					// Consume picked recording (bumping StagingGeneration and
					// OutsidePoolRevision while StructuralStagingGeneration stays fixed).
					store.markSpent(picked.Name)
				}
				if builds := stats.Builds.Load(); builds != 1 {
					t.Fatalf("n=%d: consuming %d recordings must keep exactly 1 build, got %d", n, calls, builds)
				}
				if entries := BodyKeyStoreEntryCount(store); entries != 1 {
					t.Fatalf("n=%d: consuming %d recordings must leave exactly 1 cache entry, got %d", n, calls, entries)
				}
				if streamPasses.Load() != 1 {
					t.Fatalf("n=%d: expected zero extra stream walks during %d calls, got %d", n, calls, streamPasses.Load())
				}
				if totalReads := store.diskReads.Load(); totalReads > calls*3 {
					t.Fatalf("n=%d: want <= %d targeted disk reads (<=3/call), got %d", n, calls*3, totalReads)
				}
				if hits := stats.KeyHits.Load(); hits != calls {
					t.Fatalf("n=%d: want %d key hits, got %d", n, calls, hits)
				}
				if logs.FilterMessage("body-key index lookup hit").Len() == 0 {
					t.Fatalf("n=%d: expected debug hit log entry", n)
				}
			})
		}
	})

	t.Run("5000_different_customers_at_30000_disk_read_counter", func(t *testing.T) {
		const (
			numCustomers = 5000
			recsPerCust  = 6
			total        = numCustomers * recsPerCust
		)
		store := newBodyKeyTestStore()
		mocks := make([]*models.Mock, total)
		for i := 0; i < total; i++ {
			custIdx := i % numCustomers
			body := fmt.Sprintf(
				`{"request_id":"req-%07d","customer":"cust-%04d","filters":[{"field":"created_at","op":"gte","value":"2026-12-28"},{"field":"status","op":"eq","value":"open"}]}`,
				2000000+i, custIdx,
			)
			mk := makeBodyKeyMock(fmt.Sprintf("c%04d-r%02d", custIdx, i/numCustomers), body, baseTime.Add(time.Duration(i)*time.Millisecond))
			mocks[i] = mk
			store.byName[mk.Name] = mk
		}

		var stats BodyKeyStats
		cfg := BodyKeyConfig{
			Kind:     models.HTTP2,
			ViewTag:  "read",
			RouteKey: "POST:/own/find:5000cust",
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: extractTestJSONBodyKey,
			Stats:   &stats,
		}

		idx, ok, err := LoadBodyKeyIndex(ctx, store, cfg)
		if err != nil || !ok || idx == nil {
			t.Fatalf("LoadBodyKeyIndex(5000cust): ok=%v err=%v", ok, err)
		}
		if idx.IsOverCap() || idx.EstimatedBytes() > DefaultBodyKeyMaxRouteBytes {
			t.Fatalf("5000cust at 30000 must stay under 4 MiB cap: overCap=%v est=%d", idx.IsOverCap(), idx.EstimatedBytes())
		}

		const calls = 1300
		for i := 0; i < calls; i++ {
			custIdx := (i * 17) % numCustomers
			beforeReads := store.diskReads.Load()
			live := []byte(fmt.Sprintf(
				`{"request_id":"req-%07d","customer":"cust-%04d","filters":[{"field":"created_at","op":"gte","value":"2026-12-29"},{"field":"status","op":"eq","value":"open"}]}`,
				9500000+i, custIdx,
			))
			kr := ComputeCanonicalJSONBodyKey([]byte("POST:/own/find"), live, BodyKeyJSONOpts{})
			res := idx.Lookup(BodyKeyQuery{PrimaryKey: kr.PrimaryKey}, nil, &stats, nil)
			if res.Fallback || !res.HitPrimary {
				t.Fatalf("call %d cust %d: want hit without fallback, got %+v", i, custIdx, res)
			}
			if res.BucketCount != recsPerCust {
				t.Fatalf("call %d cust %d: want bucket count %d, got %d", i, custIdx, recsPerCust, res.BucketCount)
			}
			loaded, truncated, lErr := LoadBodyKeyCandidates(ctx, store, idx, res.CandidatePositions, BodyKeyLoadOpts{
				Limit: MaxBodyKeyLoadLimit,
				Stats: &stats,
			})
			wantFirst := fmt.Sprintf("c%04d-r00", custIdx)
			if lErr != nil || truncated || len(loaded) != recsPerCust || loaded[0].Name != wantFirst {
				t.Fatalf("call %d cust %d: want all %d bucket candidates starting with %s, got len=%d truncated=%v err=%v", i, custIdx, recsPerCust, wantFirst, len(loaded), truncated, lErr)
			}
			if callReads := store.diskReads.Load() - beforeReads; callReads > MaxBodyKeyLoadLimit {
				t.Fatalf("call %d cust %d: disk reads %d exceeded cap %d", i, custIdx, callReads, MaxBodyKeyLoadLimit)
			}
		}
		if store.diskReads.Load() != calls*recsPerCust {
			t.Fatalf("5000cust %d calls: want %d disk reads (%d/call <=64), got %d", calls, calls*recsPerCust, recsPerCust, store.diskReads.Load())
		}
	})

	t.Run("loader_present_pause_first_recorded_order_and_64_cap", func(t *testing.T) {
		windows := []models.TestWindow{
			{TestCase: "t1", Start: baseTime.Add(10 * time.Second), End: baseTime.Add(20 * time.Second)},
			{TestCase: "t2", Start: baseTime.Add(40 * time.Second), End: baseTime.Add(50 * time.Second)},
		}
		sched := models.NewWindowSchedule(windows)
		store := newBodyKeyTestStore()
		store.sched = sched
		store.curPause = 2 // pause after t2 (>=50s)

		var forcedKey [16]byte
		forcedKey[0] = 0x42
		mocks := make([]*models.Mock, 0, 80)
		// 50 recordings in pause 1 (22s..22.05s) and 30 recordings in pause 2 (55s..55.03s).
		for i := 0; i < 50; i++ {
			mk := makeBodyKeyMock(fmt.Sprintf("p1-%02d", i), `{"v":"x"}`, baseTime.Add(22*time.Second+time.Duration(i)*time.Millisecond))
			mocks = append(mocks, mk)
			store.byName[mk.Name] = mk
		}
		for i := 0; i < 30; i++ {
			mk := makeBodyKeyMock(fmt.Sprintf("p2-%02d", i), `{"v":"x"}`, baseTime.Add(55*time.Second+time.Duration(i)*time.Millisecond))
			mocks = append(mocks, mk)
			store.byName[mk.Name] = mk
		}

		b := NewBodyKeyBuilder(store, BodyKeyConfig{
			Kind:     models.HTTP2,
			ViewTag:  "read",
			RouteKey: "POST:/pause-order",
			Extract: func(m *models.Mock) BodyKeyExtracted {
				return BodyKeyExtracted{
					PrimaryKey: forcedKey,
					RecUnix:    m.Spec.ReqTimestampMock.UnixNano(),
				}
			},
		})
		for _, m := range mocks {
			b.Add(m)
		}
		idx, ok := b.Commit()
		if !ok || idx == nil {
			t.Fatalf("builder commit failed")
		}
		allPos := make([]uint32, idx.NumRecs())
		for i := range allPos {
			allPos[i] = uint32(i)
		}
		loaded, truncated, err := LoadBodyKeyCandidates(ctx, store, idx, allPos, BodyKeyLoadOpts{
			Limit:             100, // must clamp to 64
			PresentPauseFirst: true,
		})
		if err != nil {
			t.Fatalf("LoadBodyKeyCandidates: %v", err)
		}
		if !truncated {
			t.Fatalf("want truncated=true when 80 unique positions clamped to 64")
		}
		if len(loaded) != MaxBodyKeyLoadLimit {
			t.Fatalf("want hard 64 cap, got %d", len(loaded))
		}
		// First 30 must be p2-00..p2-29 (present pause, recorded order); next 34 must be p1-00..p1-33.
		for i := 0; i < 30; i++ {
			want := fmt.Sprintf("p2-%02d", i)
			if loaded[i].Name != want {
				t.Fatalf("pos %d: want %s, got %s", i, want, loaded[i].Name)
			}
		}
		for i := 0; i < 34; i++ {
			want := fmt.Sprintf("p1-%02d", i)
			if loaded[30+i].Name != want {
				t.Fatalf("pos %d: want %s, got %s", 30+i, want, loaded[30+i].Name)
			}
		}
		if store.diskReads.Load() != MaxBodyKeyLoadLimit {
			t.Fatalf("want exactly 64 disk reads, got %d", store.diskReads.Load())
		}
	})

	t.Run("lookup_present_pause_first_small_and_large_buckets", func(t *testing.T) {
		windows := []models.TestWindow{
			{TestCase: "t1", Start: baseTime.Add(10 * time.Second), End: baseTime.Add(20 * time.Second)},
			{TestCase: "t2", Start: baseTime.Add(40 * time.Second), End: baseTime.Add(50 * time.Second)},
		}
		sched := models.NewWindowSchedule(windows)
		for _, tc := range []struct {
			name string
			p1   int
			p2   int
		}{
			{name: "small_bucket_20", p1: 10, p2: 10},
			{name: "large_bucket_120", p1: 60, p2: 60},
		} {
			t.Run(tc.name, func(t *testing.T) {
				store := newBodyKeyTestStore()
				store.sched = sched
				store.curPause = 2
				mocks := make([]*models.Mock, 0, tc.p1+tc.p2)
				for i := 0; i < tc.p1; i++ {
					body := fmt.Sprintf(`{"request_id":"req-p1-%03d","status":"open"}`, i)
					mk := makeBodyKeyMock(fmt.Sprintf("p1-%02d", i), body, baseTime.Add(22*time.Second+time.Duration(i)*time.Millisecond))
					mocks = append(mocks, mk)
					store.byName[mk.Name] = mk
				}
				for i := 0; i < tc.p2; i++ {
					body := fmt.Sprintf(`{"request_id":"req-p2-%03d","status":"open"}`, i)
					mk := makeBodyKeyMock(fmt.Sprintf("p2-%02d", i), body, baseTime.Add(55*time.Second+time.Duration(i)*time.Millisecond))
					mocks = append(mocks, mk)
					store.byName[mk.Name] = mk
				}
				cfg := BodyKeyConfig{
					Kind:     models.HTTP2,
					ViewTag:  "read",
					RouteKey: "POST:/pause-lookup/" + tc.name,
					Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
						for _, m := range mocks {
							if !visit(m) {
								return nil
							}
						}
						return nil
					},
					Extract: extractTestJSONBodyKey,
				}
				idx, ok, err := LoadBodyKeyIndex(ctx, store, cfg)
				if err != nil || !ok || idx == nil {
					t.Fatalf("LoadBodyKeyIndex: ok=%v err=%v", ok, err)
				}
				live := []byte(`{"request_id":"req-live-999","status":"open"}`)
				kr := ComputeCanonicalJSONBodyKey([]byte("POST:/own/find"), live, BodyKeyJSONOpts{})
				res := idx.Lookup(BodyKeyQuery{PrimaryKey: kr.PrimaryKey}, store.isSpent, nil, nil)
				if res.Fallback || !res.HitPrimary {
					t.Fatalf("expected primary hit, got %+v", res)
				}
				if tc.p1+tc.p2 <= bodyKeySmallBucketCap && len(res.CandidatePositions) != tc.p1+tc.p2 {
					t.Fatalf("small bucket must surface all %d members, got %d", tc.p1+tc.p2, len(res.CandidatePositions))
				}
				loaded, _, lErr := LoadBodyKeyCandidates(ctx, store, idx, res.CandidatePositions, BodyKeyLoadOpts{
					Limit:             MaxBodyKeyLoadLimit,
					PresentPauseFirst: true,
				})
				if lErr != nil || len(loaded) == 0 {
					t.Fatalf("LoadBodyKeyCandidates: len=%d err=%v", len(loaded), lErr)
				}
				if loaded[0].Name != "p2-00" {
					t.Fatalf("present pause recording p2-00 must lead ahead of p1-00, got %s", loaded[0].Name)
				}
			})
		}
	})

	t.Run("singleflight_leader_panic_and_cancel_do_not_hang_or_fail_waiters", func(t *testing.T) {
		mocks := []*models.Mock{
			makeBodyKeyMock("ok-0", `{"request_id":"req-1","status":"open"}`, baseTime),
		}

		// Subcase 1: leader panics inside Stream; waiter must wake cleanly and next build must succeed.
		storePanic := newBodyKeyTestStore()
		var panicStats BodyKeyStats
		var panicOnce atomic.Bool
		started := make(chan struct{})
		release := make(chan struct{})
		cfgPanic := BodyKeyConfig{
			Kind:     models.HTTP2,
			ViewTag:  "read",
			RouteKey: "POST:/sf-panic",
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				if panicOnce.CompareAndSwap(false, true) {
					close(started)
					<-release
					panic("simulated stream panic")
				}
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: extractTestJSONBodyKey,
			Stats:   &panicStats,
		}

		leaderDone := make(chan any, 1)
		go func() {
			defer func() { leaderDone <- recover() }()
			_, _, _ = LoadBodyKeyIndex(ctx, storePanic, cfgPanic)
		}()
		<-started

		waiterDone := make(chan error, 1)
		go func() {
			_, ok, err := LoadBodyKeyIndex(ctx, storePanic, cfgPanic)
			if err != nil {
				waiterDone <- fmt.Errorf("waiter got unexpected err=%v", err)
				return
			}
			if ok {
				waiterDone <- fmt.Errorf("waiter expected fallback ok=false after leader panic")
				return
			}
			waiterDone <- nil
		}()
		for panicStats.SingleflightWaits.Load() == 0 {
			runtime.Gosched()
		}
		close(release)

		if rec := <-leaderDone; rec == nil {
			t.Fatalf("expected leader panic to propagate to leader caller")
		}
		if err := <-waiterDone; err != nil {
			t.Fatalf("waiter after leader panic: %v", err)
		}
		idxNext, okNext, errNext := LoadBodyKeyIndex(ctx, storePanic, cfgPanic)
		if errNext != nil || !okNext || idxNext == nil {
			t.Fatalf("subsequent build after leader panic must succeed: ok=%v err=%v", okNext, errNext)
		}

		// Subcase 2: leader cancels ctx mid-stream; live waiter must not receive context.Canceled.
		storeCancel := newBodyKeyTestStore()
		var cancelStats BodyKeyStats
		startedC := make(chan struct{})
		leaderCtx, cancelLeader := context.WithCancel(ctx)
		cfgCancel := BodyKeyConfig{
			Kind:     models.HTTP2,
			ViewTag:  "read",
			RouteKey: "POST:/sf-cancel",
			Stream: func(sctx context.Context, visit func(m *models.Mock) bool) error {
				close(startedC)
				<-sctx.Done()
				return sctx.Err()
			},
			Extract: extractTestJSONBodyKey,
			Stats:   &cancelStats,
		}
		leaderErrCh := make(chan error, 1)
		go func() {
			_, _, err := LoadBodyKeyIndex(leaderCtx, storeCancel, cfgCancel)
			leaderErrCh <- err
		}()
		<-startedC
		waiterErrCh := make(chan error, 1)
		go func() {
			_, _, err := LoadBodyKeyIndex(ctx, storeCancel, cfgCancel)
			waiterErrCh <- err
		}()
		for cancelStats.SingleflightWaits.Load() == 0 {
			runtime.Gosched()
		}
		cancelLeader()
		if err := <-leaderErrCh; err == nil {
			t.Fatalf("canceled leader expected ctx.Err()")
		}
		if err := <-waiterErrCh; err != nil {
			t.Fatalf("live waiter must not receive canceled leader's error, got %v", err)
		}
	})

	t.Run("hash_collision_surfaces_all_distinct_candidates", func(t *testing.T) {
		var forcedKey [16]byte
		forcedKey[0] = 0xAB
		m1 := makeBodyKeyMock("cust-A", `{"customer":"A"}`, baseTime)
		m2 := makeBodyKeyMock("cust-B", `{"customer":"B"}`, baseTime.Add(time.Second))
		mocks := []*models.Mock{m1, m2}

		store := newBodyKeyTestStore()
		cfg := BodyKeyConfig{
			Kind:     models.HTTP2,
			ViewTag:  "read",
			RouteKey: "POST:/collision",
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) BodyKeyExtracted {
				td := sha256.Sum256([]byte(m.Spec.HTTP2Req.Body))
				return BodyKeyExtracted{
					PrimaryKey:      forcedKey,
					HasTemplateHash: true,
					TemplateHash:    td,
					RecUnix:         m.Spec.ReqTimestampMock.UnixNano(),
				}
			},
		}

		idx, ok, err := LoadBodyKeyIndex(ctx, store, cfg)
		if err != nil || !ok || idx == nil {
			t.Fatalf("LoadBodyKeyIndex(collision): ok=%v err=%v", ok, err)
		}
		res := idx.Lookup(BodyKeyQuery{PrimaryKey: forcedKey}, nil, nil, nil)
		if res.Fallback || !res.HitPrimary {
			t.Fatalf("collision lookup must hit without fallback: %+v", res)
		}
		if len(res.CandidateNames) != 2 || res.CandidateNames[0] != "cust-A" || res.CandidateNames[1] != "cust-B" {
			t.Fatalf("collision must return both candidates so full comparison decides, got %v", res.CandidateNames)
		}
	})

	t.Run("over_byte_cap_returns_fallback_and_logs_once", func(t *testing.T) {
		const n = 500
		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			mocks[i] = makeBodyKeyMock(
				fmt.Sprintf("rec-%05d", i),
				fmt.Sprintf(`{"request_id":"req-%d","customer":"cust-%05d"}`, i, i),
				baseTime.Add(time.Duration(i)*time.Millisecond),
			)
		}
		store := newBodyKeyTestStore()
		var stats BodyKeyStats
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)
		cfg := BodyKeyConfig{
			Kind:          models.HTTP2,
			ViewTag:       "read",
			RouteKey:      "POST:/overcap",
			MaxRouteBytes: 4096,
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: extractTestJSONBodyKey,
			Stats:   &stats,
			Logger:  logger,
		}

		for i := 0; i < 5; i++ {
			idx, ok, err := LoadBodyKeyIndex(ctx, store, cfg)
			if err != nil || !ok || idx == nil {
				t.Fatalf("call %d: expected cached over-cap sentinel, got ok=%v err=%v", i, ok, err)
			}
			if !idx.IsOverCap() {
				t.Fatalf("call %d: expected OverCap=true", i)
			}
			res := idx.Lookup(BodyKeyQuery{}, nil, &stats, logger)
			if !res.Fallback {
				t.Fatalf("call %d: over-cap lookup must return Fallback=true (never refuse)", i)
			}
		}
		if stats.Builds.Load() != 1 || stats.OverCapBuilds.Load() != 1 {
			t.Fatalf("want 1 build and 1 over-cap build, got builds=%d overCap=%d", stats.Builds.Load(), stats.OverCapBuilds.Load())
		}
		if gotLogs := logs.FilterMessage("body-key index exceeded route byte cap; falling back to scan").Len(); gotLogs != 1 {
			t.Fatalf("want exactly 1 over-cap notice, got %d", gotLogs)
		}
	})

	t.Run("singleflight_restage_and_debug_miss_stats", func(t *testing.T) {
		const n = 400
		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			mocks[i] = makeBodyKeyMock(
				fmt.Sprintf("sf-%04d", i),
				fmt.Sprintf(`{"request_id":"req-%d","status":"open"}`, i),
				baseTime.Add(time.Duration(i)*time.Millisecond),
			)
		}
		store := newBodyKeyTestStore()
		var stats BodyKeyStats
		gate := make(chan struct{})
		started := make(chan struct{}, 1)
		cfg := BodyKeyConfig{
			Kind:     models.HTTP2,
			ViewTag:  "read",
			RouteKey: "POST:/sf",
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				select {
				case started <- struct{}{}:
				default:
				}
				<-gate
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: extractTestJSONBodyKey,
			Stats:   &stats,
		}

		const workers = 32
		var wg sync.WaitGroup
		idxs := make([]*BodyKeyIndex, workers)
		errs := make([]error, workers)
		for i := 0; i < workers; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				idx, ok, err := LoadBodyKeyIndex(ctx, store, cfg)
				if err != nil {
					errs[i] = err
					return
				}
				if !ok || idx == nil {
					errs[i] = fmt.Errorf("worker %d got ok=%v idx=%v", i, ok, idx)
					return
				}
				idxs[i] = idx
			}()
		}
		<-started
		close(gate)
		wg.Wait()

		for i := 0; i < workers; i++ {
			if errs[i] != nil {
				t.Fatalf("worker %d failed: %v", i, errs[i])
			}
			if idxs[i] != idxs[0] {
				t.Fatalf("worker %d received distinct index instance", i)
			}
		}
		if stats.Builds.Load() != 1 {
			t.Fatalf("singleflight must build once across %d concurrent callers, got %d", workers, stats.Builds.Load())
		}

		store.restage()
		cfgFast := cfg
		cfgFast.Stream = func(_ context.Context, visit func(m *models.Mock) bool) error {
			for _, m := range mocks {
				if !visit(m) {
					return nil
				}
			}
			return nil
		}
		idxAfter, okAfter, errAfter := LoadBodyKeyIndex(ctx, store, cfgFast)
		if errAfter != nil || !okAfter || idxAfter == nil {
			t.Fatalf("post-restage load failed: ok=%v err=%v", okAfter, errAfter)
		}
		if idxAfter == idxs[0] {
			t.Fatalf("post-restage load must not return stale pre-restage index")
		}
		if stats.Builds.Load() != 2 {
			t.Fatalf("expected 2nd build after restage, got %d", stats.Builds.Load())
		}

		coreM, logsM := observer.New(zap.DebugLevel)
		loggerM := zap.New(coreM)
		var missKey [16]byte
		missKey[15] = 0x77
		resMiss := idxAfter.Lookup(BodyKeyQuery{PrimaryKey: missKey}, nil, &stats, loggerM)
		if resMiss.Fallback || resMiss.HitPrimary {
			t.Fatalf("expected clean miss, got %+v", resMiss)
		}
		if stats.KeyMisses.Load() != 1 {
			t.Fatalf("want 1 key miss, got %d", stats.KeyMisses.Load())
		}
		if logsM.FilterMessage("body-key index lookup miss").Len() != 1 {
			t.Fatalf("expected 1 debug miss log")
		}
		exactBody := []byte(`{"request_id":"req-250","status":"open"}`)
		krExact := ComputeCanonicalJSONBodyKey([]byte("POST:/own/find"), exactBody, BodyKeyJSONOpts{})
		rawSum := sha256.Sum256(exactBody)
		resExact := idxAfter.Lookup(BodyKeyQuery{
			PrimaryKey: krExact.PrimaryKey,
			HasRawHash: true,
			RawHash:    binary.LittleEndian.Uint64(rawSum[:8]),
		}, store.isSpent, &stats, loggerM)
		if resExact.Fallback || !resExact.HitPrimary || len(resExact.ExactCandidateNames) != 1 || resExact.ExactCandidateNames[0] != "sf-0250" {
			t.Fatalf("expected exact candidate sf-0250, got %+v", resExact)
		}
	})
}

func TestBodyKeyIndex_R3_UsedPollStateNumbersFixAlongsAndParity(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	t.Run("poll_99A_then_B_consumed_distinct_and_identical_templates", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			distinctRespTpl bool
		}{
			{name: "distinct_template_per_answer", distinctRespTpl: true},
			{name: "shared_template_identical_request", distinctRespTpl: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				store := newBodyKeyTestStore()
				mocks := make([]*models.Mock, 0, 100)
				for i := 0; i < 99; i++ {
					body := fmt.Sprintf(`{"job":"j-1","request_id":"req-%03d","as_of":"2026-06-01"}`, i)
					mk := makeBodyKeyMock(fmt.Sprintf("poll-A-%02d", i), body, baseTime.Add(time.Duration(i)*time.Second))
					mk.Spec.HTTP2Resp = &models.HTTP2Resp{Body: `{"status":"pending"}`}
					mocks = append(mocks, mk)
					store.byName[mk.Name] = mk
				}
				mkB := makeBodyKeyMock("poll-B-99", `{"job":"j-1","request_id":"req-099","as_of":"2026-06-01"}`, baseTime.Add(99*time.Second))
				mkB.Spec.HTTP2Resp = &models.HTTP2Resp{Body: `{"status":"done"}`}
				mocks = append(mocks, mkB)
				store.byName[mkB.Name] = mkB

				var stats BodyKeyStats
				cfg := BodyKeyConfig{
					Kind:     models.HTTP2,
					ViewTag:  "read",
					RouteKey: "POST:/poll/status/" + tc.name,
					Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
						for _, m := range mocks {
							if !visit(m) {
								return nil
							}
						}
						return nil
					},
					Extract: func(m *models.Mock) BodyKeyExtracted {
						ext := extractTestJSONBodyKey(m)
						if tc.distinctRespTpl && m.Spec.HTTP2Resp != nil {
							h := sha256.New()
							_, _ = h.Write(ext.TemplateHash[:])
							_, _ = h.Write([]byte(m.Spec.HTTP2Resp.Body))
							h.Sum(ext.TemplateHash[:0])
						}
						return ext
					},
					Stats: &stats,
				}
				idx, ok, err := LoadBodyKeyIndex(ctx, store, cfg)
				if err != nil || !ok || idx == nil {
					t.Fatalf("LoadBodyKeyIndex failed: ok=%v err=%v", ok, err)
				}
				kr := ComputeCanonicalJSONBodyKey([]byte("POST:/own/find"), []byte(`{"job":"j-1","request_id":"live-req","as_of":"2026-06-01"}`), BodyKeyJSONOpts{})

				for poll := 0; poll < 100; poll++ {
					beforeReads := store.diskReads.Load()
					res := idx.Lookup(BodyKeyQuery{PrimaryKey: kr.PrimaryKey}, store.isSpent, &stats, nil)
					if res.Fallback || !res.HitPrimary {
						t.Fatalf("poll %d: expected non-fallback hit, got %+v", poll, res)
					}
					if len(res.CandidatePositions) > MaxBodyKeyLoadLimit {
						t.Fatalf("poll %d: candidates %d exceeded cap %d", poll, len(res.CandidatePositions), MaxBodyKeyLoadLimit)
					}
					loaded, truncated, lErr := LoadBodyKeyCandidates(ctx, store, idx, res.CandidatePositions, BodyKeyLoadOpts{
						Limit: MaxBodyKeyLoadLimit,
						Stats: &stats,
					})
					if lErr != nil || truncated || len(loaded) == 0 {
						t.Fatalf("poll %d: load failed len=%d truncated=%v err=%v", poll, len(loaded), truncated, lErr)
					}
					var chosen *models.Mock
					for _, cand := range loaded {
						if !store.isSpent(cand.Name) {
							chosen = cand
							break
						}
					}
					if chosen == nil {
						t.Fatalf("poll %d: expected an unused candidate, got all spent", poll)
					}
					wantName := fmt.Sprintf("poll-A-%02d", poll)
					wantBody := `{"status":"pending"}`
					if poll == 99 {
						wantName = "poll-B-99"
						wantBody = `{"status":"done"}`
					}
					if chosen.Name != wantName || chosen.Spec.HTTP2Resp.Body != wantBody {
						t.Fatalf("poll %d: want %s (%s), got %s (%s)", poll, wantName, wantBody, chosen.Name, chosen.Spec.HTTP2Resp.Body)
					}
					if reads := store.diskReads.Load() - beforeReads; reads > MaxBodyKeyLoadLimit {
						t.Fatalf("poll %d: reads %d > cap %d", poll, reads, MaxBodyKeyLoadLimit)
					}
					store.markSpent(chosen.Name)
				}
				// Polls 101 and 102 (after all 100 are spent) must still surface
				// poll-B-99 ("done") as the latest candidate alongside poll-A-00 so
				// repeat callers after completion keep observing "done".
				for extra := 100; extra < 102; extra++ {
					resAfter := idx.Lookup(BodyKeyQuery{PrimaryKey: kr.PrimaryKey}, store.isSpent, &stats, nil)
					if resAfter.Fallback || !resAfter.HitPrimary {
						t.Fatalf("poll %d repeat fallback failed: %+v", extra, resAfter)
					}
					loadedAfter, truncAfter, errAfter := LoadBodyKeyCandidates(ctx, store, idx, resAfter.CandidatePositions, BodyKeyLoadOpts{
						Limit: MaxBodyKeyLoadLimit,
						Stats: &stats,
					})
					if errAfter != nil || truncAfter || len(loadedAfter) == 0 {
						t.Fatalf("poll %d repeat load failed len=%d trunc=%v err=%v", extra, len(loadedAfter), truncAfter, errAfter)
					}
					lastCand := loadedAfter[len(loadedAfter)-1]
					if lastCand.Name != "poll-B-99" || lastCand.Spec.HTTP2Resp.Body != `{"status":"done"}` {
						t.Fatalf("poll %d after exhaustion must see terminal poll-B-99 (done), got %s (%s) from %v",
							extra, lastCand.Name, lastCand.Spec.HTTP2Resp.Body, resAfter.CandidateNames)
					}
				}
				if stats.Builds.Load() != 1 {
					t.Fatalf("expected 1 build across 102 polls, got %d", stats.Builds.Load())
				}
			})
		}
	})

	t.Run("state_business_values_nested_and_oauth_token_70", func(t *testing.T) {
		// Business states must never collide in PrimaryKey.
		pairs := [][2]string{
			{`{"state":"open"}`, `{"state":"closed"}`},
			{`{"state":"active"}`, `{"state":"inactive"}`},
			{`{"state":"pending"}`, `{"state":"done"}`},
			{`{"state":"CA"}`, `{"state":"NY"}`},
			{`{"state":"in_progress"}`, `{"state":"awaiting_payment_step2"}`},
			{`{"state":"1234567890123456"}`, `{"state":"1234567890123457"}`},
			{`{"order":{"state":"open"}}`, `{"order":{"state":"closed"}}`},
			{`{"order":{"state":"a3f9c2e1b8047d65f1a2c3d4e5f60789"}}`, `{"order":{"state":"b4e8d3f2c9158e76a2b3c4d5e6f71890"}}`},
		}
		for _, p := range pairs {
			k1 := ComputeCanonicalJSONBodyKey([]byte("POST:/orders"), []byte(p[0]), BodyKeyJSONOpts{})
			k2 := ComputeCanonicalJSONBodyKey([]byte("POST:/orders"), []byte(p[1]), BodyKeyJSONOpts{})
			if !k1.OK || !k2.OK || k1.PrimaryKey == k2.PrimaryKey {
				t.Fatalf("business state pair %s vs %s collided in PrimaryKey", p[0], p[1])
			}
		}

		// 65 open + 5 closed in one route: closed lookup hits only closed bucket.
		store := newBodyKeyTestStore()
		mocks := make([]*models.Mock, 0, 70)
		for i := 0; i < 65; i++ {
			mocks = append(mocks, makeBodyKeyMock(fmt.Sprintf("open-%02d", i), `{"state":"open"}`, baseTime.Add(time.Duration(i)*time.Second)))
		}
		for i := 0; i < 5; i++ {
			mocks = append(mocks, makeBodyKeyMock(fmt.Sprintf("closed-%02d", i), `{"state":"closed"}`, baseTime.Add(time.Duration(65+i)*time.Second)))
		}
		idx, ok, err := LoadBodyKeyIndex(ctx, store, BodyKeyConfig{
			Kind:     models.HTTP2,
			ViewTag:  "read",
			RouteKey: "POST:/orders/state70",
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: extractTestJSONBodyKey,
		})
		if err != nil || !ok || idx == nil {
			t.Fatalf("LoadBodyKeyIndex(state70): ok=%v err=%v", ok, err)
		}
		krClosed := ComputeCanonicalJSONBodyKey([]byte("POST:/own/find"), []byte(`{"state":"closed"}`), BodyKeyJSONOpts{})
		resClosed := idx.Lookup(BodyKeyQuery{PrimaryKey: krClosed.PrimaryKey}, nil, nil, nil)
		if resClosed.Fallback || !resClosed.HitPrimary || len(resClosed.CandidateNames) != 5 || resClosed.CandidateNames[0] != "closed-00" {
			t.Fatalf("expected 5 closed candidates starting with closed-00, got %+v", resClosed)
		}

		// Bare OAuth token-shaped "state" IS dropped in PrimaryKey AND hashed into DateWeekdayHash.
		tok1 := `{"state":"a3f9c2e1b8047d65f1a2c3d4e5f60789"}`
		tok2 := `{"state":"b4e8d3f2c9158e76a2b3c4d5e6f71890"}`
		kt1 := ComputeCanonicalJSONBodyKey([]byte("POST:/oauth"), []byte(tok1), BodyKeyJSONOpts{})
		kt2 := ComputeCanonicalJSONBodyKey([]byte("POST:/oauth"), []byte(tok2), BodyKeyJSONOpts{})
		if !kt1.OK || !kt2.OK {
			t.Fatalf("token state parse failed")
		}
		if kt1.PrimaryKey != kt2.PrimaryKey {
			t.Fatalf("token-shaped bare OAuth state should normalize in PrimaryKey")
		}
		if kt1.DateWeekdayHash == kt2.DateWeekdayHash {
			t.Fatalf("dropped token-shaped state must stay distinct in DateWeekdayHash")
		}
	})

	t.Run("start_time_9_vs_17_70", func(t *testing.T) {
		k9 := ComputeCanonicalJSONBodyKey([]byte("POST:/own/find"), []byte(`{"job":"j-st","start_time":9}`), BodyKeyJSONOpts{})
		k17 := ComputeCanonicalJSONBodyKey([]byte("POST:/own/find"), []byte(`{"job":"j-st","start_time":17}`), BodyKeyJSONOpts{})
		if !k9.OK || !k17.OK {
			t.Fatalf("start_time parse failed")
		}
		if k9.DateWeekdayHash == k17.DateWeekdayHash {
			t.Fatalf("measured start_time 9 vs 17 must stay distinct in DateWeekdayHash")
		}
		mocks := make([]*models.Mock, 0, 70)
		for i := 0; i < 65; i++ {
			mocks = append(mocks, makeBodyKeyMock(fmt.Sprintf("st9-%02d", i), `{"job":"j-st","start_time":9}`, baseTime.Add(time.Duration(i)*time.Second)))
		}
		for i := 0; i < 5; i++ {
			mocks = append(mocks, makeBodyKeyMock(fmt.Sprintf("st17-%02d", i), `{"job":"j-st","start_time":17}`, baseTime.Add(time.Duration(65+i)*time.Second)))
		}
		store := newBodyKeyTestStore()
		idx, ok, err := LoadBodyKeyIndex(ctx, store, BodyKeyConfig{
			Kind:     models.HTTP2,
			ViewTag:  "read",
			RouteKey: "POST:/schedule/st",
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: extractTestJSONBodyKey,
		})
		if err != nil || !ok || idx == nil {
			t.Fatalf("LoadBodyKeyIndex failed: ok=%v err=%v", ok, err)
		}
		res := idx.Lookup(BodyKeyQuery{PrimaryKey: k17.PrimaryKey}, store.isSpent, nil, nil)
		if res.Fallback || !res.HitPrimary {
			t.Fatalf("expected hit without fallback, got %+v", res)
		}
		found17 := false
		for _, nm := range res.CandidateNames {
			if nm == "st17-00" {
				found17 = true
			}
		}
		if !found17 {
			t.Fatalf("expected st17-00 in candidates, got %v", res.CandidateNames)
		}
		// Consuming st17-00 must surface st17-01 on the next lookup.
		store.markSpent("st17-00")
		res2 := idx.Lookup(BodyKeyQuery{PrimaryKey: k17.PrimaryKey}, store.isSpent, nil, nil)
		found17Next := false
		for _, nm := range res2.CandidateNames {
			if nm == "st17-01" {
				found17Next = true
			}
		}
		if !found17Next {
			t.Fatalf("expected st17-01 after consuming st17-00, got %v", res2.CandidateNames)
		}
	})

	t.Run("int18_neighboring_distinct", func(t *testing.T) {
		pairs := [][2]string{
			{`{"account":123456789012345678}`, `{"account":123456789012345679}`},
			{`{"account":-123456789012345678}`, `{"account":-123456789012345679}`},
			{`{"account":9007199254740992}`, `{"account":9007199254740993}`},
			{`{"account":18446744073709551614}`, `{"account":18446744073709551615}`},
		}
		for _, p := range pairs {
			k1 := ComputeCanonicalJSONBodyKey([]byte("POST:/acct"), []byte(p[0]), BodyKeyJSONOpts{})
			k2 := ComputeCanonicalJSONBodyKey([]byte("POST:/acct"), []byte(p[1]), BodyKeyJSONOpts{})
			if !k1.OK || !k2.OK || k1.PrimaryKey == k2.PrimaryKey {
				t.Fatalf("neighboring large integers %s vs %s collided in PrimaryKey", p[0], p[1])
			}
		}
	})

	t.Run("fix_alongs_truncated_missing_template_exact_pauses_and_hashed_route_logs", func(t *testing.T) {
		// FA1: truncated flag on LoadBodyKeyCandidates.
		storeFA := newBodyKeyTestStore()
		bFA := NewBodyKeyBuilder(storeFA, BodyKeyConfig{
			Kind:     models.HTTP2,
			ViewTag:  "read",
			RouteKey: "POST:/fa1",
			Extract:  extractTestJSONBodyKey,
		})
		for i := 0; i < 80; i++ {
			mk := makeBodyKeyMock(fmt.Sprintf("fa-%02d", i), fmt.Sprintf(`{"id":%d}`, i), baseTime.Add(time.Duration(i)*time.Second))
			storeFA.byName[mk.Name] = mk
			bFA.Add(mk)
		}
		idxFA, okFA := bFA.Commit()
		if !okFA || idxFA == nil {
			t.Fatalf("FA1 commit failed")
		}
		pos70 := make([]uint32, 70)
		for i := range pos70 {
			pos70[i] = uint32(i)
		}
		loaded70, trunc70, err70 := LoadBodyKeyCandidates(ctx, storeFA, idxFA, pos70, BodyKeyLoadOpts{Limit: 64})
		if err70 != nil || len(loaded70) != 64 || !trunc70 {
			t.Fatalf("FA1 want len=64 truncated=true, got len=%d truncated=%v err=%v", len(loaded70), trunc70, err70)
		}
		// Deduplicated duplicates below limit must NOT report truncated.
		dupPos := make([]uint32, 80)
		for i := range dupPos {
			dupPos[i] = uint32(i % 10)
		}
		loaded10, trunc10, err10 := LoadBodyKeyCandidates(ctx, storeFA, idxFA, dupPos, BodyKeyLoadOpts{Limit: 64})
		if err10 != nil || len(loaded10) != 10 || trunc10 {
			t.Fatalf("FA1 dedup below cap want len=10 truncated=false, got len=%d truncated=%v err=%v", len(loaded10), trunc10, err10)
		}

		// FA2: any recording lacking HasTemplateHash in >64 bucket triggers Fallback=true.
		var forcedKey [16]byte
		forcedKey[0] = 0x5A
		storeFA2 := newBodyKeyTestStore()
		bFA2 := NewBodyKeyBuilder(storeFA2, BodyKeyConfig{
			Kind:     models.HTTP2,
			ViewTag:  "read",
			RouteKey: "POST:/fa2",
			Extract: func(m *models.Mock) BodyKeyExtracted {
				if m.Name == "untemplated-65" {
					return BodyKeyExtracted{PrimaryKey: forcedKey, HasTemplateHash: false, RecUnix: m.Spec.ReqTimestampMock.UnixNano()}
				}
				return BodyKeyExtracted{PrimaryKey: forcedKey, HasTemplateHash: true, TemplateHash: [32]byte{1}, RecUnix: m.Spec.ReqTimestampMock.UnixNano()}
			},
		})
		for i := 0; i < 65; i++ {
			bFA2.Add(makeBodyKeyMock(fmt.Sprintf("tpl-%02d", i), `{"k":"v"}`, baseTime.Add(time.Duration(i)*time.Second)))
		}
		bFA2.Add(makeBodyKeyMock("untemplated-65", `{"k":"v"}`, baseTime.Add(65*time.Second)))
		idxFA2, okFA2 := bFA2.Commit()
		if !okFA2 || idxFA2 == nil {
			t.Fatalf("FA2 commit failed")
		}
		resFA2 := idxFA2.Lookup(BodyKeyQuery{PrimaryKey: forcedKey}, storeFA2.isSpent, nil, nil)
		if !resFA2.Fallback {
			t.Fatalf("FA2 >64 bucket containing untemplated recording must return Fallback=true, got %+v", resFA2)
		}

		// FA3: exact matches across pauses >64 do not starve later pauses or unused entries.
		windows := []models.TestWindow{
			{TestCase: "t1", Start: baseTime.Add(10 * time.Second), End: baseTime.Add(20 * time.Second)},
			{TestCase: "t2", Start: baseTime.Add(100 * time.Second), End: baseTime.Add(110 * time.Second)},
		}
		storeFA3 := newBodyKeyTestStore()
		storeFA3.sched = models.NewWindowSchedule(windows)
		storeFA3.curPause = 2
		exactBody := `{"job":"exact-multi-pause","status":"open"}`
		mocksFA3 := make([]*models.Mock, 0, 75)
		for i := 0; i < 70; i++ {
			mocksFA3 = append(mocksFA3, makeBodyKeyMock(fmt.Sprintf("ep1-%02d", i), exactBody, baseTime.Add(25*time.Second+time.Duration(i)*time.Millisecond)))
		}
		for i := 0; i < 5; i++ {
			mocksFA3 = append(mocksFA3, makeBodyKeyMock(fmt.Sprintf("ep2-%02d", i), exactBody, baseTime.Add(115*time.Second+time.Duration(i)*time.Millisecond)))
		}
		idxFA3, okFA3, errFA3 := LoadBodyKeyIndex(ctx, storeFA3, BodyKeyConfig{
			Kind:     models.HTTP2,
			ViewTag:  "read",
			RouteKey: "POST:/fa3",
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				for _, m := range mocksFA3 {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: extractTestJSONBodyKey,
		})
		if errFA3 != nil || !okFA3 || idxFA3 == nil {
			t.Fatalf("FA3 load failed: ok=%v err=%v", okFA3, errFA3)
		}
		for i := 0; i < 69; i++ {
			storeFA3.markSpent(fmt.Sprintf("ep1-%02d", i))
		}
		krFA3 := ComputeCanonicalJSONBodyKey([]byte("POST:/own/find"), []byte(exactBody), BodyKeyJSONOpts{})
		rawFA3 := sha256.Sum256([]byte(exactBody))
		resFA3 := idxFA3.Lookup(BodyKeyQuery{
			PrimaryKey: krFA3.PrimaryKey,
			HasRawHash: true,
			RawHash:    binary.LittleEndian.Uint64(rawFA3[:8]),
		}, storeFA3.isSpent, nil, nil)
		if resFA3.Fallback || !resFA3.HitPrimary {
			t.Fatalf("FA3 lookup failed: %+v", resFA3)
		}
		hasP1Unused, hasP2 := false, false
		for _, nm := range resFA3.ExactCandidateNames {
			if nm == "ep1-69" {
				hasP1Unused = true
			}
			if nm == "ep2-00" {
				hasP2 = true
			}
		}
		if !hasP1Unused || !hasP2 {
			t.Fatalf("FA3 exact candidates must include ep1-69 and ep2-00 across pauses, got %v", resFA3.ExactCandidateNames)
		}

		// FA5: raw RouteKey must never appear in Debug or Info logs; route_hash must be logged.
		secretRoute := "POST:/tenant/acme-secret-42/sql/SELECT_password"
		core, logs := observer.New(zap.DebugLevel)
		logger := zap.New(core)
		storeLog := newBodyKeyTestStore()
		idxLog, okLog, errLog := LoadBodyKeyIndex(ctx, storeLog, BodyKeyConfig{
			Kind:     models.HTTP2,
			ViewTag:  "read",
			RouteKey: secretRoute,
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				visit(makeBodyKeyMock("log-1", `{"id":"1"}`, baseTime))
				return nil
			},
			Extract: extractTestJSONBodyKey,
			Logger:  logger,
		})
		if errLog != nil || !okLog || idxLog == nil {
			t.Fatalf("FA5 build failed: ok=%v err=%v", okLog, errLog)
		}
		krHit := ComputeCanonicalJSONBodyKey([]byte("POST:/own/find"), []byte(`{"id":"1"}`), BodyKeyJSONOpts{})
		_ = idxLog.Lookup(BodyKeyQuery{PrimaryKey: krHit.PrimaryKey}, nil, nil, logger)
		var missKey [16]byte
		missKey[0] = 0xAA
		_ = idxLog.Lookup(BodyKeyQuery{PrimaryKey: missKey}, nil, nil, logger)
		// Also trigger over-cap Info log.
		storeCap := newBodyKeyTestStore()
		_, _, _ = LoadBodyKeyIndex(ctx, storeCap, BodyKeyConfig{
			Kind:          models.HTTP2,
			ViewTag:       "read",
			RouteKey:      secretRoute,
			MaxRouteBytes: 256,
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				for i := 0; i < 40; i++ {
					if !visit(makeBodyKeyMock(fmt.Sprintf("cap-%02d", i), fmt.Sprintf(`{"id":"%d"}`, i), baseTime.Add(time.Duration(i)*time.Second))) {
						return nil
					}
				}
				return nil
			},
			Extract: extractTestJSONBodyKey,
			Logger:  logger,
		})
		if logs.Len() < 3 {
			t.Fatalf("FA5 expected hit, miss, and over-cap logs, got %d", logs.Len())
		}
		wantHash := bodyKeyRouteHashHex(models.HTTP2, secretRoute)
		for _, entry := range logs.All() {
			sawHash := false
			for _, f := range entry.Context {
				if strings.Contains(f.String, secretRoute) || f.Key == "route" {
					t.Fatalf("FA5 raw RouteKey leaked in %q field %q=%q", entry.Message, f.Key, f.String)
				}
				if f.Key == "route_hash" && f.String == wantHash {
					sawHash = true
				}
			}
			if !sawHash {
				t.Fatalf("FA5 log entry %q missing expected route_hash=%s", entry.Message, wantHash)
			}
		}
	})

	t.Run("random_2000_calls_parity_vs_full_walk", func(t *testing.T) {
		windows := []models.TestWindow{
			{TestCase: "t1", Start: baseTime.Add(10 * time.Second), End: baseTime.Add(20 * time.Second)},
			{TestCase: "t2", Start: baseTime.Add(200 * time.Second), End: baseTime.Add(210 * time.Second)},
		}
		sched := models.NewWindowSchedule(windows)
		store := newBodyKeyTestStore()
		store.sched = sched
		store.curPause = 1

		type recEntry struct {
			mock     *models.Mock
			matchKey string // canonical semantic match key evaluated by the full protocol comparator
			marked   bool
			pauseIdx int
		}

		var cohort []recEntry
		addRec := func(name, body, matchKey string, ts time.Time, marked bool) {
			mk := makeBodyKeyMock(name, body, ts)
			if marked {
				mk.Spec.Metadata = map[string]string{"marked": "true"}
			}
			store.byName[mk.Name] = mk
			pIdx := -1
			if rp, okP := RecordingPauseIndex(sched, mk); okP {
				pIdx = rp
			}
			cohort = append(cohort, recEntry{mock: mk, matchKey: matchKey, marked: marked, pauseIdx: pIdx})
		}

		// Pause 1 recordings (25s..150s) and Pause 2 recordings (220s..350s).
		seq := 0
		nextTS := func(pause int) time.Time {
			seq++
			if pause == 1 {
				return baseTime.Add(25*time.Second + time.Duration(seq)*10*time.Millisecond)
			}
			return baseTime.Add(220*time.Second + time.Duration(seq)*10*time.Millisecond)
		}

		// 1) Large uniform poll bucket (>64): 80 pending + 10 done across pauses 1 & 2.
		for i := 0; i < 60; i++ {
			addRec(fmt.Sprintf("poll-p1-a-%02d", i), fmt.Sprintf(`{"job":"poll-1","request_id":"r-%d","as_of":"2026-06-01"}`, i), "poll-1:2026-06-01", nextTS(1), false)
		}
		for i := 0; i < 5; i++ {
			addRec(fmt.Sprintf("poll-p1-b-%02d", i), fmt.Sprintf(`{"job":"poll-1","request_id":"rb-%d","as_of":"2026-06-02"}`, i), "poll-1:2026-06-02", nextTS(1), false)
		}
		for i := 0; i < 20; i++ {
			addRec(fmt.Sprintf("poll-p2-a-%02d", i), fmt.Sprintf(`{"job":"poll-1","request_id":"rp2-%d","as_of":"2026-06-01"}`, i), "poll-1:2026-06-01", nextTS(2), false)
		}
		for i := 0; i < 5; i++ {
			addRec(fmt.Sprintf("poll-p2-b-%02d", i), fmt.Sprintf(`{"job":"poll-1","request_id":"rp2b-%d","as_of":"2026-06-02"}`, i), "poll-1:2026-06-02", nextTS(2), false)
		}

		// 2) Large start_time bucket (>64): 66 start_time:9 + 6 start_time:17.
		for i := 0; i < 66; i++ {
			addRec(fmt.Sprintf("st9-%02d", i), `{"job":"sched","start_time":9}`, "sched:9", nextTS(1), false)
		}
		for i := 0; i < 6; i++ {
			addRec(fmt.Sprintf("st17-%02d", i), `{"job":"sched","start_time":17}`, "sched:17", nextTS(2), false)
		}

		// 3) State open vs closed (70 total) + nested order.state.
		for i := 0; i < 65; i++ {
			addRec(fmt.Sprintf("st-open-%02d", i), `{"state":"open","kind":"order"}`, "state:open", nextTS(1), false)
		}
		for i := 0; i < 5; i++ {
			addRec(fmt.Sprintf("st-closed-%02d", i), `{"state":"closed","kind":"order"}`, "state:closed", nextTS(1), false)
		}
		for i := 0; i < 4; i++ {
			addRec(fmt.Sprintf("ord-open-%02d", i), `{"order":{"state":"open"}}`, "order.state:open", nextTS(1), false)
			addRec(fmt.Sprintf("ord-closed-%02d", i), `{"order":{"state":"closed"}}`, "order.state:closed", nextTS(2), false)
		}

		// 4) Neighboring 18-digit account integers.
		for i := 0; i < 4; i++ {
			addRec(fmt.Sprintf("int18-a-%02d", i), `{"account":123456789012345678}`, "acct:678", nextTS(1), false)
			addRec(fmt.Sprintf("int18-b-%02d", i), `{"account":123456789012345679}`, "acct:679", nextTS(2), false)
		}

		// 5) Small buckets per customer.
		for c := 0; c < 15; c++ {
			for k := 0; k < 3; k++ {
				body := fmt.Sprintf(`{"customer":"c-%02d","request_id":"cr-%d-%d"}`, c, c, k)
				addRec(fmt.Sprintf("cust-%02d-%02d", c, k), body, fmt.Sprintf("cust:%02d", c), nextTS(1+(k%2)), false)
			}
		}

		// 6) Large non-uniform bucket (>64 recordings, 40 distinct templates > 32 -> Fallback=true).
		for i := 0; i < 70; i++ {
			day := fmt.Sprintf("2026-07-%02d", (i%40)+1)
			if i%40 >= 31 {
				day = fmt.Sprintf("2026-08-%02d", (i%40)-30)
			}
			body := fmt.Sprintf(`{"job":"nonuniform","as_of":"%s"}`, day)
			addRec(fmt.Sprintf("nu-%02d", i), body, "nonuniform:"+day, nextTS(1), false)
		}

		// 7) Marked + Unindexed recordings.
		for i := 0; i < 3; i++ {
			addRec(fmt.Sprintf("marked-%02d", i), `{"kind":"special-marked"}`, "marked:special", nextTS(1), true)
			addRec(fmt.Sprintf("unidx-%02d", i), `not-json-payload-raw`, "raw:unidx", nextTS(2), false)
		}

		entryByName := make(map[string]recEntry, len(cohort))
		for _, e := range cohort {
			entryByName[e.mock.Name] = e
		}

		var stats BodyKeyStats
		idx, ok, err := LoadBodyKeyIndex(ctx, store, BodyKeyConfig{
			Kind:     models.HTTP2,
			ViewTag:  "read",
			RouteKey: "POST:/parity-2000",
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				for _, e := range cohort {
					if !visit(e.mock) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) BodyKeyExtracted {
				if m.Spec.Metadata["marked"] == "true" {
					return BodyKeyExtracted{Marked: true, RecUnix: m.Spec.ReqTimestampMock.UnixNano()}
				}
				return extractTestJSONBodyKey(m)
			},
			Stats: &stats,
		})
		if err != nil || !ok || idx == nil {
			t.Fatalf("LoadBodyKeyIndex(parity): ok=%v err=%v", ok, err)
		}

		// Full protocol comparison over an arbitrary slice of candidate mocks:
		// earliest unused in curPause -> earliest unused any pause ->
		// earliest used in curPause -> earliest used any pause.
		pickBest := func(cands []*models.Mock, matchKey string, curPause int, spent map[string]bool) string {
			var bestName string
			bestTier := 5
			var bestUnix int64
			for _, m := range cands {
				e := entryByName[m.Name]
				if e.matchKey != matchKey {
					continue
				}
				var tier int
				isUsed := spent[m.Name]
				inCur := e.pauseIdx == curPause
				switch {
				case !isUsed && inCur:
					tier = 0
				case !isUsed && !inCur:
					tier = 1
				case isUsed && inCur:
					tier = 2
				default:
					tier = 3
				}
				ts := m.Spec.ReqTimestampMock.UnixNano()
				if tier < bestTier || (tier == bestTier && bodyKeyEarlierUnix(ts, bestUnix, m.Name, bestName)) {
					bestTier = tier
					bestUnix = ts
					bestName = m.Name
				}
			}
			return bestName
		}

		allMocks := make([]*models.Mock, len(cohort))
		for i, e := range cohort {
			allMocks[i] = e.mock
		}

		type querySpec struct {
			body     string
			matchKey string
		}
		queries := []querySpec{
			{`{"job":"poll-1","request_id":"live-p","as_of":"2026-06-01"}`, "poll-1:2026-06-01"},
			{`{"job":"poll-1","request_id":"live-p","as_of":"2026-06-02"}`, "poll-1:2026-06-02"},
			{`{"job":"sched","start_time":9}`, "sched:9"},
			{`{"job":"sched","start_time":17}`, "sched:17"},
			{`{"state":"open","kind":"order"}`, "state:open"},
			{`{"state":"closed","kind":"order"}`, "state:closed"},
			{`{"order":{"state":"open"}}`, "order.state:open"},
			{`{"order":{"state":"closed"}}`, "order.state:closed"},
			{`{"account":123456789012345678}`, "acct:678"},
			{`{"account":123456789012345679}`, "acct:679"},
			{`{"account":123456789012345680}`, "acct:miss"},
			{`{"job":"nonuniform","as_of":"2026-07-15"}`, "nonuniform:2026-07-15"},
			{`{"job":"nonuniform","as_of":"2026-08-05"}`, "nonuniform:2026-08-05"},
			{`{"kind":"special-marked"}`, "marked:special"},
			{`not-json-payload-raw`, "raw:unidx"},
		}
		for c := 0; c < 15; c++ {
			queries = append(queries, querySpec{
				body:     fmt.Sprintf(`{"customer":"c-%02d","request_id":"live-%d"}`, c, c),
				matchKey: fmt.Sprintf("cust:%02d", c),
			})
		}

		rng := rand.New(rand.NewSource(20261229))
		spentFull := make(map[string]bool)
		spentIdx := make(map[string]bool)
		fastPathHits := 0

		for call := 0; call < 2000; call++ {
			// Periodically switch pause or reset consumption to exercise fresh + saturated states.
			if call%250 == 0 {
				store.mu.Lock()
				store.curPause = 1 + (call/250)%2
				store.mu.Unlock()
			}
			if call%500 == 0 && call > 0 {
				spentFull = make(map[string]bool)
				spentIdx = make(map[string]bool)
			}
			store.mu.Lock()
			curPause := store.curPause
			store.mu.Unlock()

			qs := queries[rng.Intn(len(queries))]

			// 1) Full linear walk ground truth.
			wantName := pickBest(allMocks, qs.matchKey, curPause, spentFull)

			// 2) BodyKeyIndex candidate path (with safe fallback on Fallback, miss, or truncated).
			var gotName string
			kr := ComputeCanonicalJSONBodyKey([]byte("POST:/own/find"), []byte(qs.body), BodyKeyJSONOpts{})
			if !kr.OK {
				gotName = pickBest(allMocks, qs.matchKey, curPause, spentIdx)
			} else {
				usedFn := func(name string) bool { return spentIdx[name] }
				res := idx.Lookup(BodyKeyQuery{PrimaryKey: kr.PrimaryKey}, usedFn, &stats, nil)
				if res.Fallback || !res.HitPrimary {
					gotName = pickBest(allMocks, qs.matchKey, curPause, spentIdx)
				} else {
					pos := make([]uint32, 0, len(res.CandidatePositions)+len(res.MarkedPositions)+len(res.UnindexedPositions))
					pos = append(pos, res.CandidatePositions...)
					pos = append(pos, res.MarkedPositions...)
					pos = append(pos, res.UnindexedPositions...)
					loaded, truncated, lErr := LoadBodyKeyCandidates(ctx, store, idx, pos, BodyKeyLoadOpts{
						Limit:             MaxBodyKeyLoadLimit,
						PresentPauseFirst: true,
					})
					if lErr != nil {
						t.Fatalf("call %d load err: %v", call, lErr)
					}
					if truncated {
						gotName = pickBest(allMocks, qs.matchKey, curPause, spentIdx)
					} else {
						gotName = pickBest(loaded, qs.matchKey, curPause, spentIdx)
						fastPathHits++
					}
				}
			}

			if gotName != wantName {
				t.Fatalf("call %d (pause=%d query=%s): index answer %q != full walk %q", call, curPause, qs.matchKey, gotName, wantName)
			}
			if wantName != "" {
				spentFull[wantName] = true
				spentIdx[wantName] = true
			}
		}
		if fastPathHits < 1400 {
			t.Fatalf("expected index fast path to serve most of 2,000 random calls, got only %d", fastPathHits)
		}
		if stats.Builds.Load() != 1 {
			t.Fatalf("expected 1 build across 2,000 random calls, got %d", stats.Builds.Load())
		}
	})

	t.Run("later_pause_confirms_receipt_write_in_shared_order", func(t *testing.T) {
		windows := []models.TestWindow{
			{TestCase: "t1", Start: baseTime.Add(10 * time.Second), End: baseTime.Add(20 * time.Second)},
			{TestCase: "t2", Start: baseTime.Add(100 * time.Second), End: baseTime.Add(110 * time.Second)},
		}
		sched := models.NewWindowSchedule(windows)

		// 200 receipt-only write recordings across 3 pauses:
		// pause 0 (startup, <10s): 67 recs
		// pause 1 (between t1 and t2, 25s..): 67 recs
		// pause 2 (after t2, 120s..): 66 recs
		buildWriteCohort := func(store *bodyKeyTestStore) []*models.Mock {
			mocks := make([]*models.Mock, 0, 200)
			add := func(name string, ts time.Time, seq int) {
				mk := makeBodyKeyMock(name, fmt.Sprintf(`{"customer":"cust-42","request_id":"req-%03d","op":"write"}`, seq), ts)
				mk.Spec.HTTP2Resp = &models.HTTP2Resp{StatusCode: 200, Body: `{"ok":true}`}
				mocks = append(mocks, mk)
				store.byName[mk.Name] = mk
			}
			seq := 0
			for i := 0; i < 67; i++ {
				add(fmt.Sprintf("p0-%02d", i), baseTime.Add(time.Duration(i)*10*time.Millisecond), seq)
				seq++
			}
			for i := 0; i < 67; i++ {
				add(fmt.Sprintf("p1-%02d", i), baseTime.Add(25*time.Second+time.Duration(i)*10*time.Millisecond), seq)
				seq++
			}
			for i := 0; i < 66; i++ {
				add(fmt.Sprintf("p2-%02d", i), baseTime.Add(120*time.Second+time.Duration(i)*10*time.Millisecond), seq)
				seq++
			}
			return mocks
		}

		// Case 1: Replay in pause 1 (present pause=1 -> earlier pause=0 -> later pause=2).
		store := newBodyKeyTestStore()
		store.sched = sched
		store.curPause = 1
		mocks := buildWriteCohort(store)
		var stats BodyKeyStats
		idx, ok, err := LoadBodyKeyIndex(ctx, store, BodyKeyConfig{
			Kind:     models.HTTP2,
			ViewTag:  "write",
			RouteKey: "POST:/write/shared-order-p1",
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: extractTestJSONBodyKey,
			Stats:   &stats,
		})
		if err != nil || !ok || idx == nil {
			t.Fatalf("LoadBodyKeyIndex(shared-order): ok=%v err=%v", ok, err)
		}
		kr := ComputeCanonicalJSONBodyKey([]byte("POST:/own/find"), []byte(`{"customer":"cust-42","request_id":"live-new-id","op":"write"}`), BodyKeyJSONOpts{})
		for call := 0; call < 200; call++ {
			res := idx.Lookup(BodyKeyQuery{PrimaryKey: kr.PrimaryKey}, store.isSpent, &stats, nil)
			if res.Fallback || !res.HitPrimary {
				t.Fatalf("call %d: want non-fallback hit, got %+v", call, res)
			}
			loaded, truncated, lErr := LoadBodyKeyCandidates(ctx, store, idx, res.CandidatePositions, BodyKeyLoadOpts{
				Limit:             MaxBodyKeyLoadLimit,
				PresentPauseFirst: true,
				Stats:             &stats,
			})
			if lErr != nil || truncated || len(loaded) == 0 {
				t.Fatalf("call %d: load failed len=%d truncated=%v err=%v", call, len(loaded), truncated, lErr)
			}
			var chosen *models.Mock
			for _, cand := range loaded {
				if !store.isSpent(cand.Name) && AllowAnyPauseReceiptWrite(store, cand, false, true) {
					chosen = cand
					break
				}
			}
			if chosen == nil {
				t.Fatalf("call %d: expected confirmed write candidate", call)
			}
			var want string
			switch {
			case call < 67:
				want = fmt.Sprintf("p1-%02d", call)
			case call < 134:
				want = fmt.Sprintf("p0-%02d", call-67)
			default:
				want = fmt.Sprintf("p2-%02d", call-134)
			}
			if chosen.Name != want {
				t.Fatalf("call %d: want %s (present pause 1, then pause 0, then later pause 2), got %s", call, want, chosen.Name)
			}
			store.markSpent(chosen.Name)
		}
		if stats.Builds.Load() != 1 {
			t.Fatalf("expected 1 build across 200 write confirmations, got %d", stats.Builds.Load())
		}

		// Case 2: Startup pause 0 (curPause=0) puts pause 0 first, then pause 1, then pause 2.
		storeP0 := newBodyKeyTestStore()
		storeP0.sched = sched
		storeP0.curPause = 0
		sample := []*models.Mock{
			makeBodyKeyMock("p2-a", `{"op":"w"}`, baseTime.Add(125*time.Second)),
			makeBodyKeyMock("p1-a", `{"op":"w"}`, baseTime.Add(30*time.Second)),
			makeBodyKeyMock("p0-a", `{"op":"w"}`, baseTime.Add(1*time.Second)),
		}
		orderedP0 := OrderBodyKeyMocksPresentPauseFirst(storeP0, sample)
		if len(orderedP0) != 3 || orderedP0[0].Name != "p0-a" || orderedP0[1].Name != "p1-a" || orderedP0[2].Name != "p2-a" {
			t.Fatalf("curPause=0 order want [p0-a p1-a p2-a], got [%s %s %s]", orderedP0[0].Name, orderedP0[1].Name, orderedP0[2].Name)
		}
		if sample[0].Name != "p2-a" {
			t.Fatalf("OrderBodyKeyMocksPresentPauseFirst mutated caller slice")
		}
		storeP1 := newBodyKeyTestStore()
		storeP1.sched = sched
		storeP1.curPause = 1
		orderedP1 := OrderBodyKeyMocksPresentPauseFirst(storeP1, sample)
		if len(orderedP1) != 3 || orderedP1[0].Name != "p1-a" || orderedP1[1].Name != "p0-a" || orderedP1[2].Name != "p2-a" {
			t.Fatalf("curPause=1 order want [p1-a p0-a p2-a], got [%s %s %s]", orderedP1[0].Name, orderedP1[1].Name, orderedP1[2].Name)
		}

		// AllowAnyPauseReceiptWrite refuses when another field differs or response carries data.
		dataWrite := makeBodyKeyMock("data-w", `{"op":"w"}`, baseTime.Add(125*time.Second))
		dataWrite.Spec.HTTP2Resp = &models.HTTP2Resp{StatusCode: 200, Body: `{"order_id":"ord-99","amount":500}`}
		if AllowAnyPauseReceiptWrite(storeP1, dataWrite, false, true) {
			t.Fatalf("data-carrying write response must not be treated as bare receipt")
		}
		receiptWrite := makeBodyKeyMock("rcpt-w", `{"op":"w"}`, baseTime.Add(125*time.Second))
		receiptWrite.Spec.HTTP2Resp = &models.HTTP2Resp{StatusCode: 200, Body: `{"ok":true}`}
		if AllowAnyPauseReceiptWrite(storeP1, receiptWrite, true, false) {
			t.Fatalf("write differing in non-request-id field must not be allowed via AllowAnyPauseReceiptWrite")
		}
		if !AllowAnyPauseReceiptWrite(storeP1, receiptWrite, false, true) {
			t.Fatalf("bare-receipt write differing only by request ID must be allowed from later pause")
		}
	})
}

func TestBodyKeyIndex_R3b_SessionIDOutOfOrderAndNilUsedFallback(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	t.Run("session_id_70_out_of_order_distinct_rows", func(t *testing.T) {
		// Non-request-id stripped fields (session_id, sid, sign, mac, *_token)
		// must enter DateWeekdayHash so distinct values stay distinct in >64
		// buckets, while true per-call request/trace/span/correlation/idempotency/
		// nonce fields stay absent from DateWeekdayHash.
		for _, field := range []string{"session_id", "sid", "sign", "mac", "auth_token"} {
			k1 := ComputeCanonicalJSONBodyKey([]byte("POST:/sess"), []byte(fmt.Sprintf(`{"%s":"val-aaa-1111111111111111"}`, field)), BodyKeyJSONOpts{})
			k2 := ComputeCanonicalJSONBodyKey([]byte("POST:/sess"), []byte(fmt.Sprintf(`{"%s":"val-bbb-2222222222222222"}`, field)), BodyKeyJSONOpts{})
			if !k1.OK || !k2.OK {
				t.Fatalf("field %s parse failed", field)
			}
			if k1.DateWeekdayHash == k2.DateWeekdayHash {
				t.Fatalf("field %s must be hashed into DateWeekdayHash so distinct values do not collapse", field)
			}
		}
		for _, field := range []string{"request_id", "trace_id", "span_id", "correlation_id", "idempotency_key", "nonce"} {
			k1 := ComputeCanonicalJSONBodyKey([]byte("POST:/req"), []byte(fmt.Sprintf(`{"%s":"req-111","status":"open"}`, field)), BodyKeyJSONOpts{})
			k2 := ComputeCanonicalJSONBodyKey([]byte("POST:/req"), []byte(fmt.Sprintf(`{"%s":"req-222","status":"open"}`, field)), BodyKeyJSONOpts{})
			if !k1.OK || !k2.OK {
				t.Fatalf("field %s parse failed", field)
			}
			if k1.PrimaryKey != k2.PrimaryKey || k1.DateWeekdayHash != k2.DateWeekdayHash {
				t.Fatalf("per-call field %s should normalize in both PrimaryKey and DateWeekdayHash", field)
			}
		}

		// Case A: 70 distinct session_ids in one pause, called out of order.
		store := newBodyKeyTestStore()
		mocks := make([]*models.Mock, 0, 70)
		for i := 0; i < 70; i++ {
			sid := fmt.Sprintf("11111111-2222-4333-8444-%012d", i+1)
			mk := makeBodyKeyMock(
				fmt.Sprintf("sess-%02d", i),
				fmt.Sprintf(`{"session_id":"%s"}`, sid),
				baseTime.Add(time.Duration(i)*time.Second),
			)
			mocks = append(mocks, mk)
			store.byName[mk.Name] = mk
		}
		idx, ok, err := LoadBodyKeyIndex(ctx, store, BodyKeyConfig{
			Kind:     models.HTTP2,
			ViewTag:  "read",
			RouteKey: "POST:/session/get",
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: extractTestJSONBodyKey,
		})
		if err != nil || !ok || idx == nil {
			t.Fatalf("LoadBodyKeyIndex(session70): ok=%v err=%v", ok, err)
		}
		// All 70 sessions called out of order must get Fallback=true (70 > 21
		// template groups) and never hide any session behind first/last.
		for step := 0; step < 70; step++ {
			i := (step*37 + 13) % 70
			sid := fmt.Sprintf("11111111-2222-4333-8444-%012d", i+1)
			wantName := fmt.Sprintf("sess-%02d", i)
			kr := ComputeCanonicalJSONBodyKey([]byte("POST:/own/find"), []byte(fmt.Sprintf(`{"session_id":"%s"}`, sid)), BodyKeyJSONOpts{})
			res := idx.Lookup(BodyKeyQuery{PrimaryKey: kr.PrimaryKey}, store.isSpent, nil, nil)
			if res.Fallback {
				// Full scan finds own row.
				continue
			}
			found := false
			for _, nm := range res.CandidateNames {
				if nm == wantName {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("session %d (%s) hidden in >64 bucket with Fallback=false: candidates=%v", i, wantName, res.CandidateNames)
			}
		}

		// Case B: 70 recordings across 10 session_ids (7 each), called out of order
		// without Fallback: each session surfaces its own unused recording in order.
		store10 := newBodyKeyTestStore()
		mocks10 := make([]*models.Mock, 0, 70)
		for i := 0; i < 70; i++ {
			sIdx := i % 10
			sid := fmt.Sprintf("aaaaaaaa-bbbb-4ccc-8ddd-%012d", sIdx+1)
			mk := makeBodyKeyMock(
				fmt.Sprintf("s%02d-r%02d", sIdx, i/10),
				fmt.Sprintf(`{"session_id":"%s","request_id":"req-%02d"}`, sid, i),
				baseTime.Add(time.Duration(i)*time.Second),
			)
			mocks10 = append(mocks10, mk)
			store10.byName[mk.Name] = mk
		}
		idx10, ok10, err10 := LoadBodyKeyIndex(ctx, store10, BodyKeyConfig{
			Kind:     models.HTTP2,
			ViewTag:  "read",
			RouteKey: "POST:/session/get10",
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				for _, m := range mocks10 {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: extractTestJSONBodyKey,
		})
		if err10 != nil || !ok10 || idx10 == nil {
			t.Fatalf("LoadBodyKeyIndex(session10): ok=%v err=%v", ok10, err10)
		}
		for round := 0; round < 7; round++ {
			for step := 0; step < 10; step++ {
				sIdx := (step*7 + 3) % 10
				sid := fmt.Sprintf("aaaaaaaa-bbbb-4ccc-8ddd-%012d", sIdx+1)
				wantName := fmt.Sprintf("s%02d-r%02d", sIdx, round)
				kr := ComputeCanonicalJSONBodyKey([]byte("POST:/own/find"), []byte(fmt.Sprintf(`{"session_id":"%s","request_id":"live-%d-%d"}`, sid, round, sIdx)), BodyKeyJSONOpts{})
				res := idx10.Lookup(BodyKeyQuery{PrimaryKey: kr.PrimaryKey}, store10.isSpent, nil, nil)
				if res.Fallback || !res.HitPrimary {
					t.Fatalf("10-session bucket round %d s=%d want non-fallback hit, got %+v", round, sIdx, res)
				}
				found := false
				for _, nm := range res.CandidateNames {
					if nm == wantName {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("10-session round %d s=%d missing own unused %s in %v", round, sIdx, wantName, res.CandidateNames)
				}
				store10.markSpent(wantName)
			}
		}
	})

	t.Run("nil_used_on_large_bucket_forces_fallback", func(t *testing.T) {
		store := newBodyKeyTestStore()
		mocks := make([]*models.Mock, 0, 70)
		for i := 0; i < 70; i++ {
			mocks = append(mocks, makeBodyKeyMock(
				fmt.Sprintf("big-%02d", i),
				fmt.Sprintf(`{"request_id":"req-%02d","status":"open"}`, i),
				baseTime.Add(time.Duration(i)*time.Second),
			))
		}
		idx, ok, err := LoadBodyKeyIndex(ctx, store, BodyKeyConfig{
			Kind:     models.HTTP2,
			ViewTag:  "read",
			RouteKey: "POST:/nil-used-big",
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: extractTestJSONBodyKey,
		})
		if err != nil || !ok || idx == nil {
			t.Fatalf("LoadBodyKeyIndex(nil-used): ok=%v err=%v", ok, err)
		}
		kr := ComputeCanonicalJSONBodyKey([]byte("POST:/own/find"), []byte(`{"request_id":"live","status":"open"}`), BodyKeyJSONOpts{})
		res := idx.Lookup(BodyKeyQuery{PrimaryKey: kr.PrimaryKey}, nil, nil, nil)
		if !res.Fallback {
			t.Fatalf("Lookup with used==nil on >64 bucket must return Fallback=true, got %+v", res)
		}
	})

	t.Run("parity_raw_hash_session_id_and_AAB_sequence", func(t *testing.T) {
		windows := []models.TestWindow{
			{TestCase: "t1", Start: baseTime.Add(10 * time.Second), End: baseTime.Add(20 * time.Second)},
			{TestCase: "t2", Start: baseTime.Add(200 * time.Second), End: baseTime.Add(210 * time.Second)},
		}
		sched := models.NewWindowSchedule(windows)
		store := newBodyKeyTestStore()
		store.sched = sched
		store.curPause = 1

		var cohort []*models.Mock
		add := func(name, body, resp string, ts time.Time) {
			mk := makeBodyKeyMock(name, body, ts)
			mk.Spec.HTTP2Resp = &models.HTTP2Resp{StatusCode: 200, Body: resp}
			cohort = append(cohort, mk)
			store.byName[mk.Name] = mk
		}
		// 1) A, A, B sequence inside a >64 bucket (68 A + 1 B across same key,
		//    identical request body so RawHash also matches!).
		aabBody := `{"job":"aab-job","status":"poll"}`
		for i := 0; i < 68; i++ {
			add(fmt.Sprintf("aab-A-%02d", i), aabBody, `{"ans":"A"}`, baseTime.Add(25*time.Second+time.Duration(i)*10*time.Millisecond))
		}
		add("aab-B-68", aabBody, `{"ans":"B"}`, baseTime.Add(26*time.Second))
		// Also exact RawHash copies in pause 2 so cross-pause RawHash is tested.
		for i := 0; i < 3; i++ {
			add(fmt.Sprintf("aab-p2-%02d", i), aabBody, `{"ans":"P2"}`, baseTime.Add(220*time.Second+time.Duration(i)*10*time.Millisecond))
		}

		// 2) Dropped session_id recordings in a >64 bucket (8 sessions x 9 recs = 72).
		for i := 0; i < 72; i++ {
			sIdx := i % 8
			sid := fmt.Sprintf("22222222-3333-4444-8555-%012d", sIdx+1)
			body := fmt.Sprintf(`{"session_id":"%s","request_id":"sr-%02d"}`, sid, i)
			add(fmt.Sprintf("sid%02d-%02d", sIdx, i/8), body, fmt.Sprintf(`{"owner":%d}`, sIdx), baseTime.Add(30*time.Second+time.Duration(i)*10*time.Millisecond))
		}

		idx, ok, err := LoadBodyKeyIndex(ctx, store, BodyKeyConfig{
			Kind:     models.HTTP2,
			ViewTag:  "read",
			RouteKey: "POST:/f3-parity",
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				for _, m := range cohort {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: extractTestJSONBodyKey,
		})
		if err != nil || !ok || idx == nil {
			t.Fatalf("LoadBodyKeyIndex(f3): ok=%v err=%v", ok, err)
		}

		// Real body matcher: compares exact JSON fields after ignoring request_id.
		matchesBody := func(recBody, liveBody string) bool {
			krRec := ComputeCanonicalJSONBodyKey([]byte("m"), []byte(recBody), BodyKeyJSONOpts{})
			krLive := ComputeCanonicalJSONBodyKey([]byte("m"), []byte(liveBody), BodyKeyJSONOpts{})
			return krRec.OK && krLive.OK && krRec.PrimaryKey == krLive.PrimaryKey && krRec.DateWeekdayHash == krLive.DateWeekdayHash
		}
		// Full linear walk: earliest unused in curPause -> earliest unused any pause ->
		// latest used in curPause -> latest used any pause.
		pickLinear := func(cands []*models.Mock, liveBody string, curPause int, spent map[string]bool) *models.Mock {
			var unusedCur, unusedAny, usedCur, usedAny *models.Mock
			for _, m := range cands {
				if !matchesBody(m.Spec.HTTP2Req.Body, liveBody) {
					continue
				}
				pIdx, _ := RecordingPauseIndex(sched, m)
				inCur := pIdx == curPause
				isUsed := spent[m.Name]
				if !isUsed {
					if inCur {
						if unusedCur == nil || bodyKeyEarlierUnix(m.Spec.ReqTimestampMock.UnixNano(), unusedCur.Spec.ReqTimestampMock.UnixNano(), m.Name, unusedCur.Name) {
							unusedCur = m
						}
					} else {
						if unusedAny == nil || bodyKeyEarlierUnix(m.Spec.ReqTimestampMock.UnixNano(), unusedAny.Spec.ReqTimestampMock.UnixNano(), m.Name, unusedAny.Name) {
							unusedAny = m
						}
					}
				} else {
					if inCur {
						if usedCur == nil || bodyKeyEarlierUnix(usedCur.Spec.ReqTimestampMock.UnixNano(), m.Spec.ReqTimestampMock.UnixNano(), usedCur.Name, m.Name) {
							usedCur = m
						}
					} else {
						if usedAny == nil || bodyKeyEarlierUnix(usedAny.Spec.ReqTimestampMock.UnixNano(), m.Spec.ReqTimestampMock.UnixNano(), usedAny.Name, m.Name) {
							usedAny = m
						}
					}
				}
			}
			for _, c := range []*models.Mock{unusedCur, unusedAny, usedCur, usedAny} {
				if c != nil {
					return c
				}
			}
			return nil
		}

		spentFull := make(map[string]bool)
		spentIdx := make(map[string]bool)
		runStep := func(stepLabel, liveBody string, useRawHash bool, curPause int) *models.Mock {
			store.mu.Lock()
			store.curPause = curPause
			store.mu.Unlock()

			want := pickLinear(cohort, liveBody, curPause, spentFull)

			kr := ComputeCanonicalJSONBodyKey([]byte("POST:/own/find"), []byte(liveBody), BodyKeyJSONOpts{})
			q := BodyKeyQuery{PrimaryKey: kr.PrimaryKey}
			if useRawHash {
				sum := sha256.Sum256([]byte(liveBody))
				q.HasRawHash = true
				q.RawHash = binary.LittleEndian.Uint64(sum[:8])
			}
			res := idx.Lookup(q, func(nm string) bool { return spentIdx[nm] }, nil, nil)
			if res.Fallback || !res.HitPrimary {
				t.Fatalf("%s: expected non-fallback hit, got %+v", stepLabel, res)
			}
			pos := res.CandidatePositions
			if useRawHash && len(res.ExactCandidatePositions) > 0 {
				pos = res.ExactCandidatePositions
			}
			loaded, truncated, lErr := LoadBodyKeyCandidates(ctx, store, idx, pos, BodyKeyLoadOpts{
				Limit:             MaxBodyKeyLoadLimit,
				PresentPauseFirst: true,
			})
			if lErr != nil || truncated {
				t.Fatalf("%s: load failed truncated=%v err=%v", stepLabel, truncated, lErr)
			}
			got := pickLinear(loaded, liveBody, curPause, spentIdx)
			if (want == nil) != (got == nil) || (want != nil && got.Name != want.Name) {
				t.Fatalf("%s: index %v != full walk %v", stepLabel, got, want)
			}
			if want != nil {
				spentFull[want.Name] = true
				spentIdx[want.Name] = true
			}
			return got
		}

		// Sequence 1: A, A, ..., A (68x), then B, then pause-2 P2 (3x), then repeats (latest used = B in curPause 1!).
		for i := 0; i < 68; i++ {
			got := runStep(fmt.Sprintf("aab-A-%d", i), aabBody, true, 1)
			if got.Spec.HTTP2Resp.Body != `{"ans":"A"}` {
				t.Fatalf("call %d want A, got %s (%s)", i, got.Name, got.Spec.HTTP2Resp.Body)
			}
		}
		gotB := runStep("aab-B-68", aabBody, true, 1)
		if gotB.Name != "aab-B-68" || gotB.Spec.HTTP2Resp.Body != `{"ans":"B"}` {
			t.Fatalf("call 68 want aab-B-68 (B), got %s (%s)", gotB.Name, gotB.Spec.HTTP2Resp.Body)
		}
		// Next 3 calls drain pause-2 unused exact matches (RawHash across pauses >64!).
		for i := 0; i < 3; i++ {
			gotP2 := runStep(fmt.Sprintf("aab-p2-%d", i), aabBody, true, 1)
			if gotP2.Name != fmt.Sprintf("aab-p2-%02d", i) {
				t.Fatalf("pause-2 call %d want aab-p2-%02d, got %s", i, i, gotP2.Name)
			}
		}
		// After all exhausted, repeats in pause 1 must keep returning latest used in pause 1 (aab-B-68 = "B")!
		for rep := 0; rep < 2; rep++ {
			gotRep := runStep(fmt.Sprintf("aab-rep-%d", rep), aabBody, true, 1)
			if gotRep.Name != "aab-B-68" || gotRep.Spec.HTTP2Resp.Body != `{"ans":"B"}` {
				t.Fatalf("repeat %d want aab-B-68 (B), got %s", rep, gotRep.Name)
			}
		}

		// Sequence 2: 8 dropped session_ids called out of order with new request_ids.
		for round := 0; round < 9; round++ {
			for step := 0; step < 8; step++ {
				sIdx := (step*5 + 3) % 8
				sid := fmt.Sprintf("22222222-3333-4444-8555-%012d", sIdx+1)
				body := fmt.Sprintf(`{"session_id":"%s","request_id":"live-%d-%d"}`, sid, round, sIdx)
				got := runStep(fmt.Sprintf("sid-r%d-s%d", round, sIdx), body, false, 1)
				wantName := fmt.Sprintf("sid%02d-%02d", sIdx, round)
				if got.Name != wantName {
					t.Fatalf("session parity round %d s=%d want %s, got %s", round, sIdx, wantName, got.Name)
				}
			}
		}
	})
}
