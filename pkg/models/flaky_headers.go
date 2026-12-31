package models

import "strings"

// FlakyHeaders lists HTTP request header keys (lowercased) that are known to
// change on every request due to cryptographic signatures, timestamps,
// credential rotation, or per-request identifiers. They are automatically
// treated as request-matching noise in pkg/agent/proxy/integrations/http
// (disabled by --disableAutoHeaderNoise); response assertions use
// volatileResponseHeaders / IsVolatileResponseHeader instead.
//
// For HTTP/1 matching, the 14 credential, signature, CSRF, and idempotency
// headers in FlakyValueOnlyHeaders are split out as value-only noise via
// FlakyPresenceExcusedHeaderNoise / ProvenFlakyPresenceExcusedHeaderNoise and
// FlakyValueOnlyHeaderNoise / ProvenFlakyValueOnlyHeaderNoise so their rotated
// values are ignored when present on both sides while their absence is never
// auto-excused. FlakyHeaderNoise and ProvenFlakyHeaderNoise retain their legacy
// full-map contract for downstream callers (such as HTTP/2 and gRPC exact
// serving in keploy/integrations) that have not yet adopted value-only noise.
//
// No single public library maintains such a list. Most recording/replay
// tools (VCR, WireMock, Hoverfly) avoid the problem by not matching on
// headers at all by default. Since Keploy does match on header keys, we
// maintain this list covering the most common sources of non-determinism.
//
// Categories:
//   - Cloud auth/signing:  AWS SigV4, GCP OAuth, Azure HMAC/Bearer
//   - Tracing/correlation: W3C Trace Context, B3, Datadog, X-Request-Id
//   - Webhook signatures:  Stripe, GitHub, Slack, Twilio, Shopify
//   - SDK metadata:        per-call invocation IDs and attempt counters
var FlakyHeaders = []string{
	// ── AWS SigV4 & SDK ──────────────────────────────────────────────
	"authorization",         // signature changes every request (all cloud providers)
	"x-amz-date",            // signing timestamp (yyyymmddThhmmssZ)
	"x-amz-security-token",  // STS/IRSA session token — may appear or disappear
	"x-amz-content-sha256",  // payload hash
	"x-amz-credential",      // credential scope string
	"x-amz-signature",       // explicit signature value (SigV4 query-string variant)
	"x-amz-signedheaders",   // list of signed headers (varies with SDK)
	"x-amz-expires",         // pre-signed URL expiry seconds
	"x-amz-user-agent",      // SDK metadata
	"x-amzn-trace-id",       // AWS X-Ray trace propagation
	"amz-sdk-invocation-id", // unique per-call UUID from AWS SDK
	"amz-sdk-request",       // attempt counter (attempt=1; max=3)
	"date",                  // SigV4 fallback when X-Amz-Date absent. Globally ignored (Date is dynamic for all HTTP); disable per-test via DisableAutoHeaderNoise.

	// ── GCP ──────────────────────────────────────────────────────────
	"x-goog-api-client",     // SDK metadata (version, runtime info)
	"x-goog-request-params", // routing parameters, may change with resource

	// ── Azure ────────────────────────────────────────────────────────
	"x-ms-date",                     // signing timestamp
	"x-ms-client-request-id",        // client-generated UUID per call
	"x-ms-content-sha256",           // body hash for HMAC auth
	"x-ms-return-client-request-id", // echo control flag

	// ── W3C Trace Context / OpenTelemetry ────────────────────────────
	"traceparent", // unique trace-id + span-id per request
	"tracestate",  // vendor-specific trace context

	// ── Zipkin B3 propagation ────────────────────────────────────────
	"x-b3-traceid",
	"x-b3-spanid",
	"x-b3-parentspanid",
	"x-b3-sampled",
	"b3", // single-header compact format

	// ── Datadog ──────────────────────────────────────────────────────
	"x-datadog-trace-id",
	"x-datadog-parent-id",
	"x-datadog-sampling-priority",
	"x-datadog-origin",
	"x-datadog-tags", // _dd.p.* propagation tags — emitted ONLY when the trace carries at least one (128-bit trace id, sampling decision). Absent whenever it carries none, so its very PRESENCE is per-request.

	// ── Jaeger / Elastic APM ─────────────────────────────────────────
	"uber-trace-id",           // Jaeger propagation ({trace}:{span}:{parent}:{flags})
	"elastic-apm-traceparent", // Elastic APM trace propagation

	// ── Conditionally-emitted propagation headers ────────────────────
	// Same class as the entries above, and listed separately because the
	// hazard is different: these are absent outright on some requests rather
	// than merely carrying a fresh value. HeadersContainKeys is presence-only,
	// so a recorded header that the live request omits kills the candidate
	// before any value comparison runs — a value-noise entry would not help.
	"baggage",      // W3C Baggage (OpenTelemetry, Sentry) — present only when the context has baggage entries
	"sentry-trace", // Sentry distributed tracing — present only when tracing is enabled for the transaction
	"x-b3-flags",   // B3 debug flag — present only on debug-sampled traces

	// ── Generic request/correlation IDs ──────────────────────────────
	"x-request-id",     // Nginx, Envoy, HAProxy, AWS ALB, Heroku
	"x-correlation-id", // cross-service correlation
	"request-id",       // ASP.NET Core and others

	// ── Webhook signatures (request-side, inbound webhooks) ──────────
	"stripe-signature",
	"x-hub-signature-256", // GitHub
	"x-hub-signature",     // GitHub (legacy SHA-1)
	"x-twilio-signature",
	"x-shopify-hmac-sha256",
	"x-slack-signature",
	"x-slack-request-timestamp",
	"webhook-signature", // Standard Webhooks spec
	"webhook-timestamp", // Standard Webhooks spec
	"webhook-id",        // Standard Webhooks spec

	// ── Idempotency / CSRF ───────────────────────────────────────────
	"idempotency-key",
	"x-idempotency-key",
	"x-csrf-token",
	"x-xsrf-token",

	// ── GCP trace (legacy) ───────────────────────────────────────────
	"x-cloud-trace-context",
}

// FlakyValueOnlyHeaders lists the subset of FlakyHeaders carrying credentials,
// authentication signatures, CSRF tokens, or idempotency keys. Their values
// rotate per request (e.g. JWTs, AWS SigV4, webhook HMACs), so value
// comparison may ignore them when present on both recorded and live requests,
// but their presence must never be auto-excused: a live request that omits a
// recorded header in this list must fail matching unless explicitly configured
// in user header noise.
//
// x-amz-security-token is deliberately omitted: AWS STS/IRSA temporary
// credentials emit it while static credentials (LocalStack, CI) omit it,
// whereas authorization itself remains required on every AWS call.
var FlakyValueOnlyHeaders = []string{
	"authorization",
	"x-amz-credential",
	"x-amz-signature",
	"stripe-signature",
	"x-hub-signature-256",
	"x-hub-signature",
	"x-twilio-signature",
	"x-shopify-hmac-sha256",
	"x-slack-signature",
	"webhook-signature",
	"idempotency-key",
	"x-idempotency-key",
	"x-csrf-token",
	"x-xsrf-token",
}

var flakyValueOnlyHeaderSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(FlakyValueOnlyHeaders))
	for _, h := range FlakyValueOnlyHeaders {
		m[h] = struct{}{}
	}
	return m
}()

// FlakyHeaderNoise returns FlakyHeaders as a header-noise map: every entry maps
// to an EMPTY pattern list, which callers read as "ignore this header
// unconditionally" rather than "ignore it when it matches a regex".
//
// This preserves the legacy full-list contract for external callers (including
// HTTP/2 and gRPC exact serving in keploy/integrations). Presence-aware HTTP/1
// matchers should use FlakyPresenceExcusedHeaderNoise together with
// FlakyValueOnlyHeaderNoise so missing credentials and signatures fail closed.
//
// A fresh map is returned on every call so a caller is free to mutate it; the
// current callers only read, but a shared map would make that a trap.
func FlakyHeaderNoise() map[string][]string {
	nm := make(map[string][]string, len(FlakyHeaders))
	for _, h := range FlakyHeaders {
		nm[h] = []string{}
	}
	return nm
}

// FlakyPresenceExcusedHeaderNoise returns the presence-and-value subset of
// FlakyHeaders as a header-noise map: every entry maps to an EMPTY pattern
// list (both presence and value may be ignored in default mode).
//
// Credential, authentication signature, CSRF, and idempotency headers
// (FlakyValueOnlyHeaders) are excluded so their absence is never auto-excused;
// value-only callers read FlakyValueOnlyHeaderNoise separately.
func FlakyPresenceExcusedHeaderNoise() map[string][]string {
	nm := make(map[string][]string, len(FlakyHeaders)-len(FlakyValueOnlyHeaders))
	for _, h := range FlakyHeaders {
		if _, valueOnly := flakyValueOnlyHeaderSet[h]; valueOnly {
			continue
		}
		nm[h] = []string{}
	}
	return nm
}

// FlakyValueOnlyHeaderNoise returns FlakyValueOnlyHeaders as a header-noise
// map for value-only comparison in default mode: values are ignored when
// present on both recorded and live requests, while presence is still
// enforced.
func FlakyValueOnlyHeaderNoise() map[string][]string {
	nm := make(map[string][]string, len(FlakyValueOnlyHeaders))
	for _, h := range FlakyValueOnlyHeaders {
		nm[h] = []string{}
	}
	return nm
}

// CredentialHeaders are the request headers that say who is calling, or make
// a call the one it is: under the proven switch they leave the static list and
// are compared (design v14 §7.2 item 8). A token minted earlier in the test is
// a variable, one from the environment binds, one that drifts at record's
// full round is learned as noise, and anything else must be the recorded one.
var CredentialHeaders = []string{
	"authorization",
	"idempotency-key",
	"x-idempotency-key",
	"x-csrf-token",
	"x-xsrf-token",
}

// PayloadHashHeaders are the request headers that carry a hash of the
// request's own body, which a signature covers: under the proven switch they
// leave the static list too, and the strict matcher compares each with the
// body it hashes (founder decision 25): a hash must be the hash of the body
// the client sent, a literal (UNSIGNED-PAYLOAD) the recorded one.
var PayloadHashHeaders = []string{
	"x-amz-content-sha256",
}

// ProvenFlakyHeaderNoise is FlakyHeaderNoise without the CredentialHeaders and
// the PayloadHashHeaders, plus ProvenOnlyFlakyHeaders: the legacy static list
// retained for external callers (including HTTP/2 and gRPC exact serving in
// keploy/integrations) that do not yet separate value-only signature headers.
// Presence-aware HTTP/1 matchers should use
// ProvenFlakyPresenceExcusedHeaderNoise together with
// ProvenFlakyValueOnlyHeaderNoise.
func ProvenFlakyHeaderNoise() map[string][]string {
	nm := FlakyHeaderNoise()
	for _, h := range CredentialHeaders {
		delete(nm, h)
	}
	for _, h := range PayloadHashHeaders {
		delete(nm, h)
	}
	for _, h := range ProvenOnlyFlakyHeaders {
		nm[h] = []string{}
	}
	return nm
}

// ProvenFlakyPresenceExcusedHeaderNoise is FlakyPresenceExcusedHeaderNoise
// without CredentialHeaders and PayloadHashHeaders, plus
// ProvenOnlyFlakyHeaders: the presence-and-value static list a presence-aware
// HTTP/1 matcher uses under the proven switch.
func ProvenFlakyPresenceExcusedHeaderNoise() map[string][]string {
	nm := FlakyPresenceExcusedHeaderNoise()
	for _, h := range CredentialHeaders {
		delete(nm, h)
	}
	for _, h := range PayloadHashHeaders {
		delete(nm, h)
	}
	for _, h := range ProvenOnlyFlakyHeaders {
		nm[h] = []string{}
	}
	return nm
}

// ProvenFlakyValueOnlyHeaderNoise is FlakyValueOnlyHeaderNoise without
// CredentialHeaders: under the proven switch, CredentialHeaders are compared
// by both presence and value, while the remaining signature/credential headers
// in FlakyValueOnlyHeaders require presence and ignore rotated values when
// present on both sides.
func ProvenFlakyValueOnlyHeaderNoise() map[string][]string {
	nm := FlakyValueOnlyHeaderNoise()
	for _, h := range CredentialHeaders {
		delete(nm, h)
	}
	return nm
}

// ProvenOnlyFlakyHeaders are the headers the static list holds under the
// proven switch only: the HTTP/1 strict matcher's
// (ProvenFlakyPresenceExcusedHeaderNoise), the legacy external contract
// (ProvenFlakyHeaderNoise), and the learn step's, one list, so that without
// the switch the list is as it was.
var ProvenOnlyFlakyHeaders = []string{
	// aws-sdk-java v1's retry header (<retries>/<last backoff ms>/<capacity>):
	// its capacity falls after any retryable error in the client's life, so
	// it differs from call to call once one throttle came.
	"amz-sdk-retry",
}

// volatileResponseHeaders are response headers a server mints fresh on every
// call, so comparing their VALUES asserts nothing.
//
// Deliberately NOT FlakyHeaders. That list is curated for REQUEST volatility --
// its own comments say "webhook signatures (inbound)" -- and several entries are
// meaningful when they appear on a response: a server issues x-csrf-token and
// ceasing to issue one is a regression worth failing on; idempotency-key echo is
// a correctness assertion in Stripe-style APIs; authorization appears in
// token-refresh responses. Suppressing those would delete real coverage.
//
// This set is therefore only the identifiers, timing values and rate-limit
// counters that are, by construction, different on every response: the HTTP
// date, request/correlation ids, distributed-trace ids and rate-limit counters.
var volatileResponseHeaders = map[string]struct{}{
	"date":                          {},
	"x-request-id":                  {},
	"request-id":                    {},
	"x-correlation-id":              {},
	"x-runtime":                     {}, // Rails: per-request wall time
	"x-envoy-upstream-service-time": {}, // Envoy/Istio: per-request upstream wall time
	"grpc-server-stats-bin":         {}, // OpenCensus: per-call server timing (binary)
	"grpc-trace-bin":                {}, // OpenCensus: per-call trace context (binary)
	"traceparent":                   {},
	"tracestate":                    {},
	"b3":                            {},
	"x-b3-traceid":                  {},
	"x-b3-spanid":                   {},
	"x-b3-parentspanid":             {},
	"x-datadog-trace-id":            {},
	"x-datadog-parent-id":           {},
	"x-amzn-trace-id":               {},
	"x-cloud-trace-context":         {},
	"uber-trace-id":                 {},
	"elastic-apm-traceparent":       {},
	"sentry-trace":                  {},
	"x-ratelimit-remaining":         {},
	"x-ratelimit-reset":             {},
	"x-rate-limit-remaining":        {},
	"x-rate-limit-reset":            {},
	"ratelimit-remaining":           {},
	"ratelimit-reset":               {},
}

// IsVolatileResponseHeader reports whether name is EXACTLY one of the headers
// whose response VALUE carries no assertable information, compared
// case-insensitively.
//
// Exactness matters and is why callers must not route this through a noise map:
// matcher.SubstringKeyMatch resolves noise keys with strings.Contains, so a
// "date" entry there also suppresses "X-Candidate-Id" and "X-Validate-Token".
// Consumers must compare header names through this function directly.
func IsVolatileResponseHeader(name string) bool {
	_, ok := volatileResponseHeaders[strings.ToLower(name)]
	return ok
}
