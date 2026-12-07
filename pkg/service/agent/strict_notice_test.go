package agent

// Tests for how the agent reports strict mock-window mode in its log
// (keploy/enterprise#3683): strict is the default, so a run must not print an
// INFO notice about it; the state stays visible in a --debug log.

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

const (
	strictOnMsg      = "strict mock-window containment is on"
	strictPerTestMsg = "strict mock window active for test" // enterprise CI greps this text
)

// sendKeployTestCalls sends the filter updates keploy test sends for a test
// set of two tests: one wide staging call, then one call per test window.
func sendKeployTestCalls(t *testing.T, a *Agent, strict, exactStaging bool) {
	t.Helper()
	base := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	calls := []models.MockFilterParams{
		{AfterTime: models.BaseTime, BeforeTime: time.Now()},
		{AfterTime: base, BeforeTime: base.Add(time.Second)},
		{AfterTime: base.Add(2 * time.Second), BeforeTime: base.Add(3 * time.Second)},
	}
	for i, p := range calls {
		p.StrictMockWindow = strict
		p.ExactStaging = exactStaging
		if err := a.UpdateMockParams(context.Background(), p); err != nil {
			t.Fatalf("filter update %d: %v", i, err)
		}
	}
}

func TestStrictMockWindowIsNotAnInfoNotice(t *testing.T) {
	if pkg.IsStrictMockWindow(false) || !pkg.IsStrictMockWindow(true) {
		t.Fatal("KEPLOY_STRICT_MOCK_WINDOW is set in this test's environment, which decides strict mode " +
			"for the whole process: unset it to run this test")
	}
	cases := []struct {
		name         string
		strict       bool
		exactStaging bool
		wantOn       int // "strict mock-window containment is on": once per agent process
		wantPerTest  int // one per filter update
	}{
		{name: "strict on, the default", strict: true, wantOn: 1, wantPerTest: 3},
		{name: "strict on, keploy mock replay's staging", strict: true, exactStaging: true},
		{name: "strict off", strict: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.DebugLevel)
			a := residentAgent(&pacingProxy{}, nil, nil)
			a.logger = zap.New(core)

			sendKeployTestCalls(t, a, tc.strict, tc.exactStaging)

			for _, e := range logs.All() {
				if e.Level < zapcore.InfoLevel {
					continue
				}
				m := strings.ToLower(e.Message)
				if strings.Contains(m, "strict") || strings.Contains(m, "containment") {
					t.Errorf("%s entry about strict mode %q: strict is the default, so it must not "+
						"show in a normal run's output", e.Level, e.Message)
				}
			}
			on := logs.FilterMessage(strictOnMsg).All()
			if len(on) != tc.wantOn {
				t.Errorf("%q logged %d times, want %d", strictOnMsg, len(on), tc.wantOn)
			}
			for _, e := range on {
				if e.Level != zapcore.DebugLevel {
					t.Errorf("%q logged at %s, want debug", strictOnMsg, e.Level)
				}
				if got := e.ContextMap()["opt_out_config"]; got != "test.strictMockWindow: false" {
					t.Errorf("%q opt_out_config = %v, want the config key", strictOnMsg, got)
				}
				// Strict came from the per-call flag; the env var is unset.
				if got := e.ContextMap()["viaPerCallFlag"]; got != true {
					t.Errorf("%q viaPerCallFlag = %v, want true", strictOnMsg, got)
				}
				if got := e.ContextMap()["viaEnvOverride"]; got != false {
					t.Errorf("%q viaEnvOverride = %v, want false", strictOnMsg, got)
				}
			}
			if got := logs.FilterMessage(strictPerTestMsg).FilterLevelExact(zapcore.DebugLevel).Len(); got != tc.wantPerTest {
				t.Errorf("%q at debug logged %d times, want %d", strictPerTestMsg, got, tc.wantPerTest)
			}
		})
	}
}
