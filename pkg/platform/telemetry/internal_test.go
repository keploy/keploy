package telemetry

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/utils"
)

// clearEnvOnly clears every environment variable read by detectCIOrInvoker and
// the raw-fact helpers, without disabling host sentinel detection.
func clearEnvOnly(t *testing.T) {
	t.Helper()
	for _, k := range CIVariables() {
		t.Setenv(k, "")
	}
	for _, k := range ciRepoVars {
		t.Setenv(k, "")
	}
	for _, k := range InternalVariables() {
		t.Setenv(k, "")
	}
	for _, entry := range os.Environ() {
		if k, _, ok := strings.Cut(entry, "="); ok && strings.HasPrefix(k, "WOODPECKER_") {
			t.Setenv(k, "")
		}
	}
}

// clearRunEnv clears every variable read by telemetry helpers and disables
// host-level sentinel detection so a test reads only what it sets, also on
// machines carrying /etc/keploy-internal or ~/.keploy/internal.
func clearRunEnv(t *testing.T) {
	t.Helper()
	clearEnvOnly(t)
	disableHostSentinelForTest(t)
}

func assertNoClientInternalVerdict(t *testing.T, meta map[string]interface{}) {
	t.Helper()
	if v, ok := meta["internal"]; ok {
		t.Errorf("meta.internal = %#v, want absent (clients must not stamp internal verdicts)", v)
	}
	if v, ok := meta["internal_why"]; ok {
		t.Errorf("meta.internal_why = %#v, want absent (clients must not stamp internal verdicts)", v)
	}
}

func captureOneEvent(t *testing.T, tel *Telemetry, send func()) map[string]interface{} {
	t.Helper()
	var (
		mu   sync.Mutex
		got  []map[string]interface{}
		done = make(chan struct{}, 1)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var ev map[string]interface{}
		_ = json.Unmarshal(body, &ev)
		mu.Lock()
		got = append(got, ev)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		select {
		case done <- struct{}{}:
		default:
		}
	}))
	t.Cleanup(srv.Close)
	prev := teleURL
	teleURL = srv.URL
	t.Cleanup(func() { teleURL = prev })

	send()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("no event reached the test's sink")
	}
	tel.Shutdown()
	mu.Lock()
	defer mu.Unlock()
	if len(got) == 0 {
		t.Fatal("no event recorded by test sink")
	}
	return got[0]
}

func TestDetectCIOrInvoker(t *testing.T) {
	for _, tc := range []struct {
		name         string
		env          map[string]string
		wantCI       bool
		wantProvider string
	}{
		{name: "neither"},
		{name: "KEPLOY_INVOKER=ci with no runner variable", env: map[string]string{InvokerEnv: "ci"}, wantCI: true, wantProvider: "unknown"},
		{name: "KEPLOY_INVOKER=ci on Woodpecker", env: map[string]string{InvokerEnv: "ci", "CI": "woodpecker"}, wantCI: true, wantProvider: "woodpecker"},
		{name: "Woodpecker alone", env: map[string]string{"CI": "woodpecker"}, wantCI: true, wantProvider: "woodpecker"},
		{name: "KEPLOY_INVOKER=vscode-extension", env: map[string]string{InvokerEnv: "vscode-extension"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearRunEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			ci, provider := detectCIOrInvoker()
			if ci != tc.wantCI || provider != tc.wantProvider {
				t.Fatalf("detectCIOrInvoker() = %v, %q; want %v, %q", ci, provider, tc.wantCI, tc.wantProvider)
			}
		})
	}
}

func TestAgentForwardsExplicitKeployInternalOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		want bool
	}{
		{name: "clean environment"},
		{name: "KEPLOY_INTERNAL=1", env: map[string]string{InternalEnv: "1"}, want: true},
		{name: "KEPLOY_INTERNAL=true", env: map[string]string{InternalEnv: "true"}, want: true},
		{name: "KEPLOY_INTERNAL= TRUE ", env: map[string]string{InternalEnv: " TRUE "}, want: true},
		{name: "KEPLOY_INTERNAL=0", env: map[string]string{InternalEnv: "0"}},
		{name: "KEPLOY_INTERNAL=false", env: map[string]string{InternalEnv: "false"}},
		{name: "KEPLOY_INTERNAL=yes is not truthy", env: map[string]string{InternalEnv: "yes"}},
		{name: "Woodpecker CI does not relay KEPLOY_INTERNAL", env: map[string]string{"CI": "woodpecker", "CI_REPO": "keploy/k8s-proxy", "CI_SYSTEM_HOST": "ci.keploy.com"}},
		{name: "GitHub Actions keploy org does not relay KEPLOY_INTERNAL", env: map[string]string{"GITHUB_ACTIONS": "true", "GITHUB_REPOSITORY": "keploy/keploy", "GITHUB_REPOSITORY_OWNER": "keploy"}},
		{name: "customer CI", env: map[string]string{"CI": "woodpecker", "CI_REPO": "acme/shop"}},
		{name: "Codespace of a keploy sample", env: map[string]string{"GITHUB_REPOSITORY": "keploy/samples-go"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearRunEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			args, env := AgentArgs(), AgentEnv()
			if tc.want {
				if !slices.Equal(args, []string{"--" + AgentFlag}) || env != InternalEnv+"=1" {
					t.Fatalf("AgentArgs() = %q, AgentEnv() = %q; want forwarded %s", args, env, InternalEnv)
				}
				return
			}
			if args != nil || env != "" {
				t.Fatalf("AgentArgs() = %q, AgentEnv() = %q; want empty when %s is not explicitly set", args, env, InternalEnv)
			}
		})
	}
}

func TestMarkInternal(t *testing.T) {
	clearRunEnv(t)
	if keployInternalEnvSet() {
		t.Fatal("precondition failed: keployInternalEnvSet() = true")
	}
	MarkInternal()
	if !keployInternalEnvSet() {
		t.Fatal("after MarkInternal(), keployInternalEnvSet() = false, want true")
	}
	if got := os.Getenv(InternalEnv); got != "1" {
		t.Fatalf("after MarkInternal(), %s = %q, want \"1\"", InternalEnv, got)
	}
	if args := AgentArgs(); !slices.Equal(args, []string{"--" + AgentFlag}) {
		t.Fatalf("after MarkInternal(), AgentArgs() = %q, want [--%s]", args, AgentFlag)
	}
	if env := AgentEnv(); env != InternalEnv+"=1" {
		t.Fatalf("after MarkInternal(), AgentEnv() = %q, want %q", env, InternalEnv+"=1")
	}
}

// A test binary never sends to keploy's own sink, however its URL is spelled
// (including trailing dots or empty hosts): a test's run would count as a
// user's. A sink a test names gets its events.
func TestTestBinarySendsOnlyToASinkItNames(t *testing.T) {
	for _, tc := range []struct {
		name string
		url  string
		want bool
	}{
		{"default prod host", defaultTeleURL, false},
		{"trailing slash", "https://telemetry.keploy.io/analytics/", false},
		{"uppercase prod host with port", "https://Telemetry.Keploy.io:443/analytics", false},
		{"http prod host", "http://telemetry.keploy.io/x", false},
		{"prod host with trailing dot", "https://telemetry.keploy.io./analytics", false},
		{"prod host with multiple trailing dots", "https://telemetry.keploy.io../analytics", false},
		{"empty url", "", false},
		{"empty host in url", "https:///analytics", false},
		{"relative path no host", "/analytics", false},
		{"dot-only host", "https://./analytics", false},
		{"malformed url", "://bad", false},
		{"loopback ipv4 sink", "http://127.0.0.1:1/analytics", true},
		{"localhost sink", "http://localhost:3030/analytics", true},
		{"non-prod staging host", "https://staging.telemetry.keploy.io/analytics", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sendsTo(tc.url); got != tc.want {
				t.Errorf("sendsTo(%q) = %v, want %v", tc.url, got, tc.want)
			}
		})
	}
}

// countingTransport counts the requests a client would have sent, and sends
// none.
type countingTransport struct{ n atomic.Int32 }

func (c *countingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	c.n.Add(1)
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

// With keploy's own sink (or trailing-dot/empty-host URLs), a test binary's
// Telemetry posts nothing. The tracked events (TestRun, and the batched
// counters Shutdown flushes) are what Shutdown waits for, so a post of theirs
// has landed when it returns, however slow the machine; the untracked Ping is
// checked as well, after them.
func TestTestBinaryTelemetryNeverPostsToKeploysSink(t *testing.T) {
	for _, target := range []string{
		defaultTeleURL,
		"https://telemetry.keploy.io./analytics",
		"https:///analytics",
	} {
		t.Run(target, func(t *testing.T) {
			clearRunEnv(t)
			prev := teleURL
			teleURL = target
			t.Cleanup(func() { teleURL = prev })
			tel := NewTelemetry(nil, Options{Enabled: true, Version: "3.9.4", InstallationID: "test-install"})
			rt := &countingTransport{}
			tel.client.Transport = rt
			tel.SendTelemetry("Ping")
			tel.TestRun(1, 0, 1, 0, "pass", nil)
			tel.RecordedTestAndMocks()
			tel.Shutdown()
			if n := rt.n.Load(); n != 0 {
				t.Fatalf("a test binary posted %d event(s) to %s", n, target)
			}
		})
	}
}

// Every event omits client-side internal/internal_why verdicts, strips spoofed
// reserved keys from both caller metadata and GlobalMap without mutating the
// caller's map, preserves legitimate GlobalMap entries, and emits only raw
// environment/host facts.
func TestSendEvent_NeverStampsClientInternalVerdictsAndStripsSpoofedKeys(t *testing.T) {
	for _, tc := range []struct {
		name              string
		env               map[string]string
		version           string
		wantIsCI          bool
		wantCIHost        string
		wantInternalEnvOn bool
	}{
		{
			name:    "clean release run",
			version: "3.9.4",
		},
		{
			name:              "KEPLOY_INTERNAL=1",
			env:               map[string]string{InternalEnv: "1"},
			version:           "3.9.4",
			wantInternalEnvOn: true,
		},
		{
			name:    "dev build utils.DevVersion emits no internal verdict",
			version: utils.DevVersion,
		},
		{
			name:    "pipeline dev version 0.0.0-pipeline-7 emits no internal verdict",
			version: "0.0.0-pipeline-7",
		},
		{
			name:    "commit hash version emits no internal verdict",
			version: "733e7f7605",
		},
		{
			name:       "Woodpecker CI with ci.keploy.com emits raw ci_system_host only",
			env:        map[string]string{"CI": "woodpecker", "CI_REPO": "keploy/integrations", "CI_SYSTEM_HOST": "CI.KEPLOY.COM"},
			version:    "3.9.4",
			wantIsCI:   true,
			wantCIHost: "ci.keploy.com",
		},
		{
			name:     "GitHub Actions with keploy owner omits github_repository_owner",
			env:      map[string]string{"GITHUB_ACTIONS": "true", "GITHUB_REPOSITORY": "keploy/keploy", "GITHUB_REPOSITORY_OWNER": "keploy"},
			version:  "3.9.4",
			wantIsCI: true,
		},
		{
			name:     "GitHub Actions with customer owner omits github_repository_owner",
			env:      map[string]string{"GITHUB_ACTIONS": "true", "GITHUB_REPOSITORY": "jane-doe/private-app", "GITHUB_REPOSITORY_OWNER": "jane-doe"},
			version:  "3.9.4",
			wantIsCI: true,
		},
		{
			name:     "invoker=ci",
			env:      map[string]string{InvokerEnv: "ci"},
			version:  "3.9.4",
			wantIsCI: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearRunEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			var gm sync.Map
			gm.Store("flow_id", "flow-123")
			gm.Store("client_install_id", "client-456")
			gm.Store("company_id", "comp-789")
			gm.Store("internal", true)
			gm.Store("internal_why", "env")
			gm.Store("ci_system_host", "spoofed-gm.example.com")
			gm.Store("github_repository_owner", "spoofed-gm-owner")
			gm.Store("internal_box_sentinel", true)
			gm.Store("keploy_internal_env", true)

			callerMeta := map[string]interface{}{
				"k":                       "v",
				"internal":                true,
				"internal_why":            "ci_repo",
				"ci_system_host":          "spoofed.example.com",
				"github_repository_owner": "spoofed-owner",
				"internal_box_sentinel":   true,
				"keploy_internal_env":     true,
			}

			tel := NewTelemetry(nil, Options{
				Enabled:        true,
				Version:        tc.version,
				InstallationID: "test-install",
				GlobalMap:      &gm,
			})
			ev := captureOneEvent(t, tel, func() {
				tel.sendTracked("TestEvent", callerMeta)
			})

			meta, _ := ev["meta"].(map[string]interface{})
			assertNoClientInternalVerdict(t, meta)

			if got, ok := meta["ci_system_host"]; tc.wantCIHost == "" {
				if ok {
					t.Errorf("meta.ci_system_host = %#v, want absent", got)
				}
			} else if !ok || got != tc.wantCIHost {
				t.Errorf("meta.ci_system_host = %#v (ok=%v), want %q", got, ok, tc.wantCIHost)
			}

			if got, ok := meta["github_repository_owner"]; ok {
				t.Errorf("meta.github_repository_owner = %#v, want absent", got)
			}

			if got, ok := meta["keploy_internal_env"]; tc.wantInternalEnvOn {
				if b, isBool := got.(bool); !ok || !isBool || !b {
					t.Errorf("meta.keploy_internal_env = %#v (ok=%v), want true", got, ok)
				}
			} else if ok {
				t.Errorf("meta.keploy_internal_env = %#v, want absent", got)
			}

			if got, ok := meta["internal_box_sentinel"]; ok {
				t.Errorf("meta.internal_box_sentinel = %#v, want absent (sentinel disabled)", got)
			}

			if isCI, _ := ev["is_ci"].(bool); isCI != tc.wantIsCI {
				t.Errorf("is_ci = %v, want %v", ev["is_ci"], tc.wantIsCI)
			}
			if meta["k"] != "v" {
				t.Errorf("the event lost caller meta: %v", meta)
			}
			if meta["flow_id"] != "flow-123" || meta["client_install_id"] != "client-456" || meta["company_id"] != "comp-789" {
				t.Errorf("the event lost legitimate GlobalMap entries: %v", meta)
			}
			// Caller map must not have been mutated by sendEvent.
			if _, mutated := callerMeta["edition"]; mutated {
				t.Errorf("callerMeta was mutated in place: %v", callerMeta)
			}
		})
	}
}
