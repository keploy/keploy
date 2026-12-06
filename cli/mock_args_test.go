package cli

import (
	"context"
	"strings"
	"testing"

	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

type spyMockSvc struct {
	recorded bool
	replayed bool
}

func (s *spyMockSvc) Record(context.Context) error {
	s.recorded = true
	return nil
}

func (s *spyMockSvc) Replay(context.Context) error {
	s.replayed = true
	return nil
}

func TestMockRecordAndReplayRefuseStrayPositionalArgs(t *testing.T) {
	for _, tc := range []struct {
		name string
		verb string
		args []string
		want string
	}{
		{name: "record stray arg from split quotes", verb: "record", args: []string{"record", "-c", "pytest -m not", "https"}, want: "https"},
		{name: "replay stray arg from split quotes", verb: "replay", args: []string{"replay", "-c", "npx jest -t adds", "two"}, want: "two"},
		{name: "record bare stray arg", verb: "record", args: []string{"record", "unexpected"}, want: "unexpected"},
		{name: "replay bare stray arg", verb: "replay", args: []string{"replay", "unexpected"}, want: "unexpected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &spyMockSvc{}
			root := Mock(context.Background(), zap.NewNop(), nil, agentSvcFactory{svc: svc}, noFlags{})
			for _, sub := range root.Commands() {
				sub.Flags().StringP("command", "c", "", "test command")
			}
			root.SilenceErrors = true
			root.SilenceUsage = true
			root.SetArgs(tc.args)
			err := root.Execute()
			if err == nil {
				t.Fatalf("keploy mock %v succeeded, want stray positional arg %q refused", tc.args, tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not name stray argument %q", err.Error(), tc.want)
			}
			if svc.recorded || svc.replayed {
				t.Fatalf("service ran despite stray positional argument %q", tc.want)
			}
		})
	}
}

func TestMockRecordAndReplayAcceptFlagOnlyArgs(t *testing.T) {
	for _, tc := range []struct {
		verb string
		args []string
	}{
		{verb: "record", args: []string{"record", "-c", `pytest -m "not https"`}},
		{verb: "replay", args: []string{"replay", "-c", `npx jest -t "adds two"`}},
	} {
		t.Run(tc.verb, func(t *testing.T) {
			ctx := utils.NewCtx()
			svc := &spyMockSvc{}
			root := Mock(ctx, zap.NewNop(), nil, agentSvcFactory{svc: svc}, noFlags{})
			for _, sub := range root.Commands() {
				sub.Flags().StringP("command", "c", "", "test command")
			}
			root.SilenceErrors = true
			root.SilenceUsage = true
			root.SetArgs(tc.args)
			if err := root.Execute(); err != nil {
				t.Fatalf("keploy mock %v failed unexpectedly: %v", tc.args, err)
			}
			if tc.verb == "record" && !svc.recorded {
				t.Fatal("expected Record to run")
			}
			if tc.verb == "replay" && !svc.replayed {
				t.Fatal("expected Replay to run")
			}
		})
	}
}
