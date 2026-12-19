package agent

import (
	"context"
	"errors"
	"slices"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/starts"
	"go.keploy.io/server/v3/pkg/models"
)

// Under proven mode (now the sole default), a test that begins with a worker pid (an in-process
// caller's: the wire refuses one) is served exactly its own mocks, as one
// without a pid is: every connection reads the manager's exact view, the ones
// the app opened at boot or between two tests included, so it is not refused
// and no per-worker view is made. Its end serves the pool between tests.
func TestAPidBeginUnderTheSwitchIsServedExactly(t *testing.T) {
	starts.Default.Reset()
	t.Cleanup(starts.Default.Reset)
	useHooks(t, &clockHooks{})
	a := newClockAgent(t)
	pool := &workerPool{}
	a.Proxy = pool
	loadMocks(a, "mock-a")
	ctx := context.Background()
	if err := a.SetScopeTable(ctx, map[string][]string{"TestA": {"mock-a"}, "TestC": {}}); err != nil {
		t.Fatal(err)
	}
	for _, test := range []string{"TestA", "TestC"} {
		if err := a.BeginScope(ctx, test, 4242); err != nil {
			t.Fatalf("%s began with a pid under the switch: %v, want it served exactly", test, err)
		}
		if err := a.EndScope(ctx, test, 4242); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"test TestA", "pool", "test TestC", "pool"}; !slices.Equal(pool.served(), want) {
		t.Fatalf("exact serving put in %v, want %v", pool.served(), want)
	}
	if len(pool.narrowed) != 0 || len(pool.cleared) != 0 {
		t.Fatalf("worker views narrowed %v, cleared %v; want none under exact serving", pool.narrowed, pool.cleared)
	}
	for _, test := range []string{"TestA", "TestC"} {
		if got := outcomesOf(t, a, test); slices.Contains(got, models.ScopeOutcomeFailed) {
			t.Fatalf("%s's outcomes %v, want it not failed", test, got)
		}
	}
}

// beginRefusalsOf is why keploy refused each begin of name, in order
// (models.ScopeWindow.BeginRefused).
func beginRefusalsOf(t *testing.T, a *Agent, name string) []string {
	t.Helper()
	ws, err := a.GetScopeWindows(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, w := range ws {
		if w.Name == name && w.BeginRefused != "" {
			out = append(out, w.BeginRefused)
		}
	}
	return out
}

// Every begin keploy refuses says why on its window, so the replay fails on
// it whatever the harness does next: the clock that cannot move, and a
// narrowing that fails after the clock moved, as the pid begin without marks
// does (TestAPidBeginWithoutMarksIsRefusedAndFailsTheTest).
func TestEveryBeginKeployRefusesSaysWhyOnItsWindow(t *testing.T) {
	t.Run("the clock cannot move", func(t *testing.T) {
		useHooks(t, &clockHooks{err: errors.New("disk full")})
		a := newClockAgent(t)
		err := a.BeginScope(context.Background(), "TestA", 0)
		if err == nil {
			t.Fatal("a begin whose clock could not move began")
		}
		if got := beginRefusalsOf(t, a, "TestA"); !slices.Equal(got, []string{err.Error()}) {
			t.Fatalf("its window says %q, want %q", got, err.Error())
		}
	})
	t.Run("the narrowing fails", func(t *testing.T) {
		useHooks(t, &clockHooks{})
		a := newClockAgent(t)
		a.clientMocks.Delete(uint64(0))
		ctx := context.Background()
		if err := a.SetScopeTable(ctx, map[string][]string{"TestA": {"mock-1"}}); err != nil {
			t.Fatal(err)
		}
		err := a.BeginScope(ctx, "TestA", 0)
		if err == nil {
			t.Fatal("a begin whose narrowing failed began")
		}
		if got := beginRefusalsOf(t, a, "TestA"); !slices.Equal(got, []string{err.Error()}) {
			t.Fatalf("its window says %q, want %q", got, err.Error())
		}
	})
}
