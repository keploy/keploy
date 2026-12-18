package models

import (
	"reflect"
	"testing"
)

// MockMatchingNoise keeps exactly the buckets the agent's mock matchers read
// (header, body, requestbody, url), each as the user wrote it, adds none
// the noise does not have, and drops a bucket no matcher reads.
func TestMockMatchingNoiseKeepsOnlyTheBucketsTheMatchersRead(t *testing.T) {
	for _, tc := range []struct {
		name  string
		noise GlobalNoise
		want  GlobalNoise
	}{
		{
			name: "every bucket a matcher reads",
			noise: GlobalNoise{
				"header":        {"x-request-id": {}},
				"requestheader": {"x-apm-span": {}, "x-vendor@api.internal:8080": {}},
				"body":          {"eventTs": {}},
				"requestbody":   {"nonce": {`\d+`}},
				"url":           {"/orders/": {`[0-9]+`}},
				"status":        {"code": {}},
			},
			want: GlobalNoise{
				"header":        {"x-request-id": {}},
				"requestheader": {"x-apm-span": {}, "x-vendor@api.internal:8080": {}},
				"body":          {"eventTs": {}},
				"requestbody":   {"nonce": {`\d+`}},
				"url":           {"/orders/": {`[0-9]+`}},
			},
		},
		{
			name:  "only the buckets the noise has",
			noise: GlobalNoise{"url": {"/orders/": {`[0-9]+`}}},
			want:  GlobalNoise{"url": {"/orders/": {`[0-9]+`}}},
		},
		{
			name:  "no noise",
			noise: nil,
			want:  GlobalNoise{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := MockMatchingNoise(tc.noise)
			if got == nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("MockMatchingNoise(%v) = %#v, want %#v", tc.noise, got, tc.want)
			}
		})
	}
}

func TestParseRequestHeaderNoiseAppWideAndHostScoped(t *testing.T) {
	t.Cleanup(func() { RegisterAbsentHeaderNamePolicy(nil) })

	// Fail-closed when no policy is registered: every entry is refused.
	RegisterAbsentHeaderNamePolicy(nil)
	unregistered := ParseRequestHeaderNoise(map[string]map[string][]string{
		"requestheader": {
			"X-Apm-Span":                        {},
			"X-Scoped-Port@Api-A.Internal:8080": {},
		},
	})
	if !unregistered.Empty() {
		t.Fatalf("ParseRequestHeaderNoise with nil policy = %+v, want empty", unregistered)
	}

	RegisterAbsentHeaderNamePolicy(func(name string, _ []string) bool {
		return name != "x-access-key"
	})
	parsed := ParseRequestHeaderNoise(map[string]map[string][]string{
		"header": {"x-header-only": {}},
		"requestheader": {
			"X-Apm-Span":                        {},
			"X-Scoped-Port@Api-A.Internal:8080": {},
			"X-Scoped-Host@Api-B.Internal":      {},
			"X-Access-Key":                      {},
			"X-Access-Key@Api-A.Internal:8080":  {},
			"bad header name":                   {},
			"bad@":                              {},
			"@api.internal":                     {},
		},
	})
	if parsed.Empty() {
		t.Fatal("parsed requestheader noise unexpectedly empty")
	}
	// Never picks up entries from the "header" bucket.
	if parsed.Excuses("x-header-only", "api-a.internal:8080") {
		t.Fatal("requestheader noise must never read the header bucket")
	}
	// Policy-refused names (including X-Access-Key) are refused app-wide and host-scoped.
	if parsed.Excuses("x-access-key", "api-a.internal:8080") || parsed.Excuses("x-access-key", "") {
		t.Fatal("policy-refused X-Access-Key must never be excused")
	}
	// App-wide entry excuses on any host (including empty).
	if !parsed.Excuses("x-apm-span", "any.host:443") || !parsed.Excuses("X-APM-SPAN", "") {
		t.Fatal("app-wide entry should excuse on any host case-insensitively")
	}
	// Port-scoped entry excuses ONLY on that exact host:port.
	if !parsed.Excuses("x-scoped-port", "api-a.internal:8080") {
		t.Fatal("port-scoped entry should excuse on matching host:port")
	}
	if parsed.Excuses("x-scoped-port", "api-a.internal:9090") || parsed.Excuses("x-scoped-port", "api-a.internal") || parsed.Excuses("x-scoped-port", "api-b.internal:8080") {
		t.Fatal("port-scoped entry must not excuse on another port or host")
	}
	// Host-only entry excuses on host with or without port, never another host.
	if !parsed.Excuses("x-scoped-host", "api-b.internal") || !parsed.Excuses("x-scoped-host", "api-b.internal:443") {
		t.Fatal("host-only entry should excuse on matching host with or without port")
	}
	if parsed.Excuses("x-scoped-host", "api-a.internal:443") {
		t.Fatal("host-only entry must not excuse on another host")
	}
	// Malformed entries ignored fail-closed.
	if parsed.Excuses("bad header name", "") || parsed.Excuses("bad", "") {
		t.Fatal("malformed requestheader entries must be ignored")
	}
}

func TestParseRequestHeaderNoiseDelegatesToPolicyWithEntryValues(t *testing.T) {
	t.Cleanup(func() { RegisterAbsentHeaderNamePolicy(nil) })

	// A policy can inspect entry values (e.g. a caller-defined confirmation
	// marker) while refusing disallowed names regardless of values; pseudo-headers
	// stay refused fail-closed before reaching the policy.
	RegisterAbsentHeaderNamePolicy(func(name string, vals []string) bool {
		if name == "x-access-key" || name == "authorization" {
			return false
		}
		if name == "user-agent" || name == "grpc-trace-bin" {
			for _, v := range vals {
				if v == "allow" {
					return true
				}
			}
			return false
		}
		return name == "x-vendor-span"
	})

	parsed := ParseRequestHeaderNoise(map[string]map[string][]string{
		"requestheader": {
			"x-vendor-span":                 {},
			"user-agent":                    {"allow"},
			"grpc-trace-bin@grpc.local:443": {"allow"},
			"content-type":                  {"allow"},
			":authority":                    {"allow"},
			"authorization":                 {"allow"},
			"X-Access-Key":                  {"allow"},
			"X-Access-Key@api.local:8080":   {"allow"},
		},
	})
	if !parsed.Excuses("x-vendor-span", "any.host") || !parsed.Excuses("user-agent", "any.host") {
		t.Fatal("policy-approved app-wide entries should be excused")
	}
	if !parsed.Excuses("grpc-trace-bin", "grpc.local:443") {
		t.Fatal("policy-approved host-scoped entry should be excused on matching host")
	}
	if parsed.Excuses("grpc-trace-bin", "other.local:443") {
		t.Fatal("host-scoped entry must not excuse other hosts")
	}
	for _, denied := range []string{":authority", "authorization", "x-access-key", "content-type"} {
		if parsed.Excuses(denied, "api.local:8080") || parsed.Excuses(denied, "grpc.local:443") {
			t.Errorf("disallowed header %q was excused", denied)
		}
	}
}
