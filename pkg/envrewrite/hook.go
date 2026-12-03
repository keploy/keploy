// Package envrewrite provides thin OSS extension hooks so enterprise's
// env-rewrite noise engine can participate in auto-replay mock matching and
// response diff classification without putting enterprise logic in OSS.
// When no enterprise matcher is registered, every helper is a zero-cost no-op.
package envrewrite

import (
	"context"
	"sort"
	"strings"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/models"
)

// GRPCResponseDiff describes one unresolved gRPC response difference handed to
// the enterprise ResponseMatcher.
type GRPCResponseDiff struct {
	Key       string // e.g. "headers.ordinary_headers.x-vpc", "trailers.ordinary_headers.x-vpc", "body.decoded_data"
	Field     string // display field name, e.g. "header.x-vpc" or "body"
	Expected  string
	Actual    string
	Missing   bool   // true when the live response omitted the header/trailer
	ExpJSON   string // optional decoded JSON for body diffs
	ActJSON   string // optional decoded JSON for body diffs
	BodyNoise map[string][]string
}

// HeaderExcusal describes one outgoing request header difference excused
// deterministically by a registered enterprise rule (names/rules only, never values).
type HeaderExcusal struct {
	Header string // lowercased header name
	Rule   string // e.g. "pod_identity_value" or "env_name_key"
	Reason string // deterministic explanation naming the key/env fact, never values
}

// FieldExcusal records one deterministic env-rewrite excusal on a non-header
// request field (for example "path", "query.<name>", "body", or "body.<n>")
// for the winning mock's audit report. It names only the field, rule, and
// deterministic reason (env keys), never raw request or env values.
type FieldExcusal struct {
	Field  string
	Rule   string
	Reason string
}

// SubstitutedFieldExcusal builds a value-free FieldExcusal for a non-header
// request field whose recorded-vs-live difference was explained by one or more
// admission-rewritten environment variable keys.
func SubstitutedFieldExcusal(field string, envKeys []string) FieldExcusal {
	keys := sortedUniqueKeys(envKeys)
	reason := "substituted by env rewrite"
	if len(keys) > 0 {
		reason = "substituted by " + strings.Join(keys, ",")
	}
	return FieldExcusal{
		Field:  strings.TrimSpace(field),
		Rule:   "pod_identity_value",
		Reason: reason,
	}
}

// EmptiedFieldExcusal builds a value-free FieldExcusal for a non-header
// request field whose recorded value was omitted on replay because the
// corresponding environment variable was emptied by admission.
func EmptiedFieldExcusal(field string, envKeys []string) FieldExcusal {
	keys := sortedUniqueKeys(envKeys)
	reason := "recorded value emptied on replay"
	if len(keys) > 0 {
		reason = "recorded value emptied on replay (" + strings.Join(keys, ",") + ")"
	}
	return FieldExcusal{
		Field:  strings.TrimSpace(field),
		Rule:   "pod_identity_value",
		Reason: reason,
	}
}

func sortedUniqueKeys(envKeys []string) []string {
	if len(envKeys) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(envKeys))
	out := make([]string, 0, len(envKeys))
	for _, k := range envKeys {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// OutgoingHeaderMatcher is an optional interface implemented by enterprise's
// registered RequestMatcher to evaluate deterministic outgoing request header
// excusals (such as pod_identity_value and env_name_key) under the canonical
// protect list.
type OutgoingHeaderMatcher interface {
	MatchOutgoingHeader(headerName, recordedVal, liveVal string, inRec, inLive bool, mockMetadata map[string]string, rewrites []models.EnvRewrite) (HeaderExcusal, bool)
}

// RequestMatcher is implemented by enterprise to check whether a recorded vs
// live request value (or omitted field/header) is explained strictly by one or
// more admission-rewritten environment variables.
type RequestMatcher interface {
	MatchValue(recorded, live string, rewrites []models.EnvRewrite) (keys []string, ok bool)
	MatchEmptied(recorded string, rewrites []models.EnvRewrite) (keys []string, ok bool)
	MatchJSONBody(recorded, live []byte, rewrites []models.EnvRewrite) bool
}

// ResponseMatcher is implemented by enterprise to classify response diffs
// explained strictly by admission-rewritten environment variables.
type ResponseMatcher interface {
	ApplyHTTP(res *models.Result, bodyNoise, headerNoise map[string][]string, ignoreOrdering bool, rewrites []models.EnvRewrite) (bodyResolved bool)
	ApplyGRPC(res *models.Result, diffs []GRPCResponseDiff, ignoreOrdering bool, rewrites []models.EnvRewrite) (excusedKeys []string)
}

type hooks struct {
	req  RequestMatcher
	resp ResponseMatcher
}

var registered atomic.Pointer[hooks]

// Register installs the request and response matchers (called from enterprise
// init). Passing nil for both clears registration (tests).
func Register(req RequestMatcher, resp ResponseMatcher) {
	if req == nil && resp == nil {
		registered.Store(nil)
		return
	}
	registered.Store(&hooks{req: req, resp: resp})
}

// Active reports whether ctx carries non-empty EnvRewrites AND a RequestMatcher
// is registered, so OSS-only runs without enterprise hooks take unmodified fast
// paths with zero extra work.
func Active(ctx context.Context) bool {
	if len(models.EnvRewritesOf(ctx)) == 0 {
		return false
	}
	h := registered.Load()
	return h != nil && h.req != nil
}

// MatchValue reports whether the difference between recorded and live is
// explained strictly by the EnvRewrites carried on ctx.
func MatchValue(ctx context.Context, recorded, live string) ([]string, bool) {
	if recorded == live {
		return nil, false
	}
	rw := models.EnvRewritesOf(ctx)
	if len(rw) == 0 {
		return nil, false
	}
	h := registered.Load()
	if h == nil || h.req == nil {
		return nil, false
	}
	return h.req.MatchValue(recorded, live, rw)
}

// MatchEmptied reports whether recorded matches an EnvRewrite whose Replayed
// value was emptied by admission (""), allowing an omitted header/field/param.
func MatchEmptied(ctx context.Context, recorded string) ([]string, bool) {
	if recorded == "" {
		return nil, false
	}
	rw := models.EnvRewritesOf(ctx)
	if len(rw) == 0 {
		return nil, false
	}
	h := registered.Load()
	if h == nil || h.req == nil {
		return nil, false
	}
	return h.req.MatchEmptied(recorded, rw)
}

// MatchJSONBody reports whether two differing JSON request bodies are equal
// modulo the EnvRewrites carried on ctx.
func MatchJSONBody(ctx context.Context, recorded, live []byte) bool {
	rw := models.EnvRewritesOf(ctx)
	if len(rw) == 0 {
		return false
	}
	h := registered.Load()
	if h == nil || h.req == nil {
		return false
	}
	return h.req.MatchJSONBody(recorded, live, rw)
}

// MatchOutgoingHeader reports whether a single outgoing request header
// difference between recorded and live is deterministically excused by the
// registered enterprise RequestMatcher. Protected headers on the canonical
// protect list (models.IsProtectedHeader) are hard-denied before delegating or
// falling back. When the registered matcher implements OutgoingHeaderMatcher,
// it delegates directly to it; otherwise it falls back to legacy MatchEmptied /
// MatchValue checks (never excusing replay-only !inRec headers without
// OutgoingHeaderMatcher).
func MatchOutgoingHeader(ctx context.Context, headerName, recordedVal, liveVal string, inRec, inLive bool, mockMetadata map[string]string) (HeaderExcusal, bool) {
	if models.IsProtectedHeader(headerName) {
		return HeaderExcusal{}, false
	}
	rw := models.EnvRewritesOf(ctx)
	if len(rw) == 0 {
		return HeaderExcusal{}, false
	}
	h := registered.Load()
	if h == nil || h.req == nil {
		return HeaderExcusal{}, false
	}
	if ohm, ok := h.req.(OutgoingHeaderMatcher); ok {
		ex, matched := ohm.MatchOutgoingHeader(headerName, recordedVal, liveVal, inRec, inLive, mockMetadata, rw)
		if !matched {
			return HeaderExcusal{}, false
		}
		if ex.Header == "" {
			ex.Header = strings.ToLower(headerName)
		} else {
			ex.Header = strings.ToLower(ex.Header)
		}
		return ex, true
	}
	switch {
	case inRec && !inLive:
		if recordedVal == "" {
			return HeaderExcusal{}, false
		}
		if keys, ok := h.req.MatchEmptied(recordedVal, rw); ok {
			return HeaderExcusal{
				Header: strings.ToLower(headerName),
				Rule:   "pod_identity_value",
				Reason: "recorded value emptied on replay (" + strings.Join(keys, ",") + ")",
			}, true
		}
	case inRec && inLive && recordedVal != liveVal:
		if keys, ok := h.req.MatchValue(recordedVal, liveVal, rw); ok {
			return HeaderExcusal{
				Header: strings.ToLower(headerName),
				Rule:   "pod_identity_value",
				Reason: "substituted by " + strings.Join(keys, ","),
			}, true
		}
	}
	return HeaderExcusal{}, false
}

// BuildFieldExcusalReport builds a MockMismatchReport (Answer:
// models.AnswerHeaderExcused) summarizing deterministic header and non-header
// field excusals deduplicated by field name in sorted order — naming only
// field names, rules, and deterministic reasons (env keys), never raw request
// or env values. Returns nil when both slices have no valid entries.
func BuildFieldExcusalReport(protocol, actualSummary, destination, mockName string, headerExcusals []HeaderExcusal, fieldExcusals []FieldExcusal) *models.MockMismatchReport {
	if len(headerExcusals) == 0 && len(fieldExcusals) == 0 {
		return nil
	}
	byField := make(map[string]FieldExcusal, len(headerExcusals)+len(fieldExcusals))
	fields := make([]string, 0, len(headerExcusals)+len(fieldExcusals))
	for _, ex := range headerExcusals {
		h := strings.ToLower(strings.TrimSpace(ex.Header))
		if h == "" {
			continue
		}
		f := "header." + h
		if _, dup := byField[f]; dup {
			continue
		}
		byField[f] = FieldExcusal{
			Field:  f,
			Rule:   ex.Rule,
			Reason: ex.Reason,
		}
		fields = append(fields, f)
	}
	for _, ex := range fieldExcusals {
		f := strings.TrimSpace(ex.Field)
		if f == "" {
			continue
		}
		if _, dup := byField[f]; dup {
			continue
		}
		ex.Field = f
		byField[f] = ex
		fields = append(fields, f)
	}
	if len(fields) == 0 {
		return nil
	}
	sort.Strings(fields)
	differs := make([]string, 0, len(fields))
	reasons := make([]models.FieldReason, 0, len(fields))
	parts := make([]string, 0, len(fields))
	for _, f := range fields {
		ex := byField[f]
		why := formatExcusalWhy(ex.Rule, ex.Reason)
		differs = append(differs, f)
		reasons = append(reasons, models.FieldReason{Field: f, Why: why})
		parts = append(parts, f+" ("+why+")")
	}
	return &models.MockMismatchReport{
		Protocol:      protocol,
		ActualSummary: actualSummary,
		Destination:   destination,
		ClosestMock:   mockName,
		Answer:        models.AnswerHeaderExcused,
		Differs:       differs,
		FieldReasons:  reasons,
		Diff:          strings.Join(parts, "; "),
	}
}

// BuildHeaderExcusalReport builds a MockMismatchReport (Answer:
// models.AnswerHeaderExcused) summarizing excusals deduplicated by lowercased
// header name in sorted order — naming only headers, rules, and deterministic
// reasons, never header values. Returns nil when excusals has no valid entries.
func BuildHeaderExcusalReport(protocol, actualSummary, destination, mockName string, excusals []HeaderExcusal) *models.MockMismatchReport {
	return BuildFieldExcusalReport(protocol, actualSummary, destination, mockName, excusals, nil)
}

// ReportFieldExcusals reports the winning mock's deterministically excused
// outgoing request header and non-header field differences via
// models.ReportAnswer (never including raw values). It is a no-op returning
// false when both slices have no valid entries.
func ReportFieldExcusals(ctx context.Context, protocol, actualSummary, destination, mockName string, headerExcusals []HeaderExcusal, fieldExcusals []FieldExcusal) bool {
	r := BuildFieldExcusalReport(protocol, actualSummary, destination, mockName, headerExcusals, fieldExcusals)
	if r == nil {
		return false
	}
	return models.ReportAnswer(ctx, r)
}

// ReportHeaderExcusals reports the winning mock's deterministically excused
// outgoing request headers via models.ReportAnswer (never including header
// values). It is a no-op returning false when excusals is empty.
func ReportHeaderExcusals(ctx context.Context, protocol, actualSummary, destination, mockName string, excusals []HeaderExcusal) bool {
	return ReportFieldExcusals(ctx, protocol, actualSummary, destination, mockName, excusals, nil)
}

func formatExcusalWhy(rule, reason string) string {
	switch {
	case rule != "" && reason != "":
		return rule + ": " + reason
	case rule != "":
		return rule
	default:
		return reason
	}
}

// ApplyHTTPResponse runs the registered response matcher on res when rewrites
// is non-empty. Returns true when an initially non-normal body became normal
// via env rewrites.
func ApplyHTTPResponse(res *models.Result, bodyNoise, headerNoise map[string][]string, ignoreOrdering bool, rewrites []models.EnvRewrite) bool {
	if res == nil || len(rewrites) == 0 {
		return false
	}
	h := registered.Load()
	if h == nil || h.resp == nil {
		return false
	}
	return h.resp.ApplyHTTP(res, bodyNoise, headerNoise, ignoreOrdering, rewrites)
}

// ApplyGRPCResponse runs the registered response matcher on unresolved gRPC
// response differences when rewrites is non-empty. Returns the diff keys
// excused solely by env rewrites.
func ApplyGRPCResponse(res *models.Result, diffs []GRPCResponseDiff, ignoreOrdering bool, rewrites []models.EnvRewrite) []string {
	if res == nil || len(diffs) == 0 || len(rewrites) == 0 {
		return nil
	}
	h := registered.Load()
	if h == nil || h.resp == nil {
		return nil
	}
	return h.resp.ApplyGRPC(res, diffs, ignoreOrdering, rewrites)
}
