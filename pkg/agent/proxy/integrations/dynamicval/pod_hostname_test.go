package dynamicval

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPodHostname_DeploymentBareNameMatchesPodName(t *testing.T) {
	recAt := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	now := recAt.Add(24 * time.Hour)

	// Build a real KnownSet where the service name ("orders", "orders-api")
	// and host:port strings appear in recorded requests and answers, just like
	// a recorded payload {"service":"orders","host":"orders-7c9f6d8b9b-x2k4p"}.
	ks := NewKnownSet()
	ans := NewKnownSet()
	ans.AddAnswerTokensFromText(`{"service":"orders","alt":"orders-api","endpoint":"orders:8080","alt_endpoint":"orders:9090","pod":"orders-7c9f6d8b9b-x2k4p","url":"http://orders:8080/health","alt_url":"http://orders:9090/health"}`)
	for _, s := range []string{
		"orders",
		"orders-api",
		"orders:8080",
		"orders:9090",
		"orders-7c9f6d8b9b-x2k4p",
		"orders-7c9f6d8b9b-x2k4p:8080",
		"http://orders:8080/health",
		"http://orders:9090/health",
	} {
		ans.AddAnswerScalar(s)
	}
	ks.MergeMockOriginAtStream(nil, ans, recAt.Add(-2*time.Second).UnixNano(), recAt.Add(-time.Second).UnixNano(), false)
	req := NewKnownSet()
	req.AddRequestTokensFromText(`{"service":"orders","host":"orders-7c9f6d8b9b-x2k4p"}`)
	req.AddRequestScalar("orders")
	req.AddRequestScalar("orders-7c9f6d8b9b-x2k4p")
	ks.MergeMockOriginAtStream(req, nil, recAt.UnixNano(), recAt.Add(5*time.Millisecond).UnixNano(), false)
	ks.Freeze()

	opts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ks.FromOutside,
		IsKnownRecordedValue: ks.InRecordedSet,
		WasAnsweredBefore:    ks.AnsweredBefore,
	}

	// Also verify request-only KnownSet (only service="orders" in recorded request).
	ksReqOnly := NewKnownSet()
	reqOnly := NewKnownSet()
	reqOnly.AddRequestTokensFromText(`{"service":"orders","host":"orders-7c9f6d8b9b-x2k4p"}`)
	reqOnly.AddRequestScalar("orders")
	reqOnly.AddRequestScalar("orders-7c9f6d8b9b-x2k4p")
	ksReqOnly.MergeMockOriginAtStream(reqOnly, nil, recAt.UnixNano(), recAt.Add(5*time.Millisecond).UnixNano(), false)
	ksReqOnly.Freeze()
	reqOnlyOpts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ksReqOnly.FromOutside,
		IsKnownRecordedValue: ksReqOnly.InRecordedSet,
		WasAnsweredBefore:    ksReqOnly.AnsweredBefore,
	}

	t.Run("recorded_pod_to_live_bare_deployment_request_only_known", func(t *testing.T) {
		v, k, reason := MatchFieldValueVerdict("host", "orders-7c9f6d8b9b-x2k4p", "orders", reqOnlyOpts)
		require.Equal(t, VerdictUnclear, v, "got %s (%q)", v, reason)
		require.Equal(t, KindNone, k)
		require.Equal(t, "ephemeral container or pod address", reason)
	})

	matchCases := []struct {
		name  string
		field string
		rec   string
		live  string
	}{
		{"pod_to_bare_deployment", "host", "orders-7c9f6d8b9b-x2k4p", "orders"},
		{"bare_deployment_to_pod", "host", "orders", "orders-7c9f6d8b9b-x2k4p"},
		{"pod_to_bare_deployment_case_insensitive", "host", "orders-7c9f6d8b9b-x2k4p", "Orders"},
		{"multi_hyphen_pod_to_bare", "host", "orders-api-7c9f6d8b9b-x2k4p", "orders-api"},
		{"multi_hyphen_bare_to_pod", "host", "orders-api", "orders-api-7c9f6d8b9b-x2k4p"},
		{"matching_port_pod_to_bare", "peer", "orders-7c9f6d8b9b-x2k4p:8080", "orders:8080"},
		{"matching_port_bare_to_pod", "peer", "orders:8080", "orders-7c9f6d8b9b-x2k4p:8080"},
		{"matching_url_pod_to_bare", "callback_url", "http://orders-7c9f6d8b9b-x2k4p:8080/health", "http://orders:8080/health"},
		{"matching_url_bare_to_pod", "callback_url", "http://orders:8080/health", "http://orders-7c9f6d8b9b-x2k4p:8080/health"},
	}
	for _, tc := range matchCases {
		t.Run(tc.name, func(t *testing.T) {
			v, k, reason := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
			require.Equal(t, VerdictUnclear, v, "%s (%q vs %q) got %s (%q)", tc.name, tc.rec, tc.live, v, reason)
			require.Equal(t, KindNone, k)
			require.Equal(t, "ephemeral container or pod address", reason)
		})
	}

	portMismatchCases := []struct {
		name  string
		field string
		rec   string
		live  string
	}{
		{"mismatched_port_pod_to_bare", "peer", "orders-7c9f6d8b9b-x2k4p:8080", "orders:9090"},
		{"mismatched_port_bare_to_pod", "peer", "orders:9090", "orders-7c9f6d8b9b-x2k4p:8080"},
		{"port_only_on_pod", "peer", "orders-7c9f6d8b9b-x2k4p:8080", "orders"},
		{"port_only_on_bare", "peer", "orders", "orders-7c9f6d8b9b-x2k4p:8080"},
		{"mismatched_url_port", "callback_url", "http://orders-7c9f6d8b9b-x2k4p:8080/health", "http://orders:9090/health"},
	}
	for _, tc := range portMismatchCases {
		t.Run(tc.name, func(t *testing.T) {
			v, _, reason := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
			require.Equal(t, VerdictDifferent, v, "%s (%q vs %q) got %s (%q)", tc.name, tc.rec, tc.live, v, reason)
		})
	}
}

func TestPodHostname_PrefixOfAnotherDeploymentRefused(t *testing.T) {
	recAt := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	now := recAt.Add(24 * time.Hour)

	// Verify parser rejects bare deployment names with hyphenated suffixes and
	// preserves the full deployment prefix for pod names.
	for _, nonPod := range []string{"orders", "orders-api", "orders-worker", "orders-v2", "ORD-7F9B8C-BCDFG"} {
		_, _, _, ok := parseEphemeralContainerHostPort(nonPod, false)
		require.False(t, ok, "non-pod %q must not parse as ephemeral pod", nonPod)
	}
	kind, group, _, ok := parseEphemeralContainerHostPort("orders-api-7c9f6d8b9b-x2k4p", false)
	require.True(t, ok)
	require.Equal(t, ephemeralAddrPodName, kind)
	require.Equal(t, "orders-api|", group)

	ks := NewKnownSet()
	ans := NewKnownSet()
	ans.AddAnswerTokensFromText(`{"services":["orders","orders-api","orders-worker","orders-v2","payments","ORD"],"pods":["orders-7c9f6d8b9b-x2k4p","orders-api-7c9f6d8b9b-x2k4p"],"urls":["http://orders:8080/health","http://orders-api:8080/health"]}`)
	for _, s := range []string{
		"orders",
		"orders-api",
		"orders-worker",
		"orders-v2",
		"payments",
		"ORD",
		"ORD-7F9B8C-BCDFG",
		"[orders]",
		"orders-7c9f6d8b9b-x2k4p",
		"orders-api-7c9f6d8b9b-x2k4p",
		"http://orders:8080/health",
		"http://orders-api:8080/health",
	} {
		ans.AddAnswerScalar(s)
	}
	ks.MergeMockOriginAtStream(nil, ans, recAt.Add(-2*time.Second).UnixNano(), recAt.Add(-time.Second).UnixNano(), false)
	ks.Freeze()

	opts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ks.FromOutside,
		IsKnownRecordedValue: ks.InRecordedSet,
		WasAnsweredBefore:    ks.AnsweredBefore,
	}

	refuseCases := []struct {
		name  string
		field string
		rec   string
		live  string
	}{
		{"bare_prefix_orders_vs_orders_api", "host", "orders", "orders-api"},
		{"bare_prefix_orders_vs_orders_worker", "host", "orders", "orders-worker"},
		{"bare_prefix_orders_vs_orders_v2", "host", "orders", "orders-v2"},
		{"bare_orders_vs_orders_api_pod", "host", "orders", "orders-api-7c9f6d8b9b-x2k4p"},
		{"orders_pod_vs_orders_api_bare", "host", "orders-7c9f6d8b9b-x2k4p", "orders-api"},
		{"orders_pod_vs_payments_bare", "host", "orders-7c9f6d8b9b-x2k4p", "payments"},
		{"url_bare_orders_vs_orders_api_pod", "callback_url", "http://orders:8080/health", "http://orders-api-7c9f6d8b9b-x2k4p:8080/health"},
		{"bracketed_bare_host_vs_pod", "host", "[orders]", "orders-7c9f6d8b9b-x2k4p"},
		{"uppercase_order_code_vs_prefix", "order_id", "ORD-7F9B8C-BCDFG", "ORD"},
	}
	for _, tc := range refuseCases {
		t.Run(tc.name, func(t *testing.T) {
			vFwd, _, rFwd := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
			require.Equal(t, VerdictDifferent, vFwd, "%s forward (%q vs %q) got %s (%q)", tc.name, tc.rec, tc.live, vFwd, rFwd)

			vRev, _, rRev := MatchFieldValueVerdict(tc.field, tc.live, tc.rec, opts)
			require.Equal(t, VerdictDifferent, vRev, "%s reverse (%q vs %q) got %s (%q)", tc.name, tc.live, tc.rec, vRev, rRev)
		})
	}

	t.Run("mock_replay_still_refuses_pod_to_bare", func(t *testing.T) {
		mockOpts := opts
		mockOpts.MockReplay = true
		v, _, r := MatchFieldValueVerdict("host", "orders-7c9f6d8b9b-x2k4p", "orders", mockOpts)
		require.Equal(t, VerdictDifferent, v, "MockReplay must refuse, got %s (%q)", v, r)
	})
}
