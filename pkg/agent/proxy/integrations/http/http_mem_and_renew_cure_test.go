package http_test

import (
	"fmt"
	"net/http"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func makeLockRenewalMock(name string, ts time.Time, perTest bool) *models.Mock {
	la := ts.Format("2006-01-02 15:04:05.000")
	lu := ts.Add(60 * time.Second).Format("2006-01-02 15:04:05.000")
	body := fmt.Sprintf(`{"lock_until":%q,"locked_at":%q,"locked_by":"shop-5c8d7f9b4-m7n2p"}`, lu, la)
	m := makeHTTPWindowMock(name, http.MethodPut, "http://127.0.0.1:8097/locks/job1", `{"ok":true}`, ts)
	m.Spec.HTTPReq.Body = body
	m.Spec.HTTPReq.Header = map[string]string{
		"Host":           "127.0.0.1:8097",
		"User-Agent":     "Go-http-client/1.1",
		"Connection":     "close",
		"Content-Type":   "application/json",
		"Content-Length": strconv.Itoa(len(body)),
	}
	m.Spec.HTTPResp.Header = map[string]string{
		"Content-Type":   "application/json",
		"Content-Length": "11",
	}
	m.TestModeInfo.Lifetime = models.LifetimePerTest
	m.TestModeInfo.LifetimeDerived = true
	m.TestModeInfo.IsFiltered = perTest
	if !perTest {
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
	}
	return m
}

func cloneMockFresh(src *models.Mock) *models.Mock {
	cp := *src
	cp.TestModeInfo.ID = 0
	cp.TestModeInfo.StagedSet = 0
	cp.TestModeInfo.SortOrder = 0
	return &cp
}

// TestHTTP_OpenTestLockRenewals_PastOwnPool reproduces the open-test renewal
// cap where a test only answers its own ~6 lock renewals (6*6=35 across 6
// tests) and refuses every later renewal even when unspent outside renewals
// exist in the staged set.
func TestHTTP_OpenTestLockRenewals_PastOwnPool(t *testing.T) {
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name        string
		proven      bool
		exactView   bool
		liveNow     time.Time
		sessionLife bool
	}{
		{
			name:        "non_exact_unfiltered_pertest_fresh_copies_moved_clock",
			proven:      false,
			exactView:   false,
			liveNow:     recAt.Add(24 * time.Hour),
			sessionLife: false,
		},
		{
			name:        "non_exact_unfiltered_session_fresh_copies_moved_clock",
			proven:      false,
			exactView:   false,
			liveNow:     recAt.Add(24 * time.Hour),
			sessionLife: true,
		},
		{
			name:        "exact_view_worker_pertest_fresh_copies_moved_clock",
			proven:      true,
			exactView:   true,
			liveNow:     recAt.Add(24 * time.Hour),
			sessionLife: false,
		},
		{
			name:        "exact_view_worker_session_fresh_copies_frozen30s",
			proven:      true,
			exactView:   true,
			liveNow:     recAt.Add(30 * time.Second),
			sessionLife: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provenswitch.Pin(tc.proven)
			t.Cleanup(provenswitch.Unpin)

			var perTest, unfiltered []*models.Mock
			for i := 0; i < 6; i++ {
				ts := recAt.Add(22*time.Second + time.Duration(i)*50*time.Millisecond)
				perTest = append(perTest, makeLockRenewalMock(fmt.Sprintf("tc1-lock-%d", i), ts, true))
			}
			for i := 0; i < 120; i++ {
				ts := recAt.Add(50*time.Second + time.Duration(i)*50*time.Millisecond)
				m := makeLockRenewalMock(fmt.Sprintf("out-lock-%04d", i), ts, false)
				if tc.sessionLife {
					m.TestModeInfo.Lifetime = models.LifetimeSession
					m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
				} else {
					m.TestModeInfo.Lifetime = models.LifetimePerTest
				}
				unfiltered = append(unfiltered, m)
			}

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return tc.liveNow, true })
			mm.ResetForReplaySession()
			mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
				{TestCase: "tc-2", Start: recAt.Add(120 * time.Second), End: recAt.Add(140 * time.Second)},
			})
			all := append(append([]*models.Mock{}, perTest...), unfiltered...)
			// Mirror real DiskMocks: RangeAllRecordedSet returns freshly
			// decoded copies (Id=0, StagedSet=0), not live TreeDb pointers.
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range all {
					mc := m
					if !visit(mc.Name, func() (*models.Mock, error) { return cloneMockFresh(mc), nil }) {
						return nil
					}
				}
				return nil
			})
			// Mirror real replay: initial BaseTime staging installs the
			// seeded cutoff & recorded test windows, then tc-1 opens.
			mm.SetMocksWithWindow(nil, all, models.BaseTime, recAt.Add(15*time.Second))
			mm.SetMocksWithWindow(perTest, unfiltered, recAt.Add(20*time.Second), recAt.Add(40*time.Second))
			if tc.exactView {
				var workerNames []string
				for _, m := range unfiltered {
					workerNames = append(workerNames, m.Name)
				}
				mm.ServeExactWorker(workerNames)
				mm.ServeExactTest("tc-1", perTest)
			}

			h := httpparser.New(zap.NewNop())
			answered := 0
			for i := 0; i < 18; i++ {
				callTS := tc.liveNow.Add(time.Duration(i) * 50 * time.Millisecond)
				body := fmt.Sprintf(`{"lock_until":%q,"locked_at":%q,"locked_by":"shop-7d9f6c5b8-x2k4q"}`,
					callTS.Add(60*time.Second).Format("2006-01-02 15:04:05.000"),
					callTS.Format("2006-01-02 15:04:05.000"))
				code, _, resp := sendRealDoorHTTP(t, h, mm, http.MethodPut, "http://127.0.0.1:8097/locks/job1", body)
				if code == http.StatusOK && resp == `{"ok":true}` {
					answered++
				} else {
					t.Errorf("renewal %d/%d refused: code=%d resp=%q (answered so far=%d)", i+1, 18, code, resp, answered)
					break
				}
			}
			if answered != 18 {
				t.Fatalf("answered %d/18 open-test lock renewals, want 18", answered)
			}
		})
	}
}

// TestHTTP_OpenTestLockRenewals_NegativeGuards verifies that bypassing
// OwnRepeatRead for lock renewals never answers a different lock name and never
// weakens OwnRepeatRead on ordinary non-lock writes.
func TestHTTP_OpenTestLockRenewals_NegativeGuards(t *testing.T) {
	provenswitch.Pin(true)
	t.Cleanup(provenswitch.Unpin)

	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recAt.Add(24 * time.Hour)

	t.Run("different_lock_name_refused", func(t *testing.T) {
		var perTest, unfiltered []*models.Mock
		for i := 0; i < 6; i++ {
			ts := recAt.Add(22*time.Second + time.Duration(i)*50*time.Millisecond)
			perTest = append(perTest, makeLockRenewalMock(fmt.Sprintf("tc1-lock-%d", i), ts, true))
		}
		for i := 0; i < 60; i++ {
			ts := recAt.Add(50*time.Second + time.Duration(i)*50*time.Millisecond)
			m := makeLockRenewalMock(fmt.Sprintf("out-lock-%04d", i), ts, false)
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
			unfiltered = append(unfiltered, m)
		}
		all := append(append([]*models.Mock{}, perTest...), unfiltered...)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.ResetForReplaySession()
		mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return cloneMockFresh(mc), nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, all, models.BaseTime, recAt.Add(15*time.Second))
		mm.SetMocksWithWindow(perTest, unfiltered, recAt.Add(20*time.Second), recAt.Add(40*time.Second))
		var workerNames []string
		for _, m := range unfiltered {
			workerNames = append(workerNames, m.Name)
		}
		mm.ServeExactWorker(workerNames)
		mm.ServeExactTest("tc-1", perTest)

		h := httpparser.New(zap.NewNop())
		body := fmt.Sprintf(`{"lock_until":%q,"locked_at":%q,"locked_by":"shop-7d9f6c5b8-x2k4q"}`,
			liveNow.Add(60*time.Second).Format("2006-01-02 15:04:05.000"),
			liveNow.Format("2006-01-02 15:04:05.000"))
		code, _, resp := sendRealDoorHTTP(t, h, mm, http.MethodPut, "http://127.0.0.1:8097/locks/other-job", body)
		if code != http.StatusBadGateway {
			t.Fatalf("different lock name got code=%d resp=%q, want 502 refusal", code, resp)
		}
	})

	t.Run("non_lock_write_past_own_pool_refused", func(t *testing.T) {
		makeOrderWrite := func(name string, ts time.Time, perTest bool) *models.Mock {
			body := `{"sku":"item-1","qty":1}`
			m := makeHTTPWindowMock(name, http.MethodPost, "http://127.0.0.1:8097/orders", `{"ok":true}`, ts)
			m.Spec.HTTPReq.Body = body
			m.Spec.HTTPReq.Header = map[string]string{
				"Host":           "127.0.0.1:8097",
				"Content-Type":   "application/json",
				"Content-Length": strconv.Itoa(len(body)),
			}
			m.Spec.HTTPResp.Header = map[string]string{
				"Content-Type":   "application/json",
				"Content-Length": "11",
			}
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.IsFiltered = perTest
			if !perTest {
				m.TestModeInfo.Lifetime = models.LifetimeSession
				m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
			}
			return m
		}
		var perTest, unfiltered []*models.Mock
		for i := 0; i < 2; i++ {
			perTest = append(perTest, makeOrderWrite(fmt.Sprintf("tc1-ord-%d", i), recAt.Add(22*time.Second+time.Duration(i)*time.Second), true))
		}
		for i := 0; i < 10; i++ {
			unfiltered = append(unfiltered, makeOrderWrite(fmt.Sprintf("out-ord-%d", i), recAt.Add(50*time.Second+time.Duration(i)*time.Second), false))
		}
		all := append(append([]*models.Mock{}, perTest...), unfiltered...)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.ResetForReplaySession()
		mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
		})
		mm.SetMocksWithWindow(nil, all, models.BaseTime, recAt.Add(15*time.Second))
		mm.SetMocksWithWindow(perTest, unfiltered, recAt.Add(20*time.Second), recAt.Add(40*time.Second))
		var workerNames []string
		for _, m := range unfiltered {
			workerNames = append(workerNames, m.Name)
		}
		mm.ServeExactWorker(workerNames)
		mm.ServeExactTest("tc-1", perTest)

		h := httpparser.New(zap.NewNop())
		for i := 0; i < 2; i++ {
			code, _, _ := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/orders", `{"sku":"item-1","qty":1}`)
			if code != http.StatusOK {
				t.Fatalf("own order write %d/2 got code=%d, want 200", i+1, code)
			}
		}
		code, _, resp := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/orders", `{"sku":"item-1","qty":1}`)
		if code != http.StatusBadGateway {
			t.Fatalf("3rd non-lock write past 2 own recordings got code=%d resp=%q, want 502 (OwnRepeatRead)", code, resp)
		}
	})
}

// TestHTTP_OpenTestLockRenewals_WrapPastAllSessionMocks verifies that once an
// open test exhausts its own lock renewals and every outside LifetimeSession
// renewal has been claimed once in order, renewal N+1 still wraps and answers
// instead of dead-ending on permanent write reservations.
func TestHTTP_OpenTestLockRenewals_WrapPastAllSessionMocks(t *testing.T) {
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recAt.Add(24 * time.Hour)

	for _, tc := range []struct {
		name         string
		proven       bool
		exactView    bool
		betweenTests bool
		sessionLife  bool
		liveNow      time.Time
	}{
		{name: "non_exact_session_wrap", proven: false, exactView: false, sessionLife: true, liveNow: liveNow},
		{name: "non_exact_session_wrap_frozen30s", proven: false, exactView: false, sessionLife: true, liveNow: recAt.Add(30 * time.Second)},
		{name: "exact_view_session_wrap", proven: true, exactView: true, sessionLife: true, liveNow: liveNow},
		{name: "exact_view_pertest_wrap", proven: true, exactView: true, sessionLife: false, liveNow: liveNow},
		{name: "exact_view_session_wrap_frozen30s", proven: true, exactView: true, sessionLife: true, liveNow: recAt.Add(30 * time.Second)},
		{name: "m0_between_tests_lax_wrap_frozen30s", proven: false, exactView: false, betweenTests: true, sessionLife: true, liveNow: recAt.Add(30 * time.Second)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provenswitch.Pin(tc.proven)
			t.Cleanup(provenswitch.Unpin)

			var perTest, unfiltered []*models.Mock
			for i := 0; i < 2; i++ {
				ts := recAt.Add(22*time.Second + time.Duration(i)*50*time.Millisecond)
				perTest = append(perTest, makeLockRenewalMock(fmt.Sprintf("tc1-lock-%d", i), ts, true))
			}
			for i := 0; i < 4; i++ {
				ts := recAt.Add(50*time.Second + time.Duration(i)*50*time.Millisecond)
				m := makeLockRenewalMock(fmt.Sprintf("out-lock-%04d", i), ts, false)
				if tc.sessionLife {
					m.TestModeInfo.Lifetime = models.LifetimeSession
					m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
				} else {
					m.TestModeInfo.Lifetime = models.LifetimePerTest
				}
				unfiltered = append(unfiltered, m)
			}
			all := append(append([]*models.Mock{}, perTest...), unfiltered...)
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return tc.liveNow, true })
			mm.ResetForReplaySession()
			mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
				{TestCase: "tc-2", Start: recAt.Add(120 * time.Second), End: recAt.Add(140 * time.Second)},
			})
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range all {
					mc := m
					if !visit(mc.Name, func() (*models.Mock, error) { return cloneMockFresh(mc), nil }) {
						return nil
					}
				}
				return nil
			})
			mm.SetMocksWithWindow(nil, all, models.BaseTime, recAt.Add(15*time.Second))
			if tc.betweenTests {
				// Simulate tc-1 opening and then closing into the gap
				// (outsideTest=true, exactMatch=false -> M0 laxPasses path).
				mm.SetMocksWithWindow(perTest, unfiltered, recAt.Add(20*time.Second), recAt.Add(40*time.Second))
				mm.SetMocksWithWindow(nil, unfiltered, models.BaseTime, recAt.Add(24*time.Hour))
			} else {
				mm.SetMocksWithWindow(perTest, unfiltered, recAt.Add(20*time.Second), recAt.Add(40*time.Second))
				if tc.exactView {
					var workerNames []string
					for _, m := range unfiltered {
						workerNames = append(workerNames, m.Name)
					}
					mm.ServeExactWorker(workerNames)
					mm.ServeExactTest("tc-1", perTest)
				}
			}

			h := httpparser.New(zap.NewNop())
			const wantCalls = 12 // 2 own + 4 outside + 6 wrap calls (N+1..N+6)
			for i := 0; i < wantCalls; i++ {
				callTS := tc.liveNow.Add(time.Duration(i) * 50 * time.Millisecond)
				body := fmt.Sprintf(`{"lock_until":%q,"locked_at":%q,"locked_by":"shop-7d9f6c5b8-x2k4q"}`,
					callTS.Add(60*time.Second).Format("2006-01-02 15:04:05.000"),
					callTS.Format("2006-01-02 15:04:05.000"))
				code, _, resp := sendRealDoorHTTP(t, h, mm, http.MethodPut, "http://127.0.0.1:8097/locks/job1", body)
				if code != http.StatusOK || resp != `{"ok":true}` {
					t.Fatalf("renewal %d/%d failed: code=%d resp=%q", i+1, wantCalls, code, resp)
				}
			}
			// Even after wrap is active, a different lock name MUST still be refused.
			badBody := fmt.Sprintf(`{"lock_until":%q,"locked_at":%q,"locked_by":"shop-7d9f6c5b8-x2k4q"}`,
				tc.liveNow.Add(90*time.Second).Format("2006-01-02 15:04:05.000"),
				tc.liveNow.Add(30*time.Second).Format("2006-01-02 15:04:05.000"))
			badCode, _, badResp := sendRealDoorHTTP(t, h, mm, http.MethodPut, "http://127.0.0.1:8097/locks/job2", badBody)
			if badCode != http.StatusBadGateway {
				t.Fatalf("different lock name after wrap got code=%d resp=%q, want 502", badCode, badResp)
			}
		})
	}
}

// TestHTTP_NeverRecordedRead_OpenTest_BoundedAlloc measures heap allocations
// across 64 concurrent never-recorded GETs (both identical and distinct IDs)
// during an open test when 400 background recordings share the coarse route.
func TestHTTP_NeverRecordedRead_OpenTest_BoundedAlloc(t *testing.T) {
	provenswitch.Pin(true)
	t.Cleanup(provenswitch.Unpin)
	prevVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() { integrations.ExactViewVerify.Store(prevVerify) })

	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recAt.Add(24 * time.Hour)

	ownMock := makeHTTPWindowMock("tc1-own-1", http.MethodGet, "http://127.0.0.1:8097/api/checkout", `{"status":"ok"}`, recAt.Add(22*time.Second))
	ownMock.Spec.HTTPReq.Header["Host"] = "127.0.0.1:8097"
	ownMock.TestModeInfo.IsFiltered = true
	ownMock.TestModeInfo.Lifetime = models.LifetimePerTest
	ownMock.TestModeInfo.LifetimeDerived = true

	var bgMocks []*models.Mock
	for i := 0; i < 400; i++ {
		id := fmt.Sprintf("order-%06d", 200000+i)
		m := makeHTTPWindowMock(fmt.Sprintf("bg-item-%04d", i), http.MethodGet, "http://127.0.0.1:8097/api/items?id="+id, fmt.Sprintf(`{"id":%q}`, id), recAt.Add(50*time.Second+time.Duration(i)*10*time.Millisecond))
		m.Spec.HTTPReq.Header["Host"] = "127.0.0.1:8097"
		m.TestModeInfo.IsFiltered = false
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.LifetimeDerived = true
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		bgMocks = append(bgMocks, m)
	}

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.ResetForReplaySession()
	mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
	})
	all := append([]*models.Mock{ownMock}, bgMocks...)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range all {
			mc := m
			if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
				return nil
			}
		}
		return nil
	})
	mm.SetMocksWithWindow(nil, all, models.BaseTime, recAt.Add(15*time.Second))
	mm.SetMocksWithWindow([]*models.Mock{ownMock}, bgMocks, recAt.Add(20*time.Second), recAt.Add(40*time.Second))
	var workerNames []string
	for _, m := range bgMocks {
		workerNames = append(workerNames, m.Name)
	}
	mm.ServeExactWorker(workerNames)
	mm.ServeExactTest("tc-1", []*models.Mock{ownMock})

	h := httpparser.New(zap.NewNop())
	// Warm up ShapeBucketIndex once.
	code, _, _ := sendRealDoorHTTP(t, h, mm, http.MethodGet, "http://127.0.0.1:8097/api/items?id=order-999000", "")
	if code != http.StatusBadGateway {
		t.Fatalf("warmup never-recorded read code=%d, want 502", code)
	}

	for _, tc := range []struct {
		name     string
		distinct bool
		maxMB    float64
	}{
		{name: "identical_64_open_test", distinct: false, maxMB: 4.0},
		{name: "distinct_64_open_test", distinct: true, maxMB: 8.0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime.GC()
			var mBefore, mAfter runtime.MemStats
			runtime.ReadMemStats(&mBefore)

			const callers = 64
			var refused atomic.Int32
			var wg sync.WaitGroup
			wg.Add(callers)
			for i := 0; i < callers; i++ {
				id := "order-999999"
				if tc.distinct {
					id = fmt.Sprintf("order-%06d", 999100+i)
				}
				go func(orderID string) {
					defer wg.Done()
					c, _, _ := sendRealDoorHTTP(t, h, mm, http.MethodGet, "http://127.0.0.1:8097/api/items?id="+orderID, "")
					if c == http.StatusBadGateway {
						refused.Add(1)
					}
				}(id)
			}
			wg.Wait()

			runtime.ReadMemStats(&mAfter)
			allocMB := float64(mAfter.TotalAlloc-mBefore.TotalAlloc) / (1024 * 1024)
			t.Logf("%s (400 bg mocks): refused=%d/%d totalAlloc=%.2f MB", tc.name, refused.Load(), callers, allocMB)
			if refused.Load() != callers {
				t.Fatalf("refused=%d/%d, want %d", refused.Load(), callers, callers)
			}
			maxMB := tc.maxMB
			if httpparser.IsRaceOnForTest() {
				maxMB *= 1.5
			}
			if allocMB > maxMB {
				t.Fatalf("totalAlloc=%.2f MB exceeds %.1f MB cap", allocMB, maxMB)
			}
		})
	}
}
