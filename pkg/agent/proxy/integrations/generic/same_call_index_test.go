package generic

import (
	"encoding/base64"
	"fmt"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

// TestStagedSnapshot_SameCallIndexParityWithLinear verifies that the lazily
// built O(1) same-call index on genericStagedSnapshot returns the exact same
// next unused recording as the linear scan across raw and normalized calls,
// including gone and refused skips.
func TestStagedSnapshot_SameCallIndexParityWithLinear(t *testing.T) {
	mkMock := func(name string, raw []byte, resp string) *models.Mock {
		return &models.Mock{
			Kind: models.GENERIC,
			Name: name,
			Spec: models.MockSpec{
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(raw)}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: resp}},
				}},
			},
		}
	}
	var ownAll []*models.Mock
	for i := 0; i < 40; i++ {
		ownAll = append(ownAll, mkMock(fmt.Sprintf("filler-%d", i), []byte(fmt.Sprintf("GET /k/%d", i)), "ok"))
	}
	ansRaw := []byte("GET /shared/item")
	answered := mkMock("shared-0", ansRaw, "v0")
	next1 := mkMock("shared-1", ansRaw, "v1")
	next2 := mkMock("shared-2", ansRaw, "v2")
	ownAll = append(ownAll, answered, next1, next2)

	snap := &genericStagedSnapshot{
		ownAll:   ownAll,
		mockSlot: make(map[*models.Mock]int, len(ownAll)),
		gone:     make([]bool, len(ownAll)),
	}
	for i, m := range ownAll {
		snap.mockSlot[m] = i
	}
	snap.markGone(answered)

	skipFn := func(m *models.Mock) bool { return snap.isGone(m) }
	want := findNextUnusedSameRecordedCall(answered, snap.ownAll, skipFn)
	got := snap.findNextUnusedSameRecordedCall(answered, 0, nil)
	if got != want || got != next1 {
		t.Fatalf("first lookup mismatch: got=%v want=%v (expected shared-1)", got, want)
	}

	refused := map[any]struct{}{genericRefusedKey(next1): {}}
	want2 := findNextUnusedSameRecordedCall(answered, snap.ownAll, func(m *models.Mock) bool {
		return snap.isGone(m) || isRefusedMock(refused, m)
	})
	got2 := snap.findNextUnusedSameRecordedCall(answered, 0, refused)
	if got2 != want2 || got2 != next2 {
		t.Fatalf("after-refused lookup mismatch: got=%v want=%v (expected shared-2)", got2, want2)
	}

	snap.markGone(next1)
	snap.markGone(next2)
	if got3 := snap.findNextUnusedSameRecordedCall(answered, 0, nil); got3 != nil {
		t.Fatalf("expected nil once all same-call siblings gone, got %v", got3.Name)
	}
}
