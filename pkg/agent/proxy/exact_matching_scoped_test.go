package proxy

import (
	"os"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestSetExactMatchingPreservesWorkerScopingAndRefuseWorker verifies that
// arming exact matching via SetExactMatching (used by keploy mock replay)
// reports ExactMatchingArmed() == true while keeping ExactServing() == false
// (no exact view), so Proxy.scopedFor and scopedMockDb still enforce per-worker
// isolation (SetWorkerScope) and refused-worker blocking (RefuseWorker),
// OutsideTestView stays false, and Proxy.SetExactMatching propagates across
// both existing and late-joining worker instance managers via Proxy.stage.
func TestSetExactMatchingPreservesWorkerScopingAndRefuseWorker(t *testing.T) {
	a := exactMock("a", 0, models.LifetimePerTest)
	b := exactMock("b", time.Second, models.LifetimePerTest)
	mm := stagedManager(t, []*models.Mock{a, b}, nil)
	mm.SetFilteredMocks([]*models.Mock{a, b})
	if prev := mm.SetExactMatching(true); prev {
		t.Fatal("initial SetExactMatching(true) should report prev == false")
	}

	if mm.ExactServing() {
		t.Fatal("SetExactMatching(true) without an exact view must keep ExactServing() == false")
	}
	if !mm.ExactMatchingArmed() || !integrations.ExactMatching(mm) {
		t.Fatal("SetExactMatching(true) must report ExactMatchingArmed() == true and integrations.ExactMatching(mm) == true")
	}
	if integrations.OutsideTestView(mm) {
		t.Fatal("SetExactMatching(true) without an exact view must report OutsideTestView == false")
	}

	p := &Proxy{logger: zap.NewNop()}
	p.setMockManager(mm)
	if _, err := p.ServeInstance(1); err != nil {
		t.Fatalf("ServeInstance(1): %v", err)
	}
	t.Cleanup(func() { _ = p.StopServingInstance(1) })
	existingWorker := p.instanceManager(1)
	if existingWorker == nil {
		t.Fatal("instanceManager(1) is nil")
	}
	if prev := p.SetExactMatching(true); !prev {
		t.Fatal("Proxy.SetExactMatching(true) should return prev == true")
	}
	if !existingWorker.ExactMatchingArmed() || existingWorker.ExactServing() {
		t.Fatal("Proxy.SetExactMatching(true) must propagate ExactMatchingArmed to existing worker instance managers without arming ExactServing")
	}

	// Late-joining worker spawned after SetExactMatching(true) inherits it via staged replay.
	if _, err := p.ServeInstance(2); err != nil {
		t.Fatalf("ServeInstance(2): %v", err)
	}
	t.Cleanup(func() { _ = p.StopServingInstance(2) })
	lateWorker := p.instanceManager(2)
	if lateWorker == nil || !lateWorker.ExactMatchingArmed() || lateWorker.ExactServing() {
		t.Fatal("ServeInstance after SetExactMatching(true) must replay ExactMatchingArmed=true without ExactServing")
	}

	p.SetMappedUniverse([]string{"a", "b"})
	self := uint32(os.Getpid())
	p.SetWorkerScope(self, []string{"a"})

	view := p.scopedFor(self, mm)
	if view == integrations.MockMemDb(mm) {
		t.Fatal("scopedFor must still wrap worker connections when only SetExactMatching is armed")
	}
	if integrations.ExactServing(view) {
		t.Fatal("scoped worker view must keep ExactServing() == false when no exact view is armed")
	}
	if !integrations.ExactMatching(view) {
		t.Fatal("scoped worker view must forward ExactMatching() == true")
	}
	if sc, ok := view.(*scopedMockDb); !ok || sc.passThrough() {
		t.Fatal("scopedMockDb.passThrough() must remain false when no exact view is armed")
	}
	pt, err := view.GetPerTestMocksInWindow()
	if err != nil {
		t.Fatalf("GetPerTestMocksInWindow: %v", err)
	}
	equalNames(t, "worker-scoped mocks under SetExactMatching", pt, "a")

	// RefuseWorker must still block a refused worker under SetExactMatching.
	p.ClearWorkerScope(self)
	p.RefuseWorker(self, "missing marks")
	refused := p.scopedFor(self, mm)
	if refused == integrations.MockMemDb(mm) {
		t.Fatal("scopedFor must still enforce RefuseWorker under SetExactMatching")
	}
	ptRefused, _ := refused.GetPerTestMocksInWindow()
	if len(ptRefused) != 0 {
		t.Fatalf("refused worker saw %v; want empty", exactNames(ptRefused))
	}

	// Clearing via Proxy.SetExactMatching(false) disarms existing and late-joining workers.
	if prev := p.SetExactMatching(false); !prev {
		t.Fatal("Proxy.SetExactMatching(false) should return prev == true")
	}
	if mm.ExactMatchingArmed() || existingWorker.ExactMatchingArmed() || lateWorker.ExactMatchingArmed() {
		t.Fatal("Proxy.SetExactMatching(false) must disarm run and existing worker managers")
	}
	if _, err := p.ServeInstance(3); err != nil {
		t.Fatalf("ServeInstance(3): %v", err)
	}
	t.Cleanup(func() { _ = p.StopServingInstance(3) })
	if w3 := p.instanceManager(3); w3 == nil || w3.ExactMatchingArmed() {
		t.Fatal("ServeInstance after SetExactMatching(false) must replay ExactMatchingArmed=false")
	}
}
