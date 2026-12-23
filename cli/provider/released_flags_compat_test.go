package provider

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.keploy.io/server/v3/config"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type releasedFlagExpect struct {
	Name      string
	Shorthand string
	Type      string // pflag Value.Type() when checked
}

// releasedV389Flags is the permanent baseline of CLI flags accepted by
// released OSS keploy v3.8.9. Removing any flag here breaks existing customer
// pipelines with "unknown flag" and must fail this test.
var releasedV389Flags = map[string][]releasedFlagExpect{
	"keploy": {
		{Name: "debug", Type: "bool"},
		{Name: "disable-tele", Type: "bool"},
		{Name: "disable-ansi", Type: "bool"},
		{Name: "storage-format", Type: "string"},
		{Name: "json", Type: "bool"},
		{Name: "enable-testing", Type: "bool"},
	},
	"record": {
		{Name: "config-path"},
		{Name: "sync", Type: "bool"},
		{Name: "disable-mapping", Type: "bool"},
		{Name: "global-passthrough", Type: "bool"},
		{Name: "disable-handshake-hold", Type: "bool"},
		{Name: "path", Shorthand: "p", Type: "string"},
		{Name: "proxy-port", Type: "uint32"},
		{Name: "incoming-proxy-port", Type: "uint16"},
		{Name: "server-port", Type: "uint32"},
		{Name: "dns-port", Type: "uint32"},
		{Name: "command", Shorthand: "c", Type: "string"},
		{Name: "cmd-type", Type: "string"},
		{Name: "build-delay", Shorthand: "b", Type: "uint64"},
		{Name: "container-name", Type: "string"},
		{Name: "network-name", Shorthand: "n", Type: "string"},
		{Name: "pass-through-ports", Type: "uintSlice"},
		{Name: "app-name", Type: "string"},
		{Name: "generate-github-actions", Type: "bool"},
		{Name: "keploy-container", Type: "string"},
		{Name: "in-ci", Type: "bool"},
		{Name: "record-timer", Type: "duration"},
		{Name: "base-path", Type: "string"},
		{Name: "ignore-static-assets", Type: "bool"},
		{Name: "enable-sampling", Type: "int"},
		{Name: "memory-limit", Type: "uint64"},
		{Name: "metadata", Type: "string"},
		{Name: "tls-private-key-path", Type: "string"},
		{Name: "upstream-tls-verify", Type: "bool"},
		{Name: "upstream-tls-ca-cert", Type: "string"},
		{Name: "capture-packets", Type: "bool"},
		{Name: "opportunistic-tls-intercept", Type: "bool"},
		{Name: "max-memory-per-conn", Type: "uint64"},
		{Name: "queue-size", Type: "int"},
		{Name: "consumer-stall-grace", Type: "duration"},
		{Name: "half-close-grace", Type: "duration"},
	},
	"test": {
		{Name: "config-path"},
		{Name: "sync", Type: "bool"},
		{Name: "global-passthrough", Type: "bool"},
		{Name: "disable-handshake-hold", Type: "bool"},
		{Name: "path", Shorthand: "p", Type: "string"},
		{Name: "proxy-port", Type: "uint32"},
		{Name: "incoming-proxy-port", Type: "uint16"},
		{Name: "server-port", Type: "uint32"},
		{Name: "dns-port", Type: "uint32"},
		{Name: "command", Shorthand: "c", Type: "string"},
		{Name: "cmd-type", Type: "string"},
		{Name: "build-delay", Shorthand: "b", Type: "uint64"},
		{Name: "container-name", Type: "string"},
		{Name: "network-name", Shorthand: "n", Type: "string"},
		{Name: "pass-through-ports", Type: "uintSlice"},
		{Name: "app-name", Type: "string"},
		{Name: "generate-github-actions", Type: "bool"},
		{Name: "keploy-container", Type: "string"},
		{Name: "in-ci", Type: "bool"},
		{Name: "test-sets", Shorthand: "t", Type: "stringSlice"},
		{Name: "host", Type: "string"},
		{Name: "port", Type: "uint32"},
		{Name: "grpc-port", Type: "uint32"},
		{Name: "sse-port", Type: "uint32"},
		{Name: "delay", Shorthand: "d", Type: "uint64"},
		{Name: "health-url", Type: "string"},
		{Name: "health-path", Type: "string"},
		{Name: "health-scheme", Type: "string"},
		{Name: "disable-app-ready-probe", Type: "bool"},
		{Name: "health-poll-timeout", Type: "duration"},
		{Name: "proto-file", Type: "string"},
		{Name: "proto-dir", Type: "string"},
		{Name: "proto-include", Type: "stringArray"},
		{Name: "api-timeout", Type: "uint64"},
		{Name: "disable-mapping", Type: "bool"},
		{Name: "retry-passing-test", Type: "bool"},
		{Name: "disableAutoHeaderNoise", Type: "bool"},
		{Name: "mongo-password", Type: "string"},
		{Name: "coverage-report-path", Type: "string"},
		{Name: "language", Shorthand: "l"},
		{Name: "ignore-ordering", Type: "bool"},
		{Name: "skip-coverage", Type: "bool"},
		{Name: "remove-unused-mocks", Type: "bool"},
		{Name: "fallBack-on-miss", Type: "bool"},
		{Name: "jacoco-agent-path", Type: "string"},
		{Name: "base-path", Type: "string"},
		{Name: "update-template", Type: "bool"},
		{Name: "mocking", Type: "bool"},
		{Name: "allow-egress", Type: "stringSlice"},
		{Name: "disable-line-coverage", Type: "bool"},
		{Name: "must-pass", Type: "bool"},
		{Name: "max-fail-attempts", Type: "uint32"},
		{Name: "flaky-check-retry", Type: "uint32"},
		{Name: "compare-all", Type: "bool"},
		{Name: "schema-match", Type: "bool"},
		{Name: "mock-noise-detection", Type: "bool"},
		{Name: "mock-noise-strict", Type: "bool"},
		{Name: "schema-noise-detection", Type: "bool"},
		{Name: "schema-noise-strict", Type: "bool"},
		{Name: "strict-failure", Type: "bool"},
		{Name: "assert-dependencies", Type: "bool"},
		{Name: "update-test-mapping", Type: "bool"},
	},
	"agent": {
		{Name: "is-docker", Type: "bool"},
		{Name: "debug-file", Type: "bool"},
		{Name: "port", Type: "uint32"},
		{Name: "client-pid", Type: "uint32"},
		{Name: "client-pid-ns", Type: "string"},
		{Name: "client-log-file", Type: "string"},
		{Name: "token-file", Type: "string"},
		{Name: "teardown-progress-file", Type: "string"},
		{Name: "proxy-port", Type: "uint32"},
		{Name: "incoming-proxy-port", Type: "uint16"},
		{Name: "dns-port", Type: "uint32"},
		{Name: "enable-testing", Type: "bool"},
		{Name: "mode", Type: "string"},
		{Name: "sync", Type: "bool"},
		{Name: "disable-mapping", Type: "bool"},
		{Name: "enable-sampling", Type: "int"},
		{Name: "memory-limit", Type: "uint64"},
		{Name: "global-passthrough", Type: "bool"},
		{Name: "allow-egress", Type: "stringSlice"},
		{Name: "disable-handshake-hold", Type: "bool"},
		{Name: "capture-packets", Type: "bool"},
		{Name: "opportunistic-tls-intercept", Type: "bool"},
		{Name: "upstream-tls-verify", Type: "bool"},
		{Name: "upstream-tls-ca-cert", Type: "string"},
		{Name: "channel-binding-shim", Type: "bool"},
		{Name: "mock-mode", Type: "bool"},
		{Name: "record-requests", Type: "bool"},
		{Name: "settle-reads", Type: "bool"},
		{Name: "proven", Type: "bool"},
		{Name: "exact-view-verify", Type: "bool"},
		{Name: "keploy-internal", Type: "bool"},
		{Name: "docker-host", Type: "string"},
		{Name: "build-delay", Shorthand: "b", Type: "uint64"},
		{Name: "pass-through-ports", Type: "uintSlice"},
		{Name: "ca-java-home", Type: "string"},
		{Name: "max-memory-per-conn", Type: "uint64"},
		{Name: "queue-size", Type: "int"},
		{Name: "consumer-stall-grace", Type: "duration"},
		{Name: "half-close-grace", Type: "duration"},
	},
	"mock:record": {
		{Name: "command", Shorthand: "c", Type: "string"},
		{Name: "path", Shorthand: "p", Type: "string"},
		{Name: "name", Type: "string"},
		{Name: "cmd-type", Type: "string"},
		{Name: "container-name", Type: "string"},
		{Name: "from-container", Type: "string"},
		{Name: "network-name", Shorthand: "n", Type: "string"},
		{Name: "build-delay", Shorthand: "b", Type: "uint64"},
		{Name: "proxy-port", Type: "uint32"},
		{Name: "dns-port", Type: "uint32"},
		{Name: "pass-through-ports", Type: "uintSlice"},
		{Name: "local", Type: "bool"},
		{Name: "disable-handshake-hold", Type: "bool"},
		{Name: "record-timer", Type: "duration"},
		{Name: "record-requests", Type: "bool"},
		{Name: "ignore-static-assets", Type: "bool"},
	},
	"mock:replay": {
		{Name: "command", Shorthand: "c", Type: "string"},
		{Name: "path", Shorthand: "p", Type: "string"},
		{Name: "name", Type: "string"},
		{Name: "cmd-type", Type: "string"},
		{Name: "container-name", Type: "string"},
		{Name: "from-container", Type: "string"},
		{Name: "network-name", Shorthand: "n", Type: "string"},
		{Name: "build-delay", Shorthand: "b", Type: "uint64"},
		{Name: "proxy-port", Type: "uint32"},
		{Name: "dns-port", Type: "uint32"},
		{Name: "pass-through-ports", Type: "uintSlice"},
		{Name: "local", Type: "bool"},
		{Name: "disable-handshake-hold", Type: "bool"},
		{Name: "on-miss", Type: "string"},
		{Name: "strict", Type: "bool"},
		{Name: "emit-mock-events", Type: "bool"},
		{Name: "delay", Shorthand: "d", Type: "uint64"},
		{Name: "min-coverage", Type: "float64"},
		{Name: "coverage-report", Type: "string"},
		{Name: "run-only", Type: "stringArray"},
		{Name: "allow-egress", Type: "stringSlice"},
	},
	"report": {
		{Name: "test-sets", Shorthand: "t", Type: "stringSlice"},
		{Name: "path", Shorthand: "p", Type: "string"},
		{Name: "report-path", Shorthand: "r", Type: "string"},
		{Name: "full", Type: "bool"},
		{Name: "summary", Type: "bool"},
		{Name: "test-case", Type: "stringSlice"},
		{Name: "format", Type: "string"},
	},
	"diff": {
		{Name: "run1", Type: "string"},
		{Name: "run2", Type: "string"},
		{Name: "test-sets", Shorthand: "t", Type: "stringSlice"},
		{Name: "path", Shorthand: "p", Type: "string"},
	},
	"sanitize": {
		{Name: "test-sets", Shorthand: "t", Type: "stringSlice"},
		{Name: "path", Shorthand: "p", Type: "string"},
	},
	"config": {
		{Name: "path", Shorthand: "p", Type: "string"},
		{Name: "generate", Type: "bool"},
		{Name: "force", Type: "bool"},
	},
}

func buildCmdForCompatTest(t *testing.T, key string) (*cobra.Command, *CmdConfigurator) {
	t.Helper()
	cfg := config.New()
	c := NewCmdConfigurator(zap.NewNop(), cfg)
	var cmd *cobra.Command
	if strings.HasPrefix(key, "mock:") {
		mock := &cobra.Command{Use: "mock"}
		cmd = &cobra.Command{Use: strings.TrimPrefix(key, "mock:")}
		mock.AddCommand(cmd)
	} else {
		cmd = &cobra.Command{Use: key}
	}
	if err := c.AddFlags(cmd); err != nil {
		t.Fatalf("AddFlags(%s): %v", key, err)
	}
	return cmd, c
}

// TestReleasedV389FlagsAccepted is the permanent compatibility guard ensuring
// every CLI flag accepted by released v3.8.9 remains accepted with its old
// type and shorthand.
func TestReleasedV389FlagsAccepted(t *testing.T) {
	for key, flags := range releasedV389Flags {
		t.Run(key, func(t *testing.T) {
			cmd, _ := buildCmdForCompatTest(t, key)
			for _, want := range flags {
				f := cmd.Flags().Lookup(want.Name)
				if f == nil {
					f = cmd.PersistentFlags().Lookup(want.Name)
				}
				if f == nil {
					t.Errorf("%s: released v3.8.9 flag --%s is no longer registered", key, want.Name)
					continue
				}
				if want.Shorthand != "" && f.Shorthand != want.Shorthand {
					t.Errorf("%s: --%s shorthand=%q, want %q", key, want.Name, f.Shorthand, want.Shorthand)
				}
				if want.Type != "" && f.Value.Type() != want.Type {
					t.Errorf("%s: --%s type=%q, want %q", key, want.Name, f.Value.Type(), want.Type)
				}
			}
		})
	}
}

func TestRemovedFlagsHiddenFromHelpAndPreserveCompatEffects(t *testing.T) {
	hiddenByCmd := map[string][]string{
		"test": {
			"assert-dependencies", "compare-all", "fallBack-on-miss",
			"flaky-check-retry", "health-poll-timeout", "in-ci",
			"max-fail-attempts", "mock-noise-detection", "must-pass",
			"remove-unused-mocks", "schema-noise-detection", "strict-failure",
		},
		"record":      {"in-ci"},
		"agent":       {"proven", "settle-reads"},
		"mock:replay": {"strict", "run-only"},
	}
	for key, names := range hiddenByCmd {
		cmd, _ := buildCmdForCompatTest(t, key)
		help := cmd.Flags().FlagUsages()
		for _, name := range names {
			f := cmd.Flags().Lookup(name)
			if f == nil {
				t.Fatalf("%s: expected --%s registered", key, name)
			}
			if !f.Hidden {
				t.Errorf("%s: --%s must be hidden from --help", key, name)
			}
			if strings.Contains(help, "--"+name) {
				t.Errorf("%s: --%s leaked into FlagUsages() help text", key, name)
			}
		}
	}

	// Verify camelCase legacy aliases parse cleanly too.
	t.Run("camelCase aliases", func(t *testing.T) {
		cfg, _, err := deletedRun(t, "",
			"--healthPollTimeout=90s",
			"--removeUnusedMocks",
			"--fallBackOnMiss",
			"--inCi",
			"--compareAll",
			"--mockNoiseDetection",
			"--schemaNoiseDetection",
		)
		if err != nil {
			t.Fatalf("camelCase aliases failed: %v", err)
		}
		if cfg.Test.HealthPollTimeout != 90*time.Second {
			t.Fatalf("HealthPollTimeout=%v, want 90s", cfg.Test.HealthPollTimeout)
		}
	})

	// Verify --run-only and --strict on mock replay: --run-only preserved,
	// --strict ignored with single notice, exit error nil.
	t.Run("mock replay --run-only and --strict", func(t *testing.T) {
		original := NativeCommandSupported
		t.Cleanup(func() { NativeCommandSupported = original })
		RegisterNativeCommandSupport(func(string, string) bool { return true })
		viper.Reset()
		t.Cleanup(viper.Reset)

		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "keploy"), 0o755); err != nil {
			t.Fatal(err)
		}
		cfg := config.New()
		core, logs := observer.New(zap.WarnLevel)
		c := NewCmdConfigurator(zap.New(core), cfg)
		mock := &cobra.Command{Use: "mock"}
		cmd := &cobra.Command{Use: "replay"}
		mock.AddCommand(cmd)
		if err := c.AddFlags(cmd); err != nil {
			t.Fatalf("AddFlags: %v", err)
		}
		if err := cmd.ParseFlags([]string{"-c", "go test ./...", "-p", dir, "--strict", "--run-only", "TestCheckout", "--run-only", "TestRefund"}); err != nil {
			t.Fatalf("ParseFlags: %v", err)
		}
		cfg.Command, cfg.Path = "go test ./...", dir
		if err := c.ValidateFlags(context.Background(), cmd); err != nil {
			t.Fatalf("ValidateFlags: %v", err)
		}
		if len(cfg.Mock.RunOnly) != 2 || cfg.Mock.RunOnly[0] != "TestCheckout" || cfg.Mock.RunOnly[1] != "TestRefund" {
			t.Fatalf("Mock.RunOnly=%v, want [TestCheckout TestRefund]", cfg.Mock.RunOnly)
		}
		if cfg.Mock.Strict {
			t.Fatalf("Mock.Strict should be cleared after notice")
		}
		if len(logs.FilterMessageSnippet("deleted settings are ignored").All()) != 1 {
			t.Fatalf("expected 1 ignored notice for --strict, got %+v", logs.All())
		}
		if len(logs.FilterMessageSnippet("deprecated settings are still honored").All()) != 1 {
			t.Fatalf("expected 1 compat notice for --run-only, got %+v", logs.All())
		}
	})
}
