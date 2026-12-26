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
}
