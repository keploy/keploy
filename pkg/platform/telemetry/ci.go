package telemetry

import (
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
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
	"CI_PROJECT_PATH",                     // gitlab-ci: owner/repo (2-segment public gitlab.com only)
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

// detectGitRepo returns the host-less 2-segment owner/repo slug of the
// repository being worked on (e.g. "keploy/keploy") ONLY when the remote or
// CI host is on PublicGitHosts. In CI it checks ciRepoVars in order, reading
// past unqualified/non-public values; otherwise it falls back to the checkout's
// remote.origin.url. Returns "" when nothing names a public-host 2-segment
// repo. It never panics or blocks for more than 2 seconds.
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

// PublicGitHosts is the canonical allowlist of public Git hosting domains.
// Source of truth: keploy/telemetry analytics_schema.json (public_git_hosts),
// verified by TestAnalyticsCatalogFreshness in keploy/telemetry and by the
// shared test-vector corpus in git_repo_vectors.json.
// A client emits git_repo ONLY when the remote/CI host is on this list.
var PublicGitHosts = map[string]struct{}{
	"bitbucket.org": {},
	"codeberg.org":  {},
	"gitea.com":     {},
	"github.com":    {},
	"gitlab.com":    {},
}

var (
	reGitRepoSegment = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	reAllDigits      = regexp.MustCompile(`^[0-9]+$`)
)

func hasASCIIControl(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func isPublicGitHost(host string, allowPort bool) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if at := strings.LastIndexByte(h, '@'); at >= 0 {
		h = h[at+1:]
	}
	if allowPort {
		if colon := strings.LastIndexByte(h, ':'); colon > 0 && !strings.Contains(h, "]") {
			port := h[colon+1:]
			if !reAllDigits.MatchString(port) {
				return false
			}
			h = h[:colon]
		}
	}
	_, ok := PublicGitHosts[h]
	return ok
}

func hostFromURLOrHost(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || hasASCIIControl(s) || strings.ContainsAny(s, " \t\r\n\\") {
		return ""
	}
	if scheme, rest, isURL := strings.Cut(s, "://"); isURL {
		switch strings.ToLower(scheme) {
		case "http", "https", "ssh", "git":
		default:
			return ""
		}
		if i := strings.IndexAny(rest, "?#"); i >= 0 {
			rest = rest[:i]
		}
		host, _, _ := strings.Cut(rest, "/")
		return host
	}
	if colon := scpPathColon(s); colon > 0 && !strings.Contains(s[:colon], "/") {
		return s[:colon]
	}
	if strings.ContainsAny(s, "?#@") {
		return ""
	}
	host, _, _ := strings.Cut(s, "/")
	return host
}

// allSetEnvHostsPublic returns true iff at least one of vars is non-empty AND
// every non-empty variable among vars names a host on PublicGitHosts.
// Contradicting signals (e.g. private CI_SERVER_HOST alongside a public
// CI_PROJECT_URL) fail closed and omit the repo.
func allSetEnvHostsPublic(getenv func(string) string, vars ...string) bool {
	anySet := false
	for _, k := range vars {
		v := strings.TrimSpace(getenv(k))
		if v == "" {
			continue
		}
		anySet = true
		if !isPublicGitHost(hostFromURLOrHost(v), true) {
			return false
		}
	}
	return anySet
}

func ciVarAllowsBareSlug(getenv func(string) string, name string) bool {
	switch name {
	case "GITHUB_REPOSITORY":
		srv := strings.TrimSpace(getenv("GITHUB_SERVER_URL"))
		if srv == "" {
			return true
		}
		return isPublicGitHost(hostFromURLOrHost(srv), true)
	case "BITBUCKET_REPO_FULL_NAME":
		return true
	case "CI_PROJECT_PATH":
		return allSetEnvHostsPublic(getenv, "CI_SERVER_HOST", "CI_SERVER_URL", "CI_PROJECT_URL")
	case "CI_REPO":
		return allSetEnvHostsPublic(getenv, "CI_REPO_CLONE_URL", "CI_REPO_LINK", "CI_FORGE_URL")
	case "DRONE_REPO":
		return allSetEnvHostsPublic(getenv, "DRONE_GIT_HTTP_URL", "DRONE_REPO_LINK", "DRONE_SERVER_HOST", "DRONE_REMOTE_URL")
	default:
		return false
	}
}

// DetectCIRepo returns the public-host 2-segment owner/repo slug from CI
// environment variables read via getenv (exported so enterprise shares a single
// parser implementation with OSS).
func DetectCIRepo(getenv func(string) string) string {
	for _, name := range ciRepoVars {
		raw := getenv(name)
		if raw == "" {
			continue
		}
		if s := normalizeRepo(raw, ciRepoURLVars[name]); s != "" {
			return s
		}
		if ciVarAllowsBareSlug(getenv, name) {
			if s := validatePublicRepoSlug(raw); s != "" {
				return s
			}
		}
	}
	return ""
}

// ciRepo is the slug of the repository a CI run builds: the first of
// ciRepoVars whose value names a public-host 2-segment owner/repo, "" when
// none does (outside CI, private/self-hosted git server, or unknown host).
// It reads the CI provider's variables alone, never the checkout's remote.
func ciRepo() string {
	return DetectCIRepo(os.Getenv)
}

// NormalizePublicGitRepo extracts a host-less 2-segment owner/repo slug from a
// public-host git URL, SCP remote, or (when allowHostPrefix is true) a
// host-prefixed path, returning "" for private hosts, IPs, or >2 segments.
func NormalizePublicGitRepo(raw string, allowHostPrefix bool) string {
	return normalizeRepo(raw, allowHostPrefix)
}

// NormalizeRemoteRepo normalizes a git remote URL or SCP remote against
// PublicGitHosts (exported so enterprise shares one implementation with OSS).
func NormalizeRemoteRepo(raw string) string {
	return remoteRepo(raw)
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

// remoteRepo returns the host-less 2-segment owner/repo slug a checkout's
// remote.origin.url names, ONLY when the remote host is on publicGitHosts.
// Private hosts, IPv4/IPv6 addresses, local paths, >2-segment paths, and
// user-home paths return "".
func remoteRepo(raw string) string {
	s := strings.TrimSpace(raw)
	if !strings.Contains(s, "://") {
		colon := scpPathColon(s)
		if colon <= 0 || strings.Contains(s[:colon], "/") {
			return ""
		}
	}
	return normalizeRepo(s, false)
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

// isDeniedRepoSegment reports whether seg is disallowed as either segment of a
// public 2-segment owner/repo slug (invalid charset, traversal, tilde, or
// local/system directory name).
func isDeniedRepoSegment(seg string) bool {
	if !reGitRepoSegment.MatchString(seg) || seg == "." || seg == ".." {
		return true
	}
	lower := strings.ToLower(seg)
	if strings.HasPrefix(lower, "~") || strings.HasPrefix(lower, "%7e") {
		return true
	}
	switch lower {
	case "home", "homes", "users", "srv", "var", "etc", "tmp", "opt", "usr",
		"root", "private", "mnt", "proc", "sys", "dev", "localhost":
		return true
	}
	return false
}

// isHostOrIPOwner rejects any owner containing '.' (hostnames such as
// gitlab.acme-internal.com or IPv4 addresses such as 10.0.0.5) as well as any
// IP literal accepted by net.ParseIP. The repo segment may keep dots.
func isHostOrIPOwner(owner string) bool {
	return strings.Contains(owner, ".") || net.ParseIP(owner) != nil
}

// validatePublicRepoSlug validates a host-less 2-segment owner/repo slug once
// the caller has already verified the host is on PublicGitHosts.
func validatePublicRepoSlug(raw string) string {
	if raw == "" || hasASCIIControl(raw) {
		return ""
	}
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, " \t\r\n\\?#@:") || strings.HasPrefix(s, "/") || isWindowsDrivePath(s) {
		return ""
	}
	s = strings.TrimRight(s, "/")
	s = strings.TrimSuffix(s, ".git")
	parts := strings.Split(s, "/")
	if len(parts) != 2 {
		return ""
	}
	owner, repo := parts[0], parts[1]
	if isDeniedRepoSegment(owner) || isDeniedRepoSegment(repo) || reAllDigits.MatchString(owner) || isHostOrIPOwner(owner) {
		return ""
	}
	return owner + "/" + repo
}

// normalizeRepo extracts a host-less 2-segment owner/repo slug from a git URL
// ("https://github.com/owner/repo.git", "ssh://git@github.com:22/owner/repo"),
// an SCP-like remote ("git@github.com:owner/repo.git"), or (when allowHostPrefix
// is true) a host-prefixed URL without scheme ("github.com/owner/repo").
//
// ONLY hosts on publicGitHosts are accepted; private/self-hosted domains,
// IPv4/IPv6 addresses, file:// URLs, local/home paths, >2-segment paths, and
// host-less bare paths return "".
func normalizeRepo(raw string, allowHostPrefix bool) string {
	if raw == "" || hasASCIIControl(raw) {
		return ""
	}
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, " \t\r\n\\") ||
		strings.HasPrefix(s, "/") ||
		strings.HasPrefix(s, "./") ||
		strings.HasPrefix(s, "../") ||
		isWindowsDrivePath(s) {
		return ""
	}

	var pathPart string
	if scheme, rest, ok := strings.Cut(s, "://"); ok {
		switch strings.ToLower(scheme) {
		case "http", "https", "ssh", "git":
		default:
			return ""
		}
		if i := strings.IndexAny(rest, "?#"); i >= 0 {
			rest = rest[:i]
		}
		rest = strings.TrimRight(rest, "/")
		host, p, hasPath := strings.Cut(rest, "/")
		if !hasPath || p == "" || !isPublicGitHost(host, true) {
			return ""
		}
		pathPart = p
	} else if colon := scpPathColon(s); colon > 0 && !strings.Contains(s[:colon], "/") {
		host := s[:colon]
		p := s[colon+1:]
		if i := strings.IndexAny(p, "?#"); i >= 0 {
			p = p[:i]
		}
		p = strings.TrimRight(p, "/")
		if p == "" || strings.HasPrefix(p, "/") || !isPublicGitHost(host, false) {
			return ""
		}
		pathPart = p
	} else if allowHostPrefix && !strings.ContainsAny(s, "?#@:") {
		trimmed := strings.TrimRight(s, "/")
		parts := strings.Split(trimmed, "/")
		if len(parts) != 3 || !isPublicGitHost(parts[0], false) {
			return ""
		}
		pathPart = parts[1] + "/" + parts[2]
	} else {
		return ""
	}

	return validatePublicRepoSlug(pathPart)
}
