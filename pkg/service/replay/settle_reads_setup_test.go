package replay

import (
	"context"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

// optsInstr is an agent whose Setup notes the options it is started with.
type optsInstr struct {
	*bpNoAgent
	opts []models.SetupOptions
}

func (s *optsInstr) Setup(_ context.Context, _ string, opts models.SetupOptions) error {
	s.opts = append(s.opts, opts)
	return nil
}

// A run that learns noise from the misses it reads (cfg.Test.LearnsNoise:
// enterprise's auto-replays and its sandbox's local replay) starts its agent
// settling reads: the agent's proxy listens marked for the kernel's count from
// its start. An auto-replay that learns none, and every other replay, starts
// the agent as before.
func TestARunThatLearnsNoiseStartsItsAgentSettlingReads(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		learnsNoise, autoReplay bool
	}{
		{"learns noise", true, false},
		{"an auto-replay that learns noise", true, true},
		{"an auto-replay that learns none", false, true},
		{"a plain replay", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newBasePathRun(t, "", "t1")
			run.replayer.config.Test.LearnsNoise = tc.learnsNoise
			run.replayer.config.Test.AutoReplay = tc.autoReplay
			in := &optsInstr{bpNoAgent: run.agent}
			run.replayer.instrument = true
			run.replayer.instrumentation = in
			if _, err := run.replayer.Instrument(context.Background()); err != nil {
				t.Fatalf("Instrument: %v", err)
			}
			if len(in.opts) != 1 {
				t.Fatalf("the agent was set up %d times, want once", len(in.opts))
			}
			if got := in.opts[0].SettleReads; got != tc.learnsNoise {
				t.Fatalf("SettleReads %v, want %v", got, tc.learnsNoise)
			}
		})
	}
}
