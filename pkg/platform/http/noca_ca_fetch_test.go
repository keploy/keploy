package http

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.keploy.io/server/v3/config"
	ptls "go.keploy.io/server/v3/pkg/agent/proxy/tls"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestFetchAgentCANoCARecordHandling(t *testing.T) {
	newClient := func(t *testing.T, h http.HandlerFunc) *AgentClient {
		t.Helper()
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		cfg := config.New()
		cfg.SetAgentURI(srv.URL)
		return &AgentClient{
			logger: zap.NewNop(),
			client: *srv.Client(),
			conf:   cfg,
		}
	}

	t.Run("204 with X-Keploy-No-CA=1 returns errAgentNoCARecord", func(t *testing.T) {
		cli := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(models.AgentNoCAHeader, "1")
			w.WriteHeader(http.StatusNoContent)
		})
		pem, skipJava, err := cli.fetchAgentCAWithFlags(context.Background())
		if !errors.Is(err, errAgentNoCARecord) || len(pem) != 0 || skipJava {
			t.Fatalf("got pem=%d skipJava=%v err=%v, want errAgentNoCARecord", len(pem), skipJava, err)
		}
		if !shouldSkipClientCASetup(err, models.MODE_RECORD) {
			t.Fatal("shouldSkipClientCASetup must return true in MODE_RECORD")
		}
		if shouldSkipClientCASetup(err, models.MODE_TEST) {
			t.Fatal("shouldSkipClientCASetup must NEVER return true in MODE_TEST (replay)")
		}
	})

	t.Run("bare 204 without header is rejected", func(t *testing.T) {
		cli := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
		_, _, err := cli.fetchAgentCAWithFlags(context.Background())
		if err == nil || errors.Is(err, errAgentNoCARecord) {
			t.Fatalf("bare 204 must fail closed (not errAgentNoCARecord), got %v", err)
		}
	})

	t.Run("503 CA not ready is rejected", func(t *testing.T) {
		cli := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "CA not ready", http.StatusServiceUnavailable)
		})
		_, _, err := cli.fetchAgentCAWithFlags(context.Background())
		if err == nil || errors.Is(err, errAgentNoCARecord) {
			t.Fatalf("503 must fail closed, got %v", err)
		}
		if shouldSkipClientCASetup(err, models.MODE_RECORD) {
			t.Fatal("503 must never skip CA setup")
		}
	})

	t.Run("200 with X-Keploy-Skip-Java-TrustStore=1 returns cert and skipJava=true", func(t *testing.T) {
		cli := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(models.AgentSkipJavaTrustStoreHeader, "1")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("-----BEGIN CERTIFICATE-----\nTEST\n-----END CERTIFICATE-----\n"))
		})
		pem, skipJava, err := cli.fetchAgentCAWithFlags(context.Background())
		if err != nil || len(pem) == 0 || !skipJava {
			t.Fatalf("got pem=%d skipJava=%v err=%v, want non-empty pem + skipJava=true + nil err", len(pem), skipJava, err)
		}
		if !shouldSkipJavaTrustStore(skipJava, models.MODE_RECORD) {
			t.Fatal("shouldSkipJavaTrustStore must return true in MODE_RECORD when header is 1")
		}
		if shouldSkipJavaTrustStore(skipJava, models.MODE_TEST) {
			t.Fatal("shouldSkipJavaTrustStore must NEVER return true in MODE_TEST (replay)")
		}
		if shouldSkipJavaTrustStore(skipJava, models.MODE_OFF) {
			t.Fatal("shouldSkipJavaTrustStore must NEVER return true in MODE_OFF")
		}
	})

	t.Run("200 without X-Keploy-Skip-Java-TrustStore returns skipJava=false", func(t *testing.T) {
		cli := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("-----BEGIN CERTIFICATE-----\nTEST\n-----END CERTIFICATE-----\n"))
		})
		pem, skipJava, err := cli.fetchAgentCAWithFlags(context.Background())
		if err != nil || len(pem) == 0 || skipJava {
			t.Fatalf("got pem=%d skipJava=%v err=%v, want non-empty pem + skipJava=false + nil err", len(pem), skipJava, err)
		}
	})
}

func TestSetupClientCAEnvEnforcesModeRecordGate(t *testing.T) {
	const testPEM = "-----BEGIN CERTIFICATE-----\nTEST\n-----END CERTIFICATE-----\n"
	newClient := func(t *testing.T, h http.HandlerFunc) *AgentClient {
		t.Helper()
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		cfg := config.New()
		cfg.SetAgentURI(srv.URL)
		return &AgentClient{
			logger: zap.NewNop(),
			client: *srv.Client(),
			conf:   cfg,
		}
	}

	cases := []struct {
		name       string
		header     bool
		noCA204    bool
		mode       models.Mode
		wantErr    bool
		wantCalled bool
		wantSkip   bool
	}{
		{"MODE_TEST with Skip-Java header forces SkipJavaTrustStore=false", true, false, models.MODE_TEST, false, true, false},
		{"MODE_RECORD with Skip-Java header sets SkipJavaTrustStore=true", true, false, models.MODE_RECORD, false, true, true},
		{"MODE_RECORD without header sets SkipJavaTrustStore=false", false, false, models.MODE_RECORD, false, true, false},
		{"MODE_RECORD with 204 No-CA skips setup", false, true, models.MODE_RECORD, false, false, false},
		{"MODE_TEST with 204 No-CA fails closed", false, true, models.MODE_TEST, true, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var called bool
			var gotOpts ptls.CAEnvOptions
			orig := setupCaCertEnvWithOptionsFn
			setupCaCertEnvWithOptionsFn = func(_ context.Context, _ *zap.Logger, certPEM []byte, opts ptls.CAEnvOptions) error {
				called = true
				gotOpts = opts
				if len(certPEM) == 0 {
					t.Error("setupCaCertEnvWithOptionsFn called with empty certPEM")
				}
				return nil
			}
			t.Cleanup(func() { setupCaCertEnvWithOptionsFn = orig })

			cli := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
				if tc.noCA204 {
					w.Header().Set(models.AgentNoCAHeader, "1")
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if tc.header {
					w.Header().Set(models.AgentSkipJavaTrustStoreHeader, "1")
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(testPEM))
			})

			err := cli.setupClientCAEnv(context.Background(), tc.mode)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if called != tc.wantCalled {
				t.Fatalf("SetupCaCertEnvWithOptions called=%v, want %v", called, tc.wantCalled)
			}
			if called && gotOpts.SkipJavaTrustStore != tc.wantSkip {
				t.Fatalf("SkipJavaTrustStore = %v, want %v", gotOpts.SkipJavaTrustStore, tc.wantSkip)
			}
		})
	}
}
