package proxy

import (
	"slices"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func testPropagatedHTTPMock(name string, headers map[string]string, propagated string, at time.Time) *models.Mock {
	m := &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": models.HTTPClient},
			HTTPReq: &models.HTTPReq{
				Method: "GET",
				URL:    "http://upstream/data",
				Header: headers,
			},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
	}
	if propagated != "" {
		m.Spec.Metadata[models.MetadataPropagatedHeaders] = propagated
	}
	m.TestModeInfo.Lifetime = models.LifetimePerTest
	m.TestModeInfo.LifetimeDerived = true
	return m
}

// §5.1 row 8 (non-exact) + pure read + served-only trail on GetConsumedMocks &
// GetPersistentConsumed (backing GET /mock/served).
func TestMockManagerAbsentPropagated_PureReadTrailAndWindowCloseClear(t *testing.T) {
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	mockA := testPropagatedHTTPMock("mock-a", map[string]string{"X-Tenant-Id": "A"}, "x-tenant-id", t0)
	mockB := testPropagatedHTTPMock("mock-b", map[string]string{"X-Tenant-Id": "B"}, "x-tenant-id", t0.Add(time.Millisecond))
	mm.SetMocksWithWindow([]*models.Mock{mockA, mockB}, nil, t0.Add(-time.Second), t0.Add(time.Second))
	mm.SetOpenTestAbsentPropagated(map[string]string{"X-Tenant-Id": "A"})

	// AbsentOK is a pure read: checking mockB and mockA must NOT mutate MockState.
	fnB := mm.AbsentOK(mockB)
	if fnB == nil || fnB("x-tenant-id", "B") {
		t.Fatalf("expected mock-b AbsentOK to reject mismatched value B")
	}
	fnA := mm.AbsentOK(mockA)
	if fnA == nil || !fnA("x-tenant-id", "A") {
		t.Fatalf("expected mock-a AbsentOK to excuse matching value A")
	}
	if got := mm.GetPersistentConsumed(); len(got) != 0 {
		t.Fatalf("AbsentOK must not mutate MockState, got %+v", got)
	}

	// Serve mock-a and record excused absent headers ONLY for mock-a.
	if !mm.DeleteFilteredMock(*mockA) {
		t.Fatal("expected DeleteFilteredMock(mock-a) to succeed")
	}
	mm.RecordServedAbsentExcused(mockA, []string{"X-Tenant-Id", "x-tenant-id", "x-region"})

	// Verify GET /mock/served backing map (GetPersistentConsumed).
	served := mm.GetPersistentConsumed()
	stA, ok := served["mock-a"]
	if !ok {
		t.Fatalf("expected mock-a in GetPersistentConsumed, got %+v", served)
	}
	if !slices.Equal(stA.ExcusedAbsentHeaders, []string{"x-region", "x-tenant-id"}) {
		t.Fatalf("persistent ExcusedAbsentHeaders = %v, want [x-region x-tenant-id]", stA.ExcusedAbsentHeaders)
	}
	if _, ok := served["mock-b"]; ok {
		t.Fatalf("rejected candidate mock-b must not appear in GetPersistentConsumed")
	}

	// Verify GetConsumedMocks also carries ExcusedAbsentHeaders.
	consumed := mm.GetConsumedMocks()
	if len(consumed) != 1 || consumed[0].Name != "mock-a" || !slices.Equal(consumed[0].ExcusedAbsentHeaders, []string{"x-region", "x-tenant-id"}) {
		t.Fatalf("GetConsumedMocks = %+v, want mock-a with [x-region x-tenant-id]", consumed)
	}

	// CloseActiveTestWindow clears openTestAbsentPropagated so nothing is excused
	// between tests in non-exact mode.
	mm.CloseActiveTestWindow()
	if mm.AbsentOK(mockA) != nil {
		t.Fatal("expected AbsentOK to return nil after CloseActiveTestWindow")
	}
}

// §5.1 row 9: scopedFor (scopedMockDb) and HoldToRound (heldScope) forward
// AbsentPropagatedMatcher, and heldScope fails closed when the staging moves.
func TestAbsentPropagatedMatcherForwardedThroughScopedForAndHoldToRound(t *testing.T) {
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	mockA := testPropagatedHTTPMock("mock-a", map[string]string{"X-Tenant-Id": "A"}, "x-tenant-id", t0)
	mm.SetMocksWithWindow([]*models.Mock{mockA}, nil, t0.Add(-time.Second), t0.Add(time.Second))
	mm.SetOpenTestAbsentPropagated(map[string]string{"x-tenant-id": "A"})

	// 1. scopedMockDb forwarding
	scoped := &scopedMockDb{MockMemDb: mm}
	fn := integrations.AbsentOKFor(scoped, mockA)
	if fn == nil || !fn("x-tenant-id", "A") {
		t.Fatal("scopedMockDb failed to forward AbsentOK")
	}
	if !mm.DeleteFilteredMock(*mockA) {
		t.Fatal("expected DeleteFilteredMock to succeed")
	}
	integrations.RecordServedAbsentExcused(scoped, mockA, []string{"x-tenant-id"})
	if got := mm.GetPersistentConsumed()["mock-a"].ExcusedAbsentHeaders; !slices.Equal(got, []string{"x-tenant-id"}) {
		t.Fatalf("scopedMockDb failed to forward RecordServedAbsentExcused, got %v", got)
	}

	// 2. HoldToRound forwarding + fail-closed after restaging
	mockC := testPropagatedHTTPMock("mock-c", map[string]string{"X-Tenant-Id": "A"}, "x-tenant-id", t0.Add(2*time.Millisecond))
	mm.SetMocksWithWindow([]*models.Mock{mockC}, nil, t0.Add(-time.Second), t0.Add(time.Second))
	mm.ServeExactTest("test-1", []*models.Mock{mockC})
	mm.SetOpenTestAbsentPropagated(map[string]string{"x-tenant-id": "A"})

	held, restaged := integrations.HoldToRound(mm, mm.MarkCallRound())
	if restaged() {
		t.Fatal("expected held store not to be restaged yet")
	}
	fnHeld := integrations.AbsentOKFor(held, mockC)
	if fnHeld == nil || !fnHeld("x-tenant-id", "A") {
		t.Fatal("HoldToRound failed to forward AbsentOK")
	}
	if !held.DeleteFilteredMock(*mockC) {
		t.Fatal("expected held.DeleteFilteredMock to succeed")
	}
	integrations.RecordServedAbsentExcused(held, mockC, []string{"x-tenant-id"})
	if got := mm.GetPersistentConsumed()["mock-c"].ExcusedAbsentHeaders; !slices.Equal(got, []string{"x-tenant-id"}) {
		t.Fatalf("HoldToRound failed to forward RecordServedAbsentExcused, got %v", got)
	}

	// Trigger a new staging epoch so heldScope detects restaging and fails closed.
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	if integrations.AbsentOKFor(held, mockC) != nil {
		t.Fatal("expected heldScope.AbsentOK to return nil after staging moved")
	}
	if !restaged() {
		t.Fatal("expected restaged() to report true after staging moved")
	}
}
