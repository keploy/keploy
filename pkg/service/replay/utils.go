package replay

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/docker/go-connections/nat"
	"github.com/olekukonko/tablewriter"
	"github.com/olekukonko/tablewriter/tw"
	"go.uber.org/zap"

	// "encoding/json"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg"
	matcherUtils "go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/engine"
	"go.keploy.io/server/v3/utils"
)

// healthPollInterval is how often the --health-url probe is retried while waiting for 2xx.
const healthPollInterval = 500 * time.Millisecond

// healthProbeTimeout bounds TCP dial and TLS handshake on a single GET attempt
// to --health-url. Once connected, the request inherits the caller's poll
// context instead of aborting after 1s, so a slow-booting server never ends up
// with abandoned concurrent health requests still running when test-1 starts.
const healthProbeTimeout = 1 * time.Second

// healthPoller is swapped out in tests; production wires to net/http via httpHealthPoll.
var healthPoller = httpHealthPoll

// healthClient is httpHealthPoll's client: the poll's connection to the app is
// kept for its next poll, and closed once waitForAppReady is over. Kept open,
// it would be one more of keploy's connections the app holds as it stops, and
// an app that waits for its open connections then (Python's ThreadingTCPServer
// joins each one's thread) could not stop.
var healthClient = newHealthClient()

func newHealthClient() *http.Client {
	var tr *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
		tr = base.Clone()
	} else {
		tr = &http.Transport{
			ForceAttemptHTTP2: true,
		}
	}
	tr.DialContext = (&net.Dialer{
		Timeout:   healthProbeTimeout,
		KeepAlive: 30 * time.Second,
	}).DialContext
	tr.TLSHandshakeTimeout = healthProbeTimeout
	return &http.Client{Transport: tr}
}

// httpHealthPoll issues a single GET to url and reports whether it returned a
// 2xx status. Non-2xx, transport errors, and dial/TLS/context timeouts all
// report false; the caller decides whether to retry.
//
// TCP dial and TLS handshake are bounded by healthProbeTimeout so an
// unreachable port or stalled handshake fails fast. Once connected, the
// request waits on ctx (the overall poll ceiling / cancellation) rather than
// canceling after 1s: servers such as Dropwizard/Jetty or Spring/Tomcat open
// their listen socket before servlet initialization completes, and canceling
// connected probes every second queues multiple abandoned GETs in the server
// that then race with the first replayed tests (polluting per-test dedup
// coverage and consuming per-test mocks).
//
// The response body is drained (io.Copy to io.Discard) before Close so the underlying
// TCP connection can be returned to healthClient's keep-alive pool and reused by the
// next poll iteration. Without the drain, net/http treats the connection as dirty and opens
// a new socket every 500ms, which is pure overhead against an endpoint we are going to hit
// many times in a row. The drain begins once the app has answered (its status line and
// headers are in), so it is bounded by healthProbeTimeout: a body that never ends or
// trickles (a streamed answer, an HTTP/1.1 answer with no length on a connection the
// server keeps open) cannot hold the poll to its ceiling, and a body cut there only costs
// the connection, never a request still waiting for its answer.
func httpHealthPoll(ctx context.Context, url string) bool {
	if ctx.Err() != nil {
		return false
	}
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	resp, err := healthClient.Do(req)
	if err != nil {
		return false
	}
	drainBound := time.AfterFunc(healthProbeTimeout, cancel)
	_, _ = io.Copy(io.Discard, resp.Body)
	drainBound.Stop()
	_ = resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

// sanitizeHealthURL returns a log-safe rendering of a --health-url value.
// The raw string is operator-supplied and can legitimately carry secrets:
// basic-auth userinfo (e.g. https://user:pw@host/healthz), API tokens in
// the query string (...?token=abc), or session fragments. Emitting any of
// those to zap fields would leak them into structured log sinks, tailing
// aggregators, and error-reporting backends. We strip userinfo, query,
// and fragment; scheme + host + path is enough signal to diagnose a
// misconfigured poll target.
//
// On unparseable input we return a fixed placeholder — the operator
// already gets the raw reason via the separate "reason" field in the
// invalid-URL Error log, so we don't need to echo the raw string back.
// targetLogName is a URL that names where the tests or a probe go (a base
// path, a --health-url) as a log line names it: its scheme, its host by its
// labels' shape beside its tag in the session ctx carries
// (models.HostLogName: an IP address whole, with no tag) and its path's shape
// (utils.URLPathShape), never its user, query or fragment. A host name is
// traffic (an application's own name, a tenant's subdomain): the console and
// the report name it whole. "" for "", and "<unparseable-url-withheld>" for
// one that does not parse.
// localConsoleMu guards localConsoleWriter for concurrent writes and test
// overrides. Lines written through writeLocalConsoleLine go only to the
// terminal (os.Stdout by default) — never through zap, never to the log file
// core, and never to Sentry/SES.
var (
	localConsoleMu     sync.Mutex
	localConsoleWriter io.Writer = os.Stdout
)

// useClearLocalLogNames reports whether this process is writing to a local
// developer CLI (explicitly opted in via cfg.LocalCLILogs, not inside a
// container or CI, and not capturing into a debug bundle or shared/uploaded
// log). Fails closed (false) when cfg is nil or LocalCLILogs is false (e.g.
// embedded k8s-proxy replay).
func useClearLocalLogNames(cfg *config.Config) bool {
	if cfg == nil || !cfg.LocalCLILogs || cfg.InDocker {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("KEPLOY_INDOCKER")), "true") {
		return false
	}
	if strings.TrimSpace(os.Getenv("KEPLOY_DEBUG_FILE")) != "" {
		return false
	}
	if v := strings.TrimSpace(os.Getenv("KEPLOY_SHAPE_LOGS")); v == "1" || strings.EqualFold(v, "true") {
		return false
	}
	if strings.TrimSpace(os.Getenv("CI")) != "" {
		return false
	}
	return true
}

// writeLocalConsoleLine prints a clear local-CLI hint directly to the console
// writer (never through zap or the log file) when useClearLocalLogNames(cfg)
// is true.
func writeLocalConsoleLine(cfg *config.Config, format string, args ...any) {
	if !useClearLocalLogNames(cfg) {
		return
	}
	localConsoleMu.Lock()
	w := localConsoleWriter
	if w != nil {
		_, _ = fmt.Fprintf(w, format, args...)
	}
	localConsoleMu.Unlock()
}

func targetLogName(ctx context.Context, raw string) string {
	return targetLogNameIn(models.LogKeys(ctx), raw)
}

// targetLogNameIn is targetLogName under keys (the process's for nil).
func targetLogNameIn(keys *models.LogKeySession, raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u == nil {
		return "<unparseable-url-withheld>"
	}
	out := keys.HostLogName(u.Host) + utils.URLPathShape(u)
	if u.Scheme != "" {
		out = u.Scheme + "://" + out
	}
	return out
}

func sanitizeHealthURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u == nil {
		return "<unparseable-health-url-redacted>"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// validateHealthURL checks that s is a syntactically usable HTTP(S) URL for
// http.NewRequestWithContext — i.e. it has a scheme of http or https and a
// non-empty host. We intentionally keep validation purely syntactic: no DNS
// resolution, no TCP dial, no HEAD probe. The poll loop is what actually
// confirms reachability; this function only exists to fail fast on operator
// typos (missing scheme, "not-a-url", stray whitespace) so we don't burn the
// whole HealthPollTimeout window on errors that will never succeed.
//
// Returns ("", true) when the URL is usable, and (reason, false) otherwise
// with a short human-readable reason the caller can surface to the operator.
func validateHealthURL(s string) (string, bool) {
	u, err := url.Parse(s)
	if err != nil {
		// Why, never the URL: url.Parse's error quotes the URL whole, its
		// host too, and the reason is logged (a host name is traffic).
		var ue *url.Error
		if errors.As(err, &ue) {
			return ue.Err.Error(), false
		}
		return "not a URL", false
	}
	switch u.Scheme {
	case "http", "https":
	case "":
		return "missing scheme (expected http:// or https://)", false
	default:
		return "unsupported scheme " + fmt.Sprintf("%q", u.Scheme) + " (expected http or https)", false
	}
	if u.Host == "" {
		return "missing host", false
	}
	return "", true
}

// dockerPublishedHostPort returns the first host (ip, port) that a docker
// `-p/--publish` mapping in cmd exposes on the host, so a docker-run replay can
// gate on the app actually listening before firing requests. The mappings are
// those of a docker or podman run (or create) in cmd, read from its own
// options before the image (engine.Publishes): a native app's -p, or a
// container's own argument after its image, is no mapping, and often a
// password (./app -p <password>, sshpass -p <password>). It reads each
// mapping as the shell hands it to docker (shellWord), then as docker does
// (publishedHostAddr): `hostPort:containerPort` and
// `hostIP:hostPort:containerPort`, an IPv6 hostIP bracketed or not, with an
// optional `/tcp` suffix. It returns ok=false — keeping the pure --delay
// behavior — for native apps, container-only publishes (random host
// port), port ranges and UDP or SCTP ports, so it never guesses a wrong port
// to wait on. err names the first mapping it cannot read a host address from
// by its place among the command's mappings alone: the mapping is the user's
// command, and its variables keploy's environment, which no log line takes.
func dockerPublishedHostPort(cmd string) (host, port string, ok bool, err error) {
	for n, spec := range engine.Publishes(cmd) {
		h, p, waitable, err := publishedHostAddr(shellWord(spec))
		if err != nil {
			return "", "", false, fmt.Errorf("docker reads no host address in the command's port mapping number %d (its -p or --publish)", n+1)
		}
		if waitable {
			return h, p, true, nil
		}
	}
	return "", "", false, nil
}

// shellWord is a -p value as the shell keploy runs the command in (sh -c)
// hands it to docker: one pair of quotes around it taken off, and its
// variables ($PORT, ${PORT}, ${PORT:-8080}) expanded from keploy's own
// environment, which the command runs with, unless the quotes are single.
// An unset variable expands to nothing, as in the shell: "${PORT}:8080" is
// ":8080", a random host port. A command that sets the variable itself
// before docker runs (PORT=1; docker run -p $PORT:80) is read with keploy's
// value; the wait then says every so often which address it waits on.
func shellWord(w string) string {
	if len(w) >= 2 && (w[0] == '"' || w[0] == '\'') && w[len(w)-1] == w[0] {
		if w[0] == '\'' {
			return w[1 : len(w)-1]
		}
		w = w[1 : len(w)-1]
	}
	return interpolate(w, os.LookupEnv)
}

// publishedHostAddr is the host address one port mapping in docker's short
// syntax, [ip:][hostPort:]containerPort[/proto], publishes. It is read with
// docker's own parser (nat.ParsePortSpec, which docker run and compose-go
// use), never split on its colons: an IPv6 ip has colons of its own, and
// "[::1]:8080:8080" read that way named host "[", where no wait for the
// application ever ends. No ip is 127.0.0.1.
//
// waitable is false for a mapping that names no single TCP host port: a bare
// container port, an empty or zero host port (docker picks one: "8080",
// "[::1]::8080", "0:8080"), a range, or a UDP or SCTP port, which never
// accepts a TCP connection. err is a mapping docker refuses: one with no IP
// address where its ip goes, or no port number where its ports go.
func publishedHostAddr(spec string) (host, port string, waitable bool, err error) {
	mappings, err := nat.ParsePortSpec(strings.TrimSpace(spec))
	if err != nil {
		return "", "", false, err
	}
	if len(mappings) != 1 {
		return "", "", false, nil // a range of container ports
	}
	m := mappings[0]
	if m.Port.Proto() != "tcp" || m.Binding.HostPort == "" || m.Binding.HostPort == "0" || strings.Contains(m.Binding.HostPort, "-") {
		return "", "", false, nil
	}
	host = m.Binding.HostIP
	if host == "" {
		host = "127.0.0.1"
	}
	return host, m.Binding.HostPort, true, nil
}

// composePublishedHostPort finds the host port the application's service
// publishes in a docker-compose file, so a compose replay gets the same
// readiness gate a `docker run -p` replay already gets.
//
// Without it, compose apps have no gate at all: dockerPublishedHostPort only
// recognises -p/--publish on the command line, and `docker compose up` carries
// none, so the fixed --delay is the entire protection. That is not a
// theoretical gap — keploy's own generated compose holds the application behind
// the agent's ready-file healthcheck, so on a contended
// machine the app starts as the delay expires, the first test window opens
// while the app is still booting, and its bootstrap queries are scored against
// a per-test pool that has nothing in it. The app then dies on a refused
// dependency and every test in the set fails, while the diagnostic points at
// the mocks and tells the user to re-record.
//
// Conservative like its sibling: it returns ok=false rather than guess. The
// service is identified by container_name so a multi-service stack cannot be
// mistaken for the app, falling back to a lone port-publishing service only
// when the stack is unambiguous. Short and long port syntax are both read;
// ranges and container-only publishes are skipped because neither names a host
// port to wait on. err is the app's service's first port entry it cannot read
// a host address from.
func composePublishedHostPort(cmd, containerName string) (host, port string, ok bool, err error) {
	path, ok := composeFileFromCommand(cmd)
	if !ok {
		return "", "", false, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", false, nil
	}
	// The file's variables, as compose expands them: from the environment,
	// then the project's .env.
	env := composeEnv(cmd, []string{path})
	var doc struct {
		Services map[string]struct {
			ContainerName string      `yaml:"container_name"`
			Ports         []yaml.Node `yaml:"ports"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return "", "", false, nil
	}

	// A service whose port entry cannot be read publishes something all the
	// same: it is a candidate, and its error is what it gives.
	type candidate struct {
		host, port string
		err        error
	}
	var byName, only []candidate
	published := 0
	for _, svc := range doc.Services {
		h, p, found, err := firstComposeHostPort(svc.Ports, env)
		if !found && err == nil {
			continue
		}
		published++
		only = append(only, candidate{h, p, err})
		if containerName != "" && svc.ContainerName == containerName {
			byName = append(byName, candidate{h, p, err})
		}
	}
	if len(byName) == 1 {
		return byName[0].host, byName[0].port, byName[0].err == nil, byName[0].err
	}
	// No container_name match: only trust the stack when exactly one service
	// publishes anything, so a db or cache port is never mistaken for the app.
	if published == 1 {
		return only[0].host, only[0].port, only[0].err == nil, only[0].err
	}
	return "", "", false, nil
}

// composeFileFromCommand returns the compose file the command operates on,
// honouring an explicit -f/--file and otherwise falling back to the names
// docker compose itself looks for in the working directory.
func composeFileFromCommand(cmd string) (string, bool) {
	fields := strings.Fields(cmd)
	isCompose := false
	for i, f := range fields {
		if f == "compose" || strings.HasPrefix(f, "docker-compose") || strings.HasPrefix(f, "podman-compose") {
			isCompose = true
		}
		if (f == "-f" || f == "--file") && i+1 < len(fields) {
			return fields[i+1], true
		}
	}
	if !isCompose {
		return "", false
	}
	for _, name := range []string{"compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml"} {
		if _, err := os.Stat(name); err == nil {
			return name, true
		}
	}
	return "", false
}

// firstComposeHostPort reads the first entry that names a host port, in either
// the short form ("8080:80", "127.0.0.1:8080:80", "[::1]:8080:80") or the
// long form (published: 8080), with its variables expanded from env, and
// either read as docker reads it (publishedHostAddr). Ranges, container-only
// publishes, a host port of 0 or one a variable left empty (docker picks
// one), and UDP or SCTP ports are skipped: none gives a single port that a
// TCP connection can be waited on. err is an entry it cannot read a host
// address from.
func firstComposeHostPort(ports []yaml.Node, env envLookup) (host, port string, ok bool, err error) {
	for i := range ports {
		n := &ports[i]
		entry, spec := n.Value, ""
		switch n.Kind {
		case yaml.ScalarNode:
			spec = interpolate(n.Value, env)
		case yaml.MappingNode:
			var long struct {
				Published interface{} `yaml:"published"`
				Target    interface{} `yaml:"target"`
				HostIP    string      `yaml:"host_ip"`
				Protocol  string      `yaml:"protocol"`
			}
			if err := n.Decode(&long); err != nil || long.Published == nil || long.Target == nil {
				continue // no host port (docker picks one), or no target, which compose refuses
			}
			spec = longPortSpec(long.HostIP, long.Published, long.Target, long.Protocol, env)
			entry = spec
		default:
			continue
		}
		h, p, waitable, err := publishedHostAddr(spec)
		if err != nil {
			return "", "", false, fmt.Errorf("ports entry %q: %w", entry, err)
		}
		if waitable {
			return h, p, true, nil
		}
	}
	return "", "", false, nil
}

// longPortSpec is a compose long-form port entry, its variables expanded
// from env, written in docker's short syntax ([host_ip:]published:target
// [/protocol]) so that it is read by the same rules as a short one. An IPv6
// host_ip is bracketed, so one given bracketed ("[::1]") reads as no IP
// address, as docker takes it.
func longPortSpec(hostIP string, published, target interface{}, protocol string, env envLookup) string {
	field := func(s string) string { return strings.TrimSpace(interpolate(s, env)) }
	spec := field(fmt.Sprint(published)) + ":" + field(fmt.Sprint(target))
	if ip := field(hostIP); ip != "" {
		if strings.Contains(ip, ":") {
			ip = "[" + ip + "]"
		}
		spec = ip + ":" + spec
	}
	if proto := field(protocol); proto != "" {
		spec += "/" + proto
	}
	return spec
}

// keployReadinessProbePath is the path the reset-resend readiness probe requests.
// It is deliberately one no real app routes, so a well-behaved server answers it
// with a 404 WITHOUT invoking an application handler — the probe therefore never
// consumes a mock or triggers an app side effect. Any HTTP response to it (the
// 404 included) still proves the proxy→app path is serving.
//
// It is requested with keployReadinessProbeMethod, not GET: a path alone does
// not keep a catch-all route out. Echo (v4.9.0) hands GET
// /keploy/__readiness_probe__ to a `/:param` route, whose handler then queries
// the app's database before any test has opened a window, a call no recorded
// mock can answer.
const keployReadinessProbePath = "/keploy/__readiness_probe__"

// keployReadinessProbeMethod is the method the reserved probe path is requested
// with. Routers answer an OPTIONS for routes registered with other methods
// themselves (Echo 204, gin and net/http 404 or 405; Express, Flask and Spring
// list the allowed methods), so no application handler runs.
const keployReadinessProbeMethod = http.MethodOptions

// resetProbeRequestTimeout bounds a single readiness probe round-trip.
const resetProbeRequestTimeout = 800 * time.Millisecond

// resetProbeInterval is the pause between readiness probe attempts.
const resetProbeInterval = 200 * time.Millisecond

// resolveProbeTarget returns the scheme, host and port the test case's HTTP
// request is ACTUALLY dialed to, so the readiness probe hits the SAME endpoint
// (and address family) the real request will. It must mirror the simulation's
// resolution — the recorded tc.HTTPReq.URL is NOT the dial target: SimulateHTTP
// rewrites it via ResolveTestTarget (ConfigHost/--host override, replaceWith,
// port precedence). In the couchbase suite the recorded host is 127.0.0.1 but
// the default ConfigHost "localhost" rewrites it to localhost → IPv6 ::1, which
// is exactly the path that resets; probing the recorded 127.0.0.1 would gate on
// IPv4 (which never resets) and defeat the fix. Returns ok=false for a nil /
// non-HTTP test case or an unresolvable target (the caller then falls back to
// the docker published-port TCP gate).
//
// It resolves from the pre-template-render URL, so a {{ }} placeholder in the
// host/port (as opposed to the path/query/body, where they actually live) would
// make the probe target diverge from the dial. That is best-effort only and never
// affects correctness, but MIND THE BUDGET, because it differs by caller:
//
//   - waitForResetResendReady bounds a wrong target by resetResendReadyTimeout
//     (5s) and the re-send still runs.
//   - gateOnAppAddress's HTTP stage, via resolveTestSetProbeTarget, is bounded by
//     test.healthPollTimeout instead — 3 minutes by default and operator-
//     configurable. So a target that is resolvable but DEAD (an un-rendered
//     template in the host, or a --host override pointing nowhere) makes the
//     pre-test gate retry until that budget expires before warning and firing
//     anyway, on every test-set.
//
// That residual is deliberate rather than overlooked. Shortening it would take
// the budget away from the case the gate exists for — a cold application start
// measured at ~55s to first serve — and a target this resolver gets wrong is
// almost always one the real dispatch will get wrong too, so the run was going
// to fail regardless. It is bounded, warn-and-proceed, and never turns a passing
// run into a failing one.
//
// published is where the set's tests go in place of their app port
// (pkg.SimulationConfig.PublishedPort), nil when nowhere else: the probe goes
// where the tests will.
func resolveProbeTarget(ctx context.Context, testCfg config.Test, tc *models.TestCase, testSetID string, logger *zap.Logger, published func(context.Context, string, uint16) uint16) (scheme, host, port string, ok bool) {
	if tc == nil || tc.Kind != models.HTTP {
		return "", "", "", false
	}
	urlReplacements, portMappings := mergeReplaceWith(testCfg, testSetID)
	hostToUse := testCfg.Host
	if hostToUse == "" {
		hostToUse = "localhost"
	}
	configPort := effectiveHTTPConfigPort(tc, testCfg)

	target, err := pkg.ResolveTestTarget(tc.HTTPReq.URL, urlReplacements, portMappings, hostToUse, tc.AppPort, configPort, true, logger.With(zap.String("testcase", tc.Name)))
	if err != nil {
		return "", "", "", false
	}
	target = pkg.PublishedTarget(ctx, pkg.SimulationConfig{ConfigPort: configPort, URLReplacements: urlReplacements, PortMappings: portMappings, PublishedPort: published}, tc.HTTPReq.URL, target, tc.AppPort, true)
	u, err := url.Parse(strings.TrimSpace(target))
	if err != nil || u == nil {
		return "", "", "", false
	}
	scheme = u.Scheme
	if scheme != "http" && scheme != "https" {
		return "", "", "", false
	}
	host = u.Hostname()
	if host == "" {
		return "", "", "", false
	}
	port = u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return scheme, host, port, true
}

// isTLSVerificationError reports whether err is the TLS handshake failing on
// certificate VERIFICATION, as opposed to the connection never getting that far.
//
// The distinction is the whole point: an untrusted or mismatched certificate
// means the peer is up, listening, and speaking TLS. A refusal, reset or timeout
// means it is not. A readiness probe cares only about the latter.
func isTLSVerificationError(err error) bool {
	if err == nil {
		return false
	}
	var cve *tls.CertificateVerificationError
	if errors.As(err, &cve) {
		return true
	}
	var unknownAuthority x509.UnknownAuthorityError
	if errors.As(err, &unknownAuthority) {
		return true
	}
	var hostname x509.HostnameError
	if errors.As(err, &hostname) {
		return true
	}
	var invalid x509.CertificateInvalidError
	return errors.As(err, &invalid)
}

// waitForHTTPServing polls until an HTTP round-trip to host:port completes with
// ANY status — proving the proxy→app path actually serves — or ctx expires. A
// transport reset / refusal / timeout counts as not-ready and keeps waiting.
//
// This is the HTTP-level counterpart to a bare TCP-accept gate: docker's
// userland-proxy ACCEPTS a freshly-published host-port connection and only then
// resets it mid-response under load, so a completed TCP handshake does NOT imply
// the next request will land. Only a finished HTTP exchange proves the app is
// truly reachable. Fresh (keep-alive-disabled) connections mirror the real
// per-request connect the proxy resets. The probe hits a keploy-reserved 404
// path (see keployReadinessProbePath) so a well-behaved app answers it without
// invoking a handler; and in the reset (failure) state the userland-proxy resets
// the probe before the app ever sees it, so it never reaches application code.
func waitForHTTPServing(ctx context.Context, scheme, host, port string) error {
	return waitForHTTPServingPath(ctx, scheme, host, port, keployReadinessProbePath)
}

// waitForHTTPServingPath is waitForHTTPServing with an explicit request path, so
// an operator-supplied health path (test.healthPath) can be probed instead of the
// keploy-reserved one. An empty path falls back to the reserved probe path.
//
// The contract is identical either way: ANY completed HTTP response — including
// 404 or 503 — proves the proxy→app path serves, which is the only thing a
// readiness gate needs to know. We deliberately do NOT require 2xx here: a health
// endpoint that reports "unhealthy" has still proved the app is listening and
// answering, and holding replay back for application-level health would turn a
// readiness gate into a liveness policy.
func waitForHTTPServingPath(ctx context.Context, scheme, host, port, path string) error {
	return waitForHTTPServingPathOr(ctx, scheme, host, port, path, nil)
}

// errProbeTargetUnreachable is waitForHTTPServingPathOr giving up on its target
// because giveUp said the host cannot reach it.
var errProbeTargetUnreachable = errors.New("the host cannot reach the probed address")

// waitForHTTPServingPathOr is waitForHTTPServingPath that also stops, with
// errProbeTargetUnreachable, when giveUp (if set) returns true after a failed
// probe.
func waitForHTTPServingPathOr(ctx context.Context, scheme, host, port, path string, giveUp func() bool) error {
	if path == "" {
		path = keployReadinessProbePath
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	// An operator's health path is their endpoint, requested as they would.
	method := http.MethodGet
	if path == keployReadinessProbePath {
		method = keployReadinessProbeMethod
	}
	target := fmt.Sprintf("%s://%s%s", scheme, net.JoinHostPort(host, port), path)
	client := &http.Client{
		Timeout: resetProbeRequestTimeout,
		// Don't follow redirects — any 3xx already proves the app serves.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			// Fresh connection per probe so we exercise the same connect the
			// userland-proxy resets, rather than reusing a warm one.
			DisableKeepAlives: true,
			// Never route a loopback readiness probe through an env proxy.
			Proxy: nil,
		},
	}
	defer client.CloseIdleConnections()

	probe := func() bool {
		req, err := http.NewRequestWithContext(ctx, method, target, nil)
		if err != nil {
			return false
		}
		resp, err := client.Do(req)
		if err != nil {
			// A certificate we do not trust still answers the only question this
			// gate asks. Verification failing means the server completed a TLS
			// handshake and presented a certificate — it is listening and
			// serving; we simply do not vouch for who it is. A self-signed cert
			// is the norm for a local or CI HTTPS fixture, so treating that as
			// "not ready" would burn the whole ceiling on every run.
			//
			// Deliberately NOT solved with InsecureSkipVerify: that disables the
			// check everywhere in this client and is a real finding for scanners
			// to flag. Reading the specific error keeps verification on and only
			// reinterprets its meaning for a readiness decision.
			if isTLSVerificationError(err) {
				return true
			}
			return false // transport reset / refused / timeout → not ready yet
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return true // any HTTP response means the app is serving
	}

	if probe() {
		return nil
	}
	ticker := time.NewTicker(resetProbeInterval)
	defer ticker.Stop()
	for {
		if giveUp != nil && giveUp() {
			return errProbeTargetUnreachable
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if probe() {
				return nil
			}
		}
	}
}

// gateOnAppAddress blocks until host:port looks ready, then returns. It is the
// single implementation behind every pre-test readiness gate.
//
// Two stages, because one is not enough:
//
//  1. TCP accept. Proves something is bound. Works for any protocol, so it is
//     all we can do for a non-HTTP app.
//  2. A real HTTP round-trip, but ONLY when the app is known to serve HTTP.
//
// Stage 2 exists because stage 1 is not sufficient for the case this gate was
// built for. Docker's userland proxy binds and ACCEPTS on the published host
// port as soon as the container is created — before anything inside the
// container is listening — and then RESETS the connection when it cannot reach
// the app. A TCP-accept gate therefore passes instantly and hands replay a port
// that will reset its first request, which is exactly the status_code=0 flake on
// the first test of a set. Only a completed HTTP exchange proves the whole
// proxy→app path carries a request.
//
// "Known to serve HTTP" is not a guess: it is derived from the recorded test set
// (see testSetServesHTTP). If we recorded HTTP requests against this app, the app
// serves HTTP. For a non-HTTP app (MySQL, Redis, a gRPC-only service) stage 2 is
// skipped entirely rather than burning the ceiling on a probe that can never
// parse a response.
//
// For an application whose process keploy runs (ctx marked pkg.EndsWithApp),
// stage 1 has no ceiling: it ends when the address accepts, or when ctx ends
// (the application exited, or the user stopped keploy), and stage 2 is
// bounded by HealthPollTimeout counted from the accept. For any other, both
// stages share HealthPollTimeout counted from the gate's start, as nothing
// but the caller's stop would end a wait with no limit. If stage 1 never
// accepts within the ceiling, the app is not listening and the gate treats it
// as not ready (returning false with an honest reason, never firing tests into
// a refusing port). Past stage 2's ceiling (after TCP has already accepted),
// the gate warns and proceeds. It can only ever wait LONGER than --delay,
// never shorter, and never weakens an assertion.
func gateOnAppAddress(ctx context.Context, logger *zap.Logger, cfg *config.Config, host, port, label string, probe httpProbeTarget) bool {
	ready, _ := gateOnAppAddressStatus(ctx, logger, cfg, host, port, label, probe)
	return ready
}

// gateOnAppAddressStatus is gateOnAppAddress returning the honest not-ready
// reason when stage 1 TCP accept never succeeds within the ceiling (notReady !=
// ""). A context cancellation returns (false, "") so callers still classify
// aborts separately from readiness timeouts.
func gateOnAppAddressStatus(ctx context.Context, logger *zap.Logger, cfg *config.Config, host, port, label string, probe httpProbeTarget) (bool, string) {
	ceiling := cfg.Test.HealthPollTimeout
	if ceiling <= 0 {
		ceiling = config.DefaultHealthPollTimeout
	}
	httpCeiling := ceiling
	if pkg.AppExitEnds(ctx) {
		if waitForAccept(ctx, logger, label, host, port) != nil {
			return false, ""
		}
	} else {
		// keploy does not run the application's process, so no exit of it
		// would end a wait with no limit: both stages share the ceiling. If
		// TCP never accepts within the ceiling, nothing is listening on the
		// port, so treat the app as not ready and never fire tests early.
		deadline := time.Now().Add(ceiling)
		if err := pkg.WaitForPort(ctx, host, port, ceiling); err != nil {
			if ctx.Err() != nil {
				return false, ""
			}
			addr := net.JoinHostPort(host, port)
			logger.Error("app address did not accept a connection within the ceiling; treating app as not ready and firing no tests",
				zap.String("gate", label),
				zap.String("host", models.HostLogName(ctx, host)),
				zap.String("port", port),
				zap.Duration("ceiling", ceiling),
				zap.Error(models.HostsInError(ctx, err, host)))
			return false, fmt.Sprintf("app address %s did not accept a connection within %s", addr, ceiling)
		}
		httpCeiling = time.Until(deadline)
	}
	if ctx.Err() != nil {
		return false, ""
	}

	if !probe.ok || httpCeiling <= 0 {
		return true, ""
	}
	if probe.tcpOnly {
		return gateOnGRPCServing(ctx, logger, label, ceiling, httpCeiling, probe), ""
	}

	hctx, cancel := context.WithTimeout(ctx, httpCeiling)
	defer cancel()

	for {
		// Scheme comes from the resolved target; healthScheme is an explicit
		// override for the rare case an operator needs to force it.
		scheme := probe.scheme
		if forced := strings.TrimSpace(cfg.Test.HealthScheme); forced != "" && !strings.EqualFold(forced, scheme) {
			if strings.EqualFold(forced, "http") || strings.EqualFold(forced, "https") {
				scheme = strings.ToLower(forced)
			}
		}
		err := waitForHTTPServingPathOr(hctx, scheme, probe.host, probe.port, cfg.Test.HealthPath, probe.lostReach(hctx))
		if !errors.Is(err, errProbeTargetUnreachable) {
			return reportHTTPGate(ctx, logger, label, cfg, ceiling, probe, err), ""
		}
		// Chosen before the app listened, and it turns out to listen where the
		// host cannot reach it (only on 127.0.0.1 behind a published port):
		// it would never answer, so probe the set's next test instead.
		logger.Debug("readiness gate: the host cannot reach the probed test's address; probing the next test",
			zap.String("gate", label), zap.String("probeHost", models.HostLogName(ctx, probe.host)), zap.String("probePort", probe.port))
		if probe = probe.src.nextTarget(hctx); !probe.ok {
			logger.Debug("readiness gate: no HTTP test the host can reach; the TCP-accept stage stands", zap.String("gate", label))
			return ctx.Err() == nil, ""
		}
	}
}

// gateOnGRPCServing is the second stage of the readiness gate for a gRPC test
// set: the application answers on the address, not only something accepting
// for it. In a Docker or compose replay, Docker's userland proxy accepts on a
// published port before the application listens behind it, and closes each
// connection it cannot pass on: an accept proves nothing there, and tests fired
// on it fail with "Unavailable … broken pipe" (keploy/enterprise#3693). Past
// its ceiling the gate warns and fires the tests, as the HTTP stage does.
// Returns false only on context cancellation.
func gateOnGRPCServing(ctx context.Context, logger *zap.Logger, label string, ceiling, stage time.Duration, probe httpProbeTarget) bool {
	gctx, cancel := context.WithTimeout(ctx, stage)
	defer cancel()
	if err := waitForGRPCServing(gctx, probe.host, probe.port); err != nil {
		if ctx.Err() != nil {
			return false
		}
		logger.Warn("app address accepted TCP but never answered an HTTP/2 connection preface within --health-poll-timeout; firing tests anyway (gRPC tests may fail with Unavailable)",
			zap.String("gate", label),
			zap.String("probeHost", models.HostLogName(ctx, probe.host)),
			zap.String("probePort", probe.port),
			zap.Duration("ceiling", ceiling),
			zap.Error(err))
		return true
	}
	logger.Debug("app readiness confirmed by an answer to an HTTP/2 connection preface",
		zap.String("gate", label),
		zap.String("probeHost", models.HostLogName(ctx, probe.host)),
		zap.String("probePort", probe.port))
	return true
}

// grpcReadinessPreface is what a gRPC client sends first: the HTTP/2
// connection preface and an empty SETTINGS frame.
var grpcReadinessPreface = append([]byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"), 0, 0, 0, 0x4, 0, 0, 0, 0, 0)

// grpcProbeTry bounds one try of waitForGRPCServing: its dial, and its wait
// for the first byte back.
const grpcProbeTry = time.Second

// waitForGRPCServing tries, until ctx ends, to open a connection to host:port,
// send it the HTTP/2 connection preface, and read a byte back, or, failing
// that, complete or be refused a TLS handshake (grpcAnswers). Any answer is
// the application: a gRPC server answers the preface with its SETTINGS
// frame, and one serving TLS its handshake, while Docker's userland proxy,
// with nothing listening behind it, closes the connection without a word. It returns nil on the first
// answer, and the last try's error when ctx ends first.
func waitForGRPCServing(ctx context.Context, host, port string) error {
	addr := net.JoinHostPort(host, port)
	wait := 100 * time.Millisecond
	var last error
	for {
		last = grpcAnswers(ctx, addr)
		if last == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w (last try: %v)", ctx.Err(), last)
		case <-time.After(wait):
		}
		if wait < time.Second {
			wait *= 2
		}
	}
}

// grpcAnswers is one try of waitForGRPCServing: the plaintext preface (h2c),
// then, when that brings no byte back, a TLS handshake, since a gRPC server
// serving TLS (grpc-go's credentials) closes a plaintext connection
// unanswered. So a TLS application is probed with two connections a try
// until it answers.
func grpcAnswers(ctx context.Context, addr string) error {
	plainErr := grpcAnswersPlain(ctx, addr)
	if plainErr == nil {
		return nil
	}
	if err := grpcAnswersTLS(ctx, addr); err != nil {
		return fmt.Errorf("%w; over TLS: %w", plainErr, err)
	}
	return nil
}

// grpcAnswersTLS opens a TLS connection to addr. A handshake that completes,
// a certificate it cannot verify (the server sent one: it is listening; a
// replay's app commonly serves a self-signed or private-CA certificate), an
// alert the server sends, whenever in the handshake it comes (crypto/tls
// reports one received as a *net.OpError whose Op is "remote error": a
// server that speaks no h2 refuses ALPN so, one that speaks only TLS 1.0/1.1
// refuses the version, one with a trusted certificate that requires a
// client certificate under TLS 1.2 refuses the probe's empty one), or a
// reply that is no TLS record
// at all is a server answering; a connection closed or reset with nothing
// said (Docker's userland proxy with nothing listening behind it) is not.
// Verification stays on: the probe sends no data, and whether the
// certificate is trusted is not what it asks.
// grpcProbeEmptyRootCAs is an empty root pool used by grpcAnswersTLS so
// certificate verification never triggers crypto/x509's lazy system CA bundle
// parse (/etc/ssl/certs) inside the short readiness probe timeout. Verification
// stays enabled (InsecureSkipVerify remains false); any peer presenting a
// certificate fails chain verification against the empty pool with
// CertificateVerificationError, which grpcAnswersTLS accepts as proof that the
// server answered TLS.
var grpcProbeEmptyRootCAs = x509.NewCertPool()

func grpcTLSProbeClientConfig(host string) *tls.Config {
	return &tls.Config{
		ServerName: host,
		NextProtos: []string{"h2"},
		MinVersion: tls.VersionTLS12,
		RootCAs:    grpcProbeEmptyRootCAs,
	}
}

func grpcAnswersTLS(ctx context.Context, addr string) error {
	dctx, cancel := context.WithTimeout(ctx, grpcProbeTry)
	defer cancel()
	raw, err := (&net.Dialer{}).DialContext(dctx, "tcp", addr)
	if err != nil {
		return err
	}
	// A name to verify against, which verification needs: the address's
	// host, or localhost for one that names none (":port"). A mismatch is
	// an unverifiable certificate, an answer all the same.
	host, _, _ := net.SplitHostPort(addr)
	if host == "" {
		host = "localhost"
	}
	conn := tls.Client(raw, grpcTLSProbeClientConfig(host))
	defer func() { _ = conn.Close() }()
	err = conn.HandshakeContext(dctx)
	var alert *net.OpError
	var notTLS tls.RecordHeaderError
	var unverified *tls.CertificateVerificationError
	switch {
	case err == nil, errors.As(err, &unverified), errors.As(err, &alert) && alert.Op == "remote error", errors.As(err, &notTLS):
		return nil
	}
	return err
}

// grpcAnswersPlain sends the plaintext HTTP/2 preface and waits for a byte.
func grpcAnswersPlain(ctx context.Context, addr string) error {
	dctx, cancel := context.WithTimeout(ctx, grpcProbeTry)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(dctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	// ctx's end (keploy stopped, the application exited) ends the read at
	// once, not at the try's deadline.
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
	deadline := time.Now().Add(grpcProbeTry)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)
	if _, err := conn.Write(grpcReadinessPreface); err != nil {
		return fmt.Errorf("send the HTTP/2 preface: %w", err)
	}
	var b [1]byte
	if _, err := io.ReadFull(conn, b[:]); err != nil {
		return fmt.Errorf("no answer to the HTTP/2 preface: %w", err)
	}
	return nil
}

// waitForAccept blocks until host:port accepts a TCP connection, or ctx ends
// (the application exited, or the user stopped keploy): it has no ceiling, so
// an application that starts slowly on a loaded machine is waited for however
// long it takes. When the first try is refused it says, once, that it waits
// and what for: the address's host name by its labels' shape beside its tag
// in ctx's session (models.HostLogName; an IP address whole), in its line and
// in the dial's error. A host name is traffic.
func waitForAccept(ctx context.Context, logger *zap.Logger, label, host, port string) error {
	addr := net.JoinHostPort(host, port)
	return pkg.WaitForAccept(ctx, logger, addr, func(err error) {
		logger.Info(fmt.Sprintf("waiting for the application to accept a connection on %s before the first test; the wait ends when it does, when the application exits, or when keploy is stopped", models.HostLogName(ctx, addr)),
			zap.String("gate", label), zap.Error(models.HostsInError(ctx, err, host)))
	})
}

// reportHTTPGate logs the outcome of gateOnAppAddress's HTTP stage against
// probe and returns what the gate returns. Its lines name the probed host by
// its labels' shape beside its tag in ctx's session (models.HostLogName; an
// IP address whole). err is the stage's end (ctx's), which names no host.
func reportHTTPGate(ctx context.Context, logger *zap.Logger, label string, cfg *config.Config, ceiling time.Duration, probe httpProbeTarget, err error) bool {
	if err != nil {
		if ctx.Err() != nil {
			return false
		}
		logger.Warn("app accepted TCP but never completed an HTTP round-trip within --health-poll-timeout; firing tests anyway (replay may see status_code got=0)",
			zap.String("gate", label),
			zap.String("probeHost", models.HostLogName(ctx, probe.host)),
			zap.String("probePort", probe.port),
			zap.String("probePath", healthProbePathForLog(cfg.Test.HealthPath)),
			zap.Duration("ceiling", ceiling),
			zap.Error(err))
		return true
	}
	logger.Debug("app readiness confirmed by a completed HTTP round-trip",
		zap.String("gate", label),
		zap.String("probeHost", models.HostLogName(ctx, probe.host)),
		zap.String("probePort", probe.port),
		zap.String("probePath", healthProbePathForLog(cfg.Test.HealthPath)))
	return true
}

// healthProbePathForLog reports the path gateOnAppAddress actually requests.
func healthProbePathForLog(configured string) string {
	if configured == "" {
		return keployReadinessProbePath
	}
	if !strings.HasPrefix(configured, "/") {
		return "/" + configured
	}
	return configured
}

// httpProbeTarget is the address a recorded test case actually dials, used as
// the target of the readiness gate (an HTTP round-trip for HTTP sets, or
// an HTTP/2-preface answer when tcpOnly is true for non-HTTP sets such as gRPC).
type httpProbeTarget struct {
	scheme, host, port string
	// appPort is the app's port the test was recorded on, which port leads
	// to; 0 when not known.
	appPort uint16
	ok      bool
	// tcpOnly marks an address the set's tests dial whose kind has no
	// HTTP round-trip to gate on (a gRPC test set): after the TCP accept,
	// the gate waits for an answer to an HTTP/2 connection preface
	// (gateOnGRPCServing) instead.
	tcpOnly bool
	// src, when set, is where the target came from: the gate asks it again
	// while probing, and takes the set's next target from it when the host
	// turns out unable to reach this one.
	src *probeTargetSource
}

// resolveTestSetProbeTarget returns the address the readiness gate should complete
// an HTTP round-trip against, derived from the recorded test set.
//
// This is EVIDENCE, not a guess, and the distinction is the whole point. An
// earlier revision decided only WHETHER to escalate from the test set and then
// escalated against whatever address the docker/compose heuristic produced —
// dockerPublishedHostPort returns the FIRST -p flag it finds, with no check that
// it is the HTTP port. For `-p 5432:5432 -p 8080:8080` that is the database, and
// an HTTP probe against it can never succeed: stage 1 passes instantly because
// the port is bound, then stage 2 burns the entire ceiling on EVERY run before
// warning and proceeding. Same for an operator who points appReadyProbeAddr at a
// non-HTTP service, which its own documentation invites.
//
// resolveProbeTarget mirrors the simulation's own ResolveTestTarget (ConfigHost /
// --host override, replaceWith, port precedence) so the probe hits exactly what
// the test will dial, and is address-family-correct — an IPv6 "localhost" dial is
// gated on the IPv6 path, not a mismatched 127.0.0.1. It is the same resolver the
// reset re-send gate already uses.
//
// A test whose address reach says the host can never reach (in Docker mode, a
// port the run command does not publish) is not evidence of anything: probing it
// spends the whole ceiling on every set. It is skipped for the next test, and
// each address is asked about once here for each app port its tests were
// recorded on: whether an address reaches the app depends on the app port it
// has to lead to, so one test's verdict is not another's when --port sends
// tests recorded on different app ports to one host port. Whether the app
// listens where a published port reaches it is often unknown this early (the
// app is still starting), so the gate asks again while it probes; see
// lostReach.
//
// Returns ok=false when no test case resolves (empty set, non-HTTP set, or an
// unresolvable or unreachable target); the caller then keeps the TCP-accept stage
// only, which is exactly the pre-existing behaviour.
func resolveTestSetProbeTarget(ctx context.Context, testCfg config.Test, testCases []*models.TestCase, testSetID string, logger *zap.Logger, reach pkg.AppPortReachability, published func(context.Context, string, uint16) uint16) httpProbeTarget {
	src := &probeTargetSource{
		testCfg: testCfg, testCases: testCases, testSetID: testSetID, logger: logger,
		reach: reach, published: published, seen: map[string]bool{},
	}
	return src.nextTarget(ctx)
}

// probeTargetForSet is the readiness gate's target for a test set: the
// round-trip probe an HTTP set's resolved target allows, or, when no reachable
// HTTP test resolves, the first reachable non-HTTP (gRPC) target, which is
// gated on its accepting a connection and answering an HTTP/2 connection
// preface (tcpOnly, gateOnGRPCServing).
//
// A gRPC test set has no HTTP round-trip to gate on, so resolveTestSetProbeTarget
// answers ok=false for it and the first test would otherwise fire when --delay
// expires, ready or not: a loaded runner answers its first tests with
// "connection refused", which reads as a failure rather than as an app that was
// not up. A gRPC server has no health URL to point --health-url at, so the
// address the test itself dials is the only evidence available.
//
// Just like HTTP targets, gRPC targets are filtered through reach so an
// unpublished/unreachable Docker port is skipped rather than blocking
// waitForAccept indefinitely.
func probeTargetForSet(ctx context.Context, testCfg config.Test, testCases []*models.TestCase, testSetID string, logger *zap.Logger, reach pkg.AppPortReachability, published func(context.Context, string, uint16) uint16) httpProbeTarget {
	if probe := resolveTestSetProbeTarget(ctx, testCfg, testCases, testSetID, logger, reach, published); probe.ok {
		return probe
	}
	seen := map[string]bool{}
	for _, tc := range testCases {
		host, port, ok := resolveGRPCProbeTarget(ctx, testCfg, tc, testSetID, logger, published)
		if !ok {
			continue
		}
		addr := net.JoinHostPort(host, port)
		key := addr + " for " + strconv.Itoa(int(tc.AppPort))
		if seen[key] {
			continue
		}
		seen[key] = true
		if reach != nil && probeTargetUnreachable(ctx, reach, host, port, tc.AppPort) {
			if logger != nil {
				logger.Debug("readiness gate: not probing a test the host cannot reach",
					zap.String("testcase", tc.Name), zap.String("address", models.HostLogName(ctx, addr)), zap.Uint16("appPort", tc.AppPort))
			}
			continue
		}
		return httpProbeTarget{host: host, port: port, appPort: tc.AppPort, ok: true, tcpOnly: true}
	}
	return httpProbeTarget{}
}

// resolveGRPCProbeTarget resolves the host and port a recorded gRPC test case
// dials, mirroring pkg.SimulateGRPC (test.host, test.grpcPort / protocol.grpc,
// replaceWith, and any dynamically published host port).
func resolveGRPCProbeTarget(ctx context.Context, testCfg config.Test, tc *models.TestCase, testSetID string, logger *zap.Logger, published func(context.Context, string, uint16) uint16) (host, port string, ok bool) {
	if tc == nil || tc.Kind != models.GRPC_EXPORT {
		return "", "", false
	}
	authority := tc.GrpcReq.Headers.PseudoHeaders[":authority"]
	if authority == "" {
		return "", "", false
	}
	h := testCfg.Host
	if h == "" {
		h = "localhost"
	}
	grpcPort := testCfg.GRPCPort
	if ps, has := testCfg.Protocol["grpc"]; has && ps.Port > 0 {
		grpcPort = ps.Port
	}
	urlReplacements, portMappings := mergeReplaceWith(testCfg, testSetID)
	l := logger
	if l == nil {
		l = zap.NewNop()
	}
	target, err := pkg.ResolveTestTarget(authority, urlReplacements, portMappings, h, tc.AppPort, grpcPort, false, l.With(zap.String("testcase", tc.Name)))
	if err != nil {
		return "", "", false
	}
	target = pkg.PublishedTarget(ctx, pkg.SimulationConfig{
		ConfigPort:      grpcPort,
		URLReplacements: urlReplacements,
		PortMappings:    portMappings,
		PublishedPort:   published,
	}, authority, target, tc.AppPort, false)
	th, tp, err := net.SplitHostPort(target)
	if err != nil || th == "" || tp == "" {
		return "", "", false
	}
	return th, tp, true
}

// probeTargetSource walks a test set's HTTP tests, in order, for readiness-gate
// probe targets: each distinct address once for each app port, skipping those
// reach says the host cannot reach.
type probeTargetSource struct {
	testCfg   config.Test
	testCases []*models.TestCase
	testSetID string
	logger    *zap.Logger
	reach     pkg.AppPortReachability
	published func(context.Context, string, uint16) uint16 // resolveProbeTarget's
	next      int                                          // the next test case to look at
	seen      map[string]bool                              // addresses, for an app port, already returned or skipped
}

// nextTarget is the next address the set's tests dial that the host may reach,
// or ok=false when there is none left.
func (s *probeTargetSource) nextTarget(ctx context.Context) httpProbeTarget {
	for s.next < len(s.testCases) {
		tc := s.testCases[s.next]
		s.next++
		if tc == nil || tc.Kind != models.HTTP {
			continue
		}
		scheme, host, port, ok := resolveProbeTarget(ctx, s.testCfg, tc, s.testSetID, s.logger, s.published)
		if !ok {
			continue
		}
		addr := net.JoinHostPort(host, port)
		key := addr + " for " + strconv.Itoa(int(tc.AppPort))
		if s.seen[key] {
			continue
		}
		s.seen[key] = true
		if s.reach != nil && probeTargetUnreachable(ctx, s.reach, host, port, tc.AppPort) {
			s.logger.Debug("readiness gate: not probing a test the host cannot reach",
				zap.String("testcase", tc.Name), zap.String("address", models.HostLogName(ctx, addr)), zap.Uint16("appPort", tc.AppPort))
			continue
		}
		return httpProbeTarget{scheme: scheme, host: host, port: port, appPort: tc.AppPort, ok: true, src: s}
	}
	return httpProbeTarget{}
}

// The gate re-asks whether the host can reach its probe target first after
// probeReachRecheckFirst of failed probes, then at doubling intervals up to
// probeReachRecheckMax: a slow start costs a handful of questions, not one per
// probe. Vars only so tests can shorten them.
var (
	probeReachRecheckFirst = time.Second
	probeReachRecheckMax   = 16 * time.Second
)

// lostReach is the check the gate runs after each failed probe of t: whether
// the host has turned out unable to reach it. It was chosen when the app may
// not have been listening yet; once it is, reach can see that it listens only
// where no published port leads (127.0.0.1 in its container), and a probe
// there would fail until the ceiling. nil when there is nothing to ask.
func (t httpProbeTarget) lostReach(ctx context.Context) func() bool {
	if t.src == nil || t.src.reach == nil {
		return nil
	}
	interval := probeReachRecheckFirst
	due := time.Now().Add(interval)
	return func() bool {
		if time.Now().Before(due) {
			return false
		}
		if interval < probeReachRecheckMax {
			interval = min(2*interval, probeReachRecheckMax)
		}
		due = time.Now().Add(interval)
		return probeTargetUnreachable(ctx, t.src.reach, t.host, t.port, t.appPort)
	}
}

// probeTargetUnreachable asks reach about host:port, for the app's server on
// appPort (0: not known). reach bounds its own wait.
func probeTargetUnreachable(ctx context.Context, reach pkg.AppPortReachability, host, port string, appPort uint16) bool {
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return false
	}
	return reach.UnreachableAppPort(ctx, host, uint16(n), appPort) != ""
}

// appPortReachabilityOf is the instrumentation's AppPortReachability when it
// has one (Docker mode), else nil.
func appPortReachabilityOf(instrumentation Instrumentation) pkg.AppPortReachability {
	if reach, ok := instrumentation.(pkg.AppPortReachability); ok {
		return reach
	}
	return nil
}

// waitForAppReady gates the first test on the user-application being up.
//
// The wait for an application whose process keploy runs (ctx marked
// pkg.EndsWithApp) ends when the application accepts a connection on its
// port, when it exits (its run's context is cancelled), or when the user
// stops keploy: never at a fixed time. A slow start on a loaded machine is
// waited for however long it takes, and one that exits before it accepts
// fires no test.
//
// With Test.HealthURL set we poll it every healthPollInterval (dial and TLS
// handshakes are bounded by healthProbeTimeout, while a connected request
// waits for the poll ceiling so no abandoned health probe runs alongside
// test-1); the first 2xx unblocks at once. If
// HealthPollTimeout passes with no 2xx, keploy says so and waits instead for
// the application to accept a connection on its port (gateOnAppAddresses),
// or, with probing the address disabled, for the health URL's 2xx, saying
// every so often that it still waits. HealthPollTimeout is how long keploy
// asks for an HTTP answer before it settles for that accept, not a time
// after which it fires tests.
//
// With no (or an invalid) HealthURL, keploy waits Test.Delay seconds and then
// for the application to accept a connection on its port.
//
// For an application whose process keploy does not run, nothing but the
// caller's stop would end a wait with no limit, so the bounded waits stay: a
// health URL that does not answer 2xx within HealthPollTimeout falls back to
// the fixed Test.Delay, and an address gate that never accepts TCP within
// HealthPollTimeout treats the app as not ready and fires no tests
// (gateOnAppAddress).
//
// Returns true when the caller should proceed to run tests, false when ctx
// was canceled or when a bounded TCP-accept gate hit its ceiling with nothing
// listening. An invalid HealthURL does NOT cause a false return — callers rely
// on this contract to tell a stop from a misconfiguration (see replay.go).
func waitForAppReady(ctx context.Context, logger *zap.Logger, cfg *config.Config, probe httpProbeTarget) bool {
	ready, _, _ := waitForAppReadyStatus(ctx, logger, cfg, probe)
	return ready
}

// waitForAppReadyStatus is waitForAppReady returning an explicit notReadyReason
// (and the probed host for log redaction) when a bounded TCP-accept gate hits
// its ceiling with nothing listening. A cancelled context returns (false, "", "").
func waitForAppReadyStatus(ctx context.Context, logger *zap.Logger, cfg *config.Config, probe httpProbeTarget) (bool, string, string) {
	// The health poll's connection to the app ends with the wait.
	defer healthClient.CloseIdleConnections()
	delay := time.Duration(cfg.Test.Delay) * time.Second

	healthURL := cfg.Test.HealthURL

	// Fail gracefully on a malformed --health-url instead of burning the entire
	// HealthPollTimeout window on http.NewRequestWithContext errors that
	// will never succeed. Common mistakes: missing scheme ("localhost:8080"),
	// stray whitespace, "not-a-url". net/url.Parse is deliberately lenient,
	// so we also require a non-empty scheme (http/https) and host — matching
	// what net/http's transport actually needs to dial. No DNS, no dial here:
	// just syntactic validation so the operator gets actionable feedback now
	// rather than after 60s of silent retries.
	//
	// On invalid URL we fall back to the fixed-delay path (same as the
	// empty-URL branch) rather than returning false. Returning false here
	// would be classified by callers as TestSetStatusUserAbort + context
	// cancellation, which is a behavior regression vs the pre-health-url
	// fixed-delay sleep. The ERROR log still fires so operators see the
	// misconfig, and the contract of "false with empty reason only on ctx cancel"
	// stays truthful for callers (see replay.go classification of the return).
	if healthURL != "" {
		if reason, ok := validateHealthURL(healthURL); !ok {
			clean := sanitizeHealthURL(healthURL)
			logger.Error("invalid --health-url; falling back to fixed delay",
				zap.String("healthUrl", targetLogName(ctx, clean)),
				zap.String("reason", reason),
				zap.String("next_step", "--health-url must be a full URL with scheme (http:// or https://) and host — fix it or omit to use --delay only"),
			)
			writeLocalConsoleLine(cfg, "invalid --health-url (%s): %s\n", clean, reason)
			healthURL = "" // fall through to the --delay and address-gate branch below
		}
	}

	if healthURL != "" {
		pollCeiling := cfg.Test.HealthPollTimeout
		if pollCeiling <= 0 {
			pollCeiling = config.DefaultHealthPollTimeout
		}
		clean := sanitizeHealthURL(healthURL)
		logger.Info("polling application health endpoint before firing tests",
			zap.String("healthUrl", targetLogName(ctx, clean)),
			zap.Duration("pollTimeout", pollCeiling),
		)
		writeLocalConsoleLine(cfg, "polling application health endpoint: %s (timeout %s)\n", clean, pollCeiling)
		began := time.Now()
		if pollHealthURL(ctx, healthURL, pollCeiling) {
			logger.Debug("health endpoint reported 2xx; proceeding",
				zap.String("healthUrl", targetLogName(ctx, clean)),
			)
			return true, "", ""
		}
		if ctx.Err() != nil {
			return false, "", ""
		}
		if !pkg.AppExitEnds(ctx) {
			// keploy does not run the application's process, so no exit of
			// it would end a wait with no limit: the fixed --delay, then
			// the first test.
			logger.Info("health probe timed out, falling back to fixed delay — raise --health-poll-timeout (or test.healthPollTimeout in keploy.yml) or point --health-url at an endpoint that returns 2xx sooner",
				zap.String("healthUrl", targetLogName(ctx, sanitizeHealthURL(healthURL))),
				zap.Duration("pollTimeout", pollCeiling),
				zap.Duration("fallbackDelay", delay),
			)
			fallbackTimer := time.NewTimer(delay)
			defer fallbackTimer.Stop()
			select {
			case <-fallbackTimer.C:
				return true, "", ""
			case <-ctx.Done():
				return false, "", ""
			}
		}
		if cfg.Test.DisableAppReadyProbe {
			// No probe of the app's address is allowed here, so the health
			// URL, which the user asked for, stays what the wait is for,
			// and it says every so often that it still waits.
			logger.Info("the health URL has not answered 2xx within the poll timeout, and probing the app's address is disabled by configuration; the first test waits for the health URL to answer 2xx, the application to exit, or keploy to be stopped",
				zap.String("healthUrl", targetLogName(ctx, sanitizeHealthURL(healthURL))),
				zap.Duration("pollTimeout", pollCeiling),
			)
			defer sayStillWaiting(ctx, logger, "answer 2xx at "+targetLogName(ctx, sanitizeHealthURL(healthURL)), healthURLWaitAddr(healthURL), began)()
			return pollHealthURL(ctx, healthURL, 0), "", ""
		}
		logger.Info("the health URL has not answered 2xx within the poll timeout; the first test waits instead for the application to accept a connection on its port — raise --health-poll-timeout (or test.healthPollTimeout in keploy.yml) to wait longer for the health URL",
			zap.String("healthUrl", targetLogName(ctx, sanitizeHealthURL(healthURL))),
			zap.Duration("pollTimeout", pollCeiling),
		)
		return gateOnAppAddressesStatus(ctx, logger, cfg, probe, healthURL)
	}

	// NewTimer + defer Stop so a ctx cancel releases the timer
	// immediately instead of leaving it scheduled until `delay`
	// fires — matters under large --delay and repeated aborts.
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		// --delay floor elapsed; fall through to the optional docker
		// port-readiness gate below.
	case <-ctx.Done():
		return false, "", ""
	}

	// After the --delay floor, the first test waits for the application to
	// accept a connection on its port (gateOnAppAddresses), so replay never
	// fires at a not-yet-listening app (the "status_code got=0" failure)
	// however slowly it starts. This can only ever wait LONGER than
	// --delay, never shorter, and never weakens an assertion — a fast-ready
	// port returns instantly.

	// An embedder can state that probing is unsafe here. Honoured
	// for every address-based gate below, not just the fallback,
	// and for the reset-resend readiness re-gate in replay.go:
	// the hazard is the connect-then-close itself, and all of these
	// perform one. --health-url is untouched — that is an explicit
	// operator request rather than an inferred probe.
	//
	// This is a stated intent, not an inferred one, because the
	// inference is unreliable: a caller in this position still sets
	// test.host (it rewrites recorded request URLs), so "no gate
	// input was supplied" is simply false for it, and the
	// resolved-test-target fallback would reach for that address
	// and probe it anyway. See config.Test.DisableAppReadyProbe.
	if cfg.Test.DisableAppReadyProbe {
		// Info, not Debug: a safety gate being switched off should
		// be visible at default verbosity, the way the health poll
		// announces itself below.
		logger.Info("app-readiness probing disabled by configuration; using the delay floor only",
			zap.Duration("delay", delay),
		)
		// The delay select above can take its timer branch even when
		// ctx is already cancelled. Every other exit from here goes
		// through gateOnAppAddress, which checks; this one must too,
		// or a cancelled run reports ready and fires tests instead
		// of reporting the abort.
		if ctx.Err() != nil {
			return false, "", ""
		}
		return true, "", ""
	}

	return gateOnAppAddressesStatus(ctx, logger, cfg, probe, "")
}

// pollHealthURL polls --health-url until it answers 2xx (true), or ctx ends,
// or ceiling passes when it is positive (false: ctx tells the two apart). The
// first poll is at once, so a ready app pays no interval.
func pollHealthURL(ctx context.Context, healthURL string, ceiling time.Duration) bool {
	var pollCtx context.Context
	var cancel context.CancelFunc
	if ceiling > 0 {
		pollCtx, cancel = context.WithTimeout(ctx, ceiling)
	} else {
		pollCtx, cancel = context.WithCancel(ctx)
	}
	defer cancel()
	if healthPoller(pollCtx, healthURL) {
		return true
	}
	ticker := time.NewTicker(healthPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-pollCtx.Done():
			return false
		case <-ticker.C:
			if healthPoller(pollCtx, healthURL) {
				return true
			}
		}
	}
}

// gateOnAppAddresses waits for the application to accept a connection at the
// first address it knows for it: a docker -p publish, a compose publish,
// test.appReadyProbeAddr, the address the set's first test dials, or, after
// a --health-url that did not answer in time (healthURL), that URL's own
// address. With none known, nothing is waited for: the first test's request
// is the probe. True once accepted; false when ctx ends or when a bounded
// TCP-accept gate hits its ceiling with nothing listening.
func gateOnAppAddresses(ctx context.Context, logger *zap.Logger, cfg *config.Config, probe httpProbeTarget, healthURL string) bool {
	ready, _, _ := gateOnAppAddressesStatus(ctx, logger, cfg, probe, healthURL)
	return ready
}

func gateOnAppAddressesStatus(ctx context.Context, logger *zap.Logger, cfg *config.Config, probe httpProbeTarget, healthURL string) (bool, string, string) {
	gated := false
	host, port, ok, err := dockerPublishedHostPort(cfg.Command)
	if err != nil {
		unreadablePublish(logger, "docker-published-port", err)
	}
	if ok {
		gated = true
		if ready, why := gateOnAppAddressStatus(ctx, logger, cfg, host, port, "docker-published-port", probe); !ready {
			return false, why, net.JoinHostPort(host, port)
		}
	}

	// docker-compose apps: the same gate, with the host port read from the
	// compose file instead of the command line. Identical contract to the
	// -p gate above: it can only ever wait longer.
	host, port, ok, err = composePublishedHostPort(cfg.Command, cfg.ContainerName)
	if err != nil {
		unreadablePublish(logger, "compose-published-port", err)
	}
	if ok {
		gated = true
		if ready, why := gateOnAppAddressStatus(ctx, logger, cfg, host, port, "compose-published-port", probe); !ready {
			return false, why, net.JoinHostPort(host, port)
		}
	}

	// Non-docker apps whose ready address is known — a k8s replay pod's app
	// Service, a remote host, a native app on a fixed host:port — gate on that
	// address accepting a TCP connection. This is the TCP-accept analog of the
	// docker published-port gate above (and of --health-url) for apps that
	// expose no HTTP health endpoint. dockerPublishedHostPort only fires for a
	// docker `-p` publish, so this covers everyone else who can name the app's
	// address. The same contract: it can only ever wait LONGER than --delay,
	// never shorter. It is purely a readiness probe and never rewrites a
	// request target (unlike test.port).
	if addr := strings.TrimSpace(cfg.Test.AppReadyProbeAddr); addr != "" {
		host, port, err := net.SplitHostPort(addr)
		if err != nil || port == "" {
			// Its error names the address ("address <addr>: missing port
			// in address"): by its host's shape beside its tag, as the
			// field does.
			logger.Error("invalid test.appReadyProbeAddr; expected host:port — skipping the readiness probe",
				zap.String("addr", models.HostLogName(ctx, addr)),
				zap.Error(models.HostsInError(ctx, utils.WithholdInput(err), addr)))
		} else {
			if host == "" {
				host = "127.0.0.1" // ":<port>" shorthand → localhost, parity with the docker gate
			}
			gated = true
			if ready, why := gateOnAppAddressStatus(ctx, logger, cfg, host, port, "app-ready-probe-addr", probe); !ready {
				return false, why, net.JoinHostPort(host, port)
			}
		}
	}

	// Nothing above could name the app's address — a NATIVE app, the common
	// case: no docker -p publish, no compose file, no operator-supplied
	// appReadyProbeAddr. The recorded test set already told us where it
	// dials, so use it: probe.host/probe.port IS the app's address for the
	// purposes of these tests (a native app slower than --delay otherwise had
	// its first test fired into a socket nothing listened on yet: status_code
	// got=0). Guarded on `gated` purely to avoid probing twice when a
	// published address already covered it.
	if !gated && probe.ok {
		gated = true
		if ready, why := gateOnAppAddressStatus(ctx, logger, cfg, probe.host, probe.port, "resolved-test-target", probe); !ready {
			return false, why, net.JoinHostPort(probe.host, probe.port)
		}
	}
	// A --health-url that did not answer in time names the app's address too.
	if !gated {
		if host, port, ok := healthURLAddress(healthURL); ok {
			ready, why := gateOnAppAddressStatus(ctx, logger, cfg, host, port, "health-url-address", httpProbeTarget{})
			return ready, why, net.JoinHostPort(host, port)
		}
	}
	return true, "", ""
}

// tcpAddressAcceptsOnce performs a single bounded TCP connect check against
// addr. Used when a kept-alive app previously hit its readiness ceiling on an
// earlier test set so subsequent test sets neither fire blindly into a
// still-refusing socket nor spend another full ceiling waiting on a dead app.
func tcpAddressAcceptsOnce(ctx context.Context, addr string) bool {
	if addr == "" || ctx.Err() != nil {
		return false
	}
	dialer := net.Dialer{Timeout: time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// unreadablePublish says, as an error, that the application's port mapping
// names no host address keploy can read, so the first test does not wait for
// the application there: the gates after it (the address the set's first test
// dials, among others) still may. A wait on an address the mapping does not
// name would end only when the application exits.
func unreadablePublish(logger *zap.Logger, label string, err error) {
	logger.Error("keploy could not read the host address of the application's published port, so the first test does not wait for the application to accept a connection there",
		zap.String("gate", label), zap.Error(err))
}

// sayStillWaiting is pkg.SayStillWaiting, the line a wait with no time limit
// says every so often; a var only so that a row can see what it is asked to
// say.
var sayStillWaiting = pkg.SayStillWaiting

// healthURLWaitAddr is the address a wait on healthURL names: the one its
// request dials (healthURLAddress), so that the line can name the ports the
// application listens on instead, or the URL as given when it names none.
func healthURLWaitAddr(healthURL string) string {
	if host, port, ok := healthURLAddress(healthURL); ok {
		return net.JoinHostPort(host, port)
	}
	return sanitizeHealthURL(healthURL)
}

// healthURLAddress is the host and port a valid --health-url dials; ok is
// false without one. An empty host, as in "http://:8080/healthz", is the local
// machine: the wait dials ":8080", the address the health poll's own request
// reaches.
func healthURLAddress(healthURL string) (host, port string, ok bool) {
	u, err := url.Parse(strings.TrimSpace(healthURL))
	if err != nil || u.Host == "" {
		return "", "", false
	}
	port = u.Port()
	if port == "" {
		port = "80"
		if strings.EqualFold(u.Scheme, "https") {
			port = "443"
		}
	}
	return u.Hostname(), port, true
}

type TestReportVerdict struct {
	total            int
	passed           int
	failed           int
	obsolete         int
	ignored          int
	uncertainAnswers int
	status           bool
	duration         time.Duration
	timeTaken        string
}

// stripNoticeOnlyMocks removes synthetic NoticeOnly MockState carriers after
// uncertain-answer notices have been extracted, so consumption history,
// mappings.yaml, subset checks, and telemetry never see synthetic entries.
func stripNoticeOnlyMocks(in []models.MockState) []models.MockState {
	hasNoticeOnly := false
	for i := range in {
		if in[i].NoticeOnly {
			hasNoticeOnly = true
			break
		}
	}
	if !hasNoticeOnly {
		return in
	}
	out := make([]models.MockState, 0, len(in)-1)
	for _, m := range in {
		if !m.NoticeOnly {
			out = append(out, m)
		}
	}
	return out
}

// applyUncertainAnswersToReport attaches attributed uncertain-answer notices
// from exact (when non-nil) onto testCaseResults and returns the set total.
// When exact is non-nil it already absorbed every consumedMocks drain for the
// set, so assigning exactNotices directly prevents doubling grouped counts.
func applyUncertainAnswersToReport(exact *exactPlan, testCaseResults []models.TestResult, uncertainCountByTest map[string]int) int {
	total := 0
	for i := range testCaseResults {
		testKey := testCaseResults[i].TestCaseID
		if testKey == "" {
			testKey = testCaseResults[i].Name
		}
		if exact != nil {
			if exactNotices, exactCount := exact.uncertainAnswersForTest(testKey); exactCount > 0 || len(exactNotices) > 0 {
				testCaseResults[i].UncertainAnswers = exactNotices
				if uncertainCountByTest != nil {
					uncertainCountByTest[testKey] = exactCount
				}
			}
		}
		c := 0
		if uncertainCountByTest != nil {
			c = uncertainCountByTest[testKey]
		}
		if s := models.SumUncertainNoticeCounts(testCaseResults[i].UncertainAnswers); s > c {
			c = s
		}
		if c > 0 {
			testCaseResults[i].UncertainAnswerCount = c
		}
		total += c
	}
	return total
}

func collectUncertainAnswersFromConsumedForTest(testName string, consumed []models.MockState) ([]models.UncertainAnswerNotice, int) {
	var notices []models.UncertainAnswerNotice
	total := 0
	for _, m := range consumed {
		if len(m.UncertainAnswers) == 0 && m.UncertainAnswerCount <= 0 && len(m.UncertainAnswerCounts) == 0 {
			continue
		}
		matched := 0
		for _, n := range m.UncertainAnswers {
			if testName != "" && n.TestName != "" && n.TestName != testName {
				continue
			}
			notices = models.AppendUncertainAnswerCapped(notices, n, models.MaxUncertainAnswersPerTest)
			matched += models.UncertainNoticeCount(n)
		}
		if len(m.UncertainAnswerCounts) > 0 {
			if testName != "" {
				if c := m.UncertainAnswerCounts[testName]; c > 0 {
					total += c
				} else if matched > 0 {
					total += matched
				}
			} else {
				sum := 0
				for _, c := range m.UncertainAnswerCounts {
					if c > 0 {
						sum += c
					}
				}
				if m.UncertainAnswerCount > sum {
					sum = m.UncertainAnswerCount
				}
				total += sum
			}
			continue
		}
		if matched > 0 {
			c := matched
			if models.SumUncertainNoticeCounts(m.UncertainAnswers) == matched && m.UncertainAnswerCount > c {
				c = m.UncertainAnswerCount
			}
			total += c
		} else if testName == "" && m.UncertainAnswerCount > 0 {
			total += m.UncertainAnswerCount
		}
	}
	if s := models.SumUncertainNoticeCounts(notices); total < s {
		total = s
	}
	return notices, total
}

// formatTerminalUncertainLines renders the total uncertain call count, affected
// test names (at most 5 names plus "and N more"), grouped per-(test, field)
// lines, and the follow-up `keploy report` command for the test-set terminal
// summary so even a green run tells the user exactly which tests and fields had
// uncertain answers and how to inspect details.
func formatTerminalUncertainLines(rep *models.TestReport) string {
	totalCalls := models.ReportUncertainAnswerCount(rep)
	if rep == nil || totalCalls <= 0 {
		return ""
	}
	var sb strings.Builder
	const (
		maxNamedTests    = 5
		maxTerminalLines = 10
	)
	var testNames []string
	seenTests := make(map[string]struct{})
	for i := range rep.Tests {
		tc := &rep.Tests[i]
		if models.TestUncertainAnswerCount(tc) <= 0 && len(tc.UncertainAnswers) == 0 {
			continue
		}
		tid := tc.TestCaseID
		if tid == "" {
			tid = tc.Name
		}
		if tid == "" {
			continue
		}
		if _, dup := seenTests[tid]; !dup {
			seenTests[tid] = struct{}{}
			testNames = append(testNames, tid)
		}
	}

	callWord := "calls"
	if totalCalls == 1 {
		callWord = "call"
	}
	if len(testNames) > 0 {
		if len(testNames) <= maxNamedTests {
			fmt.Fprintf(&sb, "\t  %d %s in %s\n", totalCalls, callWord, strings.Join(testNames, ", "))
		} else {
			fmt.Fprintf(&sb, "\t  %d %s in %s and %d more\n",
				totalCalls, callWord, strings.Join(testNames[:maxNamedTests], ", "), len(testNames)-maxNamedTests)
		}
	} else {
		fmt.Fprintf(&sb, "\t  %d %s\n", totalCalls, callWord)
	}

	firstTestID := ""
	shownSet := make(map[string]struct{}, maxNamedTests)
	for i, tid := range testNames {
		if i == 0 {
			firstTestID = tid
		}
		if i < maxNamedTests {
			shownSet[tid] = struct{}{}
		}
	}
	shown := 0
	for i := range rep.Tests {
		tc := &rep.Tests[i]
		if len(tc.UncertainAnswers) == 0 {
			continue
		}
		tid := tc.TestCaseID
		if tid == "" {
			tid = tc.Name
		}
		if _, ok := shownSet[tid]; !ok {
			continue
		}
		for _, u := range tc.UncertainAnswers {
			if shown < maxTerminalLines {
				fmt.Fprintf(&sb, "\t  - %s: %s\n", tid, models.FormatUncertainNoticeSummary(u))
			}
			shown++
		}
	}
	if shown > maxTerminalLines {
		fmt.Fprintf(&sb, "\t  ... and %d more uncertain notice groups\n", shown-maxTerminalLines)
	}
	if firstTestID != "" {
		fmt.Fprintf(&sb, "\t  Details: keploy report (or keploy report --test-case %s)\n", firstTestID)
	} else {
		sb.WriteString("\t  Details: keploy report\n")
	}
	return sb.String()
}

func LeftJoinNoise(globalNoise config.GlobalNoise, tsNoise config.GlobalNoise) config.GlobalNoise {
	noise := CloneGlobalNoise(globalNoise)

	// Preserve the historical guarantee that the body and header buckets always
	// exist, since some callers index them directly.
	if _, ok := noise["body"]; !ok {
		noise["body"] = make(map[string][]string)
	}
	if _, ok := noise["header"]; !ok {
		noise["header"] = make(map[string][]string)
	}

	// Merge EVERY section present in the test-set noise — not just body/header.
	// The previous code hard-coded those two buckets, so test-set-scoped
	// `requestbody` noise (and any future bucket) was silently dropped while the
	// global bucket worked, which under --schema-noise-strict could turn a
	// noised request-body field back into a match-affecting one and falsely
	// reject the mock.
	for section, fields := range tsNoise {
		if _, ok := noise[section]; !ok {
			noise[section] = make(map[string][]string)
		}
		for field, regexArr := range fields {
			noise[section][field] = regexArr
		}
	}

	return noise
}

func CloneGlobalNoise(src config.GlobalNoise) config.GlobalNoise {
	cloned := make(config.GlobalNoise, len(src))
	for section, fields := range src {
		fieldCopy := make(map[string][]string, len(fields))
		for field, patterns := range fields {
			patternCopy := make([]string, len(patterns))
			copy(patternCopy, patterns)
			fieldCopy[field] = patternCopy
		}
		cloned[section] = fieldCopy
	}
	return cloned
}

// PrepareMockNoiseConfig builds the noise configuration handed to the proxy
// integrations (OutgoingOptions.NoiseConfig) for mock matching: the global
// noise joined with the test set's entry, cut to the buckets the agent's mock
// matchers read (models.MockMatchingNoise: header, body, requestbody,
// requestheader, url).
func PrepareMockNoiseConfig(globalNoise config.GlobalNoise, testSetNoise config.TestsetNoise, testSetID string) map[string]map[string][]string {
	noiseConfig := CloneGlobalNoise(globalNoise)
	if tsNoise, ok := testSetNoise[testSetID]; ok {
		noiseConfig = LeftJoinNoise(noiseConfig, tsNoise)
	}
	return models.MockMatchingNoise(models.GlobalNoise(noiseConfig))
}

// PrepareHeaderNoiseConfig is retained for backward compatibility with
// downstream importers of pkg/service/replay. It preserves the original
// header-only behavior.
//
// Deprecated: use PrepareMockNoiseConfig, which also carries body noise for
// outgoing-payload matchers (e.g. the Pulsar SEND matcher).
func PrepareHeaderNoiseConfig(globalNoise config.GlobalNoise, testSetNoise config.TestsetNoise, testSetID string) map[string]map[string][]string {
	mockNoiseConfig := PrepareMockNoiseConfig(globalNoise, testSetNoise, testSetID)
	headerOnly := map[string]map[string][]string{}
	if headerNoise, ok := mockNoiseConfig["header"]; ok {
		headerOnly["header"] = headerNoise
	}
	return headerOnly
}

// parseBasePath reads test.basePath, which takes one of two shapes: an http or
// https URL with a host, as in "http://staging:8080/api", which names where
// the app is and may add a prefix to every path; or a path prefix alone, as in
// "/api", for the app at its usual address. Every other shape is an error.
//
// A scheme with no host ("http:staging:8080", "http:/staging", "http://") and
// a host with no scheme ("staging/api", "localhost:8080") name no address a
// test can be sent to: taken for either shape, they would send the tests to
// test.host, which is localhost unless set. A user, a query or a fragment has
// nowhere to go, since each test sends its own.
func parseBasePath(basePath string) (*url.URL, error) {
	shown := withoutUserinfo(basePath)
	parsed, err := url.Parse(basePath)
	if err != nil {
		// url.Parse's own error quotes what it was given, user and all.
		var parseErr *url.Error
		if errors.As(err, &parseErr) {
			err = parseErr.Err
		}
		return nil, fmt.Errorf("%q is not a URL: %w", shown, err)
	}
	switch {
	case parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "":
		return nil, fmt.Errorf("%q has a user, a query or a fragment, which a base path cannot carry: each test sends its own", shown)
	case parsed.Scheme == "" && parsed.Host == "" && strings.HasPrefix(parsed.Path, "/"):
		return parsed, nil
	case parsed.Scheme != "http" && parsed.Scheme != "https":
		return nil, fmt.Errorf("%q is neither an http or https URL nor a path prefix that starts with /", shown)
	case parsed.Hostname() == "":
		// An opaque URL ("http:staging:8080") has no host either.
		return nil, fmt.Errorf("%q names no host: write it as scheme://host", shown)
	}
	return parsed, nil
}

// withoutUserinfo is a base path as a log line or an error shows it: with any
// user and password taken out, whether or not it parses as a URL. The part it
// reads as the host is the one url.Parse would: from "://" up to the first
// "/", "?" or "#".
func withoutUserinfo(basePath string) string {
	scheme, rest, ok := strings.Cut(basePath, "://")
	if !ok {
		return basePath
	}
	end := strings.IndexAny(rest, "/?#")
	if end < 0 {
		end = len(rest)
	}
	at := strings.LastIndex(rest[:end], "@")
	if at < 0 {
		return basePath
	}
	return scheme + "://" + rest[at+1:]
}

// splitURLOrigin cuts a URL after its host: "http://localhost:8080/orders?id=1"
// is the scheme "http" and, after the host, the rest "/orders?id=1". It reads
// nothing after the host, and reports false for a URL that does not start
// with a scheme and a host.
func splitURLOrigin(rawURL string) (scheme, rest string, ok bool) {
	scheme, after, found := strings.Cut(rawURL, "://")
	if !found || scheme == "" {
		return "", "", false
	}
	for i, c := range scheme {
		letter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if !letter && (i == 0 || !strings.ContainsRune("0123456789+-.", c)) {
			return "", "", false
		}
	}
	end := strings.IndexAny(after, "/?#")
	if end < 0 {
		end = len(after)
	}
	return scheme, after[end:], true
}

// ReplaceBaseURL points a recorded request URL at a base path: the base path's
// scheme and host replace the URL's, and its path goes in front of the URL's.
// A base path that is only a path ("/api") keeps the URL's scheme and leaves
// the host empty, for the caller's usual host (test.host) to fill.
//
// Nothing after the URL's host is read or changed. Its path, query and
// fragment are the bytes the app was sent when the test was recorded. Decoded
// and written back they would be another request: %20 would become a space,
// %2F a path separator, %23 the start of a fragment and %26 a second
// parameter, a trailing slash would go, and so would a {{template}} as
// written.
func ReplaceBaseURL(newURL, oldURL string) (string, error) {
	return replaceBase(newURL, oldURL, true)
}

// requestAtBasePath is the URL a test's HTTP request goes to under basePath:
// ReplaceBaseURL's, except for a CONNECT in authority form
// (pkg.ConnectsToAuthority), which takes the base path's scheme and host only.
// Its request target is the host and port it asks to reach, and has no path
// for the base path's to go in front of: under it, it was another request
// ("CONNECT /api/"), which a proxy refuses.
func requestAtBasePath(basePath string, req models.HTTPReq) (string, error) {
	recorded, err := url.Parse(req.URL)
	authority := err == nil && pkg.ConnectsToAuthority(string(req.Method), recorded)
	return replaceBase(basePath, req.URL, !authority)
}

// replaceBase is ReplaceBaseURL, which puts the base path's path in front of
// the URL's only when withPath says to.
func replaceBase(newURL, oldURL string, withPath bool) (string, error) {
	scheme, rest, ok := splitURLOrigin(oldURL)
	if !ok {
		return "", fmt.Errorf("the test's URL %q does not start with a scheme and a host, so it has none to replace", oldURL)
	}
	base, err := parseBasePath(newURL)
	if err != nil {
		return "", err
	}
	if base.Scheme != "" {
		scheme = base.Scheme
	}
	// The host as a URL writes it, escaped: an IPv6 zone's % is %25 there,
	// and the URL has to parse again.
	host := strings.TrimPrefix((&url.URL{Host: base.Host}).String(), "//")
	path := ""
	if withPath {
		path = strings.TrimRight(base.EscapedPath(), "/")
	}
	return scheme + "://" + host + path + rest, nil
}

// mergeMaps adds map2's noise to map1, a test case's noise map, and returns
// map1, made first when it is nil (a case created with no noise, from the
// dashboard, has none, and an entry assigned in a nil map panics). A field's
// entry is either a list of patterns the field's value is excused by, or
// empty: the field is excused whatever it reads (ignore-always). So:
//   - a field already ignore-always stays ignore-always, whatever is added:
//     adding a pattern would narrow it, and the replay would start failing
//     on values it excused before;
//   - adding ignore-always to a field with patterns makes it ignore-always;
//   - patterns are unioned, each once, in the order each first appears: the
//     field's own first, then the added ones.
func mergeMaps(map1, map2 map[string][]string) map[string][]string {
	if map1 == nil {
		map1 = make(map[string][]string, len(map2))
	}
	for key, added := range map2 {
		existing, exists := map1[key]
		if (exists && len(existing) == 0) || len(added) == 0 {
			map1[key] = []string{}
			continue
		}
		map1[key] = appendNewPatterns(existing, added)
	}
	return map1
}

// appendNewPatterns is the union of patterns and added: each pattern once,
// in the order it first appears, patterns' first.
func appendNewPatterns(patterns, added []string) []string {
	out := make([]string, 0, len(patterns)+len(added))
	seen := make(map[string]struct{}, len(patterns)+len(added))
	for _, list := range [][]string{patterns, added} {
		for _, p := range list {
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	return out
}

func removeFromMap(map1, map2 map[string][]string) map[string][]string {
	for key := range map2 {
		delete(map1, key)
	}
	return map1
}

// effectiveStreamMockWindow calculates the effective time window for streaming mocks.
// It returns the start time (request timestamp) and end time (anchor + timeout),
// where anchor is the later of request/response timestamps (falling back to time.Now).
// The timeout is calculated using pkg.ComputeStreamingTimeoutSeconds which considers the test case's timeout configuration.
func effectiveStreamMockWindow(tc *models.TestCase, defaultAPITimeout uint64) (time.Time, time.Time) {
	if tc == nil {
		return time.Time{}, time.Time{}
	}

	reqTs := tc.HTTPReq.Timestamp
	respTs := tc.HTTPResp.Timestamp
	timeoutSeconds := pkg.ComputeStreamingTimeoutSeconds(tc, defaultAPITimeout)

	anchor := reqTs
	if anchor.IsZero() || (!respTs.IsZero() && respTs.After(anchor)) {
		anchor = respTs
	}
	if anchor.IsZero() {
		anchor = time.Now().UTC()
	}

	return reqTs, anchor.Add(time.Duration(timeoutSeconds) * time.Second)
}

func timeWithUnits(duration time.Duration) string {
	if duration.Seconds() < 1 {
		return fmt.Sprintf("%v ms", duration.Milliseconds())
	} else if duration.Minutes() < 1 {
		return fmt.Sprintf("%.2f s", duration.Seconds())
	} else if duration.Hours() < 1 {
		return fmt.Sprintf("%.2f min", duration.Minutes())
	}
	return fmt.Sprintf("%.2f hr", duration.Hours())
}

func getFailedTCs(results []models.TestResult) []string {
	ids := make([]string, 0, len(results))
	for _, r := range results {
		if r.Status == models.TestStatusFailed {
			ids = append(ids, r.TestCaseID)
		}
	}
	return ids
}

func getPassedTCs(results []models.TestResult) []string {
	ids := make([]string, 0, len(results))
	for _, r := range results {
		if r.Status == models.TestStatusPassed {
			ids = append(ids, r.TestCaseID)
		}
	}
	return ids
}

// retainNoisyTestCaseMocks injects mocks used by noisy test cases into the
// consumed-mocks set used for pruning so those mocks are not deleted.
func retainNoisyTestCaseMocks(noisyTestCaseNames []string, mapping *models.Mapping, consumed map[string]models.MockState) int {
	if len(noisyTestCaseNames) == 0 || mapping == nil || len(mapping.TestCases) == 0 || consumed == nil {
		return 0
	}

	noisySet := make(map[string]struct{}, len(noisyTestCaseNames))
	for _, testCaseName := range noisyTestCaseNames {
		if testCaseName == "" {
			continue
		}
		noisySet[testCaseName] = struct{}{}
	}
	if len(noisySet) == 0 {
		return 0
	}

	added := 0
	for _, mappedTestCase := range mapping.TestCases {
		if _, ok := noisySet[mappedTestCase.ID]; !ok {
			continue
		}

		for _, mock := range mappedTestCase.Mocks {
			if mock.Name == "" {
				continue
			}
			if _, exists := consumed[mock.Name]; exists {
				continue
			}

			consumed[mock.Name] = models.MockState{
				Name:      mock.Name,
				Kind:      models.Kind(mock.Kind),
				Timestamp: mock.Timestamp,
			}
			added++
		}
	}

	return added
}

// isMockSubsetWithConfig reports whether the streaming-path replay consumed a
// mock set consistent with the test's mapping: a consumed mock that is NOT in
// the expected set flags a mismatch — UNLESS it is a mock that doesn't
// participate in the per-test comparison. Only PER-TEST mocks are compared;
// reusable/startup-tier mocks (session / connection / config, recorded once at
// app boot and reused), DNS (non-deterministic resolution order) and connection
// failures are ignored through consumedOutsideAssertion, the filter the
// non-streaming path uses. They belong in the mapping but must not falsely
// demote a test to OBSOLETE.
func isMockSubsetWithConfig(consumedMocks []models.MockState, expectedMocks []string) bool {
	expectedMap := make(map[string]bool)
	for _, name := range expectedMocks {
		expectedMap[name] = true
	}

	for _, m := range consumedMocks {
		if !expectedMap[m.Name] {
			// An extra consumed mock that wasn't in the mapping is a mismatch
			// ONLY if it takes part in the per-test comparison.
			if !consumedOutsideAssertion(m) {
				return false
			}
		}
	}
	return true
}

// recordReqResTimestamps returns the RECORD-TIME request and response
// timestamps for a test case, regardless of kind (HTTP vs gRPC). The fallback
// to tc.Created covers very old fixtures that only carry the coarse creation
// timestamp. Either value may be zero when the recording did not populate it.
func recordReqResTimestamps(tc *models.TestCase) (time.Time, time.Time) {
	if tc == nil {
		return time.Time{}, time.Time{}
	}
	var req, resp time.Time
	if !tc.HTTPReq.Timestamp.IsZero() {
		req = tc.HTTPReq.Timestamp
	} else if !tc.GrpcReq.Timestamp.IsZero() {
		req = tc.GrpcReq.Timestamp
	}
	if !tc.HTTPResp.Timestamp.IsZero() {
		resp = tc.HTTPResp.Timestamp
	} else if !tc.GrpcResp.Timestamp.IsZero() {
		resp = tc.GrpcResp.Timestamp
	}
	if req.IsZero() && tc.Created > 0 {
		req = time.Unix(tc.Created, 0)
	}
	if resp.IsZero() && !req.IsZero() {
		// When the recording has no response timestamp, fall back to
		// the request timestamp plus a 1-second grace. That covers the
		// common case where the app responds quickly and the missing
		// resp timestamp comes from a fixture gap rather than a long
		// request. Longer-running requests will simply lose some
		// trailing mocks from the window — still deterministic.
		resp = req.Add(time.Second)
	}
	return req, resp
}

// mockEntryOf is the mapping entry of a consumed mock: its name, kind and
// recorded times, and its Timestamp, the request time's second when it has
// one, else when it was first served.
func mockEntryOf(m models.MockState) models.MockEntry {
	timestamp := m.Timestamp
	if m.ReqTimestampMock != "" {
		if t, err := time.Parse(time.RFC3339Nano, m.ReqTimestampMock); err == nil {
			timestamp = t.Unix()
		}
	}
	return models.MockEntry{
		Name:             m.Name,
		Kind:             string(m.Kind),
		Timestamp:        timestamp,
		ReqTimestampMock: m.ReqTimestampMock,
		ResTimestampMock: m.ResTimestampMock,
	}
}

// upsertActualTestMockMapping updates the actual test-to-mock mappings with the mocks
// consumed during the replay of a specific test case.
//
// tcReq / tcResp are the RECORD-TIME request/response timestamps of the test case.
// When both are non-zero, consumed mocks are filtered by their recorded
// ReqTimestampMock / ResTimestampMock falling inside [tcReq, tcResp]. This keeps
// mapping assignment deterministic on the record data instead of tracking
// replay-time consumption order, which can drift when a dependency reconnects
// across tests (e.g. a Redis client re-handshaking during a later test's
// window would otherwise attribute the startup-time HELLO mock to the wrong
// test case). When both timestamps are zero, filtering is skipped and the
// legacy append-all behavior is used.
func upsertActualTestMockMapping(actualTestMockMappings *models.Mapping, testCaseID string, consumedMocks []models.MockState, tcReq, tcResp time.Time) {
	if actualTestMockMappings == nil || testCaseID == "" || len(consumedMocks) == 0 {
		return
	}

	filter := !tcReq.IsZero() && !tcResp.IsZero() && !tcResp.Before(tcReq)

	newMocks := make([]models.MockEntry, 0, len(consumedMocks))
	for _, m := range consumedMocks {
		var parsedReqTime, parsedResTime time.Time
		if m.ReqTimestampMock != "" {
			if t, err := time.Parse(time.RFC3339Nano, m.ReqTimestampMock); err == nil {
				parsedReqTime = t
			}
		}
		if m.ResTimestampMock != "" {
			if t, err := time.Parse(time.RFC3339Nano, m.ResTimestampMock); err == nil {
				parsedResTime = t
			}
		}

		if filter {
			// Keep the mock only if its recorded request or response
			// timestamp overlaps the test case's recorded window.
			// Mocks recorded strictly before the test case's request
			// or strictly after its response belong to a different
			// test (or to session-level traffic that should not be
			// per-test). DNS mocks have no stable timestamps and are
			// intentionally never filtered out here.
			//
			// Lifetime carve-out: session- and connection-tier mocks
			// are recorded during app boot or pool warm-up — strictly
			// before the first HTTP test fires. Their ReqTimestampMock
			// is therefore *always* outside every test window, even
			// though the test legitimately consumes them at replay
			// time (handshake, SET TIME ZONE, prepared-Parse, JDBC
			// keepalive). The window filter must NOT discard them or
			// mappings.yaml comes back empty for any test whose mock
			// budget is dominated by session/connection traffic
			// (postgres v3 wire-features, listmonk's HikariCP-style
			// warm-up, mongo's handshake/heartbeat). DNS uses the same
			// always-keep semantics for an analogous reason: its
			// timestamps aren't anchored to a test window.
			switch {
			case strings.EqualFold(string(m.Kind), string(models.DNS)):
				// DNS: always keep.
			case m.Lifetime == models.LifetimeSession || m.Lifetime == models.LifetimeConnection:
				// Session/connection-tier: always keep — the recorder
				// stamped them outside every test window by design.
			default:
				reqInWindow := !parsedReqTime.IsZero() && !parsedReqTime.Before(tcReq) && !parsedReqTime.After(tcResp)
				resInWindow := !parsedResTime.IsZero() && !parsedResTime.Before(tcReq) && !parsedResTime.After(tcResp)
				hasAnyTimestamp := !parsedReqTime.IsZero() || !parsedResTime.IsZero()
				// If we have ANY record timestamp and none of them
				// fall in the test's window, drop it. If the mock has
				// no record timestamp at all, we can't tell — keep it
				// to preserve the legacy behavior for that edge case.
				if hasAnyTimestamp && !reqInWindow && !resInWindow {
					continue
				}
			}
		}

		newMocks = append(newMocks, mockEntryOf(m))
	}

	if len(newMocks) == 0 {
		return
	}

	// If the test case already has an entry, append the new mocks to it.
	for i := range actualTestMockMappings.TestCases {
		if actualTestMockMappings.TestCases[i].ID == testCaseID {
			actualTestMockMappings.TestCases[i].Mocks = append(actualTestMockMappings.TestCases[i].Mocks, newMocks...)
			return
		}
	}

	// No existing entry — create a new one.
	actualTestMockMappings.TestCases = append(actualTestMockMappings.TestCases, models.MappedTestCase{
		ID:    testCaseID,
		Mocks: newMocks,
	})
}

// keepConnFailureMappings adds to the mapping write the connection-failure
// entries the mapping on disk holds for what the write is about to replace:
// mapdb.Insert replaces a written test's entries, and the startup section when
// the write has one. The written entries come from what this run consumed, and
// this keploy never consumes a connection failure, so without this a
// --update-test-mapping run would strip them from the recording for good, and
// a keploy that replays them would no longer serve one to its test (or at
// boot). An entry is a connection failure by its own kind or, for an entry
// recorded without one, by mockKindByName.
func keepConnFailureMappings(write *models.Mapping, onDisk map[string][]models.MockEntry, onDiskStartup []models.MockEntry, mockKindByName map[string]models.Kind) {
	if write == nil {
		return
	}
	keep := func(written, disk []models.MockEntry) []models.MockEntry {
		have := make(map[string]bool, len(written))
		for _, m := range written {
			have[m.Name] = true
		}
		for _, e := range disk {
			if have[e.Name] || !isConnFailureEntry(e, mockKindByName) {
				continue
			}
			written = append(written, e)
			have[e.Name] = true
		}
		return written
	}
	for i := range write.TestCases {
		write.TestCases[i].Mocks = keep(write.TestCases[i].Mocks, onDisk[write.TestCases[i].ID])
	}
	if len(write.Startup) > 0 {
		write.Startup = keep(write.Startup, onDiskStartup)
	}
}

// holdsConnFailures reports whether a test set's mocks (mockKindByName, which
// lists the ones the decoders skipped too) include a connection failure: only
// then can its mapping hold entries keepConnFailureMappings keeps.
func holdsConnFailures(mockKindByName map[string]models.Kind) bool {
	for _, k := range mockKindByName {
		if k == models.ConnectionFailure {
			return true
		}
	}
	return false
}

func isConnFailureEntry(e models.MockEntry, mockKindByName map[string]models.Kind) bool {
	if e.Kind != "" {
		return models.Kind(e.Kind) == models.ConnectionFailure
	}
	return mockKindByName[e.Name] == models.ConnectionFailure
}

type TestFailure struct {
	TestSetID       string
	TestID          string
	ExpectedMocks   []string
	ActualMocks     []string
	FailureReason   models.ParserErrorType
	MismatchReport  *models.MockMismatchReport
	preRenderedDiff string // console diff computed before truncating oversized rendered requests
}

const (
	defaultMaxFailureEntries      = 2048
	defaultMaxFailureBytes        = 8 << 20 // 8 MiB
	defaultMaxUnmadeEntries       = 2048
	defaultMaxUnmadeBytes         = 8 << 20 // 8 MiB
	maxFailureStoreRenderedBytes  = 8192
	maxFailureStoreDiffBytes      = 16384
	maxNonCountingRenderedEntries = 64
	maxNonCountingRenderedBytes   = 256 << 10 // 256 KiB separate cap for non-counting misses
	failureStoreTruncateSuffix    = "...(truncated)"
)

// truncateFailureStoreRendered enforces a rune-safe byte cap on rendered
// request strings retained in TestFailureStore's CLI copy without ever
// mutating the caller's MockMismatchReport or TestReport.
func truncateFailureStoreRendered(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	limit := maxBytes - len(failureStoreTruncateSuffix)
	if limit <= 0 {
		limit = maxBytes
		for limit > 0 && !utf8.RuneStart(s[limit]) {
			limit--
		}
		return s[:limit]
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit] + failureStoreTruncateSuffix
}

type TestFailureStore struct {
	mu                       sync.Mutex
	failures                 []TestFailure
	renderedEntries          int
	renderedBytes            int
	renderedBudgetExhausted  bool
	droppedRenderedRequests  int
	nonCountingRenderedCount int
	nonCountingRenderedBytes int
	maxFailureEntries        int
	maxFailureBytes          int

	unmadeCalls           map[[2]string][]TestFailure
	unmadeDroppedByKey    map[[2]string]int
	unmadeDroppedOverflow int
	unmadeEntryCount      int
	unmadeByteCount       int
	maxUnmadeEntries      int
	maxUnmadeBytes        int
}

func NewTestFailureStore() *TestFailureStore {
	return NewBoundedTestFailureStore(
		defaultMaxFailureEntries,
		defaultMaxFailureBytes,
		defaultMaxUnmadeEntries,
		defaultMaxUnmadeBytes,
	)
}

// NewBoundedTestFailureStore constructs a TestFailureStore with explicit entry
// and byte bounds. Any non-positive bound falls back to its package default.
func NewBoundedTestFailureStore(maxFailureEntries, maxFailureBytes, maxUnmadeEntries, maxUnmadeBytes int) *TestFailureStore {
	if maxFailureEntries <= 0 {
		maxFailureEntries = defaultMaxFailureEntries
	}
	if maxFailureBytes <= 0 {
		maxFailureBytes = defaultMaxFailureBytes
	}
	if maxUnmadeEntries <= 0 {
		maxUnmadeEntries = defaultMaxUnmadeEntries
	}
	if maxUnmadeBytes <= 0 {
		maxUnmadeBytes = defaultMaxUnmadeBytes
	}
	return &TestFailureStore{
		failures:          make([]TestFailure, 0),
		maxFailureEntries: maxFailureEntries,
		maxFailureBytes:   maxFailureBytes,
		unmadeCalls:       make(map[[2]string][]TestFailure),
		maxUnmadeEntries:  maxUnmadeEntries,
		maxUnmadeBytes:    maxUnmadeBytes,
	}
}

func (tfs *TestFailureStore) failureLimits() (entries, bytes int) {
	entries = tfs.maxFailureEntries
	if entries <= 0 {
		entries = defaultMaxFailureEntries
	}
	bytes = tfs.maxFailureBytes
	if bytes <= 0 {
		bytes = defaultMaxFailureBytes
	}
	return entries, bytes
}

func (tfs *TestFailureStore) unmadeLimits() (entries, bytes int) {
	entries = tfs.maxUnmadeEntries
	if entries <= 0 {
		entries = defaultMaxUnmadeEntries
	}
	bytes = tfs.maxUnmadeBytes
	if bytes <= 0 {
		bytes = defaultMaxUnmadeBytes
	}
	return entries, bytes
}

func estimateStringSliceBytes(ss []string) int {
	n := len(ss) * 16
	for _, s := range ss {
		n += len(s)
	}
	return n
}

func estimateTestFailureBytes(f TestFailure) int {
	n := 128 + len(f.TestSetID) + len(f.TestID) + len(f.FailureReason)
	n += estimateStringSliceBytes(f.ExpectedMocks)
	n += estimateStringSliceBytes(f.ActualMocks)
	if r := f.MismatchReport; r != nil {
		n += 256 +
			len(r.Protocol) +
			len(r.ActualSummary) +
			len(r.PathTag) +
			len(r.HostTag) +
			len(r.Operation) +
			len(r.Command) +
			len(r.Destination) +
			len(r.ClosestMock) +
			len(r.Diff) +
			len(r.NextSteps) +
			len(r.MatchPhase) +
			len(r.DestinationScope) +
			len(r.ClosestMockReq) +
			len(r.ReceivedReq) +
			len(r.MissKind) +
			len(r.Given) +
			len(r.VariableWhy) +
			len(r.BackgroundRule) +
			len(r.Reason) +
			len(r.WriteKind) +
			len(r.RecordedIn) +
			len(r.Earlier) +
			len(r.TrailsOf)
		for _, fd := range r.FieldDiffs {
			n += 64 + len(fd.Path) + len(fd.Kind) + len(fd.Expected) + len(fd.Actual)
		}
		n += estimateStringSliceBytes(r.Differs)
		for _, fr := range r.FieldReasons {
			n += 32 + len(fr.Field) + len(fr.Why)
		}
		n += estimateStringSliceBytes(r.VariablePlaces)
		n += estimateStringSliceBytes(r.BoundIn)
		n += estimateStringSliceBytes(r.SkippedReads)
		for _, bb := range r.BackgroundBound {
			n += 96 + len(bb.Recording) + len(bb.Place) + len(bb.Variable) + len(bb.BoundMock) + len(bb.BoundPlace) + len(bb.BoundTest)
		}
		if r.Source != nil {
			n += 64 + len(r.Source.Clock) + len(r.Source.Comm) + len(r.Source.Exe) + len(r.Source.Unnamed)
		}
		if r.Repeat != nil {
			n += 64 + len(r.Repeat.Mock) + len(r.Repeat.Test)
		}
	}
	return n
}

func (tfs *TestFailureStore) appendFailureLocked(f TestFailure, isUnmatched bool) {
	// Never drop failure rows: downstream callers build per-test mock report
	// artifacts from GetFailures(). Only the two rendered request strings
	// (ClosestMockReq, ReceivedReq) and pre-rendered console diffs are subject
	// to the in-memory console budget, and misses that do not count against a
	// test (DNS, background, answered, no request) never consume that budget.
	if !isUnmatched || f.MismatchReport == nil {
		tfs.failures = append(tfs.failures, f)
		return
	}

	cp := *f.MismatchReport
	if !cp.CountsAgainstTest() {
		// Non-counting misses (DNS, background, already-answered, no-request)
		// are hidden from console output and never consume the counting
		// rendered-request budget or emit truncation warnings. Keep a small
		// separate cap so single-call reports preserve every field while a
		// storm of DNS/background misses stays strictly bounded in memory.
		f.preRenderedDiff = ""
		if cp.ClosestMockReq != "" || cp.ReceivedReq != "" {
			truncClosest := truncateFailureStoreRendered(cp.ClosestMockReq, maxFailureStoreRenderedBytes)
			truncRecv := truncateFailureStoreRendered(cp.ReceivedReq, maxFailureStoreRenderedBytes)
			sz := len(truncClosest) + len(truncRecv)
			if tfs.nonCountingRenderedCount >= maxNonCountingRenderedEntries ||
				tfs.nonCountingRenderedBytes+sz > maxNonCountingRenderedBytes {
				cp.ClosestMockReq = ""
				cp.ReceivedReq = ""
			} else {
				cp.ClosestMockReq = truncClosest
				cp.ReceivedReq = truncRecv
				tfs.nonCountingRenderedCount++
				tfs.nonCountingRenderedBytes += sz
			}
		}
		f.MismatchReport = &cp
		tfs.failures = append(tfs.failures, f)
		return
	}

	if cp.ClosestMockReq != "" || cp.ReceivedReq != "" {
		maxEntries, maxBytes := tfs.failureLimits()
		minRenderedSz := min(len(cp.ClosestMockReq), maxFailureStoreRenderedBytes) + min(len(cp.ReceivedReq), maxFailureStoreRenderedBytes)
		if tfs.renderedBudgetExhausted || tfs.renderedEntries >= maxEntries || tfs.renderedBytes+minRenderedSz > maxBytes {
			tfs.renderedBudgetExhausted = true
			cp.ClosestMockReq = ""
			cp.ReceivedReq = ""
			f.preRenderedDiff = ""
			tfs.droppedRenderedRequests++
		} else {
			// Compute the field-by-field console diff on the uncut requests
			// before truncating so differences past 8 KiB are preserved.
			if cp.ClosestMockReq != "" && cp.ReceivedReq != "" &&
				(len(cp.ClosestMockReq) > maxFailureStoreRenderedBytes || len(cp.ReceivedReq) > maxFailureStoreRenderedBytes) {
				var diffBuf bytes.Buffer
				printRequestDiff(&diffBuf, cp.ClosestMock, cp.ClosestMockReq, cp.ReceivedReq)
				pre := truncateFailureStoreRendered(diffBuf.String(), maxFailureStoreDiffBytes)
				if pre != "" && !strings.HasSuffix(pre, "\n") {
					if strings.Contains(pre, "\x1b[") {
						pre += "\x1b[0m"
					}
					pre += "\n"
				}
				f.preRenderedDiff = pre
			}
			cp.ClosestMockReq = truncateFailureStoreRendered(cp.ClosestMockReq, maxFailureStoreRenderedBytes)
			cp.ReceivedReq = truncateFailureStoreRendered(cp.ReceivedReq, maxFailureStoreRenderedBytes)

			renderedSz := len(cp.ClosestMockReq) + len(cp.ReceivedReq) + len(f.preRenderedDiff)
			if tfs.renderedBytes+renderedSz > maxBytes {
				tfs.renderedBudgetExhausted = true
				cp.ClosestMockReq = ""
				cp.ReceivedReq = ""
				f.preRenderedDiff = ""
				tfs.droppedRenderedRequests++
			} else {
				tfs.renderedEntries++
				tfs.renderedBytes += renderedSz
			}
		}
	}

	f.MismatchReport = &cp
	tfs.failures = append(tfs.failures, f)
}

// DroppedFailures reports the number of failure rows dropped from the
// in-memory store (always 0: every row is kept; past budget only rendered
// request strings are elided).
func (tfs *TestFailureStore) DroppedFailures() int {
	return 0
}

// DroppedUnmatchedCalls reports the number of unmatched outgoing-call rows
// dropped from the store (always 0: every row is kept).
func (tfs *TestFailureStore) DroppedUnmatchedCalls() int {
	return 0
}

// DroppedMappingCount reports the number of mapping-only rows dropped from the
// store (always 0: every row is kept).
func (tfs *TestFailureStore) DroppedMappingCount() int {
	return 0
}

// DroppedRenderedRequests reports how many counting unmatched calls had their
// rendered request strings elided because the console rendered-request budget
// was reached while retaining the full failure row.
func (tfs *TestFailureStore) DroppedRenderedRequests() int {
	if tfs == nil {
		return 0
	}
	tfs.mu.Lock()
	defer tfs.mu.Unlock()
	return tfs.droppedRenderedRequests
}

// FailureBytes reports the estimated byte size of rendered request strings and
// pre-rendered console diffs currently retained in the failures slice.
func (tfs *TestFailureStore) FailureBytes() int {
	if tfs == nil {
		return 0
	}
	tfs.mu.Lock()
	defer tfs.mu.Unlock()
	return tfs.renderedBytes
}

func (tfs *TestFailureStore) AddFailure(testSetID, testID string, expectedMocks, actualMocks []string) {
	if tfs == nil {
		return
	}
	tfs.mu.Lock()
	defer tfs.mu.Unlock()

	failure := TestFailure{
		TestSetID:     testSetID,
		TestID:        testID,
		ExpectedMocks: expectedMocks,
		ActualMocks:   actualMocks,
	}
	tfs.appendFailureLocked(failure, false)
}

// AddUnmatchedCallForTest records a mock-not-found error fetched via the
// agent's GetMockErrors API (the path used on all transports, notably the
// HTTP agent transport whose error channel is nil) so it appears in the
// end-of-run mock mismatch report alongside channel-sourced failures.
func (tfs *TestFailureStore) AddUnmatchedCallForTest(testSetID string, testCaseID string, call models.UnmatchedCall) {
	if tfs == nil {
		return
	}
	tfs.mu.Lock()
	defer tfs.mu.Unlock()

	failure := TestFailure{
		TestSetID:     testSetID,
		TestID:        testCaseID,
		ExpectedMocks: []string{},
		ActualMocks:   []string{},
		FailureReason: models.ErrMockNotFound,
		MismatchReport: &models.MockMismatchReport{
			At:            call.At,
			ArrivalAt:     call.ArrivalAt,
			Protocol:      call.Protocol,
			ActualSummary: call.ActualSummary,
			PathTag:       call.PathTag,
			HostTag:       call.HostTag,
			Operation:     call.Operation,
			Command:       call.Command,
			Destination:   call.Destination,
			ClosestMock:   call.ClosestMock,
			Diff:          call.Diff,
			NextSteps:     call.NextSteps,
			MatchPhase:    call.MatchPhase,
			// Carried across so the CLI rendering can tell an out-of-scope
			// destination from a drifted request; the two need different
			// artifacts, not just different hints.
			DestinationScope:      call.DestinationScope,
			ClosestOnAnotherRoute: call.ClosestOnAnotherRoute,
			CandidateCount:        call.CandidateCount,
			FieldDiffs:            call.FieldDiffs,
			ClosestMockReq:        call.ClosestMockReq,
			ReceivedReq:           call.ReceivedReq,
			MissKind:              call.Kind,
			Recorded:              call.Recorded,
			SkippedReads:          call.SkippedReads,
			Differs:               call.Differs,
			FieldReasons:          call.FieldReasons,
			VariablePlaces:        call.VariablePlaces,
			BoundIn:               slices.Clone(call.BoundIn),
			Given:                 call.Given,
			VariableWhy:           call.VariableWhy,
			NotOwned:              call.NotOwned,
			HeldPastWindow:        call.Held, // the proxy's copy of the parser's HeldPastWindow
			Background:            call.Background,
			BackgroundRule:        call.BackgroundRule,
			BackgroundBound:       slices.Clone(call.BackgroundBound), // a copy, as the proxy's: the report shares no slice with the miss
			Reason:                call.Reason,
			Concurrent:            call.Concurrent,
			Answer:                call.Answer,
			Drift:                 call.Drift,
			Reused:                call.Reused,
			WriteKind:             call.WriteKind,
			Source:                call.Source,
			RecordedIn:            call.RecordedIn,
			Earlier:               call.Earlier,
			TrailsOf:              call.TrailsOf,
			Repeat:                call.Repeat.Clone(),
		},
	}
	tfs.appendFailureLocked(failure, true)
}

func (tfs *TestFailureStore) GetFailures() []TestFailure {
	tfs.mu.Lock()
	defer tfs.mu.Unlock()

	// Return a copy to prevent external modifications
	failures := make([]TestFailure, len(tfs.failures))
	copy(failures, tfs.failures)
	return failures
}

type MockDifference struct {
	Key            string
	ExpectedValues []string
	ActualValues   []string
	DiffType       string // "missing", "extra", "different"
}

// CompareMockSlices compares two mock slices and returns the differences
func CompareMockSlices(expected, actual []string) []MockDifference {
	var differences []MockDifference

	// Convert slices to maps for easier comparison
	expectedMap := make(map[string]bool)
	actualMap := make(map[string]bool)

	for _, mock := range expected {
		expectedMap[mock] = true
	}
	for _, mock := range actual {
		actualMap[mock] = true
	}

	// Get all unique keys
	allKeys := make(map[string]bool)
	for mock := range expectedMap {
		allKeys[mock] = true
	}
	for mock := range actualMap {
		allKeys[mock] = true
	}

	// Sort keys for consistent output
	var keys []string
	for key := range allKeys {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	for _, key := range keys {
		_, expectedExists := expectedMap[key]
		_, actualExists := actualMap[key]

		if !expectedExists && actualExists {
			differences = append(differences, MockDifference{
				Key:            key,
				ExpectedValues: []string{},
				ActualValues:   []string{key},
				DiffType:       "extra",
			})
		} else if expectedExists && !actualExists {
			differences = append(differences, MockDifference{
				Key:            key,
				ExpectedValues: []string{key},
				ActualValues:   []string{},
				DiffType:       "missing",
			})
		}
	}

	return differences
}

// partitionPassingMismatches splits passing-test mismatch rows into actionable
// unmatched outgoing calls (which render in the TEST/CALL/COUNT/FIELDS table)
// and mapping-only divergence rows (so passing runs with mapping diffs still
// print them and never emit a warning followed by empty output).
func partitionPassingMismatches(rows []TestFailure) (unmatched, mapping []TestFailure) {
	for _, f := range rows {
		if f.FailureReason == models.ErrMockNotFound {
			if f.MismatchReport != nil && !f.MismatchReport.CountsAgainstTest() {
				continue
			}
			unmatched = append(unmatched, f)
			continue
		}
		if len(f.ExpectedMocks) > 0 || len(f.ActualMocks) > 0 {
			mapping = append(mapping, f)
		}
	}
	return unmatched, mapping
}

// diffsNameADestination reports whether diffs hold a destination field (host,
// container): the recording compared went elsewhere.
func diffsNameADestination(diffs []models.MockFieldDiff) bool {
	for _, d := range diffs {
		if d.Path == "host" || d.Path == "container" {
			return true
		}
	}
	return false
}

// isPayloadDiffRow reports whether f is an outgoing-call payload/body diff
// against a compared candidate mock (as opposed to a no-candidate upstream
// miss or a mapping-only row). In default mode, payload diffs do not fail a
// test and stay in the deduplicated OUTGOING CALL DIFFS table. A miss whose
// closest mock is on another route (ClosestOnAnotherRoute, the parser's
// verdict) is none, whatever field diffs it carries: they say which
// recording was nearest (a GET /config/boot for a POST /oauth/token only
// another test recorded), not what drifted. It is the test's own miss,
// printed in the failed test's MOCK MISMATCH block with its heading and Hint
// (for a call another test recorded, the sessionCalls advice), which the
// table's one row does not carry. An out-of-scope miss with diffs stays a
// table row, merged with its repeats across tests: a sidecar's egress makes
// many.
func isPayloadDiffRow(f TestFailure) bool {
	if f.FailureReason != models.ErrMockNotFound || f.MismatchReport == nil {
		return false
	}
	r := f.MismatchReport
	if r.ClosestOnAnotherRoute && r.DestinationScope != models.DestinationScopeNotInComparedSet {
		return false
	}
	if len(r.FieldDiffs) > 0 || len(r.Differs) > 0 {
		return true
	}
	switch r.MatchPhase {
	case models.MatchPhaseBody, models.MatchPhaseStrict, models.MatchPhaseVariable:
		return true
	}
	return false
}

// outgoingDiffTableWarnMessage chooses an accurate headline above the
// OUTGOING CALL DIFFS table: only labels rows as "Passing tests" when every
// row belongs to a confirmed PASSED test (never for failed tests' payload
// diffs, OBSOLETE tests, or sets whose results could not be read).
func outgoingDiffTableWarnMessage(rows []TestFailure, passedTests map[[2]string]bool, testRunResult bool, failedTestCount int) string {
	hasUnmade, hasDrifted := false, false
	for _, f := range rows {
		if f.FailureReason == unmadeCallReason {
			hasUnmade = true
		} else {
			hasDrifted = true
		}
	}
	if hasUnmade && !hasDrifted {
		if testRunResult {
			return "Tests passed, but some recorded outgoing calls were not seen in their test window (an outgoing call made after the response is written is not attributable to this test's window)."
		}
		return "Some recorded outgoing calls were not seen in their test window (an outgoing call made after the response is written is not attributable to this test's window)."
	}
	if hasUnmade && hasDrifted && testRunResult {
		return "Tests passed, but some outgoing calls differed from or were not seen against the recorded mocks."
	}
	if testRunResult {
		return "Tests passed, but some outgoing calls did not match the recorded mocks."
	}
	allPassed := len(rows) > 0
	for _, f := range rows {
		if !passedTests[[2]string{f.TestSetID, f.TestID}] {
			allPassed = false
			break
		}
	}
	if allPassed {
		return "Passing tests had outgoing calls that did not match the recorded mocks."
	}
	if failedTestCount > 0 {
		return "Outgoing calls did not match the recorded mocks (see each failed test's response diff for why it failed)."
	}
	return "Some outgoing calls did not match the recorded mocks."
}

// partitionRunMismatches separates the run's recorded mismatch rows into:
//   - failedRows: actionable mock/mapping rows printed in verbose MOCK
//     MISMATCH blocks for FAILED tests. In default mode (!mocksFailTests),
//     failed tests' payload-diff rows stay in tableUnmatched instead so they
//     render as concise table rows and never blame mocks for response failures.
//   - tableUnmatched: actionable outgoing-call diffs printed in the single
//     deduplicated OUTGOING CALL DIFFS table (passing tests' diffs, plus
//     default-mode failed tests' payload diffs, even under --disable-mapping).
//   - mappingOnly: mapping-only divergence rows on non-failed tests (suppressed
//     when disableMapping is true).
func partitionRunMismatches(rows []TestFailure, failedTests map[[2]string]bool, testRunResult, disableMapping, mocksFailTests bool) (failedRows, tableUnmatched, mappingOnly []TestFailure) {
	var tableRows []TestFailure
	for _, f := range rows {
		if f.FailureReason == models.ErrMockNotFound && f.MismatchReport != nil && !f.MismatchReport.CountsAgainstTest() {
			continue
		}
		isFailedTest := failedTests[[2]string{f.TestSetID, f.TestID}] || (f.TestID == "" && !testRunResult)
		if isFailedTest {
			if !mocksFailTests && isPayloadDiffRow(f) {
				tableRows = append(tableRows, f)
				continue
			}
			if f.FailureReason != models.ErrMockNotFound && disableMapping {
				continue
			}
			if f.FailureReason == models.ErrMockNotFound || len(f.ExpectedMocks) > 0 || len(f.ActualMocks) > 0 {
				failedRows = append(failedRows, f)
			}
			continue
		}
		tableRows = append(tableRows, f)
	}
	tableUnmatched, mappingOnly = partitionPassingMismatches(tableRows)
	if disableMapping {
		mappingOnly = nil
	}
	return failedRows, tableUnmatched, mappingOnly
}

// joinSortedTestSets returns a deterministic comma-separated list of distinct
// TestSetIDs present in rows.
func joinSortedTestSets(rows []TestFailure) string {
	seen := make(map[string]struct{}, len(rows))
	ids := make([]string, 0, len(rows))
	for _, f := range rows {
		if _, ok := seen[f.TestSetID]; ok {
			continue
		}
		seen[f.TestSetID] = struct{}{}
		ids = append(ids, f.TestSetID)
	}
	sort.Strings(ids)
	return strings.Join(ids, ", ")
}

func joinSortedSetIDsFromTests(tests map[[2]string]bool) string {
	if len(tests) == 0 {
		return ""
	}
	seen := make(map[string]struct{}, len(tests))
	ids := make([]string, 0, len(tests))
	for k := range tests {
		if k[0] == "" {
			continue
		}
		if _, ok := seen[k[0]]; ok {
			continue
		}
		seen[k[0]] = struct{}{}
		ids = append(ids, k[0])
	}
	sort.Strings(ids)
	return strings.Join(ids, ", ")
}

// sanitizeTableCell keeps tabwriter columns aligned even when a call summary
// or diff contains tabs or newlines.
func sanitizeTableCell(s string) string {
	return strings.NewReplacer("\t", " ", "\r", " ", "\n", " ").Replace(s)
}

const maxOutgoingDiffFieldsLen = 120

// capTableCell bounds a table cell to maxLen runes so a raw body diff never
// blows up console table width, pointing the reader to the report when capped.
func capTableCell(s string, maxLen int) string {
	s = strings.TrimSpace(sanitizeTableCell(s))
	runes := []rune(s)
	if maxLen <= 0 || len(runes) <= maxLen {
		return s
	}
	return strings.TrimRight(string(runes[:maxLen]), " ") + "... (see report)"
}

func formatOutgoingCallText(r *models.MockMismatchReport) (text string, emptySummary bool) {
	if r == nil {
		return "(no structured report)", true
	}
	summary := strings.TrimSpace(r.ActualSummary)
	proto := strings.TrimSpace(r.Protocol)
	if summary == "" {
		switch {
		case proto != "":
			text = fmt.Sprintf("[%s] (no summary)", proto)
		default:
			text = "(no structured report)"
		}
		if r.Destination != "" {
			text += " -> " + r.Destination
		}
		return text, true
	}
	text = fmt.Sprintf("[%s] %s", proto, models.WithHTTPOperation(summary, r.Operation))
	if r.Destination != "" && !strings.Contains(summary, r.Destination) {
		text += " -> " + r.Destination
	}
	return text, false
}

// PrintMappingDiffs prints mapping-only divergence notes on w for rows that
// have no outgoing-call MismatchReport.
func (tfs *TestFailureStore) PrintMappingDiffs(w io.Writer, rows []TestFailure) {
	droppedMapping := tfs.DroppedMappingCount()
	if w == nil || (len(rows) == 0 && droppedMapping == 0) {
		return
	}
	headerPrinted := false
	for _, f := range rows {
		diffs := CompareMockSlices(f.ExpectedMocks, f.ActualMocks)
		var missingMocks, extraMocks []string
		for _, d := range diffs {
			switch d.DiffType {
			case "missing":
				missingMocks = append(missingMocks, d.Key)
			case "extra":
				extraMocks = append(extraMocks, d.Key)
			}
		}
		if len(missingMocks) == 0 && len(extraMocks) == 0 {
			continue
		}
		if !headerPrinted {
			_, _ = fmt.Fprintln(w, "\n=========================== MOCK MAPPING DIFFS ===========================")
			headerPrinted = true
		}
		_, _ = fmt.Fprintf(w, "Test: %s / %s\n", f.TestSetID, f.TestID)
		if len(missingMocks) > 0 {
			_, _ = fmt.Fprintf(w, "  Expected mocks not consumed: %s\n", strings.Join(missingMocks, ", "))
		}
		if len(extraMocks) > 0 {
			_, _ = fmt.Fprintf(w, "  Unexpected mocks consumed: %s\n", strings.Join(extraMocks, ", "))
		}
	}
	if droppedMapping > 0 {
		if !headerPrinted {
			_, _ = fmt.Fprintln(w, "\n=========================== MOCK MAPPING DIFFS ===========================")
			headerPrinted = true
		}
		_, _ = fmt.Fprintf(w, "... (%d additional mapping failure(s) omitted due to in-memory store limit)\n", droppedMapping)
	}
	if headerPrinted {
		_, _ = fmt.Fprintln(w)
	}
}

// PrintOutgoingDiffTable prints a single deduplicated summary table of
// outgoing-call payload diffs (TEST | CALL | COUNT | FIELDS) on w for passing
// tests' outgoing diffs, so each unique diff is printed once with its xN count
// without duplicate lines or verbose boxes. Rows with empty call summaries are
// never merged together.
func (tfs *TestFailureStore) PrintOutgoingDiffTable(w io.Writer, rows []TestFailure) {
	if w == nil {
		return
	}
	type diffKey struct {
		test   string
		call   string
		fields string
	}
	type diffRow struct {
		test   string
		call   string
		fields string
		count  int
	}
	seen := map[diffKey]int{}
	out := make([]diffRow, 0, len(rows))
	for _, f := range rows {
		if f.FailureReason != models.ErrMockNotFound && f.FailureReason != unmadeCallReason {
			continue
		}
		r := f.MismatchReport
		if f.FailureReason == models.ErrMockNotFound && r != nil && !r.CountsAgainstTest() {
			continue
		}
		testName := f.TestID
		if f.TestSetID != "" {
			testName = f.TestSetID + " / " + f.TestID
		}
		callText, emptySummary := formatOutgoingCallText(r)
		fieldsText := "no matching mock"
		if f.FailureReason == unmadeCallReason {
			fieldsText = unmadeCallFieldsText
		} else if r != nil {
			fieldsText = summarizeChangedFields(r)
		}
		uncappedFields := strings.TrimSpace(sanitizeTableCell(fieldsText))
		row := diffRow{
			test:   sanitizeTableCell(testName),
			call:   sanitizeTableCell(callText),
			fields: capTableCell(fieldsText, maxOutgoingDiffFieldsLen),
			count:  1,
		}
		if emptySummary {
			out = append(out, row)
			continue
		}
		key := diffKey{test: row.test, call: row.call, fields: uncappedFields}
		if idx, dup := seen[key]; dup {
			out[idx].count++
			continue
		}
		seen[key] = len(out)
		out = append(out, row)
	}
	droppedUnmatched := tfs.DroppedUnmatchedCalls()
	droppedUnmade := tfs.DroppedUnmadeOutgoingCalls()
	if len(out) == 0 && droppedUnmatched == 0 && droppedUnmade == 0 {
		return
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].test != out[j].test {
			return out[i].test < out[j].test
		}
		if out[i].call != out[j].call {
			return out[i].call < out[j].call
		}
		return out[i].fields < out[j].fields
	})
	_, _ = fmt.Fprintln(w, "\n=========================== OUTGOING CALL DIFFS ===========================")
	if len(out) > 0 {
		tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
		_, _ = fmt.Fprintln(tw, "TEST\tCALL\tCOUNT\tFIELDS")
		for _, row := range out {
			_, _ = fmt.Fprintf(tw, "%s\t%s\tx%d\t%s\n", row.test, row.call, row.count, row.fields)
		}
		_ = tw.Flush()
	}
	if droppedUnmatched > 0 {
		_, _ = fmt.Fprintf(w, "... (%d additional unmatched outgoing call(s) omitted due to in-memory store limit)\n", droppedUnmatched)
	}
	if droppedUnmade > 0 {
		_, _ = fmt.Fprintf(w, "... (%d additional unmade outgoing call(s) omitted due to in-memory store limit)\n", droppedUnmade)
	}
	_, _ = fmt.Fprintln(w)
}

func summarizeChangedFields(r *models.MockMismatchReport) string {
	if r == nil {
		return ""
	}
	var fields []string
	seen := map[string]struct{}{}
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			fields = append(fields, p)
		}
	}
	for _, fd := range r.FieldDiffs {
		add(fd.Path)
	}
	if len(fields) == 0 {
		for _, d := range r.Differs {
			add(d)
		}
	}
	if len(fields) > 0 {
		sort.Strings(fields)
		return strings.Join(fields, ", ")
	}
	if d := strings.TrimSpace(strings.ReplaceAll(r.Diff, "\n", " ")); d != "" {
		return d
	}
	if r.DestinationScope == models.DestinationScopeNotInComparedSet {
		return "no recorded mock for destination"
	}
	if r.RecordedIn != "" {
		return fmt.Sprintf("no matching mock (recorded in %s)", r.RecordedIn)
	}
	return "no matching mock"
}

// PrintFailuresTable prints all failures on w, keploy's console, one block
// per failed test case: a "Mock mismatch" heading for each unique unmatched
// outgoing call followed by the same Expect/Actual diff used for HTTP test-case
// mismatches, and the hint. The console only, never a log: it names each call
// whole (Replayer.console). Nothing for a nil w.
func (tfs *TestFailureStore) PrintFailuresTable(w io.Writer) {
	if w == nil {
		return
	}
	tfs.mu.Lock()
	rows := append([]TestFailure(nil), tfs.failures...)
	tfs.mu.Unlock()
	if len(rows) == 0 {
		_, _ = fmt.Fprintln(w, "No test failures recorded.")
		return
	}
	tfs.PrintFailuresTableRows(w, rows)
}

// failedMissDedupKey builds an exact dedup key for a failed test's verbose
// mock-mismatch block: distinct field values, raw diffs, or hints (such as
// eviction notes or RecordedIn) produce distinct keys so evidence is never
// collapsed onto the first occurrence, while truly identical repeats still
// dedup with (occurred xN).
func failedMissDedupKey(callText string, r *models.MockMismatchReport, preRenderedDiff string) string {
	var b strings.Builder
	writeField := func(s string) {
		_, _ = fmt.Fprintf(&b, "%d:%s|", len(s), s)
	}
	writeField(callText)
	writeField(preRenderedDiff)
	if r == nil {
		return b.String()
	}
	writeField(r.ClosestMock)
	writeField(string(r.MatchPhase))
	writeField(string(r.DestinationScope))
	writeField(r.RecordedIn)
	writeField(r.NextSteps)
	if len(r.FieldDiffs) > 0 {
		fds := append([]models.MockFieldDiff(nil), r.FieldDiffs...)
		sort.Slice(fds, func(i, j int) bool {
			if fds[i].Path != fds[j].Path {
				return fds[i].Path < fds[j].Path
			}
			if fds[i].Kind != fds[j].Kind {
				return fds[i].Kind < fds[j].Kind
			}
			if fds[i].Expected != fds[j].Expected {
				return fds[i].Expected < fds[j].Expected
			}
			return fds[i].Actual < fds[j].Actual
		})
		for _, fd := range fds {
			writeField(fd.Path)
			writeField(string(fd.Kind))
			writeField(fd.Expected)
			writeField(fd.Actual)
		}
	}
	if len(r.Differs) > 0 {
		differs := append([]string(nil), r.Differs...)
		sort.Strings(differs)
		for _, d := range differs {
			writeField(d)
		}
	}
	writeField(r.Diff)
	writeField(r.ClosestMockReq)
	writeField(r.ReceivedReq)
	return b.String()
}

// PrintFailuresTableRows prints verbose mock-mismatch failure blocks for rows
// only (so a mixed run prints verbose blocks only for FAILED tests' own rows),
// deduplicating repeated identical (test, call, field values, hint) misses
// within a test while preserving every distinct value or hint.
func (tfs *TestFailureStore) PrintFailuresTableRows(w io.Writer, rows []TestFailure) {
	dropped := tfs.DroppedUnmatchedCalls()
	if w == nil || (len(rows) == 0 && dropped == 0) {
		return
	}

	_, _ = fmt.Fprintln(w, "\n=========================== MOCK MISMATCH ===========================")

	testSetGroups := make(map[string][]TestFailure)
	for _, failure := range rows {
		testSetGroups[failure.TestSetID] = append(testSetGroups[failure.TestSetID], failure)
	}
	var testSetIDs []string
	for testSetID := range testSetGroups {
		testSetIDs = append(testSetIDs, testSetID)
	}
	sort.Strings(testSetIDs)

	for _, testSetID := range testSetIDs {
		testIDGroups := make(map[string][]TestFailure)
		for _, failure := range testSetGroups[testSetID] {
			testIDGroups[failure.TestID] = append(testIDGroups[failure.TestID], failure)
		}
		var testIDs []string
		for testID := range testIDGroups {
			testIDs = append(testIDs, testID)
		}
		sort.Strings(testIDs)

		for _, testID := range testIDs {
			_, _ = fmt.Fprintf(w, "\nTest: %s / %s\n", testSetID, testID)

			type missEntry struct {
				report          *models.MockMismatchReport
				preRenderedDiff string
				count           int
			}
			var dedupedMisses []missEntry
			seenMiss := map[string]int{}
			var mappingNotes []string
			seenNotes := map[string]struct{}{}
			var anyOutOfScope bool

			for _, failure := range testIDGroups[testID] {
				if failure.FailureReason == models.ErrMockNotFound {
					r := failure.MismatchReport
					if r != nil && r.DestinationScope == models.DestinationScopeNotInComparedSet {
						anyOutOfScope = true
					}
					callText, emptySummary := formatOutgoingCallText(r)
					if emptySummary {
						dedupedMisses = append(dedupedMisses, missEntry{report: r, preRenderedDiff: failure.preRenderedDiff, count: 1})
					} else {
						k := failedMissDedupKey(callText, r, failure.preRenderedDiff)
						if idx, ok := seenMiss[k]; ok {
							dedupedMisses[idx].count++
						} else {
							seenMiss[k] = len(dedupedMisses)
							dedupedMisses = append(dedupedMisses, missEntry{report: r, preRenderedDiff: failure.preRenderedDiff, count: 1})
						}
					}
				}
				if len(failure.ExpectedMocks) > 0 || len(failure.ActualMocks) > 0 {
					differences := CompareMockSlices(failure.ExpectedMocks, failure.ActualMocks)
					var missingMocks, extraMocks []string
					for _, diff := range differences {
						switch diff.DiffType {
						case "missing":
							missingMocks = append(missingMocks, diff.Key)
						case "extra":
							extraMocks = append(extraMocks, diff.Key)
						}
					}
					if len(missingMocks) > 0 {
						note := fmt.Sprintf("Expected mocks not consumed: %s", strings.Join(missingMocks, ", "))
						if _, ok := seenNotes[note]; !ok {
							seenNotes[note] = struct{}{}
							mappingNotes = append(mappingNotes, note)
						}
					}
					if len(extraMocks) > 0 {
						note := fmt.Sprintf("Unexpected mocks consumed: %s", strings.Join(extraMocks, ", "))
						if _, ok := seenNotes[note]; !ok {
							seenNotes[note] = struct{}{}
							mappingNotes = append(mappingNotes, note)
						}
					}
				}
			}
			for _, m := range dedupedMisses {
				printMismatchReportWithDiff(w, m.report, m.preRenderedDiff)
				if m.count > 1 {
					_, _ = fmt.Fprintf(w, "  (occurred x%d)\n", m.count)
				}
			}
			for _, note := range mappingNotes {
				_, _ = fmt.Fprintf(w, "  %s\n", note)
			}
			// ONCE PER TEST, not once per missed call. The likely causes are
			// static text that is identical for every out-of-scope miss, and
			// one out-of-scope container produces one miss per outgoing call
			// it makes — inlining them in each call's hint put the same ~1 KB
			// paragraph on screen dozens of times per test.
			if anyOutOfScope {
				_, _ = fmt.Fprintln(w, models.RenderOutOfScopeDestinationCauses("  "))
			}
		}
	}
	if dropped > 0 {
		_, _ = fmt.Fprintf(w, "\n... (%d additional failure(s) omitted due to in-memory store limit)\n", dropped)
	}
	_, _ = fmt.Fprintln(w)
}

// printMismatchReport renders one unmatched outgoing call on w: a heading,
// then the best available view — a side-by-side whole-request diff when the
// parser rendered both requests, else the structured FIELD | EXPECTED |
// RECEIVED table, else the one-line Diff — followed by the hint.
func printMismatchReport(w io.Writer, r *models.MockMismatchReport) {
	printMismatchReportWithDiff(w, r, "")
}

func printMismatchReportWithDiff(w io.Writer, r *models.MockMismatchReport, preRenderedDiff string) {
	if r == nil {
		_, _ = fmt.Fprintln(w, "  Outgoing call mock was not matched")
		return
	}
	// When nothing in the compared set targets this destination there is no
	// meaningful "closest mock": the matcher picked the least-distant mock in
	// the pool, which belongs to a DIFFERENT upstream. Naming it in the
	// heading and rendering a side-by-side diff against it invites the reader
	// to reconcile two requests that were never related — the first cut of
	// this diagnostic fixed only the hint and left that diff leading the
	// output. The structured evidence (ClosestMock, FieldDiffs, both rendered
	// requests) stays on the report object for the yaml/platform consumers;
	// only this human rendering suppresses it.
	outOfScope := r.DestinationScope == models.DestinationScopeNotInComparedSet

	// The call whole, beside the path tag the agent's miss line names it
	// by (r.PathTag): the line names it by its shape, every path segment {}.
	heading := fmt.Sprintf("  Mock mismatch: [%s] %s", r.Protocol, models.WithPathTag(models.WithHTTPOperation(r.ActualSummary, r.Operation), r.PathTag))
	// The destination whole, beside the host tag the agent's miss line
	// names it by (r.HostTag): the line names it by its labels' shape.
	heading += models.DestinationNamed(r.Destination, r.HostTag)
	if r.ClosestMock != "" && !outOfScope {
		heading += fmt.Sprintf("   (closest mock: %s)", r.ClosestMock)
	}
	if r.MatchPhase != "" {
		heading += fmt.Sprintf("   [match stopped at: %s", r.MatchPhase)
		if r.CandidateCount > 0 {
			heading += fmt.Sprintf(", %d candidate mock(s)", r.CandidateCount)
		}
		heading += "]"
	}
	_, _ = fmt.Fprintln(w, heading)

	switch {
	case outOfScope:
		// Say why the diff is missing, so its absence reads as a deliberate
		// answer rather than a renderer that gave up — but say it in six
		// words: the hint printed immediately below already opens with "No
		// recorded <protocol> mock in the compared set targets <host>." and a
		// full second copy of that sentence, once per missed call, was pure
		// duplication.
		_, _ = fmt.Fprintln(w, "  (closest-mock diff omitted — see hint)")
	case r.MatchPhase == models.MatchPhaseVariable && r.Diff != "":
		// A test variable did not hold: the recording is not what the call
		// should have sent (it holds the recorded value, not this run's), so
		// a request diff against it would mislead. The diff names the
		// variable, the value it has in this test and the one the call sent.
		_, _ = fmt.Fprintf(w, "  Diff: %s\n", strings.ReplaceAll(r.Diff, "\n", " "))
	case preRenderedDiff != "":
		_, _ = io.WriteString(w, preRenderedDiff)
	case r.ClosestMockReq != "" && r.ReceivedReq != "":
		printRequestDiff(w, r.ClosestMock, r.ClosestMockReq, r.ReceivedReq)
	case len(r.FieldDiffs) > 0:
		printFieldDiffTable(w, r.FieldDiffs)
	case r.Diff != "":
		_, _ = fmt.Fprintf(w, "  Diff: %s\n", strings.ReplaceAll(r.Diff, "\n", " "))
	}

	if r.NextSteps != "" {
		_, _ = fmt.Fprintf(w, "  Hint: %s\n", strings.ReplaceAll(r.NextSteps, "\n", " "))
	}
}

// printRequestDiff renders the closest mock's recorded request against the live
// request in the SAME visual style as an HTTP test-case (response) mismatch: a
// boxed diff whose rows are Expect/Actual sub-tables for the request line,
// headers and body, produced by the shared matcher.DiffsPrinter. expected and
// received are the whole rendered requests (request line + headers + body) the
// parser emitted; the body therefore diffs field-by-field (changed fields
// only), exactly like a response-body mismatch. On w.
func printRequestDiff(w io.Writer, mockName, expected, received string) {
	title := mockName
	if title == "" {
		title = "closest mock"
	}
	dp := matcherUtils.NewDiffsPrinterOut(w, title)

	mockLine, mockHeaders, mockBody := parseRenderedRequest(expected)
	liveLine, liveHeaders, liveBody := parseRenderedRequest(received)

	// Request line -> method + target, surfaced as Expect/Actual rows only when
	// they differ (for a body mismatch the closest mock shares method/path).
	mockMethod, mockTarget := splitRequestLine(mockLine)
	liveMethod, liveTarget := splitRequestLine(liveLine)
	if mockMethod != liveMethod {
		dp.PushHeaderDiff(mockMethod, liveMethod, "method", nil)
	}
	if mockTarget != liveTarget {
		dp.PushHeaderDiff(mockTarget, liveTarget, "url", nil)
	}

	// Headers: push a row whenever a key is present on only one side or its
	// value differs. Two-value lookups distinguish an absent header from one
	// present with an empty value, so a key-presence mismatch (the exact reason
	// a mock can be rejected) is never silently dropped.
	for k, mv := range mockHeaders {
		if lv, ok := liveHeaders[k]; !ok || mv != lv {
			dp.PushHeaderDiff(mv, lv, k, nil)
		}
	}
	for k, lv := range liveHeaders {
		if _, ok := mockHeaders[k]; !ok {
			dp.PushHeaderDiff("", lv, k, nil)
		}
	}

	// Body: JSON bodies diff field-by-field (changed fields only), just like a
	// response body mismatch; non-JSON falls back to a plain Expect/Actual cell.
	dp.PushBodyDiff(mockBody, liveBody, nil)

	_ = dp.Render()
}

// parseRenderedRequest splits a rendered request
// ("METHOD target\nKey: val\n...\n\n<body>") back into its request line, header
// map and body so the pieces can feed the shared Expect/Actual diff renderer.
func parseRenderedRequest(s string) (line string, headers map[string]string, body string) {
	headers = map[string]string{}
	headBlock := s
	if i := strings.Index(s, "\n\n"); i >= 0 {
		headBlock, body = s[:i], s[i+2:]
	}
	lines := strings.Split(headBlock, "\n")
	if len(lines) == 0 {
		return line, headers, body
	}
	line = lines[0]
	for _, l := range lines[1:] {
		if j := strings.Index(l, ": "); j >= 0 {
			headers[l[:j]] = l[j+2:]
		}
	}
	return line, headers, body
}

// splitRequestLine splits "METHOD target" into its method and target.
func splitRequestLine(line string) (method, target string) {
	if i := strings.Index(line, " "); i >= 0 {
		return line[:i], line[i+1:]
	}
	return line, ""
}

// printFieldDiffTable renders the compact FIELD | EXPECTED | RECEIVED table —
// the fallback when whole-request renders aren't available. Reads the
// noise-vocabulary MockFieldDiff (Path/Kind/Expected/Actual). On w.
func printFieldDiffTable(w io.Writer, fieldDiffs []models.MockFieldDiff) {
	colWidths := tw.NewMapper[int, int]().Set(0, 24).Set(1, 40).Set(2, 40)
	table := tablewriter.NewTable(w,
		tablewriter.WithRendition(tw.Rendition{
			Settings: tw.Settings{Separators: tw.Separators{BetweenRows: tw.On}},
		}),
		tablewriter.WithRowAutoWrap(1),
		tablewriter.WithHeaderAlignment(tw.AlignCenter),
		tablewriter.WithRowAlignment(tw.AlignLeft),
		tablewriter.WithMaxWidth(120),
		tablewriter.WithColumnWidths(colWidths),
	)
	table.Header([]string{"FIELD", "EXPECTED (MOCK)", "RECEIVED (REQUEST)"})
	for _, d := range fieldDiffs {
		exp, rec := d.Expected, d.Actual
		switch d.Kind {
		case models.DiffKindMissingInLive:
			rec = "(missing)"
		case models.DiffKindMissingInMock:
			exp = "(not recorded)"
		case models.DiffKindTypeChanged:
			exp, rec = "type "+d.Expected, "type "+d.Actual
		}
		table.Append([]string{d.Path, exp, rec})
	}
	table.Render()
}

// setStartupMocks records the test-set-scoped startup section on a mapping
// being built during replay.
//
// consumed is the mock set captured by GetConsumedMocks immediately after the
// application became ready and before the first test case ran, so every entry
// is boot traffic by construction — there is no need to infer membership from
// per-test window arithmetic.
//
// Deduped by name and order-stable, so re-running a test set produces a
// byte-identical section rather than churning mappings.yaml.
//
// A mock may legitimately appear BOTH here and under a test's list: session-
// and connection-tier mocks are consumed at boot and again by tests that
// re-handshake, and upsertActualTestMockMapping deliberately keeps those in the
// per-test list ("always keep" carve-out). Both sides only ever ADD names to
// the pool the agent loads, so the overlap is harmless — and removing it would
// reintroduce the empty-mapping bug that carve-out exists to prevent.
func setStartupMocks(mapping *models.Mapping, consumed []models.MockState) {
	if mapping == nil || len(consumed) == 0 {
		return
	}

	seen := make(map[string]struct{}, len(consumed))
	entries := make([]models.MockEntry, 0, len(consumed))
	for _, m := range consumed {
		if m.Name == "" {
			continue
		}
		if _, dup := seen[m.Name]; dup {
			continue
		}
		seen[m.Name] = struct{}{}

		timestamp := m.Timestamp
		if m.ReqTimestampMock != "" {
			if t, err := time.Parse(time.RFC3339Nano, m.ReqTimestampMock); err == nil {
				timestamp = t.Unix()
			}
		}
		entries = append(entries, models.MockEntry{
			Name:             m.Name,
			Kind:             string(m.Kind),
			Timestamp:        timestamp,
			ReqTimestampMock: m.ReqTimestampMock,
			ResTimestampMock: m.ResTimestampMock,
		})
	}

	mapping.Startup = entries
}

// dropStartupMockInfos removes test-set-scoped startup mocks from a
// MockMismatch side.
//
// Applied to expected AND actual, mirroring pkg/service/runner's
// checkMockMismatches and the DNS carve-out beside it. Startup mocks belong to
// the test set, not to any one test, so neither their presence nor their
// absence in a given test is a mismatch worth reporting — and because a
// session- or connection-tier mock legitimately appears in both the startup
// section and a per-test list, filtering only one side would turn every such
// name into a phantom on the other.
//
// Report-only: MockMismatches does not feed the pass/fail or obsolescence
// decision, which is why this cannot mask a real failure.
func dropStartupMockInfos(infos []models.MockMismatchMock, startupNames []string) []models.MockMismatchMock {
	if len(infos) == 0 || len(startupNames) == 0 {
		return infos
	}
	startup := make(map[string]struct{}, len(startupNames))
	for _, n := range startupNames {
		startup[n] = struct{}{}
	}
	out := make([]models.MockMismatchMock, 0, len(infos))
	for _, i := range infos {
		if _, isStartup := startup[i.Name]; isStartup {
			continue
		}
		out = append(out, i)
	}
	return out
}
