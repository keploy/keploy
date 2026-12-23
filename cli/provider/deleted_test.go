package provider

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.keploy.io/server/v3/config"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// deletedRun runs keploy test's flag handling with args and keploy.yml yml,
// and returns the config it left, its warnings, and its error.
func deletedRun(t *testing.T, yml string, args ...string) (*config.Config, *observer.ObservedLogs, error) {
	t.Helper()
	original := NativeCommandSupported
	t.Cleanup(func() { NativeCommandSupported = original })
	viper.Reset()
	t.Cleanup(viper.Reset)
	if yml != "" {
		viper.SetConfigType("yml")
		if err := viper.ReadConfig(strings.NewReader(yml)); err != nil {
			t.Fatal(err)
		}
	}
	return deletedRunKeepingViper(t, yml != "", args...)
}

// deletedRunKeepingViper is deletedRun over viper as the caller set it up,
// reading its values into the config when read is set.
func deletedRunKeepingViper(t *testing.T, read bool, args ...string) (*config.Config, *observer.ObservedLogs, error) {
	t.Helper()
	RegisterNativeCommandSupport(func(string, string) bool { return true })
	cfg := config.New()
	if read {
		// What PreProcessFlags' viper.Unmarshal reads from it.
		cfg.InCi = viper.GetBool("inCi")
		cfg.Test.FallBackOnMiss = viper.GetBool("test.fallBackOnMiss")
	}
	core, logs := observer.New(zap.WarnLevel)
	c := NewCmdConfigurator(zap.New(core), cfg)
	cmd := &cobra.Command{Use: "test"}
	if err := c.AddFlags(cmd); err != nil {
		t.Fatalf("AddFlags: %v", err)
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "keploy"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cmd.ParseFlags(append([]string{"-c", "python app.py", "-p", dir}, args...)); err != nil {
		t.Fatalf("ParseFlags: %v", err)
	}
	cfg.Command, cfg.Path = "python app.py", dir
	return cfg, logs, c.ValidateFlags(context.Background(), cmd)
}

// Under the proven switch a setting the proven model deletes (U18) that
// nothing reads is gone: its flag is an unknown flag, which keploy refuses,
// and its keploy.yml key is ignored, with one notice naming each key and its
// row. Without the switch both are taken as before.
func TestUnderTheSwitchADeletedSettingsFlagIsUnknownAndItsKeyIgnored(t *testing.T) {
	for _, args := range [][]string{
		{"--in-ci"}, {"--inCi"}, {"--fallBack-on-miss"}, {"--fallBackOnMiss"},
		{"--remove-unused-mocks"}, {"--removeUnusedMocks"},
		{"--compare-all"}, {"--compareAll"},
		{"--strict-failure"},
	} {
		t.Run(args[0], func(t *testing.T) {
			cfg := config.New()
			c := NewCmdConfigurator(zap.NewNop(), cfg)
			cmd := &cobra.Command{Use: "test"}
			if err := c.AddFlags(cmd); err != nil {
				t.Fatalf("AddFlags: %v", err)
			}
			err := cmd.ParseFlags(args)
			if err == nil || !strings.Contains(err.Error(), "unknown flag") {
				t.Fatalf("ParseFlags(%v): %v; want the deleted flag refused as unknown", args, err)
			}
		})
	}

	t.Run("forced-true keys warn when explicitly disabled", func(t *testing.T) {
		t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "0")
		t.Setenv("KEPLOY_COMPAREALL", "false")
		cfg, logs, err := deletedRun(t, "test:\n  strictFailure: false\n  strictMockWindow: false\n")
		if err != nil {
			t.Fatalf("ValidateFlags: %v", err)
		}
		if !cfg.Test.CompareAll || !cfg.Test.StrictFailure || !cfg.Test.StrictMockWindow {
			t.Fatalf("forced-true keys were not restored: %+v", cfg.Test)
		}
		if cfg.Test.AssertDependencies {
			t.Fatalf("AssertDependencies should default to false (Case 40e), got true")
		}
		said := logs.FilterMessageSnippet("deleted settings are ignored").All()
		if len(said) != 1 {
			t.Fatalf("said %d times, want once", len(said))
		}
		joined := strings.Join(toStrings(said[0].ContextMap()["ignored"]), "\n")
		for _, want := range []string{"compareAll, from the environment's KEPLOY_COMPAREALL", "test.strictFailure", "test.strictMockWindow", "KEPLOY_STRICT_MOCK_WINDOW"} {
			if !strings.Contains(joined, want) {
				t.Fatalf("the notice does not name %q: %s", want, joined)
			}
		}
	})

	t.Run("assert-dependencies CLI flag and keploy.yml key bind cleanly without deleted warning", func(t *testing.T) {
		original := NativeCommandSupported
		t.Cleanup(func() { NativeCommandSupported = original })
		RegisterNativeCommandSupport(func(string, string) bool { return true })
		for _, tc := range []struct {
			name string
			yml  string
			args []string
			want bool
		}{
			{name: "default false", yml: "", args: nil, want: false},
			{name: "CLI --assert-dependencies", yml: "", args: []string{"--assert-dependencies"}, want: true},
			{name: "keploy.yml true", yml: "test:\n  assertDependencies: true\n", args: nil, want: true},
			{name: "CLI --assert-dependencies=false overrides keploy.yml true", yml: "test:\n  assertDependencies: true\n", args: []string{"--assert-dependencies=false"}, want: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				viper.Reset()
				t.Cleanup(viper.Reset)
				cfg := config.New()
				core, logs := observer.New(zap.WarnLevel)
				c := NewCmdConfigurator(zap.New(core), cfg)
				cmd := &cobra.Command{Use: "test"}
				if err := c.AddFlags(cmd); err != nil {
					t.Fatalf("AddFlags: %v", err)
				}
				dir := writeKeployYML(t, tc.yml)
				if err := os.MkdirAll(filepath.Join(dir, "keploy"), 0o755); err != nil {
					t.Fatal(err)
				}
				args := append([]string{"--config-path", dir, "-c", "python app.py", "-p", dir}, tc.args...)
				if err := cmd.ParseFlags(args); err != nil {
					t.Fatalf("ParseFlags(%v): %v", args, err)
				}
				if err := c.PreProcessFlags(cmd); err != nil {
					t.Fatalf("PreProcessFlags: %v", err)
				}
				if err := c.ValidateFlags(context.Background(), cmd); err != nil {
					t.Fatalf("ValidateFlags: %v", err)
				}
				if cfg.Test.AssertDependencies != tc.want {
					t.Fatalf("cfg.Test.AssertDependencies = %v, want %v", cfg.Test.AssertDependencies, tc.want)
				}
				if len(logs.FilterMessageSnippet("deleted settings are ignored").All()) != 0 {
					t.Fatalf("assert-dependencies triggered deleted-settings warning: %v", logs.All())
				}
			})
		}
	})

	yml := "inCi: true\ntest:\n  fallBackOnMiss: true\n  delay: 7\n"
	t.Run("keploy.yml", func(t *testing.T) {
		cfg, logs, err := deletedRun(t, yml)
		if err != nil {
			t.Fatalf("ValidateFlags: %v", err)
		}
		if cfg.InCi || cfg.Test.FallBackOnMiss {
			t.Fatalf("a deleted key was kept: inCi %v, fallBackOnMiss %v", cfg.InCi, cfg.Test.FallBackOnMiss)
		}
		said := logs.FilterMessageSnippet("deleted settings are ignored").All()
		if len(said) != 1 {
			t.Fatalf("said %d times, want once", len(said))
		}
		ignored := said[0].ContextMap()["ignored"]
		for _, key := range []string{"inCi, from keploy.yml (read by nothing", "test.fallBackOnMiss, from keploy.yml (read by nothing"} {
			if !strings.Contains(strings.Join(toStrings(ignored), "\n"), key) {
				t.Fatalf("the notice does not name %q: %v", key, ignored)
			}
		}
	})

	// test.ignoreOrdering and --ignore-ordering keep working (not deleted).
	t.Run("ignoreOrdering stays active", func(t *testing.T) {
		runFull := func(yml string, extraArgs ...string) (*config.Config, *observer.ObservedLogs) {
			t.Helper()
			original := NativeCommandSupported
			t.Cleanup(func() { NativeCommandSupported = original })
			RegisterNativeCommandSupport(func(string, string) bool { return true })
			viper.Reset()
			t.Cleanup(viper.Reset)
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "keploy"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "keploy.yml"), []byte(yml), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Chdir(dir)
			cfg := config.New()
			core, logs := observer.New(zap.WarnLevel)
			c := NewCmdConfigurator(zap.New(core), cfg)
			cmd := &cobra.Command{Use: "test"}
			if err := c.AddFlags(cmd); err != nil {
				t.Fatalf("AddFlags: %v", err)
			}
			args := append([]string{"-c", "python app.py", "-p", dir}, extraArgs...)
			if err := cmd.ParseFlags(args); err != nil {
				t.Fatalf("ParseFlags(%v): %v", args, err)
			}
			if err := c.PreProcessFlags(cmd); err != nil {
				t.Fatalf("PreProcessFlags: %v", err)
			}
			if err := c.ValidateFlags(context.Background(), cmd); err != nil {
				t.Fatalf("ValidateFlags: %v", err)
			}
			return cfg, logs
		}
		cfg, logs := runFull("test:\n  ignoreOrdering: true\n")
		if !cfg.Test.IgnoreOrdering {
			t.Fatalf("test.ignoreOrdering: true was not kept")
		}
		if n := len(logs.FilterMessageSnippet("deleted settings are ignored").All()); n != 0 {
			t.Fatalf("test.ignoreOrdering: true triggered deleted-settings warning: %v", logs.All())
		}
		cfgOff, logsOff := runFull("test:\n  ignoreOrdering: true\n", "--ignore-ordering=false")
		if cfgOff.Test.IgnoreOrdering {
			t.Fatalf("--ignore-ordering=false did not disable ignoreOrdering")
		}
		if n := len(logsOff.FilterMessageSnippet("deleted settings are ignored").All()); n != 0 {
			t.Fatalf("--ignore-ordering=false triggered deleted-settings warning: %v", logsOff.All())
		}
	})

	// A key at its zero value sets nothing: an older keploy wrote its whole
	// default config, these keys among it, so it is not said.
	t.Run("keploy.yml at the zero values", func(t *testing.T) {
		_, logs, err := deletedRun(t, "inCi: false\ntest:\n  fallBackOnMiss: false\n")
		if err != nil {
			t.Fatalf("ValidateFlags: %v", err)
		}
		if n := len(logs.FilterMessageSnippet("deleted settings are ignored").All()); n != 0 {
			t.Fatalf("keys at their zero values were said %d times", n)
		}
	})

	// The environment sets a key as keploy.yml does (viper's AutomaticEnv):
	// it is ignored, cleared and said the same way.
	t.Run("the environment", func(t *testing.T) {
		t.Setenv("KEPLOY_INCI", "true")
		original := NativeCommandSupported
		t.Cleanup(func() { NativeCommandSupported = original })
		viper.Reset()
		t.Cleanup(viper.Reset)
		viper.AutomaticEnv()
		viper.SetEnvPrefix("KEPLOY")
		cfg, logs, err := deletedRunKeepingViper(t, true)
		if err != nil {
			t.Fatalf("ValidateFlags: %v", err)
		}
		if cfg.InCi {
			t.Fatal("inCi from the environment was kept")
		}
		said := logs.FilterMessageSnippet("deleted settings are ignored").All()
		if len(said) != 1 || !strings.Contains(strings.Join(toStrings(said[0].ContextMap()["ignored"]), "\n"), "inCi, from the environment's KEPLOY_INCI") {
			t.Fatalf("the notice %v does not name the environment's KEPLOY_INCI", said)
		}
	})

	// A row keploy's enterprise build registers is checked the same way.
	t.Run("a registered row", func(t *testing.T) {
		saved := deletedSettings()
		t.Cleanup(func() {
			deletedMu.Lock()
			deleted = saved
			deletedMu.Unlock()
		})
		RegisterDeletedSettings(DeletedSetting{Row: "read by nothing", Keys: []string{"test.fuzzyMatch"}, Instead: "nothing reads it: remove it"})
		_, logs, err := deletedRun(t, "test:\n  fuzzyMatch: true\n")
		if err != nil {
			t.Fatalf("ValidateFlags: %v", err)
		}
		said := logs.FilterMessageSnippet("deleted settings are ignored").All()
		if len(said) != 1 || !strings.Contains(strings.Join(toStrings(said[0].ContextMap()["ignored"]), "\n"), "test.fuzzyMatch") {
			t.Fatalf("the notice %v does not name test.fuzzyMatch", said)
		}
	})
}

func toStrings(v interface{}) []string {
	switch vs := v.(type) {
	case []string:
		return vs
	case []interface{}:
		out := make([]string, len(vs))
		for i, x := range vs {
			out[i], _ = x.(string)
		}
		return out
	}
	return nil
}

// TestDeletedFlagsRefusedAsUnknown verifies that deprecated flags removed in
// the proven-default flip are refused directly by Cobra as unknown flags with
// no compatibility shim.
func TestDeletedFlagsRefusedAsUnknown(t *testing.T) {
	removedTestFlags := []string{
		"--must-pass",
		"--max-fail-attempts=2",
		"--flaky-check-retry=2",
		"--mock-noise-detection",
		"--schema-noise-detection",
		"--health-poll-timeout=30s",
	}
	for _, flag := range removedTestFlags {
		t.Run("test/"+flag, func(t *testing.T) {
			cfg := config.New()
			c := NewCmdConfigurator(zap.NewNop(), cfg)
			cmd := &cobra.Command{Use: "test"}
			if err := c.AddFlags(cmd); err != nil {
				t.Fatalf("AddFlags: %v", err)
			}
			err := cmd.ParseFlags([]string{flag})
			if err == nil || !strings.Contains(err.Error(), "unknown flag") {
				t.Fatalf("ParseFlags(%q) = %v; want unknown flag error", flag, err)
			}
		})
	}
	t.Run("agent/--proven", func(t *testing.T) {
		cfg := config.New()
		c := NewCmdConfigurator(zap.NewNop(), cfg)
		cmd := &cobra.Command{Use: "agent"}
		if err := c.AddFlags(cmd); err != nil {
			t.Fatalf("AddFlags: %v", err)
		}
		err := cmd.ParseFlags([]string{"--proven"})
		if err == nil || !strings.Contains(err.Error(), "unknown flag") {
			t.Fatalf("ParseFlags(--proven) = %v; want unknown flag error", err)
		}
	})
	for _, flag := range []string{"--strict", "--run-only=TestA"} {
		t.Run("mock-replay/"+flag, func(t *testing.T) {
			cfg := config.New()
			c := NewCmdConfigurator(zap.NewNop(), cfg)
			mock := &cobra.Command{Use: "mock"}
			cmd := &cobra.Command{Use: "replay"}
			mock.AddCommand(cmd)
			if err := c.AddFlags(cmd); err != nil {
				t.Fatalf("AddFlags: %v", err)
			}
			if cmd.Flags().Lookup("strict") != nil || cmd.Flags().Lookup("run-only") != nil {
				t.Fatalf("mock replay --help must not register deleted --strict or --run-only flags")
			}
			err := cmd.ParseFlags([]string{flag})
			if err == nil || !strings.Contains(err.Error(), "unknown flag") {
				t.Fatalf("ParseFlags(%q) = %v; want unknown flag error", flag, err)
			}
		})
	}
}

// TestPreFlipDefaultKeployYmlEmitsNoDeletedSettingsWarning verifies that a
// full pre-v3.6.62 default keploy.yml (generated by `keploy config --generate`
// before the proven-default flip) emits zero "deleted settings are ignored"
// warnings, while explicit non-default values still warn.
func TestPreFlipDefaultKeployYmlEmitsNoDeletedSettingsWarning(t *testing.T) {
	preFlipDefaultYML := `
path: ""
storageFormat: "yaml"
inCi: false
test:
  delay: 5
  healthPollTimeout: 3m
  ignoreOrdering: true
  removeUnusedMocks: false
  fallBackOnMiss: false
  mustPass: false
  maxFailAttempts: 5
  maxFlakyChecks: 1
  compareAll: false
  strictMockWindow: true
mock:
  name: "default"
  onMiss: "fail"
  recordRequests: true
  strict: false
  local: false
`
	cfg, logs, err := deletedRun(t, preFlipDefaultYML)
	if err != nil {
		t.Fatalf("ValidateFlags on pre-flip default keploy.yml: %v", err)
	}
	if n := len(logs.FilterMessageSnippet("deleted settings are ignored").All()); n != 0 {
		t.Fatalf("pre-flip default keploy.yml emitted %d deleted-settings warnings, want 0: %+v", n, logs.All())
	}
	if !cfg.Test.CompareAll || !cfg.Test.StrictMockWindow {
		t.Fatalf("forced-true settings were not enforced on pre-flip default keploy.yml: %+v", cfg.Test)
	}

	// v3.5.2-v3.6.40 generated keploy.yml defaulted healthPollTimeout to 60s.
	v35YML := strings.Replace(preFlipDefaultYML, "healthPollTimeout: 3m", "healthPollTimeout: 60s", 1)
	_, logs35, err := deletedRun(t, v35YML)
	if err != nil {
		t.Fatalf("ValidateFlags on v3.5.2-v3.6.40 default keploy.yml: %v", err)
	}
	if n := len(logs35.FilterMessageSnippet("deleted settings are ignored").All()); n != 0 {
		t.Fatalf("v3.5.2-v3.6.40 default keploy.yml (healthPollTimeout: 60s) emitted %d warnings, want 0: %+v", n, logs35.All())
	}
}

// TestDeletedMockReplayConfigKeysWarnAndIgnored verifies that setting deleted
// mock.strict / mock.runOnly in keploy.yml or env warns and clears the fields.
func TestDeletedMockReplayConfigKeysWarnAndIgnored(t *testing.T) {
	t.Setenv("MOCK_STRICT", "true")
	cfg, logs, err := deletedRun(t, "mock:\n  strict: true\n  runOnly:\n    - TestA\n")
	if err != nil {
		t.Fatalf("ValidateFlags: %v", err)
	}
	if cfg.Mock.Strict || len(cfg.Mock.RunOnly) != 0 {
		t.Fatalf("deleted mock keys were not cleared: strict=%v runOnly=%v", cfg.Mock.Strict, cfg.Mock.RunOnly)
	}
	said := logs.FilterMessageSnippet("deleted settings are ignored").All()
	if len(said) != 1 {
		t.Fatalf("expected 1 deleted-settings warning, got %d", len(said))
	}
	joined := strings.Join(toStrings(said[0].ContextMap()["ignored"]), "\n")
	for _, want := range []string{"mock.strict", "mock.runOnly", "MOCK_STRICT"} {
		if !strings.Contains(joined, want) {
			t.Errorf("deleted-settings notice missing %q; got:\n%s", want, joined)
		}
	}
}

// TestDeletedProvenFlipConfigKeysWarnAndIgnored verifies that setting any of
// the six deprecated keploy.yml keys deleted by the proven-default flip emits
// an explicit "deleted settings are ignored" warning naming each key.
func TestDeletedProvenFlipConfigKeysWarnAndIgnored(t *testing.T) {
	yml := strings.Join([]string{
		"test:",
		"  mustPass: true",
		"  maxFailAttempts: 3",
		"  maxFlakyChecks: 2",
		"  mockNoiseDetection: true",
		"  schemaNoiseDetection: true",
		"  healthPollTimeout: 30s",
	}, "\n") + "\n"
	_, logs, err := deletedRun(t, yml)
	if err != nil {
		t.Fatalf("ValidateFlags: %v", err)
	}
	said := logs.FilterMessageSnippet("deleted settings are ignored").All()
	if len(said) != 1 {
		t.Fatalf("expected 1 deleted-settings warning, got %d", len(said))
	}
	joined := strings.Join(toStrings(said[0].ContextMap()["ignored"]), "\n")
	for _, wantKey := range []string{
		"test.mustPass",
		"test.maxFailAttempts",
		"test.maxFlakyChecks",
		"test.mockNoiseDetection",
		"test.schemaNoiseDetection",
		"test.healthPollTimeout",
	} {
		if !strings.Contains(joined, wantKey) {
			t.Errorf("deleted-settings notice missing %q; got:\n%s", wantKey, joined)
		}
	}
}
