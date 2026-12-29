package proxy

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"testing"
	"time"

	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestStrictHTTP_OneLoginInCIAndOutsideRestart(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	t.Run("opaque_bg_and_intests_serves_single_ci_login_when_test_login_unseen", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")
		const annTok = "Bearer tok-ann-49915e0d7d4b402e3017d010bc1c0e83cac6c797"
		const bobTok = "Bearer tok-bob-9182736455647382910aabbccddeeff001122334"

		// Recorded: background ann spans before and after bob's non-overlapping
		// tests; each test records POST /visits under bob.
		mBgBefore := makeDynHTTPMock("bg-ann-0", http.MethodPost, "api.local", "/visits",
			"application/x-www-form-urlencoded", "page=home", `{"path":"/visits","user":"ann","count":1}`, t0)
		mBgBefore.Spec.HTTPReq.Header["Authorization"] = annTok
		mBgBefore.TestModeInfo.IsFiltered = false
		mBgBefore.TestModeInfo.Lifetime = models.LifetimeSession
		mBgBefore.TestModeInfo.LifetimeDerived = true
		mBgBefore.TestModeInfo.Consume = models.ConsumeReuse

		mBgAfter := makeDynHTTPMock("bg-ann-1", http.MethodPost, "api.local", "/visits",
			"application/x-www-form-urlencoded", "page=home", `{"path":"/visits","user":"ann","count":2}`, t0.Add(40*time.Second))
		mBgAfter.Spec.HTTPReq.Header["Authorization"] = annTok
		mBgAfter.TestModeInfo.IsFiltered = false
		mBgAfter.TestModeInfo.Lifetime = models.LifetimeSession
		mBgAfter.TestModeInfo.LifetimeDerived = true
		mBgAfter.TestModeInfo.Consume = models.ConsumeReuse

		testMocks := make([]*models.Mock, 3)
		windows := make([]models.TestWindow, 3)
		for i := 0; i < 3; i++ {
			start := t0.Add(time.Duration(5+i*10) * time.Second)
			m := makeDynHTTPMock(fmt.Sprintf("bob-t%d", i+1), http.MethodPost, "api.local", "/visits",
				"application/x-www-form-urlencoded", "page=home",
				fmt.Sprintf(`{"path":"/visits","user":"bob","count":%d}`, i+1), start.Add(500*time.Millisecond))
			m.Spec.HTTPReq.Header["Authorization"] = bobTok
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.Consume = models.ConsumeCursorSaturate
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
			testMocks[i] = m
			windows[i] = models.TestWindow{
				TestCase: fmt.Sprintf("test-%d", i+1),
				Start:    start,
				End:      start.Add(4 * time.Second),
			}
		}

		all := append([]*models.Mock{mBgBefore}, testMocks...)
		all = append(all, mBgAfter)
		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows(windows)
		wireRecordedAllForTest(mm, all)
		mm.SetMocksWithWindow(testMocks, []*models.Mock{mBgBefore, mBgAfter}, models.BaseTime, t0.Add(time.Hour))

		h := httpint.New(zap.NewNop())
		// Live CI runs with ann ONLY (bob is never seen live).
		for i := 0; i < 3; i++ {
			mm.ServeExactTest(fmt.Sprintf("test-%d", i+1), []*models.Mock{testMocks[i]})
			st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/visits",
				"application/x-www-form-urlencoded", "page=home",
				map[string]string{"Authorization": annTok})
			want := fmt.Sprintf(`{"path":"/visits","user":"bob","count":%d}`, i+1)
			if st != http.StatusOK || body != want {
				t.Fatalf("test-%d under one-login CI (ann only): got %d %q, want 200 %s", i+1, st, body, want)
			}
		}
	})

	t.Run("interleaved_two_opaque_keys_non_overlapping_tests_ci_single_key", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")
		const searchKey = "Bearer meili-search-key-opaque-1111111111"
		const adminKey = "Bearer meili-admin-key-opaque-2222222222"

		makeTestMock := func(name, method, path, tok, body, resp string, at time.Time) *models.Mock {
			m := makeDynHTTPMock(name, method, "meili.local", path, "application/json", body, resp, at)
			m.Spec.HTTPReq.Header["Authorization"] = tok
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.Consume = models.ConsumeCursorSaturate
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
			return m
		}
		m1 := makeTestMock("meili-1", http.MethodPost, "/indexes/books/documents", adminKey, `{"id":1}`, `{"taskUid":1}`, t0.Add(1*time.Second))
		m2 := makeTestMock("meili-2", http.MethodPost, "/indexes/books/search", searchKey, `{"q":"go"}`, `{"hits":[1]}`, t0.Add(11*time.Second))
		m3 := makeTestMock("meili-3", http.MethodPost, "/indexes/books/documents", adminKey, `{"id":2}`, `{"taskUid":2}`, t0.Add(21*time.Second))
		m4 := makeTestMock("meili-4", http.MethodPost, "/indexes/books/search", searchKey, `{"q":"rust"}`, `{"hits":[2]}`, t0.Add(31*time.Second))
		all := []*models.Mock{m1, m2, m3, m4}

		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: t0, End: t0.Add(5 * time.Second)},
			{TestCase: "tc-2", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
			{TestCase: "tc-3", Start: t0.Add(20 * time.Second), End: t0.Add(25 * time.Second)},
			{TestCase: "tc-4", Start: t0.Add(30 * time.Second), End: t0.Add(35 * time.Second)},
		})
		wireRecordedAllForTest(mm, all)
		mm.SetMocksWithWindow(all, nil, models.BaseTime, t0.Add(time.Hour))

		h := httpint.New(zap.NewNop())
		// Live CI uses adminKey for both indexing and search (searchKey unseen).
		mm.ServeExactTest("tc-1", []*models.Mock{m1})
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "meili.local", "/indexes/books/documents",
			"application/json", `{"id":1}`, map[string]string{"Authorization": adminKey}); st != http.StatusOK || b != `{"taskUid":1}` {
			t.Fatalf("tc-1 index: got %d %q", st, b)
		}
		mm.ServeExactTest("tc-2", []*models.Mock{m2})
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "meili.local", "/indexes/books/search",
			"application/json", `{"q":"go"}`, map[string]string{"Authorization": adminKey}); st != http.StatusOK || b != `{"hits":[1]}` {
			t.Fatalf("tc-2 search under CI adminKey: got %d %q, want 200 {\"hits\":[1]}", st, b)
		}
		mm.ServeExactTest("tc-4", []*models.Mock{m4})
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "meili.local", "/indexes/books/search",
			"application/json", `{"q":"rust"}`, map[string]string{"Authorization": searchKey}); st != http.StatusOK || b != `{"hits":[2]}` {
			t.Fatalf("tc-4 search under searchKey: got %d %q", st, b)
		}
	})

	t.Run("cross_route_other_readable_login_when_recorded_login_unseen", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")
		agentAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("agent:agent-pw"))
		readerAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("reader:reader-pw"))

		mReg := makeDynHTTPMock("reg-agent", http.MethodPost, "api.local", "/v1/register",
			"application/json", `{"node":"dev-1"}`, `{"ok":true,"node":"dev-1"}`, t0.Add(time.Second))
		mReg.Spec.HTTPReq.Header["Authorization"] = agentAuth
		mCfg := makeDynHTTPMock("cfg-reader", http.MethodGet, "api.local", "/v1/config",
			"", "", `{"cfg":"ok"}`, t0.Add(2*time.Second))
		mCfg.Spec.HTTPReq.Header["Authorization"] = readerAuth
		for _, m := range []*models.Mock{mReg, mCfg} {
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.Consume = models.ConsumeReuse
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		}

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(30 * time.Second), true })
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		wireRecordedAllForTest(mm, []*models.Mock{mReg, mCfg})
		mm.SetMocksWithWindow(nil, []*models.Mock{mReg, mCfg}, models.BaseTime, models.BaseTime)
		mm.ServeExactPool(models.PoolKeyNone, []string{mReg.Name, mCfg.Name})

		h := httpint.New(zap.NewNop())
		if st, _ := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/v1/config",
			"", "", map[string]string{"Authorization": readerAuth}); st != http.StatusOK {
			t.Fatalf("GET /v1/config as reader failed: %d", st)
		}
		st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/v1/register",
			"application/json", `{"node":"ci-1"}`, map[string]string{"Authorization": readerAuth})
		if st != http.StatusOK || b != `{"ok":true,"node":"dev-1"}` {
			t.Fatalf("outside write as reader (agent unseen): got %d %q, want 200", st, b)
		}
	})

	t.Run("renamed_ci_tenant_header_unseen_answered_vs_seen_live_refused", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")
		mReg := makeDynHTTPMock("reg-org-dev", http.MethodPost, "api.local", "/v1/register",
			"application/json", `{"node":"dev-1"}`, `{"ok":true,"org":"dev"}`, t0.Add(time.Second))
		mReg.Spec.HTTPReq.Header["X-Org-Id"] = "org-dev"
		mReg.TestModeInfo.IsFiltered = false
		mReg.TestModeInfo.Lifetime = models.LifetimeSession
		mReg.TestModeInfo.LifetimeDerived = true
		mReg.TestModeInfo.Consume = models.ConsumeReuse
		mReg.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession

		// Case A: CI uses org-ci only (org-dev never seen live) -> answered 200.
		mmA := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmA.Close)
		mmA.SetExactMatching(true)
		mmA.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(30 * time.Second), true })
		mmA.ResetForReplaySession()
		mmA.ArmSetFence()
		wireRecordedAllForTest(mmA, []*models.Mock{mReg})
		mmA.SetMocksWithWindow(nil, []*models.Mock{mReg}, models.BaseTime, models.BaseTime)
		mmA.ServeExactPool(models.PoolKeyNone, []string{mReg.Name})

		h := httpint.New(zap.NewNop())
		st, b := sendRawHTTPWithHeaders(t, h, mmA, http.MethodPost, "api.local", "/v1/register",
			"application/json", `{"node":"ci-1"}`, map[string]string{"X-Org-Id": "org-ci"})
		if st != http.StatusOK || b != `{"ok":true,"org":"dev"}` {
			t.Fatalf("outside write with unseen CI X-Org-Id must answer 200: got %d %q", st, b)
		}

		// Case B: once org-dev IS seen live, org-ci MUST stay refused (502).
		mRegB := mReg.ShallowCopy()
		mmB := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmB.Close)
		mmB.SetExactMatching(true)
		mmB.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(30 * time.Second), true })
		mmB.ResetForReplaySession()
		mmB.ArmSetFence()
		wireRecordedAllForTest(mmB, []*models.Mock{mRegB})
		mmB.SetMocksWithWindow(nil, []*models.Mock{mRegB}, models.BaseTime, models.BaseTime)
		mmB.ServeExactPool(models.PoolKeyNone, []string{mRegB.Name})
		if st1, _ := sendRawHTTPWithHeaders(t, h, mmB, http.MethodPost, "api.local", "/v1/register",
			"application/json", `{"node":"dev-1"}`, map[string]string{"X-Org-Id": "org-dev"}); st1 != http.StatusOK {
			t.Fatalf("org-dev setup call failed: %d", st1)
		}
		if st2, b2 := sendRawHTTPWithHeaders(t, h, mmB, http.MethodPost, "api.local", "/v1/register",
			"application/json", `{"node":"ci-1"}`, map[string]string{"X-Org-Id": "org-ci"}); st2 != http.StatusBadGateway {
			t.Fatalf("after org-dev seen live, org-ci must be refused (502): got %d %q", st2, b2)
		}
	})

	t.Run("single_recording_restart_changed_write_answered", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")
		mOrd := makeDynHTTPMock("ord-1", http.MethodPost, "api.local", "/v1/orders",
			"application/json", `{"customer":"c-17","amount":100}`, `{"order":"ord-001"}`, t0.Add(time.Second))
		mOrd.Spec.HTTPResp.StatusCode = http.StatusCreated
		mOrd.TestModeInfo.IsFiltered = false
		mOrd.TestModeInfo.Lifetime = models.LifetimeSession
		mOrd.TestModeInfo.LifetimeDerived = true
		mOrd.TestModeInfo.Consume = models.ConsumeReuse
		mOrd.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(30 * time.Second), true })
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		wireRecordedAllForTest(mm, []*models.Mock{mOrd})
		mm.SetMocksWithWindow(nil, []*models.Mock{mOrd}, models.BaseTime, models.BaseTime)
		mm.ServeExactPool(models.PoolKeyNone, []string{mOrd.Name})

		h := httpint.New(zap.NewNop())
		if st1, b1 := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/v1/orders",
			"application/json", `{"customer":"c-17","amount":100}`, nil); st1 != http.StatusCreated || b1 != `{"order":"ord-001"}` {
			t.Fatalf("first start write failed: %d %q", st1, b1)
		}
		if st2, b2 := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/v1/orders",
			"application/json", `{"customer":"c-17","amount":250}`, nil); st2 != http.StatusCreated || b2 != `{"order":"ord-001"}` {
			t.Fatalf("restart changed write on single recording must answer 201: got %d %q", st2, b2)
		}
	})
}
