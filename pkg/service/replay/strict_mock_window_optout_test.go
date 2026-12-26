package replay

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/config/loader"
	"go.keploy.io/server/v3/pkg/models"
	httpclient "go.keploy.io/server/v3/pkg/platform/http"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const (
	wantStrictMockWindowOptOutNotice    = "strictMockWindow is off in your keploy.yml, so Keploy matches this set as before. Remove the line to get exact matching."
	wantStrictMockWindowEnvOptOutNotice = "KEPLOY_STRICT_MOCK_WINDOW=0 is set, so Keploy matches this set as before. Unset it to get exact matching."
)

func loadConfigViaLoader(t *testing.T, baseYAML, overrideYAML string) *config.Config {
	t.Helper()
	dir := t.TempDir()
	basePath := filepath.Join(dir, "keploy.yml")
	if err := os.WriteFile(basePath, []byte(baseYAML), 0o600); err != nil {
		t.Fatalf("write keploy.yml: %v", err)
	}
	v := viper.New()
	v.SetConfigType("yml")
	files := loader.New(v)
	if err := files.Read(basePath); err != nil {
		t.Fatalf("files.Read: %v", err)
	}
	if overrideYAML != "" {
		ovPath := filepath.Join(dir, "override.keploy.yml")
		if err := os.WriteFile(ovPath, []byte(overrideYAML), 0o600); err != nil {
			t.Fatalf("write override.keploy.yml: %v", err)
		}
		if err := files.Merge(ovPath); err != nil {
			t.Fatalf("files.Merge: %v", err)
		}
	}
	cfg := config.New()
	if err := files.Unmarshal(cfg); err != nil {
		t.Fatalf("files.Unmarshal: %v", err)
	}
	return cfg
}

func newStrictWindowTestReplayer(cfg *config.Config) (*Replayer, *observer.ObservedLogs, *stubExactProber) {
	core, logs := observer.New(zap.InfoLevel)
	prober := &stubExactProber{supported: true, version: "v3.13.24"}
	r := &Replayer{
		logger:          zap.New(core),
		config:          cfg,
		instrument:      true,
		instrumentation: prober,
	}
	return r, logs, prober
}

func TestStrictMockWindowOptOut_RespectsExplicitConfigAndEnvOnly(t *testing.T) {
	t.Run("written strictMockWindow false in keploy.yml runs legacy path with once-per-run notice", func(t *testing.T) {
		t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "")
		cfg := loadConfigViaLoader(t, "test:\n  strictMockWindow: false\n", "")
		r, logs, prober := newStrictWindowTestReplayer(cfg)

		r.resetExactRunNotice()
		r.resetExactForSet()
		if err := r.resolveExactServingForSet(context.Background(), "test-set-0", nil); err != nil {
			t.Fatalf("resolveExactServingForSet(test-set-0) err = %v", err)
		}
		if r.exactMatchingForSet() {
			t.Fatal("exactMatchingForSet = true, want false when keploy.yml sets strictMockWindow: false")
		}
		if r.exactServing() {
			t.Fatal("exactServing = true, want false when keploy.yml sets strictMockWindow: false")
		}
		if r.strictMockWindow() {
			t.Fatal("strictMockWindow = true, want false when keploy.yml sets strictMockWindow: false")
		}
		if prober.probes != 0 {
			t.Fatalf("prober.probes = %d, want 0 when opted out via strictMockWindow: false", prober.probes)
		}
		if got := r.exactLegacyWarning(); got != wantStrictMockWindowOptOutNotice {
			t.Fatalf("set 0 exactLegacyWarning = %q, want %q", got, wantStrictMockWindowOptOutNotice)
		}
		entries := logs.FilterMessage(wantStrictMockWindowOptOutNotice).All()
		if len(entries) != 1 || entries[0].Level != zap.WarnLevel {
			t.Fatalf("want 1 WARN notice, got %d entries: %+v", len(entries), entries)
		}

		// Second set in the same run stays on legacy path with no duplicate notice.
		r.resetExactForSet()
		if err := r.resolveExactServingForSet(context.Background(), "test-set-1", nil); err != nil {
			t.Fatalf("resolveExactServingForSet(test-set-1) err = %v", err)
		}
		if r.exactMatchingForSet() {
			t.Fatal("set 1 exactMatchingForSet = true, want false")
		}
		if got := r.exactLegacyWarning(); got != "" {
			t.Fatalf("set 1 exactLegacyWarning = %q, want empty (once per run)", got)
		}
		if got := len(logs.FilterMessage(wantStrictMockWindowOptOutNotice).All()); got != 1 {
			t.Fatalf("want 1 WARN notice across run, got %d", got)
		}

		// New run resets the latch and emits the notice once again.
		r.resetExactRunNotice()
		r.resetExactForSet()
		if err := r.resolveExactServingForSet(context.Background(), "test-set-2", nil); err != nil {
			t.Fatalf("resolveExactServingForSet(test-set-2) err = %v", err)
		}
		if got := r.exactLegacyWarning(); got != wantStrictMockWindowOptOutNotice {
			t.Fatalf("new run exactLegacyWarning = %q, want %q", got, wantStrictMockWindowOptOutNotice)
		}
		if got := len(logs.FilterMessage(wantStrictMockWindowOptOutNotice).All()); got != 2 {
			t.Fatalf("want 2 WARN notices across 2 runs, got %d", got)
		}
	})

	t.Run("key missing in keploy.yml stays strict with no notice", func(t *testing.T) {
		t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "")
		cfg := loadConfigViaLoader(t, "test:\n  delay: 5\n", "")
		r, logs, _ := newStrictWindowTestReplayer(cfg)

		r.resetExactRunNotice()
		r.resetExactForSet()
		if err := r.resolveExactServingForSet(context.Background(), "test-set-0", nil); err != nil {
			t.Fatalf("resolveExactServingForSet err = %v", err)
		}
		if !r.exactMatchingForSet() {
			t.Fatal("exactMatchingForSet = false, want true when strictMockWindow key is omitted")
		}
		if !r.exactServing() {
			t.Fatal("exactServing = false, want true when strictMockWindow key is omitted")
		}
		if !r.strictMockWindow() {
			t.Fatal("strictMockWindow = false, want true when strictMockWindow key is omitted")
		}
		if got := r.exactLegacyWarning(); got != "" {
			t.Fatalf("exactLegacyWarning = %q, want empty", got)
		}
		if got := len(logs.FilterMessage(wantStrictMockWindowOptOutNotice).All()); got != 0 {
			t.Fatalf("want 0 notices, got %d", got)
		}
	})

	t.Run("override config flipping strictMockWindow true and false", func(t *testing.T) {
		t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "")
		// Base false overridden to true -> strict.
		cfgStrict := loadConfigViaLoader(t, "test:\n  strictMockWindow: false\n", "test:\n  strictMockWindow: true\n")
		rStrict, logsStrict, _ := newStrictWindowTestReplayer(cfgStrict)
		rStrict.resetExactRunNotice()
		rStrict.resetExactForSet()
		if err := rStrict.resolveExactServingForSet(context.Background(), "set-override-true", nil); err != nil {
			t.Fatalf("resolveExactServingForSet err = %v", err)
		}
		if !rStrict.exactMatchingForSet() {
			t.Fatal("override true: exactMatchingForSet = false, want true")
		}
		if got := len(logsStrict.FilterMessage(wantStrictMockWindowOptOutNotice).All()); got != 0 {
			t.Fatalf("override true: want 0 notices, got %d", got)
		}

		// Base omits key, override sets false -> legacy + notice.
		cfgOff := loadConfigViaLoader(t, "test:\n  delay: 5\n", "test:\n  strictMockWindow: false\n")
		rOff, logsOff, _ := newStrictWindowTestReplayer(cfgOff)
		rOff.resetExactRunNotice()
		rOff.resetExactForSet()
		if err := rOff.resolveExactServingForSet(context.Background(), "set-override-false", nil); err != nil {
			t.Fatalf("resolveExactServingForSet err = %v", err)
		}
		if rOff.exactMatchingForSet() {
			t.Fatal("override false: exactMatchingForSet = true, want false")
		}
		if got := len(logsOff.FilterMessage(wantStrictMockWindowOptOutNotice).All()); got != 1 {
			t.Fatalf("override false: want 1 notice, got %d", got)
		}
	})

	t.Run("config built in Go code with zero-value StrictMockWindow stays strict", func(t *testing.T) {
		t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "")
		// Mirrors k8s-proxy building config.Config{} in code without setting StrictMockWindow.
		cfg := &config.Config{}
		if cfg.Test.StrictMockWindow {
			t.Fatal("precondition: zero-value StrictMockWindow must be false")
		}
		r, logs, _ := newStrictWindowTestReplayer(cfg)

		r.resetExactRunNotice()
		r.resetExactForSet()
		if err := r.resolveExactServingForSet(context.Background(), "test-set-k8s", nil); err != nil {
			t.Fatalf("resolveExactServingForSet err = %v", err)
		}
		if !r.exactMatchingForSet() {
			t.Fatal("Go zero-value config.Config{}: exactMatchingForSet = false, want true (strict)")
		}
		if !r.exactServing() {
			t.Fatal("Go zero-value config.Config{}: exactServing = false, want true (strict)")
		}
		if !r.strictMockWindow() {
			t.Fatal("Go zero-value config.Config{}: strictMockWindow = false, want true (strict)")
		}
		if got := r.exactLegacyWarning(); got != "" {
			t.Fatalf("Go zero-value config.Config{}: exactLegacyWarning = %q, want empty", got)
		}
		if got := len(logs.FilterMessage(wantStrictMockWindowOptOutNotice).All()); got != 0 {
			t.Fatalf("Go zero-value config.Config{}: want 0 notices, got %d", got)
		}
	})

	t.Run("KEPLOY_STRICT_MOCK_WINDOW=0 opts out to legacy path with once-per-run notice", func(t *testing.T) {
		t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "0")
		cfg := loadConfigViaLoader(t, "test:\n  strictMockWindow: true\n", "")
		r, logs, prober := newStrictWindowTestReplayer(cfg)

		r.resetExactRunNotice()
		r.resetExactForSet()
		if err := r.resolveExactServingForSet(context.Background(), "test-set-env-0", nil); err != nil {
			t.Fatalf("resolveExactServingForSet err = %v", err)
		}
		if r.exactMatchingForSet() {
			t.Fatal("KEPLOY_STRICT_MOCK_WINDOW=0: exactMatchingForSet = true, want false")
		}
		if r.exactServing() {
			t.Fatal("KEPLOY_STRICT_MOCK_WINDOW=0: exactServing = true, want false")
		}
		if r.strictMockWindow() {
			t.Fatal("KEPLOY_STRICT_MOCK_WINDOW=0: strictMockWindow = true, want false")
		}
		if prober.probes != 0 {
			t.Fatalf("KEPLOY_STRICT_MOCK_WINDOW=0: prober.probes = %d, want 0", prober.probes)
		}
		if got := r.exactLegacyWarning(); got != wantStrictMockWindowEnvOptOutNotice {
			t.Fatalf("KEPLOY_STRICT_MOCK_WINDOW=0: exactLegacyWarning = %q, want %q", got, wantStrictMockWindowEnvOptOutNotice)
		}
		if got := len(logs.FilterMessage(wantStrictMockWindowEnvOptOutNotice).All()); got != 1 {
			t.Fatalf("KEPLOY_STRICT_MOCK_WINDOW=0: want 1 env notice, got %d", got)
		}
	})

	t.Run("KEPLOY_STRICT_MOCK_WINDOW=1 overrides keploy.yml strictMockWindow false and stays strict", func(t *testing.T) {
		t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "1")
		cfg := loadConfigViaLoader(t, "test:\n  strictMockWindow: false\n", "")
		r, logs, _ := newStrictWindowTestReplayer(cfg)

		r.resetExactRunNotice()
		r.resetExactForSet()
		if err := r.resolveExactServingForSet(context.Background(), "test-set-env-1", nil); err != nil {
			t.Fatalf("resolveExactServingForSet err = %v", err)
		}
		if !r.exactMatchingForSet() {
			t.Fatal("KEPLOY_STRICT_MOCK_WINDOW=1: exactMatchingForSet = false, want true (env wins over yml)")
		}
		if !r.exactServing() {
			t.Fatal("KEPLOY_STRICT_MOCK_WINDOW=1: exactServing = false, want true")
		}
		if !r.strictMockWindow() {
			t.Fatal("KEPLOY_STRICT_MOCK_WINDOW=1: strictMockWindow = false, want true (env wins over yml)")
		}
		if got := r.exactLegacyWarning(); got != "" {
			t.Fatalf("KEPLOY_STRICT_MOCK_WINDOW=1: exactLegacyWarning = %q, want empty", got)
		}
		if got := len(logs.FilterMessage(wantStrictMockWindowOptOutNotice).All()); got != 0 {
			t.Fatalf("KEPLOY_STRICT_MOCK_WINDOW=1: want 0 notices, got %d", got)
		}
	})
}

// TestRunTestSet_StrictMockWindowOptOut_PassesAgainstCurrentAgent verifies
// end-to-end RunTestSet and compose agent-replacement recovery against a
// current agent advertising X-Keploy-Exact-Serving on both /agent/health and
// StoreMocks: explicit strictMockWindow: false and KEPLOY_STRICT_MOCK_WINDOW=0
// must NOT stop with ErrExactServingAgentMismatch, must pass on the legacy path
// with Exact == nil in UpdateMockParams, and must record the once-per-run
// notice in TestReport.CaptureWarnings.
func TestRunTestSet_StrictMockWindowOptOut_PassesAgainstCurrentAgent(t *testing.T) {
	cases := []struct {
		name       string
		envVal     string
		explicit   bool
		wantNotice string
	}{
		{
			name:       "keploy.yml strictMockWindow false",
			envVal:     "",
			explicit:   true,
			wantNotice: wantStrictMockWindowOptOutNotice,
		},
		{
			name:       "KEPLOY_STRICT_MOCK_WINDOW=0",
			envVal:     "0",
			explicit:   false,
			wantNotice: wantStrictMockWindowEnvOptOutNotice,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", tc.envVal)
			cap := &wireCapture{
				advertise:     true,
				storeMocksAck: true,
				version:       "v3.13.24",
			}
			srv := httptest.NewServer(cap.handler())
			defer srv.Close()

			h := newPartialRunHarness(t, 1, 0)
			h.replayer.config.CommandType = string(utils.Native)
			h.replayer.config.Agent.AgentURI = srv.URL + "/agent"
			if tc.explicit {
				h.replayer.config.Test.StrictMockWindow = false
				h.replayer.config.Test.StrictMockWindowExplicitOff = true
			} else {
				h.replayer.config.Test.StrictMockWindow = true
				h.replayer.config.Test.StrictMockWindowExplicitOff = false
			}
			client := httpclient.New(zap.NewNop(), nil, h.replayer.config)
			h.replayer.instrumentation = &wireAgentInstr{prInstr: h.instr, client: client}
			h.replayer.resetExactRunNotice()

			ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
			defer cancel()
			status, err := h.replayer.RunTestSet(ctx, "test-set-optout", "run-1", false)
			if err != nil || status != models.TestSetStatusPassed {
				t.Fatalf("RunTestSet = (%s, %v), want (PASSED, nil)", status, err)
			}
			if h.replayer.exactMatchingForSet() {
				t.Fatal("exactMatchingForSet = true, want false")
			}

			cap.mu.Lock()
			healthCalls := cap.healthCalls
			params := append([]models.MockFilterParams(nil), cap.filterParams...)
			cap.mu.Unlock()
			if healthCalls != 1 {
				t.Fatalf("healthCalls = %d, want 1 (agent readiness check only, no extra exact probe)", healthCalls)
			}
			for i, p := range params {
				if p.Exact != nil {
					t.Fatalf("filterParams[%d].Exact != nil on legacy opt-out path", i)
				}
				if p.StrictMockWindow {
					t.Fatalf("filterParams[%d].StrictMockWindow = true, want false on legacy opt-out path", i)
				}
			}

			if h.report == nil || h.report.report == nil {
				t.Fatal("report was not written for opted-out test set")
			}
			found := false
			for _, w := range h.report.report.CaptureWarnings {
				if w == tc.wantNotice {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("CaptureWarnings = %v, want %q", h.report.report.CaptureWarnings, tc.wantNotice)
			}

			// Verify compose agent-replacement path (replay.go:10526) also allows
			// StoreMocks exact ack when opted out instead of failing with mismatch.
			cap.mu.Lock()
			cap.loadedMocks = 0
			cap.mu.Unlock()
			filtered := []*models.Mock{{Name: "mock-optout-1", Kind: models.HTTP}}
			if err := h.replayer.ensureAgentHoldsStoredMocks(ctx, "run-1", "test-set-optout", models.OutgoingOptions{}, filtered, nil, models.NewConsumedHistory(0), false, []*models.TestCase{{Name: "tc-1"}}); err != nil {
				t.Fatalf("ensureAgentHoldsStoredMocks while opted out err = %v, want nil", err)
			}
		})
	}
}
