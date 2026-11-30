package app

import (
	"context"
	"testing"
	"time"
)

// When the app's container exits on its own while keploy's agent is live,
// the halt's end runs the run's BeforeComposeStop first and stops the
// project (the agent with it) only once it has returned: the run reads what
// the agent captured from the live agent. Stopped first, every read of the
// run's end met "connection refused".
func TestTheHaltsEndHoldsTheStopForBeforeComposeStop(t *testing.T) {
	started := time.Now().Add(-time.Minute)
	d := newAbortDocker(started)
	d.containers["app-id"].state = exitedAt(0, started)
	a := newAbortApp(d, "docker compose up", nil)
	a.composeApp.halted.Store(&composeHalt{exitCode: 0, startedAt: started.UnixNano()})

	entered, release := make(chan struct{}), make(chan struct{})
	calls := 0
	a.SetBeforeComposeStop(func(context.Context) {
		calls++
		close(entered)
		<-release
	})
	halt := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.composeHaltEnd(context.Background(), halt, func() {})()
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("BeforeComposeStop was not called")
	}
	time.Sleep(50 * time.Millisecond) // a stop that does not wait would land now
	d.mu.Lock()
	stopsWhileHeld := append([]string(nil), d.stops...)
	d.mu.Unlock()
	select {
	case <-halt:
		t.Fatal("the halt was said before BeforeComposeStop returned")
	default:
	}
	if len(stopsWhileHeld) != 0 {
		t.Fatalf("the project was stopped (%v) while BeforeComposeStop ran", stopsWhileHeld)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the halt's end did not return once BeforeComposeStop had")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	agentStopped := false
	for _, id := range d.stops {
		agentStopped = agentStopped || id == "agent-id"
	}
	if calls != 1 || !agentStopped {
		t.Fatalf("calls %d, stops %v: want one call, then the project, agent included, stopped", calls, d.stops)
	}
}

// An agent that went down with the app (its halt names the agent) has
// nothing left to read: BeforeComposeStop is not called, and the stop is not
// held; nor with no hook set.
func TestTheHaltsEndSkipsBeforeComposeStopWhenTheAgentWentWithTheApp(t *testing.T) {
	for _, withHook := range []bool{true, false} {
		started := time.Now().Add(-time.Minute)
		d := newAbortDocker(started)
		a := newAbortApp(d, "docker compose up", nil)
		a.composeApp.halted.Store(&composeHalt{exitCode: 137, agent: haltAgent, startedAt: started.UnixNano()})
		called := false
		if withHook {
			a.SetBeforeComposeStop(func(context.Context) { called = true })
		}
		a.composeHaltEnd(context.Background(), make(chan struct{}), func() {})()
		if called {
			t.Fatal("BeforeComposeStop ran for an agent that went down with the app")
		}
		d.mu.Lock()
		n := len(d.stops)
		d.mu.Unlock()
		if n == 0 {
			t.Fatalf("hook=%v: the project was not stopped", withHook)
		}
	}
}
