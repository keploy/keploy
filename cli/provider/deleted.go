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

// DeletedSetting is a setting the proven model deletes (design v14 U18). A
// row is deleted by the change that lands what replaces it; its flags are
// unknown flags, which the command refuses, and its keploy.yml keys are
// ignored, with one notice for all of them. Ignoring one never makes keploy
// looser: each deleted setting weakened matching, skipped tests, or changed
// nothing keploy reads.
type DeletedSetting struct {
	// Row is the U18 row, as the refusal and the notice name it.
	Row string
	// Flags are its flags, on whichever command has them.
	Flags []string
	// Keys are its keploy.yml keys, dotted ("test.fallBackOnMiss").
	Keys []string
	// EnvVars are explicit environment variable names to check in addition to
	// viper's KEPLOY_<KEY> mapping (for example KEPLOY_STRICT_MOCK_WINDOW).
	EnvVars []string
	// OldDefaults maps keploy.yml keys to the default values written by
	// pre-flip `keploy config --generate` (for example test.maxFailAttempts: 5,
	// test.healthPollTimeout: 3m, test.compareAll: false). A keploy.yml
	// carrying the generated pre-flip default stays silent, while an explicit
	// non-default value or environment override still warns.
	OldDefaults map[string][]string
	// WarnWhenFalse warns when a forced-true key is explicitly set to a
	// falsy value (for example strictMockWindow: false or
	// KEPLOY_STRICT_MOCK_WINDOW=0) instead of warning on non-zero values.
	WarnWhenFalse bool
	// Instead is what to do instead.
	Instead string
	// Ignore clears what the keys set in cfg, so nothing that still reads
	// them sees them, whether keploy.yml or the environment set them. A
	// row without one is read by nothing.
	Ignore func(cfg *config.Config)
}

var (
	deletedMu sync.RWMutex
	// deleted are the rows nothing reads (U18 "Read by nothing in a path
	// here", §1 rule 4); keploy's enterprise build adds its own
	// (RegisterDeletedSettings). The other rows are their own changes'.
	deleted = []DeletedSetting{
		{
			Row:     "read by nothing",
			Flags:   []string{"fallBack-on-miss", "in-ci"},
			Keys:    []string{"test.fallBackOnMiss", "fallBackOnMiss", "inCi"},
			Instead: "nothing reads it: remove it",
			Ignore: func(cfg *config.Config) {
				cfg.Test.FallBackOnMiss = false
				cfg.InCi = false
			},
		},
		{
			Row:   "proven-default flip",
			Flags: []string{"must-pass", "max-fail-attempts", "flaky-check-retry", "mock-noise-detection", "schema-noise-detection", "health-poll-timeout", "proven", "remove-unused-mocks"},
			Keys:  []string{"test.mustPass", "mustPass", "test.maxFailAttempts", "maxFailAttempts", "test.maxFlakyChecks", "maxFlakyChecks", "test.mockNoiseDetection", "mockNoiseDetection", "test.schemaNoiseDetection", "schemaNoiseDetection", "test.healthPollTimeout", "healthPollTimeout", "proven", "test.proven", "test.removeUnusedMocks", "removeUnusedMocks"},
			OldDefaults: map[string][]string{
				"test.maxFailAttempts":   {"5"},
				"maxFailAttempts":        {"5"},
				"test.maxFlakyChecks":    {"1"},
				"maxFlakyChecks":         {"1"},
				"test.healthPollTimeout": {"3m", "3m0s", "180s", "60s", "1m", "1m0s"},
				"healthPollTimeout":      {"3m", "3m0s", "180s", "60s", "1m", "1m0s"},
			},
			Instead: "exact serving with post-record learning is now the sole default mode; remove this deprecated key from keploy.yml",
			Ignore: func(cfg *config.Config) {
				cfg.Test.RemoveUnusedMocks = false
			},
		},
		{
			Row:     "proven-default flip (always on)",
			Flags:   []string{"compare-all", "strict-failure", "assert-dependencies"},
			Keys:    []string{"test.compareAll", "compareAll", "test.strictFailure", "strictFailure", "test.assertDependencies", "assertDependencies", "test.strictMockWindow", "strictMockWindow"},
			EnvVars: []string{"KEPLOY_STRICT_MOCK_WINDOW"},
			OldDefaults: map[string][]string{
				"test.compareAll": {"false", "0"},
				"compareAll":      {"false", "0"},
			},
			WarnWhenFalse: true,
			Instead:       "this check is always on in proven exact serving; remove this key/env override",
			Ignore: func(cfg *config.Config) {
				cfg.Test.CompareAll = true
				cfg.Test.StrictFailure = true
				cfg.Test.AssertDependencies = true
				cfg.Test.StrictMockWindow = true
			},
		},
		{
			Row:     "proven-default flip (mock replay)",
			Flags:   []string{"strict", "run-only"},
			Keys:    []string{"mock.strict", "mock.runOnly"},
			EnvVars: []string{"MOCK_STRICT", "MOCK_RUNONLY"},
			Instead: "keploy mock replay fails on every unanswered call by default; select tests with your own test command and remove this deprecated key",
			Ignore: func(cfg *config.Config) {
				cfg.Mock.Strict = false
				cfg.Mock.RunOnly = nil
			},
		},
	}
)

// RegisterDeletedSettings adds rows to the deleted settings every command
// checks (checkDeletedSettings).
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

// checkDeletedSettings refuses a deleted flag the user gave as an unknown flag
// and ignores the deleted keys keploy.yml or the environment (KEPLOY_<KEY>,
// viper's AutomaticEnv) sets, saying once which and what each row is. A key at
// its zero value or pre-flip generated default in keploy.yml sets nothing: an
// older keploy wrote its whole default config into keploy.yml, these keys among
// it, so that one is not said.
func (c *CmdConfigurator) checkDeletedSettings(cmd *cobra.Command) error {
	rows := deletedSettings()
	for _, row := range rows {
		for _, name := range row.Flags {
			if f := cmd.Flags().Lookup(name); f != nil && f.Changed {
				return fmt.Errorf("unknown flag: --%s: %s (%s)", name, row.Instead, row.Row)
			}
		}
	}
	var ignored []string
	for _, row := range rows {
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
			ignored = append(ignored, fmt.Sprintf("%s, from %s (%s; %s)", key, from, row.Row, row.Instead))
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
			ignored = append(ignored, fmt.Sprintf("%s, from the environment's %s (%s; %s)", env, env, row.Row, row.Instead))
		}
		if row.Ignore != nil {
			row.Ignore(c.cfg)
		}
	}
	if len(ignored) > 0 {
		c.logger.Warn("deleted settings are ignored",
			zap.Strings("ignored", ignored),
			zap.String("next_step", "remove them from keploy.yml, or unset them in the environment"))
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
