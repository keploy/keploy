package telemetry

import (
	"os"
	"slices"
	"testing"
)

func TestInternalCIRunSourcesAndNegatives(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		wantWhy string
		wantPas bool
	}{
		{
			name: "Woodpecker CI_SYSTEM_HOST on ci.keploy.com",
			env: map[string]string{
				"CI":             "woodpecker",
				"CI_SYSTEM_HOST": "ci.keploy.com",
			},
			wantWhy: InternalWhyCIRepo,
			wantPas: true,
		},
		{
			name: "Woodpecker CI_SYSTEM_URL on https://ci.keploy.com with port",
			env: map[string]string{
				"CI":            "woodpecker",
				"CI_SYSTEM_URL": "https://CI.KEPLOY.COM:8443/pipelines",
			},
			wantWhy: InternalWhyCIRepo,
			wantPas: true,
		},
		{
			name: "Woodpecker CI_SYSTEM_HOST bare apex with trailing dot",
			env: map[string]string{
				"CI":             "woodpecker",
				"CI_SYSTEM_HOST": "keploy.com.",
			},
			wantWhy: InternalWhyCIRepo,
			wantPas: true,
		},
		{
			name: "Woodpecker CI_SYSTEM_HOST on lookalike domain stays customer",
			env: map[string]string{
				"CI":             "woodpecker",
				"CI_SYSTEM_HOST": "notkeploy.com",
			},
			wantWhy: "",
			wantPas: false,
		},
		{
			name: "Woodpecker CI_SYSTEM_URL with userinfo spoofing stays customer",
			env: map[string]string{
				"CI":            "woodpecker",
				"CI_SYSTEM_URL": "https://ci.keploy.com@evil.example.com",
			},
			wantWhy: "",
			wantPas: false,
		},
		{
			name: "Woodpecker CI_SYSTEM_HOST on customer domain stays customer",
			env: map[string]string{
				"CI":             "woodpecker",
				"CI_SYSTEM_HOST": "ci.customer.example",
			},
			wantWhy: "",
			wantPas: false,
		},
		{
			name: "CI_SYSTEM_HOST under GitHub Actions does not trigger Woodpecker host rule",
			env: map[string]string{
				"GITHUB_ACTIONS": "true",
				"CI_SYSTEM_HOST": "ci.keploy.com",
			},
			wantWhy: "",
			wantPas: false,
		},
		{
			name: "CI_SYSTEM_URL under GitLab CI does not trigger Woodpecker host rule",
			env: map[string]string{
				"GITLAB_CI":     "true",
				"CI_SYSTEM_URL": "https://ci.keploy.com",
			},
			wantWhy: "",
			wantPas: false,
		},
		{
			name: "CI_SYSTEM_HOST outside CI stays customer",
			env: map[string]string{
				"CI_SYSTEM_HOST": "ci.keploy.com",
			},
			wantWhy: "",
			wantPas: false,
		},
		{
			name: "GitHub Actions with GITHUB_REPOSITORY_OWNER=keploy fallback",
			env: map[string]string{
				"GITHUB_ACTIONS":          "true",
				"GITHUB_REPOSITORY_OWNER": "keploy",
			},
			wantWhy: InternalWhyCIRepo,
			wantPas: true,
		},
		{
			name: "GitHub Actions with GITHUB_REPOSITORY_OWNER mixed case",
			env: map[string]string{
				"GITHUB_ACTIONS":          "true",
				"GITHUB_REPOSITORY_OWNER": "Keploy",
			},
			wantWhy: InternalWhyCIRepo,
			wantPas: true,
		},
		{
			name: "GitHub Actions with GITHUB_REPOSITORY customer takes precedence over owner",
			env: map[string]string{
				"GITHUB_ACTIONS":          "true",
				"GITHUB_REPOSITORY":       "customer/app",
				"GITHUB_REPOSITORY_OWNER": "keploy",
			},
			wantWhy: "",
			wantPas: false,
		},
		{
			name: "nektos/act local run (ACT=true) on cloned keploy repo stays customer",
			env: map[string]string{
				"GITHUB_ACTIONS":    "true",
				"ACT":               "true",
				"GITHUB_REPOSITORY": "keploy/samples-go",
			},
			wantWhy: "",
			wantPas: false,
		},
		{
			name: "Customer Jenkins with custom CI_REPO=keploy/samples-go stays customer",
			env: map[string]string{
				"JENKINS_URL": "https://jenkins.customer.example",
				"CI_REPO":     "keploy/samples-go",
			},
			wantWhy: "",
			wantPas: false,
		},
		{
			name: "First non-empty repo var wins under KEPLOY_INVOKER=ci",
			env: map[string]string{
				InvokerEnv:          "ci",
				"GITHUB_REPOSITORY": "acme/app",
				"CI_REPO":           "keploy/samples-go",
			},
			wantWhy: "",
			wantPas: false,
		},
		{
			name: "Customer-negative: unclaimed keploy-io org in GITHUB_REPOSITORY stays customer",
			env: map[string]string{
				"GITHUB_ACTIONS":    "true",
				"GITHUB_REPOSITORY": "keploy-io/keploy",
			},
			wantWhy: "",
			wantPas: false,
		},
		{
			name: "Customer-negative: keploy-prefixed org in GITHUB_REPOSITORY stays customer",
			env: map[string]string{
				"GITHUB_ACTIONS":    "true",
				"GITHUB_REPOSITORY": "keployfans/app",
			},
			wantWhy: "",
			wantPas: false,
		},
		{
			name: "Customer-negative: keploy-prefixed GITHUB_REPOSITORY_OWNER stays customer",
			env: map[string]string{
				"GITHUB_ACTIONS":          "true",
				"GITHUB_REPOSITORY_OWNER": "keploy-community",
			},
			wantWhy: "",
			wantPas: false,
		},
		{
			name: "Woodpecker CI_SYSTEM_HOST apex keploy.com marks ci_repo",
			env: map[string]string{
				"CI":             "woodpecker",
				"CI_SYSTEM_HOST": "keploy.com",
			},
			wantWhy: InternalWhyCIRepo,
			wantPas: true,
		},
		{
			name: "Woodpecker CI_SYSTEM_HOST ci.keploy.com wins even with non-keploy CI_REPO",
			env: map[string]string{
				"CI":             "woodpecker",
				"CI_SYSTEM_HOST": "ci.keploy.com",
				"CI_REPO":        "forker/scratch",
			},
			wantWhy: InternalWhyCIRepo,
			wantPas: true,
		},
		{
			name: "Woodpecker CI_SYSTEM_URL https://ci.keploy.com wins even with non-keploy CI_REPO",
			env: map[string]string{
				"CI":            "woodpecker",
				"CI_SYSTEM_URL": "https://ci.keploy.com",
				"CI_REPO":       "forker/scratch",
			},
			wantWhy: InternalWhyCIRepo,
			wantPas: true,
		},
		{
			name: "KEPLOY_INVOKER=ci with GITHUB_REPOSITORY_OWNER=keploy fallback marks ci_repo",
			env: map[string]string{
				InvokerEnv:                "ci",
				"GITHUB_REPOSITORY_OWNER": "keploy",
			},
			wantWhy: InternalWhyCIRepo,
			wantPas: true,
		},
		{
			name: "KEPLOY_INVOKER=ci with CI_REPO=keploy/enterprise marks ci_repo",
			env: map[string]string{
				InvokerEnv: "ci",
				"CI_REPO":  "keploy/enterprise",
			},
			wantWhy: InternalWhyCIRepo,
			wantPas: true,
		},
		{
			name: "Drone with CI_REPO=keploy/keploy marks ci_repo",
			env: map[string]string{
				"DRONE":   "true",
				"CI_REPO": "keploy/keploy",
			},
			wantWhy: InternalWhyCIRepo,
			wantPas: true,
		},
		{
			name: "Customer-negative: leading-dot .keploy.com Woodpecker host stays customer",
			env: map[string]string{
				"CI":             "woodpecker",
				"CI_SYSTEM_HOST": ".keploy.com",
			},
			wantWhy: "",
			wantPas: false,
		},
		{
			name: "Customer-negative: GitHub Actions with stray CI_REPO=keploy/keploy stays customer",
			env: map[string]string{
				"GITHUB_ACTIONS": "true",
				"CI_REPO":        "keploy/keploy",
			},
			wantWhy: "",
			wantPas: false,
		},
		{
			name: "Customer-negative: customer Woodpecker with stray GITHUB_REPOSITORY_OWNER=keploy stays customer",
			env: map[string]string{
				"CI":                      "woodpecker",
				"CI_SYSTEM_HOST":          "ci.acme.com",
				"GITHUB_REPOSITORY_OWNER": "keploy",
			},
			wantWhy: "",
			wantPas: false,
		},
		{
			name: "Customer-negative: unclaimed keploy-io GITHUB_REPOSITORY_OWNER stays customer",
			env: map[string]string{
				"GITHUB_ACTIONS":          "true",
				"GITHUB_REPOSITORY_OWNER": "keploy-io",
			},
			wantWhy: "",
			wantPas: false,
		},
		{
			name: "Customer-negative: Woodpecker with customer CI_REPO and stray GITHUB_REPOSITORY=keploy stays customer",
			env: map[string]string{
				"CI":                "woodpecker",
				"CI_REPO":           "acme/shop",
				"GITHUB_REPOSITORY": "keploy/samples-go",
			},
			wantWhy: "",
			wantPas: false,
		},
		{
			name: "Customer-negative: Drone with customer CI_REPO and stray GITHUB_REPOSITORY=keploy stays customer",
			env: map[string]string{
				"DRONE":             "true",
				"CI_REPO":           "acme/shop",
				"GITHUB_REPOSITORY": "keploy/samples-go",
			},
			wantWhy: "",
			wantPas: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearRunEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if got := InternalWhy("3.9.4"); got != tc.wantWhy {
				t.Errorf("InternalWhy(3.9.4) = %q, want %q", got, tc.wantWhy)
			}
			if got := PassesInternal(); got != tc.wantPas {
				t.Errorf("PassesInternal() = %v, want %v", got, tc.wantPas)
			}
		})
	}
}

func TestInternalVariablesClearsEveryInternalMark(t *testing.T) {
	// Setting an active CI provider plus any single internal-mark variable and
	// then clearing ONLY InternalVariables() must return a customer run.
	for _, tc := range []struct {
		name string
		env  map[string]string
	}{
		{name: "KEPLOY_INTERNAL", env: map[string]string{InternalEnv: "1"}},
		{name: "GITHUB_REPOSITORY", env: map[string]string{"GITHUB_ACTIONS": "true", "GITHUB_REPOSITORY": "keploy/keploy"}},
		{name: "GITHUB_REPOSITORY_OWNER", env: map[string]string{"GITHUB_ACTIONS": "true", "GITHUB_REPOSITORY_OWNER": "keploy"}},
		{name: "CI_REPO", env: map[string]string{"CI": "woodpecker", "CI_REPO": "keploy/keploy"}},
		{name: "CI_SYSTEM_HOST", env: map[string]string{"CI": "woodpecker", "CI_SYSTEM_HOST": "ci.keploy.com"}},
		{name: "CI_SYSTEM_URL", env: map[string]string{"CI": "woodpecker", "CI_SYSTEM_URL": "https://ci.keploy.com"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearRunEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if !PassesInternal() {
				t.Fatalf("precondition failed: PassesInternal() = false with %v", tc.env)
			}
			for _, k := range InternalVariables() {
				t.Setenv(k, "")
			}
			if PassesInternal() {
				t.Fatalf("PassesInternal() = true after clearing InternalVariables() for %s", tc.name)
			}
			if got := InternalWhy("3.9.4"); got != "" {
				t.Fatalf("InternalWhy(3.9.4) = %q after clearing InternalVariables() for %s, want empty", got, tc.name)
			}
		})
	}
}

func TestCIVariablesClearsEveryCIDetectorAndAct(t *testing.T) {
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

	// Clearing CIVariables() must drop generic CI, invoker, provider flags, and
	// ambient ACT=true so a subsequent GitHub Actions check works cleanly.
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

	// Regression guard: clearRunEnv clears ambient ACT=true so keploy's GitHub
	// Actions run is still classified as ci_repo.
	t.Setenv("ACT", "true")
	clearRunEnv(t)
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("GITHUB_REPOSITORY", "keploy/keploy")
	if got := InternalWhy("3.9.4"); got != InternalWhyCIRepo {
		t.Fatalf("InternalWhy(3.9.4) after clearRunEnv under ambient ACT=true = %q, want %q", got, InternalWhyCIRepo)
	}

	// Empty interior DNS label must be rejected by isKeployCIHost.
	if isKeployCIHost("a..keploy.com") {
		t.Fatal("isKeployCIHost(\"a..keploy.com\") = true, want false")
	}
}
