package http

import (
	"bytes"
	"context"
	"fmt"
	nethttp "net/http"
	"net/url"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func setHTTPTestMockHost(m *models.Mock, host string) *models.Mock {
	m.Spec.Metadata["destAddr"] = host
	m.Spec.HTTPReq.Header["Host"] = host
	return m
}

func invokeHTTPTestMatch(
	t *testing.T,
	h *HTTP,
	db *learnWordTestDB,
	method, rawURL, body string,
	detect, strict bool,
) (*models.Mock, bool) {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", rawURL, err)
	}
	hdr := nethttp.Header{
		"Host":         {u.Host},
		"Content-Type": {"application/json"},
	}
	in := &req{
		method: method,
		url:    u,
		header: hdr,
		body:   bytes.Clone([]byte(body)),
	}
	ownFn := func(m *models.Mock) bool { return db.OwnedByOpenTest(m) }
	ctx := context.WithValue(context.Background(), ownedKey{}, ownFn)
	ctx = context.WithValue(ctx, storeKey{}, db)
	var how servedAs
	ok, served, _, matchErr := h.matchServing(ctx, &how, in, db, db, nil, nil, nil, true, detect, strict, true, true)
	if matchErr != nil {
		t.Fatalf("matchServing: %v", matchErr)
	}
	return served, ok
}

// TestHTTP_LearnPick_R2Regressions_1653_3 proves the two R2 blockers found on
// ba0190d43c18 (RED on ba0190d43c18, must be GREEN on R3):
// B1: >64-mock overflow fallback slices
//
//	  idx.routeMocks[0..3] and omits destination host from routeKey, dropping
//	  the sole Pause-2 mock and failing to learn on a second host.
//	- B2 (step (b) reads-only Step b): isHTTPReadOrStatusLookup marks
//	  exclusive POST/PUT/DELETE writes as Reusable solely because their 200
//	  response starts with '[' or contains `"rows"`, borrowing them across tests.
func TestHTTP_LearnPick_R2Regressions_1653_3(t *testing.T) {
	t.Run("B1a_NarrowRoute_DoesNotDropPresentPauseMockAfterIndex3", func(t *testing.T) {
		t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{Start: t0, End: t0.Add(10 * time.Second)},
			{Start: t0.Add(200 * time.Second), End: t0.Add(210 * time.Second)},
		}
		allMocks := make([]*models.Mock, 0, 70)
		for i := 0; i < 69; i++ {
			ts := t0.Add(20*time.Second + time.Duration(i)*time.Second)
			mk := makeLearnWordMock(
				fmt.Sprintf("p1-mock-%02d", i), i+1,
				fmt.Sprintf(`{"env":"prod","region":"oldzone%02d"}`, i),
				fmt.Sprintf(`{"ok":true,"idx":%d}`, i),
				ts, false, nil, "",
			)
			mk.TestModeInfo.Lifetime = models.LifetimePerTest
			mk.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
			allMocks = append(allMocks, mk)
		}
		m69 := makeLearnWordMock(
			"p2-mock-69", 70,
			`{"env":"prod","region":"oldzone69"}`,
			`{"ok":true,"idx":69}`,
			t0.Add(220*time.Second), false, nil, "",
		)
		m69.TestModeInfo.Lifetime = models.LifetimePerTest
		m69.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		allMocks = append(allMocks, m69)

		// Present pause = Pause 2 (reached=4 -> pause after test-2).
		db := newLearnWordTestDB(false, true, 4, t0.Add(225*time.Second), allMocks, nil, windows, nil)
		curP, sched, hasP := integrations.CurrentPauseIndex(db)
		p0Idx, _ := integrations.RecordingPauseIndex(sched, allMocks[0])
		p69Idx, _ := integrations.RecordingPauseIndex(sched, m69)
		if !hasP || curP != 2 || p0Idx != 1 || p69Idx != 2 {
			t.Fatalf("pause setup mismatch: cur=%d(has=%v) p0=%d p69=%d", curP, hasP, p0Idx, p69Idx)
		}

		h := &HTTP{Logger: zap.NewNop()}
		served, ok := invokeHTTPTestMatch(t, h, db, nethttp.MethodPost, "http://127.0.0.1:8097/orders", `{"env":"prod","region":"freshzone"}`, true, false)
		if !ok || served == nil || served.Name != "p2-mock-69" {
			got := ""
			if served != nil {
				got = served.Name
			}
			t.Fatalf("B1a: expected sole Pause-2 mock p2-mock-69 learned & served, got ok=%v served=%q savedNoise=%v", ok, got, db.savedNoise)
		}
		assertOnlyLearnedFieldAndStamp(t, db, "p2-mock-69", "body.region")
	})

	t.Run("B1b_NarrowRoute_DoesNotDropSecondHostLearning", func(t *testing.T) {
		t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{Start: t0, End: t0.Add(10 * time.Second)},
		}
		allMocks := make([]*models.Mock, 0, 71)
		for i := 0; i < 70; i++ {
			allMocks = append(allMocks, setHTTPTestMockHost(makeHTTPMayServeMock(
				fmt.Sprintf("svca-%02d", i), i+1, nethttp.MethodPost,
				"http://svc-a:8097/orders", "application/json",
				fmt.Sprintf(`{"env":"prod","region":"east%02d"}`, i), `{"svc":"a"}`,
				t0.Add(20*time.Second+time.Duration(i)*time.Second), false, httpMayServeMaskMode{}, nil,
			), "svc-a:8097"))
		}
		allMocks = append(allMocks, setHTTPTestMockHost(makeHTTPMayServeMock(
			"svcb-00", 71, nethttp.MethodPost,
			"http://svc-b:8097/orders", "application/json",
			`{"env":"prod","region":"west"}`, `{"svc":"b"}`,
			t0.Add(100*time.Second), false, httpMayServeMaskMode{}, nil,
		), "svc-b:8097"))

		// Present pause = Pause 1 (reached=2 -> pause after test-1).
		db := newLearnWordTestDB(false, true, 2, t0.Add(105*time.Second), allMocks, nil, windows, nil)
		h := &HTTP{Logger: zap.NewNop()}
		served, ok := invokeHTTPTestMatch(t, h, db, nethttp.MethodPost, "http://svc-b:8097/orders", `{"env":"prod","region":"north"}`, true, false)
		if !ok || served == nil || served.Name != "svcb-00" {
			got := ""
			if served != nil {
				got = served.Name
			}
			t.Fatalf("B1b: expected svcb-00 served, got ok=%v served=%q", ok, got)
		}
		assertOnlyLearnedFieldAndStamp(t, db, "svcb-00", "body.region")
	})

	t.Run("B2_StepB_NeverBorrowsExclusiveWritesReturningArrayOrRows", func(t *testing.T) {
		t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{Start: t0, End: t0.Add(10 * time.Second)},
			{Start: t0.Add(20 * time.Second), End: t0.Add(30 * time.Second)},
		}
		cases := []struct {
			name, method, path, reqBody, respBody string
			wantBorrowed                          bool
		}{
			{"post_orders_array200_must_refuse", nethttp.MethodPost, "/orders", `{"sku":"book","qty":1}`, `[{"orderId":"ord-1","created":true}]`, false},
			{"post_orders_rows200_must_refuse", nethttp.MethodPost, "/orders", `{"sku":"book","qty":1}`, `{"rows":[{"orderId":"ord-1","created":true}]}`, false},
			{"delete_orders_rows200_must_refuse", nethttp.MethodDelete, "/orders", `{"ids":["x1"]}`, `{"rows":[{"deleted":"x1"}]}`, false},
			{"put_orders_array200_must_refuse", nethttp.MethodPut, "/orders", `{"id":"x1","qty":2}`, `[{"updated":true}]`, false},
			{"post_orders_status_write_must_refuse", nethttp.MethodPost, "/orders/status", `{"order_id":"ord-1","status":"cancelled"}`, `{"updated":true}`, false},
			{"post_orders_search_read_may_borrow", nethttp.MethodPost, "/orders/search", `{"status":"open"}`, `{"rows":[{"id":"ord-1"}]}`, true},
		}
		for _, tc := range cases {
			m1 := makeHTTPMayServeMock(
				"test1-call", 1, tc.method,
				"http://127.0.0.1:8097"+tc.path, "application/json",
				tc.reqBody, tc.respBody,
				t0.Add(2*time.Second), true, httpMayServeMaskMode{}, nil,
			)
			m2Health := makeHTTPMayServeMock(
				"test2-health", 2, nethttp.MethodGet,
				"http://127.0.0.1:8097/health", "application/json",
				"", `{"ok":true}`,
				t0.Add(22*time.Second), true, httpMayServeMaskMode{}, nil,
			)
			for _, mode := range []struct {
				label          string
				detect, strict bool
			}{
				{"detect", true, false},
				{"strict", false, true},
			} {
				db := newLearnWordTestDB(true, true, 3, t0.Add(25*time.Second), []*models.Mock{m2Health}, []*models.Mock{m1}, windows, nil)
				h := &HTTP{Logger: zap.NewNop()}
				served, ok := invokeHTTPTestMatch(t, h, db, tc.method, "http://127.0.0.1:8097"+tc.path, tc.reqBody, mode.detect, mode.strict)
				if tc.wantBorrowed {
					if !ok || served == nil || served.Name != "test1-call" {
						t.Errorf("%s (%s): expected read-only lookup borrowed via Step (b), got ok=%v served=%v", tc.name, mode.label, ok, served)
					}
					if db.IsRecordingUsed(m1) || len(db.savedNoise) > 0 {
						t.Errorf("%s (%s): Step (b) borrow must not consume or learn marks (used=%v noise=%v)", tc.name, mode.label, db.IsRecordingUsed(m1), db.savedNoise)
					}
				} else if ok || served != nil {
					t.Errorf("%s (%s): Test 2 borrowed Test 1's exclusive %s %s write via Step (b) (used=%v)", tc.name, mode.label, tc.method, tc.path, db.IsRecordingUsed(m1))
				}
			}
		}
	})
}
