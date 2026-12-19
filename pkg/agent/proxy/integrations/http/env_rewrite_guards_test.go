package http

import (
	"context"
	nethttp "net/http"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type stubEnvReqMatcher struct{}

func (stubEnvReqMatcher) MatchValue(recorded, live string, rewrites []models.EnvRewrite) ([]string, bool) {
	for _, rw := range rewrites {
		if rw.Recorded == recorded && rw.Replayed == live {
			return []string{rw.Key}, true
		}
		if rw.Recorded != "" && strings.ReplaceAll(recorded, rw.Recorded, rw.Replayed) == live && recorded != live {
			return []string{rw.Key}, true
		}
	}
	return nil, false
}

func (stubEnvReqMatcher) MatchEmptied(recorded string, rewrites []models.EnvRewrite) ([]string, bool) {
	for _, rw := range rewrites {
		if rw.Recorded == recorded && rw.Replayed == "" {
			return []string{rw.Key}, true
		}
	}
	return nil, false
}

func (s stubEnvReqMatcher) MatchJSONBody(recorded, live []byte, rewrites []models.EnvRewrite) bool {
	_, ok := s.MatchValue(string(recorded), string(live), rewrites)
	return ok
}

// TestExactBodyMatchCtx_EnvGuards verifies that exact body matching requires
// a unique env-rewritten match (rejecting ambiguous duplicates) and respects
// held(mock) pattern guards.
func TestExactBodyMatchCtx_EnvGuards(t *testing.T) {
	envrewrite.Register(stubEnvReqMatcher{}, nil)
	t.Cleanup(func() { envrewrite.Register(nil, nil) })

	h := &HTTP{Logger: zap.NewNop()}
	ctx := models.WithEnvRewrites(context.Background(), []models.EnvRewrite{
		{Key: "CLOUD_VPC", Recorded: "vpc-prod", Replayed: "vpc-replay"},
	})

	m1 := &models.Mock{Name: "mock-1", Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Body: `{"vpc":"vpc-prod"}`}}}
	m2 := &models.Mock{Name: "mock-2", Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Body: `{"vpc":"vpc-prod"}`}}}
	live := []byte(`{"vpc":"vpc-replay"}`)

	// Single env match with held=true -> matched.
	ok, got := h.exactBodyMatchCtx(ctx, live, []*models.Mock{m1}, func(*models.Mock) bool { return true })
	if !ok || got != m1 {
		t.Fatalf("single held env match: got (%v, %v), want (true, mock-1)", ok, got)
	}

	// Two ambiguous env-matching mocks -> must NOT pick the first.
	ok, got = h.exactBodyMatchCtx(ctx, live, []*models.Mock{m1, m2}, func(*models.Mock) bool { return true })
	if ok || got != nil {
		t.Fatalf("ambiguous env matches: got (%v, %v), want (false, nil)", ok, got)
	}

	// held(mock)==false (keploy.yml pattern guard) -> must NOT match.
	ok, got = h.exactBodyMatchCtx(ctx, live, []*models.Mock{m1}, func(*models.Mock) bool { return false })
	if ok || got != nil {
		t.Fatalf("held=false pattern guard: got (%v, %v), want (false, nil)", ok, got)
	}
}

// TestStrictJSONDiffs_EnvGuardsRespectPatternsAndClockRules verifies that
// pattern-guarded or clock-barred scalar fields and missing/null fields are
// never excused by env rewrites.
func TestStrictJSONDiffs_EnvGuardsRespectPatternsAndClockRules(t *testing.T) {
	envrewrite.Register(stubEnvReqMatcher{}, nil)
	t.Cleanup(func() { envrewrite.Register(nil, nil) })

	rw := []models.EnvRewrite{
		{Key: "CLOUD_VPC", Recorded: "vpc-prod", Replayed: "vpc-replay"},
		{Key: "APP_ID", Recorded: "app-1234", Replayed: ""},
	}
	ctx := models.WithEnvRewrites(context.Background(), rw)
	h := &HTTP{Logger: zap.NewNop()}
	mock := &models.Mock{Name: "mock-strict"}

	// Pattern-guarded scalar field must NOT be excused by env rewrite.
	nPattern := h.newStrictNoise(nil, map[string][]string{"vpc": {"^vpc-prod$"}}, nil)
	kPattern := newStrictKnown(mock, nPattern, nil)
	kPattern.envCtx = ctx
	var diffs []strictField
	kPattern.jsonDiffs(map[string]any{"vpc": "vpc-prod"}, map[string]any{"vpc": "vpc-replay"}, "body", "", "body", false, &diffs)
	if len(diffs) == 0 {
		t.Fatalf("pattern-guarded field was wrongly excused by env rewrite")
	}

	// Clock/noiseBarred scalar field must NOT be excused by env rewrite.
	nPlain := h.newStrictNoise(nil, nil, nil)
	kBarred := newStrictKnown(mock, nPlain, nil)
	kBarred.envCtx = ctx
	kBarred.declared = map[string]models.ClockOffset{"body.vpc": {}}
	diffs = nil
	kBarred.jsonDiffs(map[string]any{"vpc": "vpc-prod"}, map[string]any{"vpc": "vpc-replay"}, "body", "", "body", false, &diffs)
	if len(diffs) == 0 {
		t.Fatalf("noiseBarred field was wrongly excused by env rewrite")
	}

	// Pattern-guarded missing field must NOT be excused by emptied env.
	nMissing := h.newStrictNoise(nil, map[string][]string{"appId": {"^app-1234$"}}, nil)
	kMissing := newStrictKnown(mock, nMissing, nil)
	kMissing.envCtx = ctx
	diffs = nil
	kMissing.jsonDiffs(map[string]any{"appId": "app-1234"}, map[string]any{}, "body", "", "body", false, &diffs)
	if len(diffs) == 0 {
		t.Fatalf("pattern-guarded missing field was wrongly excused by emptied env")
	}

	// Pattern-guarded string->null field must NOT be excused by emptied env.
	diffs = nil
	kMissing.jsonDiffs(map[string]any{"appId": "app-1234"}, map[string]any{"appId": nil}, "body", "", "body", false, &diffs)
	if len(diffs) == 0 {
		t.Fatalf("pattern-guarded string->null field was wrongly excused by emptied env")
	}

	// Clock/noiseBarred string->null field must NOT be excused by emptied env.
	kBarredNull := newStrictKnown(mock, nPlain, nil)
	kBarredNull.envCtx = ctx
	kBarredNull.declared = map[string]models.ClockOffset{"body.appId": {}}
	diffs = nil
	kBarredNull.jsonDiffs(map[string]any{"appId": "app-1234"}, map[string]any{"appId": nil}, "body", "", "body", false, &diffs)
	if len(diffs) == 0 {
		t.Fatalf("noiseBarred string->null field was wrongly excused by emptied env")
	}

	// Positive control: unguarded env-rewritten, emptied-missing, and emptied-null fields ARE excused.
	kOpen := newStrictKnown(mock, nPlain, nil)
	kOpen.envCtx = ctx
	diffs = nil
	kOpen.jsonDiffs(
		map[string]any{"vpc": "vpc-prod", "appId": "app-1234", "appIdNull": "app-1234"},
		map[string]any{"vpc": "vpc-replay", "appIdNull": nil},
		"body", "", "body", false, &diffs,
	)
	if len(diffs) != 0 {
		t.Fatalf("positive control: unguarded env fields got unexpected diffs: %+v", diffs)
	}
}

// TestStrictHeaderAndFormDiffs_EnvGuardsRespectPatterns verifies that strict
// headerDiffs and formDiffs check pattern guards before env-rewrite excusal.
func TestStrictHeaderAndFormDiffs_EnvGuardsRespectPatterns(t *testing.T) {
	envrewrite.Register(stubEnvReqMatcher{}, nil)
	t.Cleanup(func() { envrewrite.Register(nil, nil) })

	rw := []models.EnvRewrite{
		{Key: "CLOUD_VPC", Recorded: "vpc-prod", Replayed: "vpc-replay"},
		{Key: "APP_ID", Recorded: "app-1234", Replayed: ""},
	}
	ctx := models.WithEnvRewrites(context.Background(), rw)
	h := &HTTP{Logger: zap.NewNop()}
	mock := &models.Mock{Name: "mock-strict-hf"}

	// Pattern-guarded missing header must NOT be excused by emptied env.
	nHdrGuard := h.newStrictNoise(map[string][]string{"X-App-Id": {"^app-1234$"}, "X-Vpc": {"^vpc-prod$"}}, nil, nil)
	kHdrGuard := newStrictKnown(mock, nHdrGuard, nil)
	kHdrGuard.envCtx = ctx
	if diffs := kHdrGuard.headerDiffs(map[string]string{"X-App-Id": "app-1234"}, nethttp.Header{}, nil, nil); len(diffs) == 0 {
		t.Fatalf("pattern-guarded missing header was wrongly excused by emptied env")
	}

	// Pattern-guarded differing header must NOT be excused by env rewrite.
	if diffs := kHdrGuard.headerDiffs(map[string]string{"X-Vpc": "vpc-prod"}, nethttp.Header{"X-Vpc": {"vpc-replay"}}, nil, nil); len(diffs) == 0 {
		t.Fatalf("pattern-guarded differing header was wrongly excused by env rewrite")
	}

	// Positive control: unguarded headers ARE excused.
	nPlain := h.newStrictNoise(nil, nil, nil)
	kOpen := newStrictKnown(mock, nPlain, nil)
	kOpen.envCtx = ctx
	if diffs := kOpen.headerDiffs(map[string]string{"X-App-Id": "app-1234", "X-Vpc": "vpc-prod"}, nethttp.Header{"X-Vpc": {"vpc-replay"}}, nil, nil); len(diffs) != 0 {
		t.Fatalf("positive control headers got unexpected diffs: %+v", diffs)
	}

	// Pattern-guarded missing form field must NOT be excused by emptied env.
	nFormGuard := h.newStrictNoise(nil, map[string][]string{"appId": {"^app-1234$"}, "vpc": {"^vpc-prod$"}}, nil)
	kFormGuard := newStrictKnown(mock, nFormGuard, nil)
	kFormGuard.envCtx = ctx
	if diffs := kFormGuard.formDiffs("appId=app-1234&stay=ok", "stay=ok"); len(diffs) == 0 {
		t.Fatalf("pattern-guarded missing form field was wrongly excused by emptied env")
	}

	// Pattern-guarded differing form field must NOT be excused by env rewrite.
	if diffs := kFormGuard.formDiffs("vpc=vpc-prod", "vpc=vpc-replay"); len(diffs) == 0 {
		t.Fatalf("pattern-guarded differing form field was wrongly excused by env rewrite")
	}

	// Positive control: unguarded form fields ARE excused.
	if diffs := kOpen.formDiffs("appId=app-1234&vpc=vpc-prod", "vpc=vpc-replay"); len(diffs) != 0 {
		t.Fatalf("positive control form fields got unexpected diffs: %+v", diffs)
	}
}
