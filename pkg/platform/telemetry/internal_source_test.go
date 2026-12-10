package telemetry

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func withSentinelPaths(t *testing.T, paths []string) {
	t.Helper()
	hostSentinelMu.Lock()
	prevPaths := hostSentinelPaths
	prevStat := statSentinelPath
	hostSentinelPaths = func() []string { return paths }
	statSentinelPath = os.Stat
	hostSentinelMu.Unlock()
	t.Cleanup(func() {
		hostSentinelMu.Lock()
		hostSentinelPaths = prevPaths
		statSentinelPath = prevStat
		hostSentinelMu.Unlock()
	})
}

func TestSendEvent_CISystemHostRawFact(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want string // "": absent
	}{
		{
			name: "woodpecker CI=woodpecker with uppercase host and empty CI_REPO",
			env: map[string]string{
				"CI":             "woodpecker",
				"CI_SYSTEM_HOST": "CI.KEPLOY.COM",
				"CI_REPO":        "",
			},
			want: "ci.keploy.com",
		},
		{
			name: "woodpecker CI=true with CI_PIPELINE_NUMBER strips port and spaces",
			env: map[string]string{
				"CI":                 "true",
				"CI_PIPELINE_NUMBER": "999",
				"CI_SYSTEM_HOST":     "  ci.keploy.com:443  ",
			},
			want: "ci.keploy.com",
		},
		{
			name: "woodpecker WOODPECKER_* fallback to CI_SYSTEM_URL",
			env: map[string]string{
				"WOODPECKER_STEP_NAME": "unit",
				"CI_SYSTEM_URL":        "https://CI.KEPLOY.COM:8443/repos/1",
			},
			want: "ci.keploy.com",
		},
		{
			name: "woodpecker WOODPECKER=true trims trailing dot",
			env: map[string]string{
				"WOODPECKER":     "true",
				"CI_SYSTEM_HOST": "ci.keploy.com.",
			},
			want: "ci.keploy.com",
		},
		{
			name: "woodpecker WOODPECKER=false rejects even with WOODPECKER_* and CI_SYSTEM_HOST",
			env: map[string]string{
				"WOODPECKER":           "false",
				"WOODPECKER_STEP_NAME": "unit",
				"CI_SYSTEM_HOST":       "ci.keploy.com",
			},
			want: "",
		},
		{
			name: "woodpecker WOODPECKER=0 rejects CI_SYSTEM_HOST",
			env: map[string]string{
				"WOODPECKER":     "0",
				"CI_SYSTEM_HOST": "ci.keploy.com",
			},
			want: "",
		},
		{
			name: "woodpecker bare keploy.com emits keploy.com",
			env: map[string]string{
				"CI":             "woodpecker",
				"CI_SYSTEM_HOST": "keploy.com",
			},
			want: "keploy.com",
		},
		{
			name: "customer woodpecker host is never sent",
			env: map[string]string{
				"CI":             "woodpecker",
				"CI_SYSTEM_HOST": "ci.acme.com",
			},
			want: "",
		},
		{
			name: "customer internal woodpecker host is never sent",
			env: map[string]string{
				"CI":             "woodpecker",
				"CI_SYSTEM_HOST": "ci.internal.acme-bank.example",
			},
			want: "",
		},
		{
			name: "customer private IP CI_SYSTEM_URL is never sent",
			env: map[string]string{
				"CI":            "woodpecker",
				"CI_SYSTEM_URL": "http://10.20.30.40:8000/x",
			},
			want: "",
		},
		{
			name: "suffix lookalike notkeploy.com is never sent",
			env: map[string]string{
				"CI":             "woodpecker",
				"CI_SYSTEM_HOST": "notkeploy.com",
			},
			want: "",
		},
		{
			name: "non-.com ci.keploy.io is never sent",
			env: map[string]string{
				"CI":             "woodpecker",
				"CI_SYSTEM_HOST": "ci.keploy.io",
			},
			want: "",
		},
		{
			name: "leading dot .keploy.com is never sent",
			env: map[string]string{
				"CI":             "woodpecker",
				"CI_SYSTEM_HOST": ".keploy.com",
			},
			want: "",
		},
		{
			name: "drone DRONE=true with customer host is never sent",
			env: map[string]string{
				"DRONE":          "true",
				"CI_SYSTEM_HOST": "drone.acme.com:8080",
			},
			want: "",
		},
		{
			name: "drone DRONE=true with keploy.com host emits ci_system_host",
			env: map[string]string{
				"DRONE":          "true",
				"CI_SYSTEM_HOST": "drone.keploy.com:8080",
			},
			want: "drone.keploy.com",
		},
		{
			name: "drone CI=drone emits keploy.com ci_system_host",
			env: map[string]string{
				"CI":             "drone",
				"CI_SYSTEM_HOST": "drone.keploy.com",
			},
			want: "drone.keploy.com",
		},
		{
			name: "drone DRONE=false rejects even with CI=drone",
			env: map[string]string{
				"DRONE":          "false",
				"CI":             "drone",
				"CI_SYSTEM_HOST": "drone.keploy.com",
			},
			want: "",
		},
		{
			name: "CI_SYSTEM_HOST wins over CI_SYSTEM_URL",
			env: map[string]string{
				"CI":             "woodpecker",
				"CI_SYSTEM_HOST": "ci.keploy.com",
				"CI_SYSTEM_URL":  "https://other.example.com",
			},
			want: "ci.keploy.com",
		},
		{
			name: "customer CI_SYSTEM_HOST does not fall back to keploy CI_SYSTEM_URL",
			env: map[string]string{
				"CI":             "woodpecker",
				"CI_SYSTEM_HOST": "ci.acme.com",
				"CI_SYSTEM_URL":  "https://ci.keploy.com",
			},
			want: "",
		},
		{
			name: "CI_SYSTEM_URL userinfo spoofing extracts real host and omits non-keploy host",
			env: map[string]string{
				"CI":            "woodpecker",
				"CI_SYSTEM_URL": "https://ci.keploy.com@evil.example.com/pipelines",
			},
			want: "",
		},
		{
			name: "non-woodpecker GHA ignores stray CI_SYSTEM_HOST",
			env: map[string]string{
				"GITHUB_ACTIONS": "true",
				"CI_SYSTEM_HOST": "ci.keploy.com",
			},
			want: "",
		},
		{
			name: "non-woodpecker GHA ignores stray CI_SYSTEM_HOST even with CI_PIPELINE_NUMBER",
			env: map[string]string{
				"GITHUB_ACTIONS":     "true",
				"CI_PIPELINE_NUMBER": "99",
				"CI_SYSTEM_HOST":     "ci.keploy.com",
			},
			want: "",
		},
		{
			name: "non-woodpecker GitLab ignores stray CI_SYSTEM_HOST",
			env: map[string]string{
				"GITLAB_CI":      "true",
				"CI_SYSTEM_HOST": "ci.keploy.com",
			},
			want: "",
		},
		{
			name: "non-woodpecker Jenkins ignores stray CI_SYSTEM_HOST",
			env: map[string]string{
				"JENKINS_URL":    "https://jenkins.customer.example",
				"CI_SYSTEM_HOST": "ci.keploy.com",
			},
			want: "",
		},
		{
			name: "clean shell ignores stray CI_SYSTEM_HOST",
			env: map[string]string{
				"CI_SYSTEM_HOST": "ci.keploy.com",
			},
			want: "",
		},
		{
			name: "generic CI=true without woodpecker or drone markers ignores CI_SYSTEM_HOST",
			env: map[string]string{
				"CI":             "true",
				"CI_SYSTEM_HOST": "ci.keploy.com",
			},
			want: "",
		},
		{
			name: "DRONE=false ignores stray CI_SYSTEM_HOST",
			env: map[string]string{
				"DRONE":          "false",
				"CI_SYSTEM_HOST": "ci.keploy.com",
			},
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearRunEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			tel := NewTelemetry(nil, Options{Enabled: true, Version: "3.12.1", InstallationID: "test-install"})
			ev := captureOneEvent(t, tel, func() {
				tel.sendTracked("TestEvent", map[string]interface{}{
					"ci_system_host": "spoofed.example.com",
					"internal":       true,
					"internal_why":   "ci_repo",
				})
			})
			meta, _ := ev["meta"].(map[string]interface{})
			got, present := meta["ci_system_host"]
			if tc.want == "" {
				if present {
					t.Errorf("meta.ci_system_host = %#v, want absent", got)
				}
			} else if !present || got != tc.want {
				t.Errorf("meta.ci_system_host = %#v (present=%v), want %q", got, present, tc.want)
			}
			assertNoClientInternalVerdict(t, meta)
		})
	}
}

func TestSendEvent_GitHubRepositoryOwnerNeverEmitted(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
	}{
		{
			name: "GHA keploy owner omitted (git_repo already carries it)",
			env: map[string]string{
				"GITHUB_ACTIONS":          "true",
				"GITHUB_REPOSITORY_OWNER": "keploy",
			},
		},
		{
			name: "GHA customer org owner never sent",
			env: map[string]string{
				"GITHUB_ACTIONS":          "true",
				"GITHUB_REPOSITORY_OWNER": "  AcmeCorp  ",
			},
		},
		{
			name: "GHA personal user owner never sent",
			env: map[string]string{
				"GITHUB_ACTIONS":          "true",
				"GITHUB_REPOSITORY_OWNER": "jane-doe",
			},
		},
		{
			name: "GHA with ACT=true omits github_repository_owner",
			env: map[string]string{
				"GITHUB_ACTIONS":          "true",
				"ACT":                     "true",
				"GITHUB_REPOSITORY_OWNER": "keploy",
			},
		},
		{
			name: "clean shell omits github_repository_owner",
			env: map[string]string{
				"GITHUB_REPOSITORY_OWNER": "keploy",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearRunEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			tel := NewTelemetry(nil, Options{Enabled: true, Version: "3.12.1", InstallationID: "test-install"})
			ev := captureOneEvent(t, tel, func() {
				tel.sendTracked("TestEvent", map[string]interface{}{
					"github_repository_owner": "spoofed-owner",
					"internal":                true,
					"internal_why":            "ci_repo",
				})
			})
			meta, _ := ev["meta"].(map[string]interface{})
			if got, present := meta["github_repository_owner"]; present {
				t.Errorf("meta.github_repository_owner = %#v, want absent", got)
			}
			assertNoClientInternalVerdict(t, meta)
		})
	}
}

func TestSendEvent_KeployInternalEnvRawFact(t *testing.T) {
	for _, tc := range []struct {
		value string
		set   bool
		want  bool
	}{
		{set: false, want: false},
		{value: "", set: true, want: false},
		{value: "1", set: true, want: true},
		{value: "true", set: true, want: true},
		{value: " TRUE\n", set: true, want: true},
		{value: "\t1 ", set: true, want: true},
		{value: "0", set: true, want: false},
		{value: "false", set: true, want: false},
		{value: "yes", set: true, want: false},
		{value: "11", set: true, want: false},
	} {
		t.Run(fmt.Sprintf("set=%v value=%q", tc.set, tc.value), func(t *testing.T) {
			clearRunEnv(t)
			if tc.set {
				t.Setenv(InternalEnv, tc.value)
			} else if err := os.Unsetenv(InternalEnv); err != nil {
				t.Fatal(err)
			}
			tel := NewTelemetry(nil, Options{Enabled: true, Version: "3.12.1", InstallationID: "test-install"})
			ev := captureOneEvent(t, tel, func() {
				tel.sendTracked("TestEvent", map[string]interface{}{
					"keploy_internal_env": !tc.want,
					"internal":            true,
					"internal_why":        "env",
				})
			})
			meta, _ := ev["meta"].(map[string]interface{})
			got, present := meta["keploy_internal_env"]
			if tc.want {
				if b, ok := got.(bool); !present || !ok || !b {
					t.Errorf("meta.keploy_internal_env = %#v (present=%v), want true", got, present)
				}
			} else if present {
				t.Errorf("meta.keploy_internal_env = %#v, want omitted", got)
			}
			assertNoClientInternalVerdict(t, meta)
		})
	}
}

func TestSendEvent_InternalBoxSentinelRawFact(t *testing.T) {
	t.Run("home ~/.keploy/internal sentinel emits internal_box_sentinel=true", func(t *testing.T) {
		clearEnvOnly(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("ProgramData", t.TempDir())
		sentinelDir := filepath.Join(home, ".keploy")
		if err := os.MkdirAll(sentinelDir, 0o700); err != nil {
			t.Fatal(err)
		}
		sentinel := filepath.Join(sentinelDir, "internal")
		if err := os.WriteFile(sentinel, []byte("1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Keep defaultHostSentinelPaths active so the ~/.keploy/internal path
		// itself is exercised, while masking /etc/keploy-internal so a host
		// carrying that file cannot satisfy this test.
		hostSentinelMu.Lock()
		prevStat := statSentinelPath
		statSentinelPath = func(p string) (os.FileInfo, error) {
			if p == "/etc/keploy-internal" {
				return nil, os.ErrNotExist
			}
			return os.Stat(p)
		}
		hostSentinelMu.Unlock()
		t.Cleanup(func() {
			hostSentinelMu.Lock()
			statSentinelPath = prevStat
			hostSentinelMu.Unlock()
		})

		tel := NewTelemetry(nil, Options{Enabled: true, Version: "3.12.1", InstallationID: "test-install"})
		ev := captureOneEvent(t, tel, func() {
			tel.sendTracked("TestEvent", map[string]interface{}{
				"internal_box_sentinel": false,
				"internal":              true,
				"internal_why":          "internal_box",
			})
		})
		meta, _ := ev["meta"].(map[string]interface{})
		if got, ok := meta["internal_box_sentinel"].(bool); !ok || !got {
			t.Errorf("meta.internal_box_sentinel = %#v, want true", meta["internal_box_sentinel"])
		}
		assertNoClientInternalVerdict(t, meta)
	})

	t.Run("system /etc/keploy-internal sentinel emits internal_box_sentinel=true", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix sentinel path test")
		}
		clearEnvOnly(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		hostSentinelMu.Lock()
		prevStat := statSentinelPath
		statSentinelPath = func(p string) (os.FileInfo, error) {
			if p == "/etc/keploy-internal" {
				return os.Stat(home)
			}
			return nil, os.ErrNotExist
		}
		hostSentinelMu.Unlock()
		t.Cleanup(func() {
			hostSentinelMu.Lock()
			statSentinelPath = prevStat
			hostSentinelMu.Unlock()
		})

		tel := NewTelemetry(nil, Options{Enabled: true, Version: "3.12.1", InstallationID: "test-install"})
		ev := captureOneEvent(t, tel, func() {
			tel.sendTracked("TestEvent", nil)
		})
		meta, _ := ev["meta"].(map[string]interface{})
		if got, ok := meta["internal_box_sentinel"].(bool); !ok || !got {
			t.Errorf("meta.internal_box_sentinel = %#v, want true", meta["internal_box_sentinel"])
		}
		assertNoClientInternalVerdict(t, meta)
	})

	t.Run("omitted when sentinel absent and caller cannot spoof it", func(t *testing.T) {
		clearEnvOnly(t)
		withSentinelPaths(t, []string{filepath.Join(t.TempDir(), "does-not-exist")})

		tel := NewTelemetry(nil, Options{Enabled: true, Version: "3.12.1", InstallationID: "test-install"})
		ev := captureOneEvent(t, tel, func() {
			tel.sendTracked("TestEvent", map[string]interface{}{
				"internal_box_sentinel": true,
			})
		})
		meta, _ := ev["meta"].(map[string]interface{})
		if v, ok := meta["internal_box_sentinel"]; ok {
			t.Errorf("meta.internal_box_sentinel = %#v, want omitted", v)
		}
		assertNoClientInternalVerdict(t, meta)
	})

	t.Run("stat permission error does not mark internal_box_sentinel", func(t *testing.T) {
		clearEnvOnly(t)
		hostSentinelMu.Lock()
		prevPaths := hostSentinelPaths
		prevStat := statSentinelPath
		hostSentinelPaths = func() []string { return []string{"/unreadable/keploy-internal"} }
		statSentinelPath = func(string) (os.FileInfo, error) { return nil, os.ErrPermission }
		hostSentinelMu.Unlock()
		t.Cleanup(func() {
			hostSentinelMu.Lock()
			hostSentinelPaths = prevPaths
			statSentinelPath = prevStat
			hostSentinelMu.Unlock()
		})

		if hostSentinelPresent() {
			t.Fatal("hostSentinelPresent() = true on os.ErrPermission, want false")
		}
		tel := NewTelemetry(nil, Options{Enabled: true, Version: "3.12.1", InstallationID: "test-install"})
		ev := captureOneEvent(t, tel, func() {
			tel.sendTracked("TestEvent", nil)
		})
		meta, _ := ev["meta"].(map[string]interface{})
		if v, ok := meta["internal_box_sentinel"]; ok {
			t.Errorf("meta.internal_box_sentinel = %#v on permission error, want omitted", v)
		}
	})

	t.Run("sentinel stat runs inside send goroutine and targetURL is captured before spawn", func(t *testing.T) {
		clearEnvOnly(t)
		started := make(chan struct{})
		release := make(chan struct{})
		hostSentinelMu.Lock()
		prevPaths := hostSentinelPaths
		prevStat := statSentinelPath
		hostSentinelPaths = func() []string { return []string{"/slow/keploy-internal"} }
		statSentinelPath = func(string) (os.FileInfo, error) {
			close(started)
			<-release
			return nil, os.ErrNotExist
		}
		hostSentinelMu.Unlock()
		t.Cleanup(func() {
			hostSentinelMu.Lock()
			hostSentinelPaths = prevPaths
			statSentinelPath = prevStat
			hostSentinelMu.Unlock()
		})

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		origURL := teleURL
		teleURL = srv.URL
		t.Cleanup(func() { teleURL = origURL })

		tel := NewTelemetry(nil, Options{Enabled: true, Version: "3.12.1", InstallationID: "test-install"})
		callStart := time.Now()
		tel.sendTracked("TestEvent", nil)
		callElapsed := time.Since(callStart)
		if callElapsed > 250*time.Millisecond {
			close(release)
			t.Fatalf("sendTracked blocked %v on slow sentinel stat; stat must run in send goroutine", callElapsed)
		}

		// Wait until the send goroutine enters statSentinelPath, then change
		// teleURL before releasing it: the POST must still use the captured
		// targetURL, not re-read the package global teleURL.
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			close(release)
			t.Fatal("send goroutine did not call statSentinelPath")
		}
		teleURL = "http://127.0.0.1:1/wrong"
		close(release)
		tel.Shutdown()

		if got := hits.Load(); got != 1 {
			t.Fatalf("captured targetURL received %d requests, want 1", got)
		}
	})

	t.Run("disableHostSentinelForTest is refcounted and suppresses sentinel", func(t *testing.T) {
		clearEnvOnly(t)
		sentinel := filepath.Join(t.TempDir(), "internal")
		if err := os.WriteFile(sentinel, []byte("1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		withSentinelPaths(t, []string{sentinel})

		if !hostSentinelPresent() {
			t.Fatal("hostSentinelPresent() = false before disable, want true")
		}
		disableHostSentinelForTest(t)
		if hostSentinelPresent() {
			t.Fatal("hostSentinelPresent() = true under disableHostSentinelForTest, want false")
		}
		t.Run("nested disable keeps parent disabled after subtest ends", func(t *testing.T) {
			disableHostSentinelForTest(t)
			if hostSentinelPresent() {
				t.Fatal("hostSentinelPresent() = true under nested disableHostSentinelForTest, want false")
			}
		})
		if hostSentinelPresent() {
			t.Fatal("hostSentinelPresent() = true after nested cleanup while outer disable still active, want false")
		}
	})
}

func TestCIVariablesAndInternalVariablesHygiene(t *testing.T) {
	vars := CIVariables()
	required := []string{"CI", InvokerEnv, "ACT"}
	for _, p := range ciProviders {
		required = append(required, p.envVar)
	}
	for _, want := range required {
		if !slices.Contains(vars, want) {
			t.Fatalf("CIVariables() = %v, missing %q", vars, want)
		}
	}

	t.Setenv("CI", "true")
	t.Setenv(InvokerEnv, "ci")
	t.Setenv("ACT", "true")
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("WOODPECKER", "true")
	t.Setenv("DRONE", "true")
	if ci, _ := detectCIOrInvoker(); !ci {
		t.Fatal("precondition failed: detectCIOrInvoker() = false")
	}

	for _, k := range CIVariables() {
		t.Setenv(k, "")
	}
	if ci, provider := detectCIOrInvoker(); ci || provider != "" {
		t.Fatalf("detectCIOrInvoker() = (%v, %q) after clearing CIVariables(), want (false, \"\")", ci, provider)
	}
	if got := os.Getenv("ACT"); got != "" {
		t.Fatalf("ACT = %q after clearing CIVariables(), want empty", got)
	}

	// Clearing InternalVariables() must clear KEPLOY_INTERNAL and all raw-fact
	// environment variables so no raw facts leak across tests.
	t.Setenv(InternalEnv, "1")
	t.Setenv("CI", "woodpecker")
	t.Setenv("CI_SYSTEM_HOST", "ci.keploy.com")
	t.Setenv("CI_SYSTEM_URL", "https://ci.keploy.com")
	t.Setenv("CI_PIPELINE_NUMBER", "42")
	t.Setenv("GITHUB_REPOSITORY_OWNER", "keploy")
	for _, k := range InternalVariables() {
		t.Setenv(k, "")
	}
	if keployInternalEnvSet() {
		t.Fatal("keployInternalEnvSet() = true after clearing InternalVariables()")
	}
	if h := ciSystemHost(); h != "" {
		t.Fatalf("ciSystemHost() = %q after clearing InternalVariables(), want empty", h)
	}
}
