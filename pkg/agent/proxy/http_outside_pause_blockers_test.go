package proxy

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestHTTPOutsidePause_ChangedCallsAndFits pins changed reads between tests
// and at startup, changed writes with unused recordings, answer-based data-free
// detection, repeated CI sign-in between tests, order-independent repeated
// query parameters, single-login query API key handling inside a test, Fits
// ordering/open-test enforcement, and two-worker open-test ok heartbeats.
func TestHTTPOutsidePause_ChangedCallsAndFits(t *testing.T) {
	uuidFor := func(group, idx int) string {
		return fmt.Sprintf("22222222-%04x-4000-8000-%012x", group, idx)
	}

	t.Run("changed_read_between_tests_and_startup_repeat", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(20 * time.Second), End: base.Add(25 * time.Second)},
			{TestCase: "test-2", Start: base.Add(40 * time.Second), End: base.Add(45 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(21*time.Second))
		t2 := makeOutsidePauseTestMock("t2", "/t/2", `{"t":2}`, base.Add(41*time.Second))
		mkRead := func(name, path, resp string, at time.Time, urlParams map[string]string) *models.Mock {
			m := makeRealStoreHTTPMock(name, http.MethodGet, "api.joined.local", path, nil, "", resp, at)
			m.Spec.HTTPReq.URLParams = urlParams
			m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.Consume = models.ConsumeReuse
			return m
		}

		// 1) Single-path and 2-path GET /config/<uuid> (tests !solePathValue too).
		// 2) GET /latest.json?app_id=<dev-token-16+> (polled twice before test-1 & between tests).
		// 3) GET /registry/<16+-char-pod-name> (polled twice before test-1 & between tests).
		// 4) GET /config?instanceId=<uuid> (between tests).
		// 5) POST /graphql read-only with new UUID in JSON body (between tests).
		// 6) GET /account?customer_id=<uuid> (fresh app-made UUID answers 200;
		//    plain-word customer_id=bob vs alice stays refused 502).
		mCfg1 := mkRead("cfg-uuid-1", "/config/"+uuidFor(1, 1), `{"cfg":"1"}`, base.Add(1*time.Second), nil)
		mCfg2 := mkRead("cfg-uuid-2", "/config/"+uuidFor(1, 2), `{"cfg":"2"}`, base.Add(2*time.Second), nil)
		mCfgSolo := mkRead("cfg-solo-1", "/solo-config/"+uuidFor(2, 1), `{"solo":true}`, base.Add(3*time.Second), nil)
		mLatest := mkRead("latest-appid", "/latest.json?app_id=devappkey1234567890ab", `{"ver":"1.0"}`, base.Add(4*time.Second), map[string]string{"app_id": "devappkey1234567890ab"})
		mReg := mkRead("registry-pod", "/registry/workerpoddev12345678", `{"registered":true}`, base.Add(5*time.Second), nil)
		mInst := mkRead("cfg-inst", "/config?instanceId="+uuidFor(3, 1), `{"inst":true}`, base.Add(6*time.Second), map[string]string{"instanceId": uuidFor(3, 1)})
		mGQL := makeRealStoreHTTPMock("gql-read", http.MethodPost, "api.joined.local", "/graphql",
			map[string]string{"Content-Type": "application/json"},
			fmt.Sprintf(`{"query":"query GetCfg { cfg }","variables":{"runId":%q}}`, uuidFor(4, 1)),
			`{"data":{"cfg":"ok"}}`, base.Add(7*time.Second))
		mGQL.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
		mGQL.TestModeInfo.IsFiltered = false
		mGQL.TestModeInfo.Lifetime = models.LifetimeSession
		mGQL.TestModeInfo.Consume = models.ConsumeReuse
		mCust := mkRead("acct-cust", "/account?customer_id="+uuidFor(5, 1), `{"customer":"A"}`, base.Add(8*time.Second), map[string]string{"customer_id": uuidFor(5, 1)})
		mCustWord := mkRead("acct-word", "/account-word?customer_id=alice", `{"customer":"alice"}`, base.Add(9*time.Second), map[string]string{"customer_id": "alice"})

		pool := []*models.Mock{mCfg1, mCfg2, mCfgSolo, mLatest, mReg, mInst, mGQL, mCust, mCustWord}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2}, pool)
		parser := httpint.New(zap.NewNop())

		// App start (before test-1): poll /latest.json and /registry twice with CI values.
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		for i := 1; i <= 2; i++ {
			if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.joined.local",
				fmt.Sprintf("/latest.json?app_id=ciappkey99999999990%d", i), nil, ""); st != http.StatusOK || !strings.Contains(b, `"1.0"`) {
				t.Fatalf("startup /latest.json call %d got (%d, %q), want 200", i, st, b)
			}
			if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.joined.local",
				fmt.Sprintf("/registry/workerpodci99999990%d", i), nil, ""); st != http.StatusOK || !strings.Contains(b, `"registered":true`) {
				t.Fatalf("startup /registry call %d got (%d, %q), want 200", i, st, b)
			}
		}

		// Pause 1 (between test-1 and test-2): all changed reads MUST answer 200.
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.joined.local", "/config/"+uuidFor(9, 1), nil, ""); st != http.StatusOK || !strings.Contains(b, `"cfg"`) {
			t.Fatalf("gap 2-path /config/<uuid> got (%d, %q), want 200", st, b)
		}
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.joined.local", "/solo-config/"+uuidFor(9, 2), nil, ""); st != http.StatusOK || !strings.Contains(b, `"solo":true`) {
			t.Fatalf("gap 1-path /solo-config/<uuid> got (%d, %q), want 200", st, b)
		}
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.joined.local", "/latest.json?app_id=ciappkey888888888801", nil, ""); st != http.StatusOK || !strings.Contains(b, `"1.0"`) {
			t.Fatalf("gap /latest.json?app_id=<CI> got (%d, %q), want 200", st, b)
		}
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.joined.local", "/registry/workerpodci888888801", nil, ""); st != http.StatusOK || !strings.Contains(b, `"registered":true`) {
			t.Fatalf("gap /registry/<pod> got (%d, %q), want 200", st, b)
		}
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.joined.local", "/config?instanceId="+uuidFor(9, 3), nil, ""); st != http.StatusOK || !strings.Contains(b, `"inst":true`) {
			t.Fatalf("gap /config?instanceId=<uuid> got (%d, %q), want 200", st, b)
		}
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.joined.local", "/graphql",
			map[string]string{"Content-Type": "application/json"},
			fmt.Sprintf(`{"query":"query GetCfg { cfg }","variables":{"runId":%q}}`, uuidFor(9, 4))); st != http.StatusOK || !strings.Contains(b, `"cfg":"ok"`) {
			t.Fatalf("gap POST /graphql read with new UUID got (%d, %q), want 200", st, b)
		}
		// Fresh app-made UUID in customer_id answers 200 (Q18); plain-word
		// customer_id=bob against recorded alice stays refused (502).
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.joined.local", "/account?customer_id="+uuidFor(9, 5), nil, ""); st != http.StatusOK || !strings.Contains(b, `"customer":"A"`) {
			t.Fatalf("gap /account?customer_id=<fresh-uuid> got (%d, %q), want 200", st, b)
		}
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.joined.local", "/account-word?customer_id=bob", nil, ""); st != http.StatusBadGateway {
			t.Fatalf("gap /account-word?customer_id=bob must refuse 502, got (%d, %q)", st, b)
		}
	})

	t.Run("changed_write_with_unused_recording", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
			{TestCase: "test-2", Start: base.Add(40 * time.Second), End: base.Add(45 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		t2 := makeOutsidePauseTestMock("t2", "/t/2", `{"t":2}`, base.Add(41*time.Second))

		// 1) Two unused recordings in Pause 1 with unclear body fields (seq + host).
		ev1 := makeOutsidePauseHTTPMock("ev-p1-1", "/events", `{"seq":41,"host":"pod-a"}`, `{"id":901}`, base.Add(20*time.Second))
		ev2 := makeOutsidePauseHTTPMock("ev-p1-2", "/events", `{"seq":42,"host":"pod-a"}`, `{"id":902}`, base.Add(21*time.Second))
		// 2) Single recording with changed path segment (POST /orders/9 vs /orders/7).
		ord1 := makeOutsidePauseHTTPMock("ord-p1-1", "/orders/7", `{"item":"book"}`, `{"order":7}`, base.Add(22*time.Second))
		// 3) K8s lease PUT with new holderIdentity.
		lease1 := makeRealStoreHTTPMock("lease-p1-1", http.MethodPut, "api.pause.local", "/apis/coordination.k8s.io/v1/namespaces/default/leases/worker",
			map[string]string{"Content-Type": "application/json"},
			`{"spec":{"holderIdentity":"pod-a","leaseTransitions":1}}`, `{"metadata":{"resourceVersion":"101"}}`, base.Add(23*time.Second))
		lease1.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
		lease1.TestModeInfo.IsFiltered = false
		lease1.TestModeInfo.Lifetime = models.LifetimeSession
		lease1.TestModeInfo.Consume = models.ConsumeReuse

		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2}, []*models.Mock{ev1, ev2, ord1, lease1})
		parser := httpint.New(zap.NewNop())

		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/events",
			map[string]string{"Content-Type": "application/json"}, `{"seq":43,"host":"pod-b"}`); st != http.StatusOK || b != `{"id":901}` {
			t.Fatalf("gap /events call 1 got (%d, %q), want (200, id=901)", st, b)
		}
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/events",
			map[string]string{"Content-Type": "application/json"}, `{"seq":44,"host":"pod-b"}`); st != http.StatusOK || b != `{"id":902}` {
			t.Fatalf("gap /events call 2 got (%d, %q), want (200, id=902)", st, b)
		}
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/events",
			map[string]string{"Content-Type": "application/json"}, `{"seq":45,"host":"pod-b"}`); st == http.StatusOK {
			t.Fatalf("gap /events call 3 (exhausted) unexpectedly answered %q, want refusal", b)
		}
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/orders/9",
			map[string]string{"Content-Type": "application/json"}, `{"item":"book"}`); st != http.StatusOK || b != `{"order":7}` {
			t.Fatalf("gap single-rec POST /orders/9 got (%d, %q), want (200, order=7)", st, b)
		}
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPut, "api.pause.local", "/apis/coordination.k8s.io/v1/namespaces/default/leases/worker",
			map[string]string{"Content-Type": "application/json"}, `{"spec":{"holderIdentity":"pod-b","leaseTransitions":3}}`); st != http.StatusOK || !strings.Contains(b, `"101"`) {
			t.Fatalf("gap k8s lease PUT got (%d, %q), want 200", st, b)
		}
	})

	t.Run("data_free_from_recorded_answers", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
			{TestCase: "test-2", Start: base.Add(40 * time.Second), End: base.Add(45 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		t2 := makeOutsidePauseTestMock("t2", "/t/2", `{"t":2}`, base.Add(41*time.Second))

		cases := []struct {
			name string
			path string
			resp string
			ct   string
		}{
			{"plain_ok", "/heartbeat/ok", "ok", "text/plain"},
			{"plain_pong", "/heartbeat/pong", "pong", "text/plain"},
			{"status_up", "/heartbeat/up", `{"status":"UP"}`, "application/json"},
			{"code_zero", "/heartbeat/code", `{"code":0}`, "application/json"},
			{"partial_success", "/v1/metrics", `{"partialSuccess":{}}`, "application/json"},
			{"equal_custom_ack", "/webhook/notify", `{"ack":"accepted","region":"us-east"}`, "application/json"},
		}
		var pool []*models.Mock
		for idx, tc := range cases {
			for k := 1; k <= 2; k++ {
				m := makeOutsidePauseHTTPMock(
					fmt.Sprintf("hb-%s-%d", tc.name, k),
					tc.path,
					fmt.Sprintf(`{"instance":%q}`, uuidFor(30+idx, k)),
					tc.resp,
					base.Add(time.Duration(18+k)*time.Second),
				)
				m.Spec.HTTPResp.Header["Content-Type"] = tc.ct
				m.Spec.HTTPResp.Header["X-Response-Time"] = fmt.Sprintf("%dms", 10+k)
				pool = append(pool, m)
			}
		}
		// Single recording POST /heartbeat/solo {"host":"pod-a"} -> "ok", called by pod-b.
		mSolo := makeOutsidePauseHTTPMock("hb-solo-1", "/heartbeat/solo", `{"host":"pod-a"}`, "ok", base.Add(22*time.Second))
		mSolo.Spec.HTTPResp.Header["Content-Type"] = "text/plain"
		pool = append(pool, mSolo)

		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2}, pool)
		parser := httpint.New(zap.NewNop())

		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

		// Ask N+1 (3 times vs 2 recorded) in Pause 1.
		for idx, tc := range cases {
			for k := 1; k <= 3; k++ {
				st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", tc.path,
					map[string]string{"Content-Type": "application/json"},
					fmt.Sprintf(`{"instance":%q}`, uuidFor(60+idx, k)))
				if st != http.StatusOK || b != tc.resp {
					t.Fatalf("p1 %s call %d got (%d, %q), want (200, %q)", tc.name, k, st, b, tc.resp)
				}
			}
		}
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/heartbeat/solo",
			map[string]string{"Content-Type": "application/json"}, `{"host":"pod-b"}`); st != http.StatusOK || b != "ok" {
			t.Fatalf("p1 single-rec /heartbeat/solo pod-b got (%d, %q), want (200, \"ok\")", st, b)
		}

		// And again after test-2 closes (Pause 2).
		mm.ServeExactTest("test-2", []*models.Mock{t2})
		mm.ServeExactPoolWithTrailing("p2", poolNames, nil, nil)
		for idx, tc := range cases {
			st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", tc.path,
				map[string]string{"Content-Type": "application/json"},
				fmt.Sprintf(`{"instance":%q}`, uuidFor(80+idx, 1)))
			if st != http.StatusOK || b != tc.resp {
				t.Fatalf("p2 %s after test-2 got (%d, %q), want (200, %q)", tc.name, st, b, tc.resp)
			}
		}
	})

	t.Run("repeated_signin_between_tests_and_n_plus_1", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(20 * time.Second), End: base.Add(25 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(21*time.Second))

		mJSON := makeOutsidePauseHTTPMock("login-json", "/login",
			`{"username":"dev","password":"dev-password-1"}`, `{"access_token":"tok-json"}`, base.Add(1*time.Second))
		mFormPW := makeRealStoreHTTPMock("login-form-pw", http.MethodPost, "api.pause.local", "/oauth/token",
			map[string]string{"Content-Type": "application/x-www-form-urlencoded"},
			"grant_type=password&username=dev&password=dev-password-1", `{"access_token":"tok-form"}`, base.Add(2*time.Second))
		mFormPW.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
		mFormPW.TestModeInfo.IsFiltered = false
		mFormPW.TestModeInfo.Lifetime = models.LifetimeSession
		mFormPW.TestModeInfo.Consume = models.ConsumeReuse
		mFormCC := makeRealStoreHTTPMock("login-form-cc", http.MethodPost, "api.pause.local", "/oauth2/token",
			map[string]string{"Content-Type": "application/x-www-form-urlencoded"},
			"grant_type=client_credentials&client_id=dev-client&client_secret=dev-sec", `{"access_token":"tok-cc"}`, base.Add(3*time.Second))
		mFormCC.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
		mFormCC.TestModeInfo.IsFiltered = false
		mFormCC.TestModeInfo.Lifetime = models.LifetimeSession
		mFormCC.TestModeInfo.Consume = models.ConsumeReuse
		mVault := makeOutsidePauseHTTPMock("login-vault", "/v1/auth/approle/login",
			`{"role_id":"dev-role-id","secret_id":"dev-secret-short"}`, `{"auth":{"client_token":"hvs.dev"}}`, base.Add(4*time.Second))

		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, []*models.Mock{mJSON, mFormPW, mFormCC, mVault})
		parser := httpint.New(zap.NewNop())

		// Before test-1 AND between tests AND N+1 with CI credentials (recorded "dev" never seen live).
		checkLogins := func(phase string) {
			if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/login",
				map[string]string{"Content-Type": "application/json"}, `{"username":"ci-user","password":"ci-password-2"}`); st != http.StatusOK || !strings.Contains(b, "tok-json") {
				t.Fatalf("%s JSON /login got (%d, %q), want 200 tok-json", phase, st, b)
			}
			if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/oauth/token",
				map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, "grant_type=password&username=ci-user&password=ci-password-2"); st != http.StatusOK || !strings.Contains(b, "tok-form") {
				t.Fatalf("%s form password /oauth/token got (%d, %q), want 200 tok-form", phase, st, b)
			}
			if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/oauth2/token",
				map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, "grant_type=client_credentials&client_id=ci-client&client_secret=ci-sec"); st != http.StatusOK || !strings.Contains(b, "tok-cc") {
				t.Fatalf("%s form client_credentials /oauth2/token got (%d, %q), want 200 tok-cc", phase, st, b)
			}
			if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v1/auth/approle/login",
				map[string]string{"Content-Type": "application/json"}, `{"role_id":"ci-role-id","secret_id":"ci-secret-short"}`); st != http.StatusOK || !strings.Contains(b, "hvs.dev") {
				t.Fatalf("%s Vault approle login got (%d, %q), want 200 hvs.dev", phase, st, b)
			}
		}

		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		checkLogins("startup")
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)
		checkLogins("gap_call_1")
		checkLogins("gap_call_2_n_plus_1")

		// Negative control: when the recorded user "dev" WAS seen live, another
		// user "other" MUST be refused (502).
		mJSON2 := makeOutsidePauseHTTPMock("login-json-seen", "/login",
			`{"username":"dev","password":"dev-password-1"}`, `{"access_token":"tok-dev"}`, base.Add(1*time.Second))
		mmSeen, seenPool := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, []*models.Mock{mJSON2})
		mmSeen.ServeExactPool(models.PoolKeyNone, seenPool)
		if st, _ := sendRealStoreHTTP(t, parser, mmSeen, http.MethodPost, "api.pause.local", "/login",
			map[string]string{"Content-Type": "application/json"}, `{"username":"dev","password":"dev-password-1"}`); st != http.StatusOK {
			t.Fatalf("seen-live setup for dev got %d, want 200", st)
		}
		mmSeen.ServeExactTest("test-1", []*models.Mock{t1})
		mmSeen.ServeExactPoolWithTrailing("p1", seenPool, nil, nil)
		if st, b := sendRealStoreHTTP(t, parser, mmSeen, http.MethodPost, "api.pause.local", "/login",
			map[string]string{"Content-Type": "application/json"}, `{"username":"other","password":"other-pw"}`); st != http.StatusBadGateway {
			t.Fatalf("gap /login for other after dev was seen live must refuse 502, got (%d, %q)", st, b)
		}
	})

	t.Run("repeated_query_param_order", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(20 * time.Second), End: base.Add(25 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(21*time.Second))
		for _, withAuth := range []bool{false, true} {
			hdrs := map[string]string{}
			if withAuth {
				hdrs["Authorization"] = "Bearer fixed-token-123456"
			}
			m := makeRealStoreHTTPMock(fmt.Sprintf("items-order-%v", withAuth), http.MethodGet, "api.pause.local", "/items?ids=1&ids=2&ids=3", hdrs, "", `{"items":[1,2,3]}`, base.Add(1*time.Second))
			m.Spec.HTTPReq.URLParams = map[string]string{"ids": "1, 2, 3"}
			m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.Consume = models.ConsumeReuse

			mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, []*models.Mock{m})
			parser := httpint.New(zap.NewNop())

			// App start: first call exact, second call reordered after use.
			mm.ServeExactPool(models.PoolKeyNone, poolNames)
			if st, _ := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.pause.local", "/items?ids=1&ids=2&ids=3", hdrs, ""); st != http.StatusOK {
				t.Fatalf("withAuth=%v startup exact got %d, want 200", withAuth, st)
			}
			if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.pause.local", "/items?ids=3&ids=1&ids=2", hdrs, ""); st != http.StatusOK || !strings.Contains(b, "[1,2,3]") {
				t.Fatalf("withAuth=%v startup reordered after use got (%d, %q), want 200", withAuth, st, b)
			}
			// Gap between tests: reordered list MUST answer 200.
			mm.ServeExactTest("test-1", []*models.Mock{t1})
			mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)
			if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.pause.local", "/items?ids=3&ids=1&ids=2", hdrs, ""); st != http.StatusOK || !strings.Contains(b, "[1,2,3]") {
				t.Fatalf("withAuth=%v gap reordered got (%d, %q), want 200", withAuth, st, b)
			}
		}
	})

	t.Run("single_login_api_key_in_query_inside_test", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(20 * time.Second), End: base.Add(25 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(21*time.Second))

		// Case 1: ONE startup recording GET /geocode?q=berlin&key=AIza... (39 chars,
		// bare-key API-key proof) -> inside test-1 with CI key must answer 200.
		devKey := "AIzaSyDevKey111111111111111111111111111"
		ciKey := "AIzaSyCiKey2222222222222222222222222222"
		mGeo := makeRealStoreHTTPMock("geo-boot-1", http.MethodGet, "api.pause.local", "/geocode?q=berlin&key="+devKey, nil, "", `{"lat":52.52}`, base.Add(1*time.Second))
		mGeo.Spec.HTTPReq.URLParams = map[string]string{"q": "berlin", "key": devKey}
		mGeo.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
		mGeo.TestModeInfo.IsFiltered = false
		mGeo.TestModeInfo.Lifetime = models.LifetimeSession
		mGeo.TestModeInfo.Consume = models.ConsumeReuse

		mm1, pool1 := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, []*models.Mock{mGeo})
		parser := httpint.New(zap.NewNop())
		mm1.ServeExactPool(models.PoolKeyNone, pool1)
		mm1.ServeExactTest("test-1", []*models.Mock{t1})
		if st, b := sendRealStoreHTTP(t, parser, mm1, http.MethodGet, "api.pause.local", "/geocode?q=berlin&key="+ciKey, nil, ""); st != http.StatusOK || !strings.Contains(b, "52.52") {
			t.Fatalf("inside test-1 single-login API key query got (%d, %q), want 200", st, b)
		}

		// Case 2 (negative control): TWO different users' keys recorded at startup ->
		// inside test-1 another user's key stays refused (502).
		keyA := "userAKey11111111111111111111"
		keyB := "userBKey22222222222222222222"
		keyC := "userCKey33333333333333333333"
		mGeoA := makeRealStoreHTTPMock("geo-user-a", http.MethodGet, "api.pause.local", "/geocode?q=berlin&key="+keyA, nil, "", `{"lat":52.52,"u":"A"}`, base.Add(1*time.Second))
		mGeoA.Spec.HTTPReq.URLParams = map[string]string{"q": "berlin", "key": keyA}
		mGeoA.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
		mGeoA.TestModeInfo.IsFiltered = false
		mGeoA.TestModeInfo.Lifetime = models.LifetimeSession
		mGeoA.TestModeInfo.Consume = models.ConsumeReuse
		mGeoB := makeRealStoreHTTPMock("geo-user-b", http.MethodGet, "api.pause.local", "/geocode?q=berlin&key="+keyB, nil, "", `{"lat":52.52,"u":"B"}`, base.Add(2*time.Second))
		mGeoB.Spec.HTTPReq.URLParams = map[string]string{"q": "berlin", "key": keyB}
		mGeoB.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
		mGeoB.TestModeInfo.IsFiltered = false
		mGeoB.TestModeInfo.Lifetime = models.LifetimeSession
		mGeoB.TestModeInfo.Consume = models.ConsumeReuse

		mm2, pool2 := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, []*models.Mock{mGeoA, mGeoB})
		mm2.ServeExactPool(models.PoolKeyNone, pool2)
		mm2.ServeExactTest("test-1", []*models.Mock{t1})
		if st, b := sendRealStoreHTTP(t, parser, mm2, http.MethodGet, "api.pause.local", "/geocode?q=berlin&key="+keyC, nil, ""); st != http.StatusBadGateway {
			t.Fatalf("inside test-1 two-user API key query must refuse 502, got (%d, %q)", st, b)
		}
	})

	t.Run("fits_open_test_never_serves_non_fitting_and_gap_prefers_fitting", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		base := now.Add(-2 * time.Hour)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
			{TestCase: "test-2", Start: base.Add(40 * time.Second), End: base.Add(45 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		t2 := makeOutsidePauseTestMock("t2", "/t/2", `{"t":2}`, base.Add(41*time.Second))
		// Note: beta is recorded BEFORE alpha in the same pause.
		mBeta := makeOutsidePauseHTTPMock("fits-beta", "/v_fits_shape",
			fmt.Sprintf(`{"worker":"beta","ts":%q}`, base.Add(20*time.Second).Format(time.RFC3339Nano)),
			`{"row":"beta-1"}`, base.Add(20*time.Second))
		mAlpha := makeOutsidePauseHTTPMock("fits-alpha", "/v_fits_shape",
			fmt.Sprintf(`{"worker":"alpha","ts":%q}`, base.Add(21*time.Second).Format(time.RFC3339Nano)),
			`{"row":"alpha-1"}`, base.Add(21*time.Second))

		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2}, []*models.Mock{mBeta, mAlpha})
		parser := httpint.New(zap.NewNop())

		// Part 1 (between tests): live worker=alpha -> Fits puts fitting alpha
		// ahead of older non-fitting beta.
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_fits_shape",
			map[string]string{"Content-Type": "application/json"},
			fmt.Sprintf(`{"worker":"alpha","ts":%q}`, now.Format(time.RFC3339Nano))); st != http.StatusOK || b != `{"row":"alpha-1"}` {
			t.Fatalf("gap fitting-first alpha call got (%d, %q), want alpha-1", st, b)
		}

		// Part 2 (inside an open test): alpha is already used, beta is unused
		// with Fits(beta)==false -> open-test Fits guard must refuse (502).
		mm.ServeExactTest("test-2", []*models.Mock{t2})
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_fits_shape",
			map[string]string{"Content-Type": "application/json"},
			fmt.Sprintf(`{"worker":"alpha","ts":%q}`, now.Add(time.Second).Format(time.RFC3339Nano))); st == http.StatusOK {
			t.Fatalf("open-test alpha call unexpectedly served non-fitting beta: %q", b)
		}
	})

	t.Run("ok_heartbeat_two_workers_same_address_test_open_answered", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		base := now.Add(-2 * time.Hour)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		mMailer := makeOutsidePauseHTTPMock("hb-mailer", "/v1/hb",
			fmt.Sprintf(`{"worker":"mailer","ts":%q}`, base.Add(1*time.Second).Format(time.RFC3339Nano)),
			`{"ok":true}`, base.Add(1*time.Second))
		mIndexer := makeOutsidePauseHTTPMock("hb-indexer", "/v1/hb",
			fmt.Sprintf(`{"worker":"indexer","ts":%q}`, base.Add(2*time.Second).Format(time.RFC3339Nano)),
			`{"ok":true}`, base.Add(2*time.Second))

		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, []*models.Mock{mMailer, mIndexer})
		parser := httpint.New(zap.NewNop())

		// Consume mailer's startup heartbeat first, then open test-1 while
		// indexer's heartbeat at the same address is still unused.
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v1/hb",
			map[string]string{"Content-Type": "application/json"},
			fmt.Sprintf(`{"worker":"mailer","ts":%q}`, now.Format(time.RFC3339Nano))); st != http.StatusOK || b != `{"ok":true}` {
			t.Fatalf("startup mailer heartbeat got (%d, %q), want 200 ok", st, b)
		}
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v1/hb",
			map[string]string{"Content-Type": "application/json"},
			fmt.Sprintf(`{"worker":"mailer","ts":%q}`, now.Add(time.Second).Format(time.RFC3339Nano))); st != http.StatusOK || b != `{"ok":true}` {
			t.Fatalf("open-test mailer ok heartbeat with second worker on same address must be answered, got (%d, %q)", st, b)
		}
	})

	t.Run("aab_gap_and_startup_write_and_read_b_keeps_own_a_never_gets_b", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		base := now.Add(-2 * time.Hour)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
			{TestCase: "test-2", Start: base.Add(40 * time.Second), End: base.Add(45 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		t2 := makeOutsidePauseTestMock("t2", "/t/2", `{"t":2}`, base.Add(41*time.Second))

		for _, phase := range []string{"startup", "gap"} {
			t.Run(phase, func(t *testing.T) {
				tsA := base.Add(2 * time.Second)
				tsB := base.Add(3 * time.Second)
				if phase == "gap" {
					tsA = base.Add(20 * time.Second)
					tsB = base.Add(21 * time.Second)
				}
				mWriteA := makeOutsidePauseHTTPMock("aab-w-a", "/v1/sync",
					fmt.Sprintf(`{"service":"api","ts":%q}`, tsA.Format(time.RFC3339Nano)),
					`{"svc":"api-w"}`, tsA)
				mWriteB := makeOutsidePauseHTTPMock("aab-w-b", "/v1/sync",
					fmt.Sprintf(`{"service":"billing","ts":%q}`, tsB.Format(time.RFC3339Nano)),
					`{"svc":"billing-w"}`, tsB)
				mReadA := makeRealStoreHTTPMock("aab-r-a", http.MethodGet, "api.pause.local",
					"/v1/items?service=alpha&reqId="+uuidFor(81, 1), nil, "", `{"svc":"alpha-r"}`, tsA)
				mReadA.Spec.HTTPReq.URLParams = map[string]string{"service": "alpha", "reqId": uuidFor(81, 1)}
				mReadA.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
				mReadA.TestModeInfo.IsFiltered = false
				mReadA.TestModeInfo.Lifetime = models.LifetimeSession
				mReadA.TestModeInfo.Consume = models.ConsumeCursorSaturate
				mReadB := makeRealStoreHTTPMock("aab-r-b", http.MethodGet, "api.pause.local",
					"/v1/items?service=beta&reqId="+uuidFor(81, 2), nil, "", `{"svc":"beta-r"}`, tsB)
				mReadB.Spec.HTTPReq.URLParams = map[string]string{"service": "beta", "reqId": uuidFor(81, 2)}
				mReadB.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
				mReadB.TestModeInfo.IsFiltered = false
				mReadB.TestModeInfo.Lifetime = models.LifetimeSession
				mReadB.TestModeInfo.Consume = models.ConsumeCursorSaturate

				mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2}, []*models.Mock{mWriteA, mWriteB, mReadA, mReadB})
				parser := httpint.New(zap.NewNop())
				mm.ServeExactPool(models.PoolKeyNone, poolNames)
				if phase == "gap" {
					mm.ServeExactTest("test-1", []*models.Mock{t1})
					mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)
				}

				// Write: A, A, B -> A1 gets api-w, A2 never gets billing-w, B gets billing-w.
				if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v1/sync",
					map[string]string{"Content-Type": "application/json"},
					fmt.Sprintf(`{"service":"api","ts":%q}`, now.Format(time.RFC3339Nano))); st != http.StatusOK || b != `{"svc":"api-w"}` {
					t.Fatalf("%s write A1 got (%d, %q), want api-w", phase, st, b)
				}
				if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v1/sync",
					map[string]string{"Content-Type": "application/json"},
					fmt.Sprintf(`{"service":"api","ts":%q}`, now.Add(time.Second).Format(time.RFC3339Nano))); strings.Contains(b, "billing-w") {
					t.Fatalf("%s write A2 must never get billing-w, got (%d, %q)", phase, st, b)
				}
				if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v1/sync",
					map[string]string{"Content-Type": "application/json"},
					fmt.Sprintf(`{"service":"billing","ts":%q}`, now.Add(2*time.Second).Format(time.RFC3339Nano))); st != http.StatusOK || b != `{"svc":"billing-w"}` {
					t.Fatalf("%s write B must still get billing-w, got (%d, %q)", phase, st, b)
				}

				// Read: A, A, B -> A1 gets alpha-r, A2 never gets beta-r, B gets beta-r.
				if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.pause.local",
					"/v1/items?service=alpha&reqId="+uuidFor(82, 1), nil, ""); st != http.StatusOK || b != `{"svc":"alpha-r"}` {
					t.Fatalf("%s read A1 got (%d, %q), want alpha-r", phase, st, b)
				}
				if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.pause.local",
					"/v1/items?service=alpha&reqId="+uuidFor(82, 2), nil, ""); strings.Contains(b, "beta-r") {
					t.Fatalf("%s read A2 must never get beta-r, got (%d, %q)", phase, st, b)
				}
				if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.pause.local",
					"/v1/items?service=beta&reqId="+uuidFor(82, 3), nil, ""); st != http.StatusOK || b != `{"svc":"beta-r"}` {
					t.Fatalf("%s read B must still get beta-r, got (%d, %q)", phase, st, b)
				}
			})
		}
	})

	t.Run("outside_write_sensitive_and_identity_fields_startup_and_gap", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
			{TestCase: "test-2", Start: base.Add(40 * time.Second), End: base.Add(45 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		t2 := makeOutsidePauseTestMock("t2", "/t/2", `{"t":2}`, base.Add(41*time.Second))

		for _, phase := range []string{"startup", "gap"} {
			t.Run(phase, func(t *testing.T) {
				ts := base.Add(2 * time.Second)
				if phase == "gap" {
					ts = base.Add(20 * time.Second)
				}
				mPay := makeOutsidePauseHTTPMock("sq-pay-1", "/v2/payments",
					fmt.Sprintf(`{"idempotency_key":%q,"amount":500}`, uuidFor(31, 1)),
					`{"payment_id":"pay-1"}`, ts)
				mPD := makeOutsidePauseHTTPMock("pd-enq-1", "/v2/enqueue",
					fmt.Sprintf(`{"dedup_key":%q,"summary":"alert"}`, uuidFor(32, 1)),
					`{"dedup":"accepted","id":"pd-1"}`, ts.Add(time.Second))
				mKafka := makeOutsidePauseHTTPMock("kafka-pub-1", "/topics/orders",
					fmt.Sprintf(`{"records":[{"key":%q,"value":"v1"}]}`, uuidFor(33, 1)),
					`{"offsets":[{"offset":10}]}`, ts.Add(2*time.Second))
				mWelcome := makeOutsidePauseHTTPMock("welcome-1", "/v1/welcome",
					fmt.Sprintf(`{"user_id":%q,"template":"welcome"}`, uuidFor(34, 1)),
					`{"message_id":"msg-1"}`, ts.Add(3*time.Second))
				mAnalytics := makeOutsidePauseHTTPMock("analytics-1", "/v1/track",
					fmt.Sprintf(`{"userId":%q,"event":"signup"}`, uuidFor(35, 1)),
					`{"success":true}`, ts.Add(4*time.Second))
				mOwnerHB := makeOutsidePauseHTTPMock("owner-hb-1", "/v1/lease-hb",
					`{"owner":"pod-a"}`, `{"ok":true}`, ts.Add(5*time.Second))
				mDatadog := makeRealStoreHTTPMock("dd-series-1", http.MethodPost, "api.pause.local",
					"/api/v1/series?api_key=dd-dev-key-111111111111",
					map[string]string{"Content-Type": "application/json"},
					`{"series":[{"metric":"cpu"}]}`, `{"status":"ok"}`, ts.Add(6*time.Second))
				mDatadog.Spec.HTTPReq.URLParams = map[string]string{"api_key": "dd-dev-key-111111111111"}
				mDatadog.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
				mDatadog.TestModeInfo.IsFiltered = false
				mDatadog.TestModeInfo.Lifetime = models.LifetimeSession
				mDatadog.TestModeInfo.Consume = models.ConsumeReuse

				pool := []*models.Mock{mPay, mPD, mKafka, mWelcome, mAnalytics, mOwnerHB, mDatadog}
				mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2}, pool)
				parser := httpint.New(zap.NewNop())
				mm.ServeExactPool(models.PoolKeyNone, poolNames)
				if phase == "gap" {
					mm.ServeExactTest("test-1", []*models.Mock{t1})
					mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)
				}

				if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v2/payments",
					map[string]string{"Content-Type": "application/json"},
					fmt.Sprintf(`{"idempotency_key":%q,"amount":500}`, uuidFor(91, 1))); st != http.StatusOK || b != `{"payment_id":"pay-1"}` {
					t.Fatalf("%s idempotency_key got (%d, %q), want 200 pay-1", phase, st, b)
				}
				if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v2/enqueue",
					map[string]string{"Content-Type": "application/json"},
					fmt.Sprintf(`{"dedup_key":%q,"summary":"alert"}`, uuidFor(92, 1))); st != http.StatusOK || !strings.Contains(b, "pd-1") {
					t.Fatalf("%s dedup_key got (%d, %q), want 200 pd-1", phase, st, b)
				}
				if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/topics/orders",
					map[string]string{"Content-Type": "application/json"},
					fmt.Sprintf(`{"records":[{"key":%q,"value":"v1"}]}`, uuidFor(93, 1))); st != http.StatusOK || !strings.Contains(b, "10") {
					t.Fatalf("%s kafka records[0].key got (%d, %q), want 200", phase, st, b)
				}
				if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v1/welcome",
					map[string]string{"Content-Type": "application/json"},
					fmt.Sprintf(`{"user_id":%q,"template":"welcome"}`, uuidFor(94, 1))); st != http.StatusOK || b != `{"message_id":"msg-1"}` {
					t.Fatalf("%s user_id UUID got (%d, %q), want 200 msg-1", phase, st, b)
				}
				if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v1/track",
					map[string]string{"Content-Type": "application/json"},
					fmt.Sprintf(`{"userId":%q,"event":"signup"}`, uuidFor(95, 1))); st != http.StatusOK || b != `{"success":true}` {
					t.Fatalf("%s userId UUID got (%d, %q), want 200 success", phase, st, b)
				}
				if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v1/lease-hb",
					map[string]string{"Content-Type": "application/json"},
					`{"owner":"pod-b"}`); st != http.StatusOK || b != `{"ok":true}` {
					t.Fatalf("%s owner ok heartbeat got (%d, %q), want 200 ok", phase, st, b)
				}
				if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/api/v1/series?api_key=dd-ci-key-222222222222",
					map[string]string{"Content-Type": "application/json"},
					`{"series":[{"metric":"cpu"}]}`); st != http.StatusOK || b != `{"status":"ok"}` {
					t.Fatalf("%s datadog ?api_key= got (%d, %q), want 200 ok", phase, st, b)
				}
			})
		}
	})

	t.Run("query_key_plain_word_refused_inside_and_between_tests", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
			{TestCase: "test-2", Start: base.Add(40 * time.Second), End: base.Add(45 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		t2 := makeOutsidePauseTestMock("t2", "/t/2", `{"t":2}`, base.Add(41*time.Second))

		// Jira Server: GET /rest/api/2/user?key=alice and ?key=JIRAUSER10100,
		// and object key ?key=invoices/alice.pdf (NONE are API keys).
		mAlice := makeRealStoreHTTPMock("jira-alice", http.MethodGet, "jira.local", "/rest/api/2/user?key=alice", nil, "", `{"user":"alice"}`, base.Add(2*time.Second))
		mAlice.Spec.HTTPReq.URLParams = map[string]string{"key": "alice"}
		mAlice.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
		mAlice.TestModeInfo.IsFiltered = false
		mAlice.TestModeInfo.Lifetime = models.LifetimeSession
		mAlice.TestModeInfo.Consume = models.ConsumeReuse

		mJiraKey := makeRealStoreHTTPMock("jira-key-10100", http.MethodGet, "jira.local", "/rest/api/2/user-key?key=JIRAUSER10100", nil, "", `{"user":"10100"}`, base.Add(2500*time.Millisecond))
		mJiraKey.Spec.HTTPReq.URLParams = map[string]string{"key": "JIRAUSER10100"}
		mJiraKey.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
		mJiraKey.TestModeInfo.IsFiltered = false
		mJiraKey.TestModeInfo.Lifetime = models.LifetimeSession
		mJiraKey.TestModeInfo.Consume = models.ConsumeReuse

		mFileKey := makeRealStoreHTTPMock("file-key-alice", http.MethodGet, "jira.local", "/files?key=invoices/alice.pdf", nil, "", `{"file":"alice"}`, base.Add(2800*time.Millisecond))
		mFileKey.Spec.HTTPReq.URLParams = map[string]string{"key": "invoices/alice.pdf"}
		mFileKey.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
		mFileKey.TestModeInfo.IsFiltered = false
		mFileKey.TestModeInfo.Lifetime = models.LifetimeSession
		mFileKey.TestModeInfo.Consume = models.ConsumeReuse

		// Rotating UUID in ?key= (2 recorded & used at startup -> 3rd UUID in gap MUST answer 200).
		uKey1 := uuidFor(61, 1)
		uKey2 := uuidFor(61, 2)
		uKey3 := uuidFor(61, 3)
		mStat1 := makeRealStoreHTTPMock("status-uuid-1", http.MethodGet, "jira.local", "/files/status?key="+uKey1, nil, "", `{"status":"ready-1"}`, base.Add(3*time.Second))
		mStat1.Spec.HTTPReq.URLParams = map[string]string{"key": uKey1}
		mStat1.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
		mStat1.TestModeInfo.IsFiltered = false
		mStat1.TestModeInfo.Lifetime = models.LifetimeSession
		mStat1.TestModeInfo.Consume = models.ConsumeReuse
		mStat2 := makeRealStoreHTTPMock("status-uuid-2", http.MethodGet, "jira.local", "/files/status?key="+uKey2, nil, "", `{"status":"ready-2"}`, base.Add(4*time.Second))
		mStat2.Spec.HTTPReq.URLParams = map[string]string{"key": uKey2}
		mStat2.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
		mStat2.TestModeInfo.IsFiltered = false
		mStat2.TestModeInfo.Lifetime = models.LifetimeSession
		mStat2.TestModeInfo.Consume = models.ConsumeReuse

		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2}, []*models.Mock{mAlice, mJiraKey, mFileKey, mStat1, mStat2})
		parser := httpint.New(zap.NewNop())

		// Use both startup UUID keys first.
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		if st, _ := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "jira.local", "/files/status?key="+uKey1, nil, ""); st != http.StatusOK {
			t.Fatalf("startup /files/status uuid1 got %d, want 200", st)
		}
		if st, _ := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "jira.local", "/files/status?key="+uKey2, nil, ""); st != http.StatusOK {
			t.Fatalf("startup /files/status uuid2 got %d, want 200", st)
		}

		// Inside test-1: ?key=bob, JIRAUSER10200, invoices/bruno.pdf must all refuse 502.
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "jira.local", "/rest/api/2/user?key=bob", nil, ""); st != http.StatusBadGateway {
			t.Fatalf("inside test-1 ?key=bob must refuse 502, got (%d, %q)", st, b)
		}
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "jira.local", "/rest/api/2/user-key?key=JIRAUSER10200", nil, ""); st != http.StatusBadGateway {
			t.Fatalf("inside test-1 ?key=JIRAUSER10200 must refuse 502, got (%d, %q)", st, b)
		}
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "jira.local", "/files?key=invoices/bruno.pdf", nil, ""); st != http.StatusBadGateway {
			t.Fatalf("inside test-1 ?key=invoices/bruno.pdf must refuse 502, got (%d, %q)", st, b)
		}

		// Between tests (gap): non-credential ?key= values stay refused (502),
		// while a fresh UUID in ?key= (same type class) answers 200 even after both
		// recorded UUIDs were used at startup.
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "jira.local", "/rest/api/2/user?key=bob", nil, ""); st != http.StatusBadGateway {
			t.Fatalf("gap ?key=bob must refuse 502, got (%d, %q)", st, b)
		}
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "jira.local", "/rest/api/2/user-key?key=JIRAUSER10200", nil, ""); st != http.StatusBadGateway {
			t.Fatalf("gap ?key=JIRAUSER10200 must refuse 502, got (%d, %q)", st, b)
		}
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "jira.local", "/files?key=invoices/bruno.pdf", nil, ""); st != http.StatusBadGateway {
			t.Fatalf("gap ?key=invoices/bruno.pdf must refuse 502, got (%d, %q)", st, b)
		}
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "jira.local", "/files/status?key="+uKey3, nil, ""); st != http.StatusOK {
			t.Fatalf("gap /files/status fresh UUID ?key= must answer 200 after 2 used UUIDs, got (%d, %q)", st, b)
		}
	})

	t.Run("aab_numeric_shard_startup_and_gap_all_three_statuses", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		base := now.Add(-2 * time.Hour)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
			{TestCase: "test-2", Start: base.Add(40 * time.Second), End: base.Add(45 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		t2 := makeOutsidePauseTestMock("t2", "/t/2", `{"t":2}`, base.Add(41*time.Second))

		for _, phase := range []string{"startup", "gap"} {
			t.Run(phase, func(t *testing.T) {
				tsA := base.Add(2 * time.Second)
				tsB := base.Add(3 * time.Second)
				if phase == "gap" {
					tsA = base.Add(20 * time.Second)
					tsB = base.Add(21 * time.Second)
				}
				mShard1 := makeOutsidePauseHTTPMock("shard-1", "/v1/reports",
					fmt.Sprintf(`{"shard":1,"ts":%q}`, tsA.Format(time.RFC3339Nano)),
					`{"cursor":"a"}`, tsA)
				mShard2 := makeOutsidePauseHTTPMock("shard-2", "/v1/reports",
					fmt.Sprintf(`{"shard":2,"ts":%q}`, tsB.Format(time.RFC3339Nano)),
					`{"cursor":"b"}`, tsB)

				mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2}, []*models.Mock{mShard1, mShard2})
				parser := httpint.New(zap.NewNop())
				mm.ServeExactPool(models.PoolKeyNone, poolNames)
				if phase == "gap" {
					mm.ServeExactTest("test-1", []*models.Mock{t1})
					mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)
				}

				// Call 1 (shard 1): 200 {"cursor":"a"}
				if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v1/reports",
					map[string]string{"Content-Type": "application/json"},
					fmt.Sprintf(`{"shard":1,"ts":%q}`, now.Format(time.RFC3339Nano))); st != http.StatusOK || b != `{"cursor":"a"}` {
					t.Fatalf("%s shard A1 got (%d, %q), want (200, cursor:a)", phase, st, b)
				}
				// Call 2 (shard 1 again): in gap MUST refuse (502); at startup
				// may only repeat shard 1's own answer or refuse -- NEVER steal shard 2.
				stA2, bA2 := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v1/reports",
					map[string]string{"Content-Type": "application/json"},
					fmt.Sprintf(`{"shard":1,"ts":%q}`, now.Add(time.Second).Format(time.RFC3339Nano)))
				if strings.Contains(bA2, `"cursor":"b"`) {
					t.Fatalf("%s shard A2 stole shard 2's recording: (%d, %q)", phase, stA2, bA2)
				}
				if phase == "gap" && stA2 != http.StatusBadGateway {
					t.Fatalf("gap shard A2 must refuse 502, got (%d, %q)", stA2, bA2)
				}
				if phase == "startup" && stA2 != http.StatusBadGateway && (stA2 != http.StatusOK || bA2 != `{"cursor":"a"}`) {
					t.Fatalf("startup shard A2 must repeat own cursor:a or refuse, got (%d, %q)", stA2, bA2)
				}
				// Call 3 (shard 2): MUST still get its own 200 {"cursor":"b"}.
				if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v1/reports",
					map[string]string{"Content-Type": "application/json"},
					fmt.Sprintf(`{"shard":2,"ts":%q}`, now.Add(2*time.Second).Format(time.RFC3339Nano))); st != http.StatusOK || b != `{"cursor":"b"}` {
					t.Fatalf("%s shard B got (%d, %q), want (200, cursor:b)", phase, st, b)
				}
			})
		}
	})

	t.Run("equal_answer_2000_heartbeats_linear_cost", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Minute), End: base.Add(11 * time.Minute)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(10*time.Minute+time.Second))
		pool := make([]*models.Mock, 0, 2000)
		for i := 0; i < 2000; i++ {
			m := makeOutsidePauseHTTPMock(
				fmt.Sprintf("hb-eq-%04d", i),
				"/v1/ack-hb",
				fmt.Sprintf(`{"seq":%d,"host":"pod-a"}`, i+1),
				`{"ack":"accepted"}`,
				base.Add(time.Duration(i+1)*time.Millisecond),
			)
			pool = append(pool, m)
		}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, pool)
		parser := httpint.New(zap.NewNop())
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		t0 := time.Now()
		st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v1/ack-hb",
			map[string]string{"Content-Type": "application/json"},
			`{"seq":9999,"host":"pod-b"}`)
		dur := time.Since(t0)
		if st != http.StatusOK || b != `{"ack":"accepted"}` {
			t.Fatalf("2000 equal-answer heartbeat got (%d, %q), want (200, accepted)", st, b)
		}
		t.Logf("EQUAL_ANSWER_2000_COST dur=%v", dur)
		if dur > 5*time.Second {
			t.Fatalf("2000 equal-answer heartbeat took %v (quadratic regression?)", dur)
		}
	})

	t.Run("cross_pause_used_earlier_does_not_hide_present_pause_unused", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		base := now.Add(-2 * time.Hour)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
			{TestCase: "test-2", Start: base.Add(30 * time.Second), End: base.Add(35 * time.Second)},
			{TestCase: "test-3", Start: base.Add(50 * time.Second), End: base.Add(55 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		t2 := makeOutsidePauseTestMock("t2", "/t/2", `{"t":2}`, base.Add(31*time.Second))
		t3 := makeOutsidePauseTestMock("t3", "/t/3", `{"t":3}`, base.Add(51*time.Second))

		// Pause 1 recorded count=3 -> b1; Pause 2 recorded count=5 -> b2.
		mB1 := makeOutsidePauseHTTPMock("batch-p1", "/v1/batches",
			fmt.Sprintf(`{"count":3,"flushed_at":%q}`, base.Add(20*time.Second).Format(time.RFC3339Nano)),
			`{"batch":"b1"}`, base.Add(20*time.Second))
		mB2 := makeOutsidePauseHTTPMock("batch-p2", "/v1/batches",
			fmt.Sprintf(`{"count":5,"flushed_at":%q}`, base.Add(40*time.Second).Format(time.RFC3339Nano)),
			`{"batch":"b2"}`, base.Add(40*time.Second))

		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2, t3}, []*models.Mock{mB1, mB2})
		parser := httpint.New(zap.NewNop())

		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v1/batches",
			map[string]string{"Content-Type": "application/json"},
			fmt.Sprintf(`{"count":3,"flushed_at":%q}`, now.Format(time.RFC3339Nano))); st != http.StatusOK || b != `{"batch":"b1"}` {
			t.Fatalf("pause 1 batch got (%d, %q), want (200, b1)", st, b)
		}

		// Pause 2 sends count=3 again: used Pause 1 recording (diffCount=1) must
		// NOT hide Pause 2's unused recording (diffCount=2); Pause 2 MUST answer b2.
		mm.ServeExactTest("test-2", []*models.Mock{t2})
		mm.ServeExactPoolWithTrailing("p2", poolNames, nil, nil)
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v1/batches",
			map[string]string{"Content-Type": "application/json"},
			fmt.Sprintf(`{"count":3,"flushed_at":%q}`, now.Add(time.Second).Format(time.RFC3339Nano))); st != http.StatusOK || b != `{"batch":"b2"}` {
			t.Fatalf("pause 2 batch must serve b2 (not hidden by used pause 1), got (%d, %q)", st, b)
		}
	})

	t.Run("startup_extra_sync_never_steals_pause1", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		base := now.Add(-24 * time.Hour)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(1 * time.Minute), End: base.Add(90 * time.Second)},
			{TestCase: "test-2", Start: base.Add(3 * time.Minute), End: base.Add(210 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(65*time.Second))
		t2 := makeOutsidePauseTestMock("t2", "/t/2", `{"t":2}`, base.Add(185*time.Second))
		mP0 := makeOutsidePauseHTTPMock("sync-p0", "/sync",
			fmt.Sprintf(`{"ts":%q,"worker":"w1"}`, base.Format(time.RFC3339)),
			`{"pause":0,"tok":"p0-tok"}`, base)
		mP1 := makeOutsidePauseHTTPMock("sync-p1", "/sync",
			fmt.Sprintf(`{"ts":%q,"worker":"w1"}`, base.Add(2*time.Minute).Format(time.RFC3339)),
			`{"pause":1,"tok":"p1-tok"}`, base.Add(2*time.Minute))

		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2}, []*models.Mock{mP0, mP1})
		parser := httpint.New(zap.NewNop())

		// Pause 0 (startup): Call 1 gets p0-tok; extra Call 2 must NEVER steal p1-tok.
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/sync",
			map[string]string{"Content-Type": "application/json"},
			fmt.Sprintf(`{"ts":%q,"worker":"w1"}`, now.Format(time.RFC3339))); st != http.StatusOK || b != `{"pause":0,"tok":"p0-tok"}` {
			t.Fatalf("pause 0 sync call 1 got (%d, %q), want p0-tok", st, b)
		}
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/sync",
			map[string]string{"Content-Type": "application/json"},
			fmt.Sprintf(`{"ts":%q,"worker":"w1"}`, now.Add(time.Second).Format(time.RFC3339))); strings.Contains(b, "p1-tok") {
			t.Fatalf("pause 0 extra sync call 2 stole pause 1's recording: (%d, %q)", st, b)
		}

		// Pause 1 (between test-1 and test-2): Pause 1's recording must still be intact.
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/sync",
			map[string]string{"Content-Type": "application/json"},
			fmt.Sprintf(`{"ts":%q,"worker":"w1"}`, now.Add(2*time.Minute).Format(time.RFC3339))); st != http.StatusOK || b != `{"pause":1,"tok":"p1-tok"}` {
			t.Fatalf("pause 1 sync call got (%d, %q), want p1-tok", st, b)
		}
	})

	t.Run("bare_write_runner_not_held_in_open_test", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		base := now.Add(-24 * time.Hour)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(1 * time.Minute), End: base.Add(90 * time.Second)},
			{TestCase: "test-2", Start: base.Add(3 * time.Minute), End: base.Add(210 * time.Second)},
			{TestCase: "test-3", Start: base.Add(5 * time.Minute), End: base.Add(330 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(65*time.Second))
		t2 := makeOutsidePauseTestMock("t2", "/t/2", `{"t":2}`, base.Add(185*time.Second))
		t3 := makeOutsidePauseTestMock("t3", "/t/3", `{"t":3}`, base.Add(305*time.Second))

		var outside []*models.Mock
		for i := 0; i < 4; i++ {
			// Unmarked bare write (control for noted): trace is unmarked random string.
			outside = append(outside, makeOutsidePauseHTTPMock(
				fmt.Sprintf("bare-p1-%d", i), "/v_more_bare",
				fmt.Sprintf(`{"worker":"mailer","trace":"nz-recpone000%d"}`, i),
				fmt.Sprintf(`{"pause":1,"i":%d}`, i),
				base.Add(2*time.Minute+time.Duration(i)*time.Second),
			))
			outside = append(outside, makeOutsidePauseHTTPMock(
				fmt.Sprintf("bare-p2-%d", i), "/v_more_bare",
				fmt.Sprintf(`{"worker":"mailer","trace":"nz-recptwo000%d"}`, i),
				fmt.Sprintf(`{"pause":2,"i":%d}`, i),
				base.Add(4*time.Minute+time.Duration(i)*time.Second),
			))
			// Marked noted write: same shape with noise regex on trace.
			n1 := makeOutsidePauseHTTPMock(
				fmt.Sprintf("noted-p1-%d", i), "/v_more_noted",
				fmt.Sprintf(`{"worker":"mailer","trace":"nz-recpone000%d"}`, i),
				fmt.Sprintf(`{"pause":1,"n":%d}`, i),
				base.Add(2*time.Minute+time.Duration(i)*time.Second),
			)
			n1.Noise = []string{`^nz-[a-z0-9]+$`}
			n2 := makeOutsidePauseHTTPMock(
				fmt.Sprintf("noted-p2-%d", i), "/v_more_noted",
				fmt.Sprintf(`{"worker":"mailer","trace":"nz-recptwo000%d"}`, i),
				fmt.Sprintf(`{"pause":2,"n":%d}`, i),
				base.Add(4*time.Minute+time.Duration(i)*time.Second),
			)
			n2.Noise = []string{`^nz-[a-z0-9]+$`}
			outside = append(outside, n1, n2)
		}

		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2, t3}, outside)
		parser := httpint.New(zap.NewNop())

		// Runner NOT held: test-1 ran, pause 1 elapsed, and test-2 is ALREADY
		// open when pause 1's calls land.
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)
		mm.ServeExactTest("test-2", []*models.Mock{t2})

		// Unmarked bare write inside open test-2 MUST be refused (status 502):
		// never answered via strictLastDoorServe and never stealing pause 2.
		for i := 0; i < 6; i++ {
			st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_more_bare",
				map[string]string{"Content-Type": "application/json"},
				fmt.Sprintf(`{"worker":"mailer","trace":"nz-livepone00%d"}`, i))
			if st != http.StatusBadGateway {
				t.Fatalf("in-open-test bare call %d must be refused (502), got (%d, %q)", i, st, b)
			}
		}

		// Marked noted write inside open test-2 MUST still answer own pause 1
		// (4 times in recorded order) and refuse the 2 extra calls without stealing pause 2.
		for i := 0; i < 4; i++ {
			st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_more_noted",
				map[string]string{"Content-Type": "application/json"},
				fmt.Sprintf(`{"worker":"mailer","trace":"nz-livepone00%d"}`, i))
			want := fmt.Sprintf(`{"pause":1,"n":%d}`, i)
			if st != http.StatusOK || b != want {
				t.Fatalf("in-open-test noted call %d got (%d, %q), want (200, %q)", i, st, b, want)
			}
		}
		for i := 0; i < 2; i++ {
			st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_more_noted",
				map[string]string{"Content-Type": "application/json"},
				fmt.Sprintf(`{"worker":"mailer","trace":"nz-liveextra0%d"}`, i))
			if st != http.StatusBadGateway {
				t.Fatalf("in-open-test noted extra call %d must be refused (502), got (%d, %q)", i, st, b)
			}
		}
	})

	t.Run("open_test_equal_ephemeral_and_datafree_before_clock_and_uuid_r4", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		base := now.Add(-24 * time.Hour)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(1 * time.Minute), End: base.Add(90 * time.Second)},
			{TestCase: "test-2", Start: base.Add(3 * time.Minute), End: base.Add(210 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(65*time.Second))
		t2 := makeOutsidePauseTestMock("t2", "/t/2", `{"t":2}`, base.Add(185*time.Second))

		// (a) Background write with only an ephemeral/marked diff ("fits,
		// no differences to judge" = EQUAL from outside): must take Pause 1's
		// unused recordings in recorded order rather than refusing.
		eq1 := makeOutsidePauseHTTPMock("eq-p1-0", "/v_bg_eq", `{"worker":"mailer","op":"flush","tag":"ephem-rec-0"}`, `{"pause":1,"seq":0}`, base.Add(2*time.Minute))
		eq1.Noise = []string{"^ephem-"}
		eq2 := makeOutsidePauseHTTPMock("eq-p1-1", "/v_bg_eq", `{"worker":"mailer","op":"flush","tag":"ephem-rec-1"}`, `{"pause":1,"seq":1}`, base.Add(2*time.Minute+time.Second))
		eq2.Noise = []string{"^ephem-"}

		// (b) Data-free background write (plain empty 200 / ack) with a bad /
		// unshifted clock timestamp: must be answered BEFORE any clock check.
		ack1 := makeOutsidePauseHTTPMock("ack-p1-0", "/v_bg_ack",
			fmt.Sprintf(`{"worker":"hb","ts":%q}`, base.Add(2*time.Minute).Format(time.RFC3339)),
			"", base.Add(2*time.Minute))
		ack2 := makeOutsidePauseHTTPMock("ack-p1-1", "/v_bg_ack",
			fmt.Sprintf(`{"worker":"hb","ts":%q}`, base.Add(2*time.Minute+time.Second).Format(time.RFC3339)),
			"", base.Add(2*time.Minute+time.Second))

		// (c) Data-bearing background write with a NEW UUID inside open test-2
		// must stay refused (R4).
		u1 := makeOutsidePauseHTTPMock("uuid-p1-0", "/v_bg_uuid",
			`{"worker":"jobs","job_id":"11111111-1111-4111-8111-111111111111"}`,
			`{"pause":1,"job":"j1"}`, base.Add(2*time.Minute))
		u2 := makeOutsidePauseHTTPMock("uuid-p1-1", "/v_bg_uuid",
			`{"worker":"jobs","job_id":"22222222-2222-4222-8222-222222222222"}`,
			`{"pause":1,"job":"j2"}`, base.Add(2*time.Minute+time.Second))

		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2}, []*models.Mock{eq1, eq2, ack1, ack2, u1, u2})
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		parser := httpint.New(zap.NewNop())

		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)
		mm.ServeExactTest("test-2", []*models.Mock{t2})

		// (a) Marked ephemeral diff takes unused Pause 1 recordings in order (never refused).
		st0, b0 := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_bg_eq",
			map[string]string{"Content-Type": "application/json"},
			`{"worker":"mailer","op":"flush","tag":"ephem-live-0"}`)
		if st0 != http.StatusOK || b0 != `{"pause":1,"seq":0}` {
			t.Fatalf("equal ephemeral call 0 got (%d, %q), want (200, seq:0)", st0, b0)
		}
		st1, b1 := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_bg_eq",
			map[string]string{"Content-Type": "application/json"},
			`{"worker":"mailer","op":"flush","tag":"ephem-live-1"}`)
		if st1 != http.StatusOK || b1 != `{"pause":1,"seq":1}` {
			t.Fatalf("equal ephemeral call 1 got (%d, %q), want (200, seq:1)", st1, b1)
		}

		// (b) Data-free empty 200 with wrong/unshifted clock timestamp answered before clock check.
		stAck, _ := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_bg_ack",
			map[string]string{"Content-Type": "application/json"},
			`{"worker":"hb","ts":"2020-01-01T00:00:00Z"}`)
		if stAck != http.StatusOK {
			t.Fatalf("data-free empty 200 with mismatched clock must answer 200, got %d", stAck)
		}

		// (c) New UUID in data-bearing write stays refused inside open test (R4).
		stUUID, bUUID := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_bg_uuid",
			map[string]string{"Content-Type": "application/json"},
			`{"worker":"jobs","job_id":"99999999-9999-4999-8999-999999999999"}`)
		if stUUID != http.StatusBadGateway {
			t.Fatalf("new UUID in data-bearing write inside open test must refuse 502 (R4), got (%d, %q)", stUUID, bUUID)
		}
	})

	t.Run("twoid_partition_and_const_uuid_never_swap_across_pauses", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		base := now.Add(-24 * time.Hour)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(1 * time.Minute), End: base.Add(90 * time.Second)},
			{TestCase: "test-2", Start: base.Add(3 * time.Minute), End: base.Add(210 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(65*time.Second))
		t2 := makeOutsidePauseTestMock("t2", "/t/2", `{"t":2}`, base.Add(185*time.Second))

		const uuidA = "aaaaaaaa-1111-4111-8111-111111111111"
		const uuidB = "bbbbbbbb-2222-4222-8222-222222222222"

		// Partition 1/2 workers with moving timestamp + echoed seq counter:
		// order B, A, A, B across startup & between-tests Pause 1.
		pA0 := makeOutsidePauseHTTPMock("part-a-p0", "/v_twoid_part",
			fmt.Sprintf(`{"partition":1,"ts":%q,"seq":101}`, base.Add(10*time.Second).Format(time.RFC3339)),
			`{"worker":"A","p":0,"seq":101}`, base.Add(10*time.Second))
		pB0 := makeOutsidePauseHTTPMock("part-b-p0", "/v_twoid_part",
			fmt.Sprintf(`{"partition":2,"ts":%q,"seq":102}`, base.Add(11*time.Second).Format(time.RFC3339)),
			`{"worker":"B","p":0,"seq":102}`, base.Add(11*time.Second))
		pA1a := makeOutsidePauseHTTPMock("part-a-p1-1", "/v_twoid_part",
			fmt.Sprintf(`{"partition":1,"ts":%q,"seq":103}`, base.Add(2*time.Minute).Format(time.RFC3339)),
			`{"worker":"A","p":1,"n":1,"seq":103}`, base.Add(2*time.Minute))
		pB1a := makeOutsidePauseHTTPMock("part-b-p1-1", "/v_twoid_part",
			fmt.Sprintf(`{"partition":2,"ts":%q,"seq":104}`, base.Add(2*time.Minute+1*time.Second).Format(time.RFC3339)),
			`{"worker":"B","p":1,"n":1,"seq":104}`, base.Add(2*time.Minute+1*time.Second))
		pA1b := makeOutsidePauseHTTPMock("part-a-p1-2", "/v_twoid_part",
			fmt.Sprintf(`{"partition":1,"ts":%q,"seq":105}`, base.Add(2*time.Minute+2*time.Second).Format(time.RFC3339)),
			`{"worker":"A","p":1,"n":2,"seq":105}`, base.Add(2*time.Minute+2*time.Second))
		pB1b := makeOutsidePauseHTTPMock("part-b-p1-2", "/v_twoid_part",
			fmt.Sprintf(`{"partition":2,"ts":%q,"seq":106}`, base.Add(2*time.Minute+3*time.Second).Format(time.RFC3339)),
			`{"worker":"B","p":1,"n":2,"seq":106}`, base.Add(2*time.Minute+3*time.Second))

		// Constant UUID tenants with moving timestamp: Pause 1 has ONLY tenant A;
		// tenant B is in Pause 0 & Pause 2 -> B in Pause 1 MUST NOT steal A (STRONG)!
		uA0 := makeOutsidePauseHTTPMock("uuid-a-p0", "/v_twoid_uuid",
			fmt.Sprintf(`{"tenant_key":%q,"ts":%q,"seq":201}`, uuidA, base.Add(12*time.Second).Format(time.RFC3339)),
			`{"tenant":"A","p":0,"seq":201}`, base.Add(12*time.Second))
		uB0 := makeOutsidePauseHTTPMock("uuid-b-p0", "/v_twoid_uuid",
			fmt.Sprintf(`{"tenant_key":%q,"ts":%q,"seq":202}`, uuidB, base.Add(13*time.Second).Format(time.RFC3339)),
			`{"tenant":"B","p":0,"seq":202}`, base.Add(13*time.Second))
		uA1 := makeOutsidePauseHTTPMock("uuid-a-p1", "/v_twoid_uuid",
			fmt.Sprintf(`{"tenant_key":%q,"ts":%q,"seq":203}`, uuidA, base.Add(2*time.Minute+4*time.Second).Format(time.RFC3339)),
			`{"tenant":"A","p":1,"seq":203}`, base.Add(2*time.Minute+4*time.Second))
		uB2 := makeOutsidePauseHTTPMock("uuid-b-p2", "/v_twoid_uuid",
			fmt.Sprintf(`{"tenant_key":%q,"ts":%q,"seq":204}`, uuidB, base.Add(4*time.Minute).Format(time.RFC3339)),
			`{"tenant":"B","p":2,"seq":204}`, base.Add(4*time.Minute))

		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2}, []*models.Mock{pA0, pB0, pA1a, pB1a, pA1b, pB1b, uA0, uB0, uA1, uB2})
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		parser := httpint.New(zap.NewNop())

		// Startup (Pause 0): ask B first, then A (both partition & constant UUID).
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_twoid_part",
			map[string]string{"Content-Type": "application/json"},
			fmt.Sprintf(`{"partition":2,"ts":%q,"seq":1001}`, now.Add(11*time.Second).Format(time.RFC3339))); st != http.StatusOK || !strings.Contains(b, `"worker":"B"`) {
			t.Fatalf("startup part B got (%d, %q), want B p0", st, b)
		}
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_twoid_part",
			map[string]string{"Content-Type": "application/json"},
			fmt.Sprintf(`{"partition":1,"ts":%q,"seq":1002}`, now.Add(10*time.Second).Format(time.RFC3339))); st != http.StatusOK || !strings.Contains(b, `"worker":"A"`) {
			t.Fatalf("startup part A got (%d, %q), want A p0", st, b)
		}
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_twoid_uuid",
			map[string]string{"Content-Type": "application/json"},
			fmt.Sprintf(`{"tenant_key":%q,"ts":%q,"seq":2001}`, uuidB, now.Add(13*time.Second).Format(time.RFC3339))); st != http.StatusOK || !strings.Contains(b, `"tenant":"B"`) {
			t.Fatalf("startup uuid B got (%d, %q), want B p0", st, b)
		}
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_twoid_uuid",
			map[string]string{"Content-Type": "application/json"},
			fmt.Sprintf(`{"tenant_key":%q,"ts":%q,"seq":2002}`, uuidA, now.Add(12*time.Second).Format(time.RFC3339))); st != http.StatusOK || !strings.Contains(b, `"tenant":"A"`) {
			t.Fatalf("startup uuid A got (%d, %q), want A p0", st, b)
		}

		// Pause 1 (between tests): advance app clock to Pause 1 (+2m).
		// (1) Partition 1/2 in order B, A, A, B with echoed seq -> 100% own worker!
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now.Add(2 * time.Minute), true })
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)
		for idx, step := range []struct {
			part int
			seq  int
			want string
		}{
			{2, 1011, `"worker":"B","p":1,"n":1`},
			{1, 1012, `"worker":"A","p":1,"n":1`},
			{1, 1013, `"worker":"A","p":1,"n":2`},
			{2, 1014, `"worker":"B","p":1,"n":2`},
		} {
			st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_twoid_part",
				map[string]string{"Content-Type": "application/json"},
				fmt.Sprintf(`{"partition":%d,"ts":%q,"seq":%d}`, step.part, now.Add(2*time.Minute+time.Duration(idx)*time.Second).Format(time.RFC3339), step.seq))
			if st != http.StatusOK || !strings.Contains(b, step.want) {
				t.Fatalf("pause 1 twoid part step %d got (%d, %q), want %s", idx, st, b, step.want)
			}
		}

		// (2) Constant UUID in Pause 1 where only tenant A was recorded in Pause 1:
		// tenant B arriving in Pause 1 MUST NOT steal tenant A (STRONG tier)!
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_twoid_uuid",
			map[string]string{"Content-Type": "application/json"},
			fmt.Sprintf(`{"tenant_key":%q,"ts":%q,"seq":2011}`, uuidB, now.Add(2*time.Minute+5*time.Second).Format(time.RFC3339))); st != http.StatusBadGateway {
			t.Fatalf("pause 1 uuid B must refuse 502 (never steal A or Pause 2 B), got (%d, %q)", st, b)
		}
		if st, b := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_twoid_uuid",
			map[string]string{"Content-Type": "application/json"},
			fmt.Sprintf(`{"tenant_key":%q,"ts":%q,"seq":2012}`, uuidA, now.Add(2*time.Minute+6*time.Second).Format(time.RFC3339))); st != http.StatusOK || !strings.Contains(b, `"tenant":"A","p":1`) {
			t.Fatalf("pause 1 uuid A got (%d, %q), want A p1", st, b)
		}
	})

	t.Run("twoid_concurrent_two_callers_race", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		base := now.Add(-24 * time.Hour)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(1 * time.Minute), End: base.Add(90 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(65*time.Second))

		a1 := makeOutsidePauseHTTPMock("conc-a1", "/v_twoid_conc",
			fmt.Sprintf(`{"partition":1,"ts":%q,"seq":1}`, base.Add(10*time.Second).Format(time.RFC3339)),
			`{"worker":"A","n":1,"seq":1}`, base.Add(10*time.Second))
		b1 := makeOutsidePauseHTTPMock("conc-b1", "/v_twoid_conc",
			fmt.Sprintf(`{"partition":2,"ts":%q,"seq":2}`, base.Add(11*time.Second).Format(time.RFC3339)),
			`{"worker":"B","n":1,"seq":2}`, base.Add(11*time.Second))
		a2 := makeOutsidePauseHTTPMock("conc-a2", "/v_twoid_conc",
			fmt.Sprintf(`{"partition":1,"ts":%q,"seq":3}`, base.Add(12*time.Second).Format(time.RFC3339)),
			`{"worker":"A","n":2,"seq":3}`, base.Add(12*time.Second))
		b2 := makeOutsidePauseHTTPMock("conc-b2", "/v_twoid_conc",
			fmt.Sprintf(`{"partition":2,"ts":%q,"seq":4}`, base.Add(13*time.Second).Format(time.RFC3339)),
			`{"worker":"B","n":2,"seq":4}`, base.Add(13*time.Second))

		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, []*models.Mock{a1, b1, a2, b2})
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		parser := httpint.New(zap.NewNop())

		// Launch 2 concurrent callers for worker A + 2 concurrent callers for worker B
		// behind a single barrier to exercise lost-claim fresh-list retries under -race.
		type callRes struct {
			part int
			st   int
			body string
		}
		parts := []int{2, 1, 1, 2}
		res := make([]callRes, len(parts))
		goCh := make(chan struct{})
		var wg sync.WaitGroup
		for i, p := range parts {
			wg.Add(1)
			go func(idx, part int) {
				defer wg.Done()
				<-goCh
				st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_twoid_conc",
					map[string]string{"Content-Type": "application/json"},
					fmt.Sprintf(`{"partition":%d,"ts":%q,"seq":%d}`, part, now.Add(time.Duration(10+idx)*time.Second).Format(time.RFC3339), 500+idx))
				res[idx] = callRes{part: part, st: st, body: body}
			}(i, p)
		}
		close(goCh)
		wg.Wait()

		seenBodies := make(map[string]bool, len(parts))
		for i, r := range res {
			if r.st != http.StatusOK {
				t.Fatalf("concurrent caller %d (part=%d) got (%d, %q), want 200", i, r.part, r.st, r.body)
			}
			wantWorker := `"worker":"A"`
			if r.part == 2 {
				wantWorker = `"worker":"B"`
			}
			if !strings.Contains(r.body, wantWorker) {
				t.Fatalf("concurrent caller %d (part=%d) swapped worker: got %q, want %s", i, r.part, r.body, wantWorker)
			}
			if seenBodies[r.body] {
				t.Fatalf("concurrent caller %d received duplicate recording body %q", i, r.body)
			}
			seenBodies[r.body] = true
		}
	})
}
