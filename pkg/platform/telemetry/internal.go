package telemetry

import (
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// InternalEnv set to 1 or true (any case, spaces ignored) emits the raw
// keploy_internal_env=true fact on events so server-side ingest can classify
// test machines, e2e drives, and CI runs from one shared rule set. Any other
// value omits the fact.
const InternalEnv = "KEPLOY_INTERNAL"

// InvokerEnv names what started this CLI, as the tool that started it says
// (the VS Code extension, a CI template): "ci" means a CI job, even where the
// job's container carries none of its runner's variables.
const InvokerEnv = "KEPLOY_INVOKER"

// AgentFlag is the agent's hidden flag that forwards explicit KEPLOY_INTERNAL
// from the client to a native agent across sudo. The agent sets InternalEnv
// from it (MarkInternal) so its events carry the same explicit raw fact.
const AgentFlag = "keploy-internal"

// Raw-fact meta property names attached by sendEvent so ingest can classify
// runs from a single server-side rule set without client-side verdicts.
const (
	ciSystemHostKey        = "ci_system_host"
	internalBoxSentinelKey = "internal_box_sentinel"
	keployInternalEnvKey   = "keploy_internal_env"

	// Reserved legacy and removed keys that sendEvent never emits and never
	// accepts from a caller's meta map or GlobalMap.
	githubRepositoryOwnerKey = "github_repository_owner"
	internalMetaKey          = "internal"
	internalWhyMetaKey       = "internal_why"

	// defaultTeleHost is defaultTeleURL's host, which a Go test binary never
	// sends to (sendsTo).
	defaultTeleHost = "telemetry.keploy.io"
)

// reservedMetaKeys are keys sendEvent never accepts from caller metadata or
// GlobalMap: raw environment/host facts and legacy client-verdict keys.
var reservedMetaKeys = []string{
	ciSystemHostKey,
	githubRepositoryOwnerKey,
	internalBoxSentinelKey,
	keployInternalEnvKey,
	internalMetaKey,
	internalWhyMetaKey,
}

func isReservedMetaKey(k string) bool {
	return slices.Contains(reservedMetaKeys, k)
}

var ciSystemHostVars = []string{"CI_SYSTEM_HOST", "CI_SYSTEM_URL"}

// Test seams for host-level sentinel file detection (local stat only; never
// makes a network call).
var (
	hostSentinelMu          sync.RWMutex
	hostSentinelDisabled    int
	hostSentinelPaths       = defaultHostSentinelPaths
	statSentinelPath        = os.Stat
	hostSentinelStatTimeout = 100 * time.Millisecond
)

// disableHostSentinelForTest disables host-level sentinel file detection for
// the duration of tb so tests stay hermetic on machines that carry
// /etc/keploy-internal, ~/.keploy/internal, or %ProgramData%\keploy\internal.
// Refcounted so overlapping tests never corrupt each other's state.
func disableHostSentinelForTest(tb testing.TB) {
	tb.Helper()
	hostSentinelMu.Lock()
	hostSentinelDisabled++
	hostSentinelMu.Unlock()
	tb.Cleanup(func() {
		hostSentinelMu.Lock()
		hostSentinelDisabled--
		hostSentinelMu.Unlock()
	})
}

func defaultHostSentinelPaths() []string {
	var paths []string
	if runtime.GOOS == "windows" {
		if pd := strings.TrimSpace(os.Getenv("ProgramData")); pd != "" {
			paths = append(paths, filepath.Join(pd, "keploy", "internal"))
		}
	} else {
		paths = append(paths, "/etc/keploy-internal")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		paths = append(paths, filepath.Join(home, ".keploy", "internal"))
	}
	return paths
}

func hostSentinelPresent() bool {
	hostSentinelMu.RLock()
	disabled := hostSentinelDisabled > 0
	pathsFn := hostSentinelPaths
	statFn := statSentinelPath
	hostSentinelMu.RUnlock()
	if disabled {
		return false
	}
	for _, p := range pathsFn() {
		if p == "" {
			continue
		}
		if _, err := statFn(p); err == nil {
			return true
		}
	}
	return false
}

func hostSentinelPresentBounded() bool {
	hostSentinelMu.RLock()
	disabled := hostSentinelDisabled > 0
	timeout := hostSentinelStatTimeout
	hostSentinelMu.RUnlock()
	if disabled {
		return false
	}
	done := make(chan bool, 1)
	go func() {
		done <- hostSentinelPresent()
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case ok := <-done:
		return ok
	case <-timer.C:
		return false
	}
}

// keployInternalEnvSet reports whether InternalEnv is explicitly set to 1 or
// true (case-insensitive, surrounding whitespace ignored).
func keployInternalEnvSet() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(InternalEnv))) {
	case "1", "true":
		return true
	}
	return false
}

// extractHost parses a bare hostname, host:port, or URL and returns its
// trimmed lowercase hostname without trailing dots, or "" if invalid/empty.
func extractHost(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	return strings.TrimRight(strings.ToLower(strings.TrimSpace(u.Hostname())), ".")
}

// isWoodpeckerOrDroneCI reports whether Woodpecker or Drone CI is active
// (CI=woodpecker, CI=drone, WOODPECKER=true, WOODPECKER_*, CI_PIPELINE_NUMBER,
// or DRONE=true), while rejecting environments where another named CI provider
// (such as GitHub Actions or GitLab CI) is active or where WOODPECKER/DRONE is
// explicitly false.
func isWoodpeckerOrDroneCI() bool {
	_, provider := detectCI()
	switch provider {
	case "woodpecker":
		if w := os.Getenv("WOODPECKER"); w != "" {
			return ciValueSaysCI(w)
		}
		return true
	case "drone":
		return ciValueSaysCI(os.Getenv("DRONE"))
	case "", "unknown":
		// Fall through to Woodpecker/Drone-specific markers (e.g. CI=drone,
		// or CI=true with CI_PIPELINE_NUMBER or WOODPECKER_*).
	default:
		return false
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("CI")), "drone") {
		return true
	}
	if strings.TrimSpace(os.Getenv("CI_PIPELINE_NUMBER")) != "" {
		return true
	}
	for _, entry := range os.Environ() {
		if k, v, ok := strings.Cut(entry, "="); ok && strings.HasPrefix(k, "WOODPECKER_") && strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

var keployDotComHostRe = regexp.MustCompile(`^([a-z0-9-]+\.)*keploy\.com$`)

// isKeployDotComHost reports whether a normalized lowercase hostname (with
// trailing dots already stripped) is keploy.com or a valid subdomain of
// keploy.com. Customer CI hostnames and IPs never match and are never sent.
func isKeployDotComHost(host string) bool {
	return keployDotComHostRe.MatchString(host)
}

// ciSystemHost returns the normalized CI server hostname from CI_SYSTEM_HOST
// or CI_SYSTEM_URL when Woodpecker or Drone CI is active AND the host is
// keploy.com or a subdomain of keploy.com. Non-Keploy hosts and IPs return "".
func ciSystemHost() string {
	if !isWoodpeckerOrDroneCI() {
		return ""
	}
	for _, name := range ciSystemHostVars {
		if h := extractHost(os.Getenv(name)); h != "" {
			if isKeployDotComHost(h) {
				return h
			}
			return ""
		}
	}
	return ""
}

// attachRawFacts adds non-empty raw environment facts to meta without making
// any client-side internal/customer classification verdict. Host sentinel stat
// runs asynchronously inside sendEvent's goroutine so a slow home filesystem
// never delays commands.
func attachRawFacts(meta map[string]interface{}) {
	if host := ciSystemHost(); host != "" {
		meta[ciSystemHostKey] = host
	}
	if keployInternalEnvSet() {
		meta[keployInternalEnvKey] = true
	}
}

// InternalVariables returns the environment variables cleared for hermetic
// cross-package tests: the raw-fact variables read by telemetry helpers plus
// legacy CI variables (such as GITHUB_REPOSITORY_OWNER, which telemetry no
// longer reads) retained so tests clear ambient CI and internal-env state.
func InternalVariables() []string {
	return []string{
		InternalEnv,
		"GITHUB_REPOSITORY",
		"CI_REPO",
		"CI_SYSTEM_HOST",
		"CI_SYSTEM_URL",
		"CI_PIPELINE_NUMBER",
		"GITHUB_REPOSITORY_OWNER",
	}
}

// AgentArgs is what a native agent's launcher appends to its argv: AgentFlag
// ONLY when InternalEnv is explicitly set (1 or true), nothing otherwise. It
// never computes or relays a CI or dev-build verdict as KEPLOY_INTERNAL. Only
// a native launcher passes it, since the agent it starts is this very binary;
// a docker agent gets AgentEnv instead.
func AgentArgs() []string {
	if !keployInternalEnvSet() {
		return nil
	}
	return []string{"--" + AgentFlag}
}

// AgentEnv is the environment entry a launcher puts on an agent it starts in
// a container: InternalEnv=1 ONLY when InternalEnv is explicitly set (1 or
// true), "" otherwise. It never computes or relays a CI or dev-build verdict
// as KEPLOY_INTERNAL.
func AgentEnv() string {
	if !keployInternalEnvSet() {
		return ""
	}
	return InternalEnv + "=1"
}

// MarkInternal sets InternalEnv=1 on a native agent process started with
// AgentFlag, preserving the client's explicit KEPLOY_INTERNAL setting across
// sudo.
func MarkInternal() {
	_ = os.Setenv(InternalEnv, "1")
}

// invokedByCI reports whether InvokerEnv says a CI job started this CLI.
func invokedByCI() bool {
	return strings.TrimSpace(os.Getenv(InvokerEnv)) == "ci"
}

// sendsTo reports whether an event may go to rawURL. A Go test binary sends
// only to an explicit non-default sink (e.g. a local httptest server via
// KEPLOY_TELEMETRY_URL or teleURL set by the test): never to
// telemetry.keploy.io (including trailing-dot spellings) or an empty/invalid
// host, where test runs would pollute production customer analytics.
func sendsTo(rawURL string) bool {
	if !testing.Testing() {
		return true
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.TrimRight(strings.TrimSpace(u.Hostname()), ".")
	return host != "" && !strings.EqualFold(host, defaultTeleHost)
}
