package proxy

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestLoadWindowMockByName_ResidentAndOffHeap12kO1(t *testing.T) {
	unreg := integrations.RegisterWindowKeyExtractor(models.HTTP, func(m *models.Mock) ([]string, bool, uint8) {
		if m != nil && m.Spec.HTTPReq != nil {
			return []string{"GET:" + m.Spec.HTTPReq.URL}, false, 0
		}
		return nil, true, 0
	})
	defer unreg()

	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	store, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	defer func() { _ = store.Close() }()

	const N = 12000
	poolNames := make([]string, N)
	for i := 0; i < N; i++ {
		name := fmt.Sprintf("pool-http-%05d", i)
		poolNames[i] = name
		mk := &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(time.Duration(i) * time.Millisecond),
				ResTimestampMock: t0.Add(time.Duration(i)*time.Millisecond + time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "/v1/orders"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: fmt.Sprintf(`{"id":%d}`, i)},
			},
		}
		if err := store.Add(mk); err != nil {
			t.Fatalf("store.Add %d: %v", i, err)
		}
	}
	pw, err := NewExactPoolWindow(store, 32<<20, poolNames, false, time.Time{}, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	defer mm.Close()
	mm.tierNameIndexEnabled.Store(true)
	mm.SetExactPoolWindow(pw)
	pw.published.Store(true)

	// 1) Off-heap O(1) lookup of entry #9999 out of 12,000 via HydrateWindowMockByName.
	start := time.Now()
	gotOff, err := integrations.HydrateWindowMockByName(mm, models.HTTP, []string{"GET:/v1/orders"}, "pool-http-09999")
	elapsedOff := time.Since(start)
	if err != nil || gotOff == nil || gotOff.Name != "pool-http-09999" {
		t.Fatalf("off-heap HydrateWindowMockByName failed: got=%v err=%v", gotOff, err)
	}
	if elapsedOff > 500*time.Millisecond {
		t.Fatalf("off-heap O(1) lookup took too long (%v)", elapsedOff)
	}

	// 2) Admit #9999 into resident memory (simulating AdmitServedMock);
	//    HydrateWindowMockByName must check memory FIRST and NEVER return nil!
	if err := pw.AdmitServedMock(mm, gotOff); err != nil {
		t.Fatalf("AdmitServedMock: %v", err)
	}
	gotRes, err := integrations.HydrateWindowMockByName(mm, models.HTTP, []string{"GET:/v1/orders"}, "pool-http-09999")
	if err != nil || gotRes == nil || gotRes.Name != "pool-http-09999" {
		t.Fatalf("resident HydrateWindowMockByName returned nil/wrong: got=%v err=%v", gotRes, err)
	}

	// 3) Missing name returns (nil, nil) in O(1).
	gotMiss, err := integrations.HydrateWindowMockByName(mm, models.HTTP, []string{"GET:/v1/orders"}, "does-not-exist")
	if err != nil || gotMiss != nil {
		t.Fatalf("missing name must return (nil, nil): got=%v err=%v", gotMiss, err)
	}

	// 4) Open test visibility: an owned mock in v.owned is found in memory O(1),
	//    while an unowned non-pool mock is hidden when open test is active.
	owned := &models.Mock{
		Version: models.GetVersion(),
		Name:    "tc1-owned-1",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: t0.Add(time.Minute),
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "/v1/owned"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
		},
	}
	mm.ServeExactTest("tc-1", []*models.Mock{owned})
	gotOwned, err := integrations.HydrateWindowMockByName(mm, models.HTTP, nil, "tc1-owned-1")
	if err != nil || gotOwned == nil || gotOwned.Name != "tc1-owned-1" {
		t.Fatalf("open test owned mock lookup failed: got=%v err=%v", gotOwned, err)
	}

	// heldScope forwards LoadWindowMockByName cleanly.
	held, _ := mm.HoldToRound(integrations.CallRound{})
	gotHeld, err := integrations.HydrateWindowMockByName(held, models.HTTP, nil, "tc1-owned-1")
	if err != nil || gotHeld == nil || gotHeld.Name != "tc1-owned-1" {
		t.Fatalf("heldScope LoadWindowMockByName failed: got=%v err=%v", gotHeld, err)
	}
}

func TestReleaseExactTest_BumpsStructuralOutsidePoolRevisionOnReclaim(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	defer mm.Close()

	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	owned := &models.Mock{
		Version: models.GetVersion(),
		Name:    "tc1-reclaim-1",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: t0,
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "/v1/reclaim"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
		},
	}
	mm.ServeExactTest("tc-1", []*models.Mock{owned})
	if !mm.DeleteFilteredMock(*owned) {
		t.Fatalf("expected DeleteFilteredMock to consume owned mock")
	}
	revBefore := mm.OutsidePoolStructuralRevision(models.HTTP)
	mm.ReleaseExactTest("tc-1", time.Now().Add(time.Minute))
	revAfter := mm.OutsidePoolStructuralRevision(models.HTTP)
	if revAfter <= revBefore {
		t.Fatalf("expected OutsidePoolStructuralRevision to advance on reclaim: before=%d after=%d", revBefore, revAfter)
	}
}

func TestLoadWindowMockByName_GapViewDoesNotLeakFilteredOrNonPoolMocks(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	perTest := &models.Mock{
		Version: models.GetVersion(),
		Name:    "tc1-private-mock",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: t0,
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "/v1/private"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "secret"},
		},
	}
	nonPoolUnf := &models.Mock{
		Version: models.GetVersion(),
		Name:    "other-nonpool-mock",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: t0.Add(time.Second),
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "/v1/other"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "other"},
		},
	}
	poolMock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "gap-pool-mock",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: t0.Add(2 * time.Second),
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "/v1/pool"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "pool"},
		},
	}

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	defer mm.Close()
	mm.SetFilteredMocks([]*models.Mock{perTest})
	mm.SetUnFilteredMocks([]*models.Mock{nonPoolUnf, poolMock})

	// App-start (before first test): filteredTree per-test recording MUST NOT leak.
	mm.ServeExactPool("start-pool", []string{"gap-pool-mock"})
	if gotStart, err := integrations.HydrateWindowMockByName(mm, models.HTTP, nil, "tc1-private-mock"); err != nil || gotStart != nil {
		t.Fatalf("app-start view leaked filteredTree per-test mock: got=%v err=%v", gotStart, err)
	}

	// Open and close a test so we enter a between-tests gap (atAppStart == false),
	// with ONLY gap-pool-mock in the active pool.
	mm.ServeExactTest("tc-0", nil)
	mm.ServeExactPool("gap-1", []string{"gap-pool-mock"})

	// Per-test recording in filteredTree MUST NOT leak in a gap view.
	gotPerTest, err := integrations.HydrateWindowMockByName(mm, models.HTTP, nil, "tc1-private-mock")
	if err != nil || gotPerTest != nil {
		t.Fatalf("gap view leaked per-test mock: got=%v err=%v", gotPerTest, err)
	}
	// Non-pool recording in unfilteredTree MUST NOT leak in an exact gap view.
	gotNonPool, err := integrations.HydrateWindowMockByName(mm, models.HTTP, nil, "other-nonpool-mock")
	if err != nil || gotNonPool != nil {
		t.Fatalf("gap view leaked non-pool mock: got=%v err=%v", gotNonPool, err)
	}
	// Active pool mock MUST still resolve in O(1).
	gotPool, err := integrations.HydrateWindowMockByName(mm, models.HTTP, nil, "gap-pool-mock")
	if err != nil || gotPool == nil || gotPool.Name != "gap-pool-mock" {
		t.Fatalf("gap view failed to resolve active pool mock: got=%v err=%v", gotPool, err)
	}
}

func TestLoadWindowMockByName_UnfilteredWindowRestoresSortOverrideOverlay(t *testing.T) {
	unreg := integrations.RegisterWindowKeyExtractor(models.HTTP, func(m *models.Mock) ([]string, bool, uint8) {
		if m != nil && m.Spec.HTTPReq != nil {
			return []string{"GET:" + m.Spec.HTTPReq.URL}, false, 0
		}
		return nil, true, 0
	})
	defer unreg()

	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	store, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	defer func() { _ = store.Close() }()

	mk := &models.Mock{
		Version: models.GetVersion(),
		Name:    "unf-evicted-1",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: t0,
			ResTimestampMock: t0.Add(time.Millisecond),
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "/v1/session"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "session"},
		},
	}
	if err := store.Add(mk); err != nil {
		t.Fatalf("store.Add: %v", err)
	}

	uw, err := NewUnfilteredWindow(store, 32<<20, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	defer mm.Close()
	mm.SetUnfilteredWindow(uw)
	uw.mu.Lock()
	uw.applyMapping = true
	uw.currentMapping = map[string]bool{"unf-evicted-1": false}
	uw.overlay["unf-evicted-1"] = windowOverlayEntry{
		hasSortOverride: true,
		sortOrder:       987654,
		isFiltered:      true,
	}
	uw.mu.Unlock()
	uw.published.Store(true)

	got, err := integrations.HydrateWindowMockByName(mm, models.HTTP, nil, "unf-evicted-1")
	if err != nil || got == nil {
		t.Fatalf("UnfilteredWindow HydrateWindowMockByName failed: got=%v err=%v", got, err)
	}
	if got.TestModeInfo.SortOrder != 987654 || !got.TestModeInfo.IsFiltered {
		t.Fatalf("overlay sortOverride lost on loadByNameIn: SortOrder=%d IsFiltered=%v (want 987654, true)",
			got.TestModeInfo.SortOrder, got.TestModeInfo.IsFiltered)
	}
}

func TestShapeBucketBuild_B1B2_RealMockManagerClosedAndRestaging(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	makeMock := func(name, id string, dt time.Duration) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(dt),
				ResTimestampMock: t0.Add(dt + time.Millisecond),
				Metadata:         map[string]string{"id": id},
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "/v1/items"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
			},
		}
	}

	t.Run("B1_real_closed_mockmanager_no_deadlock", func(t *testing.T) {
		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		mm.SetMocksWithWindow(nil, []*models.Mock{makeMock("m-1", "101", 0), makeMock("m-2", "102", time.Second)}, models.BaseTime, time.Time{})
		mm.Close()

		done := make(chan struct{})
		var (
			idx *integrations.ShapeBucketIndex
			err error
		)
		go func() {
			defer close(done)
			idx, _, err = integrations.GetOrBuildShapeBucketIndex(context.Background(), mm, integrations.ShapeBucketConfig{
				Kind:  models.HTTP,
				Shape: "real-closed-mm-b1",
				Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
					_ = visit(makeMock("m-1", "101", 0))
					return nil
				},
				Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
					return integrations.ShapeBucketExtracted{
						AnswerHasData: true,
						Slots:         []integrations.ShapeBucketSlot{{FieldName: "id", Value: m.Spec.Metadata["id"]}},
					}
				},
			})
		}()
		select {
		case <-done:
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if idx != nil && idx.Complete {
				t.Fatalf("closed MockManager must return Complete=false, got Complete=true")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("B1 deadlock on real closed MockManager")
		}
	})

	t.Run("B2_real_mockmanager_mid_staging_build_not_cached_under_new_set", func(t *testing.T) {
		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		defer mm.Close()
		set1 := []*models.Mock{makeMock("s1-1", "101", 0), makeMock("s1-2", "102", time.Second)}
		set2 := []*models.Mock{makeMock("s2-1", "201", 2*time.Second), makeMock("s2-2", "202", 3*time.Second)}
		mm.SetMocksWithWindow(nil, set1, models.BaseTime, time.Time{})

		inStream := make(chan struct{})
		restageDone := make(chan struct{})
		var triggerOnce sync.Once
		go func() {
			<-inStream
			mm.SetMocksWithWindow(nil, set2, models.BaseTime, time.Time{})
			close(restageDone)
		}()

		idxMid, fromCache, err := integrations.GetOrBuildShapeBucketIndex(context.Background(), mm, integrations.ShapeBucketConfig{
			Kind:  models.HTTP,
			Shape: "real-mid-staging-b2",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				triggerOnce.Do(func() {
					close(inStream)
					<-restageDone
				})
				for _, m := range set1 {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
				return integrations.ShapeBucketExtracted{
					AnswerHasData: true,
					Slots:         []integrations.ShapeBucketSlot{{FieldName: "id", Value: m.Spec.Metadata["id"]}},
				}
			},
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if idxMid.Complete || fromCache {
			t.Fatalf("mid-staging build must return Complete=false fromCache=false, got Complete=%v fromCache=%v",
				idxMid.Complete, fromCache)
		}

		// Subsequent call on set 2 must build set 2 cleanly and see s2-1/s2-2.
		idx2, fromCache2, err := integrations.GetOrBuildShapeBucketIndex(context.Background(), mm, integrations.ShapeBucketConfig{
			Kind:  models.HTTP,
			Shape: "real-mid-staging-b2",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range set2 {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
				return integrations.ShapeBucketExtracted{
					AnswerHasData: true,
					Slots:         []integrations.ShapeBucketSlot{{FieldName: "id", Value: m.Spec.Metadata["id"]}},
				}
			},
		})
		if err != nil || !idx2.Complete || fromCache2 || idx2.NumRecs != 2 {
			t.Fatalf("set 2 build failed: err=%v complete=%v fromCache=%v numRecs=%d",
				err, idx2 != nil && idx2.Complete, fromCache2, idx2.NumRecs)
		}
		q := idx2.Query([]integrations.ShapeBucketSlot{{FieldName: "id", Value: "201"}}, integrations.ShapeBucketQueryOpts{Now: t0})
		if q.NeverRecorded || len(q.Candidates) != 1 || idx2.RecName(q.Candidates[0]) != "s2-1" {
			t.Fatalf("set 2 query for 201 must match s2-1, got %+v", q)
		}
	})
}
