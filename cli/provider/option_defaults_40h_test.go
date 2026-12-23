package provider

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.keploy.io/server/v3/config"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestCase40h_CompareAllAndStrictFailureFlagAndYAMLPrecedence(t *testing.T) {
	t.Cleanup(viper.Reset)

	cases := []struct {
		name           string
		yml            string
		args           []string
		wantCompareAll bool
		wantStrictFail bool
	}{
		{
			name:           "unset defaults both false",
			yml:            "version: api.keploy.io/v1beta1\n",
			wantCompareAll: false,
			wantStrictFail: false,
		},
		{
			name:           "cli compare-all true and strict-failure true",
			yml:            "version: api.keploy.io/v1beta1\n",
			args:           []string{"--compare-all=true", "--strict-failure=true"},
			wantCompareAll: true,
			wantStrictFail: true,
		},
		{
			name:           "yml true both",
			yml:            "test:\n  compareAll: true\n  strictFailure: true\n",
			wantCompareAll: true,
			wantStrictFail: true,
		},
		{
			name:           "yml false both no deleted warning",
			yml:            "test:\n  compareAll: false\n  strictFailure: false\n",
			wantCompareAll: false,
			wantStrictFail: false,
		},
		{
			name:           "cli false overrides yml true",
			yml:            "test:\n  compareAll: true\n  strictFailure: true\n",
			args:           []string{"--compare-all=false", "--strict-failure=false"},
			wantCompareAll: false,
			wantStrictFail: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			viper.Reset()
			dir := t.TempDir()
			t.Chdir(dir)
			if err := os.MkdirAll(filepath.Join(dir, "keploy", "test-set-0"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "keploy.yml"), []byte(tc.yml), 0o644); err != nil {
				t.Fatal(err)
			}
			core, logs := observer.New(zapcore.WarnLevel)
			cfg := config.New()
			c := NewCmdConfigurator(zap.New(core), cfg)
			cmd := &cobra.Command{Use: "test"}
			if err := c.AddFlags(cmd); err != nil {
				t.Fatalf("AddFlags: %v", err)
			}
			parseArgs := append([]string{"-c", "echo ok", "--config-path", dir, "-p", dir}, tc.args...)
			if err := cmd.ParseFlags(parseArgs); err != nil {
				t.Fatalf("ParseFlags: %v", err)
			}
			if err := c.PreProcessFlags(cmd); err != nil {
				t.Fatalf("PreProcessFlags: %v", err)
			}
			if err := c.ValidateFlags(context.Background(), cmd); err != nil {
				t.Fatalf("ValidateFlags: %v", err)
			}
			if cfg.Test.CompareAll != tc.wantCompareAll {
				t.Fatalf("CompareAll = %v, want %v", cfg.Test.CompareAll, tc.wantCompareAll)
			}
			if cfg.Test.StrictFailure != tc.wantStrictFail {
				t.Fatalf("StrictFailure = %v, want %v", cfg.Test.StrictFailure, tc.wantStrictFail)
			}
			if logs.FilterMessageSnippet("deleted settings are ignored").Len() != 0 {
				t.Fatalf("unexpected deleted-settings warning: %+v", logs.All())
			}
		})
	}
}
