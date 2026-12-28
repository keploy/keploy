package replay

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type orderedMocksStoredInstr struct {
	rearmInstr
	evMu     sync.Mutex
	events   []string
	storeErr error
}

func (o *orderedMocksStoredInstr) StoreMocks(ctx context.Context, filtered, unfiltered []*models.Mock) error {
	if o.storeErr != nil {
		return o.storeErr
	}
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
// MakeAgentReadyForDockerCompose unblocks app startup during replacement-agent
// re-registration, and is NOT invoked when StoreMocks fails.
func TestAfterMocksStoredRunsBeforeMakeAgentReady(t *testing.T) {
	t.Run("success notifies strictly before MakeAgentReady", func(t *testing.T) {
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
	})

	t.Run("StoreMocks error does not invoke AfterMocksStored", func(t *testing.T) {
		instr := &orderedMocksStoredInstr{
			rearmInstr: rearmInstr{storeTakesEffect: true},
			storeErr:   errors.New("agent store failed"),
		}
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
		if err == nil {
			t.Fatal("expected error when StoreMocks fails")
		}
		if len(instr.events) != 0 {
			t.Fatalf("expected no AfterMocksStored/MakeAgentReady events on StoreMocks failure, got %v", instr.events)
		}
	})
}

type runTestSetOrderInstr struct {
	*composeInstr
	evMu     sync.Mutex
	events   []string
	storeErr error
}

func (i *runTestSetOrderInstr) StoreMocks(ctx context.Context, filtered, unfiltered []*models.Mock) error {
	if i.storeErr != nil {
		return i.storeErr
	}
	if err := i.composeInstr.StoreMocks(ctx, filtered, unfiltered); err != nil {
		return err
	}
	i.evMu.Lock()
	i.events = append(i.events, "StoreMocks")
	i.evMu.Unlock()
	return nil
}

func (i *runTestSetOrderInstr) MakeAgentReadyForDockerCompose(ctx context.Context) error {
	i.evMu.Lock()
	i.events = append(i.events, "MakeAgentReady")
	i.evMu.Unlock()
	return i.composeInstr.MakeAgentReadyForDockerCompose(ctx)
}

type runTestSetOrderHooks struct {
	TestHooks
	instr *runTestSetOrderInstr
}

func (h *runTestSetOrderHooks) AfterMocksStored(_ context.Context, testSetID string) {
	h.instr.evMu.Lock()
	h.instr.events = append(h.instr.events, "AfterMocksStored:"+testSetID)
	h.instr.evMu.Unlock()
}

// TestRunTestSetInitialLoadCallsAfterMocksStoredBeforeMakeAgentReady exercises
// the primary RunTestSet initial-load StoreMocks path (replay.go:loadMocksForAgent)
// and verifies both the strict StoreMocks -> AfterMocksStored -> MakeAgentReady
// ordering and that StoreMocks errors skip AfterMocksStored.
func TestRunTestSetInitialLoadCallsAfterMocksStoredBeforeMakeAgentReady(t *testing.T) {
	t.Run("initial load notifies strictly before MakeAgentReady", func(t *testing.T) {
		base := &composeInstr{}
		h := composeHarness(t, base)
		instr := &runTestSetOrderInstr{composeInstr: base}
		h.replayer.instrumentation = instr
		h.replayer.hookImpl = &runTestSetOrderHooks{TestHooks: h.replayer.hookImpl, instr: instr}

		if status := h.runServing(t); status != models.TestSetStatusPassed {
			t.Fatalf("status = %s, want PASSED", status)
		}
		want := []string{"StoreMocks", "AfterMocksStored:test-set-0", "MakeAgentReady"}
		if !slices.Equal(instr.events, want) {
			t.Fatalf("initial-load event order = %v, want %v", instr.events, want)
		}
	})

	t.Run("initial load StoreMocks error skips AfterMocksStored", func(t *testing.T) {
		base := &composeInstr{}
		h := composeHarness(t, base)
		instr := &runTestSetOrderInstr{composeInstr: base, storeErr: errors.New("boom")}
		h.replayer.instrumentation = instr
		h.replayer.hookImpl = &runTestSetOrderHooks{TestHooks: h.replayer.hookImpl, instr: instr}

		ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
		defer cancel()
		status, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", true)
		if err == nil {
			t.Fatal("expected error when StoreMocks fails")
		}
		if status != models.TestSetStatusFailed {
			t.Fatalf("status = %s, want FAILED", status)
		}
		if len(instr.events) != 0 {
			t.Fatalf("expected no AfterMocksStored/MakeAgentReady on StoreMocks error, got %v", instr.events)
		}
	})
}
