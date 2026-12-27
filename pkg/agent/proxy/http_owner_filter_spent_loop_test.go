package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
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
}

func (c *countingRecordedSetDB) RangeAllRecordedSetRequestsOnly(db integrations.MockMemDb, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return c.MockManager.RangeAllRecordedSetRequestsOnly(db, func(name string, load func() (*models.Mock, error)) bool {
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
	wireRecordedAllForTest(mm, allMocks)
	mm.SetMocksWithWindow(allMocks[routeCount:routeCount+1], routeMocks, models.BaseTime, t0.Add(10*time.Second))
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
	if loads := cdb.reqOnlyLoads.Load(); loads > totalCount {
		t.Fatalf("expected at most 1 recorded-set walk (<=%d loads) for %d candidates, got %d loads", totalCount, routeCount, loads)
	}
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
}
