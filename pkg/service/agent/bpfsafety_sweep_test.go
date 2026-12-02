package agent

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/bpfsafety"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func TestAgentSetupSweepsDeadGraceDirsInBothPlainAndProvenModes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		proven string
	}{
		{name: "plain_mode", proven: ""},
		{name: "proven_mode", proven: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, tc.proven)
			origReady := agentReadyFile
			agentReadyFile = filepath.Join(t.TempDir(), "agent-ready")
			t.Cleanup(func() { agentReadyFile = origReady })

			var called atomic.Int32
			orig := sweepDeadGraceDirsFn
			sweepDeadGraceDirsFn = func(_ context.Context, _ *zap.Logger, _ bpfsafety.Mode) {
				called.Add(1)
			}
			t.Cleanup(func() { sweepDeadGraceDirsFn = orig })

			a := &Agent{
				logger: zap.NewNop(),
				config: config.New(),
				Hooks:  failingHooks{err: errors.New("stop after hook")},
			}
			_ = a.Setup(context.Background(), make(chan int, 1))
			if got := called.Load(); got != 1 {
				t.Fatalf("sweepDeadGraceDirsFn calls in %s = %d, want 1", tc.name, got)
			}
		})
	}
}
