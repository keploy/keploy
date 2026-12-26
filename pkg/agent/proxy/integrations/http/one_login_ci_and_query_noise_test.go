package http

import (
	"context"
	nethttp "net/http"
	"net/url"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type oneLoginCITestDB struct {
	*outsideConsumeMockDb
	sessionMocks []*models.Mock
	allRecorded  []*models.Mock
	owners       map[string]string
	windows      []models.TestWindow
}

func (d *oneLoginCITestDB) GetSessionMocks() ([]*models.Mock, error) {
	return d.sessionMocks, nil
}

func (d *oneLoginCITestDB) OwnedByTest(m *models.Mock) (bool, bool) {
	if m == nil {
		return false, false
	}
	if _, ok := d.owners[m.Name]; ok {
		return true, true
	}
	return false, true
}

func (d *oneLoginCITestDB) RecordedWindows() []models.TestWindow {
	return d.windows
}

func (d *oneLoginCITestDB) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if kind != models.HTTP {
		return true, nil
	}
	for _, m := range d.allRecorded {
		mk := m
		if !visit(mk.Name, func() (*models.Mock, error) { return mk, nil }) {
			break
		}
	}
	return true, nil
}

func TestStrictHTTP_OneLoginInCI_SeenLiveAndOwnLedger(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	annAuth := basicAuthHeader("ann", "ann-secret-pw")
	bobAuth := basicAuthHeader("bob", "bob-secret-pw")

	t.Run("usbg_before_keeps_bob_unused_and_refuses_ann_once_bob_seen_live", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		mBob1 := makeHTTPUnitMock("bob-1", nethttp.MethodPost, "http://api.local/v1/items",
			map[string]string{"Host": "api.local", "Authorization": bobAuth, "Content-Type": "application/json"},
			`{"item":"note"}`, models.LifetimePerTest, t0.Add(time.Second))
		mBob1.Spec.HTTPResp.Body = `{"user":"bob","n":1}`
		mBob2 := makeHTTPUnitMock("bob-2", nethttp.MethodPost, "http://api.local/v1/items",
			map[string]string{"Host": "api.local", "Authorization": bobAuth, "Content-Type": "application/json"},
			`{"item":"note"}`, models.LifetimePerTest, t0.Add(10*time.Second))
		mBob2.Spec.HTTPResp.Body = `{"user":"bob","n":2}`
		mAnnBg := makeHTTPUnitMock("ann-bg", nethttp.MethodPost, "http://api.local/v1/items",
			map[string]string{"Host": "api.local", "Authorization": annAuth, "Content-Type": "application/json"},
			`{"item":"note"}`, models.LifetimeSession, t0)
		mAnnBg.Spec.HTTPResp.Body = `{"user":"ann","bg":true}`

		db := &oneLoginCITestDB{
			outsideConsumeMockDb: &outsideConsumeMockDb{
				mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				perTest:    []*models.Mock{mBob1},
				testName:   "test-bob-1",
				loginPairs: models.NewHeaderPreferencePairs(),
			},
			sessionMocks: []*models.Mock{mAnnBg},
			allRecorded:  []*models.Mock{mAnnBg, mBob1, mBob2},
			owners:       map[string]string{"bob-1": "test-bob-1", "bob-2": "test-bob-2"},
		}
		core, logs := observer.New(zap.InfoLevel)
		h := &HTTP{Logger: zap.New(core)}
		u, _ := url.Parse("http://api.local/v1/items")
		makeReq := func(auth string) *req {
			return &req{
				method: nethttp.MethodPost,
				url:    u,
				header: nethttp.Header{"Host": {"api.local"}, "Authorization": {auth}, "Content-Type": {"application/json"}},
				body:   []byte(`{"item":"note"}`),
			}
		}

		// Test 1 Call 1: ann's bg write arrives BEFORE bob has ever been seen live.
		// Bob's recording may be served on ann's ledger ONLY (unconsumed for bob).
		ok, stub, _, err := h.match(context.Background(), makeReq(annAuth), db, nil, nil, nil, false, false, false, true, false)
		if err != nil || !ok || stub == nil {
			t.Fatalf("test1 ann call before bob seen: got ok=%v stub=%v err=%v", ok, stub, err)
		}
		// Never leak raw password in notice logs.
		for _, entry := range logs.All() {
			if s := entry.Message + " " + string(rune(0)); s != "" {
				for _, v := range entry.ContextMap() {
					if str, okS := v.(string); okS && (str == "ann-secret-pw" || str == "bob-secret-pw") {
						t.Fatalf("notice leaked raw password: %v", entry.ContextMap())
					}
				}
			}
		}

		// Test 1 Call 2: bob's own write arrives. Bob's recording MUST still be unused!
		ok, stub, _, err = h.match(context.Background(), makeReq(bobAuth), db, nil, nil, nil, false, false, false, true, false)
		if err != nil || !ok || stub == nil || stub.Name != "bob-1" {
			t.Fatalf("test1 bob call must still receive unused bob-1; got ok=%v stub=%v err=%v", ok, stub, err)
		}

		// Test 2: switch open test to test-bob-2. Bob is NOW seen live!
		db.testName = "test-bob-2"
		db.perTest = []*models.Mock{mBob2}

		// Test 2 Call 1: ann's bg write MUST NOT receive bob-2; receives ann-bg instead.
		ok, stub, _, err = h.match(context.Background(), makeReq(annAuth), db, nil, nil, nil, false, false, false, true, false)
		if err != nil {
			t.Fatalf("test2 ann call unexpected error: %v", err)
		}
		if ok && stub != nil && stub.Name == "bob-2" {
			t.Fatalf("test2 ann call must NEVER receive bob-2 once bob was seen live")
		}
		if !ok || stub == nil || stub.Name != "ann-bg" {
			t.Fatalf("test2 ann call expected ann-bg; got ok=%v stub=%v", ok, stub)
		}

		// Test 2 Call 2: bob's own write receives bob-2.
		ok, stub, _, err = h.match(context.Background(), makeReq(bobAuth), db, nil, nil, nil, false, false, false, true, false)
		if err != nil || !ok || stub == nil || stub.Name != "bob-2" {
			t.Fatalf("test2 bob call must receive bob-2; got ok=%v stub=%v err=%v", ok, stub, err)
		}
	})

	t.Run("usbgtwice_oneann_advances_own_ledger_and_keeps_bob_unused", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		mBob1 := makeHTTPUnitMock("bob-a", nethttp.MethodPost, "http://api.local/v1/items",
			map[string]string{"Host": "api.local", "Authorization": bobAuth, "Content-Type": "application/json"},
			`{"item":"note"}`, models.LifetimePerTest, t0.Add(time.Second))
		mBob1.Spec.HTTPResp.Body = `{"step":1}`
		mBob2 := makeHTTPUnitMock("bob-b", nethttp.MethodPost, "http://api.local/v1/items",
			map[string]string{"Host": "api.local", "Authorization": bobAuth, "Content-Type": "application/json"},
			`{"item":"note"}`, models.LifetimePerTest, t0.Add(2*time.Second))
		mBob2.Spec.HTTPResp.Body = `{"step":2}`

		db := &oneLoginCITestDB{
			outsideConsumeMockDb: &outsideConsumeMockDb{
				mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				perTest:    []*models.Mock{mBob1, mBob2},
				testName:   "test-bob-twice",
				loginPairs: models.NewHeaderPreferencePairs(),
			},
			allRecorded: []*models.Mock{mBob1, mBob2},
			owners:      map[string]string{"bob-a": "test-bob-twice", "bob-b": "test-bob-twice"},
		}
		h := &HTTP{Logger: zap.NewNop()}
		u, _ := url.Parse("http://api.local/v1/items")
		makeReq := func(auth string) *req {
			return &req{
				method: nethttp.MethodPost,
				url:    u,
				header: nethttp.Header{"Host": {"api.local"}, "Authorization": {auth}, "Content-Type": {"application/json"}},
				body:   []byte(`{"item":"note"}`),
			}
		}

		// Ann calls twice before bob is seen: gets bob-a then bob-b on ann's ledger.
		ok1, s1, _, err1 := h.match(context.Background(), makeReq(annAuth), db, nil, nil, nil, false, false, false, true, false)
		ok2, s2, _, err2 := h.match(context.Background(), makeReq(annAuth), db, nil, nil, nil, false, false, false, true, false)
		ok3, s3, _, err3 := h.match(context.Background(), makeReq(annAuth), db, nil, nil, nil, false, false, false, true, false)
		if err1 != nil || !ok1 || s1 == nil || s1.Name != "bob-a" {
			t.Fatalf("ann call 1: got ok=%v stub=%v err=%v, want bob-a", ok1, s1, err1)
		}
		if err2 != nil || !ok2 || s2 == nil || s2.Name != "bob-b" {
			t.Fatalf("ann call 2: got ok=%v stub=%v err=%v, want bob-b", ok2, s2, err2)
		}
		if err3 != nil || ok3 || s3 != nil {
			t.Fatalf("ann call 3 (exhausted on ann ledger): got ok=%v stub=%v err=%v, want refused", ok3, s3, err3)
		}

		// Both bob-a and bob-b remained unused in db for bob!
		okB1, sb1, _, errB1 := h.match(context.Background(), makeReq(bobAuth), db, nil, nil, nil, false, false, false, true, false)
		okB2, sb2, _, errB2 := h.match(context.Background(), makeReq(bobAuth), db, nil, nil, nil, false, false, false, true, false)
		if errB1 != nil || !okB1 || sb1 == nil || sb1.Name != "bob-a" {
			t.Fatalf("bob call 1: got ok=%v stub=%v err=%v, want bob-a", okB1, sb1, errB1)
		}
		if errB2 != nil || !okB2 || sb2 == nil || sb2.Name != "bob-b" {
			t.Fatalf("bob call 2: got ok=%v stub=%v err=%v, want bob-b", okB2, sb2, errB2)
		}
	})

	t.Run("signin_set_cookie_marks_both_users_seen_live_before_first_test", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		mSignAlice := makeHTTPUnitMock("sign-alice", nethttp.MethodPost, "http://api.local/totp/mfa/verify",
			map[string]string{"Host": "api.local", "Content-Type": "application/json"},
			`{"account":"store-12","totp":"51111"}`, models.LifetimeSession, t0)
		mSignAlice.Spec.HTTPResp.Header = map[string]string{"Set-Cookie": "sid_totp=alice-sid-1111; Path=/; HttpOnly"}
		mSignAlice.Spec.HTTPResp.Body = `{"ok":true}`
		mSignBob := makeHTTPUnitMock("sign-bob", nethttp.MethodPost, "http://api.local/totp/mfa/verify",
			map[string]string{"Host": "api.local", "Content-Type": "application/json"},
			`{"account":"store-12","totp":"52222"}`, models.LifetimeSession, t0.Add(time.Second))
		mSignBob.Spec.HTTPResp.Header = map[string]string{"Set-Cookie": "sid_totp=bob-sid-2222; Path=/; HttpOnly"}
		mSignBob.Spec.HTTPResp.Body = `{"ok":true}`

		mMeAlice := makeHTTPUnitMock("me-alice", nethttp.MethodGet, "http://api.local/totp/me",
			map[string]string{"Host": "api.local", "Cookie": "sid_totp=alice-sid-1111"},
			"", models.LifetimePerTest, t0.Add(2*time.Second))
		mMeAlice.Spec.HTTPResp.Body = `{"user":"alice"}`

		db := &oneLoginCITestDB{
			outsideConsumeMockDb: &outsideConsumeMockDb{
				mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				perTest:    []*models.Mock{mMeAlice},
				testName:   "test-me-alice",
				loginPairs: models.NewHeaderPreferencePairs(),
			},
			sessionMocks: []*models.Mock{mSignAlice, mSignBob},
			allRecorded:  []*models.Mock{mSignAlice, mSignBob, mMeAlice},
			owners:       map[string]string{"me-alice": "test-me-alice"},
		}
		h := &HTTP{Logger: zap.NewNop()}
		uSign, _ := url.Parse("http://api.local/totp/mfa/verify")
		// Both alice and bob sign in at app start (receiving Set-Cookie).
		okA, _, _, errA := h.match(context.Background(), &req{
			method: nethttp.MethodPost, url: uSign,
			header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
			body:   []byte(`{"account":"store-12","totp":"51111"}`),
		}, db, nil, nil, nil, false, false, false, true, false)
		okB, _, _, errB := h.match(context.Background(), &req{
			method: nethttp.MethodPost, url: uSign,
			header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
			body:   []byte(`{"account":"store-12","totp":"52222"}`),
		}, db, nil, nil, nil, false, false, false, true, false)
		if errA != nil || !okA || errB != nil || !okB {
			t.Fatalf("sign-ins failed: okA=%v errA=%v okB=%v errB=%v", okA, errA, okB, errB)
		}

		// Immediately on test 1 (me-alice), bob's session asks /totp/me:
		// alice-sid-1111 was already issued live at sign-in -> must REFUSE!
		uMe, _ := url.Parse("http://api.local/totp/me")
		okCross, stubCross, _, errCross := h.match(context.Background(), &req{
			method: nethttp.MethodGet, url: uMe,
			header: nethttp.Header{"Host": {"api.local"}, "Cookie": {"sid_totp=bob-sid-2222"}},
		}, db, nil, nil, nil, false, false, false, true, false)
		if errCross != nil || okCross || stubCross != nil {
			t.Fatalf("bob cookie must never receive alice's /me once both signed in; got ok=%v stub=%v err=%v", okCross, stubCross, errCross)
		}
	})

	t.Run("unseen_tenant_header_serves_until_recorded_tenant_seen_live", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		mBob1 := makeHTTPUnitMock("bob-tenant-1", nethttp.MethodPost, "http://api.local/v1/items",
			map[string]string{"Host": "api.local", "X-Tenant-Id": "bob", "Content-Type": "application/json"},
			`{"item":"note"}`, models.LifetimePerTest, t0)
		mBob2 := makeHTTPUnitMock("bob-tenant-2", nethttp.MethodPost, "http://api.local/v1/items",
			map[string]string{"Host": "api.local", "X-Tenant-Id": "bob", "Content-Type": "application/json"},
			`{"item":"note"}`, models.LifetimePerTest, t0.Add(time.Second))
		db := &oneLoginCITestDB{
			outsideConsumeMockDb: &outsideConsumeMockDb{
				mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				perTest:    []*models.Mock{mBob1},
				testName:   "test-tenant-bob-1",
				loginPairs: models.NewHeaderPreferencePairs(),
			},
			allRecorded: []*models.Mock{mBob1, mBob2},
			owners:      map[string]string{"bob-tenant-1": "test-tenant-bob-1", "bob-tenant-2": "test-tenant-bob-2"},
		}
		h := &HTTP{Logger: zap.NewNop()}
		u, _ := url.Parse("http://api.local/v1/items")
		makeTenantReq := func(tenant string) *req {
			return &req{
				method: nethttp.MethodPost,
				url:    u,
				header: nethttp.Header{"Host": {"api.local"}, "X-Tenant-Id": {tenant}, "Content-Type": {"application/json"}},
				body:   []byte(`{"item":"note"}`),
			}
		}
		// Unseen CI tenant "ann" before "bob" is seen live -> served.
		ok, stub, _, err := h.match(context.Background(), makeTenantReq("ann"), db, nil, nil, nil, false, false, false, true, false)
		if err != nil || !ok || stub == nil {
			t.Fatalf("unseen CI tenant before recorded tenant seen live must serve; got ok=%v stub=%v err=%v", ok, stub, err)
		}
		// Now recorded tenant "bob" is seen live on test 2 -> "ann" must refuse.
		db.testName = "test-tenant-bob-2"
		db.perTest = []*models.Mock{mBob2}
		okBob, stubBob, _, errBob := h.match(context.Background(), makeTenantReq("bob"), db, nil, nil, nil, false, false, false, true, false)
		if errBob != nil || !okBob || stubBob == nil {
			t.Fatalf("recorded tenant bob must serve; got ok=%v stub=%v err=%v", okBob, stubBob, errBob)
		}
		mBob3 := makeHTTPUnitMock("bob-tenant-3", nethttp.MethodPost, "http://api.local/v1/items",
			map[string]string{"Host": "api.local", "X-Tenant-Id": "bob", "Content-Type": "application/json"},
			`{"item":"note"}`, models.LifetimePerTest, t0.Add(2*time.Second))
		db.testName = "test-tenant-bob-3"
		db.perTest = []*models.Mock{mBob3}
		db.allRecorded = append(db.allRecorded, mBob3)
		db.owners["bob-tenant-3"] = "test-tenant-bob-3"
		okAfter, stubAfter, _, errAfter := h.match(context.Background(), makeTenantReq("ann"), db, nil, nil, nil, false, false, false, true, false)
		if errAfter != nil || okAfter || stubAfter != nil {
			t.Fatalf("differing tenant must refuse once recorded tenant was seen live; got ok=%v stub=%v err=%v", okAfter, stubAfter, errAfter)
		}
	})
}

func TestStrictHTTP_MarkedQueryValue_OwnRecordingAndOrder(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	t.Run("req_query_noise_honored_in_schema_match", func(t *testing.T) {
		mAlice := makeHTTPUnitMock("mock-alice", nethttp.MethodGet, "http://api.local/ask?note=for+alice+PLKY-4939",
			map[string]string{"Host": "api.local"}, "", models.LifetimePerTest, t0)
		mAlice.Spec.HTTPReq.URLParams = map[string]string{"note": "for alice PLKY-4939"}
		mAlice.Spec.ReqBodyNoise = map[string][]string{"url.query.note": {}}
		mAlice.Spec.HTTPResp.Body = `{"who":"alice"}`

		h := &HTTP{Logger: zap.NewNop()}
		u, _ := url.Parse("http://api.local/ask?note=for+alice+ZZZZ-9999")
		in := &req{method: nethttp.MethodGet, url: u, header: nethttp.Header{"Host": {"api.local"}}}
		matched, err := h.SchemaMatch(context.Background(), in, []*models.Mock{mAlice}, nil, nil, false)
		if err != nil || len(matched) != 1 || matched[0].Name != "mock-alice" {
			t.Fatalf("SchemaMatch must honor mock.Spec.ReqBodyNoise url.query.note; got matched=%v err=%v", matched, err)
		}
	})

	t.Run("cold_cache_preserves_wholly_equal_s22_when_open_test_has_different_unmarked_product", func(t *testing.T) {
		mProd7 := makeHTTPUnitMock("mock-prod-7", nethttp.MethodGet, "http://api.local/products?id=7",
			map[string]string{"Host": "api.local"}, "", models.LifetimePerTest, t0.Add(time.Second))
		mProd7.Spec.HTTPReq.URLParams = map[string]string{"id": "7"}
		mProd7.Spec.HTTPResp.Body = `{"product":7}`

		db := &stubColdCacheMemDb{
			poolOK: true,
			pool: integrations.ColdCacheSet{
				OpenTest: "tc-1",
				Pivot:    1,
				Candidates: []integrations.ColdCacheCandidate{
					{Name: mProd7.Name, OwnerTest: "tc-2", RecordedAt: t0.Add(time.Second), Load: func() (*models.Mock, error) { return mProd7, nil }},
				},
			},
		}
		h := &HTTP{Logger: zap.NewNop()}
		u, _ := url.Parse("http://api.local/products?id=7")
		in := &req{method: nethttp.MethodGet, url: u, header: nethttp.Header{"Host": {"api.local"}}}
		got, ok := h.tryColdCacheRead(context.Background(), in, nil, db, nil, nil, nil, nil, nil, nil)
		if !ok || got == nil || got.Name != "mock-prod-7" {
			t.Fatalf("tryColdCacheRead must preserve wholly-equal read; got ok=%v got=%v", ok, got)
		}
	})

	t.Run("marked_query_orders_fewest_raw_diffs_then_closest_text_both_orders", func(t *testing.T) {
		mAlice := makeHTTPUnitMock("mock-alice", nethttp.MethodGet, "http://api.local/ask?note=for+alice+PLKY-4939&env=prod",
			map[string]string{"Host": "api.local"}, "", models.LifetimePerTest, t0)
		mAlice.Spec.HTTPReq.URLParams = map[string]string{"note": "for alice PLKY-4939", "env": "prod"}
		mAlice.Spec.HTTPResp.Body = `{"who":"alice"}`

		mBob := makeHTTPUnitMock("mock-bob", nethttp.MethodGet, "http://api.local/ask?note=for+bob+AAAA-1111&env=prod",
			map[string]string{"Host": "api.local"}, "", models.LifetimePerTest, t0.Add(time.Second))
		mBob.Spec.HTTPReq.URLParams = map[string]string{"note": "for bob AAAA-1111", "env": "prod"}
		mBob.Spec.HTTPResp.Body = `{"who":"bob"}`

		mExact := makeHTTPUnitMock("mock-exact", nethttp.MethodGet, "http://api.local/ask?note=for+alice+ZZZZ-9999&env=prod",
			map[string]string{"Host": "api.local"}, "", models.LifetimePerTest, t0.Add(2*time.Second))
		mExact.Spec.HTTPReq.URLParams = map[string]string{"note": "for alice ZZZZ-9999", "env": "prod"}
		mExact.Spec.HTTPResp.Body = `{"who":"exact"}`

		u, _ := url.Parse("http://api.local/ask?note=for+alice+ZZZZ-9999&env=prod")
		in := &req{method: nethttp.MethodGet, url: u, header: nethttp.Header{"Host": {"api.local"}}}

		// Reversed order [bob, alice] -> alice wins via word overlap ("for alice").
		best := preferFewestRawQueryDiffsAndOverlap(in, []*models.Mock{mBob, mAlice})
		if len(best) != 1 || best[0].Name != "mock-alice" {
			t.Fatalf("reversed [bob, alice]: want mock-alice, got %v", best)
		}
		// Exact unmasked query [bob, alice, exact] -> exact wins (0 raw diffs < 1 raw diff).
		bestExact := preferFewestRawQueryDiffsAndOverlap(in, []*models.Mock{mBob, mAlice, mExact})
		if len(bestExact) != 1 || bestExact[0].Name != "mock-exact" {
			t.Fatalf("exact vs marked diff: want mock-exact, got %v", bestExact)
		}
	})

	t.Run("marked_query_own_slash_and_spaced_text_beat_non_own_exact_and_honor_url_noise", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		// Case 1: marked slash query param (url.query.slot) own recording beats non-own exact.
		mOwnSlot := makeHTTPUnitMock("slot-own", nethttp.MethodGet, "http://api.local/slot?slot=alice/db",
			map[string]string{"Host": "api.local"}, "", models.LifetimePerTest, t0)
		mOwnSlot.Spec.HTTPReq.URLParams = map[string]string{"slot": "alice/db"}
		mOwnSlot.Spec.ReqBodyNoise = map[string][]string{"url.query.slot": {}}
		mOwnSlot.Spec.HTTPResp.Body = `{"from":"own-slot"}`

		mOtherSlot := makeHTTPUnitMock("slot-other", nethttp.MethodGet, "http://api.local/slot?slot=alice/cache",
			map[string]string{"Host": "api.local"}, "", models.LifetimeSession, t0.Add(time.Second))
		mOtherSlot.Spec.HTTPReq.URLParams = map[string]string{"slot": "alice/cache"}
		mOtherSlot.Spec.ReqBodyNoise = map[string][]string{"url.query.slot": {}}
		mOtherSlot.Spec.HTTPResp.Body = `{"from":"other-slot"}`

		dbSlot := &oneLoginCITestDB{
			outsideConsumeMockDb: &outsideConsumeMockDb{
				mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				perTest:    []*models.Mock{mOwnSlot},
				testName:   "test-slot-1",
				loginPairs: models.NewHeaderPreferencePairs(),
			},
			sessionMocks: []*models.Mock{mOtherSlot},
			allRecorded:  []*models.Mock{mOwnSlot, mOtherSlot},
			owners:       map[string]string{"slot-own": "test-slot-1"},
		}
		h := &HTTP{Logger: zap.NewNop()}
		uSlot, _ := url.Parse("http://api.local/slot?slot=alice/cache")
		ok, stub, _, err := h.match(context.Background(), &req{
			method: nethttp.MethodGet, url: uSlot, header: nethttp.Header{"Host": {"api.local"}},
		}, dbSlot, nil, nil, nil, false, false, false, true, false)
		if err != nil || !ok || stub == nil || stub.Name != "slot-own" {
			t.Fatalf("marked own slash query must beat non-own exact; got ok=%v stub=%v err=%v", ok, stub, err)
		}

		// Case 2: spaced + comma-space query text with global url noise matches own recording.
		mText := makeHTTPUnitMock("text-own", nethttp.MethodGet, "http://api.local/ask?note=Report+for+alice%2C+run+4711",
			map[string]string{"Host": "api.local"}, "", models.LifetimePerTest, t0)
		mText.Spec.HTTPReq.URLParams = map[string]string{"note": "Report for alice, run 4711"}
		mText.Spec.HTTPResp.Body = `{"who":"alice"}`
		dbText := &oneLoginCITestDB{
			outsideConsumeMockDb: &outsideConsumeMockDb{
				mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				perTest:    []*models.Mock{mText},
				testName:   "test-text-1",
				loginPairs: models.NewHeaderPreferencePairs(),
			},
			allRecorded: []*models.Mock{mText},
			owners:      map[string]string{"text-own": "test-text-1"},
		}
		uText, _ := url.Parse("http://api.local/ask?note=Report+for+alice%2C+run+9821")
		ok, stub, _, err = h.match(context.Background(), &req{
			method: nethttp.MethodGet, url: uText, header: nethttp.Header{"Host": {"api.local"}},
		}, dbText, nil, nil, []string{`run [0-9]+`}, false, false, false, true, false)
		if err != nil || !ok || stub == nil || stub.Name != "text-own" {
			t.Fatalf("global url noise must match spaced comma query on own recording; got ok=%v stub=%v err=%v", ok, stub, err)
		}
	})

	t.Run("obfuscated_noise_login_header_not_treated_as_cross_login", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		liveAuth := basicAuthHeader("till", "testonly")
		mAlice := makeHTTPUnitMock("obf-alice", nethttp.MethodPost, "http://api.local/login/session",
			map[string]string{"Host": "api.local", "Authorization": "Bfsru g8orzJ51XRD6tDPxrD2fhAcui2JngrY2", "Content-Type": "application/json"},
			`{"id_token":"tok-alice","client":"shop-web"}`, models.LifetimePerTest, t0)
		mAlice.Noise = []string{`^Bfsru g8orzJ51XRD6tDPxrD2fhAcui2JngrY2$`, `^tok-alice$`}
		mAlice.Spec.HTTPResp.Body = `{"user":"alice"}`

		mZoe := makeHTTPUnitMock("obf-zoe", nethttp.MethodPost, "http://api.local/login/session",
			map[string]string{"Host": "api.local", "Authorization": "Bfsru g8orzJ51XRD6tDPxrD2fhAcui2JngrY2", "Content-Type": "application/json"},
			`{"id_token":"tok-zoe","client":"shop-web"}`, models.LifetimePerTest, t0.Add(time.Second))
		mZoe.Noise = []string{`^Bfsru g8orzJ51XRD6tDPxrD2fhAcui2JngrY2$`, `^tok-zoe$`}
		mZoe.Spec.HTTPResp.Body = `{"user":"zoe"}`

		db := &oneLoginCITestDB{
			outsideConsumeMockDb: &outsideConsumeMockDb{
				mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				perTest:    []*models.Mock{mAlice, mZoe},
				testName:   "test-obf-both",
				loginPairs: models.NewHeaderPreferencePairs(),
			},
			allRecorded: []*models.Mock{mAlice, mZoe},
			owners:      map[string]string{"obf-alice": "test-obf-both", "obf-zoe": "test-obf-both"},
		}
		h := &HTTP{Logger: zap.NewNop()}
		u, _ := url.Parse("http://api.local/login/session")
		ok1, s1, _, err1 := h.match(context.Background(), &req{
			method: nethttp.MethodPost, url: u,
			header: nethttp.Header{"Host": {"api.local"}, "Authorization": {liveAuth}, "Content-Type": {"application/json"}},
			body:   []byte(`{"id_token":"live-tok-1","client":"shop-web"}`),
		}, db, nil, nil, nil, false, false, false, true, false)
		ok2, s2, _, err2 := h.match(context.Background(), &req{
			method: nethttp.MethodPost, url: u,
			header: nethttp.Header{"Host": {"api.local"}, "Authorization": {liveAuth}, "Content-Type": {"application/json"}},
			body:   []byte(`{"id_token":"live-tok-2","client":"shop-web"}`),
		}, db, nil, nil, nil, false, false, false, true, false)
		if err1 != nil || !ok1 || s1 == nil || s1.Name != "obf-alice" {
			t.Fatalf("obf call 1: got ok=%v stub=%v err=%v, want obf-alice", ok1, s1, err1)
		}
		if err2 != nil || !ok2 || s2 == nil || s2.Name != "obf-zoe" {
			t.Fatalf("obf call 2: got ok=%v stub=%v err=%v, want obf-zoe", ok2, s2, err2)
		}
	})
}

func TestStrictHTTP_OutsideGapRead_ExactInSetNotStolenByNeighbor(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	m2401 := makeHTTPUnitMock("gap-2401", nethttp.MethodGet, "http://api.local/ms1now/gap/2401",
		map[string]string{"Host": "api.local"}, "", models.LifetimeSession, t0)
	m2401.Spec.HTTPResp.Body = `{"id":2401}`
	m2402 := makeHTTPUnitMock("gap-2402", nethttp.MethodGet, "http://api.local/ms1now/gap/2402",
		map[string]string{"Host": "api.local"}, "", models.LifetimePerTest, t0.Add(2*time.Second))
	m2402.Spec.HTTPResp.Body = `{"id":2402}`

	db := &oneLoginCITestDB{
		outsideConsumeMockDb: &outsideConsumeMockDb{
			mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
			loginPairs: models.NewHeaderPreferencePairs(),
		},
		sessionMocks: []*models.Mock{m2401},
		allRecorded:  []*models.Mock{m2401, m2402},
		owners:       map[string]string{"gap-2402": "test-future-2"},
		windows:      []models.TestWindow{{TestCase: "test-future-2", Start: t0.Add(time.Second), End: t0.Add(5 * time.Second)}},
	}
	h := &HTTP{Logger: zap.NewNop()}
	u, _ := url.Parse("http://api.local/ms1now/gap/2402")
	in := &req{method: nethttp.MethodGet, url: u, header: nethttp.Header{"Host": {"api.local"}}}
	n := h.newStrictNoiseFor(context.Background(), in, nil, nil, nil)
	live := liveDestination(context.Background(), in)

	// outside second look must NOT serve gap-2401 when exact gap-2402 exists in the recorded set
	// (and belongs to an unstarted future test).
	picked := h.selectOutsideRuleASecondLook(context.Background(), in, live, db, n, []*models.Mock{m2401}, nil)
	if picked != nil {
		t.Fatalf("outside GET /ms1now/gap/2402 must refuse rather than serve gap-2401; got %s", picked.Name)
	}
}

func TestStrictHTTP_OutsideSecondLook_PollReadyAdvancesNonConsuming(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	m1 := makeHTTPUnitMock("poll-1", nethttp.MethodPost, "http://api.local/ready",
		map[string]string{"Host": "api.local", "Content-Type": "application/json"},
		`{"pod":"pod-rec"}`, models.LifetimeSession, t0)
	m1.Spec.HTTPResp.Body = `{"status":"loading-1"}`
	m2 := makeHTTPUnitMock("poll-2", nethttp.MethodPost, "http://api.local/ready",
		map[string]string{"Host": "api.local", "Content-Type": "application/json"},
		`{"pod":"pod-rec"}`, models.LifetimeSession, t0.Add(time.Second))
	m2.Spec.HTTPResp.Body = `{"status":"loading-2"}`
	m3 := makeHTTPUnitMock("poll-3", nethttp.MethodPost, "http://api.local/ready",
		map[string]string{"Host": "api.local", "Content-Type": "application/json"},
		`{"pod":"pod-rec"}`, models.LifetimeSession, t0.Add(2*time.Second))
	m3.Spec.HTTPResp.Body = `{"status":"ready-3"}`

	db := &oneLoginCITestDB{
		outsideConsumeMockDb: &outsideConsumeMockDb{
			mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
			loginPairs: models.NewHeaderPreferencePairs(),
		},
		sessionMocks: []*models.Mock{m1, m2, m3},
		allRecorded:  []*models.Mock{m1, m2, m3},
	}
	h := &HTTP{Logger: zap.NewNop()}
	u, _ := url.Parse("http://api.local/ready")
	in := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"pod":"pod-ci-new"}`),
	}
	n := h.newStrictNoiseFor(context.Background(), in, nil, nil, nil)
	live := liveDestination(context.Background(), in)

	want := []string{"poll-1", "poll-2", "poll-3", "poll-3", "poll-3"}
	for i, w := range want {
		got := h.selectOutsideRuleASecondLook(context.Background(), in, live, db, n, []*models.Mock{m1, m2, m3}, nil)
		if got == nil || got.Name != w {
			t.Fatalf("poll call %d: got %v, want %s", i+1, got, w)
		}
	}
}
