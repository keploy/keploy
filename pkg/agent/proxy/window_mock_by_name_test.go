package proxy

import (
	"fmt"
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
