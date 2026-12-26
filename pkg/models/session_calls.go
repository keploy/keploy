package models

import (
	"net"
	"strings"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/provenswitch"
)

// SessionCallRule declares an HTTP or HTTP/2 call that every test may be
// served from any test's recording of it: a call several tests need though
// only one recorded it (a token the app fetches once and caches, a shared
// configuration read). A recording whose recorder stated its HTTP calls
// per-test (MetadataLifetimeKey) serves each test its own calls only, and
// such a call misses in every test but the one that made it at record time;
// declaring it in keploy.yaml (sessionCalls) serves it to every test,
// without recording again.
//
// Under the proven switch (KEPLOY_PROVEN) a test is served, of the calls a
// rule declares, only a recording made outside every test (in TestMain or at
// start-up), and only of a call the rule names exactly: Method set and
// Path or PathPrefix the call's whole path (names). Another test's recording
// of it stays that test's.
//
// Host is required; Method and Path or PathPrefix narrow the rule when set.
type SessionCallRule struct {
	// Host is the upstream's host, compared case-insensitively. Without a port
	// it matches the host on any port; with one, only that port.
	Host string `json:"host" yaml:"host" mapstructure:"host"`
	// Method, when set, restricts the rule to one HTTP method
	// (case-insensitive).
	Method string `json:"method,omitempty" yaml:"method,omitempty" mapstructure:"method"`
	// Path, when set, restricts the rule to that exact request path (never its
	// subpaths). Mutually exclusive with PathPrefix.
	Path string `json:"path,omitempty" yaml:"path,omitempty" mapstructure:"path"`
	// PathPrefix, when set, restricts the rule to the paths it begins, on
	// segment boundaries: "/oauth" matches "/oauth" and "/oauth/token", not
	// "/oauthx". A PathPrefix that ends with "/" matches anything under it.
	PathPrefix string `json:"pathPrefix,omitempty" yaml:"pathPrefix,omitempty" mapstructure:"pathPrefix"`
}

// Problem says why the rule can match no call, or "" when it can: it names no
// host, or names a URL or a path where the host belongs. ValidateFlags warns
// of it, as a rule that matches nothing is otherwise silent.
func (r SessionCallRule) Problem() string {
	switch {
	case strings.TrimSpace(r.Host) == "":
		return "it names no host"
	case strings.Contains(r.Host, "://") || strings.ContainsAny(r.Host, "/?#"):
		return "its host is a URL or a path; name the host, and a port if it has one, as the request's Host header does"
	case r.Path != "" && r.PathPrefix != "":
		return "it sets both path and pathPrefix; set one or the other"
	}
	return ""
}

// matches reports whether the rule covers a call of method to host and path.
func (r SessionCallRule) matches(method, host, path string) bool {
	if r.Host == "" || (r.Path != "" && r.PathPrefix != "") {
		return false
	}
	if r.Method != "" && !strings.EqualFold(r.Method, method) {
		return false
	}
	if !sessionCallHostMatches(r.Host, host) {
		return false
	}
	if r.Path != "" {
		return path == r.Path
	}
	if r.PathPrefix == "" {
		return true
	}
	if strings.HasSuffix(r.PathPrefix, "/") {
		return strings.HasPrefix(path, r.PathPrefix)
	}
	return path == r.PathPrefix || strings.HasPrefix(path, r.PathPrefix+"/")
}

// names reports whether the rule names a call of method to host and path
// exactly: it states the method, and its Path or PathPrefix is the call's whole
// path, on a host it matches. Under the proven switch only such a rule serves a
// test a recording made outside every test (Mock.DeclaredSessionCall).
func (r SessionCallRule) names(method, host, path string) bool {
	if r.Method == "" {
		return false
	}
	if r.Path != "" {
		return r.Path == path && r.matches(method, host, path)
	}
	return r.PathPrefix == path && r.matches(method, host, path)
}

func sessionCallHostMatches(rule, host string) bool {
	if strings.EqualFold(rule, host) {
		return true
	}
	if _, _, err := net.SplitHostPort(rule); err == nil {
		// The rule names a port: only that host and port match.
		return false
	}
	h := host
	if hh, _, err := net.SplitHostPort(host); err == nil {
		h = hh
	}
	return strings.EqualFold(rule, h)
}

var sessionCalls atomic.Pointer[[]SessionCallRule]

// sessionCallsOn is whether the rules SetSessionCalls installed last are any.
var sessionCallsOn atomic.Bool

// SetSessionCalls installs the process's declared session calls (keploy.yaml
// sessionCalls), which DeriveLifetime applies to every HTTP and HTTP/2 mock
// it derives per-test from then on. The keploy CLI installs them from its
// configuration before it reads a mock, and hands the agent each mock with
// the lifetime it derived.
func SetSessionCalls(rules []SessionCallRule) {
	cp := append([]SessionCallRule(nil), rules...)
	sessionCalls.Store(&cp)
	sessionCallsOn.Store(len(cp) > 0)
	mockRulesChanged()
}

// SessionCallsDeclared reports whether the process declares any session call
// (SetSessionCalls).
func SessionCallsDeclared() bool { return sessionCallsOn.Load() }

// DeclaredSessionCall reports whether m is an HTTP or HTTP/2 call its
// recorder stated per-test that a declared session call (SetSessionCalls,
// keploy.yaml sessionCalls) names exactly, by its method and its whole path
// (SessionCallRule.names). Under the proven switch a test is served such a
// call from a recording made outside every test (exactView.sharesRest); a
// rule that covers it only by a path prefix, or with no method, does not
// serve it there, so that no recording is served to a path or method no
// one declared. DeriveLifetime gives a stated per-test call any rule covers
// LifetimeSession, but it stays a data-plane recording (IsProtocolPhase
// reads the stated lifetime).
func (m *Mock) DeclaredSessionCall() bool {
	if m == nil {
		return false
	}
	lt, ok := statedLifetime(m)
	return ok && lt == LifetimePerTest && namedSessionCall(m)
}

// CoveredBySessionCall reports whether m is an HTTP or HTTP/2 recording that
// any declared session call covers (SetSessionCalls, keploy.yaml
// sessionCalls), including rules that match by path prefix or omit the method.
func (m *Mock) CoveredBySessionCall() bool {
	return m != nil && declaredSessionCall(m)
}

// ServedAsSessionCall reports whether m is served to every test as a declared
// session call under the active mode: under the proven switch (KEPLOY_PROVEN)
// only a stated per-test recording named exactly by method and whole path
// (DeclaredSessionCall); by default, any HTTP or HTTP/2 recording covered by
// a sessionCalls rule (CoveredBySessionCall).
func (m *Mock) ServedAsSessionCall() bool {
	if provenswitch.On() {
		return m.DeclaredSessionCall()
	}
	return m.CoveredBySessionCall()
}

// SessionCallDeclared says how the declared session calls (SetSessionCalls)
// declare a call of method to host and path, a live call, as a miss's hint
// reads it: covered, when a rule covers it (by a path prefix too), and
// named, when a rule names it exactly (SessionCallRule.names), which alone
// serves it to a test under the proven switch. An empty path is the root,
// "/", as httpCallOf reads a recording's.
func SessionCallDeclared(method, host, path string) (covered, named bool) {
	rules := sessionCalls.Load()
	if rules == nil {
		return false, false
	}
	if path == "" {
		path = "/"
	}
	return rulesCover(*rules, method, host, path), rulesName(*rules, method, host, path)
}

// rulesName reports whether one of rules names a call of method to host and
// path exactly (SessionCallRule.names).
func rulesName(rules []SessionCallRule, method, host, path string) bool {
	for _, r := range rules {
		if r.names(method, host, path) {
			return true
		}
	}
	return false
}

// rulesCover reports whether one of rules covers a call of method to host and
// path.
func rulesCover(rules []SessionCallRule, method, host, path string) bool {
	for _, r := range rules {
		if r.matches(method, host, path) {
			return true
		}
	}
	return false
}

// declaredSessionCall reports whether m is an HTTP or HTTP/2 call a declared
// session call covers (SetSessionCalls).
func declaredSessionCall(m *Mock) bool {
	rules := sessionCalls.Load()
	if rules == nil {
		return false
	}
	return sessionCallsCover(*rules, m)
}

// sessionCallsCover reports whether m is an HTTP or HTTP/2 call one of rules
// covers.
func sessionCallsCover(rules []SessionCallRule, m *Mock) bool {
	if len(rules) == 0 {
		return false
	}
	method, host, path, ok := httpCallOf(m)
	return ok && rulesCover(rules, method, host, path)
}

// namedSessionCall reports whether m is an HTTP or HTTP/2 call a declared
// session call names exactly (SessionCallRule.names).
func namedSessionCall(m *Mock) bool {
	rules := sessionCalls.Load()
	if rules == nil {
		return false
	}
	method, host, path, ok := httpCallOf(m)
	return ok && rulesName(*rules, method, host, path)
}

// httpCallOf is the method, upstream host and path of an HTTP or HTTP/2 mock's
// request. The recorder writes an HTTP request's URL as the client sent it,
// usually a path, with the upstream in the Host header.
func httpCallOf(m *Mock) (method, host, path string, ok bool) {
	if m != nil && m.onDisk != nil {
		if m.onDisk.hasHTTPCall {
			return m.onDisk.httpMethod, m.onDisk.httpHost, m.onDisk.httpPath, true
		}
		return "", "", "", false
	}
	switch {
	case m.Kind == HTTP && m.Spec.HTTPReq != nil:
		method = string(m.Spec.HTTPReq.Method)
		u, err := ParseRequestURL(m.Spec.HTTPReq.URL)
		if err != nil {
			return "", "", "", false
		}
		host, path = u.Host, u.Path
		if host == "" {
			for k, v := range m.Spec.HTTPReq.Header {
				if strings.EqualFold(k, "Host") {
					host = v
					break
				}
			}
		}
	case m.Kind == HTTP2 && m.Spec.HTTP2Req != nil:
		method = string(m.Spec.HTTP2Req.Method)
		host = m.Spec.HTTP2Req.Authority
		u, err := ParseRequestURL(m.Spec.HTTP2Req.URL)
		if err != nil {
			return "", "", "", false
		}
		path = u.Path
		if host == "" {
			host = u.Host
		}
	default:
		return "", "", "", false
	}
	if path == "" {
		path = "/"
	}
	return method, host, path, host != ""
}
