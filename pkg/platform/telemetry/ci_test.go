package telemetry

import (
	"encoding/json"
	"os"
	"os/exec"
	"reflect"
	"sync"
	"testing"
)

// Private hosts, IPv4/IPv6 addresses, host-less bare paths, >2-segment paths,
// and SCP ports are NEVER emitted as git_repo — only hosts on publicGitHosts
// with exact 2-segment owner/repo pass.
func TestNormalizeRepoTakesAnIPv6Host(t *testing.T) {
	for _, c := range []struct{ raw, remote, ci string }{
		{"git@[fd00::1]:owner/repo.git", "", ""},
		{"git@[::1]:owner/repo", "", ""},
		{"[git@fd00::1]:owner/repo.git", "", ""},
		{"[fd00::1]:owner/repo", "", ""},
		{"[::ffff:10.0.0.1]:owner/repo", "", ""},
		{":owner/repo", "", ""},
		{"git@[fd00::1]:/owner/repo.git", "", ""},
		{"git@[fd00::1]", "", ""},
		{"git@[fd00::1]/owner/repo", "", ""},
		{"git@[fd00::1]:repo", "", ""},
		{"ssh://git@[fd00::1]:2222/owner/repo.git", "", ""},
		{"git@10.0.0.1:owner/repo.git", "", ""},
		{"https://git.corp.internal/acme/payments.git", "", ""},
		{"git@git.corp.internal:acme/payments.git", "", ""},
		{"github.com:443/acme/app", "", ""},
		{"https://github.com/acme/app/tree/main/secret", "", ""},
		{"owner/repo", "", ""},
		{"git@github.com:owner/repo.git", "owner/repo", "owner/repo"},
		{"https://github.com/owner/repo.git", "owner/repo", "owner/repo"},
		{"ssh://git@github.com:22/owner/repo.git", "owner/repo", "owner/repo"},
		{"https://gitlab.com/owner/repo.git", "owner/repo", "owner/repo"},
		{"git@bitbucket.org:owner/repo.git", "owner/repo", "owner/repo"},
	} {
		if got := remoteRepo(c.raw); got != c.remote {
			t.Errorf("remoteRepo(%q) = %q, want %q", c.raw, got, c.remote)
		}
		if got := normalizeRepo(c.raw, true); got != c.ci {
			t.Errorf("normalizeRepo(%q, true) = %q, want %q", c.raw, got, c.ci)
		}
	}
}

// detectCI names the provider from its own variable, and Woodpecker, which
// sets none, from CI=woodpecker; CI=false, 0 or no is not CI, and any other
// CI value is an unknown provider.
func TestDetectCI(t *testing.T) {
	for _, tc := range []struct {
		env      map[string]string
		ci       bool
		provider string
	}{
		{env: nil, ci: false, provider: ""},
		{env: map[string]string{"GITHUB_ACTIONS": "true", "CI": "true"}, ci: true, provider: "github-actions"},
		{env: map[string]string{"CI": "true"}, ci: true, provider: "unknown"},
		{env: map[string]string{"CI": "woodpecker", "CI_REPO": "keploy/keploy"}, ci: true, provider: "woodpecker"},
		{env: map[string]string{"CI": " Woodpecker "}, ci: true, provider: "woodpecker"},
		{env: map[string]string{"CI": "woodpeckers"}, ci: true, provider: "unknown"},
		// AppVeyor also sets CI=True; Bamboo and GoCD set no CI variable.
		{env: map[string]string{"APPVEYOR": "True", "CI": "True"}, ci: true, provider: "appveyor"},
		{env: map[string]string{"bamboo_planKey": "PROJ-PLAN"}, ci: true, provider: "bamboo"},
		{env: map[string]string{"GO_PIPELINE_LABEL": "42"}, ci: true, provider: "gocd"},
		// The run ids enterprise's CLI also reads: a Bitbucket step by its
		// build number alone, and a pipeline id with no runner named, which
		// GitLab's own variable names first.
		{env: map[string]string{"BITBUCKET_BUILD_NUMBER": "17"}, ci: true, provider: "bitbucket"},
		{env: map[string]string{"CI_PIPELINE_ID": "4242"}, ci: true, provider: "unknown"},
		{env: map[string]string{"CI_PIPELINE_ID": "4242", "GITLAB_CI": "true", "CI": "true"}, ci: true, provider: "gitlab-ci"},
		// CI=false, 0 or no (any case, padded) says this is not CI, as
		// enterprise's CLI reads it; any other value is an unknown runner.
		{env: map[string]string{"CI": "false"}, ci: false, provider: ""},
		{env: map[string]string{"CI": " FALSE "}, ci: false, provider: ""},
		{env: map[string]string{"CI": "0"}, ci: false, provider: ""},
		{env: map[string]string{"CI": "No"}, ci: false, provider: ""},
		{env: map[string]string{"CI": " \t"}, ci: false, provider: ""},
		{env: map[string]string{"CI": "1"}, ci: true, provider: "unknown"},
		{env: map[string]string{"CI": "yes"}, ci: true, provider: "unknown"},
		// off is not one of them: as enterprise reads it, an unknown runner.
		{env: map[string]string{"CI": "off"}, ci: true, provider: "unknown"},
		// A runner's own variable still names it whatever CI says.
		{env: map[string]string{"GITHUB_ACTIONS": "true", "CI": "false"}, ci: true, provider: "github-actions"},
	} {
		t.Setenv("CI", "")
		for _, p := range ciProviders {
			t.Setenv(p.envVar, "")
		}
		for k, v := range tc.env {
			t.Setenv(k, v)
		}
		if ci, provider := detectCI(); ci != tc.ci || provider != tc.provider {
			t.Errorf("%v: detectCI() = %v, %q; want %v, %q", tc.env, ci, provider, tc.ci, tc.provider)
		}
	}
}

// detectGitRepo reads the host-less 2-segment owner/repo slug ONLY when the CI
// provider's host is verified to be on publicGitHosts. Private/self-hosted CI
// hosts, unknown bare slugs, and >2-segment paths return "".
func TestDetectGitRepoFromCIVariables(t *testing.T) {
	hostEnvVars := []string{
		"GITHUB_SERVER_URL",
		"CI_SERVER_HOST", "CI_SERVER_URL", "CI_PROJECT_URL",
		"CI_FORGE_URL", "CI_REPO_CLONE_URL", "CI_REPO_LINK",
		"DRONE_GIT_HTTP_URL", "DRONE_REPO_LINK", "DRONE_REMOTE_URL",
	}
	for _, tc := range []struct {
		env  map[string]string
		want string
	}{
		// GitHub Actions (public github.com vs private GHES).
		{env: map[string]string{"GITHUB_REPOSITORY": "keploy/keploy"}, want: "keploy/keploy"},
		{env: map[string]string{"GITHUB_REPOSITORY": "keploy/keploy", "GITHUB_SERVER_URL": "https://github.com"}, want: "keploy/keploy"},
		{env: map[string]string{"GITHUB_REPOSITORY": "acme/payments", "GITHUB_SERVER_URL": "https://github.acme.internal"}, want: ""},
		{env: map[string]string{"GITHUB_REPOSITORY": "acme/web.app"}, want: "acme/web.app"},
		{env: map[string]string{"GITHUB_REPOSITORY": "github.com/acme/shop"}, want: ""},
		// Bitbucket Cloud (always bitbucket.org).
		{env: map[string]string{"BITBUCKET_REPO_FULL_NAME": "acme/shop"}, want: "acme/shop"},
		// Woodpecker CI (public forge URL vs missing/private forge URL).
		{env: map[string]string{"CI_REPO": "keploy/enterprise", "CI_FORGE_URL": "https://github.com"}, want: "keploy/enterprise"},
		{env: map[string]string{"CI_REPO": "keploy/enterprise", "CI_REPO_CLONE_URL": "https://github.com/keploy/enterprise.git"}, want: "keploy/enterprise"},
		{env: map[string]string{"CI_REPO": "acme/private"}, want: ""},
		{env: map[string]string{"CI_REPO": "acme/private", "CI_FORGE_URL": "https://gitea.acme.internal"}, want: ""},
		// GitLab CI (gitlab.com 2-segment vs self-hosted or >2 segments).
		{env: map[string]string{"CI_PROJECT_PATH": "acme/shop", "CI_SERVER_HOST": "gitlab.com"}, want: "acme/shop"},
		{env: map[string]string{"CI_PROJECT_PATH": "acme/shop/", "CI_SERVER_URL": "https://gitlab.com"}, want: "acme/shop"},
		{env: map[string]string{"CI_PROJECT_PATH": "acme/platform/shop", "CI_SERVER_HOST": "gitlab.com"}, want: ""},
		{env: map[string]string{"CI_PROJECT_PATH": "acme/shop", "CI_SERVER_HOST": "gitlab.corp.internal"}, want: ""},
		{env: map[string]string{"CI_PROJECT_PATH": "acme/shop"}, want: ""},
		// Drone CI (public remote URL vs missing/private).
		{env: map[string]string{"DRONE_REPO": "acme/shop", "DRONE_GIT_HTTP_URL": "https://github.com/acme/shop.git"}, want: "acme/shop"},
		{env: map[string]string{"DRONE_REPO": "acme/shop", "DRONE_GIT_HTTP_URL": "https://git.corp.internal/acme/shop.git"}, want: ""},
		{env: map[string]string{"DRONE_REPO": "acme/shop"}, want: ""},
		// Explicit public-host URL variables.
		{env: map[string]string{"BUILDKITE_REPO": "git@github.com:acme/shop.git"}, want: "acme/shop"},
		{env: map[string]string{"BUILDKITE_REPO": "https://github.com/acme/shop.git"}, want: "acme/shop"},
		{env: map[string]string{"BUILDKITE_REPO": "ssh://git@github.com:22/acme/shop"}, want: "acme/shop"},
		{env: map[string]string{"BUILDKITE_REPO": "github.com:acme/shop.git"}, want: "acme/shop"},
		{env: map[string]string{"BUILDKITE_REPO": "github.com/acme/shop"}, want: "acme/shop"},
		{env: map[string]string{"BUILDKITE_REPO": "https://git.corp.internal/acme/shop.git"}, want: ""},
		{env: map[string]string{"BUILDKITE_REPO": "gitlab.example.com/acme/sub/shop"}, want: ""},
		{env: map[string]string{"CIRCLE_REPOSITORY_URL": "git@github.com:keploy/keploy.git"}, want: "keploy/keploy"},
		{env: map[string]string{"BUILD_REPOSITORY_URI": "https://github.com/acme/shop"}, want: "acme/shop"},
		{env: map[string]string{"GIT_URL": "https://github.com/keploy/enterprise.git"}, want: "keploy/enterprise"},
		{env: map[string]string{"CODEBUILD_SOURCE_REPO_URL": "https://github.com/acme/shop.git"}, want: "acme/shop"},
		{env: map[string]string{"bamboo_planRepository_repositoryUrl": "git@bitbucket.org:acme/shop.git"}, want: "acme/shop"},
		// Bare-slug vars without a verified public host are omitted; fallback to next public URL var works.
		{env: map[string]string{"BUILD_REPOSITORY_NAME": "acme/shop"}, want: ""},
		{env: map[string]string{"APPVEYOR_REPO_NAME": "acme/shop"}, want: ""},
		{env: map[string]string{"BUILD_REPOSITORY_NAME": "shop", "BUILD_REPOSITORY_URI": "https://github.com/acme/shop"}, want: "acme/shop"},
		{env: map[string]string{"BUILD_REPOSITORY_NAME": "shop", "BUILD_REPOSITORY_URI": "https://acme@dev.azure.com/acme/shop/_git/shop"}, want: ""},
		{env: map[string]string{"GITHUB_REPOSITORY": "shop", "GIT_URL": "git@github.com:keploy/k8s-env.git"}, want: "keploy/k8s-env"},
		{env: map[string]string{"BUILDKITE_REPO": "https://github.com/shop", "CI_REPO": "acme/shop", "CI_FORGE_URL": "https://github.com"}, want: "acme/shop"},
		{env: map[string]string{"HARNESS_REPO": "acme/my shop", "GIT_URL": "https://github.com/acme/shop.git"}, want: "acme/shop"},
		{env: map[string]string{"DRONE_REPO": "user@acme/shop", "GIT_URL": "https://github.com/acme/shop.git"}, want: "acme/shop"},
		// The first public-host variable wins, in enterprise's order.
		{env: map[string]string{"GITHUB_REPOSITORY": "keploy/keploy", "GIT_URL": "https://github.com/acme/shop.git"}, want: "keploy/keploy"},
	} {
		for _, v := range ciRepoVars {
			t.Setenv(v, "")
		}
		for _, v := range hostEnvVars {
			t.Setenv(v, "")
		}
		for k, v := range tc.env {
			t.Setenv(k, v)
		}
		if got := ciRepo(); got != tc.want {
			t.Errorf("%v: ciRepo() = %q, want %q", tc.env, got, tc.want)
		}
	}
}

// A checkout's remote names a repository only when it is a URL or SCP-like
// remote on publicGitHosts with exact 2-segment owner/repo.
func TestRemoteRepo(t *testing.T) {
	for raw, want := range map[string]string{
		"https://github.com/acme/shop.git\n":      "acme/shop",
		"git@github.com:acme/shop.git":            "acme/shop",
		"ssh://git@github.com:22/acme/shop":       "acme/shop",
		"ssh://git@host:2222/acme/shop":           "",
		"https://git.corp.internal/acme/shop.git": "",
		"/srv/git/acme/shop.git":                  "",
		"../acme/shop":                            "",
		"github.com/acme/shop":                    "",
		"github.com:acme/shop":                    "acme/shop",
		"github.com:443/acme/shop":                "",
		"C:/src/acme/shop":                        "",
		"dir/git@host:acme/shop":                  "",
		"https://github.com/acme/shop/tree/main":  "",
		"https://github.com/443/shop":             "",
		"https://github.com/acme/..":              "",
		"\x00https://github.com/acme/shop":        "",
		"":                                        "",
	} {
		if got := remoteRepo(raw); got != want {
			t.Errorf("remoteRepo(%q) = %q, want %q", raw, got, want)
		}
	}
	for _, tc := range []struct {
		raw, want string
		url       bool
	}{
		{"github.com/acme/shop", "acme/shop", true},
		{"github.com/acme/shop", "", false},
		{"acme.io/backend/api", "", false},
		{"acme.io/backend/api", "", true},
		{"x.y/keploy/z", "", false},
		{"x.y/keploy/z/extra", "", true},
		{"acme/sub/shop", "", true},
		{"acme/shop", "", true},
	} {
		if got := normalizeRepo(tc.raw, tc.url); got != tc.want {
			t.Errorf("normalizeRepo(%q, %v) = %q, want %q", tc.raw, tc.url, got, tc.want)
		}
	}
	// Each URL variable may hold a public host URL without its scheme. Named here,
	// not read from ciRepoURLVars: a name dropped from it must fail a row.
	for _, name := range []string{
		"CIRCLE_REPOSITORY_URL", "BUILDKITE_REPO", "BUILD_REPOSITORY_URI",
		"bamboo_planRepository_repositoryUrl", "GIT_URL", "CODEBUILD_SOURCE_REPO_URL",
	} {
		for _, k := range ciRepoVars {
			t.Setenv(k, "")
		}
		t.Setenv(name, "github.com/acme/shop")
		if got := detectGitRepo(); got != "acme/shop" {
			t.Errorf("%s=github.com/acme/shop: detectGitRepo() = %q, want acme/shop", name, got)
		}
	}
}

func TestNormalizeRepoStripsQueryFragmentAndDropsLocalUserPaths(t *testing.T) {
	for _, tc := range []struct {
		name   string
		raw    string
		remote string
		ciURL  string
		ciSlug string
	}{
		{
			name:   "https query token and fragment stripped",
			raw:    "https://github.com/org/repo.git?private_token=tok123#main",
			remote: "org/repo",
			ciURL:  "org/repo",
			ciSlug: "org/repo",
		},
		{
			name:   "https query token without .git stripped",
			raw:    "https://github.com/org/repo?token=abc",
			remote: "org/repo",
			ciURL:  "org/repo",
			ciSlug: "org/repo",
		},
		{
			name:   "scp fragment stripped",
			raw:    "git@github.com:org/repo.git#ref",
			remote: "org/repo",
			ciURL:  "org/repo",
			ciSlug: "org/repo",
		},
		{
			name:   "https trailing slash before query stripped",
			raw:    "https://github.com/org/repo.git/?token=abc",
			remote: "org/repo",
			ciURL:  "org/repo",
			ciSlug: "org/repo",
		},
		{
			name:   "file url linux home dropped",
			raw:    "file:///home/alice/src/payments.git",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "file url uppercase macos home dropped",
			raw:    "FILE:///Users/alice/app.git",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "file url localhost tmp dropped",
			raw:    "file://localhost/tmp/repo.git",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "absolute unix path dropped",
			raw:    "/home/alice/payments",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "relative dot path dropped",
			raw:    "./alice/payments",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "relative parent path dropped",
			raw:    "../alice/payments",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "windows backslash drive path dropped",
			raw:    `C:\Users\alice\payments`,
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "windows forward slash drive path dropped",
			raw:    "C:/Users/alice/payments",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "tilde user path dropped",
			raw:    "~alice/payments",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "tilde home path dropped",
			raw:    "~/payments",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "ssh tilde user path dropped",
			raw:    "ssh://git.example.com/~alice/payments.git",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "scp tilde user path dropped",
			raw:    "git@host-a.example:~alice/payments.git",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "absolute non-home unix path dropped",
			raw:    "/srv/git/x/y.git",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "mid-path tilde user repo dropped",
			raw:    "https://host.example/scm/~u/r.git",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "mid-path percent-encoded uppercase tilde dropped",
			raw:    "https://host.example/scm/%7Eu/r.git",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "mid-path percent-encoded lowercase tilde dropped",
			raw:    "https://host.example/scm/%7eu/r.git",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "windows drive non-users path dropped",
			raw:    "D:/src/u/r",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "uppercase file scheme non-home path dropped",
			raw:    "FILE:///srv/u/r.git",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "ssh nested export home path dropped",
			raw:    "ssh://host.example/export/home/alice/payments.git",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "ssh nested wsl users path dropped",
			raw:    "ssh://host.example/mnt/c/Users/alice/payments.git",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "scp nas volume homes path dropped",
			raw:    "host.example:/volume1/homes/alice/r.git",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "ssh home directory path dropped",
			raw:    "ssh://host.example/home/alice/payments.git",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "ssh macos users directory path dropped",
			raw:    "ssh://git.example.com/Users/alice/payments.git",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "slug home three-segment user path dropped",
			raw:    "home/alice/payments",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "slug users three-segment user path dropped",
			raw:    "Users/alice/payments",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "ssh two-segment home path dropped",
			raw:    "ssh://host.example/home/jane",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "scp two-segment home path dropped",
			raw:    "host.example:/home/jane",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "scp two-segment macos users path dropped",
			raw:    "host.example:/Users/alice.git",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "scp nas volume homes two-segment user path dropped",
			raw:    "nas.example:/volume1/homes/jane.git",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "owner named home over https dropped (deliberate privacy under-report)",
			raw:    "https://gitlab.com/home/payments",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "owner named users over https dropped (deliberate privacy under-report)",
			raw:    "https://github.com/users/app.git",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "owner named home over scp dropped (deliberate privacy under-report)",
			raw:    "git@github.com:home/payments.git",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "owner named home as slug dropped (deliberate privacy under-report)",
			raw:    "home/payments",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "repo named home dropped (deliberate privacy under-report)",
			raw:    "https://github.com/org/home.git",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "subgroup repo named home dropped (deliberate privacy under-report)",
			raw:    "https://gitlab.com/org/team/home.git",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "homebrew org preserved (not matched as home segment)",
			raw:    "https://github.com/homebrew/brew.git",
			remote: "homebrew/brew",
			ciURL:  "homebrew/brew",
			ciSlug: "homebrew/brew",
		},
		{
			name:   "homebrew 3-segment subgroup dropped under exact 2-segment rule",
			raw:    "https://gitlab.com/homebrew/team/proj",
			remote: "",
			ciURL:  "",
			ciSlug: "",
		},
		{
			name:   "userspace org preserved (not matched as users segment)",
			raw:    "git@github.com:userspace/app.git",
			remote: "userspace/app",
			ciURL:  "userspace/app",
			ciSlug: "userspace/app",
		},
		{
			name:   "valid https remote preserved",
			raw:    "https://github.com/keploy/keploy.git",
			remote: "keploy/keploy",
			ciURL:  "keploy/keploy",
			ciSlug: "keploy/keploy",
		},
		{
			name:   "valid scp remote preserved",
			raw:    "git@github.com:org/repo.git",
			remote: "org/repo",
			ciURL:  "org/repo",
			ciSlug: "org/repo",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := remoteRepo(tc.raw); got != tc.remote {
				t.Errorf("remoteRepo(%q) = %q, want %q", tc.raw, got, tc.remote)
			}
			if got := normalizeRepo(tc.raw, true); got != tc.ciURL {
				t.Errorf("normalizeRepo(%q, true) = %q, want %q", tc.raw, got, tc.ciURL)
			}
			if got := normalizeRepo(tc.raw, false); got != tc.ciSlug {
				t.Errorf("normalizeRepo(%q, false) = %q, want %q", tc.raw, got, tc.ciSlug)
			}
		})
	}
}

// TestSharedGitRepoVectors verifies PublicGitHosts, NormalizePublicGitRepo, and
// DetectCIRepo against the canonical shared corpus copied from
// keploy/telemetry/analytics_schema.json (source of truth across telemetry,
// VS Code, OSS, and enterprise).
func TestSharedGitRepoVectors(t *testing.T) {
	raw, err := os.ReadFile("git_repo_vectors.json")
	if err != nil {
		t.Fatalf("read shared corpus: %v", err)
	}
	var corpus struct {
		PublicGitHosts []string `json:"public_git_hosts"`
		Remotes        []struct {
			Input      string `json:"input"`
			WantClient string `json:"want_client"`
		} `json:"remotes"`
		CIEnvs []struct {
			Env  map[string]string `json:"env"`
			Want string            `json:"want"`
		} `json:"ci_envs"`
	}
	if err := json.Unmarshal(raw, &corpus); err != nil {
		t.Fatalf("unmarshal shared corpus: %v", err)
	}
	wantHosts := make(map[string]struct{}, len(corpus.PublicGitHosts))
	for _, h := range corpus.PublicGitHosts {
		wantHosts[h] = struct{}{}
	}
	if !reflect.DeepEqual(PublicGitHosts, wantHosts) {
		t.Fatalf("PublicGitHosts = %v, want %v (keep synced with keploy/telemetry/analytics_schema.json)", PublicGitHosts, wantHosts)
	}
	if len(corpus.Remotes) < 30 || len(corpus.CIEnvs) < 20 {
		t.Fatalf("shared corpus unexpectedly small: %d remotes, %d ci_envs", len(corpus.Remotes), len(corpus.CIEnvs))
	}
	for _, vec := range corpus.Remotes {
		if got := NormalizePublicGitRepo(vec.Input, true); got != vec.WantClient {
			t.Errorf("NormalizePublicGitRepo(%q, true) = %q, want %q", vec.Input, got, vec.WantClient)
		}
	}
	for _, vec := range corpus.CIEnvs {
		getenv := func(k string) string { return vec.Env[k] }
		if got := DetectCIRepo(getenv); got != vec.Want {
			t.Errorf("DetectCIRepo(%v) = %q, want %q", vec.Env, got, vec.Want)
		}
	}
}

// TestDetectGitRepoRemoteOriginFallback verifies end-to-end that detectGitRepo's
// local `git config --get remote.origin.url` fallback drops a private remote
// and emits owner/repo only for a public-host remote.
func TestDetectGitRepoRemoteOriginFallback(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not in PATH")
	}
	for _, v := range ciRepoVars {
		t.Setenv(v, "")
	}
	for _, v := range []string{
		"GITHUB_SERVER_URL", "CI_SERVER_HOST", "CI_SERVER_URL", "CI_PROJECT_URL",
		"CI_REPO_CLONE_URL", "CI_REPO_LINK", "CI_FORGE_URL",
		"DRONE_GIT_HTTP_URL", "DRONE_REPO_LINK", "DRONE_SERVER_HOST", "DRONE_REMOTE_URL",
	} {
		t.Setenv(v, "")
	}

	tmp := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = tmp
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}
	runGit("init", "-q")
	runGit("remote", "add", "origin", "git@git.corp.internal:acme/payments.git")

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origWD)
		gitRepoOnce.Once = sync.Once{}
		gitRepoOnce.repo = ""
	})
	if err := os.Chdir(tmp); err != nil {
		t.Fatalf("chdir %s: %v", tmp, err)
	}

	gitRepoOnce.Once = sync.Once{}
	gitRepoOnce.repo = ""
	if got := detectGitRepo(); got != "" {
		t.Fatalf("private remote.origin.url: detectGitRepo() = %q, want empty", got)
	}

	runGit("remote", "set-url", "origin", "https://github.com/keploy/samples-go.git")
	gitRepoOnce.Once = sync.Once{}
	gitRepoOnce.repo = ""
	if got := detectGitRepo(); got != "keploy/samples-go" {
		t.Fatalf("public remote.origin.url: detectGitRepo() = %q, want keploy/samples-go", got)
	}
}
