package proxy

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestPrebuiltOriginIndex_HeldScopeScopedMockDbAndReset verifies that:
//  1. MockManager installs SetPrebuiltOriginIndex atomically under swapMu on staging.
//  2. heldScope forwards PrebuiltOriginIndex while pinned to the current staging,
//     and fails closed (PrebuiltOriginIndexIncomplete) once staging moves.
//  3. scopedMockDb forwards PrebuiltOriginIndex from its underlying store.
//  4. ResetForReplaySession clears both pending and staged prebuilt sources.
func TestPrebuiltOriginIndex_HeldScopeScopedMockDbAndReset(t *testing.T) {
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	tokA := "heldscope-setA-token-11223344"
	tokB := "heldscope-setB-token-55667788"

	buildSnap := func(name, tok string) *integrations.OriginIndexSnapshot {
		b := integrations.NewOriginIndexBuilder()
		b.AddMock(&models.Mock{
			Version: models.GetVersion(), Name: name, Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: base,
				ResTimestampMock: base.Add(time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://svc/x"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"tok":"` + tok + `"}`},
			},
		}, "")
		return b.Freeze()
	}

	snapA := buildSnap("mA", tokA)
	snapB := buildSnap("mB", tokB)

	mm := NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()

	// Stage Set A with prebuilt origin index.
	mm.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
		return snapA, integrations.PrebuiltOriginIndexReady
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, nil)

	// scopedMockDb forwards Set A's prebuilt index cleanly.
	scoped := &scopedMockDb{MockMemDb: mm}
	if gotSnap, state := scoped.PrebuiltOriginIndex(); state != integrations.PrebuiltOriginIndexReady || gotSnap != snapA {
		t.Fatalf("scopedMockDb.PrebuiltOriginIndex = (%v, %v), want (snapA, Ready)", gotSnap, state)
	}
	optsScoped := integrations.DynamicValOptions(scoped, base.Add(time.Minute))
	if optsScoped.IndexIncomplete || !optsScoped.IsKnownValue(tokA) {
		t.Fatalf("scopedMockDb DynamicValOptions missed tokA (incomplete=%v)", optsScoped.IndexIncomplete)
	}

	// Capture a heldScope pinned to Set A's staging epoch.
	held := &heldScope{
		roundScope: roundScope{
			MockManager: mm,
			g:           roundGuard{at: integrations.RoundAt{Epoch: mm.stagingEpoch.Load()}},
		},
	}
	if gotSnap, state := held.PrebuiltOriginIndex(); state != integrations.PrebuiltOriginIndexReady || gotSnap != snapA {
		t.Fatalf("heldScope while current = (%v, %v), want (snapA, Ready)", gotSnap, state)
	}

	// Advance to Set B via ResetForReplaySession + new staging.
	mm.ResetForReplaySession()
	if _, state := mm.PrebuiltOriginIndex(); state != integrations.PrebuiltOriginIndexAbsent {
		t.Fatalf("after ResetForReplaySession expected Absent, got %v", state)
	}

	mm.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
		return snapB, integrations.PrebuiltOriginIndexReady
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, nil)

	// Old heldScope from Set A MUST fail closed (PrebuiltOriginIndexIncomplete),
	// never returning Set B's snapshot.
	if gotSnap, state := held.PrebuiltOriginIndex(); state != integrations.PrebuiltOriginIndexIncomplete || gotSnap != nil {
		t.Fatalf("moved heldScope.PrebuiltOriginIndex = (%v, %v), want (nil, Incomplete)", gotSnap, state)
	}
	optsHeld := integrations.DynamicValOptions(held, base.Add(time.Minute))
	if !optsHeld.IndexIncomplete {
		t.Fatal("moved heldScope DynamicValOptions must report IndexIncomplete=true")
	}

	// Live MockManager serves ONLY Set B.
	optsB := integrations.DynamicValOptions(mm, base.Add(time.Minute))
	if optsB.IndexIncomplete || !optsB.IsKnownValue(tokB) || optsB.IsKnownValue(tokA) {
		t.Fatalf("Set B DynamicValOptions mismatch: incomplete=%v tokB=%v tokA=%v", optsB.IndexIncomplete, optsB.IsKnownValue(tokB), optsB.IsKnownValue(tokA))
	}
}
