package record

import (
	"context"
	"errors"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

type captureSetupOptsInstr struct {
	*fakeInstr
	gotOpts models.SetupOptions
	called  bool
}

func (c *captureSetupOptsInstr) Setup(_ context.Context, _ string, opts models.SetupOptions) error {
	c.gotOpts = opts
	c.called = true
	return errors.New("stop after capturing SetupOptions")
}

func TestStart_PropagatesRecordSkipTLSTrustEnv(t *testing.T) {
	for _, want := range []bool{false, true} {
		instr := &captureSetupOptsInstr{fakeInstr: newFakeInstr()}
		r := exitCodeRecorder(instr)
		r.config.Record.SkipTLSTrustEnv = want
		_, _ = startForExitCode(t, context.Background(), r)
		if !instr.called {
			t.Fatalf("want=%v: expected instrumentation.Setup to be called", want)
		}
		if instr.gotOpts.SkipTLSTrustEnv != want {
			t.Fatalf("SetupOptions.SkipTLSTrustEnv = %v, want %v", instr.gotOpts.SkipTLSTrustEnv, want)
		}
	}
}
