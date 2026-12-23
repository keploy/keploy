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
		cfg.Test.MustPass = viper.GetBool("test.mustPass")
		cfg.Test.MaxFailAttempts = viper.GetUint32("test.maxFailAttempts")
		cfg.Test.MaxFlakyChecks = viper.GetUint32("test.maxFlakyChecks")
		cfg.Test.RemoveUnusedMocks = viper.GetBool("test.removeUnusedMocks")
		cfg.Test.UpdateTestMapping = viper.GetBool("test.updateTestMapping")
		if rawSel := viper.GetStringMapStringSlice("test.selectedTests"); len(rawSel) > 0 {
			cfg.Test.SelectedTests = rawSel
		}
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

// TestUnderTheSwitchADeletedSettingsFlagIsHiddenAndWarns verifies that
// deprecated flags remain accepted (hidden from --help) so pipelines upgrading
// from v3.8.9 do not fail with "unknown flag", emit one notice, and clear
// retired settings just like their keploy.yml keys.
func TestUnderTheSwitchADeletedSettingsFlagIsUnknownAndItsKeyIgnored(t *testing.T) {
	for _, args := range [][]string{
		{"--in-ci"}, {"--inCi"}, {"--fallBack-on-miss"}, {"--fallBackOnMiss"},
		{"--compare-all"}, {"--compareAll"},
		{"--strict-failure"}, {"--assert-dependencies"},
	} {
		t.Run(args[0], func(t *testing.T) {
			cfg, logs, err := deletedRun(t, "", args...)
			if err != nil {
				t.Fatalf("ValidateFlags(%v): %v; want deprecated flag accepted with notice", args, err)
			}
			if cfg.InCi || cfg.Test.FallBackOnMiss {
				t.Fatalf("retired flag was not cleared: inCi=%v fallBack=%v", cfg.InCi, cfg.Test.FallBackOnMiss)
			}
			if !cfg.Test.CompareAll || !cfg.Test.StrictFailure || !cfg.Test.AssertDependencies {
				t.Fatalf("always-on settings not kept true: %+v", cfg.Test)
			}
			said := logs.FilterMessageSnippet("deleted settings are ignored").All()
			if len(said) != 1 {
				t.Fatalf("ParseFlags/ValidateFlags(%v): said %d times, want 1", args, len(said))
			}
		})
	}

	t.Run("forced-true keys warn when explicitly disabled", func(t *testing.T) {
		t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "0")
		t.Setenv("KEPLOY_COMPAREALL", "false")
		cfg, logs, err := deletedRun(t, "test:\n  strictFailure: false\n  assertDependencies: false\n  strictMockWindow: false\n")
		if err != nil {
			t.Fatalf("ValidateFlags: %v", err)
		}
		if !cfg.Test.CompareAll || !cfg.Test.StrictFailure || !cfg.Test.AssertDependencies || !cfg.Test.StrictMockWindow {
			t.Fatalf("forced-true keys were not restored: %+v", cfg.Test)
		}
		said := logs.FilterMessageSnippet("deleted settings are ignored").All()
		if len(said) != 1 {
			t.Fatalf("said %d times, want once", len(said))
		}
		joined := strings.Join(toStrings(said[0].ContextMap()["ignored"]), "\n")
		for _, want := range []string{"compareAll, from the environment's KEPLOY_COMPAREALL", "test.strictFailure", "test.assertDependencies", "test.strictMockWindow", "KEPLOY_STRICT_MOCK_WINDOW"} {
			if !strings.Contains(joined, want) {
				t.Fatalf("the notice does not name %q: %s", want, joined)
			}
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

	// Enterprise RegisterDeletedSettings rows with FlagSpecs register hidden
	// flags on their target commands and emit the single ignored notice.
	t.Run("a registered row with FlagSpecs", func(t *testing.T) {
		saved := deletedSettings()
		t.Cleanup(func() {
			deletedMu.Lock()
			deleted = saved
			deletedMu.Unlock()
		})
		RegisterDeletedSettings(DeletedSetting{
			Row: "enterprise compat",
			FlagSpecs: []DeletedFlagSpec{
				{Name: "auto-replay-strict-failure", Commands: []string{"record"}, Kind: DeletedFlagBool, DefaultBool: false},
			},
			Instead: "always on",
		})
		cfg := config.New()
		core, logs := observer.New(zap.WarnLevel)
		c := NewCmdConfigurator(zap.New(core), cfg)
		cmd := &cobra.Command{Use: "record"}
		if err := c.AddFlags(cmd); err != nil {
			t.Fatalf("AddFlags: %v", err)
		}
		f := cmd.Flags().Lookup("auto-replay-strict-failure")
		if f == nil || !f.Hidden {
			t.Fatalf("enterprise FlagSpec not registered hidden: %+v", f)
		}
		if err := cmd.ParseFlags([]string{"--auto-replay-strict-failure"}); err != nil {
			t.Fatalf("ParseFlags: %v", err)
		}
		if err := c.checkDeletedSettings(cmd); err != nil {
			t.Fatalf("checkDeletedSettings: %v", err)
		}
		said := logs.FilterMessageSnippet("deleted settings are ignored").All()
		if len(said) != 1 || !strings.Contains(strings.Join(toStrings(said[0].ContextMap()["ignored"]), "\n"), "--auto-replay-strict-failure") {
			t.Fatalf("expected notice naming --auto-replay-strict-failure, got %+v", logs.All())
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

// TestDeletedFlagsAcceptedHiddenAndWarned verifies that deprecated flags from
// v3.8.9 remain registered (hidden from --help), parse with their old types
// and defaults, and never fail with "unknown flag".
func TestDeletedFlagsRefusedAsUnknown(t *testing.T) {
	removedTestFlags := []struct {
		flag       string
		name       string
		keepEffect bool
	}{
		{"--must-pass", "must-pass", true},
		{"--max-fail-attempts=2", "max-fail-attempts", true},
		{"--flaky-check-retry=2", "flaky-check-retry", true},
		{"--mock-noise-detection", "mock-noise-detection", false},
		{"--schema-noise-detection", "schema-noise-detection", false},
		{"--health-poll-timeout=30s", "health-poll-timeout", true},
	}
	for _, tc := range removedTestFlags {
		t.Run("test/"+tc.flag, func(t *testing.T) {
			runArgs := []string{tc.flag}
			if tc.name == "must-pass" {
				// v3.8.9 validation: --must-pass requires --test-sets.
				runArgs = append(runArgs, "--test-sets=test-set-0")
			}
			cfg, logs, err := deletedRun(t, "", runArgs...)
			if err != nil {
				t.Fatalf("ValidateFlags(%q) = %v; want accepted", tc.flag, err)
			}
			cmd := &cobra.Command{Use: "test"}
			if err := NewCmdConfigurator(zap.NewNop(), config.New()).AddFlags(cmd); err != nil {
				t.Fatalf("AddFlags: %v", err)
			}
			f := cmd.Flags().Lookup(tc.name)
			if f == nil || !f.Hidden {
				t.Fatalf("flag --%s must stay registered and hidden from --help (got %+v)", tc.name, f)
			}
			if tc.keepEffect {
				switch tc.name {
				case "health-poll-timeout":
					if cfg.Test.HealthPollTimeout.String() != "30s" {
						t.Fatalf("health-poll-timeout was not preserved: got %v, want 30s", cfg.Test.HealthPollTimeout)
					}
				case "must-pass":
					if !cfg.Test.MustPass {
						t.Fatalf("must-pass was not preserved: got %v, want true", cfg.Test.MustPass)
					}
				case "max-fail-attempts":
					if cfg.Test.MaxFailAttempts != 2 {
						t.Fatalf("max-fail-attempts was not preserved: got %d, want 2", cfg.Test.MaxFailAttempts)
					}
				case "flaky-check-retry":
					if cfg.Test.MaxFlakyChecks != 2 {
						t.Fatalf("flaky-check-retry was not preserved: got %d, want 2", cfg.Test.MaxFlakyChecks)
					}
				}
				if len(logs.FilterMessageSnippet("deprecated settings are still honored").All()) != 1 {
					t.Fatalf("expected 1 compatibility notice for %q, got %+v", tc.flag, logs.All())
				}
			} else if len(logs.FilterMessageSnippet("deleted settings are ignored").All()) != 1 {
				t.Fatalf("expected 1 ignored notice for %q, got %+v", tc.flag, logs.All())
			}
		})
	}
	t.Run("agent/--proven_and_--settle-reads", func(t *testing.T) {
		cfg := config.New()
		c := NewCmdConfigurator(zap.NewNop(), cfg)
		cmd := &cobra.Command{Use: "agent"}
		if err := c.AddFlags(cmd); err != nil {
			t.Fatalf("AddFlags: %v", err)
		}
		for _, name := range []string{"proven", "settle-reads"} {
			f := cmd.Flags().Lookup(name)
			if f == nil || !f.Hidden {
				t.Fatalf("agent --%s must stay registered and hidden (got %+v)", name, f)
			}
		}
		if err := cmd.ParseFlags([]string{"--proven", "--settle-reads"}); err != nil {
			t.Fatalf("ParseFlags(--proven --settle-reads) = %v; want nil", err)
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
			for _, name := range []string{"strict", "run-only"} {
				f := cmd.Flags().Lookup(name)
				if f == nil || !f.Hidden {
					t.Fatalf("mock replay --%s must be registered and hidden (got %+v)", name, f)
				}
			}
			if strings.Contains(cmd.Flags().FlagUsages(), "--strict") || strings.Contains(cmd.Flags().FlagUsages(), "--run-only") {
				t.Fatalf("mock replay --help must hide --strict and --run-only")
			}
			if err := cmd.ParseFlags([]string{flag}); err != nil {
				t.Fatalf("ParseFlags(%q) = %v; want nil", flag, err)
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

// TestDeletedMockReplayConfigKeysWarnAndIgnored verifies that mock.strict is
// ignored with a warning while mock.runOnly is kept for compatibility with a
// notice (so existing runs do not unexpectedly select more tests).
func TestDeletedMockReplayConfigKeysWarnAndIgnored(t *testing.T) {
	t.Setenv("MOCK_STRICT", "true")
	cfg, logs, err := deletedRun(t, "mock:\n  strict: true\n  runOnly:\n    - TestA\n")
	if err != nil {
		t.Fatalf("ValidateFlags: %v", err)
	}
	if cfg.Mock.Strict {
		t.Fatalf("deleted mock.strict was not cleared: strict=%v", cfg.Mock.Strict)
	}
	said := logs.FilterMessageSnippet("deleted settings are ignored").All()
	if len(said) != 1 {
		t.Fatalf("expected 1 deleted-settings warning, got %d", len(said))
	}
	joined := strings.Join(toStrings(said[0].ContextMap()["ignored"]), "\n")
	for _, want := range []string{"mock.strict", "MOCK_STRICT"} {
		if !strings.Contains(joined, want) {
			t.Errorf("deleted-settings notice missing %q; got:\n%s", want, joined)
		}
	}
	kept := logs.FilterMessageSnippet("deprecated settings are still honored").All()
	if len(kept) != 1 {
		t.Fatalf("expected 1 compatibility notice for mock.runOnly, got %d", len(kept))
	}
	if !strings.Contains(strings.Join(toStrings(kept[0].ContextMap()["deprecated"]), "\n"), "mock.runOnly") {
		t.Errorf("compatibility notice missing mock.runOnly: %+v", kept[0].ContextMap())
	}
}

// TestDeletedProvenFlipConfigKeysWarnAndIgnored verifies that setting retired
// keploy.yml keys emits an explicit warning, while test.healthPollTimeout stays
// honored with a compatibility notice.
func TestDeletedProvenFlipConfigKeysWarnAndIgnored(t *testing.T) {
	yml := strings.Join([]string{
		"test:",
		"  mustPass: true",
		"  maxFailAttempts: 3",
		"  maxFlakyChecks: 2",
		"  mockNoiseDetection: true",
		"  schemaNoiseDetection: true",
		"  healthPollTimeout: 30s",
		"  selectedTests:",
		"    test-set-0: []",
	}, "\n") + "\n"
	cfg, logs, err := deletedRun(t, yml)
	if err != nil {
		t.Fatalf("ValidateFlags: %v", err)
	}
	if !cfg.Test.MustPass || cfg.Test.MaxFailAttempts != 3 || cfg.Test.MaxFlakyChecks != 2 {
		t.Fatalf("Case 40g replay options not honored: mustPass=%v maxFail=%d maxFlaky=%d",
			cfg.Test.MustPass, cfg.Test.MaxFailAttempts, cfg.Test.MaxFlakyChecks)
	}
	said := logs.FilterMessageSnippet("deleted settings are ignored").All()
	if len(said) != 1 {
		t.Fatalf("expected 1 deleted-settings warning, got %d", len(said))
	}
	joined := strings.Join(toStrings(said[0].ContextMap()["ignored"]), "\n")
	for _, wantKey := range []string{
		"test.mockNoiseDetection",
		"test.schemaNoiseDetection",
	} {
		if !strings.Contains(joined, wantKey) {
			t.Errorf("deleted-settings notice missing %q; got:\n%s", wantKey, joined)
		}
	}
	kept := logs.FilterMessageSnippet("deprecated settings are still honored").All()
	if len(kept) != 1 {
		t.Fatalf("expected 1 compatibility notice for kept settings, got %d", len(kept))
	}
	keptJoined := strings.Join(toStrings(kept[0].ContextMap()["deprecated"]), "\n")
	for _, wantKey := range []string{
		"test.mustPass",
		"test.maxFailAttempts",
		"test.maxFlakyChecks",
		"test.healthPollTimeout",
	} {
		if !strings.Contains(keptJoined, wantKey) {
			t.Errorf("compatibility notice missing %q: %+v", wantKey, kept[0].ContextMap())
		}
	}
}

func TestCase40g_MustPassEmptyTestSetsAndZeroFlakyChecksRejected(t *testing.T) {
	t.Run("--must-pass with empty -t fails", func(t *testing.T) {
		_, _, err := deletedRun(t, "", "--must-pass", "-t", "")
		if err == nil || !strings.Contains(err.Error(), "--test-sets") {
			t.Fatalf("expected --test-sets error for --must-pass -t \"\", got: %v", err)
		}
	})

	t.Run("keploy.yml maxFlakyChecks: 0 fails", func(t *testing.T) {
		_, _, err := deletedRun(t, "test:\n  maxFlakyChecks: 0\n")
		if err == nil || !strings.Contains(err.Error(), "maxFlakyChecks cannot be zero") {
			t.Fatalf("expected maxFlakyChecks cannot be zero error, got: %v", err)
		}
	})
}
