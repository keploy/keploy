package telemetry

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"go.uber.org/zap"
)

func TestResolveProducer(t *testing.T) {
	cases := []struct {
		name      string
		cmd       string
		isDocker  bool
		daemonset string
		k8sHost   string
		envSpoof  string
		invoker   string
		want      string
	}{
		{"normal cli command", "record", false, "", "", "", "", ProducerCLI},
		{"test command", "test", false, "", "", "", "", ProducerCLI},
		{"vscode-launched cli stays cli", "record", false, "", "", "", "vscode-extension", ProducerCLI},
		{"cli inside k8s pod stays cli", "record", true, "true", "10.96.0.1", "", "", ProducerCLI},
		{"native local agent", "agent", false, "", "", "", "", ProducerKeployAgent},
		{"native agent in generic k8s CI pod stays keploy_agent", "agent", false, "", "10.96.0.1", "", "", ProducerKeployAgent},
		{"docker agent without KUBERNETES_SERVICE_HOST stays keploy_agent", "agent", true, "", "", "", "", ProducerKeployAgent},
		{"docker agent with KUBERNETES_SERVICE_HOST is k8s_agent", "agent", true, "", "10.96.0.1", "", "", ProducerK8sAgent},
		{"daemonset agent with exact true is k8s_agent", "agent", false, "true", "", "", "", ProducerK8sAgent},
		{"daemonset env requires exact lowercase true", "agent", false, "TRUE", "", "", "", ProducerKeployAgent},
		{"daemonset env trimmed whitespace is not exact true", "agent", false, " true ", "", "", "", ProducerKeployAgent},
		{"KEPLOY_PRODUCER env var is ignored on cli", "record", false, "", "", ProducerK8sAgent, "", ProducerCLI},
		{"KEPLOY_PRODUCER env var is ignored on agent", "agent", false, "", "", ProducerK8sAgent, "", ProducerKeployAgent},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KEPLOY_PRODUCER", tc.envSpoof)
			t.Setenv("KEPLOY_INVOKER", tc.invoker)
			t.Setenv("KEPLOY_DAEMONSET_ENABLED", tc.daemonset)
			t.Setenv("KUBERNETES_SERVICE_HOST", tc.k8sHost)
			if got := ResolveProducer(tc.cmd, tc.isDocker); got != tc.want {
				t.Fatalf("ResolveProducer(%q, %v) = %q, want %q", tc.cmd, tc.isDocker, got, tc.want)
			}
		})
	}
}

func TestTelemetryPayloadStampsClosedSetProducer(t *testing.T) {
	cases := []struct {
		name         string
		optProducer  string
		globalProd   string
		callerMeta   map[string]interface{}
		wantProducer string
	}{
		{
			name:         "defaults to cli when unset",
			wantProducer: ProducerCLI,
		},
		{
			name:         "explicit keploy_agent option stamps keploy_agent and ignores caller spoof",
			optProducer:  ProducerKeployAgent,
			callerMeta:   map[string]interface{}{"producer": "spoofed"},
			wantProducer: ProducerKeployAgent,
		},
		{
			name:         "explicit k8s_agent option overrides GlobalMap",
			optProducer:  ProducerK8sAgent,
			globalProd:   ProducerCLI,
			wantProducer: ProducerK8sAgent,
		},
		{
			name:         "GlobalMap cannot set producer when option empty",
			globalProd:   ProducerK8sAgent,
			callerMeta:   map[string]interface{}{"producer": ProducerKeployAgent},
			wantProducer: ProducerCLI,
		},
		{
			name:         "invalid option value rejected and defaults to cli",
			optProducer:  "vscode",
			wantProducer: ProducerCLI,
		},
		{
			name:         "bare agent option rejected and defaults to cli",
			optProducer:  "agent",
			wantProducer: ProducerCLI,
		},
		{
			name:         "caller meta alone cannot override default cli",
			callerMeta:   map[string]interface{}{"producer": ProducerK8sAgent},
			wantProducer: ProducerCLI,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu       sync.Mutex
				payloads []map[string]interface{}
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]interface{}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode body: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				payloads = append(payloads, body)
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)

			origURL := teleURL
			teleURL = srv.URL + "/analytics"
			t.Cleanup(func() { teleURL = origURL })

			var gm sync.Map
			if tc.globalProd != "" {
				gm.Store("producer", tc.globalProd)
			}
			tel := NewTelemetry(zap.NewNop(), Options{
				Enabled:        true,
				Version:        "3.8.0",
				Producer:       tc.optProducer,
				GlobalMap:      &gm,
				InstallationID: "inst-prod-1",
			})
			tel.TestRun(1, 0, 1, 1, "pass", tc.callerMeta)
			tel.Shutdown()

			mu.Lock()
			defer mu.Unlock()
			if len(payloads) != 1 {
				t.Fatalf("received %d events, want 1", len(payloads))
			}
			meta, _ := payloads[0]["meta"].(map[string]interface{})
			if got, _ := meta["producer"].(string); got != tc.wantProducer {
				t.Fatalf("meta.producer = %q, want %q (meta=%v)", got, tc.wantProducer, meta)
			}
		})
	}
}
