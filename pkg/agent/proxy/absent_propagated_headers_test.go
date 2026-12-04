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

// Non-exact mode pure-read check, served-only trail on GetConsumedMocks &
// GetPersistentConsumed (backing GET /mock/served), and window-close clearing.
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

// scopedFor (scopedMockDb) and HoldToRound (heldScope) forward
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

func TestMockManagerAbsentAgentHeaders_AllThreeRulesAndClearing(t *testing.T) {
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	mockProp := testPropagatedHTTPMock("mock-prop", map[string]string{"X-Tenant-Id": "t1"}, "x-tenant-id", t0)
	mockHop := testPropagatedHTTPMock("mock-hop", map[string]string{"X-Route-Chain": "edge-east"}, "", t0.Add(time.Millisecond))
	mockHop.Spec.Metadata[models.MetadataHopMintedHeaders] = "x-route-chain"
	mockUnmarked := testPropagatedHTTPMock("mock-unmarked", map[string]string{"X-Route-Chain": "edge-east", "X-Tenant-Id": "t1"}, "", t0.Add(2*time.Millisecond))
	mockNilMeta := &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    "mock-nil-meta",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://upstream/data", Header: map[string]string{"Elastic-Apm-Traceparent": "00-aaa-bbb-01", "x-sampled": "1"}},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "ok"},
		},
	}

	mm.SetOpenTestAbsentAgentHeaders(
		map[string]string{"X-Tenant-Id": "t1"},
		map[string]string{"X-Route-Chain": "edge-east"},
		[]string{"Elastic-Apm-Traceparent", "x-sampled"},
	)

	// Propagated headers: value match passes, mismatch fails, unmarked fails.
	fnProp := mm.AbsentOK(mockProp)
	if fnProp == nil || !fnProp("x-tenant-id", "t1") {
		t.Fatal("propagated: expected matching marked x-tenant-id to be excused")
	}
	if fnProp("x-tenant-id", "t2") {
		t.Fatal("propagated: expected mismatched x-tenant-id to be rejected")
	}
	fnUnmarked := mm.AbsentOK(mockUnmarked)
	if fnUnmarked == nil {
		t.Fatal("expected non-nil closure because minted agent keys are active")
	}
	if fnUnmarked("x-tenant-id", "t1") {
		t.Fatal("propagated: unmarked x-tenant-id must NOT be excused")
	}
	if fnUnmarked("x-route-chain", "edge-east") {
		t.Fatal("hop-minted: unmarked x-route-chain must NOT be excused")
	}

	// Hop-minted headers: marked x-route-chain matching value passes, mismatch fails.
	fnHop := mm.AbsentOK(mockHop)
	if fnHop == nil || !fnHop("x-route-chain", "edge-east") {
		t.Fatal("hop-minted: expected matching marked x-route-chain to be excused")
	}
	if fnHop("x-route-chain", "edge-west") {
		t.Fatal("hop-minted: expected mismatched x-route-chain to be rejected")
	}

	// Minted agent keys: key-only match works even when Spec.Metadata == nil.
	fnNil := mm.AbsentOK(mockNilMeta)
	if fnNil == nil {
		t.Fatal("minted keys: expected non-nil closure even when Spec.Metadata is nil")
	}
	if !fnNil("Elastic-Apm-Traceparent", "00-any-value-01") || !fnNil("x-sampled", "1") {
		t.Fatal("minted keys: expected Elastic-Apm-Traceparent and x-sampled to be excused")
	}
	if fnNil("x-unknown-header", "anything") {
		t.Fatal("minted keys: unlisted header must NOT be excused")
	}

	// Atomic replacement: installing a new snapshot replaces all three sets.
	mm.SetOpenTestAbsentAgentHeaders(nil, map[string]string{"x-route-chain": "edge-west"}, nil)
	if fn := mm.AbsentOK(mockProp); fn != nil {
		t.Fatal("expected old propagated set to be replaced")
	}
	if fn := mm.AbsentOK(mockNilMeta); fn != nil {
		t.Fatal("expected old minted agent keys to be replaced")
	}
	if fn := mm.AbsentOK(mockHop); fn == nil || !fn("x-route-chain", "edge-west") || fn("x-route-chain", "edge-east") {
		t.Fatal("expected new hop-minted value edge-west to replace edge-east")
	}

	// Clear on CloseActiveTestWindow.
	mm.CloseActiveTestWindow()
	if mm.AbsentOK(mockHop) != nil {
		t.Fatal("expected CloseActiveTestWindow to clear openTestAbsent")
	}

	// Clear on ResetForReplaySession.
	mm.SetOpenTestAbsentAgentHeaders(map[string]string{"x-tenant-id": "t1"}, map[string]string{"x-route-chain": "edge-east"}, []string{"x-sampled"})
	mm.ResetForReplaySession()
	if mm.AbsentOK(mockProp) != nil || mm.AbsentOK(mockHop) != nil || mm.AbsentOK(mockNilMeta) != nil {
		t.Fatal("expected ResetForReplaySession to clear all three sets")
	}

	// Clear on dropPreviousSetConsumes.
	mm.SetOpenTestAbsentAgentHeaders(map[string]string{"x-tenant-id": "t1"}, map[string]string{"x-route-chain": "edge-east"}, []string{"x-sampled"})
	mm.dropPreviousSetConsumes()
	if mm.AbsentOK(mockProp) != nil || mm.AbsentOK(mockHop) != nil || mm.AbsentOK(mockNilMeta) != nil {
		t.Fatal("expected dropPreviousSetConsumes to clear all three sets")
	}
}

func TestMockManagerAbsentAgentHeaders_ProtectedHeadersFailClosed(t *testing.T) {
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	protected := []string{
		"Authorization",
		"Proxy-Authorization",
		"Cookie",
		"Set-Cookie",
		"Host",
		"Content-Type",
		"Content-Length",
		"Content-Encoding",
		"Transfer-Encoding",
		"X-Amz-Date",
		"X-Amz-Security-Token",
		":authority",
		"Keploy-Test-Id",
		"grpc-status",
		"X-Api-Key",
		"X-Auth-Token",
		"X-Session-Token",
		"X-Client-Secret",
		"Idempotency-Key",
		"Www-Authenticate",
	}
	prop := map[string]string{"X-Tenant-Id": "t1"}
	hop := map[string]string{"X-Route-Chain": "edge-1"}
	minted := []string{"x-sampled"}
	metaKeys := "x-tenant-id,x-route-chain"
	for _, k := range protected {
		prop[k] = "secret-val"
		hop[k] = "secret-val"
		minted = append(minted, k)
		metaKeys += "," + k
	}

	mockAll := testPropagatedHTTPMock("mock-protected", map[string]string{"X-Tenant-Id": "t1"}, metaKeys, t0)
	mockAll.Spec.Metadata[models.MetadataHopMintedHeaders] = metaKeys

	// 1. Passing ONLY protected keys stores nil snapshot (fail-closed).
	onlyProtected := map[string]string{"Authorization": "Bearer x", "X-Amz-Date": "20261203T000000Z"}
	mm.SetOpenTestAbsentAgentHeaders(onlyProtected, onlyProtected, protected)
	if mm.AbsentOK(mockAll) != nil {
		t.Fatal("expected AbsentOK nil when only protected headers were installed")
	}

	// 2. Passing protected keys alongside valid keys excuses ONLY valid keys and refuses every protected key.
	mm.SetOpenTestAbsentAgentHeaders(prop, hop, minted)
	fn := mm.AbsentOK(mockAll)
	if fn == nil {
		t.Fatal("expected non-nil AbsentOK for valid non-protected keys")
	}
	if !fn("x-tenant-id", "t1") || !fn("x-route-chain", "edge-1") || !fn("x-sampled", "1") {
		t.Fatal("expected non-protected headers to remain excusable")
	}
	for _, k := range protected {
		if fn(k, "secret-val") {
			t.Fatalf("protected header %q MUST never be excused by AbsentOK", k)
		}
	}
}

// Directly drives the inner protect check inside MockManager.AbsentOK by
// seeding openTestAbsent without going through SetOpenTestAbsentAgentHeaders.
func TestMockManagerAbsentOK_InnerGuardDeniesProtectedHeaders(t *testing.T) {
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	protected := []string{
		"authorization",
		"x-api-key",
		"x-auth-token",
		"x-session-token",
		"x-client-secret",
		"idempotency-key",
		"www-authenticate",
	}
	prop := map[string]string{"x-tenant-id": "t1"}
	hop := map[string]string{"x-route-chain": "edge-1"}
	minted := map[string]struct{}{"x-sampled": {}}
	metaKeys := "x-tenant-id,x-route-chain"
	for _, k := range protected {
		prop[k] = "secret-val"
		hop[k] = "secret-val"
		minted[k] = struct{}{}
		metaKeys += "," + k
	}
	mm.openTestAbsent.Store(&openTestAbsentHeaders{
		propagated: prop,
		hopMinted:  hop,
		mintedKeys: minted,
	})

	mk := testPropagatedHTTPMock("mock-inner", map[string]string{"X-Tenant-Id": "t1"}, metaKeys, t0)
	mk.Spec.Metadata[models.MetadataHopMintedHeaders] = metaKeys
	fn := mm.AbsentOK(mk)
	if fn == nil {
		t.Fatal("expected non-nil AbsentOK closure")
	}
	if !fn("x-tenant-id", "t1") || !fn("x-route-chain", "edge-1") || !fn("x-sampled", "1") {
		t.Fatal("expected non-protected headers to remain excusable")
	}
	for _, k := range protected {
		if fn(k, "secret-val") {
			t.Fatalf("inner AbsentOK guard failed to refuse protected header %q", k)
		}
	}
}
