package http_test

import (
	"context"
	"crypto/md5"
	"fmt"
	"net/http"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func appStartCollUUID(n int) string {
	h := fmt.Sprintf("%x", md5.Sum([]byte(fmt.Sprintf("startcoll-%d", n))))
	b := []byte(h)
	b[12] = '4'
	b[16] = 'a'
	s := string(b)
	return fmt.Sprintf("%s-%s-%s-%s-%s", s[:8], s[8:12], s[12:16], s[16:20], s[20:])
}

func mkAppStartCollHTTPMock(name, body, respBody string, ts time.Time) *models.Mock {
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type": "Http",
			},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://127.0.0.1:8097/own/find",
				Header: map[string]string{
					"Host":         "127.0.0.1:8097",
					"Content-Type": "application/json",
				},
				Body: body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       respBody,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
	}
	m.TestModeInfo.IsFiltered = true
	return m
}

func TestHTTP_AppStartCollidingCounter_StrictFourRules(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	ctx := context.Background()
	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	w1Start := base.Add(10 * time.Minute)
	w1End := w1Start.Add(time.Minute)

	makeBody := func(callNo, cust string) string {
		return fmt.Sprintf(`{"call_no":%q,"customer":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-30"},{"field":"status","op":"eq","value":"open"}]}`, callNo, cust)
	}
	hdrs := http.Header{
		"Host":         {"127.0.0.1:8097"},
		"Content-Type": {"application/json"},
	}

	newMM := func(t *testing.T, mocks []*models.Mock, afterFirstTest bool) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedStartupCutoff(w1Start)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: w1Start, End: w1End},
		})
		var names []string
		for _, m := range mocks {
			names = append(names, m.Name)
		}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range mocks {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(mocks, nil, models.BaseTime, w1End.Add(time.Hour))
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return base, true })
		mm.ServeExactBackground(models.RecordedWithS12Routing, names, nil)
		if afterFirstTest {
			mm.ServeExactTest("test-1", nil)
			mm.ReleaseExactTest("test-1", w1End.Add(time.Hour))
		}
		return mm
	}

	cust1 := appStartCollUUID(1)
	cust2 := appStartCollUUID(2)
	custStranger := appStartCollUUID(999)

	t.Run("own_row_served_before_first_test", func(t *testing.T) {
		m1 := mkAppStartCollHTTPMock("start-c1", makeBody("req-603000001", cust1), "own-1", base.Add(time.Millisecond))
		m2 := mkAppStartCollHTTPMock("start-c2", makeBody("req-603000002", cust2), "own-2", base.Add(2*time.Millisecond))
		mm := newMM(t, []*models.Mock{m1, m2}, false)

		ok, got, miss, _, err := httpparser.MatchForWindowTest(ctx, "POST", "http://127.0.0.1:8097/own/find", hdrs, []byte(makeBody("req-603000002", cust1)), mm, mm, nil, false, true)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !ok || got == nil {
			t.Fatalf("expected own row start-c1 to be served before first test, got refused (%s)", miss)
		}
		if got.Name != "start-c1" || got.Spec.HTTPResp.Body != "own-1" {
			t.Fatalf("served %s (%q), want start-c1 (own-1)", got.Name, got.Spec.HTTPResp.Body)
		}
	})

	t.Run("two_candidates_refused_before_first_test", func(t *testing.T) {
		m1a := mkAppStartCollHTTPMock("start-c1-a", makeBody("req-603000001", cust1), "own-1a", base.Add(time.Millisecond))
		m1b := mkAppStartCollHTTPMock("start-c1-b", makeBody("req-603000002", cust1), "own-1b", base.Add(2*time.Millisecond))
		m2 := mkAppStartCollHTTPMock("start-c2", makeBody("req-603000003", cust2), "own-2", base.Add(3*time.Millisecond))
		mm := newMM(t, []*models.Mock{m1a, m1b, m2}, false)

		ok, got, _, _, err := httpparser.MatchForWindowTest(ctx, "POST", "http://127.0.0.1:8097/own/find", hdrs, []byte(makeBody("req-603000003", cust1)), mm, mm, nil, false, true)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ok && got != nil {
			t.Fatalf("expected refusal when two candidates agree on WHO and differ only in colliding call_no, got %s", got.Name)
		}
	})

	t.Run("who_differs_refused_before_first_test", func(t *testing.T) {
		makeBodyStatus := func(callNo, cust, status string) string {
			return fmt.Sprintf(`{"call_no":%q,"customer":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-30"},{"field":"status","op":"eq","value":%q}]}`, callNo, cust, status)
		}
		m1 := mkAppStartCollHTTPMock("start-c1-closed", makeBodyStatus("req-603000001", cust1, "closed"), "own-1", base.Add(time.Millisecond))
		m2 := mkAppStartCollHTTPMock("start-c2-open", makeBodyStatus("req-603000002", cust2, "open"), "own-2", base.Add(2*time.Millisecond))
		mm := newMM(t, []*models.Mock{m1, m2}, false)

		ok, got, _, _, err := httpparser.MatchForWindowTest(ctx, "POST", "http://127.0.0.1:8097/own/find", hdrs, []byte(makeBodyStatus("req-603000002", cust1, "open")), mm, mm, nil, false, true)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ok && got != nil {
			t.Fatalf("expected refusal when WHO customer differs, got %s", got.Name)
		}
		_ = custStranger
	})

	t.Run("same_call_after_first_test_refused", func(t *testing.T) {
		m1 := mkAppStartCollHTTPMock("start-c1", makeBody("req-603000001", cust1), "own-1", base.Add(time.Millisecond))
		m2 := mkAppStartCollHTTPMock("start-c2", makeBody("req-603000002", cust2), "own-2", base.Add(2*time.Millisecond))
		mm := newMM(t, []*models.Mock{m1, m2}, true)

		ok, got, _, _, err := httpparser.MatchForWindowTest(ctx, "POST", "http://127.0.0.1:8097/own/find", hdrs, []byte(makeBody("req-603000002", cust1)), mm, mm, nil, false, true)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ok && got != nil {
			t.Fatalf("expected refusal after first test started, got %s", got.Name)
		}
	})
}
