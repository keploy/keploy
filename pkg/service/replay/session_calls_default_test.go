package replay

import (
	"context"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

func sessionCallHTTPMock(name, method, host, path string, at time.Time, stated bool) *models.Mock {
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(5 * time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: models.Method(method),
				URL:    "http://" + host + path,
				Header: map[string]string{"Host": host},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       `{"access_token":"tok-1"}`,
			},
		},
	}
	if stated {
		m.Spec.Metadata = map[string]string{
			"type":                     models.HTTPClient,
			models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
		}
	}
	m.DeriveLifetime()
	return m
}

// In default mode (KEPLOY_PROVEN unset), a keploy.yaml sessionCalls rule
// shares a covered HTTP/HTTP2 recording even when another test recorded it
// (for example a lazy once-per-process POST /oauth/token recorded inside
// test-1 while only test-2 runs). The recording moves out of test-1's owned
// list into p.pool and stays in p.pool across promoteSyncStartupPool, for
// exact, pathPrefix, and method-less rules alike. Under KEPLOY_PROVEN=1,
// another test's recording remains owned by that test.
func TestDefaultSessionCallsLiftsOtherTestRecordingIntoPool(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		rule   models.SessionCallRule
		stated bool
	}{
		{
			name:   "exact_post_rule_stated",
			rule:   models.SessionCallRule{Host: "auth", Method: "POST", PathPrefix: "/oauth/token"},
			stated: true,
		},
		{
			name:   "prefix_post_rule_stated",
			rule:   models.SessionCallRule{Host: "auth", Method: "POST", PathPrefix: "/oauth"},
			stated: true,
		},
		{
			name:   "methodless_rule_stated",
			rule:   models.SessionCallRule{Host: "auth", PathPrefix: "/oauth/token"},
			stated: true,
		},
		{
			name:   "pre_tag_unstated_post",
			rule:   models.SessionCallRule{Host: "auth", Method: "POST", PathPrefix: "/oauth/token"},
			stated: false,
		},
	}
	for _, tc := range cases {
		t.Run("default/"+tc.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, "")
			t.Cleanup(func() { models.SetSessionCalls(nil) })
			models.SetSessionCalls([]models.SessionCallRule{tc.rule})

			token := sessionCallHTTPMock("mock-token", "POST", "auth", "/oauth/token", base.Add(2*time.Second), tc.stated)
			order := sessionCallHTTPMock("mock-order", "GET", "api", "/orders", base.Add(5*time.Second), true)
			mappings := map[string][]models.MockEntry{
				"test-1": {{Name: "mock-token", Kind: string(models.HTTP)}},
				"test-2": {{Name: "mock-order", Kind: string(models.HTTP)}},
			}
			p := newExactPlan(mappings, nil, []*models.Mock{token, order})
			if len(p.owned["test-1"]) != 0 {
				t.Fatalf("test-1 still owns declared sessionCall mock: %v", p.owned["test-1"])
			}
			if want := []string{"mock-order"}; !reflect.DeepEqual(p.owned["test-2"], want) {
				t.Fatalf("test-2 owned = %v, want %v", p.owned["test-2"], want)
			}
			if !slices.Contains(p.pool, "mock-token") {
				t.Fatalf("pool = %v, want mock-token lifted into pool", p.pool)
			}
			// promoteSyncStartupPool must keep prefix/method-less sessionCalls
			// mocks in p.pool rather than demoting them into single-use worker.
			tcs := []*models.TestCase{
				{Name: "test-1", HTTPReq: models.HTTPReq{Timestamp: base.Add(3 * time.Second)}, HTTPResp: models.HTTPResp{Timestamp: base.Add(4 * time.Second)}},
				{Name: "test-2", HTTPReq: models.HTTPReq{Timestamp: base.Add(5 * time.Second)}, HTTPResp: models.HTTPResp{Timestamp: base.Add(6 * time.Second)}},
			}
			p.promoteSyncStartupPool(base.Add(3*time.Second), tcs, []string{"mock-token"}, nil, []*models.Mock{token, order})
			if !slices.Contains(p.pool, "mock-token") {
				t.Fatalf("promoteSyncStartupPool moved sessionCall mock-token out of pool: pool=%v worker=%+v", p.pool, p.worker)
			}
		})
	}

	t.Run("proven_on/keeps_other_test_owner", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		t.Cleanup(func() { models.SetSessionCalls(nil) })
		models.SetSessionCalls([]models.SessionCallRule{{Host: "auth", Method: "POST", PathPrefix: "/oauth/token"}})

		token := sessionCallHTTPMock("mock-token", "POST", "auth", "/oauth/token", base.Add(2*time.Second), true)
		order := sessionCallHTTPMock("mock-order", "GET", "api", "/orders", base.Add(5*time.Second), true)
		mappings := map[string][]models.MockEntry{
			"test-1": {{Name: "mock-token", Kind: string(models.HTTP)}},
			"test-2": {{Name: "mock-order", Kind: string(models.HTTP)}},
		}
		p := newExactPlan(mappings, nil, []*models.Mock{token, order})
		if want := []string{"mock-token"}; !reflect.DeepEqual(p.owned["test-1"], want) {
			t.Fatalf("KEPLOY_PROVEN=1 test-1 owned = %v, want %v", p.owned["test-1"], want)
		}
		if slices.Contains(p.pool, "mock-token") {
			t.Fatalf("KEPLOY_PROVEN=1 leaked test-1's recording into pool: %v", p.pool)
		}
	})
}

type streamReleaseInstr struct {
	*prInstr
	mu     sync.Mutex
	events []string
}

func (s *streamReleaseInstr) UpdateMockParams(ctx context.Context, p models.MockFilterParams) error {
	if ex := p.Exact; ex != nil && !ex.Stage {
		s.mu.Lock()
		if ex.Test != "" {
			if ex.PreSend {
				s.events = append(s.events, "open-presend:"+ex.Test)
			} else {
				s.events = append(s.events, "open:"+ex.Test)
			}
		} else {
			s.events = append(s.events, "pool")
		}
		s.mu.Unlock()
	}
	return s.prInstr.UpdateMockParams(ctx, p)
}

func (s *streamReleaseInstr) ReleaseExactTest(_ context.Context, testName string, _ time.Time) error {
	s.mu.Lock()
	s.events = append(s.events, "release:"+testName)
	s.mu.Unlock()
	return nil
}

// A deferred streaming test case (SSE / NDJSON) opens its exact test view with
// PreSend=true just like the main loop, so the streaming loop must call
// releaseExactTestBeforeSend before simulate. Without it, every call made by
// the streaming test stays gated behind the pre-send pool and misses.
func TestStreamingTestReleasesPreSendGateBeforeSend(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	h := newPartialRunHarness(t, 2, 0)
	base := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	for i, tc := range h.cases {
		tc.HTTPReq.Timestamp = base.Add(time.Duration(i) * time.Second)
		tc.HTTPResp.Timestamp = tc.HTTPReq.Timestamp.Add(100 * time.Millisecond)
	}
	sse := h.cases[1] // test-2
	sse.HTTPResp.Header = map[string]string{"Content-Type": "text/event-stream"}
	sse.HTTPResp.Body = "data: one\n\ndata: two\n\n"

	rec := &streamReleaseInstr{prInstr: h.instr}
	h.replayer.instrumentation = rec

	if status := h.run(t); status != models.TestSetStatusPassed {
		t.Fatalf("status = %q; want PASSED", status)
	}
	rec.mu.Lock()
	events := append([]string(nil), rec.events...)
	rec.mu.Unlock()
	openIdx := slices.Index(events, "open-presend:test-2")
	relIdx := slices.Index(events, "release:test-2")
	if openIdx < 0 || relIdx < 0 || relIdx <= openIdx {
		t.Fatalf("streaming test-2 must open with PreSend and release before pool close: events=%v", events)
	}
	if poolAfter := slices.Index(events[relIdx+1:], "pool"); poolAfter < 0 {
		t.Fatalf("streaming test-2 release must precede closing back to pool: events=%v", events)
	}
}

// Slim mocks loaded from mocks.yaml have their request payload dropped by
// LeavePayloadOnDiskForOverlap before newExactPlan runs. CoveredBySessionCall
// and ServedAsSessionCall must still recognize exact, prefix, and method-less
// sessionCalls rules from the retained HTTP metadata on disk.
func TestDefaultSessionCallsLiftsOnDiskMockIntoPool(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		rule models.SessionCallRule
	}{
		{name: "exact", rule: models.SessionCallRule{Host: "127.0.0.1:19090", Method: "POST", PathPrefix: "/oauth/token"}},
		{name: "prefix", rule: models.SessionCallRule{Host: "127.0.0.1:19090", Method: "POST", PathPrefix: "/oauth"}},
		{name: "methodless", rule: models.SessionCallRule{Host: "127.0.0.1:19090", PathPrefix: "/oauth/token"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, "")
			t.Cleanup(func() { models.SetSessionCalls(nil) })
			models.SetSessionCalls([]models.SessionCallRule{tc.rule})

			token := sessionCallHTTPMock("mock-0", "POST", "127.0.0.1:19090", "/oauth/token", base.Add(2*time.Second), true)
			order := sessionCallHTTPMock("mock-1", "GET", "127.0.0.1:19090", "/orders", base.Add(5*time.Second), true)
			token.LeavePayloadOnDiskForOverlap(nil, models.PayloadAt{Name: "mock-0"}, false)
			order.LeavePayloadOnDiskForOverlap(nil, models.PayloadAt{Name: "mock-1"}, false)
			if token.Spec.HTTPReq != nil {
				t.Fatalf("precondition: expected LeavePayloadOnDiskForOverlap to wipe Spec.HTTPReq")
			}
			if !token.CoveredBySessionCall() {
				t.Fatalf("on-disk mock lost CoveredBySessionCall() after LeavePayloadOnDiskForOverlap")
			}
			mappings := map[string][]models.MockEntry{
				"test-1": {{Name: "mock-0", Kind: string(models.HTTP)}},
				"test-2": {{Name: "mock-1", Kind: string(models.HTTP)}},
			}
			p := newExactPlan(mappings, nil, []*models.Mock{token, order})
			if len(p.owned["test-1"]) != 0 {
				t.Fatalf("test-1 still owns on-disk sessionCall mock: %v", p.owned["test-1"])
			}
			if !slices.Contains(p.pool, "mock-0") {
				t.Fatalf("pool = %v, want on-disk mock-0 lifted into pool", p.pool)
			}
		})
	}
}
