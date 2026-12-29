package http

import (
	"context"
	"fmt"
	nethttp "net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type consumedTestStore struct {
	*mockMemDb
	mu        sync.Mutex
	viewGen   uint64
	consumed  []*models.Mock
	useSince  bool
	recSetGen uint64
	allMocks  []*models.Mock
	kept      map[any]any
	restaged  map[any]func()
}

func newConsumedTestStore(useSince bool) *consumedTestStore {
	return &consumedTestStore{
		mockMemDb: &mockMemDb{},
		viewGen:   1,
		useSince:  useSince,
		recSetGen: 1,
		kept:      make(map[any]any),
		restaged:  make(map[any]func()),
	}
}

func (s *consumedTestStore) Keep(key any, init func() any) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.kept[key]; ok {
		return v, true
	}
	v := init()
	s.kept[key] = v
	return v, true
}

func (s *consumedTestStore) WhenRestaged(key any, fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.restaged[key] = fn
}

func (s *consumedTestStore) triggerRestage() {
	s.mu.Lock()
	fns := make([]func(), 0, len(s.restaged))
	for _, fn := range s.restaged {
		fns = append(fns, fn)
	}
	s.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

func (s *consumedTestStore) ConsumedTestMocks() []*models.Mock {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*models.Mock, len(s.consumed))
	copy(out, s.consumed)
	return out
}

func (s *consumedTestStore) ConsumedTestMocksSince(from int) (uint64, int, []*models.Mock, bool) {
	if !s.useSince {
		return 0, 0, nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	total := len(s.consumed)
	if from < 0 || from > total {
		from = 0
	}
	out := make([]*models.Mock, total-from)
	copy(out, s.consumed[from:])
	return s.viewGen, total, out, true
}

func (s *consumedTestStore) RecordedSetGen() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recSetGen
}

func (s *consumedTestStore) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	s.mu.Lock()
	ms := append([]*models.Mock(nil), s.allMocks...)
	s.mu.Unlock()
	for _, m := range ms {
		mc := m
		if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
			break
		}
	}
	return true, nil
}

func (s *consumedTestStore) appendConsumed(m *models.Mock) {
	s.mu.Lock()
	s.consumed = append(s.consumed, m)
	s.mu.Unlock()
}

func (s *consumedTestStore) resetView(ms []*models.Mock) {
	s.mu.Lock()
	s.viewGen++
	s.consumed = append([]*models.Mock(nil), ms...)
	s.mu.Unlock()
}

func mkDiffMock(name, method, rawURL, ct, body string, extraHdr map[string]string) *models.Mock {
	hdr := map[string]string{"Host": "api.local"}
	if ct != "" {
		hdr["Content-Type"] = ct
	}
	for k, v := range extraHdr {
		hdr[k] = v
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method:     models.Method(method),
				ProtoMajor: 1, ProtoMinor: 1,
				URL:    rawURL,
				Header: hdr,
				Body:   body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200, ProtoMajor: 1, ProtoMinor: 1,
				Body: `{"ok":true}`,
			},
			ReqTimestampMock: time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
		},
	}
}

func mkDiffReq(method, rawURL, ct, body string, extraHdr map[string]string) *req {
	u, _ := url.Parse(rawURL)
	hdr := nethttp.Header{"Host": {"api.local"}}
	if ct != "" {
		hdr.Set("Content-Type", ct)
	}
	for k, v := range extraHdr {
		hdr.Set(k, v)
	}
	return &req{
		method: method,
		url:    u,
		header: hdr,
		body:   []byte(body),
	}
}

func bruteConsumedMatch(ctx context.Context, input *req, live destination, consumed []*models.Mock, sieve strictSieve, n strictNoise) bool {
	hasEnv := envrewrite.Active(ctx)
	for _, cm := range consumed {
		if cm == nil || cm.Spec.HTTPReq == nil || hasVariables(cm) {
			continue
		}
		if string(cm.Spec.HTTPReq.Method) != input.method {
			continue
		}
		if !hasEnv && !sieve.mayBe(cm) {
			continue
		}
		if strictFitsMock(ctx, input, live, cm, n) {
			return true
		}
	}
	return false
}

// TestHasConsumedExactMatch_DifferentialSoundness verifies that the indexed
// hasConsumedExactMatch agrees 100% with brute-force linear scan across plain,
// JSON key order, JSON numbers, query order, keploy* query params, body noise
// (patternless, patterned, nested, array, duplicate keys), URL noise, header
// noise, form bodies, multipart bodies, redacted/masked mocks, BodyUndecoded,
// variables, envrewrite, and view resets.
func TestHasConsumedExactMatch_DifferentialSoundness(t *testing.T) {
	h := New(zap.NewNop()).(*HTTP)
	envrewrite.Register(stubEnvReqMatcher{}, nil)
	t.Cleanup(func() { envrewrite.Register(nil, nil) })
	envCtx := models.WithEnvRewrites(context.Background(), []models.EnvRewrite{
		{Key: "CLOUD_VPC", Recorded: "vpc-prod", Replayed: "vpc-replay"},
	})

	type scenario struct {
		name      string
		consumed  []*models.Mock
		live      *req
		hdrNoise  map[string][]string
		bodyNoise map[string][]string
		urlNoise  []string
		envCtx    context.Context
		want      bool
	}

	undec := mkDiffMock("m-undec", "POST", "http://api.local/bin", "application/octet-stream", "", nil)
	undec.Spec.HTTPReq.BodyUndecoded = true
	undec.Spec.HTTPReq.BodyRaw = []byte{0x01, 0x02, 0x03, 0xff}

	redacted := mkDiffMock("m-red", "POST", "http://api.local/red", "application/json", `{"tok":"REDACTED_abc","k":1}`, nil)
	redacted.Noise = []string{`^REDACTED_abc$`}

	withVars := mkDiffMock("m-var", "POST", "http://api.local/var", "application/json", `{"k":1}`, nil)
	withVars.Spec.Variables = models.MockVariables{"v1": {}}

	mpRec := mkDiffMock("m-mp", "POST", "http://api.local/up", "multipart/form-data; boundary=AAA", "--AAA\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\nhello\r\n--AAA--\r\n", nil)
	mpLive := mkDiffReq("POST", "http://api.local/up", "multipart/form-data; boundary=BBB", "--BBB\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\nhello\r\n--BBB--\r\n", nil)

	largeRaw := strings.Repeat("XYZ0123456789abc", 5000) // 80 KiB non-JSON
	largeJSONRec := `{"pad":"` + strings.Repeat("a", 70000) + `","id":42}`
	largeJSONLive := `{"id":42,"pad":"` + strings.Repeat("a", 70000) + `"}`

	cases := []scenario{
		{
			name:     "exact_json_reordered_keys_and_numbers",
			consumed: []*models.Mock{mkDiffMock("m1", "POST", "http://api.local/v1/orders", "application/json", `{"a":1.50,"b":"x","n":-0}`, nil)},
			live:     mkDiffReq("POST", "http://api.local/v1/orders", "application/json", `{"n":0,"b":"x","a":1.5}`, nil),
			want:     true,
		},
		{
			name:     "json_mismatch",
			consumed: []*models.Mock{mkDiffMock("m1", "POST", "http://api.local/v1/orders", "application/json", `{"a":1,"b":"x"}`, nil)},
			live:     mkDiffReq("POST", "http://api.local/v1/orders", "application/json", `{"a":2,"b":"x"}`, nil),
			want:     false,
		},
		{
			name:     "query_order_and_keploy_param",
			consumed: []*models.Mock{mkDiffMock("m1", "GET", "http://api.local/items?b=2&a=1&keploy_id=9", "", "", nil)},
			live:     mkDiffReq("GET", "http://api.local/items?a=1&b=2", "", "", nil),
			want:     true,
		},
		{
			name:      "body_noise_patterned_and_patternless_nested_array",
			consumed:  []*models.Mock{mkDiffMock("m1", "POST", "http://api.local/v1/orders", "application/json", `{"trace_id":"t-111","meta":{"ts":100},"items":[{"id":"a","seq":1}],"sku":"book"}`, nil)},
			live:      mkDiffReq("POST", "http://api.local/v1/orders", "application/json", `{"trace_id":"t-999","extra":true,"items":[{"id":"b","seq":1}],"sku":"book"}`, nil),
			bodyNoise: map[string][]string{"trace_id": {"^t-[0-9]+$"}, "meta": {}, "extra": {}, "items[].id": {"^[a-z]$"}},
			want:      true,
		},
		{
			name:      "body_noise_pattern_rejected_mismatch",
			consumed:  []*models.Mock{mkDiffMock("m1", "POST", "http://api.local/v1/orders", "application/json", `{"trace_id":"t-111","sku":"book"}`, nil)},
			live:      mkDiffReq("POST", "http://api.local/v1/orders", "application/json", `{"trace_id":"BAD","sku":"book"}`, nil),
			bodyNoise: map[string][]string{"trace_id": {"^t-[0-9]+$"}},
			want:      false,
		},
		{
			name:      "body_noise_duplicate_json_key",
			consumed:  []*models.Mock{mkDiffMock("m1", "POST", "http://api.local/v1/dup", "application/json", `{"trace_id":"a","k":1,"k":2}`, nil)},
			live:      mkDiffReq("POST", "http://api.local/v1/dup", "application/json", `{"k":2,"trace_id":"b"}`, nil),
			bodyNoise: map[string][]string{"trace_id": {}},
			want:      true,
		},
		{
			name:     "url_noise_path_and_query",
			consumed: []*models.Mock{mkDiffMock("m1", "GET", "http://api.local/users/1111/events?req=aaa&k=1", "", "", nil)},
			live:     mkDiffReq("GET", "http://api.local/users/9999/events?k=1&req=zzz", "", "", nil),
			urlNoise: []string{`/users/[0-9]+`, `^[a-z]{3}$`},
			want:     true,
		},
		{
			name:      "form_body_with_noise_all_fields_noisy_vs_empty",
			consumed:  []*models.Mock{mkDiffMock("m1", "POST", "http://api.local/form", "application/x-www-form-urlencoded", "ts=123", nil)},
			live:      mkDiffReq("POST", "http://api.local/form", "application/x-www-form-urlencoded", "", nil),
			bodyNoise: map[string][]string{"ts": {}},
			want:      true,
		},
		{
			name:      "form_body_with_pattern_noise",
			consumed:  []*models.Mock{mkDiffMock("m1", "POST", "http://api.local/form", "application/x-www-form-urlencoded", "a=1&nonce=abc", nil)},
			live:      mkDiffReq("POST", "http://api.local/form", "application/x-www-form-urlencoded", "nonce=xyz&a=1", nil),
			bodyNoise: map[string][]string{"nonce": {"^[a-z]+$"}},
			want:      true,
		},
		{
			name:     "header_noise_content_type_form_vs_plain",
			consumed: []*models.Mock{mkDiffMock("m1", "POST", "http://api.local/ct", "application/x-www-form-urlencoded", "b=2&a=1", nil)},
			live:     mkDiffReq("POST", "http://api.local/ct", "text/plain", "a=1&b=2", nil),
			hdrNoise: map[string][]string{"Content-Type": {}},
			want:     true,
		},
		{
			name:     "multipart_different_boundary",
			consumed: []*models.Mock{mpRec},
			live:     mpLive,
			want:     true,
		},
		{
			name:     "body_undecoded_exact_raw",
			consumed: []*models.Mock{undec},
			live:     mkDiffReq("POST", "http://api.local/bin", "application/octet-stream", string([]byte{0x01, 0x02, 0x03, 0xff}), nil),
			want:     true,
		},
		{
			name:     "redacted_mock_fallback",
			consumed: []*models.Mock{redacted},
			live:     mkDiffReq("POST", "http://api.local/red", "application/json", `{"tok":"live-secret","k":1}`, nil),
			want:     true,
		},
		{
			name:     "has_variables_skipped",
			consumed: []*models.Mock{withVars},
			live:     mkDiffReq("POST", "http://api.local/var", "application/json", `{"k":1}`, nil),
			want:     false,
		},
		{
			name:     "large_raw_body_zero_copy",
			consumed: []*models.Mock{mkDiffMock("m-lg", "POST", "http://api.local/up", "application/octet-stream", largeRaw, nil)},
			live:     mkDiffReq("POST", "http://api.local/up", "application/octet-stream", largeRaw, nil),
			want:     true,
		},
		{
			name:     "large_json_reordered_keys",
			consumed: []*models.Mock{mkDiffMock("m-lgj", "POST", "http://api.local/upj", "application/json", largeJSONRec, nil)},
			live:     mkDiffReq("POST", "http://api.local/upj", "application/json", largeJSONLive, nil),
			want:     true,
		},
		{
			name:     "env_rewrite_fallback",
			consumed: []*models.Mock{mkDiffMock("m-env", "POST", "http://api.local/env", "application/json", `{"vpc":"vpc-prod"}`, nil)},
			live:     mkDiffReq("POST", "http://api.local/env", "application/json", `{"vpc":"vpc-replay"}`, nil),
			envCtx:   envCtx,
			want:     true,
		},
	}

	for _, useSince := range []bool{true, false} {
		modeName := "full_slice"
		if useSince {
			modeName = "incremental_since"
		}
		t.Run(modeName, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					ctx := tc.envCtx
					if ctx == nil {
						ctx = context.Background()
					}
					st := newConsumedTestStore(useSince)
					for _, m := range tc.consumed {
						st.appendConsumed(m)
					}
					n := h.newStrictNoise(tc.hdrNoise, tc.bodyNoise, tc.urlNoise)
					sieve := newStrictSieve(tc.live, n)
					liveDest := liveDestination(ctx, tc.live)

					wantBrute := bruteConsumedMatch(ctx, tc.live, liveDest, tc.consumed, sieve, n)
					if wantBrute != tc.want {
						t.Fatalf("test fixture expectation mismatch: brute=%v, tc.want=%v", wantBrute, tc.want)
					}
					got := h.hasConsumedExactMatch(ctx, tc.live, liveDest, st, sieve, n, nil)
					if got != wantBrute {
						t.Fatalf("hasConsumedExactMatch=%v, want=%v", got, wantBrute)
					}
					// Append another unrelated mock and verify incremental update + second call.
					st.appendConsumed(mkDiffMock("extra", "POST", "http://api.local/other", "application/json", `{"other":1}`, nil))
					got2 := h.hasConsumedExactMatch(ctx, tc.live, liveDest, st, sieve, n, nil)
					if got2 != wantBrute {
						t.Fatalf("after append: hasConsumedExactMatch=%v, want=%v", got2, wantBrute)
					}
					// Reset view to empty and verify index resets cleanly.
					st.resetView(nil)
					if h.hasConsumedExactMatch(ctx, tc.live, liveDest, st, sieve, n, nil) {
						t.Fatalf("after resetView(nil): got true, want false")
					}
				})
			}
		})
	}
}

func TestHasConsumedExactMatch_ConcurrentAndRestage(t *testing.T) {
	h := New(zap.NewNop()).(*HTTP)
	st := newConsumedTestStore(true)
	n := h.newStrictNoise(nil, map[string][]string{"trace_id": {".*"}}, nil)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				m := mkDiffMock(fmt.Sprintf("m-%d-%d", id, i), "POST", "http://api.local/orders", "application/json",
					fmt.Sprintf(`{"trace_id":"t-%d","id":"%d-%d"}`, i, id, i), nil)
				st.appendConsumed(m)
				r := mkDiffReq("POST", "http://api.local/orders", "application/json",
					fmt.Sprintf(`{"trace_id":"other","id":"%d-%d"}`, id, i), nil)
				live := liveDestination(context.Background(), r)
				sieve := newStrictSieve(r, n)
				if !h.hasConsumedExactMatch(context.Background(), r, live, st, sieve, n, nil) {
					t.Errorf("goroutine %d iter %d: expected hit for own consumed mock", id, i)
					return
				}
				miss := mkDiffReq("POST", "http://api.local/orders", "application/json",
					fmt.Sprintf(`{"trace_id":"other","id":"never-%d-%d"}`, id, i), nil)
				if h.hasConsumedExactMatch(context.Background(), miss, live, st, sieve, n, nil) {
					t.Errorf("goroutine %d iter %d: unexpected hit for unconsumed mock", id, i)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	st.triggerRestage()
	// After restage, lookup must still work accurately.
	r := mkDiffReq("POST", "http://api.local/orders", "application/json", `{"trace_id":"x","id":"0-0"}`, nil)
	if !h.hasConsumedExactMatch(context.Background(), r, liveDestination(context.Background(), r), st, newStrictSieve(r, n), n, nil) {
		t.Fatal("expected hit after restage re-index")
	}
}

func TestHasExactCallElsewhereInSet_NoiseAwareSnapshot(t *testing.T) {
	h := New(zap.NewNop()).(*HTTP)
	st := newConsumedTestStore(true)
	st.allMocks = []*models.Mock{
		mkDiffMock("rec-post-1", "POST", "http://api.local/v1/orders", "application/json", `{"trace_id":"rec-t1","id":"ord-1"}`, nil),
		mkDiffMock("rec-get-1", "GET", "http://api.local/v1/items?id=7", "", "", nil),
	}

	nBody := h.newStrictNoise(nil, map[string][]string{"trace_id": {".*"}}, nil)
	ctx := context.Background()

	hitPost := mkDiffReq("POST", "http://api.local/v1/orders", "application/json", `{"trace_id":"live-t2","id":"ord-1"}`, nil)
	if !h.hasExactCallElsewhereInSet(ctx, hitPost, liveDestination(ctx, hitPost), st, nBody) {
		t.Fatal("expected hit for POST matching modulo body noise")
	}
	missPost := mkDiffReq("POST", "http://api.local/v1/orders", "application/json", `{"trace_id":"live-t2","id":"ord-999"}`, nil)
	if h.hasExactCallElsewhereInSet(ctx, missPost, liveDestination(ctx, missPost), st, nBody) {
		t.Fatal("unexpected hit for POST with unknown id")
	}
	hitGet := mkDiffReq("GET", "http://api.local/v1/items?id=7", "", "", nil)
	if !h.hasExactCallElsewhereInSet(ctx, hitGet, liveDestination(ctx, hitGet), st, nBody) {
		t.Fatal("expected hit for GET with body noise active")
	}
	missGet := mkDiffReq("GET", "http://api.local/v1/items?id=99", "", "", nil)
	if h.hasExactCallElsewhereInSet(ctx, missGet, liveDestination(ctx, missGet), st, nBody) {
		t.Fatal("unexpected hit for GET with unknown query id")
	}
}

type residentOnlyExactStore struct {
	*mockMemDb
	mu        sync.Mutex
	recSetGen uint64
	stageGen  uint64
	staged    []*models.Mock
	reads     int
	kept      map[any]any
	restaged  map[any]func()
}

func (s *residentOnlyExactStore) Keep(key any, init func() any) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.kept == nil {
		s.kept = make(map[any]any)
	}
	if v, ok := s.kept[key]; ok {
		return v, true
	}
	v := init()
	s.kept[key] = v
	return v, true
}

func (s *residentOnlyExactStore) WhenRestaged(key any, fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.restaged == nil {
		s.restaged = make(map[any]func())
	}
	s.restaged[key] = fn
}

func (s *residentOnlyExactStore) triggerRestage() {
	s.mu.Lock()
	s.stageGen++
	fns := make([]func(), 0, len(s.restaged))
	for _, fn := range s.restaged {
		fns = append(fns, fn)
	}
	s.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

func (s *residentOnlyExactStore) RecordedSetGen() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recSetGen
}

func (s *residentOnlyExactStore) StagingGeneration() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stageGen
}

func (s *residentOnlyExactStore) StagingGenerationByKind(models.Kind) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stageGen
}

func (s *residentOnlyExactStore) MockSpent(string) bool { return false }

func (s *residentOnlyExactStore) StagedMocks() []*models.Mock {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	return append([]*models.Mock(nil), s.staged...)
}

// TestExactSetHolder_ResidentSnapshotNotClearedOnArm verifies that a partial
// (resident-only, coversDisk=false) exactSetSnapshot stays cached across
// repeated calls in the same staging generation and only invalidates when a
// restage actually happens.
func TestExactSetHolder_ResidentSnapshotNotClearedOnArm(t *testing.T) {
	h := New(zap.NewNop()).(*HTTP)
	st := &residentOnlyExactStore{
		mockMemDb: &mockMemDb{},
		recSetGen: 1,
		stageGen:  1,
		staged: []*models.Mock{
			mkDiffMock("r1", "POST", "http://api.local/v1/orders", "application/json", `{"id":"known"}`, nil),
		},
	}
	n := h.newStrictNoise(nil, nil, nil)
	ctx := context.Background()
	for i := 0; i < 25; i++ {
		miss := mkDiffReq("POST", "http://api.local/v1/orders", "application/json", fmt.Sprintf(`{"id":"fresh-%d"}`, i), nil)
		if h.hasExactCallElsewhereInSet(ctx, miss, liveDestination(ctx, miss), st, n) {
			t.Fatalf("call %d: unexpected hit", i)
		}
	}
	if st.reads != 1 {
		t.Fatalf("resident snapshot rebuilt %d times across 25 calls; want 1", st.reads)
	}
	// Restaging must invalidate the partial snapshot so newly staged mocks are seen.
	st.staged = append(st.staged, mkDiffMock("r2", "POST", "http://api.local/v1/orders", "application/json", `{"id":"fresh-0"}`, nil))
	st.triggerRestage()
	hit := mkDiffReq("POST", "http://api.local/v1/orders", "application/json", `{"id":"fresh-0"}`, nil)
	if !h.hasExactCallElsewhereInSet(ctx, hit, liveDestination(ctx, hit), st, n) {
		t.Fatal("expected hit after restage added matching mock")
	}
}

// TestCanonicalQueryStringForFP_SemicolonAndBadPercent verifies that live and
// recorded query keys use the exact same partial-parse function so queries
// with ';' or malformed '%' escapes produce identical keys and match in both
// queryBucket and consumed_exact_index.
func TestCanonicalQueryStringForFP_SemicolonAndBadPercent(t *testing.T) {
	h := New(zap.NewNop()).(*HTTP)
	n := h.newStrictNoise(nil, nil, nil)
	ctx := context.Background()

	cases := []struct {
		name   string
		rawURL string
	}{
		{"semicolon", "http://api.local/orders?filter=a;b&label=A9xK2mQ7pL4vR8nW00NN"},
		{"bad_percent", "http://api.local/orders?bad=%zz&page=300"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := mkDiffMock("r0", "GET", tc.rawURL, "", "", nil)
			_, recVals := recordedStrictURL(rec)
			recKey, recOK := canonicalQueryValuesForFP(recVals, n.url)
			live := mkDiffReq("GET", tc.rawURL, "", "", nil)
			liveKey, liveOK := canonicalQueryStringForFP(live.url.RawQuery, n.url)
			if !recOK || !liveOK || recKey != liveKey {
				t.Fatalf("key mismatch: rec=(%q,%v) live=(%q,%v)", recKey, recOK, liveKey, liveOK)
			}

			// Verify queryBucket returns the matching mock among >16 entries.
			mocks := make([]*models.Mock, 18)
			exactPos := make([]int, 18)
			for i := 0; i < 18; i++ {
				u := fmt.Sprintf("http://api.local/orders?filter=a;b&label=OTHER-%02d", i)
				if i == 9 {
					u = tc.rawURL
				}
				mocks[i] = mkDiffMock(fmt.Sprintf("g-%d", i), "GET", u, "", "", nil)
				exactPos[i] = i
			}
			qb := buildQueryBucket(mocks, exactPos, n.url)
			got := qb.of(liveKey)
			found9 := false
			for _, p := range got {
				if p == 9 {
					found9 = true
				}
			}
			if !found9 {
				t.Fatalf("queryBucket missed recording 9 for %s (key=%q, got=%v)", tc.name, liveKey, got)
			}

			// Verify repeated POST with ';' / '%zz' matches in consumed_exact_index.
			st := newConsumedTestStore(true)
			postMock := mkDiffMock("p0", "POST", tc.rawURL, "application/json", `{"k":"v"}`, nil)
			st.appendConsumed(postMock)
			postLive := mkDiffReq("POST", tc.rawURL, "application/json", `{"k":"v"}`, nil)
			sieve := newStrictSieve(postLive, n)
			if !h.hasConsumedExactMatch(ctx, postLive, liveDestination(ctx, postLive), st, sieve, n, nil) {
				t.Fatalf("hasConsumedExactMatch missed repeated POST for %s", tc.name)
			}
		})
	}
}

type viewEndConsumedStore struct {
	*consumedTestStore
	viewEndMu  sync.Mutex
	viewEndFns []func()
	declineInc bool
}

func (s *viewEndConsumedStore) AtViewEnd(f func()) bool {
	s.viewEndMu.Lock()
	defer s.viewEndMu.Unlock()
	s.viewEndFns = append(s.viewEndFns, f)
	return true
}

func (s *viewEndConsumedStore) triggerViewEnd() {
	s.viewEndMu.Lock()
	fns := s.viewEndFns
	s.viewEndFns = nil
	s.viewEndMu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

func (s *viewEndConsumedStore) ConsumedTestMocksSince(from int) (uint64, int, []*models.Mock, bool) {
	s.mu.Lock()
	decl := s.declineInc
	s.mu.Unlock()
	if decl {
		return 0, 0, nil, false
	}
	return s.consumedTestStore.ConsumedTestMocksSince(from)
}

// TestConsumedExactIndex_ViewEndAndStaleGuards verifies AtViewEnd release,
// stale-view reset before total==0 early return, older viewGen monotonicity,
// and declined ExactConsumedSinceReader (movedTo) never poisoning holder.states.
func TestConsumedExactIndex_ViewEndAndStaleGuards(t *testing.T) {
	h := New(zap.NewNop()).(*HTTP)
	n := h.newStrictNoise(nil, nil, nil)
	ctx := context.Background()

	st := &viewEndConsumedStore{consumedTestStore: newConsumedTestStore(true)}
	m1 := mkDiffMock("c1", "POST", "http://api.local/v1/pay", "application/json", `{"id":"1"}`, nil)
	st.appendConsumed(m1)

	req1 := mkDiffReq("POST", "http://api.local/v1/pay", "application/json", `{"id":"1"}`, nil)
	sieve := newStrictSieve(req1, n)
	if !h.hasConsumedExactMatch(ctx, req1, liveDestination(ctx, req1), st, sieve, n, nil) {
		t.Fatal("expected hit in view 1")
	}

	rawHolder, ok := st.Keep(consumedExactIndexSlot{}, nil)
	if !ok {
		t.Fatal("missing holder")
	}
	holder := rawHolder.(*consumedExactHolder)
	holder.mu.Lock()
	if len(holder.states) != 1 {
		holder.mu.Unlock()
		t.Fatalf("expected 1 cached state, got %d", len(holder.states))
	}
	holder.mu.Unlock()

	// 1. Declining incremental (simulating heldScope movedTo != nil) must still
	//    match via linearFallback WITHOUT wiping holder.states.
	st.mu.Lock()
	st.declineInc = true
	st.mu.Unlock()
	if !h.hasConsumedExactMatch(ctx, req1, liveDestination(ctx, req1), st, sieve, n, nil) {
		t.Fatal("expected hit when incremental declined (movedTo fallback)")
	}
	holder.mu.Lock()
	if st1 := holder.states[""]; st1 == nil || st1.viewGen != 1 || st1.indexedLen != 1 {
		holder.mu.Unlock()
		t.Fatalf("declined incremental poisoned holder state: %+v", st1)
	}
	holder.mu.Unlock()
	st.mu.Lock()
	st.declineInc = false
	st.mu.Unlock()

	// 2. AtViewEnd drops ended test's state immediately.
	st.triggerViewEnd()
	holder.mu.Lock()
	if len(holder.states) != 0 {
		holder.mu.Unlock()
		t.Fatalf("AtViewEnd did not release view 1 state: len=%d", len(holder.states))
	}
	holder.mu.Unlock()

	// 3. Re-index view 1, then advance to empty view 2 (total == 0): stale state
	//    must be reset before the total==0 early return.
	if !h.hasConsumedExactMatch(ctx, req1, liveDestination(ctx, req1), st, sieve, n, nil) {
		t.Fatal("expected hit on re-index of view 1")
	}
	st.resetView(nil) // viewGen becomes 2, consumed empty (total==0)
	if h.hasConsumedExactMatch(ctx, req1, liveDestination(ctx, req1), st, sieve, n, nil) {
		t.Fatal("unexpected hit in empty view 2")
	}
	holder.mu.Lock()
	if st2 := holder.states[""]; st2 != nil && (st2.indexedLen != 0 || len(st2.byFP) != 0) {
		holder.mu.Unlock()
		t.Fatalf("total==0 early return left stale view 1 entries alive: %+v", st2)
	}
	holder.mu.Unlock()

	// 4. Older viewGen (1) must never clobber newer cached viewGen (2).
	m2 := mkDiffMock("c2", "POST", "http://api.local/v1/pay", "application/json", `{"id":"2"}`, nil)
	st.appendConsumed(m2)
	req2 := mkDiffReq("POST", "http://api.local/v1/pay", "application/json", `{"id":"2"}`, nil)
	if !h.hasConsumedExactMatch(ctx, req2, liveDestination(ctx, req2), st, newStrictSieve(req2, n), n, nil) {
		t.Fatal("expected hit in view 2")
	}
	// Simulate an older goroutine reading viewGen=1.
	st.mu.Lock()
	st.viewGen = 1
	st.consumed = []*models.Mock{m1}
	st.mu.Unlock()
	if !h.hasConsumedExactMatch(ctx, req1, liveDestination(ctx, req1), st, sieve, n, nil) {
		t.Fatal("older view goroutine should still verify accurately via fallback")
	}
	holder.mu.Lock()
	if cur := holder.states[""]; cur == nil || cur.viewGen != 2 {
		holder.mu.Unlock()
		t.Fatalf("older viewGen clobbered newer viewGen=2: %+v", cur)
	}
	holder.mu.Unlock()
}

// TestExactSetHolder_RestageAndFallbackGuards verifies:
// - partial (!coversDisk) snapshot invalidates on StagingGeneration bump
// - concurrent restage during armWhenRestaged does not drop the hook
// - visitName != m.Name marks rawFallbackPaths even after seen[m.Name]
func TestExactSetHolder_RestageAndFallbackGuards(t *testing.T) {
	h := New(zap.NewNop()).(*HTTP)
	n := h.newStrictNoise(nil, nil, nil)
	ctx := context.Background()

	t.Run("partial_snapshot_checks_stageGen_on_lookup", func(t *testing.T) {
		st := &residentOnlyExactStore{
			mockMemDb: &mockMemDb{},
			recSetGen: 1,
			stageGen:  1,
			staged: []*models.Mock{
				mkDiffMock("r1", "POST", "http://api.local/v1/items", "application/json", `{"id":"a"}`, nil),
			},
		}
		miss := mkDiffReq("POST", "http://api.local/v1/items", "application/json", `{"id":"b"}`, nil)
		if h.hasExactCallElsewhereInSet(ctx, miss, liveDestination(ctx, miss), st, n) {
			t.Fatal("unexpected hit before stageGen bump")
		}
		// Bump stageGen and add matching mock WITHOUT firing restage callback:
		// lookupSnapLocked must still notice stageGen mismatch on partial snap.
		st.mu.Lock()
		st.stageGen = 2
		st.staged = append(st.staged, mkDiffMock("r2", "POST", "http://api.local/v1/items", "application/json", `{"id":"b"}`, nil))
		st.mu.Unlock()
		if !h.hasExactCallElsewhereInSet(ctx, miss, liveDestination(ctx, miss), st, n) {
			t.Fatal("expected hit after partial snapshot stageGen bumped")
		}
	})

	t.Run("req_cachedExactFingerprint_reuses_hash", func(t *testing.T) {
		r := mkDiffReq("POST", "http://api.local/v1/fp", "application/json", `{"k":"v"}`, nil)
		fp1, ok1 := r.cachedExactFingerprint(n)
		fp2, ok2 := r.cachedExactFingerprint(n)
		if !ok1 || !ok2 || fp1 != fp2 {
			t.Fatalf("cachedExactFingerprint mismatch: (%x,%v) vs (%x,%v)", fp1, ok1, fp2, ok2)
		}
		if !r.exactFPSet {
			t.Fatal("expected exactFPSet to be true after caching")
		}
	})

	t.Run("visitName_mismatch_after_seen_marks_route_fallback", func(t *testing.T) {
		st := newConsumedTestStore(true)
		m1 := mkDiffMock("dup-name", "POST", "http://api.local/v1/dup", "application/json", `{"id":"first"}`, nil)
		m2 := mkDiffMock("dup-name", "POST", "http://api.local/v1/dup", "application/json", `{"id":"second"}`, nil)
		custom := &visitNameMismatchStore{
			consumedTestStore: st,
			entries: []struct {
				visitName string
				mock      *models.Mock
			}{
				{visitName: "dup-name", mock: m1},
				{visitName: "disk-alias", mock: m2},
			},
		}
		_, snap, ok := h.getOrBuildExactSetSnapshotForNoise(custom, n, "")
		if !ok || snap == nil {
			t.Fatal("expected snapshot")
		}
		if _, hasFB := snap.rawFallbackPaths["POST\x00v1/dup"]; !hasFB {
			t.Fatalf("expected rawFallbackPaths to contain POST\\x00v1/dup when second mock had visitName != m.Name, got %v", snap.rawFallbackPaths)
		}
	})

	t.Run("armWhenRestaged_concurrent_fire_rearms_hook", func(t *testing.T) {
		st := &syncFireRestageStore{
			mockMemDb: &mockMemDb{},
			recSetGen: 1,
		}
		holder := &exactSetHolder{
			snapGen: 1,
			snap:    &exactSetSnapshot{gen: 1, coversDisk: true},
			hooked:  true,
		}
		holder.armWhenRestaged(st)
		if st.registrations < 2 {
			t.Fatalf("expected armWhenRestaged to re-arm after fire-during-arm, got %d registrations", st.registrations)
		}
		// Now bump recSetGen and fire the re-armed hook: holder must clear!
		st.recSetGen = 2
		st.lastFn()
		holder.mu.Lock()
		cleared := holder.snap == nil && !holder.hooked
		holder.mu.Unlock()
		if !cleared {
			t.Fatal("re-armed hook did not clear holder after recSetGen changed")
		}
	})
}

type visitNameMismatchStore struct {
	*consumedTestStore
	entries []struct {
		visitName string
		mock      *models.Mock
	}
}

func (s *visitNameMismatchStore) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	for _, e := range s.entries {
		mc := e.mock
		if !visit(e.visitName, func() (*models.Mock, error) { return mc, nil }) {
			break
		}
	}
	return true, nil
}

type syncFireRestageStore struct {
	*mockMemDb
	recSetGen     uint64
	registrations int
	lastFn        func()
}

func (s *syncFireRestageStore) RecordedSetGen() uint64 { return s.recSetGen }
func (s *syncFireRestageStore) WhenRestaged(_ any, fn func()) {
	s.registrations++
	s.lastFn = fn
	if s.registrations == 1 {
		// Fire immediately while armWhenRestaged is still inArm.
		fn()
	}
}
