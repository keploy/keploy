package replay

import (
	"context"
	"reflect"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// A worker-scope entry marked Optional (such as a curated background mock or an
// asynchronous Kafka consumer delivery/OffsetCommit) is still staged in
// p.worker and kept out of p.pool, but unansweredWorker and awaitWorkerScope
// must not require it or stall 600s waiting for it when unconsumed. Ordinary
// non-optional worker entries stay strictly required.
func TestOptionalWorkerEntryDoesNotStallAwaitWorkerScope(t *testing.T) {
	stored := []*models.Mock{
		{Name: "mock-74-optional", Kind: models.KAFKA},
		{Name: "mock-required-worker", Kind: models.HTTP},
	}
	p := newExactPlan(nil, []models.MockEntry{
		{Name: "mock-74-optional", Kind: string(models.KAFKA), Place: "post-kafka-event-by-id-2", Optional: true},
		{Name: "mock-required-worker", Kind: string(models.HTTP), Place: "post-kafka-event-by-id-2"},
	}, stored)
	p.bootSeen = true
	p.begin("post-kafka-event-by-id-2")

	// Both stay in worker (staged to agent) and out of pool.
	if !p.isWorker("mock-74-optional") || len(p.pool) != 0 {
		t.Fatalf("worker=%+v pool=%v; want optional mock in worker and pool empty", p.worker, p.pool)
	}

	// Only the non-optional entry is required when neither is consumed.
	if got := p.unansweredWorker(map[string]models.MockState{}, false); !reflect.DeepEqual(got, []string{"mock-required-worker"}) {
		t.Fatalf("unansweredWorker = %v; want [mock-required-worker]", got)
	}

	// Once the non-optional entry is consumed, awaitWorkerScope must return
	// immediately with 0 wake-ups (never stalling on the optional entry).
	wakes := 0
	prevWake := workerWake
	workerWake = func(context.Context) (func() <-chan time.Time, func()) {
		return func() <-chan time.Time {
			wakes++
			ch := make(chan time.Time, 1)
			ch <- time.Now()
			return ch
		}, func() {}
	}
	t.Cleanup(func() { workerWake = prevWake })

	prevLimit := workerStallLimit
	workerStallLimit = 5
	t.Cleanup(func() { workerStallLimit = prevLimit })

	r := &Replayer{
		logger:   zap.NewNop(),
		hookImpl: consumedReads{reads: make(chan []models.MockState, 1)},
	}
	consumed := map[string]models.MockState{"mock-required-worker": {Name: "mock-required-worker"}}
	missing, err := r.awaitWorkerScope(context.Background(), p, consumed, func(read []models.MockState) {
		for _, m := range read {
			consumed[m.Name] = m
		}
	})
	if err != nil || len(missing) != 0 || wakes != 0 {
		t.Fatalf("awaitWorkerScope = missing:%v err:%v wakes:%d; want nil, nil, 0", missing, err, wakes)
	}
}

// Even when an older mapping lacks Optional:true on a worker-scope consumer
// Fetch or OffsetCommit mock, newExactPlan marks non-trailing registered
// consumer-loop calls as optional so awaitWorkerScope never stalls 600s on
// them, while keeping Kafka Produce, trailing writes, and ordinary worker calls
// strictly required.
func TestConsumerLoopWorkerMockDoesNotStallAwaitWorkerScopeWhileProduceAndTrailsStayRequired(t *testing.T) {
	t.Cleanup(models.RegisterConsumerLoop(models.KAFKA, func(m *models.Mock) models.ConsumerLoopInfo {
		switch m.Spec.Metadata["op"] {
		case "fetch":
			return models.ConsumerLoopInfo{Role: models.ConsumerLoopPoll, ClientID: "c1"}
		case "commit":
			return models.ConsumerLoopInfo{Role: models.ConsumerLoopBookkeeping, ClientID: "c1"}
		case "produce":
			return models.ConsumerLoopInfo{Role: models.ConsumerLoopProduce, ClientID: "p1"}
		default:
			return models.ConsumerLoopInfo{}
		}
	}))

	mk := func(name string, kind models.Kind, op string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: kind,
			Spec: models.MockSpec{Metadata: map[string]string{"type": "mocks", "op": op}},
		}
	}

	stored := []*models.Mock{
		mk("w-fetch", models.KAFKA, "fetch"),
		mk("w-commit", models.KAFKA, "commit"),
		mk("w-commit-trail", models.KAFKA, "commit"),
		mk("w-produce", models.KAFKA, "produce"),
		mk("w-http", models.HTTP, ""),
	}
	p := newExactPlan(nil, []models.MockEntry{
		{Name: "w-fetch", Kind: string(models.KAFKA), Place: "post-2"},
		{Name: "w-commit", Kind: string(models.KAFKA), Place: "post-2"},
		{Name: "w-commit-trail", Kind: string(models.KAFKA), Place: "post-2", Trails: "post-2"},
		{Name: "w-produce", Kind: string(models.KAFKA), Place: "post-2"},
		{Name: "w-http", Kind: string(models.HTTP), Place: "post-2"},
	}, stored)
	p.bootSeen = true
	p.begin("post-2")

	// All 5 stay in worker and out of pool.
	if len(p.worker) != 5 || len(p.pool) != 0 {
		t.Fatalf("worker=%d pool=%v; want 5 in worker and empty pool", len(p.worker), p.pool)
	}

	// Only non-trailing consumer-loop calls (w-fetch, w-commit) are excused;
	// trailing writes, Kafka Produce, and ordinary HTTP worker calls remain required.
	got := p.unansweredWorker(map[string]models.MockState{}, false)
	want := []string{"w-commit-trail", "w-produce", "w-http"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unansweredWorker = %v; want %v", got, want)
	}
}
