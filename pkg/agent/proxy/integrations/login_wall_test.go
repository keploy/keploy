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
}
