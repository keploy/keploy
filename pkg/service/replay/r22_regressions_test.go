package replay

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

func TestNewExactPlan_OpenAtStopWorkerIsOptional(t *testing.T) {
	mAns := &models.Mock{Name: "mock-1", Kind: models.HTTP}
	mOpen := &models.Mock{
		Name: "mock-4",
		Kind: models.HTTP,
		Spec: models.MockSpec{Fault: &models.Fault{Kind: models.FaultTimeout, OpenAtStop: true}},
	}
	worker := []models.MockEntry{
		{Name: "mock-1", Kind: string(models.HTTP)},
		{Name: "mock-4", Kind: string(models.HTTP)},
	}
	plan := newExactPlanWithExcluded(
		map[string][]models.MockEntry{},
		worker,
		nil,
		nil,
		nil,
		[]*models.Mock{mAns, mOpen},
	)
	if !plan.optional["mock-4"] {
		t.Fatalf("OpenAtStop worker mock-4 was not marked optional in exactPlan")
	}
	if plan.optional["mock-1"] {
		t.Fatalf("answered worker mock-1 must NOT be marked optional")
	}
}

func TestKeptInsideAndFailureStore_SnapshotRestore(t *testing.T) {
	tfs := NewTestFailureStore()
	tfs.AddFailure("ts-0", "test-1", []string{"m1"}, nil)
	snap := tfs.snapshot()
	tfs.AddFailure("ts-1", "test-2", []string{"m2"}, nil)
	tfs.restore(snap)
	if got := tfs.GetFailures(); len(got) != 1 || got[0].TestSetID != "ts-0" {
		t.Fatalf("TestFailureStore.restore leaked migration failure: got %+v", got)
	}

	var k keptInside
	k.add([]models.UnmatchedCall{{Protocol: "HTTP", Destination: "a:80", ActualSummary: "GET /a"}})
	ksnap := k.save()
	k.add([]models.UnmatchedCall{{Protocol: "HTTP", Destination: "b:80", ActualSummary: "GET /b"}})
	k.addOutsideTest([]models.UnmatchedCall{{Protocol: "HTTP", Destination: "c:80", ActualSummary: "POST /c"}})
	k.restore(ksnap)
	dests, inTest, outTest := k.snapshot()
	if len(dests) != 1 || dests[0].destination != "a:80" || inTest != 1 || outTest != 0 {
		t.Fatalf("keptInside.restore leaked migration misses: dests=%+v in=%d out=%d", dests, inTest, outTest)
	}
}
