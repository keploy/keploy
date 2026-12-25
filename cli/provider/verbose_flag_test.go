package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/utils/log"
	"go.uber.org/zap"
)

func verboseTestCommand(t *testing.T, cfg *config.Config, args ...string) (*CmdConfigurator, *cobra.Command) {
	t.Helper()
	c := NewCmdConfigurator(zap.NewNop(), cfg)
	root := &cobra.Command{Use: "keploy"}
	if err := c.AddFlags(root); err != nil {
		t.Fatalf("AddFlags(root): %v", err)
	}
	child := &cobra.Command{Use: "report"}
	if err := c.AddFlags(child); err != nil {
		t.Fatalf("AddFlags(report): %v", err)
	}
	root.AddCommand(child)
	if err := child.ParseFlags(args); err != nil {
		t.Fatalf("ParseFlags(%q): %v", args, err)
	}
	return c, child
}

// TestVerboseFlagEnablesDebugLogging pins the --verbose flag the issue asks
// for: a run without it keeps the default INFO level, and a run with it
// rebuilds the logger at DEBUG so debug records reach the console.
func TestVerboseFlagEnablesDebugLogging(t *testing.T) {
	cases := []struct {
		name       string
		args       []string
		wantDebug  bool
		wantOutput bool
	}{
		{name: "default is info", wantDebug: false, wantOutput: false},
		{name: "--verbose enables debug", args: []string{"--verbose"}, wantDebug: true, wantOutput: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(log.TestOnlyResetSink)
			cfg := config.New()
			c, cmd := verboseTestCommand(t, cfg, tc.args...)
			out := captureStdout(t, func() {
				if err := c.ValidateFlags(context.Background(), cmd); err != nil {
					t.Fatalf("ValidateFlags: %v", err)
				}
				c.logger.Debug("verbose-debug-line")
			})
			if cfg.Debug != tc.wantDebug {
				t.Errorf("cfg.Debug = %v, want %v", cfg.Debug, tc.wantDebug)
			}
			if got := strings.Contains(out, "verbose-debug-line"); got != tc.wantOutput {
				t.Errorf("debug line printed = %v, want %v; output:\n%s", got, tc.wantOutput, out)
			}
		})
	}
}

// TestVerboseFlagIsPersistentAndDefaultsOff: it hangs off the root command so
// every subcommand accepts it, and it never turns debug logging on by itself.
func TestVerboseFlagIsPersistentAndDefaultsOff(t *testing.T) {
	c := NewCmdConfigurator(zap.NewNop(), config.New())
	root := &cobra.Command{Use: "keploy"}
	if err := c.AddFlags(root); err != nil {
		t.Fatalf("AddFlags(root): %v", err)
	}
	f := root.PersistentFlags().Lookup("verbose")
	if f == nil {
		t.Fatal("--verbose is not registered as a persistent root flag")
	}
	if f.DefValue != "false" {
		t.Errorf("--verbose defaults to %q, want \"false\"", f.DefValue)
	}
}
