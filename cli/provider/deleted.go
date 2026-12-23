package provider

import (
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.keploy.io/server/v3/config"
	"go.uber.org/zap"
)

// DeletedFlagKind names the pflag type of a deprecated CLI flag kept registered
// (hidden from --help) so pipelines upgrading from v3.8.9/v3.13.23 do not fail
// with "unknown flag".
type DeletedFlagKind uint8

const (
	DeletedFlagBool DeletedFlagKind = iota
	DeletedFlagString
	DeletedFlagUint32
	DeletedFlagDuration
	DeletedFlagStringArray
)

// DeletedFlagSpec describes a removed CLI flag that remains registered hidden
// with its pre-flip type and default on Commands.
type DeletedFlagSpec struct {
	Name        string
	Commands    []string // e.g. "test", "record", "agent", "mock:replay"
	Kind        DeletedFlagKind
	DefaultBool bool
	DefaultStr  string
	DefaultU32  uint32
	DefaultDur  time.Duration
	Usage       string
}

// DeletedSetting is a setting the proven model retired (design v14 U18). Its
// CLI flags remain registered (hidden from --help) with their old types and
// defaults so existing pipelines do not abort with "unknown flag". By default
// a deleted setting is ignored with one notice; rows with KeepEffect set still
// take effect for backwards compatibility where ignoring them would change test
// selection or turn passing runs red.
type DeletedSetting struct {
	// Row is the U18 row, as the notice names it.
	Row string
	// Flags are its flags, on whichever command has them.
	Flags []string
	// FlagSpecs registers hidden flags with their exact pre-flip types and
	// defaults on the matching commands (RegisterDeletedFlagsForCommand).
	FlagSpecs []DeletedFlagSpec
	// Keys are its keploy.yml keys, dotted ("test.fallBackOnMiss").
	Keys []string
	// EnvVars are explicit environment variable names to check in addition to
	// viper's KEPLOY_<KEY> mapping (for example KEPLOY_STRICT_MOCK_WINDOW).
	EnvVars []string
	// OldDefaults maps keploy.yml keys to the default values written by
	// pre-flip `keploy config --generate` (for example test.maxFailAttempts: 5,
	// test.healthPollTimeout: 3m, test.compareAll: false). A keploy.yml
	// carrying the generated pre-flip default stays silent, while an explicit
	// non-default value, CLI flag, or environment override still warns.
	OldDefaults map[string][]string
	// WarnWhenFalse warns when a forced-true key is explicitly set to a
	// falsy value (for example strictMockWindow: false or
	// KEPLOY_STRICT_MOCK_WINDOW=0) instead of warning on non-zero values.
	WarnWhenFalse bool
	// KeepEffect marks compatibility settings whose pre-flip effect is kept
	// because ignoring them would change test selection or break slow-starting
	// apps (for example --run-only and --health-poll-timeout).
	KeepEffect bool
	// Instead is what to do instead.
	Instead string
	// Ignore clears what the keys set in cfg, so nothing that still reads
	// them sees them, whether keploy.yml or the environment set them. A
	// row without one is read by nothing or kept for compatibility.
	Ignore func(cfg *config.Config)
}

var (
	deletedMu sync.RWMutex
	// deleted are the rows retired by the proven-default flip; keploy's
	// enterprise build adds its own via RegisterDeletedSettings.
	deleted = []DeletedSetting{
		{
			Row:   "read by nothing",
			Flags: []string{"fallBack-on-miss", "in-ci"},
			FlagSpecs: []DeletedFlagSpec{
				{Name: "fallBack-on-miss", Commands: []string{"test"}, Kind: DeletedFlagBool, DefaultBool: false, Usage: "[DEPRECATED] Ignored; replay is always deterministic."},
				{Name: "in-ci", Commands: []string{"record", "test"}, Kind: DeletedFlagBool, DefaultBool: false, Usage: "[DEPRECATED] Ignored; CI is detected automatically."},
			},
			Keys:    []string{"test.fallBackOnMiss", "fallBackOnMiss", "inCi"},
			Instead: "nothing reads it: remove it",
			Ignore: func(cfg *config.Config) {
				cfg.Test.FallBackOnMiss = false
				cfg.InCi = false
			},
		},
		{
			Row:   "proven-default flip",
			Flags: []string{"mock-noise-detection", "schema-noise-detection", "proven", "settle-reads"},
			FlagSpecs: []DeletedFlagSpec{
				{Name: "mock-noise-detection", Commands: []string{"test"}, Kind: DeletedFlagBool, DefaultBool: false, Usage: "[DEPRECATED] Ignored; keploy record learns noise automatically."},
				{Name: "schema-noise-detection", Commands: []string{"test"}, Kind: DeletedFlagBool, DefaultBool: false, Usage: "[DEPRECATED] Ignored; keploy record learns noise automatically."},
				{Name: "proven", Commands: []string{"agent"}, Kind: DeletedFlagBool, DefaultBool: false, Usage: "[DEPRECATED] Internal compatibility flag; exact serving is always enabled."},
				{Name: "settle-reads", Commands: []string{"agent"}, Kind: DeletedFlagBool, DefaultBool: false, Usage: "[DEPRECATED] Internal compatibility flag; reads are always settled."},
			},
			Keys:    []string{"test.mockNoiseDetection", "mockNoiseDetection", "test.schemaNoiseDetection", "schemaNoiseDetection", "proven", "test.proven"},
			Instead: "exact serving with post-record learning is now the sole default mode; remove this deprecated setting",
		},
		{
			Row:   "proven-default flip (replay options compatibility)",
			Flags: []string{"must-pass", "max-fail-attempts", "flaky-check-retry", "remove-unused-mocks"},
			FlagSpecs: []DeletedFlagSpec{
				{Name: "must-pass", Commands: []string{"test"}, Kind: DeletedFlagBool, DefaultBool: false, Usage: "[DEPRECATED] Kept for backwards compatibility; removes failing testcases until passing."},
				{Name: "max-fail-attempts", Commands: []string{"test"}, Kind: DeletedFlagUint32, DefaultU32: 5, Usage: "[DEPRECATED] Kept for backwards compatibility; caps must-pass failure attempts."},
				{Name: "flaky-check-retry", Commands: []string{"test"}, Kind: DeletedFlagUint32, DefaultU32: 1, Usage: "[DEPRECATED] Kept for backwards compatibility; retries test sets to detect flakiness."},
				{Name: "remove-unused-mocks", Commands: []string{"test"}, Kind: DeletedFlagBool, DefaultBool: false, Usage: "[DEPRECATED] Kept for backwards compatibility; prunes unused mocks for passing test sets."},
			},
			Keys: []string{"test.mustPass", "mustPass", "test.maxFailAttempts", "maxFailAttempts", "test.maxFlakyChecks", "maxFlakyChecks", "test.removeUnusedMocks", "removeUnusedMocks"},
			OldDefaults: map[string][]string{
				"test.maxFailAttempts": {"5"},
				"maxFailAttempts":      {"5"},
				"test.maxFlakyChecks":  {"1"},
				"maxFlakyChecks":       {"1"},
			},
			KeepEffect: true,
			Instead:    "still honored for backwards compatibility with v3.8.9/v3.13.23 (Case 40g)",
		},
		{
			Row:   "proven-default flip (always on)",
			Flags: []string{"compare-all", "strict-failure", "assert-dependencies"},
			FlagSpecs: []DeletedFlagSpec{
				{Name: "compare-all", Commands: []string{"test"}, Kind: DeletedFlagBool, DefaultBool: false, Usage: "[DEPRECATED] Always enabled in exact serving."},
				{Name: "strict-failure", Commands: []string{"test"}, Kind: DeletedFlagBool, DefaultBool: false, Usage: "[DEPRECATED] Always enabled in exact serving."},
				{Name: "assert-dependencies", Commands: []string{"test"}, Kind: DeletedFlagBool, DefaultBool: false, Usage: "[DEPRECATED] Always enabled in exact serving."},
			},
			Keys:    []string{"test.compareAll", "compareAll", "test.strictFailure", "strictFailure", "test.assertDependencies", "assertDependencies", "test.strictMockWindow", "strictMockWindow"},
			EnvVars: []string{"KEPLOY_STRICT_MOCK_WINDOW"},
			OldDefaults: map[string][]string{
				"test.compareAll": {"false", "0"},
				"compareAll":      {"false", "0"},
			},
			WarnWhenFalse: true,
			Instead:       "this check is always on in proven exact serving; remove this key/flag/env override",
			Ignore: func(cfg *config.Config) {
				cfg.Test.CompareAll = true
				cfg.Test.StrictFailure = true
				cfg.Test.AssertDependencies = true
				cfg.Test.StrictMockWindow = true
			},
		},
		{
			Row:   "proven-default flip (mock replay)",
			Flags: []string{"strict"},
			FlagSpecs: []DeletedFlagSpec{
				{Name: "strict", Commands: []string{"mock:replay"}, Kind: DeletedFlagBool, DefaultBool: false, Usage: "[DEPRECATED] Always enabled; every unanswered call fails the replay."},
			},
			Keys:    []string{"mock.strict"},
			EnvVars: []string{"MOCK_STRICT"},
			Instead: "keploy mock replay fails on every unanswered call by default; remove this deprecated setting",
			Ignore: func(cfg *config.Config) {
				cfg.Mock.Strict = false
			},
		},
		{
			Row:   "proven-default flip (readiness compatibility)",
			Flags: []string{"health-poll-timeout"},
			FlagSpecs: []DeletedFlagSpec{
				{Name: "health-poll-timeout", Commands: []string{"test"}, Kind: DeletedFlagDuration, DefaultDur: config.DefaultHealthPollTimeout, Usage: "[DEPRECATED] Readiness poll ceiling kept for backwards compatibility."},
			},
			Keys: []string{"test.healthPollTimeout", "healthPollTimeout"},
			OldDefaults: map[string][]string{
				"test.healthPollTimeout": {"3m", "3m0s", "180s", "60s", "1m", "1m0s"},
				"healthPollTimeout":      {"3m", "3m0s", "180s", "60s", "1m", "1m0s"},
			},
			KeepEffect: true,
			Instead:    "still honored for backwards compatibility; exact serving waits on the app's readiness event by default",
		},
		{
			Row:   "proven-default flip (mock replay selection compatibility)",
			Flags: []string{"run-only"},
			FlagSpecs: []DeletedFlagSpec{
				{Name: "run-only", Commands: []string{"mock:replay"}, Kind: DeletedFlagStringArray, Usage: "[DEPRECATED] Test filter kept for backwards compatibility; prefer filtering via your test command."},
			},
			Keys:       []string{"mock.runOnly"},
			EnvVars:    []string{"MOCK_RUNONLY"},
			KeepEffect: true,
			Instead:    "still honored for backwards compatibility; prefer selecting tests with your own test command",
		},
	}
)

// RegisterDeletedSettings adds rows to the deleted settings every command
// registers (RegisterDeletedFlagsForCommand) and checks (checkDeletedSettings).
func RegisterDeletedSettings(rows ...DeletedSetting) {
	deletedMu.Lock()
	defer deletedMu.Unlock()
	deleted = append(deleted, rows...)
}

func deletedSettings() []DeletedSetting {
	deletedMu.RLock()
	defer deletedMu.RUnlock()
	return append([]DeletedSetting(nil), deleted...)
}

func deletedCommandKey(cmd *cobra.Command) string {
	if cmd == nil {
		return ""
	}
	if cmd.Parent() != nil && cmd.Parent().Name() == "mock" {
		return "mock:" + cmd.Name()
	}
	return cmd.Name()
}

// RegisterDeletedFlagsForCommand registers all hidden compatibility flags from
// built-in and enterprise-registered DeletedSetting rows that target cmd.
func RegisterDeletedFlagsForCommand(cmd *cobra.Command) {
	key := deletedCommandKey(cmd)
	if key == "" {
		return
	}
	for _, row := range deletedSettings() {
		for _, spec := range row.FlagSpecs {
			matched := false
			for _, c := range spec.Commands {
				if c == key {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
			if cmd.Flags().Lookup(spec.Name) != nil {
				continue
			}
			switch spec.Kind {
			case DeletedFlagBool:
				cmd.Flags().Bool(spec.Name, spec.DefaultBool, spec.Usage)
			case DeletedFlagString:
				cmd.Flags().String(spec.Name, spec.DefaultStr, spec.Usage)
			case DeletedFlagUint32:
				cmd.Flags().Uint32(spec.Name, spec.DefaultU32, spec.Usage)
			case DeletedFlagDuration:
				cmd.Flags().Duration(spec.Name, spec.DefaultDur, spec.Usage)
			case DeletedFlagStringArray:
				cmd.Flags().StringArray(spec.Name, nil, spec.Usage)
			}
			_ = cmd.Flags().MarkHidden(spec.Name)
		}
	}
}

func rowFlagNames(row DeletedSetting) []string {
	seen := make(map[string]struct{}, len(row.Flags)+len(row.FlagSpecs))
	out := make([]string, 0, len(row.Flags)+len(row.FlagSpecs))
	for _, name := range row.Flags {
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	for _, spec := range row.FlagSpecs {
		if _, ok := seen[spec.Name]; ok {
			continue
		}
		seen[spec.Name] = struct{}{}
		out = append(out, spec.Name)
	}
	return out
}

// checkDeletedSettings inspects deprecated CLI flags, keploy.yml keys, and
// environment variables (KEPLOY_<KEY>, viper's AutomaticEnv). Retired settings
// are cleared and reported in one "deleted settings are ignored" warning;
// KeepEffect settings remain active and are reported in one compatibility
// notice. A keploy.yml key at its zero value or pre-flip generated default
// stays silent.
func (c *CmdConfigurator) checkDeletedSettings(cmd *cobra.Command) error {
	rows := deletedSettings()
	var ignored []string
	var kept []string
	recordNotice := func(row DeletedSetting, msg string) {
		if row.KeepEffect {
			kept = append(kept, msg)
		} else {
			ignored = append(ignored, msg)
		}
	}
	for _, row := range rows {
		if cmd != nil {
			for _, name := range rowFlagNames(row) {
				f := cmd.Flags().Lookup(name)
				if f == nil || !f.Changed {
					continue
				}
				recordNotice(row, fmt.Sprintf("--%s, from the command line (%s; %s)", name, row.Row, row.Instead))
			}
		}
		for _, key := range row.Keys {
			env := "KEPLOY_" + strings.ToUpper(key)
			envVal, inEnv := os.LookupEnv(env)
			if !viper.InConfig(key) && !inEnv {
				continue
			}
			var val interface{}
			if inEnv {
				val = envVal
			} else {
				val = viper.Get(key)
			}
			if !inEnv && isOldDefault(row.OldDefaults, key, val) {
				continue
			}
			if row.WarnWhenFalse {
				if !zeroSetting(val) {
					continue
				}
			} else if zeroSetting(val) {
				continue
			}
			from := "keploy.yml"
			if inEnv {
				from = "the environment's " + env
			}
			recordNotice(row, fmt.Sprintf("%s, from %s (%s; %s)", key, from, row.Row, row.Instead))
		}
		for _, env := range row.EnvVars {
			envVal, inEnv := os.LookupEnv(env)
			if !inEnv {
				continue
			}
			if row.WarnWhenFalse {
				if !zeroSetting(envVal) {
					continue
				}
			} else if zeroSetting(envVal) {
				continue
			}
			recordNotice(row, fmt.Sprintf("%s, from the environment's %s (%s; %s)", env, env, row.Row, row.Instead))
		}
		if row.Ignore != nil && !row.KeepEffect {
			row.Ignore(c.cfg)
		}
	}
	if len(ignored) > 0 {
		c.logger.Warn("deleted settings are ignored",
			zap.Strings("ignored", ignored),
			zap.String("next_step", "remove them from the command line, keploy.yml, or the environment"))
	}
	if len(kept) > 0 {
		c.logger.Warn("deprecated settings are still honored for compatibility",
			zap.Strings("deprecated", kept),
			zap.String("next_step", "migrate away from these deprecated settings when convenient"))
	}
	return nil
}

// isOldDefault reports whether v matches a pre-flip generated default value
// registered for key, so an unmodified pre-v3.6.62 keploy.yml stays silent.
func isOldDefault(oldDefaults map[string][]string, key string, v interface{}) bool {
	if len(oldDefaults) == 0 {
		return false
	}
	defaults, ok := oldDefaults[key]
	if !ok || len(defaults) == 0 {
		return false
	}
	raw := strings.ToLower(strings.TrimSpace(fmt.Sprintf("%v", v)))
	var durVal time.Duration
	durOK := false
	if d, ok := v.(time.Duration); ok {
		durVal, durOK = d, true
	} else if d, err := time.ParseDuration(raw); err == nil {
		durVal, durOK = d, true
	}
	for _, def := range defaults {
		normDef := strings.ToLower(strings.TrimSpace(def))
		if raw == normDef {
			return true
		}
		if durOK {
			if dd, err := time.ParseDuration(normDef); err == nil && durVal == dd {
				return true
			}
		}
	}
	return false
}

// zeroSetting reports whether v, a setting's value, is its zero value: unset,
// false, 0, empty, or such a value as the environment spells it.
func zeroSetting(v interface{}) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "", "false", "0", "no", "off":
			return true
		}
		return false
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice, reflect.Map, reflect.Array:
		return rv.Len() == 0
	}
	return rv.IsZero()
}
