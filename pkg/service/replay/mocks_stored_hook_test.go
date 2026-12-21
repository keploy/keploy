package replay

import (
	"context"
	"slices"
	"sync"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type orderedMocksStoredInstr struct {
	rearmInstr
	evMu   sync.Mutex
	events []string
}

func (o *orderedMocksStoredInstr) StoreMocks(ctx context.Context, filtered, unfiltered []*models.Mock) error {
	if err := o.rearmInstr.StoreMocks(ctx, filtered, unfiltered); err != nil {
		return err
	}
	o.evMu.Lock()
	o.events = append(o.events, "StoreMocks")
	o.evMu.Unlock()
	return nil
}

func (o *orderedMocksStoredInstr) MakeAgentReadyForDockerCompose(ctx context.Context) error {
	o.evMu.Lock()
	o.events = append(o.events, "MakeAgentReady")
	o.evMu.Unlock()
	return o.rearmInstr.MakeAgentReadyForDockerCompose(ctx)
}

type orderedMocksStoredHooks struct {
	rearmHooks
	instr *orderedMocksStoredInstr
}

func (h *orderedMocksStoredHooks) AfterMocksStored(_ context.Context, testSetID string) {
	h.instr.evMu.Lock()
	h.instr.events = append(h.instr.events, "AfterMocksStored:"+testSetID)
	h.instr.evMu.Unlock()
}

// TestAfterMocksStoredRunsBeforeMakeAgentReady verifies that MocksStoredHook is
// invoked immediately after StoreMocks succeeds and strictly BEFORE
// MakeAgentReadyForDockerCompose unblocks app startup.
func TestAfterMocksStoredRunsBeforeMakeAgentReady(t *testing.T) {
	instr := &orderedMocksStoredInstr{rearmInstr: rearmInstr{storeTakesEffect: true}}
	hooks := &orderedMocksStoredHooks{instr: instr}
	r := &Replayer{
		logger:          zap.NewNop(),
		config:          &config.Config{},
		instrument:      true,
		instrumentation: instr,
		hookImpl:        hooks,
	}
	filtered, unfiltered, consumed, cases := rearmSessionArgs()
	err := r.ensureAgentHoldsStoredMocks(
		context.Background(), "run-1", "test-set-1",
		models.OutgoingOptions{}, filtered, unfiltered, consumed, false, cases,
	)
	if err != nil {
		t.Fatalf("ensureAgentHoldsStoredMocks: %v", err)
	}
	want := []string{"StoreMocks", "AfterMocksStored:test-set-1", "MakeAgentReady"}
	if !slices.Equal(instr.events, want) {
		t.Fatalf("event order = %v, want %v", instr.events, want)
	}
}
