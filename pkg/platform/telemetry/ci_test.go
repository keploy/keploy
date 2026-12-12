package telemetry

import "testing"

// A remote in git's SCP-like form on an IPv6 host brackets it, as git writes
// it (git@[fd00::1]:owner/repo.git, or [git@fd00::1]:owner/repo.git), and the
// path follows the "]:". Taken from the first colon, which is the address's,
// the repository came out as ":1]:owner/repo". Both readers take it so: a
// checkout's remote (remoteRepo) and a CI variable holding a git URL
// (normalizeRepo with url). The CI variable's reader also takes a remote
// with neither a user nor a dotted host ("[fd00::1]:owner/repo") and one
// with no host (":owner/repo"). git reads both as ssh remotes (a colon
// before any slash), and remoteRepo reads none from either by design: an
// scp-like remote names a repository only with a user or a dotted host. A
// bracketed host is the remote's host whole, so a dotted one
// ("[::ffff:10.0.0.1]", an IPv4 address mapped) passes that rule.
func TestNormalizeRepoTakesAnIPv6Host(t *testing.T) {
	for _, c := range []struct{ raw, remote, ci string }{
		{"git@[fd00::1]:owner/repo.git", "owner/repo", "owner/repo"},
		{"git@[::1]:owner/repo", "owner/repo", "owner/repo"},
		{"[git@fd00::1]:owner/repo.git", "owner/repo", "owner/repo"},
		{"[fd00::1]:owner/repo", "", "owner/repo"},
		{"[::ffff:10.0.0.1]:owner/repo", "owner/repo", "owner/repo"},
		{":owner/repo", "", "owner/repo"},
		{"git@[fd00::1]:/owner/repo.git", "owner/repo", "owner/repo"},
		{"git@[fd00::1]", "", ""},
		{"git@[fd00::1]/owner/repo", "", ""},
		{"git@[fd00::1]:repo", "", ""},
		{"ssh://git@[fd00::1]:2222/owner/repo.git", "owner/repo", "owner/repo"},
		{"git@github.com:owner/repo.git", "owner/repo", "owner/repo"},
		{"git@10.0.0.1:owner/repo.git", "owner/repo", "owner/repo"},
		{"https://github.com/owner/repo.git", "owner/repo", "owner/repo"},
		{"owner/repo", "", "owner/repo"},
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

// detectGitRepo reads the slug of the repository a CI run builds from the
// first provider variable that names one, whether it holds a slug or a git
// URL, before it would ask git; the rows are enterprise's CIRepo rows.
func TestDetectGitRepoFromCIVariables(t *testing.T) {
	for _, tc := range []struct {
		env  map[string]string
		want string
	}{
		{env: map[string]string{"GITHUB_REPOSITORY": "keploy/keploy"}, want: "keploy/keploy"},
		{env: map[string]string{"CI_REPO": "keploy/enterprise"}, want: "keploy/enterprise"},
		{env: map[string]string{"CI_PROJECT_PATH": "acme/platform/shop"}, want: "acme/platform/shop"},
		{env: map[string]string{"BUILDKITE_REPO": "git@github.com:acme/shop.git"}, want: "acme/shop"},
		{env: map[string]string{"BUILDKITE_REPO": "https://github.com/acme/shop.git"}, want: "acme/shop"},
		{env: map[string]string{"BUILDKITE_REPO": "ssh://git@github.com:22/acme/shop"}, want: "acme/shop"},
		{env: map[string]string{"BUILDKITE_REPO": "github.com:acme/shop.git"}, want: "acme/shop"},
		{env: map[string]string{"BUILD_REPOSITORY_NAME": "acme/shop"}, want: "acme/shop"},
		// A git URL without its scheme: exactly host/owner/repo, and only
		// from a variable that holds a URL.
		{env: map[string]string{"BUILDKITE_REPO": "github.com/acme/shop"}, want: "acme/shop"},
		{env: map[string]string{"BUILDKITE_REPO": "gitlab.example.com/acme/sub/shop"}, want: "gitlab.example.com/acme/sub/shop"},
		// A slug's dotted first group is a GitLab group, not a host.
		{env: map[string]string{"CI_PROJECT_PATH": "acme.io/backend/api"}, want: "acme.io/backend/api"},
		{env: map[string]string{"CI_PROJECT_PATH": "x.y/keploy/z"}, want: "x.y/keploy/z"},
		{env: map[string]string{"GITHUB_REPOSITORY": "github.com/acme/shop"}, want: "github.com/acme/shop"},
		{env: map[string]string{"GITHUB_REPOSITORY": "acme/web.app"}, want: "acme/web.app"},
		// The URL variables: CircleCI, Azure, Jenkins, CodeBuild.
		{env: map[string]string{"CIRCLE_REPOSITORY_URL": "git@github.com:keploy/keploy.git"}, want: "keploy/keploy"},
		{env: map[string]string{"BUILD_REPOSITORY_URI": "https://github.com/acme/shop"}, want: "acme/shop"},
		{env: map[string]string{"GIT_URL": "https://github.com/keploy/enterprise.git"}, want: "keploy/enterprise"},
		{env: map[string]string{"CODEBUILD_SOURCE_REPO_URL": "https://github.com/acme/shop.git"}, want: "acme/shop"},
		// A variable that names no repository is read past, to the URL
		// beside it: Azure Repos' bare name.
		{env: map[string]string{"BUILD_REPOSITORY_NAME": "shop", "BUILD_REPOSITORY_URI": "https://acme@dev.azure.com/acme/shop/_git/shop"}, want: "acme/shop/_git/shop"},
		{env: map[string]string{"GITHUB_REPOSITORY": "shop", "GIT_URL": "git@github.com:keploy/k8s-env.git"}, want: "keploy/k8s-env"},
		{env: map[string]string{"CI_PROJECT_PATH": "acme.inc/shop"}, want: "acme.inc/shop"},
		{env: map[string]string{"CI_PROJECT_PATH": "acme/shop/"}, want: "acme/shop"},
		{env: map[string]string{"APPVEYOR_REPO_NAME": "acme/shop"}, want: "acme/shop"},
		{env: map[string]string{"bamboo_planRepository_repositoryUrl": "git@bitbucket.org:acme/shop.git"}, want: "acme/shop"},
		// No owner: a URL to a host's root, a value with a space, an @.
		{env: map[string]string{"BUILDKITE_REPO": "https://github.com/shop", "CI_REPO": "acme/shop"}, want: "acme/shop"},
		{env: map[string]string{"HARNESS_REPO": "acme/my shop", "APPVEYOR_REPO_NAME": "acme/shop"}, want: "acme/shop"},
		{env: map[string]string{"DRONE_REPO": "user@acme/shop", "APPVEYOR_REPO_NAME": "acme/shop"}, want: "acme/shop"},
		// A colon after the first slash is not an scp-like remote's.
		{env: map[string]string{"CI_PROJECT_PATH": "acme/x:y/shop", "APPVEYOR_REPO_NAME": "acme/shop"}, want: "acme/shop"},
		// The first variable that names one wins, in enterprise's order.
		{env: map[string]string{"GITHUB_REPOSITORY": "keploy/keploy", "APPVEYOR_REPO_NAME": "acme/shop"}, want: "keploy/keploy"},
	} {
		for _, v := range ciRepoVars {
			t.Setenv(v, "")
		}
		for k, v := range tc.env {
			t.Setenv(k, v)
		}
		if got := detectGitRepo(); got != tc.want {
			t.Errorf("%v: detectGitRepo() = %q, want %q", tc.env, got, tc.want)
		}
	}
}

// A checkout's remote names a repository only as a URL or an scp-like
// remote; git reads any other value as a local path. The CI variables are
// read the same, but a variable that holds a slug never takes a dotted first
// group for a host.
func TestRemoteRepo(t *testing.T) {
	for raw, want := range map[string]string{
		"https://github.com/acme/shop.git\n": "acme/shop",
		"git@github.com:acme/shop.git":       "acme/shop",
		"ssh://git@host:2222/acme/shop":      "acme/shop",
		"/srv/git/acme/shop.git":             "",
		"../acme/shop":                       "",
		"github.com/acme/shop":               "",
		"github.com:acme/shop":               "acme/shop",
		"C:/src/acme/shop":                   "",
		"dir/git@host:acme/shop":             "",
		"":                                   "",
	} {
		if got := remoteRepo(raw); got != want {
			t.Errorf("remoteRepo(%q) = %q, want %q", raw, got, want)
		}
	}
	for _, tc := range []struct {
		raw, want string
		url       bool
	}{
		{"acme.io/backend/api", "acme.io/backend/api", false},
		{"acme.io/backend/api", "backend/api", true},
		{"x.y/keploy/z", "x.y/keploy/z", false},
		{"x.y/keploy/z/extra", "x.y/keploy/z/extra", true},
		{"acme/sub/shop", "acme/sub/shop", true},
		{"acme/shop", "acme/shop", true},
	} {
		if got := normalizeRepo(tc.raw, tc.url); got != tc.want {
			t.Errorf("normalizeRepo(%q, %v) = %q, want %q", tc.raw, tc.url, got, tc.want)
		}
	}
	// Each URL variable may hold a URL without its scheme. Named here, not
	// read from ciRepoURLVars: a name dropped from it must fail a row.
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
			name:   "homebrew subgroup preserved (not matched as home segment)",
			raw:    "https://gitlab.com/homebrew/team/proj",
			remote: "homebrew/team/proj",
			ciURL:  "homebrew/team/proj",
			ciSlug: "homebrew/team/proj",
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
