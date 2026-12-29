package proxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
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
	uuidA := "550e8400-e29b-41d4-a716-446655440001"
	uuidB := "6ba7b810-9dad-41d1-80b4-00c04fd40002"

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
		if err != nil || stM != http.StatusOK || mm.ExactMatchingSuppressed() || !mm.ExactMatchingArmed() {
			t.Fatalf("masked serve failed: status=%d err=%v suppressed=%v armed=%v", stM, err, mm.ExactMatchingSuppressed(), mm.ExactMatchingArmed())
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

// unindexedRecordedSetDB wraps countingRecordedSetDB identically except it
// suppresses Keep storage for httpSetOutsideQuerySlot so the store runs the
// unindexed full-walk path while keeping every other MockManager hook identical.
type unindexedRecordedSetDB struct {
	*countingRecordedSetDB
}

func (u *unindexedRecordedSetDB) Keep(slot any, mk func() any) (any, bool) {
	if strings.Contains(fmt.Sprintf("%T", slot), "httpSetOutsideQuerySlot") {
		return nil, false
	}
	return u.countingRecordedSetDB.Keep(slot, mk)
}

func (u *unindexedRecordedSetDB) HoldToRound(call integrations.CallRound) (integrations.MockMemDb, func() bool) {
	_, moved := u.MockManager.HoldToRound(call)
	return u, moved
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

// TestHTTP_OutsideGapBodyRead_GraphQLAndSearch_KnownUserNeverCrossServed
// reproduces the shared-memo bug where a pre-filter call with a nil candidate
// list populated an empty bodyValOwners table and caused resolveOutsideBeforeFuzzy
// to treat a recorded user ID as unknown, cross-serving U1's inbox to U2.
// Verified in both default (KEPLOY_PROVEN off) and proven (KEPLOY_PROVEN on)
// modes for POST /graphql and POST /_search.
func TestHTTP_OutsideGapBodyRead_GraphQLAndSearch_KnownUserNeverCrossServed(t *testing.T) {
	t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	u2 := "user_" + deterministicTestUUIDv4("body-read-u2", 2)
	u1 := "user_" + deterministicTestUUIDv4("body-read-u1", 1)

	type shapeCase struct {
		name     string
		path     string
		recU2    string
		recU1    string
		liveU2P1 string
		liveU2P2 string
		liveU1P2 string
		respU2   string
		respU1   string
	}
	shapes := []shapeCase{
		{
			name:     "graphql_U2_then_U2_cursor_then_U1",
			path:     "/graphql",
			recU2:    fmt.Sprintf(`{"query":"query($userId:ID!,$after:String){inbox(userId:$userId,after:$after){id}}","variables":{"userId":%q,"after":"cursor_opaque_a00001"}}`, u2),
			recU1:    fmt.Sprintf(`{"query":"query($userId:ID!,$after:String){inbox(userId:$userId,after:$after){id}}","variables":{"userId":%q,"after":"cursor_opaque_b00002"}}`, u1),
			liveU2P1: fmt.Sprintf(`{"query":"query($userId:ID!,$after:String){inbox(userId:$userId,after:$after){id}}","variables":{"userId":%q,"after":"cursor_opaque_a00001"}}`, u2),
			liveU2P2: fmt.Sprintf(`{"query":"query($userId:ID!,$after:String){inbox(userId:$userId,after:$after){id}}","variables":{"userId":%q,"after":"cursor_opaque_a99999"}}`, u2),
			liveU1P2: fmt.Sprintf(`{"query":"query($userId:ID!,$after:String){inbox(userId:$userId,after:$after){id}}","variables":{"userId":%q,"after":"cursor_opaque_b00002"}}`, u1),
			respU2:   `{"data":{"inbox":[{"owner":"U2"}]}}`,
			respU1:   `{"data":{"inbox":[{"owner":"U1"}]}}`,
		},
		{
			name:     "elasticsearch_search_A_then_A_cursor_then_B",
			path:     "/_search",
			recU2:    fmt.Sprintf(`{"query":{"term":{"user_id":%q}},"search_after":"token_cursor_aaaa1111"}`, u2),
			recU1:    fmt.Sprintf(`{"query":{"term":{"user_id":%q}},"search_after":"token_cursor_bbbb2222"}`, u1),
			liveU2P1: fmt.Sprintf(`{"query":{"term":{"user_id":%q}},"search_after":"token_cursor_aaaa1111"}`, u2),
			liveU2P2: fmt.Sprintf(`{"query":{"term":{"user_id":%q}},"search_after":"token_cursor_aaaa9999"}`, u2),
			liveU1P2: fmt.Sprintf(`{"query":{"term":{"user_id":%q}},"search_after":"token_cursor_bbbb2222"}`, u1),
			respU2:   `{"hits":{"owner":"U2"}}`,
			respU1:   `{"hits":{"owner":"U1"}}`,
		},
	}

	modes := []struct {
		name   string
		proven bool
	}{
		{name: "default_mode", proven: false},
		{name: "proven_mode", proven: true},
	}

	for _, mode := range modes {
		for _, sc := range shapes {
			t.Run(mode.name+"/"+sc.name, func(t *testing.T) {
				provenswitch.Pin(mode.proven)
				t.Cleanup(provenswitch.Unpin)

				h := httpint.New(zap.NewNop())
				mT1 := makeDynHTTPMock("br-t1", http.MethodGet, "api.local", "/t1", "", "", `{"t":1}`, t0.Add(1*time.Second))
				mT1.TestModeInfo.IsFiltered = true
				mT1.TestModeInfo.Lifetime = models.LifetimePerTest
				mT1.TestModeInfo.LifetimeDerived = true
				mT1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

				mT2 := makeDynHTTPMock("br-t2", http.MethodGet, "api.local", "/t2", "", "", `{"t":2}`, t0.Add(11*time.Second))
				mT2.TestModeInfo.IsFiltered = true
				mT2.TestModeInfo.Lifetime = models.LifetimePerTest
				mT2.TestModeInfo.LifetimeDerived = true
				mT2.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

				// Pause 1: U2 recorded with no stated lifetime (repeatable session).
				mU2 := makeDynHTTPMock("br-u2", http.MethodPost, "api.local", sc.path, "application/json", sc.recU2, sc.respU2, t0.Add(5*time.Second))
				mU2.TestModeInfo.IsFiltered = false
				mU2.TestModeInfo.Lifetime = models.LifetimeSession
				mU2.TestModeInfo.Consume = models.ConsumeReuse

				// Pause 2: U1 recorded with no stated lifetime (repeatable session).
				mU1 := makeDynHTTPMock("br-u1", http.MethodPost, "api.local", sc.path, "application/json", sc.recU1, sc.respU1, t0.Add(15*time.Second))
				mU1.TestModeInfo.IsFiltered = false
				mU1.TestModeInfo.Lifetime = models.LifetimeSession
				mU1.TestModeInfo.Consume = models.ConsumeReuse

				mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(25 * time.Second), true })
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				wireRecordedAllAndKindForTest(mm, []*models.Mock{mT1, mU2, mT2, mU1})
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "tc-1", Start: t0, End: t0.Add(3 * time.Second)},
					{TestCase: "tc-2", Start: t0.Add(10 * time.Second), End: t0.Add(13 * time.Second)},
					{TestCase: "tc-3", Start: t0.Add(20 * time.Second), End: t0.Add(23 * time.Second)},
				})
				mm.SetMocksWithWindow([]*models.Mock{mT1, mT2}, []*models.Mock{mU2, mU1}, models.BaseTime, t0.Add(25*time.Second))

				// Enter Pause 1 (between tc-1 and tc-2): U2 polls once.
				mm.ServeExactTest("tc-1", []*models.Mock{mT1})
				mm.CloseActiveTestWindow()
				mm.ServeExactPool(models.PoolKeyNone, []string{mU2.Name, mU1.Name})

				st1, b1, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", sc.path, "application/json", sc.liveU2P1, nil), 2*time.Second)
				if err != nil || st1 != http.StatusOK || b1 != sc.respU2 {
					t.Fatalf("pause 1 U2 poll: want 200 %s, got status=%d body=%q err=%v", sc.respU2, st1, b1, err)
				}

				// Advance through tc-2 into Pause 2 (between tc-2 and tc-3).
				mm.ServeExactTest("tc-2", []*models.Mock{mT2})
				mm.CloseActiveTestWindow()
				mm.ServeExactPool(models.PoolKeyNone, []string{mU2.Name, mU1.Name})

				// Pause 2 call 1: U2 polls again with a new opaque cursor BEFORE U1.
				// Must get U2's answer (repeating U2), NEVER U1's answer!
				st2, b2, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", sc.path, "application/json", sc.liveU2P2, nil), 2*time.Second)
				if err != nil {
					t.Fatalf("pause 2 U2 repeat poll failed: %v", err)
				}
				if b2 == sc.respU1 {
					t.Fatalf("cross-served U1's answer to U2! status=%d body=%q", st2, b2)
				}
				if st2 != http.StatusOK || b2 != sc.respU2 {
					t.Fatalf("pause 2 U2 repeat poll: want 200 %s, got status=%d body=%q", sc.respU2, st2, b2)
				}

				// Pause 2 call 2: U1's own poll must still receive U1's answer.
				st3, b3, err := sendDynamicRawHTTPWithDeadline(t, h, mm, makeRawReq(http.MethodPost, "api.local", sc.path, "application/json", sc.liveU1P2, nil), 2*time.Second)
				if err != nil || st3 != http.StatusOK || b3 != sc.respU1 {
					t.Fatalf("pause 2 U1 own poll: want 200 %s, got status=%d body=%q err=%v", sc.respU1, st3, b3, err)
				}
			})
		}
	}
}

// TestHTTP_OutsideQueryIndex_FastMatchesFullWalk_RandomRestageAndLoadError
// verifies exact parity between the per-set FNV-128a query index (fast path,
// ArmSetFence enabled) and the unindexed full walk (ArmSetFence omitted) across
// random calls (recorded hits, fresh misses, multi-value params, trailing-slash
// paths, cross-method/route isolation), a full restage invalidation, and a
// damaged-recording load error with concurrent callers.
func TestHTTP_OutsideQueryIndex_FastMatchesFullWalk_RandomRestageAndLoadError(t *testing.T) {
	t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	type recordedSpec struct {
		name     string
		method   string
		path     string
		paramKey string
		paramVal string
		inGap    bool
		respBody string
	}

	buildSet := func(tag string, damagedIdx int) ([]*models.Mock, []*models.Mock, []string, []recordedSpec) {
		var specs []recordedSpec
		var allMocks, gapMocks []*models.Mock
		var gapNames []string

		// 12 gap GET /v1/records?customer_id=... mocks (recorded in pause 1).
		for i := 0; i < 12; i++ {
			uid := deterministicTestUUIDv4(tag+"-rec", i+1)
			name := fmt.Sprintf("%s-rec-%02d", tag, i)
			rawPath := "/v1/records?customer_id=" + uid
			if i%4 == 1 {
				rawPath = "/v1/records/?customer_id=" + uid
			}
			if i%4 == 2 {
				rawPath = "/v1/records?customer_id=" + uid + "&tag=a&tag=b&cursor=cur_" + fmt.Sprintf("%016d", i)
			}
			resp := fmt.Sprintf(`{"mock":%q}`, name)
			m := makeDynHTTPMock(name, http.MethodGet, "api.local", rawPath, "", "", resp, t0.Add(time.Duration(4000+i*10)*time.Millisecond))
			if i%3 == 0 {
				m.Spec.HTTPReq.URLParams = map[string]string{"customer_id": uid}
			}
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.Consume = models.ConsumeReuse
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
			allMocks = append(allMocks, m)
			gapMocks = append(gapMocks, m)
			gapNames = append(gapNames, name)
			specs = append(specs, recordedSpec{
				name: name, method: http.MethodGet, path: "/v1/records",
				paramKey: "customer_id", paramVal: uid, inGap: true, respBody: resp,
			})
		}

		// 8 per-test mocks (in recorded set, NOT in gap pool) on same route
		// so only the recorded-set query index / full walk can see their IDs!
		for i := 0; i < 8; i++ {
			uid := deterministicTestUUIDv4(tag+"-pertest", i+100)
			name := fmt.Sprintf("%s-pt-%02d", tag, i)
			resp := fmt.Sprintf(`{"mock":%q}`, name)
			m := makeDynHTTPMock(name, http.MethodGet, "api.local", "/v1/records?customer_id="+uid, "", "", resp, t0.Add(time.Duration(1000+i*10)*time.Millisecond))
			if i%2 == 0 {
				m.Spec.HTTPReq.URLParams = map[string]string{"customer_id": uid}
			}
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.LifetimeDerived = true
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
			allMocks = append(allMocks, m)
			specs = append(specs, recordedSpec{
				name: name, method: http.MethodGet, path: "/v1/records",
				paramKey: "customer_id", paramVal: uid, inGap: false, respBody: resp,
			})
		}

		// 4 mocks on a DIFFERENT route/method carrying customer_id values
		// that must NOT collide with GET /v1/records.
		for i := 0; i < 4; i++ {
			uid := deterministicTestUUIDv4(tag+"-other", i+200)
			name := fmt.Sprintf("%s-oth-%02d", tag, i)
			method := http.MethodGet
			path := "/v2/other?customer_id=" + uid
			if i >= 2 {
				method = http.MethodPost
				path = "/v1/records?customer_id=" + uid
			}
			resp := fmt.Sprintf(`{"mock":%q}`, name)
			m := makeDynHTTPMock(name, method, "api.local", path, "", "", resp, t0.Add(time.Duration(1500+i*10)*time.Millisecond))
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.LifetimeDerived = true
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
			allMocks = append(allMocks, m)
			specs = append(specs, recordedSpec{
				name: name, method: method, path: path,
				paramKey: "customer_id", paramVal: uid, inGap: false, respBody: resp,
			})
		}

		// 2 non-HTTP mocks mixed into the recorded set.
		for i := 0; i < 2; i++ {
			gm := &models.Mock{
				Name: fmt.Sprintf("%s-gen-%02d", tag, i),
				Kind: models.GENERIC,
			}
			allMocks = append(allMocks, gm)
		}

		_ = damagedIdx
		return allMocks, gapMocks, gapNames, specs
	}

	wireWithOptionalDamage := func(mm *MockManager, mocks []*models.Mock, damageIdx int) {
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for i, m := range mocks {
				mc := m
				idx := i
				if !visit(mc.Name, func() (*models.Mock, error) {
					if idx == damageIdx {
						return nil, errors.New("simulated spill read error")
					}
					return mc, nil
				}) {
					break
				}
			}
			return nil
		})
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			for i, m := range mocks {
				if m == nil || m.Kind != kind {
					continue
				}
				mc := m
				idx := i
				if !visit(mc.Name, func() (*models.Mock, error) {
					if idx == damageIdx {
						return nil, errors.New("simulated spill read error")
					}
					return mc, nil
				}) {
					break
				}
			}
			return nil
		})
	}

	stagePair := func(fastMM, fullMM *MockManager, allMocks, gapMocks []*models.Mock, gapNames []string, damageIdx int) {
		for idx, mm := range []*MockManager{fastMM, fullMM} {
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(6 * time.Second), true })
			mm.ResetForReplaySession()
			if idx == 0 {
				// Fast path: ArmSetFence enables per-set FNV-128a query index.
				mm.ArmSetFence()
			}
			wireWithOptionalDamage(mm, allMocks, damageIdx)
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "tc-1", Start: t0, End: t0.Add(3 * time.Second)},
				{TestCase: "tc-2", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
			})
			t1Own := allMocks[12:13]
			mm.SetMocksWithWindow(t1Own, gapMocks, models.BaseTime, t0.Add(15*time.Second))
			mm.ServeExactTest("tc-1", t1Own)
			mm.CloseActiveTestWindow()
			mm.ServeExactPool(models.PoolKeyNone, gapNames)
		}
	}

	fastMM := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	fullMM := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(fastMM.Close)
	t.Cleanup(fullMM.Close)
	fastDB := &countingRecordedSetDB{MockManager: fastMM}
	fullDB := &unindexedRecordedSetDB{countingRecordedSetDB: &countingRecordedSetDB{MockManager: fullMM}}

	hFast := httpint.New(zap.NewNop())
	hFull := httpint.New(zap.NewNop())
	rng := rand.New(rand.NewSource(20261227))

	assertParityCall := func(phase string, step int, rawPath string, allMocks []*models.Mock) int {
		raw := makeRawReq(http.MethodGet, "api.local", rawPath, "", "", nil)
		stFast, bFast, errFast := sendDynamicRawHTTPWithDeadline(t, hFast, fastDB, raw, 3*time.Second)
		stFull, bFull, errFull := sendDynamicRawHTTPWithDeadline(t, hFull, fullDB, raw, 3*time.Second)
		if (errFast == nil) != (errFull == nil) {
			t.Fatalf("%s step %d (%s): err mismatch fast=%v full=%v", phase, step, rawPath, errFast, errFull)
		}
		if stFast != stFull || bFast != bFull {
			t.Fatalf("%s step %d (%s): parity mismatch fast=(%d %q) full=(%d %q)", phase, step, rawPath, stFast, bFast, stFull, bFull)
		}
		for _, m := range allMocks {
			if m == nil || m.Kind != models.HTTP {
				continue
			}
			uFast := integrations.IsRecordingUsed(fastDB, m)
			uFull := integrations.IsRecordingUsed(fullDB, m)
			if uFast != uFull {
				t.Fatalf("%s step %d (%s): used mark mismatch for %s fast=%v full=%v", phase, step, rawPath, m.Name, uFast, uFull)
			}
		}
		return stFast
	}

	// Phase 1: 40 random calls on staged set 1 (clean build).
	all1, gap1, names1, specs1 := buildSet("s1", -1)
	stagePair(fastMM, fullMM, all1, gap1, names1, -1)

	// Collect IDs by category: per-test recorded (must hit set index and block
	// cross-serve), gap recorded, other-route recorded, and fresh unrecorded.
	var perTestIDs1, gapIDs1, otherIDs1 []string
	for _, sp := range specs1 {
		switch {
		case sp.inGap:
			gapIDs1 = append(gapIDs1, sp.paramVal)
		case sp.method == http.MethodGet && sp.path == "/v1/records":
			perTestIDs1 = append(perTestIDs1, sp.paramVal)
		default:
			otherIDs1 = append(otherIDs1, sp.paramVal)
		}
	}

	var fastLoadsAfterBuild int64
	var sawPerTestRefused, sawFreshServed bool
	for step := 0; step < 40; step++ {
		var uid string
		cat := rng.Intn(4)
		switch cat {
		case 0:
			// Recorded per-test ID on same route: MUST be known (refused cross-serve).
			uid = perTestIDs1[rng.Intn(len(perTestIDs1))]
		case 1:
			// Recorded gap ID: exact own match.
			uid = gapIDs1[rng.Intn(len(gapIDs1))]
		case 2:
			// Recorded on another route/method: NOT known on GET /v1/records.
			uid = otherIDs1[rng.Intn(len(otherIDs1))]
		default:
			// Fresh unrecorded UUID.
			uid = deterministicTestUUIDv4("rand-p1-fresh", step+1000)
		}
		pathPrefix := "/v1/records"
		if rng.Intn(3) == 0 {
			pathPrefix = "/v1/records/"
		}
		rawPath := pathPrefix + "?customer_id=" + uid
		if cat == 0 {
			// Always carry a differing cursor on recorded per-test IDs so the
			// exact-match lookup cannot hide a false "not known" from the index.
			rawPath += fmt.Sprintf("&cursor=cur_live_%012d", step)
		} else if rng.Intn(3) == 0 {
			rawPath += fmt.Sprintf("&cursor=cur_live_%012d", step)
		}
		stChk := assertParityCall("phase1", step, rawPath, all1)
		switch cat {
		case 0:
			if stChk == http.StatusBadGateway {
				sawPerTestRefused = true
			}
		case 3:
			if stChk == http.StatusOK {
				sawFreshServed = true
			}
		}
		if step == 5 {
			fastLoadsAfterBuild = fastDB.reqOnlyLoads.Load()
		}
	}
	if !sawPerTestRefused || !sawFreshServed {
		t.Fatalf("phase1: vacuous parity check (sawPerTestRefused=%v sawFreshServed=%v)", sawPerTestRefused, sawFreshServed)
	}
	phase1FullLoads := fullDB.reqOnlyLoads.Load()
	if fastLoadsAfterBuild == 0 {
		t.Fatalf("phase1: fastDB never built query index (reqOnlyLoads=0)")
	}
	if delta := fastDB.reqOnlyLoads.Load() - fastLoadsAfterBuild; delta != 0 {
		t.Fatalf("phase1: fastDB did %d extra loads after index build, want 0", delta)
	}
	if phase1FullLoads <= fastDB.reqOnlyLoads.Load() {
		t.Fatalf("phase1: expected fullDB loads (%d) > fastDB loads (%d)", phase1FullLoads, fastDB.reqOnlyLoads.Load())
	}

	// Phase 2: Restage with brand-new set 2 (old IDs removed, new IDs added).
	all2, gap2, names2, specs2 := buildSet("s2", -1)
	stagePair(fastMM, fullMM, all2, gap2, names2, -1)
	fastLoadsBeforeP2 := fastDB.reqOnlyLoads.Load()

	var perTestIDs2 []string
	for _, sp := range specs2 {
		if !sp.inGap && sp.method == http.MethodGet && sp.path == "/v1/records" {
			perTestIDs2 = append(perTestIDs2, sp.paramVal)
		}
	}
	var fastLoadsAfterP2Build int64
	for step := 0; step < 20; step++ {
		var uid string
		switch step % 4 {
		case 0:
			// Old set 1 per-test ID (MUST no longer be treated as recorded after restage!).
			uid = perTestIDs1[step%len(perTestIDs1)]
		case 1:
			// New set 2 per-test ID (MUST be treated as recorded after restage!).
			uid = perTestIDs2[step%len(perTestIDs2)]
		case 2:
			uid = deterministicTestUUIDv4("rand-p2-fresh", step+2000)
		default:
			uid = specs2[step%12].paramVal
		}
		assertParityCall("phase2_restage", step, "/v1/records?customer_id="+uid, all2)
		if step == 4 {
			fastLoadsAfterP2Build = fastDB.reqOnlyLoads.Load()
		}
	}
	if fastLoadsAfterP2Build <= fastLoadsBeforeP2 {
		t.Fatalf("phase2_restage: fastDB did not rebuild index after restage (before=%d after=%d)", fastLoadsBeforeP2, fastLoadsAfterP2Build)
	}
	if delta := fastDB.reqOnlyLoads.Load() - fastLoadsAfterP2Build; delta != 0 {
		t.Fatalf("phase2_restage: fastDB did %d extra loads after post-restage build, want 0", delta)
	}

	// Phase 3: Damaged recording (load error on index 14) + concurrent calls.
	all3, gap3, names3, specs3 := buildSet("s3", 14)
	stagePair(fastMM, fullMM, all3, gap3, names3, 14)
	for step := 0; step < 15; step++ {
		var uid string
		switch step % 3 {
		case 0:
			// Undamaged per-test ID on same route (index 13 != 14).
			uid = specs3[13].paramVal
		case 1:
			// Damaged per-test ID (index 14 returns load error -> both paths treat as not-known).
			uid = specs3[14].paramVal
		default:
			uid = deterministicTestUUIDv4("rand-p3-fresh", step+3000)
		}
		assertParityCall("phase3_loaderr", step, "/v1/records?customer_id="+uid, all3)
	}

	// Concurrent fresh-id calls against damaged set must not serialize/hang.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := deterministicTestUUIDv4("rand-p3-conc", id+4000)
			st, _, err := sendDynamicRawHTTPWithDeadline(t, hFast, fastDB, makeRawReq(http.MethodGet, "api.local", "/v1/records?customer_id="+uid, "", "", nil), 3*time.Second)
			if err != nil || st != http.StatusOK {
				errs <- fmt.Errorf("conc goroutine %d: status=%d err=%v", id, st, err)
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
	t.Logf("Q17_QUERY_INDEX_PARITY phase1FastLoads=%d phase1FullLoads=%d allPhasesFullLoads=%d phase2FastPostRestageDelta=0 phase3LoadErrAndConcOK=1",
		fastLoadsAfterBuild, phase1FullLoads, fullDB.reqOnlyLoads.Load())
}

// TestHTTP_OutsideGapFreshCustomerID_DamagedSetBoundsWalksPerPoll verifies that
// even when one recording in a 6,000-mock set fails to load (keeping the
// per-set query index disabled), a fresh-ID poll against 60 route candidates
// caches "not known" for the call and performs at most 2 set walks per poll
// instead of walking once per candidate.
func TestHTTP_OutsideGapFreshCustomerID_DamagedSetBoundsWalksPerPoll(t *testing.T) {
	t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const routeCount = 60
	const totalCount = 6000
	const damagedIdx = 3000

	routeMocks := make([]*models.Mock, 0, routeCount)
	allMocks := make([]*models.Mock, 0, totalCount)
	names := make([]string, 0, routeCount)
	for i := 0; i < routeCount; i++ {
		uid := deterministicTestUUIDv4("dmg-6k-route", i+1)
		m := makeDynHTTPMock(fmt.Sprintf("dmg-notif-%04d", i), http.MethodGet, "api.local", "/notifications?user_id="+uid, "", "", `{"items":[]}`, t0.Add(time.Duration(i+1)*time.Millisecond))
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
		m := makeDynHTTPMock(fmt.Sprintf("dmg-other-%04d", i), http.MethodGet, "svc.local", fmt.Sprintf("/item/%d", i), "", "", `{"ok":true}`, t0.Add(time.Duration(i+1)*time.Millisecond))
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
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for i, m := range allMocks {
			mc := m
			idx := i
			if !visit(mc.Name, func() (*models.Mock, error) {
				if idx == damagedIdx {
					return nil, errors.New("simulated spill corruption")
				}
				return mc, nil
			}) {
				break
			}
		}
		return nil
	})
	mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		for i, m := range allMocks {
			if m == nil || m.Kind != kind {
				continue
			}
			mc := m
			idx := i
			if !visit(mc.Name, func() (*models.Mock, error) {
				if idx == damagedIdx {
					return nil, errors.New("simulated spill corruption")
				}
				return mc, nil
			}) {
				break
			}
		}
		return nil
	})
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

	// Poll 1 builds origin index (1 walk) + attempts query index build (1 walk,
	// fails on damagedIdx and caches negative for the rest of this call).
	// Poll 2 does at most 1 query walk (cached for all 60 candidates).
	for p := 1; p <= 2; p++ {
		before := cdb.reqOnlyLoads.Load()
		uid := deterministicTestUUIDv4("dmg-6k-live", 90000+p)
		st, b, err := sendDynamicRawHTTPWithDeadline(t, h, cdb, makeRawReq(http.MethodGet, "api.local", "/notifications?user_id="+uid, "", "", nil), 5*time.Second)
		if err != nil || st != http.StatusOK || b != `{"items":[]}` {
			t.Fatalf("damaged-set poll #%d failed: status=%d body=%q err=%v", p, st, b, err)
		}
		delta := cdb.reqOnlyLoads.Load() - before
		if delta > 2*totalCount {
			t.Fatalf("damaged-set poll #%d did %d reqOnlyLoads (> %d = 2 walks across %d mocks)", p, delta, 2*totalCount, totalCount)
		}
		t.Logf("DAMAGED_SET_BOUNDED poll=%d candidates=%d set=%d reqOnlyLoadsDelta=%d", p, routeCount, totalCount, delta)
	}
}

// TestHTTP_FastPathsActiveWithURLRedactionRegistered verifies that registering
// the enterprise URL redaction callback (httpint.SetURLRedaction) does NOT
// silently disable HTTP/1.1's per-set query index or StartHerd cold-miss
// coalescing fast paths, asserting real counter reads for both.
func TestHTTP_FastPathsActiveWithURLRedactionRegistered(t *testing.T) {
	httpint.SetURLRedaction(func(_ httpint.URLRedactionSite, _ string) (string, bool) {
		return "", false
	})
	t.Cleanup(func() { httpint.SetURLRedaction(nil) })

	t.Run("per_set_query_index_active_with_url_redaction", func(t *testing.T) {
		t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		const routeCount = 60
		const perTestCount = 600
		routeMocks := make([]*models.Mock, 0, routeCount)
		allMocks := make([]*models.Mock, 0, routeCount+perTestCount)
		names := make([]string, 0, routeCount)
		for i := 0; i < routeCount; i++ {
			uid := deterministicTestUUIDv4("redact-qidx-gap", i+1)
			m := makeDynHTTPMock(fmt.Sprintf("rq-gap-%04d", i), http.MethodGet, "api.local", "/notifications?user_id="+uid, "", "", `{"items":[]}`, t0.Add(time.Duration(i+1)*time.Millisecond))
			m.Spec.HTTPReq.URLParams = map[string]string{"user_id": uid}
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.Consume = models.ConsumeReuse
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
			routeMocks = append(routeMocks, m)
			allMocks = append(allMocks, m)
			names = append(names, m.Name)
		}
		knownPerTestUID := deterministicTestUUIDv4("redact-qidx-pt", 1)
		for i := 0; i < perTestCount; i++ {
			uid := deterministicTestUUIDv4("redact-qidx-pt", i+1)
			m := makeDynHTTPMock(fmt.Sprintf("rq-pt-%04d", i), http.MethodGet, "api.local", "/notifications?user_id="+uid, "", "", `{"items":["owned"]}`, t0.Add(time.Duration(2000+i)*time.Millisecond))
			m.Spec.HTTPReq.URLParams = map[string]string{"user_id": uid}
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
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allMocks {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allMocks {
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

		// Poll 1 warms the per-set query index.
		uid1 := deterministicTestUUIDv4("redact-qidx-live", 1)
		st, b, err := sendDynamicRawHTTPWithDeadline(t, h, cdb, makeRawReq(http.MethodGet, "api.local", "/notifications?user_id="+uid1, "", "", nil), 5*time.Second)
		if err != nil || st != http.StatusOK || b != `{"items":[]}` {
			t.Fatalf("warm poll failed: st=%d body=%q err=%v", st, b, err)
		}
		afterWarm := cdb.reqOnlyLoads.Load()
		if afterWarm == 0 {
			t.Fatalf("expected warm poll to build per-set query index (reqOnlyLoads > 0)")
		}

		// Polls 2..10 must take the cached query index with 0 extra reqOnlyLoads.
		for p := 2; p <= 10; p++ {
			uid := deterministicTestUUIDv4("redact-qidx-live", p)
			st, b, err := sendDynamicRawHTTPWithDeadline(t, h, cdb, makeRawReq(http.MethodGet, "api.local", "/notifications?user_id="+uid, "", "", nil), 5*time.Second)
			if err != nil || st != http.StatusOK || b != `{"items":[]}` {
				t.Fatalf("poll %d failed: st=%d body=%q err=%v", p, st, b, err)
			}
		}
		poll2to10Delta := cdb.reqOnlyLoads.Load() - afterWarm
		if poll2to10Delta != 0 {
			t.Fatalf("with SetURLRedaction registered, polls 2..10 did %d reqOnlyLoads, want 0", poll2to10Delta)
		}

		// Known per-test user_id must still be refused (no cross-serve) with 0 extra loads.
		stKnown, _, errKnown := sendDynamicRawHTTPWithDeadline(t, h, cdb, makeRawReq(http.MethodGet, "api.local", "/notifications?user_id="+knownPerTestUID+"&cursor=cur_live", "", "", nil), 5*time.Second)
		if errKnown != nil || stKnown != http.StatusBadGateway {
			t.Fatalf("known per-test user_id under SetURLRedaction: got st=%d err=%v, want 502", stKnown, errKnown)
		}
		knownDelta := cdb.reqOnlyLoads.Load() - afterWarm
		if knownDelta != 0 {
			t.Fatalf("known per-test lookup under SetURLRedaction did %d extra loads, want 0", knownDelta)
		}
		t.Logf("REDACTION_QUERY_INDEX_FAST warmLoads=%d poll2to10Delta=%d knownDelta=%d", afterWarm, poll2to10Delta, knownDelta)
	})

	t.Run("start_herd_miss_active_with_url_redaction", func(t *testing.T) {
		wasVerify := integrations.ExactViewVerify.Swap(false)
		t.Cleanup(func() { integrations.ExactViewVerify.Store(wasVerify) })

		t0 := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		mocks := make([]*models.Mock, 0, 32)
		names := make([]string, 0, 32)
		for i := 0; i < 32; i++ {
			nm := fmt.Sprintf("rsh-%03d", i)
			m := makeDynHTTPMock(nm, http.MethodGet, "herd.local", fmt.Sprintf("/recorded/%d", i), "", "", `{"ok":true}`, t0.Add(time.Duration(i+1)*time.Millisecond))
			mocks = append(mocks, m)
			names = append(names, nm)
		}
		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-1", Start: t0.Add(10 * time.Minute), End: t0.Add(12 * time.Minute)}})
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool("gap-0", names)
		h := httpint.New(zap.NewNop())

		const callers = 32
		p0 := httpint.HTTPStartHerdProbeCount()
		start := make(chan struct{})
		var (
			wg     sync.WaitGroup
			misses atomic.Int64
		)
		raw := makeRawReq(http.MethodGet, "herd.local", "/never-recorded/redaction-check", "", "", nil)
		for g := 0; g < callers; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				st, _, _ := sendDynamicRawHTTPWithDeadline(t, h, mm, raw, 5*time.Second)
				if st == http.StatusBadGateway {
					misses.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		probes1 := httpint.HTTPStartHerdProbeCount() - p0
		if misses.Load() != callers {
			t.Fatalf("start-herd under SetURLRedaction: got %d/%d 502 misses", misses.Load(), callers)
		}
		if probes1 < 1 || probes1 > 4 {
			t.Fatalf("start-herd under SetURLRedaction ran %d probes for %d callers, want 1..4", probes1, callers)
		}

		p1 := httpint.HTTPStartHerdProbeCount()
		for g := 0; g < 16; g++ {
			st, _, _ := sendDynamicRawHTTPWithDeadline(t, h, mm, raw, 5*time.Second)
			if st != http.StatusBadGateway {
				t.Fatalf("cached burst call %d got st=%d, want 502", g, st)
			}
		}
		probes2 := httpint.HTTPStartHerdProbeCount() - p1
		if probes2 != 0 {
			t.Fatalf("start-herd cached burst under SetURLRedaction ran %d probes, want 0", probes2)
		}
		t.Logf("REDACTION_START_HERD_FAST callers=%d probesBurst1=%d probesBurst2=%d", callers, probes1, probes2)
	})
}
