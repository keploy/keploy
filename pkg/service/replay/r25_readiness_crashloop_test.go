package replay

import (
	"context"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestR25_ReadinessCrashLoopFastFailsInsteadOfWaiting10Minutes verifies that
// when an application restarts repeatedly (>= 3 times) without ever listening
// on any port (such as a compose service with restart: unless-stopped failing
// on boot in the post-record learn round), proven readiness aborts quickly
// instead of waiting the full 10-minute stall ceiling (6000 wake-ups).
func TestR25_ReadinessCrashLoopFastFailsInsteadOfWaiting10Minutes(t *testing.T) {
	wake := manualWake(t)
	// Keep the normal stall limit large (600 wake-ups = 60s) to prove the
	// crash-loop fast-fail exits well before readyStallLimit.
	stallLimit(t, 600)
	looped := models.AppReadiness{
		Progress:    models.ReadyProgress{Forks: 1, Execs: 2, Restarts: 4},
		LastRestart: "/listmonk/listmonk",
	}
	res := startWait(provenReadiness{
		logger: zap.NewNop(),
		cfg:    testCfg(),
		agent:  &fakeAgent{answers: []models.AppReadiness{looped}, moving: true},
		host:   "localhost",
		port:   "9000",
		listen: 9000,
	})
	// Must abort within 200 wake-ups (crash-loop limit 150) — NOT wait 600.
	r := wakeUntil(t, wake, res, 200)
	if r.ready {
		t.Fatalf("crash-looping app reported ready: %+v", r)
	}
	if !strings.Contains(r.why, "it restarted 4 time(s) without listening") || !strings.Contains(r.why, "/listmonk/listmonk") {
		t.Fatalf("crash-loop stall reason = %q, want restarts and LastRestart named", r.why)
	}
}

// TestR25_ReadinessFallsBackPastLoopbackOnlyDockerPort verifies that when the
// first published test port in a Docker test set (e.g. 8097 in
// unpublished-port) listens only on loopback (127.0.0.1) inside the container
// while a later test in the set targets a reachable port (0.0.0.0:8095),
// readiness succeeds as soon as the reachable port listens instead of waiting
// 10 minutes on the permanently unreachable loopback-only port.
func TestR25_ReadinessFallsBackPastLoopbackOnlyDockerPort(t *testing.T) {
	enableProvenReadinessForTest(t)
	wake := manualWake(t)
	stallLimit(t, 10)
	tcs := []*models.TestCase{
		{Name: "test-1", Kind: models.HTTP, HTTPReq: models.HTTPReq{Method: "POST", URL: "http://127.0.0.1:8097/echo"}},
		{Name: "test-2", Kind: models.HTTP, HTTPReq: models.HTTPReq{Method: "POST", URL: "http://127.0.0.1:8095/relay"}},
	}
	cfg := testCfg()
	cfg.CommandType = "docker-run"
	a := &fakeAgent{answers: []models.AppReadiness{
		// Tick 1: only loopback 8097 is listening; public 8095 not yet up -> must keep waiting.
		{Listens: []models.AppListen{{Port: 8097, Addr: "127.0.0.1", Here: true, Live: true, Seq: 1}}},
		// Tick 2: public 0.0.0.0:8095 comes up -> must become ready immediately.
		{Listens: []models.AppListen{
			{Port: 8097, Addr: "127.0.0.1", Here: true, Live: true, Seq: 1},
			{Port: 8095, Addr: "0.0.0.0", Here: true, Live: true, Seq: 2},
		}},
	}}
	r := &Replayer{
		logger:          zap.NewNop(),
		config:          cfg,
		readyTally:      new(readTally),
		instrumentation: readyInstr{fakeAgent: a},
	}
	out := tallied(make(chan waitResult, 1), r.readyTally)
	go func() {
		ready, why := r.appReady(context.Background(), tcs, "test-set-0", true, false)
		out <- waitResult{ready, why}
	}()
	got := wakeUntil(t, wake, out, 5)
	if !got.ready || got.why != "" {
		t.Fatalf("appReady with loopback-only 8097 + reachable 8095 = %+v, want ready", got)
	}
}
