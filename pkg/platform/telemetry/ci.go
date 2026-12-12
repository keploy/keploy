package telemetry

import (
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// ciProviders maps environment variables to CI provider names.
// More specific checks come first.
var ciProviders = []struct {
	envVar   string
	provider string
}{
	{"GITHUB_ACTIONS", "github-actions"},
	{"GITLAB_CI", "gitlab-ci"},
	{"JENKINS_URL", "jenkins"},
	{"CIRCLECI", "circleci"},
	{"TRAVIS", "travis-ci"},
	{"BUILDKITE", "buildkite"},
	{"TF_BUILD", "azure-pipelines"},
	{"BITBUCKET_PIPELINE_UUID", "bitbucket"},
	{"BITBUCKET_BUILD_NUMBER", "bitbucket"},
	{"CODEBUILD_BUILD_ID", "aws-codebuild"},
	{"TEAMCITY_VERSION", "teamcity"},
	{"DRONE", "drone"},
	{"HARNESS_BUILD_ID", "harness"},
	{"WOODPECKER", "woodpecker"},
	{"SEMAPHORE", "semaphore"},
	{"APPVEYOR", "appveyor"},
	// Bamboo and GoCD set no CI variable: each is known by its own.
	{"bamboo_planKey", "bamboo"},
	{"GO_PIPELINE_LABEL", "gocd"},
	// A pipeline id with no runner named: GitLab's (it sets GITLAB_CI too,
	// read above) and other runners' that copy its variable names.
	{"CI_PIPELINE_ID", "unknown"},
}

// ciRepoVars are the variables in which a CI provider names the repository
// its run builds, in the order enterprise's CLI reads them (its
// pkg/analytics/ci.go), so that an event's git_repo reads the same from either.
var ciRepoVars = []string{
	"GITHUB_REPOSITORY",                   // github-actions: owner/repo
	"CI_PROJECT_PATH",                     // gitlab-ci: group/subgroup/project
	"TRAVIS_REPO_SLUG",                    // travis-ci: owner/repo
	"CIRCLE_REPOSITORY_URL",               // circleci: the git URL
	"BUILDKITE_REPO",                      // buildkite: the git URL
	"BITBUCKET_REPO_FULL_NAME",            // bitbucket: owner/repo
	"BUILD_REPOSITORY_NAME",               // azure-pipelines: owner/repo of a GitHub repo, a bare name in Azure Repos
	"BUILD_REPOSITORY_URI",                // azure-pipelines: the git URL
	"DRONE_REPO",                          // drone: owner/repo
	"CI_REPO",                             // woodpecker: owner/repo
	"SEMAPHORE_GIT_REPO_SLUG",             // semaphore: owner/repo
	"HARNESS_REPO",                        // harness
	"APPVEYOR_REPO_NAME",                  // appveyor: owner/repo
	"bamboo_planRepository_repositoryUrl", // bamboo: the git URL
	"GIT_URL",                             // jenkins (its git plugin): the git URL
	"CODEBUILD_SOURCE_REPO_URL",           // aws-codebuild: the git URL
	// gocd names no repository in its variables.
}

// ciRepoURLVars are the ciRepoVars that hold a git URL. Only theirs may be a
// URL without its scheme, host/owner/repo; every other holds a slug, whose
// dotted first group is a GitLab group (acme.io/backend/api), not a host.
var ciRepoURLVars = map[string]bool{
	"CIRCLE_REPOSITORY_URL": true, "BUILDKITE_REPO": true, "BUILD_REPOSITORY_URI": true,
	"bamboo_planRepository_repositoryUrl": true, "GIT_URL": true, "CODEBUILD_SOURCE_REPO_URL": true,
}

// detectCI returns whether the process is running inside a CI environment
// and the name of the CI provider ("unknown" for a run that names none,
// empty outside CI).
func detectCI() (bool, string) {
	for _, p := range ciProviders {
		if os.Getenv(p.envVar) != "" {
			return true, p.provider
		}
	}
	ci := os.Getenv("CI")
	if !ciValueSaysCI(ci) {
		return false, ""
	}
	// Woodpecker sets no WOODPECKER variable: every step has
	// CI=woodpecker, its system name, beside CI_REPO.
	if strings.EqualFold(strings.TrimSpace(ci), "woodpecker") {
		return true, "woodpecker"
	}
	return true, "unknown"
}

// ciValueSaysCI is how a value of the CI variable is read, as enterprise's
// CLI reads it (its CIValueSaysCI): CI=false, CI=0 or CI=no says this is NOT
// CI (a developer's shell that exports it, a runner told so), and so does an
// empty one; any other value counts.
func ciValueSaysCI(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "false", "0", "no":
		return false
	}
	return true
}

// gitRepoOnce caches the result of the (potentially slow) git command.
var gitRepoOnce struct {
	sync.Once
	repo string
}

// detectGitRepo returns the slug of the repository being worked on (e.g.
// "keploy/keploy"; a GitLab project keeps its groups). In CI it is the first
// of ciRepoVars whose value names one: a variable that names none (Azure
// Repos' bare BUILD_REPOSITORY_NAME) is read past, to the URL beside it.
// Otherwise it is read from the checkout's remote.origin.url. Returns "" if
// nothing names one. It never panics or blocks for more than 2 seconds.
func detectGitRepo() string {
	// 1. CI variables first (fast, always available in CI)
	if s := ciRepo(); s != "" {
		return s
	}

	// 2. Fall back to local .git (cached; runs git only once per process)
	gitRepoOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "git", "config", "--get", "remote.origin.url")
		cmd.Stderr = io.Discard
		out, err := cmd.Output()
		if err == nil {
			gitRepoOnce.repo = remoteRepo(string(out))
		}
	})
	return gitRepoOnce.repo
}

// ciRepo is the slug of the repository a CI run builds: the first of
// ciRepoVars whose value names one, "" when none does (outside CI, or a
// provider that names none). It reads the CI provider's variables alone,
// never the checkout's remote.
func ciRepo() string {
	for _, name := range ciRepoVars {
		if s := normalizeRepo(os.Getenv(name), ciRepoURLVars[name]); s != "" {
			return s
		}
	}
	return ""
}

// detectCIOrInvoker is detectCI, and CI too where InvokerEnv says a CI job
// started this CLI: a job's container, or a step that cleared its runner's
// variables, carries no variable detectCI reads, and its events said
// invoker=ci with is_ci false. Such a run names no provider ("unknown").
func detectCIOrInvoker() (bool, string) {
	if ci, provider := detectCI(); ci {
		return ci, provider
	}
	if invokedByCI() {
		return true, "unknown"
	}
	return false, ""
}

// CIVariables returns the CI environment variables cleared for hermetic
// cross-package tests: the variables read by detectCIOrInvoker plus legacy
// runner markers (such as ACT, which telemetry no longer reads) retained so
// tests clear ambient runner state (including in GitHub Actions or Woodpecker).
func CIVariables() []string {
	vars := make([]string, 0, len(ciProviders)+3)
	vars = append(vars, "CI", InvokerEnv, "ACT")
	for _, p := range ciProviders {
		vars = append(vars, p.envVar)
	}
	return vars
}

// remoteRepo is the slug a checkout's remote.origin.url names. Only a URL
// with a scheme or an scp-like [user@]host:owner/repo (no slash before the
// colon, and a user or a dotted host, so that a drive letter's C:/src is
// not one) names one. Any other value names none: a local path
// (/srv/git/shop, ../shop) and, by design, an scp-like remote with neither
// a user nor a dotted host (buildhost:owner/repo, [fd00::1]:owner/repo),
// which git reads as an ssh remote.
func remoteRepo(raw string) string {
	s := strings.TrimSpace(raw)
	host := s
	if i := scpPathColon(s); i >= 0 {
		host = s[:i]
	}
	if !strings.Contains(s, "://") && (strings.Contains(host, "/") || !strings.ContainsAny(host, "@.")) {
		return ""
	}
	return normalizeRepo(s, true)
}

// scpPathColon is the colon an SCP-like remote's path follows, -1 for none:
// its first colon, or, where a "[" before it brackets the host as git writes
// an IPv6 one (git@[fd00::1]:owner/repo, [git@fd00::1]:owner/repo), the colon
// after the "]", the host's own colons being the address's.
func scpPathColon(raw string) int {
	colon := strings.IndexByte(raw, ':')
	open := strings.IndexByte(raw, '[')
	if colon < 0 || open < 0 || open > colon {
		return colon
	}
	end := strings.Index(raw[open:], "]:")
	if end < 0 {
		return -1
	}
	return open + end + 1
}

func isWindowsDrivePath(s string) bool {
	return len(s) >= 3 &&
		((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')) &&
		s[1] == ':' &&
		(s[2] == '/' || s[2] == '\\')
}

// isLocalOrUserPath reports whether s looks like a user home directory path
// (any segment equal to "home", "homes", or "users" regardless of depth, or
// any segment starting with "~" or "%7e", case-insensitively). Dropping any
// depth deliberately accepts a small under-report (e.g. an org or repo named
// "home" or "users") so two-segment user-home remotes like ssh://host/home/jane,
// host:/home/jane, or nas:/volume1/homes/jane.git can never leak an OS
// username. Exact segment matching preserves prefixes such as "homebrew".
func isLocalOrUserPath(s string) bool {
	for _, seg := range strings.Split(s, "/") {
		lower := strings.ToLower(seg)
		if strings.HasPrefix(lower, "~") || strings.HasPrefix(lower, "%7e") {
			return true
		}
		if lower == "home" || lower == "homes" || lower == "users" {
			return true
		}
	}
	return false
}

// normalizeRepo reads owner/repo from a slug ("owner/repo", a GitLab path
// "group/sub/project"), a URL ("https://host/owner/repo.git",
// "ssh://git@host/owner/repo"), an scp-like remote ("git@host:owner/repo.git",
// "host:owner/repo" with no user, or an IPv6 host in brackets,
// "git@[fd00::1]:owner/repo") and, when url says the value is a git
// URL, one without its scheme ("github.com/owner/repo": exactly a dotted host,
// an owner and a repo). A slug keeps a dotted first group: a GitLab group may
// hold a dot (acme.io/backend/api), and x.y/keploy/z is not keploy's. Query
// strings and fragments are stripped before extraction, and file:// URLs,
// local filesystem paths, tilde user paths, and any path containing a "home",
// "homes", or "users" segment return "" (deliberate privacy-biased
// under-report so two-segment user-home remotes never leak an OS username). A
// value with no owner, or with a space, an @, a backslash, or a colon left in
// it, is "".
func normalizeRepo(raw string, url bool) string {
	s := strings.TrimSpace(raw)
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	if s == "" ||
		strings.HasPrefix(s, "/") ||
		strings.HasPrefix(s, "./") ||
		strings.HasPrefix(s, "../") ||
		strings.HasPrefix(s, "\\") ||
		isWindowsDrivePath(s) {
		return ""
	}
	s = strings.TrimRight(s, "/")
	if scheme, rest, ok := strings.Cut(s, "://"); ok {
		if strings.EqualFold(scheme, "file") {
			return ""
		}
		_, s, _ = strings.Cut(rest, "/") // the path after the host
	} else if i := scpPathColon(s); i >= 0 && !strings.Contains(s[:i], "/") {
		s = s[i+1:] // [user@]host:owner/repo, an IPv6 host in brackets
	} else if host, rest, ok := strings.Cut(s, "/"); ok && url && strings.Contains(host, ".") && strings.Count(rest, "/") == 1 {
		s = rest // host/owner/repo
	}
	s = strings.Trim(s, "/")
	s = strings.TrimSuffix(s, ".git")
	s = strings.Trim(s, "/")
	if !strings.Contains(s, "/") || strings.ContainsAny(s, " \t@:\\") || isLocalOrUserPath(s) {
		return ""
	}
	return s
}
