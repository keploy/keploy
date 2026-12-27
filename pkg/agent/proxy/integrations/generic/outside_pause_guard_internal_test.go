package generic

import (
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
)

func TestGeneric_OutsidePauseGuardHelpers(t *testing.T) {
	// R1-B3: zero-diff non-reorder must NOT emit ListOrderOnly.
	if diffs := classifyGenericOutsideWriteDiffs(dynamicMatchResult{}, false); len(diffs) != 0 {
		t.Fatalf("zero-diff non-reorder expected 0 diffs, got %+v", diffs)
	}
	// R1-B3: reorder emits ListOrderOnly.
	if diffs := classifyGenericOutsideWriteDiffs(dynamicMatchResult{usedArrayReorder: true}, false); len(diffs) != 1 || !diffs[0].ListOrderOnly {
		t.Fatalf("reorder expected ListOrderOnly, got %+v", diffs)
	}
	// R1-B3: mixed timestamp + non-date app-made diff preserves BOTH kinds.
	mixed := classifyGenericOutsideWriteDiffs(dynamicMatchResult{
		dynCount:                  2,
		sameTemplateDiffDateCount: 1,
		nonDateAppMadeStrHashes:   []uint64{12345},
	}, false)
	var hasTS, hasUUID bool
	for _, d := range mixed {
		if d.Verdict == dynamicval.VerdictAppMinted && d.Kind == dynamicval.KindTimestamp {
			hasTS = true
		}
		if d.Verdict == dynamicval.VerdictAppMinted && d.Kind == dynamicval.KindUUID {
			hasUUID = true
		}
	}
	if !hasTS || !hasUUID {
		t.Fatalf("mixed diff expected BOTH KindTimestamp and KindUUID, got %+v", mixed)
	}
	// Fix-along: locking SELECT ... WITH (UPDLOCK, READPAST) is NOT a DML write.
	if tdsSQLTextHasDMLWrite("SELECT id FROM jobs WITH (UPDLOCK, READPAST) WHERE status = 'queued'") {
		t.Fatalf("locking SELECT WITH (UPDLOCK, READPAST) must not classify as DML write")
	}
	if !tdsSQLTextHasDMLWrite("INSERT INTO jobs (id) VALUES ('abc')") {
		t.Fatalf("INSERT must classify as DML write")
	}
	// R1-B2: distinct JSON object shapes produce distinct non-empty shape keys.
	pA := prepareGenericPayload([]byte(`{"op":"create_order","orderId":"11111111-1111-4111-8111-111111111111"}`), true)
	pB := prepareGenericPayload([]byte(`{"auditId":"22222222-2222-4222-8222-222222222222","event":"boot"}`), true)
	kA := genericOutsidePauseShapeKey([][]byte{pA.raw}, pA)
	kB := genericOutsidePauseShapeKey([][]byte{pB.raw}, pB)
	if kA == "" || kB == "" || kA == kB {
		t.Fatalf("expected distinct non-empty JSON shape keys, got kA=%q kB=%q", kA, kB)
	}
	// Verify exported diff type stays compatible with shared guard.
	if !integrations.IsOutsideWriteDiffChanged(integrations.OutsideWriteDiff{
		Verdict: dynamicval.VerdictAppMinted,
		Kind:    dynamicval.KindUUID,
	}, false) {
		t.Fatalf("KindUUID diff must always count as changed")
	}
}
