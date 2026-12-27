package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func sendDynamicRawHTTPWithDeadline(t *testing.T, h integrations.Integrations, mm integrations.MockMemDb, raw []byte, d time.Duration) (int, string, error) {
	t.Helper()
	app, agent := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(ctx, agent, &models.ConditionalDstCfg{}, mm, models.OutgoingOptions{})
		_ = agent.Close()
	}()
	go func() {
		_, _ = app.Write(raw)
	}()
	type res struct {
		status int
		body   string
		err    error
	}
	ch := make(chan res, 1)
	go func() {
		resp, err := http.ReadResponse(bufio.NewReader(app), nil)
		if err != nil {
			ch <- res{err: err}
			return
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		ch <- res{status: resp.StatusCode, body: string(b)}
	}()
	select {
	case r := <-ch:
		_ = app.Close()
		mockErr := <-done
		if r.err != nil {
			return 0, "", fmt.Errorf("read response: %w (mockOutgoing: %v)", r.err, mockErr)
		}
		return r.status, r.body, nil
	case <-ctx.Done():
		_ = app.Close()
		_ = agent.Close()
		mockErr := <-done
		return 0, "", fmt.Errorf("deadline exceeded (%v) -- endless loop/spin (mockOutgoing: %v)", d, mockErr)
	}
}

func TestHTTP_OwnerFilter_SpentRepeatLoop_TwoSecondDeadline(t *testing.T) {
	t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	uuidA := "11111111-1111-4111-8111-111111111111"
	uuidB := "22222222-2222-4222-8222-222222222222"

	mkWrite := func(name, userID, at, resp string, ts time.Time, perTest bool) *models.Mock {
		body := fmt.Sprintf(`{"userId":%q,"at":%q}`, userID, at)
		m := makeDynHTTPMock(name, http.MethodPost, "api.local", "/events", "application/json", body, resp, ts)
		m.TestModeInfo.IsFiltered = perTest
		if perTest {
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		} else {
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		}
		m.TestModeInfo.LifetimeDerived = true
		return m
	}

	mkPIIMask := func(ts time.Time) *models.Mock {
		m := makeDynHTTPMock("pii-mask", http.MethodGet, "api.local", "/me", "", "", `{"email":"REDACTED_EMAIL"}`, ts)
		m.Spec.Metadata["keployPII"] = "v1:hmac-sha256:test"
		m.Spec.Metadata["keployPIIFields"] = "email: response.body"
		m.TestModeInfo.IsFiltered = true
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.LifetimeDerived = true
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		return m
	}

	// Between tests (gap, pause 1) with spend-once LifetimePerTest receipt-only
	// writes A1, B1, B2; live sends A, A, B, A within a strict 2-second deadline.
	t.Run("between_tests_gap_spend_once_receipt_AAB", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mT1 := makeDynHTTPMock("tc1-own", http.MethodGet, "api.local", "/t1", "", "", `{"t":1}`, t0.Add(1*time.Second))
		mT1.TestModeInfo.IsFiltered = true
		mT1.TestModeInfo.Lifetime = models.LifetimePerTest
		mT1.TestModeInfo.LifetimeDerived = true
		mT1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

		a1 := mkWrite("gap-a1", uuidA, "2026-12-27T10:00:05Z", `{"ok":true}`, t0.Add(5*time.Second), true)
		b1 := mkWrite("gap-b1", uuidB, "2026-12-27T10:00:06Z", `{"ok":true}`, t0.Add(6*time.Second), true)
		b2 := mkWrite("gap-b2", uuidB, "2026-12-27T10:00:07Z", `{"ok":true}`, t0.Add(7*time.Second), true)
		gapMocks := []*models.Mock{a1, b1, b2}

		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(60 * time.Second), true })
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		wireRecordedAllForTest(mm, []*models.Mock{mT1, a1, b1, b2})
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: t0, End: t0.Add(3 * time.Second)},
			{TestCase: "tc-2", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		})
		mm.SetMocksWithWindow([]*models.Mock{mT1}, gapMocks, models.BaseTime, t0.Add(15*time.Second))
		mm.ServeExactTest("tc-1", []*models.Mock{mT1})
		mm.CloseActiveTestWindow()
		mm.ServeExactPool(models.PoolKeyNone, []string{a1.Name, b1.Name, b2.Name})

		calls := []struct {
			label    string
			uid      string
			at       string
			wantCode int
		}{
			{"A#1", uuidA, "2026-12-27T10:01:01Z", http.StatusOK},
			{"A#2", uuidA, "2026-12-27T10:01:02Z", http.StatusOK},
			{"B#1", uuidB, "2026-12-27T10:01:03Z", http.StatusOK},
			{"A#3_all_spent", uuidA, "2026-12-27T10:01:04Z", http.StatusBadGateway},
		}
		for _, c := range calls {
			body := fmt.Sprintf(`{"userId":%q,"at":%q}`, c.uid, c.at)
			st, resp, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/events", "application/json", body, nil), 2*time.Second)
			if err != nil {
				t.Fatalf("%s hung/failed: %v", c.label, err)
			}
			if st != c.wantCode {
				t.Fatalf("%s: status=%d want=%d body=%q", c.label, st, c.wantCode, resp)
			}
		}
	})

	// Open test after PII-masked answer (ExactMatchingSuppressed=true) with
	// worker-scope receipt-only writes A1, B1, B2; live sends A, A, B, A within 2s.
	t.Run("open_test_pii_suppressed_worker_receipt_AAB", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mMask := mkPIIMask(t0.Add(1 * time.Second))
		a1 := mkWrite("w-a1", uuidA, "2026-12-27T10:00:05Z", `{"ok":true}`, t0.Add(5*time.Second), true)
		b1 := mkWrite("w-b1", uuidB, "2026-12-27T10:00:06Z", `{"ok":true}`, t0.Add(6*time.Second), true)
		b2 := mkWrite("w-b2", uuidB, "2026-12-27T10:00:07Z", `{"ok":true}`, t0.Add(7*time.Second), true)
		workerMocks := []*models.Mock{a1, b1, b2}

		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(60 * time.Second), true })
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		wireRecordedAllForTest(mm, []*models.Mock{mMask, a1, b1, b2})
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: t0, End: t0.Add(3 * time.Second)},
			{TestCase: "tc-2", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		})
		mm.SetMocksWithWindow([]*models.Mock{mMask}, workerMocks, models.BaseTime, t0.Add(15*time.Second))
		mm.ServeExactWorker([]string{a1.Name, b1.Name, b2.Name})
		mm.ServeExactPool(models.PoolKeyNone, []string{a1.Name, b1.Name, b2.Name})
		mm.ServeExactTest("tc-2", []*models.Mock{mMask})

		stM, _, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/me", "", "", nil), 2*time.Second)
		if err != nil || stM != http.StatusOK || !mm.ExactMatchingSuppressed() {
			t.Fatalf("masked serve failed: status=%d err=%v suppressed=%v", stM, err, mm.ExactMatchingSuppressed())
		}

		for _, c := range []struct {
			label string
			uid   string
			at    string
		}{
			{"A#1", uuidA, "2026-12-27T10:01:01Z"},
			{"A#2", uuidA, "2026-12-27T10:01:02Z"},
			{"B#1", uuidB, "2026-12-27T10:01:03Z"},
			{"A#3_all_spent", uuidA, "2026-12-27T10:01:04Z"},
		} {
			body := fmt.Sprintf(`{"userId":%q,"at":%q}`, c.uid, c.at)
			st, resp, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/events", "application/json", body, nil), 2*time.Second)
			if err != nil {
				t.Fatalf("%s hung/failed: %v", c.label, err)
			}
			if c.label != "A#3_all_spent" && st != http.StatusOK {
				t.Fatalf("%s: status=%d want=200 body=%q", c.label, st, resp)
			}
			if st != http.StatusOK && st != http.StatusBadGateway {
				t.Fatalf("%s: unexpected status=%d body=%q", c.label, st, resp)
			}
		}
	})

	// Reusable LifetimeSession receipt-only writes between tests still repeat
	// cleanly after exhaustion without hanging.
	t.Run("between_tests_gap_reusable_session_receipt_repeats", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mT1 := makeDynHTTPMock("tc1-own-sess", http.MethodGet, "api.local", "/t1", "", "", `{"t":1}`, t0.Add(1*time.Second))
		mT1.TestModeInfo.IsFiltered = true
		mT1.TestModeInfo.Lifetime = models.LifetimePerTest
		mT1.TestModeInfo.LifetimeDerived = true
		mT1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

		a1 := mkWrite("sess-a1", uuidA, "2026-12-27T10:00:05Z", `{"ok":true}`, t0.Add(5*time.Second), false)
		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(60 * time.Second), true })
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		wireRecordedAllForTest(mm, []*models.Mock{mT1, a1})
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: t0, End: t0.Add(3 * time.Second)},
			{TestCase: "tc-2", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		})
		mm.SetMocksWithWindow([]*models.Mock{mT1}, []*models.Mock{a1}, models.BaseTime, t0.Add(15*time.Second))
		mm.ServeExactTest("tc-1", []*models.Mock{mT1})
		mm.CloseActiveTestWindow()
		mm.ServeExactPool(models.PoolKeyNone, []string{a1.Name})

		for i := 1; i <= 3; i++ {
			body := fmt.Sprintf(`{"userId":%q,"at":"2026-12-27T10:01:%02dZ"}`, uuidA, i)
			st, resp, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/events", "application/json", body, nil), 2*time.Second)
			if err != nil || st != http.StatusOK || resp != `{"ok":true}` {
				t.Fatalf("call #%d: status=%d body=%q err=%v", i, st, resp, err)
			}
		}
	})
}

func TestHTTP_OpenTest_BackgroundDataFree_NewRequestID_Answered(t *testing.T) {
	t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name     string
		respBody string
		inQuery  bool
		wantCode int
	}{
		{name: "datafree_ok_body_request_id", respBody: `{"ok":true}`, inQuery: false, wantCode: http.StatusOK},
		{name: "datafree_empty_body_request_id", respBody: ``, inQuery: false, wantCode: http.StatusOK},
		{name: "datafree_ok_query_request_id", respBody: `{"ok":true}`, inQuery: true, wantCode: http.StatusOK},
		{name: "databearing_body_request_id_refused_r4", respBody: `{"lease_id":"lease-991","epoch":7}`, inQuery: false, wantCode: http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := httpint.New(zap.NewNop())
			mT1 := makeDynHTTPMock("hb-t1", http.MethodGet, "api.local", "/t1", "", "", `{"t":1}`, t0.Add(1*time.Second))
			mT2 := makeDynHTTPMock("hb-t2", http.MethodGet, "api.local", "/t2", "", "", `{"t":2}`, t0.Add(11*time.Second))
			for _, m := range []*models.Mock{mT1, mT2} {
				m.TestModeInfo.IsFiltered = true
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				m.TestModeInfo.LifetimeDerived = true
				m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
			}

			recPath := "/leases"
			recBody := `{"worker":"hb","request_id":"11111111-1111-4111-8111-111111111111"}`
			livePath := "/leases"
			liveBody := `{"worker":"hb","request_id":"99999999-9999-4999-8999-999999999999"}`
			if tc.inQuery {
				recPath = "/leases?worker=hb&request_id=11111111-1111-4111-8111-111111111111"
				recBody = `{"worker":"hb"}`
				livePath = "/leases?worker=hb&request_id=99999999-9999-4999-8999-999999999999"
				liveBody = `{"worker":"hb"}`
			}
			mHB := makeDynHTTPMock("hb-gap-1", http.MethodPost, "api.local", recPath, "application/json", recBody, tc.respBody, t0.Add(5*time.Second))
			if tc.inQuery {
				mHB.Spec.HTTPReq.URLParams = map[string]string{
					"worker":     "hb",
					"request_id": "11111111-1111-4111-8111-111111111111",
				}
			}
			mHB.TestModeInfo.IsFiltered = false
			mHB.TestModeInfo.Lifetime = models.LifetimeSession
			mHB.TestModeInfo.LifetimeDerived = true
			mHB.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession

			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(12 * time.Second), true })
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			wireRecordedAllForTest(mm, []*models.Mock{mT1, mHB, mT2})
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "tc-1", Start: t0, End: t0.Add(3 * time.Second)},
				{TestCase: "tc-2", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
			})
			mm.SetMocksWithWindow([]*models.Mock{mT2}, []*models.Mock{mHB}, models.BaseTime, t0.Add(15*time.Second))
			mm.ServeExactWorker([]string{mHB.Name})
			mm.ServeExactTest("tc-2", []*models.Mock{mT2})

			st, body, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", livePath, "application/json", liveBody, nil), 2*time.Second)
			if err != nil {
				t.Fatalf("call failed: %v", err)
			}
			if st != tc.wantCode {
				t.Fatalf("status=%d want=%d body=%q", st, tc.wantCode, body)
			}
		})
	}
}

type countingRecordedSetDB struct {
	*MockManager
	reqOnlyLoads atomic.Int64
	fullLoads    atomic.Int64
	kindLoads    atomic.Int64
}

func (c *countingRecordedSetDB) RangeAllRecordedSetRequestsOnly(_ integrations.MockMemDb, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return c.MockManager.RangeAllRecordedSetRequestsOnly(c.MockManager, func(name string, load func() (*models.Mock, error)) bool {
		return visit(name, func() (*models.Mock, error) {
			c.reqOnlyLoads.Add(1)
			return load()
		})
	})
}

func (c *countingRecordedSetDB) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return c.MockManager.RangeAllRecordedSet(func(name string, load func() (*models.Mock, error)) bool {
		return visit(name, func() (*models.Mock, error) {
			c.fullLoads.Add(1)
			return load()
		})
	})
}

func (c *countingRecordedSetDB) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return c.MockManager.RangeRecordedSet(kind, func(name string, load func() (*models.Mock, error)) bool {
		return visit(name, func() (*models.Mock, error) {
			c.kindLoads.Add(1)
			return load()
		})
	})
}

func (c *countingRecordedSetDB) HoldToRound(call integrations.CallRound) (integrations.MockMemDb, func() bool) {
	_, moved := c.MockManager.HoldToRound(call)
	return c, moved
}

func wireRecordedAllAndKindForTest(mm *MockManager, mocks []*models.Mock) {
	wireRecordedAllForTest(mm, mocks)
	mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range mocks {
			if m == nil || m.Kind != kind {
				continue
			}
			mc := m
			if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
				break
			}
		}
		return nil
	})
}

func TestHTTP_OutsideGapFreshCustomerID_ScansRecordedSetOncePerCall(t *testing.T) {
	t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const routeCount = 200
	const totalCount = 2000

	routeMocks := make([]*models.Mock, 0, routeCount)
	allMocks := make([]*models.Mock, 0, totalCount)
	names := make([]string, 0, routeCount)
	for i := 0; i < routeCount; i++ {
		uid := deterministicTestUUIDv4("fresh-memo-route", i+1)
		m := makeDynHTTPMock(fmt.Sprintf("acct-%04d", i), http.MethodGet, "api.local", "/account?customer_id="+uid, "", "", `{"customer":"ok"}`, t0.Add(time.Duration(i+1)*time.Millisecond))
		m.Spec.HTTPReq.URLParams = map[string]string{"customer_id": uid}
		m.TestModeInfo.IsFiltered = false
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.Consume = models.ConsumeReuse
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		routeMocks = append(routeMocks, m)
		allMocks = append(allMocks, m)
		names = append(names, m.Name)
	}
	for i := routeCount; i < totalCount; i++ {
		m := makeDynHTTPMock(fmt.Sprintf("other-%04d", i), http.MethodGet, "svc.local", fmt.Sprintf("/item/%d", i), "", "", `{"ok":true}`, t0.Add(time.Duration(i+1)*time.Millisecond))
		m.TestModeInfo.IsFiltered = true
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.LifetimeDerived = true
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		allMocks = append(allMocks, m)
	}

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(5 * time.Second), true })
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	wireRecordedAllAndKindForTest(mm, allMocks)
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "tc-1", Start: t0.Add(2 * time.Second), End: t0.Add(3 * time.Second)},
		{TestCase: "tc-2", Start: t0.Add(8 * time.Second), End: t0.Add(9 * time.Second)},
	})
	mm.SetMocksWithWindow(allMocks[routeCount:routeCount+1], routeMocks, models.BaseTime, t0.Add(10*time.Second))
	mm.ServeExactTest("tc-1", allMocks[routeCount:routeCount+1])
	mm.CloseActiveTestWindow()
	mm.ServeExactPool(models.PoolKeyNone, names)

	cdb := &countingRecordedSetDB{MockManager: mm}
	h := httpint.New(zap.NewNop())
	liveUID := deterministicTestUUIDv4("fresh-memo-live", 99999)
	st, body, err := sendDynamicRawHTTPWithDeadline(t, h, cdb, makeRawReq(http.MethodGet, "api.local", "/account?customer_id="+liveUID, "", "", nil), 2*time.Second)
	if err != nil {
		t.Fatalf("call failed: %v", err)
	}
	if st != http.StatusOK || body != `{"customer":"ok"}` {
		t.Fatalf("want 200 ok, got status=%d body=%q", st, body)
	}
	if full := cdb.fullLoads.Load(); full != 0 {
		t.Fatalf("must use RangeAllRecordedSetRequestsOnly, got %d full RangeAllRecordedSet loads", full)
	}
	loads1 := cdb.reqOnlyLoads.Load()
	if loads1 <= 0 || loads1 > 2*totalCount {
		t.Fatalf("expected 0 < loads <= %d (origin index + single query index build) for %d candidates, got %d loads", 2*totalCount, routeCount, loads1)
	}
	kind1 := cdb.kindLoads.Load()

	// Second call with a brand-new fresh customer_id must hit the per-set
	// query index with ZERO additional recorded-set loads.
	liveUID2 := deterministicTestUUIDv4("fresh-memo-live", 99998)
	st2, body2, err := sendDynamicRawHTTPWithDeadline(t, h, cdb, makeRawReq(http.MethodGet, "api.local", "/account?customer_id="+liveUID2, "", "", nil), 2*time.Second)
	if err != nil || st2 != http.StatusOK || body2 != `{"customer":"ok"}` {
		t.Fatalf("second fresh call failed: status=%d body=%q err=%v", st2, body2, err)
	}
	if full := cdb.fullLoads.Load(); full != 0 {
		t.Fatalf("second call triggered %d full RangeAllRecordedSet loads, want 0", full)
	}
	if loads2 := cdb.reqOnlyLoads.Load(); loads2 != loads1 {
		t.Fatalf("second fresh-id call must reuse per-set query index with 0 extra loads, got delta=%d (total=%d)", loads2-loads1, loads2)
	}
	if kind2 := cdb.kindLoads.Load(); kind2 != kind1 {
		t.Fatalf("second fresh-id call triggered %d extra kind loads, want 0", kind2-kind1)
	}
	t.Logf("FRESH_CUSTOMER_ID_MEMO candidates=%d set=%d call1ReqOnlyLoads=%d call2Delta=%d kindLoads=%d fullLoads=%d", routeCount, totalCount, loads1, cdb.reqOnlyLoads.Load()-loads1, kind1, cdb.fullLoads.Load())
}

func TestHTTP_OutsideGapFreshCustomerID_200PollsIn6000Recordings(t *testing.T) {
	t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const (
		routeCount = 200
		totalCount = 6000
		pollCount  = 200
	)

	routeMocks := make([]*models.Mock, 0, routeCount)
	allMocks := make([]*models.Mock, 0, totalCount)
	names := make([]string, 0, routeCount)
	for i := 0; i < routeCount; i++ {
		uid := deterministicTestUUIDv4("notif-6000-route", i+1)
		m := makeDynHTTPMock(fmt.Sprintf("notif-%04d", i), http.MethodGet, "api.local", "/notifications?user_id="+uid, "", "", `{"items":[]}`, t0.Add(time.Duration(i+1)*time.Millisecond))
		m.Spec.HTTPReq.URLParams = map[string]string{"user_id": uid}
		m.TestModeInfo.IsFiltered = false
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.Consume = models.ConsumeReuse
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		routeMocks = append(routeMocks, m)
		allMocks = append(allMocks, m)
		names = append(names, m.Name)
	}
	for i := routeCount; i < totalCount; i++ {
		m := makeDynHTTPMock(fmt.Sprintf("other6k-%04d", i), http.MethodGet, "svc.local", fmt.Sprintf("/item/%d", i), "", "", `{"ok":true}`, t0.Add(time.Duration(i+1)*time.Millisecond))
		m.TestModeInfo.IsFiltered = true
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.LifetimeDerived = true
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		allMocks = append(allMocks, m)
	}

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(5 * time.Second), true })
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	wireRecordedAllAndKindForTest(mm, allMocks)
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "tc-1", Start: t0.Add(2 * time.Second), End: t0.Add(3 * time.Second)},
		{TestCase: "tc-2", Start: t0.Add(8 * time.Second), End: t0.Add(9 * time.Second)},
	})
	mm.SetMocksWithWindow(allMocks[routeCount:routeCount+1], routeMocks, models.BaseTime, t0.Add(10*time.Second))
	mm.ServeExactTest("tc-1", allMocks[routeCount:routeCount+1])
	mm.CloseActiveTestWindow()
	mm.ServeExactPool(models.PoolKeyNone, names)

	cdb := &countingRecordedSetDB{MockManager: mm}
	h := httpint.New(zap.NewNop())
	start := time.Now()
	var afterPoll1, kindAfterPoll1 int64
	for p := 0; p < pollCount; p++ {
		liveUID := deterministicTestUUIDv4("notif-6000-live", 50000+p)
		st, body, err := sendDynamicRawHTTPWithDeadline(t, h, cdb, makeRawReq(http.MethodGet, "api.local", "/notifications?user_id="+liveUID, "", "", nil), 5*time.Second)
		if err != nil || st != http.StatusOK || body != `{"items":[]}` {
			t.Fatalf("poll #%d failed: status=%d body=%q err=%v", p+1, st, body, err)
		}
		if p == 0 {
			afterPoll1 = cdb.reqOnlyLoads.Load()
			kindAfterPoll1 = cdb.kindLoads.Load()
			if afterPoll1 <= 0 || afterPoll1 > 2*totalCount {
				t.Fatalf("poll #1 reqOnlyLoads=%d, want 0 < loads <= %d", afterPoll1, 2*totalCount)
			}
		}
	}
	elapsed := time.Since(start)
	if full := cdb.fullLoads.Load(); full != 0 {
		t.Fatalf("200 polls triggered %d full RangeAllRecordedSet loads, want 0", full)
	}
	afterAll := cdb.reqOnlyLoads.Load()
	if afterAll != afterPoll1 {
		t.Fatalf("polls 2..%d triggered %d extra reqOnlyLoads (total=%d), want 0", pollCount, afterAll-afterPoll1, afterAll)
	}
	if kindAfterAll := cdb.kindLoads.Load(); kindAfterAll != kindAfterPoll1 {
		t.Fatalf("polls 2..%d triggered %d extra kindLoads (total=%d), want 0", pollCount, kindAfterAll-kindAfterPoll1, kindAfterAll)
	}
	t.Logf("MEASURED 200_polls_6000_set elapsed=%s perPoll=%s poll1ReqOnlyLoads=%d poll2to200Delta=%d kindLoads=%d fullLoads=%d",
		elapsed, elapsed/pollCount, afterPoll1, afterAll-afterPoll1, kindAfterPoll1, cdb.fullLoads.Load())
}

func TestHTTP_PlainOKHeartbeat_RepeatsAfterExhaustion_BetweenTestsAndInOpenTest(t *testing.T) {
	t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	mkRecorderHB := func(name, tsStr string, recAt time.Time, session bool) *models.Mock {
		body := fmt.Sprintf(`{"worker":"mailer","ts":%q}`, tsStr)
		m := makeDynHTTPMock(name, http.MethodPost, "api.local", "/v1/hb", "application/json", body, `{"ok":true}`, recAt)
		if session {
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		} else {
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		}
		m.DeriveLifetime()
		return m
	}

	for _, mode := range []struct {
		name    string
		session bool
	}{
		{name: "perTest_DeriveLifetime", session: false},
		{name: "session_DeriveLifetime", session: true},
	} {
		t.Run(mode.name+"_two_recorded_three_sent_between_tests", func(t *testing.T) {
			h := httpint.New(zap.NewNop())
			mT1 := makeDynHTTPMock("hb-rep-t1", http.MethodGet, "api.local", "/t1", "", "", `{"t":1}`, t0.Add(1*time.Second))
			mT1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
			mT1.DeriveLifetime()
			h1 := mkRecorderHB("hb-gap-1", "2026-12-27T10:00:05Z", t0.Add(5*time.Second), mode.session)
			h2 := mkRecorderHB("hb-gap-2", "2026-12-27T10:00:06Z", t0.Add(6*time.Second), mode.session)

			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(60 * time.Second), true })
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			wireRecordedAllForTest(mm, []*models.Mock{mT1, h1, h2})
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "tc-1", Start: t0, End: t0.Add(3 * time.Second)},
				{TestCase: "tc-2", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
			})
			mm.SetMocksWithWindow([]*models.Mock{mT1}, []*models.Mock{h1, h2}, models.BaseTime, t0.Add(15*time.Second))
			mm.ServeExactTest("tc-1", []*models.Mock{mT1})
			mm.CloseActiveTestWindow()
			mm.ServeExactPool(models.PoolKeyNone, []string{h1.Name, h2.Name})

			for i := 1; i <= 3; i++ {
				body := fmt.Sprintf(`{"worker":"mailer","ts":"2026-12-27T10:01:%02dZ"}`, i)
				st, resp, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/hb", "application/json", body, nil), 2*time.Second)
				if err != nil || st != http.StatusOK || resp != `{"ok":true}` {
					t.Fatalf("between-tests heartbeat #%d: want 200 ok, got status=%d body=%q err=%v", i, st, resp, err)
				}
			}
		})

		t.Run(mode.name+"_two_used_at_startup_then_one_in_open_test", func(t *testing.T) {
			h := httpint.New(zap.NewNop())
			mT1 := makeDynHTTPMock("hb-open-t1", http.MethodGet, "api.local", "/t1", "", "", `{"t":1}`, t0.Add(10*time.Second))
			mT1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
			mT1.DeriveLifetime()
			h1 := mkRecorderHB("hb-boot-1", "2026-12-27T10:00:01Z", t0.Add(1*time.Second), mode.session)
			h2 := mkRecorderHB("hb-boot-2", "2026-12-27T10:00:02Z", t0.Add(2*time.Second), mode.session)

			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(60 * time.Second), true })
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			wireRecordedAllForTest(mm, []*models.Mock{h1, h2, mT1})
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "tc-1", Start: t0.Add(8 * time.Second), End: t0.Add(15 * time.Second)},
			})
			mm.SetMocksWithWindow([]*models.Mock{mT1}, []*models.Mock{h1, h2}, models.BaseTime, t0.Add(15*time.Second))
			mm.ServeExactWorker([]string{h1.Name, h2.Name})
			mm.ServeExactPool(models.PoolKeyNone, []string{h1.Name, h2.Name})

			// Use both at startup (before test 1 opens).
			for i := 1; i <= 2; i++ {
				body := fmt.Sprintf(`{"worker":"mailer","ts":"2026-12-27T10:01:%02dZ"}`, i)
				st, resp, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/hb", "application/json", body, nil), 2*time.Second)
				if err != nil || st != http.StatusOK || resp != `{"ok":true}` {
					t.Fatalf("startup heartbeat #%d: want 200 ok, got status=%d body=%q err=%v", i, st, resp, err)
				}
			}

			// Open test 1 and send a third heartbeat with a new timestamp.
			mm.ServeExactTest("tc-1", []*models.Mock{mT1})
			body := `{"worker":"mailer","ts":"2026-12-27T10:01:03Z"}`
			st, resp, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/hb", "application/json", body, nil), 2*time.Second)
			if err != nil || st != http.StatusOK || resp != `{"ok":true}` {
				t.Fatalf("open-test heartbeat after startup uses: want 200 ok, got status=%d body=%q err=%v", st, resp, err)
			}
		})
	}

	// Two PUT heartbeats inside one open test after both were used at startup
	// must both be answered (second call picks the remaining free recording
	// instead of retrying the already-spent-in-this-test last recording).
	t.Run("two_PUT_heartbeats_in_open_test_after_startup_uses", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mT1 := makeDynHTTPMock("hb-put-t1", http.MethodGet, "api.local", "/t1", "", "", `{"t":1}`, t0.Add(10*time.Second))
		mT1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		mT1.DeriveLifetime()
		mkPutHB := func(name, tsStr string, recAt time.Time) *models.Mock {
			body := fmt.Sprintf(`{"worker":"mailer","ts":%q}`, tsStr)
			m := makeDynHTTPMock(name, http.MethodPut, "api.local", "/v1/hb", "application/json", body, `{"ok":true}`, recAt)
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
			m.DeriveLifetime()
			return m
		}
		h1 := mkPutHB("hb-put-1", "2026-12-27T10:00:01Z", t0.Add(1*time.Second))
		h2 := mkPutHB("hb-put-2", "2026-12-27T10:00:02Z", t0.Add(2*time.Second))

		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(60 * time.Second), true })
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		wireRecordedAllForTest(mm, []*models.Mock{h1, h2, mT1})
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: t0.Add(8 * time.Second), End: t0.Add(15 * time.Second)},
		})
		mm.SetMocksWithWindow([]*models.Mock{mT1}, []*models.Mock{h1, h2}, models.BaseTime, t0.Add(15*time.Second))
		mm.ServeExactWorker([]string{h1.Name, h2.Name})
		mm.ServeExactPool(models.PoolKeyNone, []string{h1.Name, h2.Name})

		for i := 1; i <= 2; i++ {
			body := fmt.Sprintf(`{"worker":"mailer","ts":"2026-12-27T10:01:%02dZ"}`, i)
			st, resp, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPut, "api.local", "/v1/hb", "application/json", body, nil), 2*time.Second)
			if err != nil || st != http.StatusOK || resp != `{"ok":true}` {
				t.Fatalf("startup PUT heartbeat #%d: want 200 ok, got status=%d body=%q err=%v", i, st, resp, err)
			}
		}

		mm.ServeExactTest("tc-1", []*models.Mock{mT1})
		for i := 3; i <= 4; i++ {
			body := fmt.Sprintf(`{"worker":"mailer","ts":"2026-12-27T10:01:%02dZ"}`, i)
			st, resp, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPut, "api.local", "/v1/hb", "application/json", body, nil), 2*time.Second)
			if err != nil || st != http.StatusOK || resp != `{"ok":true}` {
				t.Fatalf("open-test PUT heartbeat #%d: want 200 ok, got status=%d body=%q err=%v", i-2, st, resp, err)
			}
		}
	})

	// Heartbeat after a further test (pause 2) still repeats cleanly.
	t.Run("heartbeat_after_further_test_pause2", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mT1 := makeDynHTTPMock("hb-p2-t1", http.MethodGet, "api.local", "/t1", "", "", `{"t":1}`, t0.Add(1*time.Second))
		mT1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		mT1.DeriveLifetime()
		mT2 := makeDynHTTPMock("hb-p2-t2", http.MethodGet, "api.local", "/t2", "", "", `{"t":2}`, t0.Add(11*time.Second))
		mT2.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		mT2.DeriveLifetime()
		h1 := mkRecorderHB("hb-p2-1", "2026-12-27T10:00:05Z", t0.Add(5*time.Second), false)

		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(60 * time.Second), true })
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		wireRecordedAllForTest(mm, []*models.Mock{mT1, h1, mT2})
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: t0, End: t0.Add(3 * time.Second)},
			{TestCase: "tc-2", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		})
		mm.SetMocksWithWindow([]*models.Mock{mT1, mT2}, []*models.Mock{h1}, models.BaseTime, t0.Add(20*time.Second))
		mm.ServeExactTest("tc-1", []*models.Mock{mT1})
		mm.CloseActiveTestWindow()
		mm.ServeExactPool(models.PoolKeyNone, []string{h1.Name})
		st1, resp1, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/hb", "application/json", `{"worker":"mailer","ts":"2026-12-27T10:01:01Z"}`, nil), 2*time.Second)
		if err != nil || st1 != http.StatusOK || resp1 != `{"ok":true}` {
			t.Fatalf("pause 1 heartbeat: want 200 ok, got status=%d body=%q err=%v", st1, resp1, err)
		}
		mm.ServeExactTest("tc-2", []*models.Mock{mT2})
		mm.CloseActiveTestWindow()
		mm.ServeExactPool(models.PoolKeyNone, []string{h1.Name})
		st2, resp2, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/hb", "application/json", `{"worker":"mailer","ts":"2026-12-27T10:01:02Z"}`, nil), 2*time.Second)
		if err != nil || st2 != http.StatusOK || resp2 != `{"ok":true}` {
			t.Fatalf("pause 2 heartbeat after further test: want 200 ok, got status=%d body=%q err=%v", st2, resp2, err)
		}
	})
}

// TestHTTP_OutsideFieldOwners_ZeroOmittedAndNumericAccountIDs verifies both
// owner-filter corner cases with B recorded BEFORE A (swapped order) and tied
// diffCount so only FilterOutsideFieldOwners + IsOutsideOwnerClockValue keep
// victim B's recording untouched across A, A, B:
//
//	(a) worker/partition 0, false, "", or omitted field vs 1
//	(b) 10- and 13-digit account IDs (text & number, starting with 1 or 2) and
//	    YYYYMMDD account IDs (>48h from the replay clock)
//	(c) d1, d1, d2 exact repeats outside tests.
func TestHTTP_OutsideFieldOwners_ZeroOmittedAndNumericAccountIDs(t *testing.T) {
	t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	tsA := "2026-12-27T10:00:05Z"
	tsB := "2026-12-27T10:00:06Z"
	tsLive1 := "2026-12-27T10:00:06Z" // equals tsB so B has 1 diff (owner) and A has 1 diff (ts)
	tsLive2 := "2026-12-27T10:00:07Z"
	tsLive3 := "2026-12-27T10:00:08Z"

	type ownerRow struct {
		name     string
		recBodyA string
		recBodyB string
		liveA1   string
		liveA2   string
		liveB    string
	}
	rows := []ownerRow{
		// (a) worker/partition 0, false, empty, omitted vs 1
		{
			name:     "a_partition_0_vs_1",
			recBodyA: fmt.Sprintf(`{"partition":0,"ts":%q}`, tsA),
			recBodyB: fmt.Sprintf(`{"partition":1,"ts":%q}`, tsB),
			liveA1:   fmt.Sprintf(`{"partition":0,"ts":%q}`, tsLive1),
			liveA2:   fmt.Sprintf(`{"partition":0,"ts":%q}`, tsLive2),
			liveB:    fmt.Sprintf(`{"partition":1,"ts":%q}`, tsLive3),
		},
		{
			name:     "a_active_false_vs_true",
			recBodyA: fmt.Sprintf(`{"active":false,"ts":%q}`, tsA),
			recBodyB: fmt.Sprintf(`{"active":true,"ts":%q}`, tsB),
			liveA1:   fmt.Sprintf(`{"active":false,"ts":%q}`, tsLive1),
			liveA2:   fmt.Sprintf(`{"active":false,"ts":%q}`, tsLive2),
			liveB:    fmt.Sprintf(`{"active":true,"ts":%q}`, tsLive3),
		},
		{
			name:     "a_worker_empty_vs_1",
			recBodyA: fmt.Sprintf(`{"worker":"","ts":%q}`, tsA),
			recBodyB: fmt.Sprintf(`{"worker":"1","ts":%q}`, tsB),
			liveA1:   fmt.Sprintf(`{"worker":"","ts":%q}`, tsLive1),
			liveA2:   fmt.Sprintf(`{"worker":"","ts":%q}`, tsLive2),
			liveB:    fmt.Sprintf(`{"worker":"1","ts":%q}`, tsLive3),
		},
		{
			name:     "a_partition_omitted_vs_1",
			recBodyA: fmt.Sprintf(`{"ts":%q}`, tsA),
			recBodyB: fmt.Sprintf(`{"partition":1,"ts":%q}`, tsB),
			liveA1:   fmt.Sprintf(`{"ts":%q}`, tsLive1),
			liveA2:   fmt.Sprintf(`{"ts":%q}`, tsLive2),
			liveB:    fmt.Sprintf(`{"partition":1,"ts":%q}`, tsLive3),
		},
		// (b) 10- and 13-digit account IDs starting with 1 or 2, and YYYYMMDD
		{
			name:     "b_acct_10digit_text_1",
			recBodyA: fmt.Sprintf(`{"accountId":"1987654321","ts":%q}`, tsA),
			recBodyB: fmt.Sprintf(`{"accountId":"1987654322","ts":%q}`, tsB),
			liveA1:   fmt.Sprintf(`{"accountId":"1987654321","ts":%q}`, tsLive1),
			liveA2:   fmt.Sprintf(`{"accountId":"1987654321","ts":%q}`, tsLive2),
			liveB:    fmt.Sprintf(`{"accountId":"1987654322","ts":%q}`, tsLive3),
		},
		{
			name:     "b_acct_10digit_num_2",
			recBodyA: fmt.Sprintf(`{"accountId":2012345678,"ts":%q}`, tsA),
			recBodyB: fmt.Sprintf(`{"accountId":2012345679,"ts":%q}`, tsB),
			liveA1:   fmt.Sprintf(`{"accountId":2012345678,"ts":%q}`, tsLive1),
			liveA2:   fmt.Sprintf(`{"accountId":2012345678,"ts":%q}`, tsLive2),
			liveB:    fmt.Sprintf(`{"accountId":2012345679,"ts":%q}`, tsLive3),
		},
		{
			name:     "b_acct_13digit_text_1",
			recBodyA: fmt.Sprintf(`{"accountId":"1987654321000","ts":%q}`, tsA),
			recBodyB: fmt.Sprintf(`{"accountId":"1987654321001","ts":%q}`, tsB),
			liveA1:   fmt.Sprintf(`{"accountId":"1987654321000","ts":%q}`, tsLive1),
			liveA2:   fmt.Sprintf(`{"accountId":"1987654321000","ts":%q}`, tsLive2),
			liveB:    fmt.Sprintf(`{"accountId":"1987654321001","ts":%q}`, tsLive3),
		},
		{
			name:     "b_acct_13digit_num_2",
			recBodyA: fmt.Sprintf(`{"accountId":2012345678901,"ts":%q}`, tsA),
			recBodyB: fmt.Sprintf(`{"accountId":2012345678902,"ts":%q}`, tsB),
			liveA1:   fmt.Sprintf(`{"accountId":2012345678901,"ts":%q}`, tsLive1),
			liveA2:   fmt.Sprintf(`{"accountId":2012345678901,"ts":%q}`, tsLive2),
			liveB:    fmt.Sprintf(`{"accountId":2012345678902,"ts":%q}`, tsLive3),
		},
		{
			name:     "b_acct_yyyymmdd_text",
			recBodyA: fmt.Sprintf(`{"accountId":"20260114","ts":%q}`, tsA),
			recBodyB: fmt.Sprintf(`{"accountId":"20260115","ts":%q}`, tsB),
			liveA1:   fmt.Sprintf(`{"accountId":"20260114","ts":%q}`, tsLive1),
			liveA2:   fmt.Sprintf(`{"accountId":"20260114","ts":%q}`, tsLive2),
			liveB:    fmt.Sprintf(`{"accountId":"20260115","ts":%q}`, tsLive3),
		},
		{
			name:     "b_acct_yyyymmdd_num",
			recBodyA: fmt.Sprintf(`{"accountId":19900515,"ts":%q}`, tsA),
			recBodyB: fmt.Sprintf(`{"accountId":19900516,"ts":%q}`, tsB),
			liveA1:   fmt.Sprintf(`{"accountId":19900515,"ts":%q}`, tsLive1),
			liveA2:   fmt.Sprintf(`{"accountId":19900515,"ts":%q}`, tsLive2),
			liveB:    fmt.Sprintf(`{"accountId":19900516,"ts":%q}`, tsLive3),
		},
	}

	for _, rc := range rows {
		t.Run(rc.name, func(t *testing.T) {
			h := httpint.New(zap.NewNop())
			mT1 := makeDynHTTPMock("own-t1-"+rc.name, http.MethodGet, "api.local", "/t1", "", "", `{"t":1}`, t0.Add(1*time.Second))
			mT1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
			mT1.DeriveLifetime()

			// Record B BEFORE A (swapped order) so without the owner filter,
			// liveA1 (which ties diffCount with B because tsLive1 == tsB)
			// would steal B's recording first.
			mB := makeDynHTTPMock("own-B-"+rc.name, http.MethodPost, "api.local", "/v1/sync", "application/json", rc.recBodyB, `{"owner":"B"}`, t0.Add(4*time.Second))
			mB.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
			mB.DeriveLifetime()
			mA := makeDynHTTPMock("own-A-"+rc.name, http.MethodPost, "api.local", "/v1/sync", "application/json", rc.recBodyA, `{"owner":"A"}`, t0.Add(5*time.Second))
			mA.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
			mA.DeriveLifetime()

			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(6 * time.Second), true })
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			wireRecordedAllForTest(mm, []*models.Mock{mT1, mB, mA})
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "tc-1", Start: t0, End: t0.Add(2 * time.Second)},
				{TestCase: "tc-2", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
			})
			mm.SetMocksWithWindow([]*models.Mock{mT1}, []*models.Mock{mB, mA}, models.BaseTime, t0.Add(15*time.Second))
			mm.ServeExactTest("tc-1", []*models.Mock{mT1})
			mm.CloseActiveTestWindow()
			mm.ServeExactPool(models.PoolKeyNone, []string{mB.Name, mA.Name})

			// Call 1 (A): must get A, NEVER B.
			st1, b1, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/sync", "application/json", rc.liveA1, nil), 2*time.Second)
			if err != nil || st1 != http.StatusOK || b1 != `{"owner":"A"}` {
				t.Fatalf("call 1 (A): want 200 owner=A, got status=%d body=%q err=%v", st1, b1, err)
			}

			// Call 2 (A again): A is already spent (data-bearing), must NEVER steal B.
			st2, b2, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/sync", "application/json", rc.liveA2, nil), 2*time.Second)
			if err != nil {
				t.Fatalf("call 2 (A again) failed: %v", err)
			}
			if b2 == `{"owner":"B"}` {
				t.Fatalf("call 2 (A again) stole victim B's recording! status=%d body=%q", st2, b2)
			}

			// Call 3 (victim B): must get its own B recording!
			st3, b3, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/sync", "application/json", rc.liveB, nil), 2*time.Second)
			if err != nil || st3 != http.StatusOK || b3 != `{"owner":"B"}` {
				t.Fatalf("call 3 (victim B): want 200 owner=B, got status=%d body=%q err=%v", st3, b3, err)
			}
		})
	}

	// Exact outside repeats d1, d1, d2 (one recording each) must repeat d1
	// and keep d2 intact for call 3.
	t.Run("exact_outside_d1_d1_d2", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mT1 := makeDynHTTPMock("d12-t1", http.MethodGet, "api.local", "/t1", "", "", `{"t":1}`, t0.Add(1*time.Second))
		mT1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		mT1.DeriveLifetime()
		d1 := makeDynHTTPMock("d12-d1", http.MethodPost, "api.local", "/v1/ack", "application/json", `{"k":"d1"}`, `{"ok":"d1"}`, t0.Add(4*time.Second))
		d1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		d1.DeriveLifetime()
		d2 := makeDynHTTPMock("d12-d2", http.MethodPost, "api.local", "/v1/ack", "application/json", `{"k":"d2"}`, `{"ok":"d2"}`, t0.Add(5*time.Second))
		d2.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		d2.DeriveLifetime()

		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(6 * time.Second), true })
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		wireRecordedAllForTest(mm, []*models.Mock{mT1, d1, d2})
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: t0, End: t0.Add(2 * time.Second)},
			{TestCase: "tc-2", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		})
		mm.SetMocksWithWindow([]*models.Mock{mT1}, []*models.Mock{d1, d2}, models.BaseTime, t0.Add(15*time.Second))
		mm.ServeExactTest("tc-1", []*models.Mock{mT1})
		mm.CloseActiveTestWindow()
		mm.ServeExactPool(models.PoolKeyNone, []string{d1.Name, d2.Name})

		for idx, want := range []struct {
			body string
			resp string
		}{
			{`{"k":"d1"}`, `{"ok":"d1"}`},
			{`{"k":"d1"}`, `{"ok":"d1"}`},
			{`{"k":"d2"}`, `{"ok":"d2"}`},
		} {
			st, resp, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/ack", "application/json", want.body, nil), 2*time.Second)
			if err != nil || st != http.StatusOK || resp != want.resp {
				t.Fatalf("call #%d (%s): want 200 %s, got status=%d body=%q err=%v", idx+1, want.body, want.resp, st, resp, err)
			}
		}
	})

	// 72 scalar fields + constant UUID, two recordings (B recorded first, A
	// second), 50 runs: owner filter must walk fields deterministically without
	// random map-order truncation and ALWAYS select A's recording.
	t.Run("fields_72_constant_uuid_50_runs_always_first", func(t *testing.T) {
		uuidA := deterministicTestUUIDv4("wide72-owner", 1)
		uuidB := deterministicTestUUIDv4("wide72-owner", 2)
		mkWideBody := func(ownerUUID, tsVal string) string {
			var b strings.Builder
			b.WriteByte('{')
			for i := 0; i < 72; i++ {
				fmt.Fprintf(&b, `"f%02d":"v%02d",`, i, i)
			}
			fmt.Fprintf(&b, `"zz_owner":%q,"ts":%q}`, ownerUUID, tsVal)
			return b.String()
		}
		recBodyA := mkWideBody(uuidA, tsA)
		recBodyB := mkWideBody(uuidB, tsB)
		liveBodyA := mkWideBody(uuidA, tsLive1)

		for run := 0; run < 50; run++ {
			h := httpint.New(zap.NewNop())
			mT1 := makeDynHTTPMock("w72-t1", http.MethodGet, "api.local", "/t1", "", "", `{"t":1}`, t0.Add(1*time.Second))
			mT1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
			mT1.DeriveLifetime()
			mB := makeDynHTTPMock("w72-B", http.MethodPost, "api.local", "/v1/wide", "application/json", recBodyB, `{"owner":"B"}`, t0.Add(4*time.Second))
			mB.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
			mB.DeriveLifetime()
			mA := makeDynHTTPMock("w72-A", http.MethodPost, "api.local", "/v1/wide", "application/json", recBodyA, `{"owner":"A"}`, t0.Add(5*time.Second))
			mA.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
			mA.DeriveLifetime()

			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(6 * time.Second), true })
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			wireRecordedAllAndKindForTest(mm, []*models.Mock{mT1, mB, mA})
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "tc-1", Start: t0, End: t0.Add(2 * time.Second)},
				{TestCase: "tc-2", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
			})
			mm.SetMocksWithWindow([]*models.Mock{mT1}, []*models.Mock{mB, mA}, models.BaseTime, t0.Add(15*time.Second))
			mm.ServeExactTest("tc-1", []*models.Mock{mT1})
			mm.CloseActiveTestWindow()
			mm.ServeExactPool(models.PoolKeyNone, []string{mB.Name, mA.Name})

			st, resp, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/wide", "application/json", liveBodyA, nil), 2*time.Second)
			mm.Close()
			if err != nil || st != http.StatusOK || resp != `{"owner":"A"}` {
				t.Fatalf("run %d/50: want 200 owner=A, got status=%d body=%q err=%v", run+1, st, resp, err)
			}
		}
	})
}
