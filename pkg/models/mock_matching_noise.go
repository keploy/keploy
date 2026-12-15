package models

import (
	"net"
	"strings"
)

// mockMatchingBuckets are the buckets of keploy.yml's test.globalNoise that
// the agent's mock matchers read from OutgoingOptions.NoiseConfig:
//   - "header":        HTTP request-header matching.
//   - "requestheader": outgoing-only absent request-header names ("name"
//     app-wide or "name@host[:port]" destination-scoped). Means "may be
//     absent" only; never merged into "header", never read by response
//     comparison, and never skips value comparison when present.
//   - "body":          outgoing-payload matchers (e.g. the Pulsar SEND matcher
//     in the integrations repo) strip these field names.
//   - "requestbody":   HTTP request-body matching, kept apart from "body" so
//     response-assertion noise cannot soften request matching
//     (http/decode.go).
//   - "url":           HTTP URL-path and query-value noise: regexes that mask
//     the part of a path or query value that changes per run
//     (NewRequestNoise in http/decode.go, MatchURLPath and QueryParamsMatch).
var mockMatchingBuckets = []string{"header", "requestheader", "body", "requestbody", "url"}

// MockMatchingNoise returns the buckets of noise that the agent's mock
// matchers read (mockMatchingBuckets), for OutgoingOptions.NoiseConfig. Every
// path that starts mock serving (keploy test, keploy mock replay and the
// runner) builds its NoiseConfig here, so a bucket a matcher reads reaches
// it on each of them. The result is never nil, and holds only the buckets
// that noise has.
func MockMatchingNoise(noise GlobalNoise) GlobalNoise {
	out := GlobalNoise{}
	for _, bucket := range mockMatchingBuckets {
		if fields, ok := noise[bucket]; ok {
			out[bucket] = fields
		}
	}
	return out
}

// RequestHeaderAbsentNoise holds the parsed "requestheader" bucket: exact
// lowercased header names allowed to be absent on outgoing requests, either
// app-wide ("name") or destination-scoped ("name@host[:port]" or gRPC
// ":authority"). It never affects response comparison or present-header value
// comparison.
type RequestHeaderAbsentNoise struct {
	AppWide map[string]struct{}
	ByHost  map[string]map[string]struct{}
}

// ParseRequestHeaderNoise parses the "requestheader" bucket of noiseConfig
// into exact lowercased app-wide and host-scoped absent-name sets. Malformed
// header names are ignored fail-closed, and every entry must be approved by
// the registered AbsentHeaderNamePolicy (AllowsAbsentHeaderName); when no
// policy is registered, every entry is refused fail-closed.
func ParseRequestHeaderNoise(noiseConfig map[string]map[string][]string) RequestHeaderAbsentNoise {
	if noiseConfig == nil {
		return RequestHeaderAbsentNoise{}
	}
	raw, ok := noiseConfig["requestheader"]
	if !ok || len(raw) == 0 {
		return RequestHeaderAbsentNoise{}
	}
	var out RequestHeaderAbsentNoise
	for entry, vals := range raw {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}
		if namePart, hostPart, hasHost := strings.Cut(trimmed, "@"); hasHost {
			name := strings.ToLower(strings.TrimSpace(namePart))
			host := strings.ToLower(strings.TrimSpace(hostPart))
			if name == "" || host == "" || !IsValidAbsentHeaderName(name) {
				continue
			}
			if !AllowsAbsentHeaderName(name, vals) {
				continue
			}
			if out.ByHost == nil {
				out.ByHost = make(map[string]map[string]struct{})
			}
			if out.ByHost[host] == nil {
				out.ByHost[host] = make(map[string]struct{})
			}
			out.ByHost[host][name] = struct{}{}
			continue
		}
		name := strings.ToLower(trimmed)
		if !IsValidAbsentHeaderName(name) || !AllowsAbsentHeaderName(name, vals) {
			continue
		}
		if out.AppWide == nil {
			out.AppWide = make(map[string]struct{})
		}
		out.AppWide[name] = struct{}{}
	}
	return out
}

// Empty reports whether n carries no app-wide or host-scoped absent header
// names.
func (n RequestHeaderAbsentNoise) Empty() bool {
	return len(n.AppWide) == 0 && len(n.ByHost) == 0
}

// Excuses reports whether header name is allowed to be absent for destination
// host (host[:port] or gRPC :authority). A host-scoped entry with a port
// matches only that exact host:port; a host-scoped entry without a port matches
// that host with or without a port.
func (n RequestHeaderAbsentNoise) Excuses(name, host string) bool {
	if n.Empty() {
		return false
	}
	lk := strings.ToLower(strings.TrimSpace(name))
	if lk == "" {
		return false
	}
	if _, ok := n.AppWide[lk]; ok {
		return true
	}
	if len(n.ByHost) == 0 {
		return false
	}
	lh := strings.ToLower(strings.TrimSpace(host))
	if lh == "" {
		return false
	}
	if names, ok := n.ByHost[lh]; ok {
		if _, found := names[lk]; found {
			return true
		}
	}
	if hostname, _, err := net.SplitHostPort(lh); err == nil && hostname != "" {
		if names, ok := n.ByHost[hostname]; ok {
			if _, found := names[lk]; found {
				return true
			}
		}
		if strings.Contains(hostname, ":") {
			if names, ok := n.ByHost["["+hostname+"]"]; ok {
				if _, found := names[lk]; found {
					return true
				}
			}
		}
	}
	return false
}
