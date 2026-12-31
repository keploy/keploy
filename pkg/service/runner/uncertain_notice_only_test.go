package integration

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

type stubRunnerInst struct {
	Instrumentation
}

func TestRunnerIgnoresNoticeOnlyCarriers(t *testing.T) {
	setup := &testSetSetup{
		totalConsumed: map[string]models.MockState{
			"mock-1": {Name: "mock-1", Usage: models.Deleted},
		},
	}
	setup.mergeConsumed([]models.MockState{
		{Name: "mock-1", Usage: models.Updated, NoticeOnly: true},
		{Name: "", Usage: models.Updated, NoticeOnly: true},
	})
	if len(setup.totalConsumed) != 1 || setup.totalConsumed["mock-1"].Usage != models.Deleted {
		t.Fatalf("mergeConsumed must ignore NoticeOnly carriers: got %+v", setup.totalConsumed)
	}

	r := &Runner{instrumentation: stubRunnerInst{}}
	mm := r.checkMockMismatches(
		setup,
		[]MockRef{{Name: "mock-1", Kind: string(models.HTTP)}},
		[]models.MockState{
			{Name: "mock-1", Kind: models.HTTP, Usage: models.Deleted},
			{Name: "", Usage: models.Updated, NoticeOnly: true},
			{Name: "mock-other", Usage: models.Updated, NoticeOnly: true},
		},
	)
	if mm == nil || len(mm.ConsumedMocks) != 1 || mm.ConsumedMocks[0].Name != "mock-1" {
		t.Fatalf("checkMockMismatches must ignore NoticeOnly carriers, got %+v", mm)
	}
}
