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

// BuildHeaderExcusalReport builds a MockMismatchReport (Answer:
// models.AnswerHeaderExcused) summarizing excusals deduplicated by lowercased
// header name in sorted order — naming only headers, rules, and deterministic
// reasons, never header values. Returns nil when excusals has no valid entries.
func BuildHeaderExcusalReport(protocol, actualSummary, destination, mockName string, excusals []HeaderExcusal) *models.MockMismatchReport {
	if len(excusals) == 0 {
		return nil
	}
	byHeader := make(map[string]HeaderExcusal, len(excusals))
	headers := make([]string, 0, len(excusals))
	for _, ex := range excusals {
		h := strings.ToLower(strings.TrimSpace(ex.Header))
		if h == "" {
			continue
		}
		if _, dup := byHeader[h]; dup {
			continue
		}
		ex.Header = h
		byHeader[h] = ex
		headers = append(headers, h)
	}
	if len(headers) == 0 {
		return nil
	}
	sort.Strings(headers)
	differs := make([]string, 0, len(headers))
	reasons := make([]models.FieldReason, 0, len(headers))
	parts := make([]string, 0, len(headers))
	for _, h := range headers {
		ex := byHeader[h]
		field := "header." + h
		why := formatExcusalWhy(ex.Rule, ex.Reason)
		differs = append(differs, field)
		reasons = append(reasons, models.FieldReason{Field: field, Why: why})
		parts = append(parts, field+" ("+why+")")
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

// ReportHeaderExcusals reports the winning mock's deterministically excused
// outgoing request headers via models.ReportAnswer (never including header
// values). It is a no-op returning false when excusals is empty.
func ReportHeaderExcusals(ctx context.Context, protocol, actualSummary, destination, mockName string, excusals []HeaderExcusal) bool {
	r := BuildHeaderExcusalReport(protocol, actualSummary, destination, mockName, excusals)
	if r == nil {
		return false
	}
	return models.ReportAnswer(ctx, r)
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
