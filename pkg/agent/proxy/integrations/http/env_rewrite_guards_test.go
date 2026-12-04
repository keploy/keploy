package http

import (
	"context"
	nethttp "net/http"
	"net/url"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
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

// TestLaxEmptiedHeadersAndQueryParams_EnvGuards verifies headersContainKeysCtx
// and queryParamsMatchCtx for emptied env values in lax schema matching.
func TestLaxEmptiedHeadersAndQueryParams_EnvGuards(t *testing.T) {
	envrewrite.Register(stubEnvReqMatcher{}, nil)
	t.Cleanup(func() { envrewrite.Register(nil, nil) })

	rw := []models.EnvRewrite{{Key: "APP_ID", Recorded: "app-1234", Replayed: ""}}
	ctx := models.WithEnvRewrites(context.Background(), rw)
	h := &HTTP{Logger: zap.NewNop()}

	// Missing header whose value matches emptied env is excused; non-emptied missing header fails.
	if ok, _ := h.headersContainKeysCtx(ctx, map[string]string{"X-App-Id": "app-1234", "X-Stay": "ok"}, nethttp.Header{"X-Stay": {"ok"}}, nil, nil, nil); !ok {
		t.Fatalf("expected emptied header to be excused")
	}
	if ok, _ := h.headersContainKeysCtx(ctx, map[string]string{"X-Other": "not-emptied", "X-Stay": "ok"}, nethttp.Header{"X-Stay": {"ok"}}, nil, nil, nil); ok {
		t.Fatalf("non-emptied missing header was wrongly excused")
	}

	// Missing query param whose value matches emptied env is excused; non-emptied missing param fails.
	if !h.queryParamsMatchCtx(ctx, map[string]string{"app": "app-1234", "stay": "ok"}, url.Values{"stay": {"ok"}}, nil, false) {
		t.Fatalf("expected emptied query param to be excused")
	}
	if h.queryParamsMatchCtx(ctx, map[string]string{"other": "not-emptied", "stay": "ok"}, url.Values{"stay": {"ok"}}, nil, false) {
		t.Fatalf("non-emptied missing query param was wrongly excused")
	}
}

// TestMatchCascade_KeyedIndexEnvFallthrough verifies that on a keyed lax
// store, calls without env rewrites stop at the keyed miss (only the single
// diagnostic read in rd.missed, never falling through to the whole-pool lax
// passes), while calls with active env rewrites fall through a keyed miss to
// the full pool so mocks with env-rewritten paths still match.
func TestMatchCascade_KeyedIndexEnvFallthrough(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	envrewrite.Register(stubEnvReqMatcher{}, nil)
	t.Cleanup(func() { envrewrite.Register(nil, nil) })

	mock := &models.Mock{
		Name: "mock-env-path",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://dep.svc/v1/vpc-prod/items",
				Header: map[string]string{"Host": "dep.svc"},
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
		},
	}
	u, err := url.Parse("http://dep.svc/v1/vpc-replay/items")
	if err != nil {
		t.Fatal(err)
	}
	in := &req{
		method: "GET",
		url:    u,
		header: nethttp.Header{"Host": {"dep.svc"}},
	}

	// Without env rewrites: keyed miss returns after rd.missed diagnostic read (1)
	// and must NOT fall through to the whole-pool pass (which would read a 2nd time).
	dbNoEnv := keyedDB(mock)
	ok, served, _, err := newHTTP().match(context.Background(), in, dbNoEnv, nil, nil, nil, false, false, false, true, false)
	if err != nil {
		t.Fatalf("no-env match returned error: %v", err)
	}
	if ok || served != nil {
		t.Fatalf("no-env match unexpectedly served %v", served)
	}
	if dbNoEnv.wholeReads != 1 {
		t.Fatalf("no-env keyed miss triggered %d whole-pool reads, want 1 (rd.missed diagnostic only)", dbNoEnv.wholeReads)
	}

	// With env rewrites: keyed miss falls through to whole pool and matches the path-rewritten mock.
	rw := []models.EnvRewrite{{Key: "CLOUD_VPC", Recorded: "vpc-prod", Replayed: "vpc-replay"}}
	ctx := models.WithEnvRewrites(context.Background(), rw)
	dbEnv := keyedDB(mock)
	ok, served, _, err = newHTTP().match(ctx, in, dbEnv, nil, nil, nil, false, false, false, true, false)
	if err != nil {
		t.Fatalf("env match returned error: %v", err)
	}
	if !ok || served != mock {
		t.Fatalf("env keyed fall-through got (%v, %v), want (true, %s)", ok, served, mock.Name)
	}
	if dbEnv.wholeReads < 2 {
		t.Fatalf("expected env keyed fall-through to consult whole pool after rd.missed, got wholeReads=%d", dbEnv.wholeReads)
	}
}
