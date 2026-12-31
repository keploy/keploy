package models

import (
	"encoding/json"
	"net"
	"net/url"
	"path"
	"strconv"
	"strings"

	"go.keploy.io/server/v3/pkg/provenswitch"
)

// PassThroughMode selects how keploy treats egress to a matched telemetry /
// noisy endpoint (port/host). See PassThroughRule.
type PassThroughMode string

const (
	// PassThroughSkip: never record egress to the matched endpoint. On replay,
	// keploy synthesizes a protocol-appropriate success (HTTP 200 / gRPC
	// grpc-status:0) so the telemetry client succeeds without a recorded mock.
	// In proxyless/DaemonSet mode this is enforced in-kernel (never captured).
	PassThroughSkip PassThroughMode = "skip"
	// PassThroughRecordOne: record exactly ONE exchange per
	// (host,port,path,method) and, on replay, serve that recorded response for
	// every matching call body-agnostically (no fuzzy match). Keeps a correctly
	// shaped response for clients that parse it (e.g. Datadog /v0.7/config).
	PassThroughRecordOne PassThroughMode = "recordOne"
	// PassThroughOff: an explicit opt-out. The endpoint is matched (so it can
	// override a built-in default for the same target) but is NOT treated as
	// passthrough — it is recorded and replayed as a normal dependency. This is
	// how a user turns off a built-in telemetry default when that endpoint is
	// actually one of their own internal routes they need matched on replay.
	PassThroughOff PassThroughMode = "off"
)

// DefaultPassThroughMode is applied to a rule whose Mode is empty and to the
// bare-scalar shorthand form.
const DefaultPassThroughMode = PassThroughRecordOne

// PassThroughRule marks telemetry / noisy egress that keploy should not capture
// normally. A rule matches an egress call when every field it sets matches: Host
// matches the destination host/authority, Port equals the destination port, Path
// matches the request path (segment-boundary by default, see PathPrefix), and
// Method (if set) equals the request method. Body and query are never part of the
// match — that is the point of passthrough.
//
// Config form (keploy.yml, decoded by viper/mapstructure) is the OBJECT form only:
//   - {port: 8126, mode: skip}   or   {host: "*.datadoghq.com", mode: recordOne}
//
// The bare-scalar shorthand (a lone `8126`) is accepted ONLY on the JSON agent
// wire (UnmarshalJSON); it is NOT supported in keploy.yml because mapstructure
// does not call UnmarshalJSON. Do not document the scalar form for keploy.yml.
type PassThroughRule struct {
	Port uint32          `json:"port,omitempty" yaml:"port,omitempty" mapstructure:"port"`
	Host string          `json:"host,omitempty" yaml:"host,omitempty" mapstructure:"host"`
	Path string          `json:"path,omitempty" yaml:"path,omitempty" mapstructure:"path"`
	Mode PassThroughMode `json:"mode,omitempty" yaml:"mode,omitempty" mapstructure:"mode"`
	// ID is a stable identifier for a BUILT-IN default (see TelemetryDefaults). A
	// UI/client disables a built-in by echoing its ID back as an override rule
	// {id: "<id>", mode: "off"} — the disable then targets the built-in by identity
	// and can't miss because a field (Method/PathPrefix/…) wasn't mirrored. Empty
	// on user-authored rules, which match by (host,port,path,method) as usual.
	ID string `json:"id,omitempty" yaml:"id,omitempty" mapstructure:"id"`
	// Method, when non-empty, restricts the rule to one HTTP method (case-
	// insensitive). Built-in telemetry defaults set "POST" so a GET to a
	// same-named app route isn't swallowed. Empty ⇒ any method.
	Method string `json:"method,omitempty" yaml:"method,omitempty" mapstructure:"method"`
	// PathPrefix, when true, matches Path as a raw prefix (needed for the OTLP/gRPC
	// service path). When false (default) Path matches on segment boundaries only
	// (reqPath == Path, or reqPath starts with Path+"/"), so a rule for "/ingest"
	// does NOT swallow an app route "/ingestData".
	PathPrefix bool `json:"pathPrefix,omitempty" yaml:"pathPrefix,omitempty" mapstructure:"pathPrefix"`
	// QueryKeys names the query parameters that are significant to endpoint
	// identity under recordOne. Params listed here are folded into the record-time
	// dedup key and required to match at replay; every other query param (e.g. a
	// per-session run_id/token) is ignored, so recordOne still collapses repeat
	// calls. Empty (the default) means the query is ignored entirely.
	//
	// This exists mainly for BuiltinTelemetryDefaults: query-multiplexed
	// collectors — New Relic POSTs every RPC to one path, keyed only by
	// ?method= — would otherwise collapse all operations to a single mock.
	// Users rarely need to set it by hand; the built-ins carry it for known APIs.
	QueryKeys []string `json:"queryKeys,omitempty" yaml:"queryKeys,omitempty" mapstructure:"queryKeys"`
}

// UnmarshalJSON accepts either the object form ({port,host,path,mode}) or the
// bare-scalar shorthand: a JSON number (a port) or a numeric string ("8126").
// The shorthand defaults Mode to DefaultPassThroughMode. This is for the JSON
// AGENT WIRE only, e.g. `[8126, {"port":4317,"mode":"skip"}]` — it does NOT apply
// to keploy.yml, which is decoded by mapstructure (never calls UnmarshalJSON), so
// the config file must use the object form. See the struct doc.
func (r *PassThroughRule) UnmarshalJSON(b []byte) error {
	b = []byte(strings.TrimSpace(string(b)))
	if len(b) == 0 {
		return nil
	}
	switch b[0] {
	case '{': // object form — decode into an alias to avoid recursion
		type alias PassThroughRule
		var a alias
		if err := json.Unmarshal(b, &a); err != nil {
			return err
		}
		*r = PassThroughRule(a)
		return nil
	case '"': // string scalar: a numeric port
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		p, err := strconv.ParseUint(strings.TrimSpace(s), 10, 32)
		if err != nil {
			return err
		}
		*r = PassThroughRule{Port: uint32(p)}
		return nil
	default: // number scalar: a bare port
		var n uint32
		if err := json.Unmarshal(b, &n); err != nil {
			return err
		}
		*r = PassThroughRule{Port: n}
		return nil
	}
}

// NormalizeMode returns the rule's mode. An EMPTY mode defaults to
// DefaultPassThroughMode (recordOne) — that is the documented default for a rule
// that omits it. An UNKNOWN/typo'd mode (e.g. "OFF", "Skip", "of") fails CLOSED
// to PassThroughOff — i.e. NOT passthrough, record normally — rather than being
// coerced to a passthrough mode, so a mistyped config never silently drops or
// fakes traffic. Config load should validate and warn on unknown modes; this is
// the hot-path safety net.
func (r PassThroughRule) NormalizeMode() PassThroughMode {
	switch r.Mode {
	case PassThroughSkip, PassThroughRecordOne, PassThroughOff:
		return r.Mode
	case "":
		return DefaultPassThroughMode
	default:
		return PassThroughOff // fail closed: unknown mode ⇒ no passthrough
	}
}

// pathMatches reports whether reqPath satisfies the rule's Path. Empty Path ⇒
// true. PathPrefix ⇒ raw prefix (OTLP/gRPC service path). Otherwise segment
// boundary only, so "/ingest" matches "/ingest" and "/ingest/x" but NOT
// "/ingestData".
func pathMatches(r PassThroughRule, reqPath string) bool {
	if r.Path == "" {
		return true
	}
	if r.PathPrefix {
		return strings.HasPrefix(reqPath, r.Path)
	}
	return reqPath == r.Path || strings.HasPrefix(reqPath, r.Path+"/")
}

// passThroughScore returns a specificity score for a rule against an egress call,
// or (0,false) when it does not match. A rule matches only when EVERY field it
// sets matches (host, port, path, method). Score is additive so Path adds
// specificity: host=2, port=1, path=1 (host+port=3, host+path=3, host=2, …).
func passThroughScore(r PassThroughRule, host string, port uint32, method, reqPath string) (int, bool) {
	if r.Host == "" && r.Port == 0 && r.Path == "" {
		return 0, false // empty rule matches nothing
	}
	// Empty method (caller doesn't know it yet, e.g. the pre-parse kernel port
	// gate) intentionally skips the method filter. Safe because that one caller
	// also passes an empty path, so no path/host built-in can match there anyway;
	// don't rely on this escape for path/host matching.
	if r.Method != "" && method != "" && !strings.EqualFold(r.Method, method) {
		return 0, false
	}
	if !pathMatches(r, reqPath) {
		return 0, false
	}
	score := 0
	if r.Host != "" {
		if !matchHost(r.Host, host) {
			return 0, false
		}
		score += 2
	}
	if r.Port != 0 {
		if r.Port != port {
			return 0, false
		}
		score++
	}
	if r.Path != "" {
		score++
	}
	return score, true
}

// MatchPassThrough returns the best-matching rule within a SINGLE tier (the given
// slice) and true, or a zero rule and false when none match. Most specific wins;
// ties keep the first in slice order. The returned rule's Mode is normalized.
// This does not do user-vs-builtin tiering — use ResolvePassThrough for that.
func MatchPassThrough(rules []PassThroughRule, host string, port uint32, method, reqPath string) (PassThroughRule, bool) {
	return matchPassThrough(rules, host, port, method, reqPath, nil)
}

func matchPassThrough(rules []PassThroughRule, host string, port uint32, method, reqPath string, skip func(PassThroughRule) bool) (PassThroughRule, bool) {
	host = normalizeHost(host)
	best := PassThroughRule{}
	bestScore := 0
	for _, r := range rules {
		if skip != nil && skip(r) {
			continue
		}
		score, ok := passThroughScore(r, host, port, method, reqPath)
		if ok && score > bestScore {
			bestScore = score
			best = r
		}
	}
	if bestScore == 0 {
		return PassThroughRule{}, false
	}
	best.Mode = best.NormalizeMode()
	return best, true
}

// ResolvePassThrough is THE single entry point for the egress passthrough
// decision when request headers are unavailable. It is two-tier: any matching
// USER rule (userPorts+userHosts) wins over every built-in default, and
// specificity only orders WITHIN a tier — so a user rule for a target can never
// be silently outranked by a more-specific built-in. It returns (rule,
// passthrough): passthrough is false when nothing matched OR the winning rule
// is mode:"off" (record the endpoint normally), and true with rule.Mode ∈
// {skip, recordOne} otherwise. Callers must branch on the bool, not re-derive
// "does matched mean passthrough" themselves. Built-ins whose fingerprint is
// marked alwaysRequire (such as elastic-apm-v2-events) still require their port
// or header fingerprint here; pass headers via ResolvePassThroughWithHeader
// when available.
func ResolvePassThrough(userPorts, userHosts []PassThroughRule, host string, port uint32, method, reqPath string) (PassThroughRule, bool) {
	return ResolvePassThroughWithHeader(userPorts, userHosts, host, port, method, reqPath, nil)
}

// ResolvePassThroughWithHeader is ResolvePassThrough with the outgoing request
// headers, so built-in path rows marked alwaysRequire in telemetryFingerprints
// (such as elastic-apm-v2-events) enforce the same tight port-or-header
// fingerprint in default mode as under KEPLOY_PROVEN=1.
func ResolvePassThroughWithHeader(userPorts, userHosts []PassThroughRule, host string, port uint32, method, reqPath string, header map[string][]string) (PassThroughRule, bool) {
	return resolvePassThrough(userPorts, userHosts, BuiltinTelemetryDefaults(), host, port, method, reqPath, func(r PassThroughRule) bool {
		fp, ok := telemetryFingerprints[r.ID]
		return ok && fp.alwaysRequire && !fp.matches(port, header)
	})
}

// ResolveProven is the egress passthrough decision under the proven switch
// (design v14 §4, U19): as ResolvePassThrough, but a built-in path row
// answers a call without a recording only when the call carries its
// protocol's fingerprint, so any other call on such a path is an ordinary
// dependency. The user's rules are read as they are: keploy mock's CLI
// clears them under the switch (mock.real replaces them, U18), and keploy
// record and keploy test keep theirs until they read mock.real.
func ResolveProven(userPorts, userHosts []PassThroughRule, host string, port uint32, method, reqPath string, header map[string][]string) (PassThroughRule, bool) {
	return resolvePassThrough(userPorts, userHosts, BuiltinTelemetryDefaults(), host, port, method, reqPath, func(r PassThroughRule) bool {
		fp, ok := telemetryFingerprints[r.ID]
		return ok && !fp.matches(port, header)
	})
}

// ResolvePassThroughEgress is the shared egress passthrough decision for live
// HTTP proxy calls and loaded HTTP mock assertion checks. Under the proven
// switch it delegates to ResolveProven; with the switch off it delegates to
// ResolvePassThroughWithHeader.
func ResolvePassThroughEgress(userPorts, userHosts []PassThroughRule, host string, port uint32, method, reqPath string, header map[string][]string) (PassThroughRule, bool) {
	if provenswitch.On() {
		return ResolveProven(userPorts, userHosts, host, port, method, reqPath, header)
	}
	return ResolvePassThroughWithHeader(userPorts, userHosts, host, port, method, reqPath, header)
}

// resolvePassThrough is ResolvePassThrough over the built-in rows given.
func resolvePassThrough(userPorts, userHosts, builtins []PassThroughRule, host string, port uint32, method, reqPath string, skipBuiltin func(PassThroughRule) bool) (PassThroughRule, bool) {
	// An {id, mode:"off"} override disables the built-in with that ID by identity
	// (robust to un-mirrored fields like PathPrefix). Collect those first; the
	// markers themselves are not matchable rules.
	var disabled map[string]bool
	var user []PassThroughRule
	if total := len(userPorts) + len(userHosts); total > 0 {
		user = make([]PassThroughRule, 0, total)
		for _, r := range userPorts {
			if r.ID != "" && r.Host == "" && r.Port == 0 && r.Path == "" && r.NormalizeMode() == PassThroughOff {
				if disabled == nil {
					disabled = make(map[string]bool)
				}
				disabled[r.ID] = true
				continue
			}
			user = append(user, r)
		}
		for _, r := range userHosts {
			if r.ID != "" && r.Host == "" && r.Port == 0 && r.Path == "" && r.NormalizeMode() == PassThroughOff {
				if disabled == nil {
					disabled = make(map[string]bool)
				}
				disabled[r.ID] = true
				continue
			}
			user = append(user, r)
		}
	}

	// Tier 1: user rules compete by specificity. Tier 2 (built-ins, minus any
	// disabled-by-ID or fingerprint-filtered rows) is consulted only when no
	// user rule matched — so a user rule always wins.
	rule, ok := matchPassThrough(user, host, port, method, reqPath, nil)
	if !ok {
		rule, ok = matchPassThrough(builtins, host, port, method, reqPath, func(r PassThroughRule) bool {
			return disabled[r.ID] || (skipBuiltin != nil && skipBuiltin(r))
		})
	}
	if !ok || rule.NormalizeMode() == PassThroughOff {
		return PassThroughRule{}, false
	}
	rule.Mode = rule.NormalizeMode()
	return rule, true
}

// normalizeHost lowercases the host and strips a trailing :port (IPv6 literals
// in brackets are left intact). Authorities like "api.datadoghq.com:443" match
// a "api.datadoghq.com" rule.
func normalizeHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	if h == "" {
		return h
	}
	// net.SplitHostPort handles every authority shape correctly: "host:443",
	// "[::1]:4317", and errors (no port) for bare "host" or bare "::1". On the
	// no-port error, strip surrounding brackets if any and return the rest — so
	// "[::1]"→"::1", "::1"→"::1", "host"→"host".
	if host, _, err := net.SplitHostPort(h); err == nil {
		return host
	}
	return strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
}

// matchHost reports whether host matches pattern. Patterns support glob "*"
// (e.g. "*.datadoghq.com"); comparison is case-insensitive. Hostnames contain
// no "/", so path.Match's "*" spans dots as intended.
func matchHost(pattern, host string) bool {
	pattern = strings.ToLower(strings.TrimSpace(pattern))
	host = normalizeHost(host)
	if pattern == "" || host == "" {
		return false
	}
	if pattern == host {
		return true
	}
	// A "*.example.com" pattern should also cover the apex "example.com"
	// (path.Match requires at least one char for "*", so it misses the apex).
	if strings.HasPrefix(pattern, "*.") && host == pattern[2:] {
		return true
	}
	if strings.ContainsAny(pattern, "*?[") {
		if ok, err := path.Match(pattern, host); err == nil && ok {
			return true
		}
	}
	return false
}

// BuiltinTelemetryDefaults returns the built-in telemetry / observability
// passthrough rules (derived from TelemetryDefaults), matched deterministically
// by request path (HTTP OTLP, Pyroscope, Datadog, Prometheus, Elastic APM,
// OTLP/gRPC) or host (New Relic and SaaS backends). Merged UNDER user rules so
// a user rule for the same target wins (see ResolvePassThrough); users disable
// a default with {id, mode:"off"} or a matching mode:"off" rule.
func BuiltinTelemetryDefaults() []PassThroughRule {
	return builtinTelemetryDefaultsCache
}

// builtinTelemetryDefaultsCache is the built-in rule slice materialised ONCE at
// init, not rebuilt per request. ResolvePassThrough runs on every egress call
// (matched or not), so rebuilding the default rule slice each time was pure
// per-request garbage. Read-only; callers must not mutate it.
var builtinTelemetryDefaultsCache = func() []PassThroughRule {
	defs := TelemetryDefaults()
	rules := make([]PassThroughRule, len(defs))
	for i, d := range defs {
		rules[i] = d.Rule
	}
	return rules
}()

// TelemetryDefaultsVersion identifies the built-in telemetry defaults SET. Bump
// it whenever TelemetryDefaults() changes (a rule added/removed/retargeted or a
// mode/queryKeys change). It is served to clients (the UI) alongside the rules so
// a UI can prove it is showing the set the running agent actually applies, rather
// than a drifting hardcoded copy. It is NOT the mock-format version (see
// models.GetVersion) and does not affect on-disk compatibility.
const TelemetryDefaultsVersion = 4

// TelemetryDefault is a built-in passthrough rule plus display metadata, so a UI
// can present each default with a human-readable provider/label and let the user
// turn it off (mode:"off") or override its mode. It is the single source of truth
// for the defaults; BuiltinTelemetryDefaults() is derived from it.
type TelemetryDefault struct {
	Provider string          `json:"provider"`
	Label    string          `json:"label"`
	Rule     PassThroughRule `json:"rule"`
}

// TelemetryDefaults returns the built-in "skip"/"recordOne" rules for well-known
// telemetry / observability endpoints, with display metadata. Matched
// deterministically by request path (HTTP OTLP, Pyroscope, Datadog, Prometheus,
// Elastic APM, OTLP/gRPC) or host (New Relic and SaaS backends). Merged UNDER
// user rules so a user rule for the same target wins (see ResolvePassThrough);
// a user rule with mode:"off" (or {id, mode:"off"}) disables the default
// entirely (records the endpoint normally).
func TelemetryDefaults() []TelemetryDefault {
	// Every path-based built-in is POST-only and matches on segment boundaries
	// (Method:"POST", PathPrefix left false) so a GET or a same-prefixed app route
	// (e.g. /ingestData, /v1/tracesearch) is never swallowed.
	// Each built-in carries a stable ID: a UI disables one by echoing the ID back
	// as {id, mode:"off"}, so the disable targets the rule by identity and never
	// misses because a field wasn't mirrored downstream. IDs must stay stable.
	return []TelemetryDefault{
		// OTLP/HTTP exporters (protobuf/json).
		{"OpenTelemetry", "OTLP/HTTP traces", PassThroughRule{ID: "otlp-http-traces", Path: "/v1/traces", Method: "POST", Mode: PassThroughSkip}},
		{"OpenTelemetry", "OTLP/HTTP metrics", PassThroughRule{ID: "otlp-http-metrics", Path: "/v1/metrics", Method: "POST", Mode: PassThroughSkip}},
		{"OpenTelemetry", "OTLP/HTTP logs", PassThroughRule{ID: "otlp-http-logs", Path: "/v1/logs", Method: "POST", Mode: PassThroughSkip}},
		// Pyroscope continuous-profiler ingest.
		{"Pyroscope", "profiler ingest", PassThroughRule{ID: "pyroscope-ingest", Path: "/ingest", Method: "POST", Mode: PassThroughSkip}},
		// Datadog trace-agent intake.
		{"Datadog", "trace agent v0.4", PassThroughRule{ID: "datadog-v04-traces", Path: "/v0.4/traces", Method: "POST", Mode: PassThroughSkip}},
		{"Datadog", "trace agent v0.7", PassThroughRule{ID: "datadog-v07-traces", Path: "/v0.7/traces", Method: "POST", Mode: PassThroughSkip}},
		// Prometheus remote_write: stateless POST, empty 2xx/204 body → skip is
		// safe (the sender ignores the body). Pull-scrape /metrics is ingress and
		// intentionally not here.
		{"Prometheus", "remote_write", PassThroughRule{ID: "prometheus-remote-write", Path: "/api/v1/write", Method: "POST", Mode: PassThroughSkip}},
		// Elastic APM intake v2: agents stream NDJSON events (transactions, spans,
		// metricsets, errors) to POST /intake/v2/events; stateless 2xx empty body
		// → skip is safe.
		{"Elastic APM", "APM intake v2", PassThroughRule{ID: "elastic-apm-v2-events", Path: "/intake/v2/events", Method: "POST", Mode: PassThroughSkip}},
		// OTLP/gRPC exporters — the gRPC :path is the OTLP collector service, so
		// this one is a genuine PREFIX (PathPrefix:true) over the h2 POST :path.
		{"OpenTelemetry", "OTLP/gRPC", PassThroughRule{ID: "otlp-grpc", Path: "/opentelemetry.proto.collector.", Method: "POST", PathPrefix: true, Mode: PassThroughSkip}},
		// New Relic RPM: every RPC is POSTed to ONE path, distinguished only by
		// ?method= (preconnect, connect, metric_data, …). It needs recordOne (not
		// skip) because the agent parses the response — connect must return an
		// agent_run_id — and QueryKeys:[method] keeps each operation a distinct
		// mock while ignoring the per-session run_id, so recordOne still collapses
		// repeat calls of the same method. This is the one built-in that is not
		// skip, because a synthetic empty 200 would fail the agent's handshake.
		{"New Relic", "RPM collector", PassThroughRule{ID: "newrelic-rpm", Host: "*.newrelic.com", Path: "/agent_listener/invoke_raw_method", Method: "POST",
			Mode: PassThroughRecordOne, QueryKeys: []string{"method"}}},
		// Well-known SaaS telemetry hosts (glob).
		{"Datadog", "SaaS intake", PassThroughRule{ID: "datadog-saas", Host: "*.datadoghq.com", Mode: PassThroughSkip}},
		{"Sentry", "SaaS intake", PassThroughRule{ID: "sentry-saas", Host: "*.sentry.io", Mode: PassThroughSkip}},
		{"Azure App Insights", "SaaS intake", PassThroughRule{ID: "azure-appinsights", Host: "dc.services.visualstudio.com", Mode: PassThroughSkip}},
	}
}

// MergePassThroughDefaults returns userPorts+userHosts followed by the built-in
// telemetry defaults as one slice (user rules first). It is retained for callers
// that want the full merged list (e.g. listing/inspection). The DECISION path
// must use ResolvePassThrough instead, which enforces user-beats-builtin tiering
// that a single flat MatchPassThrough over this slice does NOT (a more-specific
// built-in could otherwise outrank a user rule).
func MergePassThroughDefaults(userPorts, userHosts []PassThroughRule) []PassThroughRule {
	out := make([]PassThroughRule, 0, len(userPorts)+len(userHosts)+10)
	out = append(out, userPorts...)
	out = append(out, userHosts...)
	out = append(out, BuiltinTelemetryDefaults()...)
	return out
}

// telemetryFingerprint is a built-in path row's protocol fingerprint (design
// v14 §4): the default port of the protocol, or a header only its clients
// send (with a value prefix, or any value when value is ""). A path alone is
// an app's route as often as a collector's. When alwaysRequire is true, the
// fingerprint is enforced in default mode as well as under KEPLOY_PROVEN=1.
type telemetryFingerprint struct {
	port          uint32
	header, value string
	alwaysRequire bool
}

// telemetryFingerprints are the fingerprints of the built-in path rows. A row
// not listed (a host row, the OTLP/gRPC service prefix, New Relic's host and
// path) is a fingerprint already.
var telemetryFingerprints = map[string]telemetryFingerprint{
	"otlp-http-traces":        {port: 4318, header: "Content-Type", value: "application/x-protobuf"},
	"otlp-http-metrics":       {port: 4318, header: "Content-Type", value: "application/x-protobuf"},
	"otlp-http-logs":          {port: 4318, header: "Content-Type", value: "application/x-protobuf"},
	"pyroscope-ingest":        {port: 4040},
	"datadog-v04-traces":      {port: 8126, header: "Datadog-Meta-Lang"},
	"datadog-v07-traces":      {port: 8126, header: "Datadog-Meta-Lang"},
	"prometheus-remote-write": {header: "X-Prometheus-Remote-Write-Version"},
	"elastic-apm-v2-events":   {port: 8200, header: "Content-Type", value: "application/x-ndjson", alwaysRequire: true},
}

// matches reports whether a call to port, with header, carries the
// fingerprint.
func (f telemetryFingerprint) matches(port uint32, header map[string][]string) bool {
	if f.port != 0 && port == f.port {
		return true
	}
	if f.header == "" {
		return false
	}
	for k, vs := range header {
		if !strings.EqualFold(k, f.header) {
			continue
		}
		for _, v := range vs {
			if f.value == "" || strings.HasPrefix(strings.ToLower(strings.TrimSpace(v)), f.value) {
				return true
			}
		}
	}
	return false
}

// httpPassThroughMeta holds the minimal request fields of a recorded HTTP mock
// needed to evaluate ResolvePassThroughEgress after LeavePayloadOnDisk has
// dropped Spec.HTTPReq from memory.
type httpPassThroughMeta struct {
	host   string
	port   uint32
	method string
	path   string
	header map[string][]string
}

// matchesAnyFingerprintHeader reports whether (k, v) satisfies any built-in
// telemetryFingerprint header rule. User passthrough rules never inspect
// headers, so non-matching headers (such as ordinary Content-Type:
// application/json or application/x-amz-json-1.0) need not be cloned or
// retained on disk-backed HTTP mocks.
func matchesAnyFingerprintHeader(k, v string) bool {
	for _, fp := range telemetryFingerprints {
		if fp.header == "" || !strings.EqualFold(k, fp.header) {
			continue
		}
		if fp.value == "" || strings.HasPrefix(strings.ToLower(strings.TrimSpace(v)), fp.value) {
			return true
		}
	}
	return false
}

// extractHTTPPassThroughFields parses the minimal request metadata needed by
// ResolvePassThroughEgress without allocating an httpPassThroughMeta struct
// and without cloning headers that cannot match any telemetry fingerprint.
func extractHTTPPassThroughFields(m *Mock) (host string, port uint32, method, reqPath string, hdr map[string][]string, ok bool) {
	if m == nil || m.Kind != HTTP || m.Spec.HTTPReq == nil {
		return "", 0, "", "", nil, false
	}
	req := m.Spec.HTTPReq
	u, err := url.Parse(req.URL)
	if err != nil {
		if before, _, cut := strings.Cut(req.URL, "?"); cut {
			u, err = url.Parse(before)
		}
		if err != nil {
			return "", 0, "", "", nil, false
		}
	}
	var hostHeader string
	for k, v := range req.Header {
		if strings.EqualFold(k, "Host") {
			hostHeader = v
		}
		if matchesAnyFingerprintHeader(k, v) {
			if hdr == nil {
				hdr = make(map[string][]string, 2)
			}
			ck := strings.Clone(k)
			hdr[ck] = append(hdr[ck], strings.Clone(v))
		}
	}
	host = hostHeader
	if host == "" {
		host = u.Host
	}
	if ps := u.Port(); ps != "" {
		if n, perr := strconv.ParseUint(ps, 10, 32); perr == nil {
			port = uint32(n)
		}
	}
	if port == 0 && host != "" {
		if _, ps, herr := net.SplitHostPort(host); herr == nil {
			if n, perr := strconv.ParseUint(ps, 10, 32); perr == nil {
				port = uint32(n)
			}
		}
	}
	if port == 0 {
		switch {
		case strings.EqualFold(u.Scheme, "https"):
			port = 443
		case strings.EqualFold(u.Scheme, "http"):
			port = 80
		}
	}
	return host, port, string(req.Method), u.Path, hdr, true
}

func (m *Mock) httpPassThroughParts() (host string, port uint32, method, reqPath string, hdr map[string][]string, ok bool) {
	if m == nil || m.Kind != HTTP {
		return "", 0, "", "", nil, false
	}
	if m.PayloadOnDisk() {
		d := m.onDisk
		if pt := d.httpPassThrough; pt != nil {
			return pt.host, pt.port, pt.method, pt.path, pt.header, true
		}
		if d.hasHTTPPassThrough && d.httpCall != nil {
			return d.httpCall.host, d.httpPassThroughPort, d.httpCall.method, d.httpCall.path, d.httpPassThroughHdr, true
		}
		return "", 0, "", "", nil, false
	}
	return extractHTTPPassThroughFields(m)
}

// AnsweredByPassThrough reports whether m is a recorded HTTP mock whose
// request ResolvePassThroughEgress now answers via a passthrough rule under
// userPorts and userHosts. During replay, decodeHTTP short-circuits matching
// egress without consuming the recorded mock, so per-test and worker-scope
// unconsumed-mock assertions exclude it on both sides while respecting any
// user {id, mode:"off"} override.
func (m *Mock) AnsweredByPassThrough(userPorts, userHosts []PassThroughRule) bool {
	host, port, method, reqPath, hdr, ok := m.httpPassThroughParts()
	if !ok {
		return false
	}
	_, matched := ResolvePassThroughEgress(userPorts, userHosts, host, port, method, reqPath, hdr)
	return matched
}
