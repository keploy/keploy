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
			{"long_body_password_past_4kb", models.Method("POST"), "https://app.example.test/api/enter", `{"username":"bob","pad":"` + string(longPad) + `","password":"secret"}`, "sid=lb1", "sid=lb2"},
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

		// 8. Same-user re-login across two workers (empty cookie jar), Odoo random
		// JSON-RPC id, Django CSRF token, vCenter Basic empty body, and logout +
		// re-login MUST all link, while different users remain separated.
		mkHTTP := func(name, method, rawURL, reqCookie, body, setCookie string) *models.Mock {
			reqHdr := map[string]string{"Host": host}
			if reqCookie != "" {
				reqHdr["Cookie"] = reqCookie
			}
			respHdr := map[string]string{}
			if setCookie != "" {
				respHdr["Set-Cookie"] = setCookie
			}
			return &models.Mock{
				Name: name,
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(time.Second),
					HTTPReq: &models.HTTPReq{
						Method: models.Method(method),
						URL:    rawURL,
						Header: reqHdr,
						Body:   body,
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Header:     respHdr,
					},
				},
			}
		}
		reloginMocks := []*models.Mock{
			// Two workers signing in with empty jar for the same SAP account.
			mkHTTP("w1-login", "POST", "https://"+host+"/b1s/v1/Login", "", `{"CompanyDB":"SBODemo","UserName":"svc","Password":"secret"}`, "B1SESSION=w1s; Path=/"),
			mkHTTP("w2-login", "POST", "https://"+host+"/b1s/v1/Login", "", `{"CompanyDB":"SBODemo","UserName":"svc","Password":"secret"}`, "B1SESSION=w2s; Path=/"),
			// Odoo JSON-RPC with changing random id.
			mkHTTP("odoo-1", "POST", "https://"+host+"/web/session/authenticate", "", `{"jsonrpc":"2.0","id":101,"params":{"db":"prod","login":"svc@corp","password":"pw"}}`, "session_id=od1; Path=/"),
			mkHTTP("odoo-2", "POST", "https://"+host+"/web/session/authenticate", "session_id=od1", `{"jsonrpc":"2.0","id":999,"params":{"db":"prod","login":"svc@corp","password":"pw"}}`, "session_id=od2; Path=/"),
			// Django form login with changing CSRF token and logout in between.
			mkHTTP("dj-1", "POST", "https://"+host+"/accounts/login", "", "csrfmiddlewaretoken=tok1&username=djuser&password=pw", "sessionid=dj1; Path=/"),
			mkHTTP("dj-out", "POST", "https://"+host+"/accounts/logout", "sessionid=dj1", "", "sessionid=deleted; Max-Age=0; Path=/"),
			mkHTTP("dj-2", "POST", "https://"+host+"/accounts/login", "", "csrfmiddlewaretoken=tok2&username=djuser&password=pw", "sessionid=dj2; Path=/"),
			// Comma-joined Set-Cookie with LB cookie first.
			mkHTTP("lb-join-1", "POST", "https://"+host+"/api/login", "", `{"email":"lb@corp","password":"pw"}`, "AWSALB=lb1; Path=/, sid=lb_s1; Path=/"),
			mkHTTP("lb-join-2", "POST", "https://"+host+"/api/login", "", `{"email":"lb@corp","password":"pw"}`, "AWSALB=lb2; Path=/, sid=lb_s2; Path=/"),
			// Distinct user on same endpoint must NOT link.
			mkHTTP("dj-bob", "POST", "https://"+host+"/accounts/login", "sessionid=dj2", "csrfmiddlewaretoken=tok3&username=bob&password=pw", "sessionid=djbob; Path=/"),
		}
		// vCenter POST /api/session with Basic auth and empty body.
		vc1 := mkHTTP("vc-1", "POST", "https://"+host+"/api/session", "", "", "vmware-api-session-id=vc1; Path=/")
		vc1.Spec.HTTPReq.Header["Authorization"] = "Basic dmN1c2VyOnB3"
		vc2 := mkHTTP("vc-2", "POST", "https://"+host+"/api/session", "", "", "vmware-api-session-id=vc2; Path=/")
		vc2.Spec.HTTPReq.Header["Authorization"] = "Basic dmN1c2VyOnB3"
		reloginMocks = append(reloginMocks, vc1, vc2)
		mmRelogin := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmRelogin.Close()
		setRecordedAllSlice(mmRelogin, reloginMocks)
		mmRelogin.SetFilteredMocks(reloginMocks)
		idxRelogin := integrations.LoginWallIndexFor(mmRelogin, models.HTTP)
		if !idxRelogin.SameCookieLogin(host, "B1SESSION=w1s", "B1SESSION=w2s") {
			t.Error("two workers with empty jar for same user MUST link")
		}
		if !idxRelogin.SameCookieLogin(host, "session_id=od1", "session_id=od2") {
			t.Error("Odoo re-login with different JSON-RPC id MUST link")
		}
		if !idxRelogin.SameCookieLogin(host, "sessionid=dj1", "sessionid=dj2") {
			t.Error("Django re-login with different CSRF token across logout MUST link")
		}
		if idxRelogin.SameCookieLogin(host, "sessionid=dj1", "sessionid=deleted") {
			t.Error("Max-Age=0 cleared cookie must NOT be linked")
		}
		if idxRelogin.SameCookieLogin(host, "sessionid=dj2", "sessionid=djbob") {
			t.Error("different user login MUST NOT link")
		}
		if !idxRelogin.SameCookieLogin(host, "sid=lb_s1", "sid=lb_s2") {
			t.Error("comma-joined Set-Cookie with LB cookie first MUST link")
		}
		if !idxRelogin.SameCookieLogin(host, "vmware-api-session-id=vc1", "vmware-api-session-id=vc2") {
			t.Error("vCenter Basic auth empty-body re-login MUST link")
		}

		// 9. Auxiliary cookie added or dropped (cart_id, XSRF-TOKEN) keeps the
		// same session linked when the shared session cookie matches or chains.
		if !idxRelogin.SameCookieLogin(host, "session_id=od1; cart_id=c7", "session_id=od1") {
			t.Error("adding cart_id cookie must preserve SameCookieLogin")
		}
		if !idxRelogin.SameCookieLogin(host, "session_id=od2; XSRF-TOKEN=x9", "session_id=od1") {
			t.Error("adding XSRF-TOKEN alongside chained session cookie must preserve SameCookieLogin")
		}
		if !idxRelogin.SameCookieLogin(host, "session_id=od1", "session_id=od1; cart_id=c7") {
			t.Error("dropping auxiliary cookie must preserve SameCookieLogin")
		}
		if idxRelogin.SameCookieLogin(host, "sessionid=djbob; cart_id=c7", "sessionid=dj2; cart_id=c7") {
			t.Error("different unlinked session cookie MUST still fail even when cart_id matches")
		}

		// 10. Ordinary POST bodies with pin/pass/otp/password on non-login paths
		// keep rolling cookie links, while Symfony /login_check and Tomcat
		// /j_security_check separate distinct users.
		postEdgeMocks := []*models.Mock{
			mkHTTP("addr-pin", "POST", "https://"+host+"/orders", "sid=o1", `{"address":{"pin":"560001"}}`, "sid=o2; Path=/"),
			mkHTTP("res-pass", "POST", "https://"+host+"/results", "sid=o2", `{"pass":12,"fail":0}`, "sid=o3; Path=/"),
			mkHTTP("sms-otp", "POST", "https://"+host+"/notes", "sid=o3", `{"text":"Your OTP: 4821"}`, "sid=o4; Path=/"),
			mkHTTP("create-user", "POST", "https://"+host+"/users", "sid=o4", `{"name":"Ann","email":"ann@corp","password":"pw"}`, "sid=o5; Path=/"),
			mkHTTP("change-pw", "POST", "https://"+host+"/account/password", "sid=o5", `{"user":"ann","password":"new"}`, "sid=o6; Path=/"),
			mkHTTP("symf-switch", "POST", "https://"+host+"/login_check", "sid=sym1", "_username=bob&_password=x", "sid=sym2; Path=/"),
			mkHTTP("jsec-switch", "POST", "https://"+host+"/j_security_check", "sid=jee1", "j_username=bob&j_password=x", "sid=jee2; Path=/"),
		}
		mmPost := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmPost.Close()
		setRecordedAllSlice(mmPost, postEdgeMocks)
		mmPost.SetFilteredMocks(postEdgeMocks)
		idxPost := integrations.LoginWallIndexFor(mmPost, models.HTTP)
		if !idxPost.SameCookieLogin(host, "sid=o1", "sid=o6") {
			t.Error("rolling cookie across pin/pass/OTP text/POST users/account password MUST remain linked")
		}
		if idxPost.SameCookieLogin(host, "sid=sym1", "sid=sym2") {
			t.Error("Symfony POST /login_check MUST NOT link distinct users")
		}
		if idxPost.SameCookieLogin(host, "sid=jee1", "sid=jee2") {
			t.Error("Tomcat POST /j_security_check MUST NOT link distinct users")
		}

		// 11. Two tenants with the same username (tenantId / numeric tenant_id)
		// MUST stay separated; Frappe (usr) & CouchDB (/_session name) MUST link;
		// Indian order with phone + postal pin / CI pass:12 MUST link; missing
		// login-issued session cookie after logout MUST NOT match on csrftoken.
		dataLeakMocks := []*models.Mock{
			mkHTTP("t-acme", "POST", "https://"+host+"/api/login", "", `{"tenantId":"acme","username":"admin","password":"pw"}`, "sid=tacme; Path=/"),
			mkHTTP("t-beta", "POST", "https://"+host+"/api/login", "sid=tacme", `{"tenantId":"beta","username":"admin","password":"pw"}`, "sid=tbeta; Path=/"),
			mkHTTP("t-n7", "POST", "https://"+host+"/api/login", "", `{"tenant_id":7,"username":"admin","password":"pw"}`, "sid=tn7; Path=/"),
			mkHTTP("t-n8", "POST", "https://"+host+"/api/login", "sid=tn7", `{"tenant_id":8,"username":"admin","password":"pw"}`, "sid=tn8; Path=/"),
			mkHTTP("frappe-1", "POST", "https://"+host+"/api/method/login", "", `{"usr":"svc","pwd":"pw"}`, "sid=fr1; Path=/"),
			mkHTTP("frappe-2", "POST", "https://"+host+"/api/method/login", "sid=fr1", `{"usr":"svc","pwd":"pw"}`, "sid=fr2; Path=/"),
			mkHTTP("couch-1", "POST", "https://"+host+"/_session", "", "name=svc&password=pw", "AuthSession=c1; Path=/"),
			mkHTTP("couch-2", "POST", "https://"+host+"/_session", "", "name=svc&password=pw", "AuthSession=c2; Path=/"),
			mkHTTP("in-order-pin", "POST", "https://"+host+"/orders", "sid=ord1", `{"phone":"+919800000000","email":"a@b.com","address":{"pin":"560001"}}`, "sid=ord2; Path=/"),
			mkHTTP("ci-pass-num", "POST", "https://"+host+"/results", "sid=ord2", `{"user":"ci","pass":12,"fail":0}`, "sid=ord3; Path=/"),
			mkHTTP("order-confirm", "POST", "https://"+host+"/orders/confirm", "sid=ord3", `{"pin":"560001"}`, "sid=ord4; Path=/"),
		}
		mmDL := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmDL.Close()
		setRecordedAllSlice(mmDL, dataLeakMocks)
		mmDL.SetFilteredMocks(dataLeakMocks)
		idxDL := integrations.LoginWallIndexFor(mmDL, models.HTTP)
		if idxDL.SameCookieLogin(host, "sid=tacme", "sid=tbeta") {
			t.Error("two tenants (tenantId acme vs beta) with same username MUST NOT link")
		}
		if idxDL.SameCookieLogin(host, "sid=tn7", "sid=tn8") {
			t.Error("two numeric tenants (tenant_id 7 vs 8) with same username MUST NOT link")
		}
		if !idxDL.SameCookieLogin(host, "sid=fr1", "sid=fr2") {
			t.Error("Frappe usr/pwd re-login MUST link")
		}
		if !idxDL.SameCookieLogin(host, "AuthSession=c1", "AuthSession=c2") {
			t.Error("CouchDB /_session name/password re-login MUST link")
		}
		if !idxDL.SameCookieLogin(host, "sid=ord1", "sid=ord4") {
			t.Error("order with phone+pin, numeric pass, and /orders/confirm MUST keep rolling cookie link")
		}
		if idxDL.SameCookieLogin(host, "csrftoken=t", "csrftoken=t; sid=tacme") {
			t.Error("missing login-issued session cookie after logout MUST NOT match on csrftoken alone")
		}

		// 12. CSRF / volatile fields (_csrf, _csrf_token, __RequestVerificationToken,
		// deviceId) MUST still link same-user logins, while logins without a
		// recognized user field (POS terminal+pin, OTP+trustDevice, SAML RelayState)
		// or with differing id / Basic auth / >2^53 numeric tenantId MUST stay apart.
		mkHTTPAuth := func(name, urlStr, authHdr, body, setCookie string) *models.Mock {
			m := mkHTTP(name, "POST", urlStr, "", body, setCookie)
			m.Spec.HTTPReq.Header["Authorization"] = authHdr
			return m
		}
		csrfAndLeakMocks := []*models.Mock{
			// Spring _csrf, Symfony _csrf_token, ASP.NET __RequestVerificationToken, JSON deviceId
			mkHTTP("sp-1", "POST", "https://"+host+"/login", "", "username=svc&password=x&_csrf=u1", "JSESSIONID=sp1; Path=/"),
			mkHTTP("sp-2", "POST", "https://"+host+"/login", "", "username=svc&password=x&_csrf=u2", "JSESSIONID=sp2; Path=/"),
			mkHTTP("sy-1", "POST", "https://"+host+"/login_check", "", "_username=svc&_password=x&_csrf_token=t1", "PHPSESSID=sy1; Path=/"),
			mkHTTP("sy-2", "POST", "https://"+host+"/login_check", "", "_username=svc&_password=x&_csrf_token=t2", "PHPSESSID=sy2; Path=/"),
			mkHTTP("as-1", "POST", "https://"+host+"/login", "", "Email=svc@co&Password=x&__RequestVerificationToken=a1", "asp=as1; Path=/"),
			mkHTTP("as-2", "POST", "https://"+host+"/login", "", "Email=svc@co&Password=x&__RequestVerificationToken=a2", "asp=as2; Path=/"),
			mkHTTP("dv-1", "POST", "https://"+host+"/api/login", "", `{"userId":"svc","password":"x","deviceId":"d1"}`, "sid=dv1; Path=/"),
			mkHTTP("dv-2", "POST", "https://"+host+"/api/login", "", `{"userId":"svc","password":"x","deviceId":"d2"}`, "sid=dv2; Path=/"),
			// Distinct users that MUST NEVER merge: id+remember, POS terminal+pin, MFA otp+trustDevice, SAML RelayState, Basic+remember, >2^53 tenantId
			mkHTTP("id-ann", "POST", "https://"+host+"/login", "", `{"id":"ann","password":"x","remember":true}`, "sid=idann; Path=/"),
			mkHTTP("id-bob", "POST", "https://"+host+"/login", "", `{"id":"bob","password":"x","remember":true}`, "sid=idbob; Path=/"),
			mkHTTP("pos-1", "POST", "https://"+host+"/pos/login", "", `{"terminal":"T1","pin":"1234"}`, "sid=pos1; Path=/"),
			mkHTTP("pos-2", "POST", "https://"+host+"/pos/login", "", `{"terminal":"T1","pin":"5678"}`, "sid=pos2; Path=/"),
			mkHTTP("mfa-1", "POST", "https://"+host+"/mfa/verify", "", `{"otp":"111111","trustDevice":true}`, "sid=mfa1; Path=/"),
			mkHTTP("mfa-2", "POST", "https://"+host+"/mfa/verify", "", `{"otp":"222222","trustDevice":true}`, "sid=mfa2; Path=/"),
			mkHTTP("saml-1", "POST", "https://"+host+"/saml/acs", "", "SAMLResponse=aaa&RelayState=%2Fhome", "sid=saml1; Path=/"),
			mkHTTP("saml-2", "POST", "https://"+host+"/saml/acs", "", "SAMLResponse=bbb&RelayState=%2Fhome", "sid=saml2; Path=/"),
			mkHTTPAuth("bas-ann", "https://"+host+"/login", "Basic YW5uOnB3", `{"remember":true}`, "sid=bann; Path=/"),
			mkHTTPAuth("bas-bob", "https://"+host+"/login", "Basic Ym9iOnB3", `{"remember":true}`, "sid=bbob; Path=/"),
			mkHTTP("big-1", "POST", "https://"+host+"/api/login", "", `{"tenantId":9007199254740993,"username":"admin","password":"x"}`, "sid=big1; Path=/"),
			mkHTTP("big-2", "POST", "https://"+host+"/api/login", "", `{"tenantId":9007199254740994,"username":"admin","password":"x"}`, "sid=big2; Path=/"),
			// WordPress log, Ory Kratos identifier, ServiceNow user_name MUST link same user; nested terminal.id+pin MUST NOT link
			mkHTTP("wp-1", "POST", "https://"+host+"/wp-login.php", "", "log=svc&pwd=x&wp-submit=Log+In&testcookie=1", "wp=wp1; Path=/"),
			mkHTTP("wp-2", "POST", "https://"+host+"/wp-login.php", "", "log=svc&pwd=x&wp-submit=Log+In&testcookie=1", "wp=wp2; Path=/"),
			mkHTTP("wp-other", "POST", "https://"+host+"/wp-login.php", "", "log=bob&pwd=x&wp-submit=Log+In&testcookie=1", "wp=wpbob; Path=/"),
			mkHTTP("kr-1", "POST", "https://"+host+"/self-service/login", "", `{"identifier":"svc@co","password":"x","csrf_token":"c1"}`, "kr=kr1; Path=/"),
			mkHTTP("kr-2", "POST", "https://"+host+"/self-service/login", "", `{"identifier":"svc@co","password":"x","csrf_token":"c2"}`, "kr=kr2; Path=/"),
			mkHTTP("tid-1", "POST", "https://"+host+"/pos/login", "", `{"terminal":{"id":"T1"},"pin":"1234"}`, "sid=tid1; Path=/"),
			mkHTTP("tid-2", "POST", "https://"+host+"/pos/login", "", `{"terminal":{"id":"T1"},"pin":"5678"}`, "sid=tid2; Path=/"),
			// B3: Two cashiers with different PINs under Basic till app or shared store account MUST NOT merge; OTP+Basic MUST NOT merge
			mkHTTPAuth("pinb-1", "https://"+host+"/pos/login", "Basic dGlsbDpwdw==", `{"terminal":"T1","pin":"1234"}`, "sid=pinb1; Path=/"),
			mkHTTPAuth("pinb-2", "https://"+host+"/pos/login", "Basic dGlsbDpwdw==", `{"terminal":"T1","pin":"5678"}`, "sid=pinb2; Path=/"),
			mkHTTP("pina-1", "POST", "https://"+host+"/pos/login", "", `{"account":"store-12","pin":"1234"}`, "sid=pina1; Path=/"),
			mkHTTP("pina-2", "POST", "https://"+host+"/pos/login", "", `{"account":"store-12","pin":"5678"}`, "sid=pina2; Path=/"),
			mkHTTPAuth("otpb-1", "https://"+host+"/mfa/verify", "Basic dGlsbDpwdw==", `{"otp":"111111","trustDevice":true}`, "sid=otpb1; Path=/"),
			mkHTTPAuth("otpb-2", "https://"+host+"/mfa/verify", "Basic dGlsbDpwdw==", `{"otp":"222222","trustDevice":true}`, "sid=otpb2; Path=/"),
			// One-time MFA codes (totp/mfaCode) with Basic, service JWT, or shared store account MUST NOT merge
			mkHTTPAuth("totpb-1", "https://"+host+"/mfa/verify", "Basic dGlsbDpwdw==", `{"totp":"111111","trustDevice":true}`, "sid=totpb1; Path=/"),
			mkHTTPAuth("totpb-2", "https://"+host+"/mfa/verify", "Basic dGlsbDpwdw==", `{"totp":"222222","trustDevice":true}`, "sid=totpb2; Path=/"),
			mkHTTPAuth("mfaj-1", "https://"+host+"/mfa/verify", "Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJzdmMtYXBwIn0.sig", `{"mfaCode":"111111"}`, "sid=mfaj1; Path=/"),
			mkHTTPAuth("mfaj-2", "https://"+host+"/mfa/verify", "Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJzdmMtYXBwIn0.sig", `{"mfaCode":"222222"}`, "sid=mfaj2; Path=/"),
			mkHTTP("totpa-1", "POST", "https://"+host+"/mfa/verify", "", `{"account":"store-12","totp":"111111"}`, "sid=totpa1; Path=/"),
			mkHTTP("totpa-2", "POST", "https://"+host+"/mfa/verify", "", `{"account":"store-12","totp":"222222"}`, "sid=totpa2; Path=/"),
			// Shared client_id / nested account.id / tenant.id with OTP/TOTP/SAML MUST NOT merge;
			// inline GraphQL login with variables.tenant.id keeps distinct query hashes;
			// POST /2fa/verify with Cookie + totp MUST NOT link as cookie renewal
			mkHTTP("cidotp-1", "POST", "https://"+host+"/mfa/verify", "", `{"client_id":"web-app","otp":"111111"}`, "sid=cidotp1; Path=/"),
			mkHTTP("cidotp-2", "POST", "https://"+host+"/mfa/verify", "", `{"client_id":"web-app","otp":"222222"}`, "sid=cidotp2; Path=/"),
			mkHTTP("accid-1", "POST", "https://"+host+"/mfa/verify", "", `{"account":{"id":"store-12"},"totp":"111111"}`, "sid=accid1; Path=/"),
			mkHTTP("accid-2", "POST", "https://"+host+"/mfa/verify", "", `{"account":{"id":"store-12"},"totp":"222222"}`, "sid=accid2; Path=/"),
			mkHTTP("tenid-1", "POST", "https://"+host+"/mfa/verify", "", `{"tenant":{"id":"acme"},"otp":"111111"}`, "sid=tenid1; Path=/"),
			mkHTTP("tenid-2", "POST", "https://"+host+"/mfa/verify", "", `{"tenant":{"id":"acme"},"otp":"222222"}`, "sid=tenid2; Path=/"),
			mkHTTP("gqlt-1", "POST", "https://"+host+"/graphql", "", `{"query":"mutation { login(user: \"alice\", pass: \"p1\") { ok } }","variables":{"tenant":{"id":"acme"}}}`, "sid=gqlt1; Path=/"),
			mkHTTP("gqlt-2", "POST", "https://"+host+"/graphql", "", `{"query":"mutation { login(user: \"bob\", pass: \"p2\") { ok } }","variables":{"tenant":{"id":"acme"}}}`, "sid=gqlt2; Path=/"),
			mkHTTP("2fa-totp", "POST", "https://"+host+"/2fa/verify", "sid=totpalice", `{"totp":"222222"}`, "sid=totpbob; Path=/"),
			// Static secret logins (clientId+clientSecret, apiKey, inline GraphQL, XML Login.asmx), nested data.id,
			// password+rotating passcode, empty otp+Basic, JSON-RPC params.id, form terminal[id]+pin
			mkHTTP("cid-1", "POST", "https://"+host+"/api/login", "", `{"clientId":"svc","clientSecret":"x"}`, "sid=cid1; Path=/"),
			mkHTTP("cid-2", "POST", "https://"+host+"/api/login", "", `{"clientId":"svc","clientSecret":"x"}`, "sid=cid2; Path=/"),
			mkHTTP("cid-b", "POST", "https://"+host+"/api/login", "", `{"clientId":"other","clientSecret":"y"}`, "sid=cidb; Path=/"),
			mkHTTP("ak-1", "POST", "https://"+host+"/authenticate", "", `{"apiKey":"svc-key-1"}`, "sid=ak1; Path=/"),
			mkHTTP("ak-2", "POST", "https://"+host+"/authenticate", "", `{"apiKey":"svc-key-1"}`, "sid=ak2; Path=/"),
			mkHTTP("ak-b", "POST", "https://"+host+"/authenticate", "", `{"apiKey":"other-key-2"}`, "sid=akb; Path=/"),
			mkHTTP("gql-1", "POST", "https://"+host+"/graphql", "", `{"query":"mutation { loginWithCookies(input: {login: \"svc\", password: \"pw\"}) { status } }"}`, "sid=gql1; Path=/"),
			mkHTTP("gql-2", "POST", "https://"+host+"/graphql", "", `{"query":"mutation { loginWithCookies(input: {login: \"svc\", password: \"pw\"}) { status } }"}`, "sid=gql2; Path=/"),
			mkHTTP("gql-b", "POST", "https://"+host+"/graphql", "", `{"query":"mutation { loginWithCookies(input: {login: \"bob\", password: \"pw2\"}) { status } }"}`, "sid=gqlb; Path=/"),
			mkHTTP("xml-1", "POST", "https://"+host+"/Login.asmx", "", `<Login><Username>svc</Username><Password>pw</Password></Login>`, "sid=xml1; Path=/"),
			mkHTTP("xml-2", "POST", "https://"+host+"/Login.asmx", "", `<Login><Username>svc</Username><Password>pw</Password></Login>`, "sid=xml2; Path=/"),
			mkHTTP("xml-b", "POST", "https://"+host+"/Login.asmx", "", `<Login><Username>bob</Username><Password>pw2</Password></Login>`, "sid=xmlb; Path=/"),
			mkHTTP("did-1", "POST", "https://"+host+"/login", "", `{"data":{"id":"svc","password":"pw"}}`, "sid=did1; Path=/"),
			mkHTTP("did-2", "POST", "https://"+host+"/login", "", `{"data":{"id":"svc","password":"pw"}}`, "sid=did2; Path=/"),
			mkHTTP("pwdpc-1", "POST", "https://"+host+"/login", "", `{"username":"svc","password":"pw","passcode":"111111"}`, "sid=pwdpc1; Path=/"),
			mkHTTP("pwdpc-2", "POST", "https://"+host+"/login", "", `{"username":"svc","password":"pw","passcode":"222222"}`, "sid=pwdpc2; Path=/"),
			mkHTTPAuth("eotp-1", "https://"+host+"/login", "Basic c3ZjOnB3", `{"otp":""}`, "sid=eotp1; Path=/"),
			mkHTTPAuth("eotp-2", "https://"+host+"/login", "Basic c3ZjOnB3", `{"otp":""}`, "sid=eotp2; Path=/"),
			mkHTTP("jrpc-1", "POST", "https://"+host+"/login", "", `{"jsonrpc":"2.0","id":1,"method":"auth.login","params":{"id":"svc","password":"pw"}}`, "sid=jrpc1; Path=/"),
			mkHTTP("jrpc-2", "POST", "https://"+host+"/login", "", `{"jsonrpc":"2.0","id":2,"method":"auth.login","params":{"id":"svc","password":"pw"}}`, "sid=jrpc2; Path=/"),
			mkHTTP("ftid-1", "POST", "https://"+host+"/pos/login", "", "terminal[id]=T1&pin=1234", "sid=ftid1; Path=/"),
			mkHTTP("ftid-2", "POST", "https://"+host+"/pos/login", "", "terminal[id]=T1&pin=5678", "sid=ftid2; Path=/"),
			// MSAL grant_type=client_credentials on /oauth2/v2.0/token rolls fpc cookie cleanly as a renewal (not a login switch)
			mkHTTP("msal-1", "POST", "https://"+host+"/t1/oauth2/v2.0/token", "fpc=fpc1", "grant_type=client_credentials&client_id=svc&client_secret=x&scope=graph", "fpc=fpc2; Path=/"),
		}
		mmCL := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmCL.Close()
		setRecordedAllSlice(mmCL, csrfAndLeakMocks)
		mmCL.SetFilteredMocks(csrfAndLeakMocks)
		idxCL := integrations.LoginWallIndexFor(mmCL, models.HTTP)
		if !idxCL.SameCookieLogin(host, "JSESSIONID=sp1", "JSESSIONID=sp2") {
			t.Error("Spring _csrf same-user login MUST link")
		}
		if !idxCL.SameCookieLogin(host, "PHPSESSID=sy1", "PHPSESSID=sy2") {
			t.Error("Symfony _csrf_token same-user login MUST link")
		}
		if !idxCL.SameCookieLogin(host, "asp=as1", "asp=as2") {
			t.Error("ASP.NET __RequestVerificationToken same-user login MUST link")
		}
		if !idxCL.SameCookieLogin(host, "sid=dv1", "sid=dv2") {
			t.Error("JSON deviceId same-user login MUST link")
		}
		if !idxCL.SameCookieLogin(host, "wp=wp1", "wp=wp2") {
			t.Error("WordPress log same-user login MUST link")
		}
		if idxCL.SameCookieLogin(host, "wp=wp1", "wp=wpbob") {
			t.Error("WordPress distinct users MUST NOT link")
		}
		if !idxCL.SameCookieLogin(host, "kr=kr1", "kr=kr2") {
			t.Error("Ory Kratos identifier same-user login MUST link")
		}
		for _, pair := range [][3]string{
			{"client_id_same", "sid=cid1", "sid=cid2"},
			{"api_key_same", "sid=ak1", "sid=ak2"},
			{"graphql_inline_same", "sid=gql1", "sid=gql2"},
			{"xml_login_same", "sid=xml1", "sid=xml2"},
			{"nested_data_id_same", "sid=did1", "sid=did2"},
			{"password_plus_passcode_same", "sid=pwdpc1", "sid=pwdpc2"},
			{"empty_otp_basic_same", "sid=eotp1", "sid=eotp2"},
			{"jsonrpc_params_id_same", "sid=jrpc1", "sid=jrpc2"},
			{"msal_client_credentials_fpc", "fpc=fpc1", "fpc=fpc2"},
		} {
			if !idxCL.SameCookieLogin(host, pair[1], pair[2]) {
				t.Errorf("%s: same service/user login MUST link (%s vs %s)", pair[0], pair[1], pair[2])
			}
		}
		for _, pair := range [][3]string{
			{"id_ann_bob", "sid=idann", "sid=idbob"},
			{"pos_terminal_pin", "sid=pos1", "sid=pos2"},
			{"pos_nested_terminal_id_pin", "sid=tid1", "sid=tid2"},
			{"pos_form_terminal_id_pin", "sid=ftid1", "sid=ftid2"},
			{"pos_basic_two_pins", "sid=pinb1", "sid=pinb2"},
			{"pos_account_two_pins", "sid=pina1", "sid=pina2"},
			{"mfa_basic_otp", "sid=otpb1", "sid=otpb2"},
			{"mfa_basic_totp", "sid=totpb1", "sid=totpb2"},
			{"mfa_jwt_mfacode", "sid=mfaj1", "sid=mfaj2"},
			{"mfa_account_totp", "sid=totpa1", "sid=totpa2"},
			{"mfa_client_id_otp", "sid=cidotp1", "sid=cidotp2"},
			{"mfa_nested_account_id_totp", "sid=accid1", "sid=accid2"},
			{"mfa_nested_tenant_id_otp", "sid=tenid1", "sid=tenid2"},
			{"graphql_inline_variables_tenant_id_diff", "sid=gqlt1", "sid=gqlt2"},
			{"2fa_verify_totp_cookie_switch", "sid=totpalice", "sid=totpbob"},
			{"mfa_otp_trust", "sid=mfa1", "sid=mfa2"},
			{"client_id_diff", "sid=cid1", "sid=cidb"},
			{"api_key_diff", "sid=ak1", "sid=akb"},
			{"graphql_inline_diff", "sid=gql1", "sid=gqlb"},
			{"xml_login_diff", "sid=xml1", "sid=xmlb"},
			{"saml_relaystate", "sid=saml1", "sid=saml2"},
			{"basic_remember", "sid=bann", "sid=bbob"},
			{"big_tenant_64bit", "sid=big1", "sid=big2"},
		} {
			if idxCL.SameCookieLogin(host, pair[1], pair[2]) {
				t.Errorf("%s: distinct users MUST NOT link (%s vs %s)", pair[0], pair[1], pair[2])
			}
		}
	})
}
