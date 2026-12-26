package integrations_test

import (
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func setRecordedAllSlice(mm *proxy.MockManager, mocks []*models.Mock) {
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, mk := range mocks {
			m := mk
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				break
			}
		}
		return nil
	})
}

func TestLoginWallIndexFor_ResidentSetPartialSelectionAndRenewal(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	t.Run("resident_set_range_all_sees_unselected_test_login_and_inbound_wall", func(t *testing.T) {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		ws := []models.TestWindow{
			{TestCase: "test-a", Start: t0, End: t0.Add(2 * time.Second)},
			{TestCase: "test-b", Start: t0.Add(10 * time.Second), End: t0.Add(12 * time.Second)},
		}
		mm.SeedRecordedWindows(ws)

		mA := &models.Mock{
			Name: "m-a",
			Kind: models.HTTP2,
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(time.Second),
				HTTP2Req: &models.HTTP2Req{
					Method:    "GET",
					Authority: "api.example.com",
					URL:       "/profile",
					Headers:   map[string]string{"authorization": "Bearer user-a-static"},
				},
			},
		}
		mB := &models.Mock{
			Name: "m-b",
			Kind: models.HTTP2,
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(11 * time.Second),
				HTTP2Req: &models.HTTP2Req{
					Method:    "GET",
					Authority: "api.example.com",
					URL:       "/profile",
					Headers:   map[string]string{"authorization": "Bearer user-b-static"},
				},
			},
		}
		// Resident set: only SetRecordedAll is wired (RangeRecordedSet is nil),
		// and only test-b's mock is staged in filtered mocks.
		setRecordedAllSlice(mm, []*models.Mock{mA, mB})
		mm.SetFilteredMocks([]*models.Mock{mB})

		idx := integrations.LoginWallIndexFor(mm, models.HTTP2)
		if !idx.HasValue("api.example.com", "authorization", "Bearer user-a-static") {
			t.Fatal("resident SetRecordedAll must index unselected test-a login value")
		}
		// Another test's recording (not owned): refused.
		if refused, hdrs := idx.Evaluate(models.LoginWallQuery{
			Host:            "api.example.com",
			OpenTest:        "test-b",
			OwnedByOpenTest: false,
			LiveLower:       map[string]string{"authorization": "Bearer user-a-static"},
			RecLower:        map[string]string{"authorization": "Bearer user-b-static"},
		}); !refused || len(hdrs) != 1 || hdrs[0] != "authorization" {
			t.Fatalf("expected non-owned recording refusal, got refused=%v hdrs=%v", refused, hdrs)
		}

		// With inbound origin carrying user-a-static, even test-b's own recording is refused.
		ks := dynamicval.NewKnownSet()
		ks.AddInbound("Bearer user-a-static")
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		if refused, _ := idx.Evaluate(models.LoginWallQuery{
			Host:            "api.example.com",
			OpenTest:        "test-b",
			OwnedByOpenTest: true,
			LiveLower:       map[string]string{"authorization": "Bearer user-a-static"},
			RecLower:        map[string]string{"authorization": "Bearer user-b-static"},
			LiveInOpenTestInbound: func(raw, norm string) bool {
				return integrations.LiveValueInInboundOrigin(mm, raw, norm)
			},
		}); !refused {
			t.Fatal("expected own recording refusal when live login stands in open test inbound origin")
		}
	})

	t.Run("recorded_window_schedule_exposed_under_exact_serving_for_renewal_and_overlap", func(t *testing.T) {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		var ws []models.TestWindow
		var all []*models.Mock
		for i := 1; i <= 10; i++ {
			s := t0.Add(time.Duration(i*10) * time.Second)
			ws = append(ws, models.TestWindow{TestCase: fmt.Sprintf("test-%d", i), Start: s, End: s.Add(5 * time.Second)})
			tok := "Bearer ya29-t1"
			if i >= 6 {
				tok = "Bearer ya29-t2"
			}
			all = append(all, &models.Mock{
				Name: fmt.Sprintf("m-%d", i),
				Kind: models.GRPC_EXPORT,
				Spec: models.MockSpec{
					ReqTimestampMock: s.Add(2 * time.Second),
					GRPCReq: &models.GrpcReq{
						Headers: models.GrpcHeaders{
							PseudoHeaders:   map[string]string{":authority": "pubsub.googleapis.com", ":path": "/svc/Call"},
							OrdinaryHeaders: map[string]string{"authorization": tok},
						},
					},
				},
			})
		}
		mm.SeedRecordedWindows(ws)
		setRecordedAllSlice(mm, all)

		if sched := integrations.RecordedWindowScheduleOf(mm); sched == nil || sched.Len() != 10 {
			t.Fatalf("expected 10 recorded windows, got %v", sched)
		}
		idx := integrations.LoginWallIndexFor(mm, models.GRPC_EXPORT)
		if refused, _ := idx.Evaluate(models.LoginWallQuery{
			Host:            "pubsub.googleapis.com",
			OpenTest:        "test-6",
			OwnedByOpenTest: true,
			LiveLower:       map[string]string{"authorization": "Bearer ya29-t1"},
			RecLower:        map[string]string{"authorization": "Bearer ya29-t2"},
		}); refused {
			t.Fatal("non-overlapping renewal in test-6 must keep own recording eligible")
		}
	})

	t.Run("cookie_renewal_chain_never_links_login_or_logout_switch_but_links_sliding_and_bg_cookies", func(t *testing.T) {
		// HTTP/1.1, HTTP/2, and gRPC: POST /login & POST /logout carrying a
		// prior user's cookie in a shared jar and returning a new Set-Cookie
		// must NEVER link user A and user B, while GET /me, GET /status, and
		// gRPC /shop.Login/me & /shop.Login/status MUST chain sliding/route
		// cookies transitively.
		h1Mocks := []*models.Mock{
			{
				Name: "h1-login-bob",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(1 * time.Second),
					HTTPReq: &models.HTTPReq{
						Method: models.Method("POST"),
						URL:    "http://shop.test/login",
						Header: map[string]string{"Host": "shop.test", "Cookie": "sid=ann1"},
						Body:   "user=bob&password=secret",
					},
					HTTPResp: &models.HTTPResp{
						Header: map[string]string{"Set-Cookie": "sid=bob1; Path=/"},
					},
				},
			},
			{
				Name: "h1-logout-bob",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(2 * time.Second),
					HTTPReq: &models.HTTPReq{
						Method: models.Method("POST"),
						URL:    "http://shop.test/logout",
						Header: map[string]string{"Host": "shop.test", "Cookie": "sid=bob1"},
					},
					HTTPResp: &models.HTTPResp{
						Header: map[string]string{"Set-Cookie": "sid=anon1; Path=/"},
					},
				},
			},
			{
				Name: "h1-slide-1",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(3 * time.Second),
					HTTPReq: &models.HTTPReq{
						Method: models.Method("GET"),
						URL:    "http://shop.test/me",
						Header: map[string]string{"Host": "shop.test", "Cookie": "sid=ann1"},
					},
					HTTPResp: &models.HTTPResp{
						Header: map[string]string{"Set-Cookie": "sid=ann2; Path=/"},
					},
				},
			},
		}
		mmH1 := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmH1.Close()
		setRecordedAllSlice(mmH1, h1Mocks)
		mmH1.SetFilteredMocks(h1Mocks)
		idxH1 := integrations.LoginWallIndexFor(mmH1, models.HTTP)
		if idxH1.SameCookieLogin("shop.test", "sid=ann1", "sid=bob1") {
			t.Fatal("HTTP/1.1 POST /login must NOT link ann1 and bob1")
		}
		if idxH1.SameCookieLogin("shop.test", "sid=bob1", "sid=anon1") {
			t.Fatal("HTTP/1.1 POST /logout must NOT link bob1 and anon1")
		}
		if !idxH1.SameCookieLogin("shop.test", "sid=ann1", "sid=ann2") {
			t.Fatal("HTTP/1.1 GET /me sliding Set-Cookie MUST link ann1 and ann2")
		}

		h2Mocks := []*models.Mock{
			{
				Name: "h2-login-bob",
				Kind: models.HTTP2,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(1 * time.Second),
					HTTP2Req: &models.HTTP2Req{
						Method:    "POST",
						Authority: "shop.test:8443",
						URL:       "/login",
						Headers:   map[string]string{"cookie": "sid=ann1"},
						Body:      "user=bob&password=secret",
					},
					HTTP2Resp: &models.HTTP2Resp{
						Headers: map[string]string{"set-cookie": "sid=bob1; Path=/"},
					},
				},
			},
			{
				Name: "h2-status-route",
				Kind: models.HTTP2,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(2 * time.Second),
					HTTP2Req: &models.HTTP2Req{
						Method:    "GET",
						Authority: "shop.test:8443",
						URL:       "/status",
						Headers:   map[string]string{"cookie": "lbroute=r1; sid=ann1"},
					},
					HTTP2Resp: &models.HTTP2Resp{
						Headers: map[string]string{"set-cookie": "lbroute=r2; Path=/"},
					},
				},
			},
		}
		mmH2 := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmH2.Close()
		setRecordedAllSlice(mmH2, h2Mocks)
		mmH2.SetFilteredMocks(h2Mocks)
		idxH2 := integrations.LoginWallIndexFor(mmH2, models.HTTP2)
		if idxH2.SameCookieLogin("shop.test:8443", "sid=ann1", "sid=bob1") {
			t.Fatal("HTTP/2 POST /login must NOT link ann1 and bob1")
		}
		if !idxH2.SameCookieLogin("shop.test:8443", "lbroute=r1; sid=ann1", "lbroute=r2; sid=ann1") {
			t.Fatal("HTTP/2 GET /status rotating lbroute MUST link r1 and r2")
		}

		grpcMocks := []*models.Mock{
			{
				Name: "grpc-login-bob",
				Kind: models.GRPC_EXPORT,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(1 * time.Second),
					GRPCReq: &models.GrpcReq{
						Headers: models.GrpcHeaders{
							PseudoHeaders:   map[string]string{":authority": "shop.test:8443", ":path": "/shop.Login/login"},
							OrdinaryHeaders: map[string]string{"cookie": "sid=ann1"},
						},
					},
					GRPCResp: &models.GrpcResp{
						Headers: models.GrpcHeaders{
							OrdinaryHeaders: map[string]string{"set-cookie": "sid=bob1"},
						},
					},
				},
			},
			{
				Name: "grpc-logout-bob",
				Kind: models.GRPC_EXPORT,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(2 * time.Second),
					GRPCReq: &models.GrpcReq{
						Headers: models.GrpcHeaders{
							PseudoHeaders:   map[string]string{":authority": "shop.test:8443", ":path": "/shop.Login/logout"},
							OrdinaryHeaders: map[string]string{"cookie": "sid=bob1"},
						},
					},
					GRPCResp: &models.GrpcResp{
						Headers: models.GrpcHeaders{
							OrdinaryHeaders: map[string]string{"set-cookie": "sid=anon1"},
						},
					},
				},
			},
			{
				Name: "grpc-slide-me",
				Kind: models.GRPC_EXPORT,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(3 * time.Second),
					GRPCReq: &models.GrpcReq{
						Headers: models.GrpcHeaders{
							PseudoHeaders:   map[string]string{":authority": "shop.test:8443", ":path": "/shop.Login/me"},
							OrdinaryHeaders: map[string]string{"cookie": "sid=ann1"},
						},
					},
					GRPCResp: &models.GrpcResp{
						Headers: models.GrpcHeaders{
							OrdinaryHeaders: map[string]string{"set-cookie": "sid=ann2"},
						},
					},
				},
			},
		}
		mmG := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmG.Close()
		setRecordedAllSlice(mmG, grpcMocks)
		mmG.SetFilteredMocks(grpcMocks)
		idxG := integrations.LoginWallIndexFor(mmG, models.GRPC_EXPORT)
		if idxG.SameCookieLogin("shop.test:8443", "sid=ann1", "sid=bob1") {
			t.Fatal("gRPC /shop.Login/login must NOT link ann1 and bob1")
		}
		if idxG.SameCookieLogin("shop.test:8443", "sid=bob1", "sid=anon1") {
			t.Fatal("gRPC /shop.Login/logout must NOT link bob1 and anon1")
		}
		if !idxG.SameCookieLogin("shop.test:8443", "sid=ann1", "sid=ann2") {
			t.Fatal("gRPC /shop.Login/me sliding Set-Cookie MUST link ann1 and ann2 (service name Login must not block /me)")
		}
	})

	t.Run("refresh_non_switch_paths_and_same_user_relogin_link_while_credential_switches_stay_apart", func(t *testing.T) {
		t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
		host := "app.example.test"

		// 1. HTTP/1.1 paths that MUST keep cookie renewal links.
		mustLinkHTTP := []struct {
			name   string
			method models.Method
			url    string
			body   string
			c1     string
			c2     string
		}{
			{"auth_refresh", models.Method("POST"), "https://app.example.test/auth/refresh", `{}`, "sid=ar1", "sid=ar2"},
			{"token_refresh", models.Method("POST"), "https://app.example.test/token/refresh", `{}`, "sid=tr1", "sid=tr2"},
			{"auth_session_refresh", models.Method("POST"), "https://app.example.test/auth/session/refresh", `{}`, "sid=asr1", "sid=asr2"},
			{"get_api_auth_session", models.Method("GET"), "https://app.example.test/api/auth/session", "", "sid=gas1", "sid=gas2"},
			{"get_auth_me", models.Method("GET"), "https://app.example.test/auth/me", "", "sid=gam1", "sid=gam2"},
			{"get_sessions_seats", models.Method("GET"), "https://app.example.test/api/sessions/42/seats", "", "sid=gss1", "sid=gss2"},
			{"post_register_sales", models.Method("POST"), "https://app.example.test/register/3/sales", `{"item":"pen"}`, "sid=prs1", "sid=prs2"},
			{"get_signing_requests", models.Method("GET"), "https://app.example.test/signing/requests", "", "sid=gsr1", "sid=gsr2"},
			{"get_login_history", models.Method("GET"), "https://app.example.test/login-history", "", "sid=glh1", "sid=glh2"},
			{"put_user_password", models.Method("PUT"), "https://app.example.test/users/7", `{"password":"new-secret"}`, "sid=pup1", "sid=pup2"},
			{"twirp_login_status", models.Method("POST"), "https://app.example.test/twirp/shop.Login/Status", `{}`, "sid=tls1", "sid=tls2"},
			{"host_named_login_no_path", models.Method("GET"), "http://login.example.com", "", "sid=hnl1", "sid=hnl2"},
		}
		var httpMocks []*models.Mock
		for i, tc := range mustLinkHTTP {
			httpMocks = append(httpMocks, &models.Mock{
				Name: "link-" + tc.name,
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(time.Duration(i+1) * time.Second),
					HTTPReq: &models.HTTPReq{
						Method: tc.method,
						URL:    tc.url,
						Header: map[string]string{"Host": host, "Cookie": tc.c1},
						Body:   tc.body,
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Set-Cookie": tc.c2 + "; Path=/"},
					},
				},
			})
		}

		// 2. Same-user re-login (e.g. SAP B1 / Odoo / sliding background + re-login) MUST stay linked,
		// while a DIFFERENT user signing in through the same jar MUST NOT link.
		httpMocks = append(httpMocks,
			&models.Mock{
				Name: "relogin-svc-1",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(30 * time.Second),
					HTTPReq: &models.HTTPReq{
						Method: models.Method("POST"),
						URL:    "https://app.example.test/b1s/v1/Login",
						Header: map[string]string{"Host": host},
						Body:   `{"UserName":"svc","Password":"secret"}`,
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Set-Cookie": "sid=svc1; Path=/"},
					},
				},
			},
			&models.Mock{
				Name: "relogin-svc-slide",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(31 * time.Second),
					HTTPReq: &models.HTTPReq{
						Method: models.Method("GET"),
						URL:    "https://app.example.test/b1s/v1/Items",
						Header: map[string]string{"Host": host, "Cookie": "sid=svc1"},
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Set-Cookie": "sid=svc2; Path=/"},
					},
				},
			},
			&models.Mock{
				Name: "relogin-svc-2",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(32 * time.Second),
					HTTPReq: &models.HTTPReq{
						Method: models.Method("POST"),
						URL:    "https://app.example.test/b1s/v1/Login",
						Header: map[string]string{"Host": host, "Cookie": "sid=svc2"},
						Body:   `{"UserName":"svc","Password":"secret"}`,
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Set-Cookie": "sid=svc3; Path=/"},
					},
				},
			},
			&models.Mock{
				Name: "relogin-other-user",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(33 * time.Second),
					HTTPReq: &models.HTTPReq{
						Method: models.Method("POST"),
						URL:    "https://app.example.test/b1s/v1/Login",
						Header: map[string]string{"Host": host, "Cookie": "sid=svc3"},
						Body:   `{"UserName":"bob","Password":"other"}`,
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Set-Cookie": "sid=bob9; Path=/"},
					},
				},
			},
		)

		// 3. Session/credential switches that MUST NOT link distinct users.
		longPad := make([]byte, 5000)
		for i := range longPad {
			longPad[i] = 'a'
		}
		mustNotLinkHTTP := []struct {
			name   string
			method models.Method
			url    string
			body   string
			c1     string
			c2     string
		}{
			{"post_session", models.Method("POST"), "https://app.example.test/session", `{"user":"bob"}`, "sid=ps1", "sid=ps2"},
			{"delete_session", models.Method("DELETE"), "https://app.example.test/session", "", "sid=ds1", "sid=ds2"},
			{"post_auth", models.Method("POST"), "https://app.example.test/auth", `{"user":"bob"}`, "sid=pa1", "sid=pa2"},
			{"wp_login_pwd", models.Method("POST"), "https://app.example.test/wp-login.php", "log=bob&pwd=secret", "sid=wp1", "sid=wp2"},
			{"otp_verify", models.Method("POST"), "https://app.example.test/otp/verify", `{"phone":"+1","otp":"123456"}`, "sid=ov1", "sid=ov2"},
			{"saml_acs", models.Method("POST"), "https://app.example.test/saml/acs", "SAMLResponse=PHNhbWw+", "sid=sa1", "sid=sa2"},
			{"api_enter_pass", models.Method("POST"), "https://app.example.test/api/enter", `{"username":"bob","pass":"secret"}`, "sid=ep1", "sid=ep2"},
			{"graphql_login", models.Method("POST"), "https://app.example.test/graphql", `{"query":"mutation { login(user: \"bob\", password: \"secret\") { ok } }"}`, "sid=gq1", "sid=gq2"},
			{"long_body_password_past_4kb", models.Method("POST"), "https://app.example.test/api/enter", `{"pad":"` + string(longPad) + `","password":"secret"}`, "sid=lb1", "sid=lb2"},
		}
		for i, tc := range mustNotLinkHTTP {
			httpMocks = append(httpMocks, &models.Mock{
				Name: "nolink-" + tc.name,
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(time.Duration(40+i) * time.Second),
					HTTPReq: &models.HTTPReq{
						Method: tc.method,
						URL:    tc.url,
						Header: map[string]string{"Host": host, "Cookie": tc.c1},
						Body:   tc.body,
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Set-Cookie": tc.c2 + "; Path=/"},
					},
				},
			})
		}

		// 4. Real-store Evaluate check: startup read recorded with v1, renewed via
		// POST /auth/refresh to v2, then evaluated inside a test carrying v2
		// against the unowned startup read -> must NOT be refused.
		startupCfg := &models.Mock{
			Name: "startup-cfg-v1",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: t0,
				HTTPReq: &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    "https://app.example.test/settings",
					Header: map[string]string{"Host": host, "Cookie": "sid=ar1"},
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			},
		}
		httpMocks = append([]*models.Mock{startupCfg}, httpMocks...)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		setRecordedAllSlice(mm, httpMocks)
		mm.SetFilteredMocks(httpMocks)
		idx := integrations.LoginWallIndexFor(mm, models.HTTP)

		for _, tc := range mustLinkHTTP {
			checkHost := host
			if tc.name == "host_named_login_no_path" {
				checkHost = "login.example.com"
			}
			if !idx.SameCookieLogin(checkHost, tc.c1, tc.c2) {
				t.Errorf("HTTP %s (%s %s) MUST keep cookie renewal link (%s <-> %s)", tc.name, tc.method, tc.url, tc.c1, tc.c2)
			}
		}
		if !idx.SameCookieLogin(host, "sid=svc1", "sid=svc3") {
			t.Error("same-user re-login through /b1s/v1/Login MUST keep cookie renewal link (svc1 <-> svc3)")
		}
		if idx.SameCookieLogin(host, "sid=svc3", "sid=bob9") {
			t.Error("different-user login through /b1s/v1/Login MUST NOT link svc3 and bob9")
		}
		for _, tc := range mustNotLinkHTTP {
			if idx.SameCookieLogin(host, tc.c1, tc.c2) {
				t.Errorf("HTTP %s (%s %s) MUST NOT link distinct users (%s <-> %s)", tc.name, tc.method, tc.url, tc.c1, tc.c2)
			}
		}
		refused, refusedHdrs := idx.Evaluate(models.LoginWallQuery{
			Host:            host,
			OwnedByOpenTest: false,
			LiveLower:       map[string]string{"cookie": "sid=ar2"},
			RecLower:        map[string]string{"cookie": "sid=ar1"},
		})
		if refused {
			t.Fatalf("startup read with v1 evaluated against live v2 after /auth/refresh MUST NOT be refused, got refused=%v hdrs=%v", refused, refusedHdrs)
		}

		// 5. HTTP/2 refresh vs session switch parity.
		h2Mocks := []*models.Mock{
			{
				Name: "h2-auth-refresh",
				Kind: models.HTTP2,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(1 * time.Second),
					HTTP2Req: &models.HTTP2Req{
						Method:    models.Method("POST"),
						URL:       "/auth/refresh",
						Authority: host,
						Headers:   map[string]string{"cookie": "sid=h2r1"},
					},
					HTTP2Resp: &models.HTTP2Resp{
						StatusCode: 200,
						Headers:    map[string]string{"set-cookie": "sid=h2r2; Path=/"},
					},
				},
			},
			{
				Name: "h2-get-auth-session",
				Kind: models.HTTP2,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(2 * time.Second),
					HTTP2Req: &models.HTTP2Req{
						Method:    models.Method("GET"),
						URL:       "/api/auth/session",
						Authority: host,
						Headers:   map[string]string{"cookie": "sid=h2s1"},
					},
					HTTP2Resp: &models.HTTP2Resp{
						StatusCode: 200,
						Headers:    map[string]string{"set-cookie": "sid=h2s2; Path=/"},
					},
				},
			},
			{
				Name: "h2-post-session-switch",
				Kind: models.HTTP2,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(3 * time.Second),
					HTTP2Req: &models.HTTP2Req{
						Method:    models.Method("POST"),
						URL:       "/session",
						Authority: host,
						Headers:   map[string]string{"cookie": "sid=h2p1"},
						Body:      `{"user":"bob"}`,
					},
					HTTP2Resp: &models.HTTP2Resp{
						StatusCode: 200,
						Headers:    map[string]string{"set-cookie": "sid=h2p2; Path=/"},
					},
				},
			},
			{
				Name: "h2-logout-switch",
				Kind: models.HTTP2,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(4 * time.Second),
					HTTP2Req: &models.HTTP2Req{
						Method:    models.Method("POST"),
						URL:       "/logout",
						Authority: host,
						Headers:   map[string]string{"cookie": "sid=h2l1"},
					},
					HTTP2Resp: &models.HTTP2Resp{
						StatusCode: 200,
						Headers:    map[string]string{"set-cookie": "sid=h2l2; Path=/"},
					},
				},
			},
		}
		mmH2 := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmH2.Close()
		setRecordedAllSlice(mmH2, h2Mocks)
		mmH2.SetFilteredMocks(h2Mocks)
		idxH2 := integrations.LoginWallIndexFor(mmH2, models.HTTP2)
		if !idxH2.SameCookieLogin(host, "sid=h2r1", "sid=h2r2") {
			t.Error("HTTP/2 POST /auth/refresh MUST keep cookie renewal link")
		}
		if !idxH2.SameCookieLogin(host, "sid=h2s1", "sid=h2s2") {
			t.Error("HTTP/2 GET /api/auth/session MUST keep cookie renewal link")
		}
		if idxH2.SameCookieLogin(host, "sid=h2p1", "sid=h2p2") {
			t.Error("HTTP/2 POST /session MUST NOT link distinct users")
		}
		if idxH2.SameCookieLogin(host, "sid=h2l1", "sid=h2l2") {
			t.Error("HTTP/2 POST /logout MUST NOT link across logout")
		}

		// 6. gRPC GetLastLogin links while CreateSession does not.
		grpcMocks := []*models.Mock{
			{
				Name: "grpc-get-last-login",
				Kind: models.GRPC_EXPORT,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(1 * time.Second),
					GRPCReq: &models.GrpcReq{
						Headers: models.GrpcHeaders{
							PseudoHeaders:   map[string]string{":authority": host, ":path": "/shop.Audit/GetLastLogin"},
							OrdinaryHeaders: map[string]string{"cookie": "sid=gl1"},
						},
					},
					GRPCResp: &models.GrpcResp{
						Headers: models.GrpcHeaders{
							OrdinaryHeaders: map[string]string{"set-cookie": "sid=gl2"},
						},
					},
				},
			},
			{
				Name: "grpc-create-session",
				Kind: models.GRPC_EXPORT,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(2 * time.Second),
					GRPCReq: &models.GrpcReq{
						Headers: models.GrpcHeaders{
							PseudoHeaders:   map[string]string{":authority": host, ":path": "/shop.Auth/CreateSession"},
							OrdinaryHeaders: map[string]string{"cookie": "sid=gc1"},
						},
					},
					GRPCResp: &models.GrpcResp{
						Headers: models.GrpcHeaders{
							OrdinaryHeaders: map[string]string{"set-cookie": "sid=gc2"},
						},
					},
				},
			},
		}
		mmG := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmG.Close()
		setRecordedAllSlice(mmG, grpcMocks)
		mmG.SetFilteredMocks(grpcMocks)
		idxG := integrations.LoginWallIndexFor(mmG, models.GRPC_EXPORT)
		if !idxG.SameCookieLogin(host, "sid=gl1", "sid=gl2") {
			t.Error("gRPC /shop.Audit/GetLastLogin MUST keep cookie renewal link")
		}
		if idxG.SameCookieLogin(host, "sid=gc1", "sid=gc2") {
			t.Error("gRPC /shop.Auth/CreateSession MUST NOT link distinct users")
		}

		// 7. Real MockManager multi-restaging and Close must never recurse and must drop stale entries.
		mmClose := proxy.NewMockManager(nil, nil, zap.NewNop())
		setRecordedAllSlice(mmClose, grpcMocks[:1])
		mmClose.SetFilteredMocks(grpcMocks[:1])
		idxBefore := integrations.LoginWallIndexFor(mmClose, models.GRPC_EXPORT)
		if !idxBefore.SameCookieLogin(host, "sid=gl1", "sid=gl2") {
			t.Error("first staging must link gl1 and gl2")
		}
		setRecordedAllSlice(mmClose, grpcMocks[1:])
		mmClose.SetFilteredMocks(grpcMocks[1:])
		idxAfter := integrations.LoginWallIndexFor(mmClose, models.GRPC_EXPORT)
		if idxAfter.SameCookieLogin(host, "sid=gl1", "sid=gl2") {
			t.Error("second staging must clear prior login-wall index")
		}
		mmClose.Close()
		// Second call after Close must also be safe and non-recursive.
		_ = integrations.LoginWallIndexFor(mmClose, models.GRPC_EXPORT)
	})
}
