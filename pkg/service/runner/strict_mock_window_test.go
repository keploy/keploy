package integration

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/config/loader"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type captureParamsInstrumentation struct {
	sent []models.MockFilterParams
}

func (c *captureParamsInstrumentation) Setup(context.Context, string, models.SetupOptions) error {
	return nil
}

func (c *captureParamsInstrumentation) MockOutgoing(context.Context, models.OutgoingOptions) error {
	return nil
}

func (c *captureParamsInstrumentation) StoreMocks(context.Context, []*models.Mock, []*models.Mock) error {
	return nil
}

func (c *captureParamsInstrumentation) UpdateMockParams(_ context.Context, params models.MockFilterParams) error {
	c.sent = append(c.sent, params)
	return nil
}

func (c *captureParamsInstrumentation) NotifyGracefulShutdown(context.Context) error {
	return nil
}

func (c *captureParamsInstrumentation) MakeAgentReadyForDockerCompose(context.Context) error {
	return nil
}

func (c *captureParamsInstrumentation) GetConsumedMocks(context.Context) ([]models.MockState, error) {
	return nil, nil
}

func (c *captureParamsInstrumentation) WatchAgentStart(context.Context) <-chan error {
	return nil
}

func TestRunner_StrictMockWindowRespectsExplicitOptOutAndEnv(t *testing.T) {
	t.Run("nil and zero-value config stay strict", func(t *testing.T) {
		t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "")
		if !(&Runner{}).strictMockWindow() {
			t.Fatal("nil config strictMockWindow = false, want true")
		}
		if !(&Runner{config: &config.Config{}}).strictMockWindow() {
			t.Fatal("zero-value Config{} strictMockWindow = false, want true")
		}
	})

	t.Run("explicit strictMockWindow false opts out", func(t *testing.T) {
		t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "")
		cfg := &config.Config{}
		cfg.Test.StrictMockWindow = false
		cfg.Test.StrictMockWindowExplicitOff = true
		if (&Runner{config: cfg}).strictMockWindow() {
			t.Fatal("explicit false strictMockWindow = true, want false")
		}
	})

	t.Run("KEPLOY_STRICT_MOCK_WINDOW=0 opts out over true config", func(t *testing.T) {
		t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "0")
		cfg := &config.Config{}
		cfg.Test.StrictMockWindow = true
		if (&Runner{config: cfg}).strictMockWindow() {
			t.Fatal("KEPLOY_STRICT_MOCK_WINDOW=0 strictMockWindow = true, want false")
		}
	})

	t.Run("KEPLOY_STRICT_MOCK_WINDOW=1 overrides explicit false", func(t *testing.T) {
		t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "1")
		cfg := &config.Config{}
		cfg.Test.StrictMockWindow = false
		cfg.Test.StrictMockWindowExplicitOff = true
		if !(&Runner{config: cfg}).strictMockWindow() {
			t.Fatal("KEPLOY_STRICT_MOCK_WINDOW=1 strictMockWindow = false, want true")
		}
	})

	t.Run("explicit false loaded via loader survives JSON config clone", func(t *testing.T) {
		t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "")
		dir := t.TempDir()
		yml := filepath.Join(dir, "keploy.yml")
		if err := os.WriteFile(yml, []byte("test:\n  strictMockWindow: false\n"), 0o600); err != nil {
			t.Fatalf("write keploy.yml: %v", err)
		}
		v := viper.New()
		v.SetConfigType("yml")
		files := loader.New(v)
		if err := files.Read(yml); err != nil {
			t.Fatalf("files.Read: %v", err)
		}
		cfg := config.New()
		if err := files.Unmarshal(cfg); err != nil {
			t.Fatalf("files.Unmarshal: %v", err)
		}
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		var cloned config.Config
		if err := json.Unmarshal(raw, &cloned); err != nil {
			t.Fatalf("json.Unmarshal: %v", err)
		}
		if (&Runner{config: &cloned}).strictMockWindow() {
			t.Fatal("JSON-cloned config strictMockWindow = true, want false")
		}
	})
}

func TestRunner_SendPerTestParamsHonorsOptOutForExactMatchingAndNotice(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	cases := []struct {
		name            string
		envVal          string
		cfg             *config.Config
		wantStrict      bool
		wantExact       bool
		wantNoticeCount int
		wantNoticeSub   string
	}{
		{
			name:            "default zero config arms strict and exact",
			envVal:          "",
			cfg:             &config.Config{},
			wantStrict:      true,
			wantExact:       provenswitch.ExactMatching(),
			wantNoticeCount: 0,
		},
		{
			name:   "explicit yml false clears strict and exact and logs once",
			envVal: "",
			cfg: func() *config.Config {
				c := &config.Config{}
				c.Test.StrictMockWindow = false
				c.Test.StrictMockWindowExplicitOff = true
				return c
			}(),
			wantStrict:      false,
			wantExact:       false,
			wantNoticeCount: 1,
			wantNoticeSub:   "keploy.yml",
		},
		{
			name:   "KEPLOY_STRICT_MOCK_WINDOW=0 clears strict and exact and logs once",
			envVal: "0",
			cfg: func() *config.Config {
				c := &config.Config{}
				c.Test.StrictMockWindow = true
				return c
			}(),
			wantStrict:      false,
			wantExact:       false,
			wantNoticeCount: 1,
			wantNoticeSub:   "KEPLOY_STRICT_MOCK_WINDOW=0",
		},
		{
			name:   "both yml false and env 0 mention both in notice",
			envVal: "0",
			cfg: func() *config.Config {
				c := &config.Config{}
				c.Test.StrictMockWindow = false
				c.Test.StrictMockWindowExplicitOff = true
				return c
			}(),
			wantStrict:      false,
			wantExact:       false,
			wantNoticeCount: 1,
			wantNoticeSub:   "keploy.yml and KEPLOY_STRICT_MOCK_WINDOW=0",
		},
		{
			name:   "KEPLOY_STRICT_MOCK_WINDOW=1 overrides explicit false",
			envVal: "1",
			cfg: func() *config.Config {
				c := &config.Config{}
				c.Test.StrictMockWindow = false
				c.Test.StrictMockWindowExplicitOff = true
				return c
			}(),
			wantStrict:      true,
			wantExact:       provenswitch.ExactMatching(),
			wantNoticeCount: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", tc.envVal)
			core, logs := observer.New(zapcore.WarnLevel)
			stub := &captureParamsInstrumentation{}
			r := &Runner{
				logger:          zap.New(core),
				instrumentation: stub,
				config:          tc.cfg,
			}
			setup := &testSetSetup{
				id:            "test-set-1",
				totalConsumed: map[string]models.MockState{},
			}
			// Issue two steps to verify the WARN notice is emitted at most once.
			for i := 0; i < 2; i++ {
				if err := r.sendPerTestParams(context.Background(), setup, []string{"mock-1"}, now, now.Add(time.Second)); err != nil {
					t.Fatalf("sendPerTestParams step %d: %v", i, err)
				}
			}
			if len(stub.sent) != 2 {
				t.Fatalf("sent %d params, want 2", len(stub.sent))
			}
			for i, p := range stub.sent {
				if p.StrictMockWindow != tc.wantStrict {
					t.Fatalf("step %d StrictMockWindow = %v, want %v", i, p.StrictMockWindow, tc.wantStrict)
				}
				if p.ExactMatching != tc.wantExact {
					t.Fatalf("step %d ExactMatching = %v, want %v", i, p.ExactMatching, tc.wantExact)
				}
			}
			entries := logs.All()
			if len(entries) != tc.wantNoticeCount {
				t.Fatalf("warn notice count = %d, want %d (entries=%v)", len(entries), tc.wantNoticeCount, entries)
			}
			if tc.wantNoticeSub != "" && !strings.Contains(entries[0].Message, tc.wantNoticeSub) {
				t.Fatalf("notice %q missing %q", entries[0].Message, tc.wantNoticeSub)
			}
		})
	}
}
