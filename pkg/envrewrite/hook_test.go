package envrewrite_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

type noopReqMatcher struct{}

func (noopReqMatcher) MatchValue(string, string, []models.EnvRewrite) ([]string, bool) {
	return nil, false
}
func (noopReqMatcher) MatchEmptied(string, []models.EnvRewrite) ([]string, bool) { return nil, false }
func (noopReqMatcher) MatchJSONBody([]byte, []byte, []models.EnvRewrite) bool    { return false }

// TestActive_RequiresRegisteredMatcherAndNonEmptyRewrites verifies that even
// when a RequestMatcher is registered, Active stays false unless ctx carries
// at least one EnvRewrite.
func TestActive_RequiresRegisteredMatcherAndNonEmptyRewrites(t *testing.T) {
	t.Cleanup(func() { envrewrite.Register(nil, nil) })
	envrewrite.Register(noopReqMatcher{}, nil)

	ctx := context.Background()
	if envrewrite.Active(ctx) {
		t.Fatal("Active(background) = true, want false")
	}
	if envrewrite.Active(models.WithEnvRewrites(ctx, nil)) {
		t.Fatal("Active(nil rewrites) = true, want false")
	}
	if envrewrite.Active(models.WithEnvRewrites(ctx, []models.EnvRewrite{})) {
		t.Fatal("Active(empty rewrites) = true, want false")
	}
	rw := []models.EnvRewrite{{Key: "CLOUD_VPC", Recorded: "vpc-prod", Replayed: "vpc-replay"}}
	if !envrewrite.Active(models.WithEnvRewrites(ctx, rw)) {
		t.Fatal("Active(non-empty rewrites with registered matcher) = false, want true")
	}
}

func TestHooks_NoOpWhenUnregisteredOrEmpty(t *testing.T) {
	t.Cleanup(func() { envrewrite.Register(nil, nil) })
	envrewrite.Register(nil, nil)

	rw := []models.EnvRewrite{{Key: "CLOUD_VPC", Recorded: "vpc-prod", Replayed: "vpc-replay"}}
	ctx := models.WithEnvRewrites(context.Background(), rw)

	if keys, ok := envrewrite.MatchValue(ctx, "vpc-prod", "vpc-replay"); ok || len(keys) != 0 {
		t.Fatalf("expected no-op when unregistered, got ok=%v keys=%v", ok, keys)
	}
	if keys, ok := envrewrite.MatchEmptied(ctx, "vpc-prod"); ok || len(keys) != 0 {
		t.Fatalf("expected no-op MatchEmptied when unregistered, got ok=%v keys=%v", ok, keys)
	}
	if envrewrite.MatchJSONBody(ctx, []byte(`{"a":"vpc-prod"}`), []byte(`{"a":"vpc-replay"}`)) {
		t.Fatalf("expected no-op MatchJSONBody when unregistered")
	}
	res := &models.Result{}
	if envrewrite.ApplyHTTPResponse(res, nil, nil, false, rw) {
		t.Fatalf("expected no-op ApplyHTTPResponse when unregistered")
	}
	if keys := envrewrite.ApplyGRPCResponse(res, []envrewrite.GRPCResponseDiff{{Key: "k"}}, false, rw); len(keys) != 0 {
		t.Fatalf("expected no-op ApplyGRPCResponse when unregistered")
	}
	if ex, ok := envrewrite.MatchOutgoingHeader(ctx, "X-Vpc", "vpc-prod", "vpc-replay", true, true, nil); ok || ex != (envrewrite.HeaderExcusal{}) {
		t.Fatalf("expected no-op MatchOutgoingHeader when unregistered, got ok=%v ex=%+v", ok, ex)
	}
}

type legacyReqMatcher struct{}

func (legacyReqMatcher) MatchValue(recorded, live string, rewrites []models.EnvRewrite) ([]string, bool) {
	for _, rw := range rewrites {
		if rw.Recorded == recorded && rw.Replayed == live && recorded != live {
			return []string{rw.Key}, true
		}
	}
	return nil, false
}

func (legacyReqMatcher) MatchEmptied(recorded string, rewrites []models.EnvRewrite) ([]string, bool) {
	for _, rw := range rewrites {
		if rw.Recorded == recorded && rw.Replayed == "" {
			return []string{rw.Key}, true
		}
	}
	return nil, false
}

func (legacyReqMatcher) MatchJSONBody([]byte, []byte, []models.EnvRewrite) bool { return false }

type stubOutgoingHeaderMatcher struct {
	legacyReqMatcher
}

func (stubOutgoingHeaderMatcher) MatchOutgoingHeader(headerName, recordedVal, liveVal string, inRec, inLive bool, mockMetadata map[string]string, rewrites []models.EnvRewrite) (envrewrite.HeaderExcusal, bool) {
	// Intentionally performs NO protect-list check so tests prove
	// envrewrite.MatchOutgoingHeader enforces models.IsProtectedHeader itself.
	lh := strings.ToLower(headerName)
	if inRec && inLive && recordedVal != liveVal {
		for _, rw := range rewrites {
			if rw.Recorded == recordedVal && rw.Replayed == liveVal {
				return envrewrite.HeaderExcusal{
					Header: lh,
					Rule:   "pod_identity_value",
					Reason: "substituted by " + rw.Key,
				}, true
			}
		}
	}
	if inRec && !inLive {
		for _, rw := range rewrites {
			if rw.Recorded == recordedVal && rw.Replayed == "" {
				return envrewrite.HeaderExcusal{
					Header: lh,
					Rule:   "pod_identity_value",
					Reason: "recorded value emptied on replay (" + rw.Key + ")",
				}, true
			}
		}
		if mockMetadata["env_header_keys"] == lh {
			return envrewrite.HeaderExcusal{
				Header: lh,
				Rule:   "env_name_key",
				Reason: "recorded-only header linked to mock metadata env key",
			}, true
		}
	}
	if !inRec && inLive {
		for _, rw := range rewrites {
			if (rw.Kind == "" || rw.Kind == models.EnvRewriteKindEnv) && strings.EqualFold("x-"+strings.ReplaceAll(rw.Key, "_", "-"), lh) {
				return envrewrite.HeaderExcusal{
					Header: lh,
					Rule:   "env_name_key",
					Reason: "replay-only header matched env key " + rw.Key,
				}, true
			}
		}
	}
	return envrewrite.HeaderExcusal{}, false
}

func TestMatchOutgoingHeader_WithOutgoingHeaderMatcher(t *testing.T) {
	t.Cleanup(func() { envrewrite.Register(nil, nil) })
	envrewrite.Register(stubOutgoingHeaderMatcher{}, nil)

	rw := []models.EnvRewrite{
		{Key: "POD_NAME", Recorded: "pod-prod-1", Replayed: "pod-replay-2", Kind: models.EnvRewriteKindPod},
		{Key: "APP_TOKEN_HINT", Recorded: "hint-prod", Replayed: "", Kind: models.EnvRewriteKindEnv},
		{Key: "ROUTING_CELL", Recorded: "cell-a", Replayed: "cell-b", Kind: models.EnvRewriteKindEnv},
	}
	ctx := models.WithEnvRewrites(context.Background(), rw)

	// pod_identity_value: value diff (pod identity fact)
	ex, ok := envrewrite.MatchOutgoingHeader(ctx, "X-Pod-Name", "pod-prod-1", "pod-replay-2", true, true, nil)
	if !ok || ex.Header != "x-pod-name" || ex.Rule != "pod_identity_value" || !strings.Contains(ex.Reason, "POD_NAME") {
		t.Fatalf("pod_identity_value diff: got (%+v, %v)", ex, ok)
	}

	// pod_identity_value: emptied recorded header
	ex, ok = envrewrite.MatchOutgoingHeader(ctx, "X-App-Hint", "hint-prod", "", true, false, nil)
	if !ok || ex.Header != "x-app-hint" || ex.Rule != "pod_identity_value" || !strings.Contains(ex.Reason, "APP_TOKEN_HINT") {
		t.Fatalf("pod_identity_value emptied: got (%+v, %v)", ex, ok)
	}

	// env_name_key: recorded-only with mockMetadata
	ex, ok = envrewrite.MatchOutgoingHeader(ctx, "X-Env-Flag", "opaque-val", "", true, false, map[string]string{"env_header_keys": "x-env-flag"})
	if !ok || ex.Header != "x-env-flag" || ex.Rule != "env_name_key" {
		t.Fatalf("env_name_key recorded-only with metadata: got (%+v, %v)", ex, ok)
	}

	// env_name_key: replay-only (!inRec && inLive) for env kind
	ex, ok = envrewrite.MatchOutgoingHeader(ctx, "X-Routing-Cell", "", "cell-b", false, true, nil)
	if !ok || ex.Header != "x-routing-cell" || ex.Rule != "env_name_key" || !strings.Contains(ex.Reason, "ROUTING_CELL") {
		t.Fatalf("env_name_key replay-only: got (%+v, %v)", ex, ok)
	}

	// env_name_key replay-only must NOT match pod-kind fact
	if ex, ok := envrewrite.MatchOutgoingHeader(ctx, "X-Pod-Name", "", "pod-replay-2", false, true, nil); ok {
		t.Fatalf("env_name_key replay-only wrongly matched pod-kind fact: %+v", ex)
	}

	// Protected headers refused even with a permissive OutgoingHeaderMatcher
	for _, prot := range []string{"Authorization", "Cookie", "X-Api-Key", "X-Auth-Token", "X-Session-Token", "X-Client-Secret", "Idempotency-Key", "Www-Authenticate"} {
		if ex, ok := envrewrite.MatchOutgoingHeader(ctx, prot, "pod-prod-1", "pod-replay-2", true, true, nil); ok {
			t.Fatalf("protected header %q (value diff) was wrongly excused: %+v", prot, ex)
		}
		if ex, ok := envrewrite.MatchOutgoingHeader(ctx, prot, "hint-prod", "", true, false, map[string]string{"env_header_keys": strings.ToLower(prot)}); ok {
			t.Fatalf("protected header %q (absent) was wrongly excused: %+v", prot, ex)
		}
	}

	// Empty rewrites -> no-op
	if ex, ok := envrewrite.MatchOutgoingHeader(context.Background(), "X-Pod-Name", "pod-prod-1", "pod-replay-2", true, true, nil); ok {
		t.Fatalf("empty rewrites wrongly excused: %+v", ex)
	}
}

func TestMatchOutgoingHeader_FallbackLegacyRequestMatcher(t *testing.T) {
	t.Cleanup(func() { envrewrite.Register(nil, nil) })
	envrewrite.Register(legacyReqMatcher{}, nil)

	rw := []models.EnvRewrite{
		{Key: "CLOUD_VPC", Recorded: "vpc-prod", Replayed: "vpc-replay"},
		{Key: "APP_ID", Recorded: "app-1234", Replayed: ""},
	}
	ctx := models.WithEnvRewrites(context.Background(), rw)

	// inRec && !inLive -> MatchEmptied
	ex, ok := envrewrite.MatchOutgoingHeader(ctx, "X-App-Id", "app-1234", "", true, false, nil)
	if !ok || ex.Header != "x-app-id" || ex.Rule != "pod_identity_value" || ex.Reason != "recorded value emptied on replay (APP_ID)" {
		t.Fatalf("legacy emptied fallback: got (%+v, %v)", ex, ok)
	}

	// inRec && inLive && recordedVal != liveVal -> MatchValue
	ex, ok = envrewrite.MatchOutgoingHeader(ctx, "X-Vpc", "vpc-prod", "vpc-replay", true, true, nil)
	if !ok || ex.Header != "x-vpc" || ex.Rule != "pod_identity_value" || ex.Reason != "substituted by CLOUD_VPC" {
		t.Fatalf("legacy value fallback: got (%+v, %v)", ex, ok)
	}

	// !inRec && inLive -> NEVER excused without OutgoingHeaderMatcher
	if ex, ok := envrewrite.MatchOutgoingHeader(ctx, "X-Cloud-Vpc", "", "vpc-replay", false, true, nil); ok {
		t.Fatalf("legacy fallback wrongly excused replay-only header: %+v", ex)
	}

	// Protected headers MUST be refused by legacy fallback for BOTH absent and value-diff cases.
	for _, prot := range []string{"Authorization", "Cookie", "X-Api-Key", "X-Auth-Token", "X-Session-Token", "X-Client-Secret", "Idempotency-Key", "Www-Authenticate"} {
		if ex, ok := envrewrite.MatchOutgoingHeader(ctx, prot, "vpc-prod", "vpc-replay", true, true, nil); ok {
			t.Fatalf("legacy fallback wrongly excused protected header %q (value diff): %+v", prot, ex)
		}
		if ex, ok := envrewrite.MatchOutgoingHeader(ctx, prot, "app-1234", "", true, false, nil); ok {
			t.Fatalf("legacy fallback wrongly excused protected header %q (absent): %+v", prot, ex)
		}
	}
}

func TestReportHeaderExcusals_DedupeSortAndNoValues(t *testing.T) {
	var got []*models.MockMismatchReport
	ctx := models.WithMockMismatchReporter(context.Background(), func(err error) {
		if !errors.Is(err, models.ErrAnswered) {
			t.Errorf("expected models.ErrAnswered, got %v", err)
		}
		var carrier interface {
			MismatchReport() *models.MockMismatchReport
		}
		if errors.As(err, &carrier) && carrier.MismatchReport() != nil {
			got = append(got, carrier.MismatchReport())
		}
	})

	// Empty excusals -> no-op returning false.
	if envrewrite.ReportHeaderExcusals(ctx, "HTTP", "GET /items", "svc.local", "mock-1", nil) {
		t.Fatal("expected false for empty excusals")
	}
	if len(got) != 0 {
		t.Fatalf("expected 0 reports for empty excusals, got %d", len(got))
	}

	ok := envrewrite.ReportHeaderExcusals(ctx, "HTTP", "POST /v1/orders", "orders.local", "mock-orders-1", []envrewrite.HeaderExcusal{
		{Header: "X-Pod-Name", Rule: "pod_identity_value", Reason: "substituted by POD_NAME"},
		{Header: "x-app-id", Rule: "env_name_key", Reason: "recorded-only env key APP_ID"},
		{Header: "x-pod-name", Rule: "pod_identity_value", Reason: "duplicate should be dropped"},
	})
	if !ok || len(got) != 1 {
		t.Fatalf("ReportHeaderExcusals ok=%v reports=%d, want true, 1", ok, len(got))
	}
	r := got[0]
	if r.Protocol != "HTTP" || r.ActualSummary != "POST /v1/orders" || r.Destination != "orders.local" || r.ClosestMock != "mock-orders-1" || r.Answer != models.AnswerHeaderExcused {
		t.Fatalf("unexpected report header fields: %+v", r)
	}
	wantDiffers := []string{"header.x-app-id", "header.x-pod-name"}
	if !slices.Equal(r.Differs, wantDiffers) {
		t.Fatalf("Differs = %v, want %v", r.Differs, wantDiffers)
	}
	wantReasons := []models.FieldReason{
		{Field: "header.x-app-id", Why: "env_name_key: recorded-only env key APP_ID"},
		{Field: "header.x-pod-name", Why: "pod_identity_value: substituted by POD_NAME"},
	}
	if !slices.Equal(r.FieldReasons, wantReasons) {
		t.Fatalf("FieldReasons = %+v, want %+v", r.FieldReasons, wantReasons)
	}
	wantDiff := "header.x-app-id (env_name_key: recorded-only env key APP_ID); header.x-pod-name (pod_identity_value: substituted by POD_NAME)"
	if r.Diff != wantDiff {
		t.Fatalf("Diff = %q, want %q", r.Diff, wantDiff)
	}
}

func TestBuildAndReportFieldExcusals_MergeSortDedupeAndNoValues(t *testing.T) {
	// Constructors sort and deduplicate env keys and handle empty key slices.
	sub := envrewrite.SubstitutedFieldExcusal(" path ", []string{"POD_NAME", "CLOUD_VPC", "POD_NAME", " "})
	if sub.Field != "path" || sub.Rule != "pod_identity_value" || sub.Reason != "substituted by CLOUD_VPC,POD_NAME" {
		t.Fatalf("SubstitutedFieldExcusal = %+v", sub)
	}
	subEmpty := envrewrite.SubstitutedFieldExcusal("body", nil)
	if subEmpty.Field != "body" || subEmpty.Rule != "pod_identity_value" || subEmpty.Reason != "substituted by env rewrite" {
		t.Fatalf("SubstitutedFieldExcusal(nil) = %+v", subEmpty)
	}
	emp := envrewrite.EmptiedFieldExcusal(" query.app ", []string{"APP_HINT", "APP_HINT"})
	if emp.Field != "query.app" || emp.Rule != "pod_identity_value" || emp.Reason != "recorded value emptied on replay (APP_HINT)" {
		t.Fatalf("EmptiedFieldExcusal = %+v", emp)
	}
	empEmpty := envrewrite.EmptiedFieldExcusal("query.opt", nil)
	if empEmpty.Field != "query.opt" || empEmpty.Rule != "pod_identity_value" || empEmpty.Reason != "recorded value emptied on replay" {
		t.Fatalf("EmptiedFieldExcusal(nil) = %+v", empEmpty)
	}

	// Empty or whitespace-only inputs produce nil and emit nothing.
	if r := envrewrite.BuildFieldExcusalReport("HTTP", "GET /items", "svc.local", "mock-1", nil, nil); r != nil {
		t.Fatalf("expected nil report for empty inputs, got %+v", r)
	}
	if r := envrewrite.BuildFieldExcusalReport("HTTP", "GET /items", "svc.local", "mock-1",
		[]envrewrite.HeaderExcusal{{Header: "  ", Rule: "pod_identity_value"}},
		[]envrewrite.FieldExcusal{{Field: " ", Rule: "pod_identity_value"}}); r != nil {
		t.Fatalf("expected nil report for blank-only inputs, got %+v", r)
	}

	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			var got []*models.MockMismatchReport
			ctx := models.WithMockMismatchReporter(context.Background(), func(err error) {
				if !errors.Is(err, models.ErrAnswered) {
					t.Errorf("expected models.ErrAnswered, got %v", err)
				}
				var carrier interface {
					MismatchReport() *models.MockMismatchReport
				}
				if errors.As(err, &carrier) && carrier.MismatchReport() != nil {
					got = append(got, carrier.MismatchReport())
				}
			})

			if envrewrite.ReportFieldExcusals(ctx, "HTTP", "GET /items", "svc.local", "mock-1", nil, nil) {
				t.Fatal("expected false for empty field excusals")
			}
			if len(got) != 0 {
				t.Fatalf("expected 0 reports for empty excusals, got %d", len(got))
			}

			ok := envrewrite.ReportFieldExcusals(ctx, "gRPC", "POST /svc.Orders/Create", "orders.local", "mock-orders-1",
				[]envrewrite.HeaderExcusal{
					{Header: "X-Pod-Name", Rule: "pod_identity_value", Reason: "substituted by POD_NAME"},
				},
				[]envrewrite.FieldExcusal{
					envrewrite.SubstitutedFieldExcusal("path", []string{"POD_NAME"}),
					envrewrite.SubstitutedFieldExcusal("query.vpc", []string{"CLOUD_VPC"}),
					envrewrite.SubstitutedFieldExcusal("body", []string{"POD_NAME", "CLOUD_VPC"}),
					envrewrite.SubstitutedFieldExcusal("body.0", []string{"POD_NAME"}),
					envrewrite.SubstitutedFieldExcusal("path", []string{"DUPLICATE_DROPPED"}),
					envrewrite.EmptiedFieldExcusal("query.app", []string{"APP_HINT"}),
				},
			)
			if !ok || len(got) != 1 {
				t.Fatalf("ReportFieldExcusals ok=%v reports=%d, want true, 1", ok, len(got))
			}
			r := got[0]
			if r.Protocol != "gRPC" || r.ActualSummary != "POST /svc.Orders/Create" || r.Destination != "orders.local" || r.ClosestMock != "mock-orders-1" || r.Answer != models.AnswerHeaderExcused {
				t.Fatalf("unexpected report fields: %+v", r)
			}
			wantDiffers := []string{"body", "body.0", "header.x-pod-name", "path", "query.app", "query.vpc"}
			if !slices.Equal(r.Differs, wantDiffers) {
				t.Fatalf("Differs = %v, want %v", r.Differs, wantDiffers)
			}
			wantReasons := []models.FieldReason{
				{Field: "body", Why: "pod_identity_value: substituted by CLOUD_VPC,POD_NAME"},
				{Field: "body.0", Why: "pod_identity_value: substituted by POD_NAME"},
				{Field: "header.x-pod-name", Why: "pod_identity_value: substituted by POD_NAME"},
				{Field: "path", Why: "pod_identity_value: substituted by POD_NAME"},
				{Field: "query.app", Why: "pod_identity_value: recorded value emptied on replay (APP_HINT)"},
				{Field: "query.vpc", Why: "pod_identity_value: substituted by CLOUD_VPC"},
			}
			if !slices.Equal(r.FieldReasons, wantReasons) {
				t.Fatalf("FieldReasons = %+v, want %+v", r.FieldReasons, wantReasons)
			}
			if strings.Contains(r.Diff, "DUPLICATE_DROPPED") {
				t.Fatalf("duplicate field excusal was not dropped: %q", r.Diff)
			}
		})
	}
}
