package http

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestQueryParamsMatch_AutoDynamicTypeAware pins the type-aware tightening of the
// zero-config dynamic-query fallback: a differing value is relaxed only when both
// sides share the SAME dynamic type-class. Same-class drift still matches (the
// zero-config behavior kept), but a type change (uuid -> number, number -> hash,
// ...) no longer collapses distinct queries onto one mock. The cross-type cases
// below return true on the old "both look dynamic (any shape)" code, so this test
// is non-vacuous.
func TestQueryParamsMatch_AutoDynamicTypeAware(t *testing.T) {
	h := newHTTP()
	const uuid = "3f2504e0-4f89-11d3-9a0c-0305e82c3301"
	const uuid2 = "6ba7b810-9dad-11d1-80b4-00c04fd430c8"

	cases := []struct {
		name string
		mock map[string]string
		live url.Values
		want bool
	}{
		// Under exact serving, unconfigured query drift never auto-matches
		// (even same type-class); explicit urlNoise or learned noise is required.
		{"uuid -> uuid", map[string]string{"id": uuid}, url.Values{"id": {uuid2}}, false},
		{"long digits -> long digits", map[string]string{"ts": "1712345678901"},
			url.Values{"ts": {"1712345680000"}}, false},
		{"hex -> hex", map[string]string{"h": "9f86d081884c7d65"},
			url.Values{"h": {"a1b2c3d4e5f60718"}}, false},

		// cross type-class must NOT match (different value space = different resource)
		{"uuid -> long digits", map[string]string{"id": uuid},
			url.Values{"id": {"1712345678901"}}, false},
		{"long digits -> uuid", map[string]string{"id": "1712345678901"},
			url.Values{"id": {uuid}}, false},
		{"long digits -> hex", map[string]string{"id": "1712345678901"},
			url.Values{"id": {"9f86d081884c7d65"}}, false},
		{"hex -> token", map[string]string{"id": "9f86d081884c7d65"},
			url.Values{"id": {"amit1781794443438"}}, false},
		{"uuid -> hex", map[string]string{"id": uuid},
			url.Values{"id": {"9f86d081884c7d65"}}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, h.QueryParamsMatch(tc.mock, tc.live, nil, true))
		})
	}
}
