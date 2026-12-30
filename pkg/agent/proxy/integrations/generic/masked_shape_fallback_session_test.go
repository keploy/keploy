package generic_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestGeneric_MaskedFallback_FirstExchangeSessionMockInOpenTest reproduces the
// persistent-connection first-exchange masked-answer fallback case:
// when test-1 opens a persistent Generic TCP connection that outlives test-1,
// generic/lifetime.go stamps exchange n=0 with MetadataLifetimeSession so
// replay stages it in unfiltered/session instead of test-1's per-test owned
// slice. After test-1 consumes its masked HTTP dependency answer (leaving
// GetPerTestMocksInWindow empty), tryGenericMaskedOwnFallback must still find
// and serve test-1's own session-lifetime write exactly once, preserve
// recorded order when test-1 also owns a n=1 per-test write, and strictly
// refuse startup/gap/other-test session writes.
func TestGeneric_MaskedFallback_FirstExchangeSessionMockInOpenTest(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

	mkMaskedHTTP := func(name string, at time.Time, fakePhone string) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			TestModeInfo: models.TestModeInfo{
				IsFiltered: true,
				Lifetime:   models.LifetimePerTest,
			},
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(2 * time.Millisecond),
				Metadata: map[string]string{
					"type":                      "HTTP_CLIENT",
					models.PIIMetadataKey:       "v1:test",
					models.PIIFieldsMetadataKey: "phone: response.body.phone",
				},
				HTTPReq: &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    "http://127.0.0.1:8097/customers/1",
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Body:       `{"id":1,"phone":"` + fakePhone + `"}`,
				},
			},
		}
	}
	mkGenWrite := func(name, req, resp string, at time.Time, session bool) *models.Mock {
		lt := models.LifetimePerTest
		stated := models.MetadataLifetimePerTest
		filtered := true
		if session {
			lt = models.LifetimeSession
			stated = models.MetadataLifetimeSession
			filtered = false
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			TestModeInfo: models.TestModeInfo{
				IsFiltered: filtered,
				Lifetime:   lt,
			},
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(2 * time.Millisecond),
				Metadata: map[string]string{
					"type":                     "config",
					models.MetadataLifetimeKey: stated,
					"connID":                   "conn-persist-1",
				},
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: "utf-8", Data: req}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: "utf-8", Data: resp}},
				}},
			},
		}
	}

	t.Run("first_exchange_session_write_served_once_never_startup_or_cross_test", func(t *testing.T) {
		startupWrite := mkGenWrite("startup-write-0", "WRITE sms {\"last4\":\"0000\"}\n", "SENT 4999\n", recTS.Add(1*time.Second), true)
		httpT1 := mkMaskedHTTP("http-t1-phone", recTS.Add(11*time.Second), "+919845013331")
		t1WriteN0 := mkGenWrite("gen-t1-write-n0", "WRITE sms {\"last4\":\"3428\"}\n", "SENT 5001\n", recTS.Add(12*time.Second), true)
		httpT2 := mkMaskedHTTP("http-t2-phone", recTS.Add(21*time.Second), "+919845010202")

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(15 * time.Second)},
			{TestCase: "test-2", Start: recTS.Add(20 * time.Second), End: recTS.Add(25 * time.Second)},
		})
		mm.SetMocksWithWindow(
			[]*models.Mock{httpT1, httpT2},
			[]*models.Mock{startupWrite, t1WriteN0},
			models.BaseTime,
			recTS.Add(time.Hour),
		)
		mm.ServeExactPool("set-masked-fallback", []string{startupWrite.Name, t1WriteN0.Name})

		// Open test-1 (only owns httpT1; t1WriteN0 is in unfiltered/session).
		mm.ServeExactTest("test-1", []*models.Mock{httpT1})
		if !mm.DeleteFilteredMock(*httpT1) {
			t.Fatal("consume httpT1 failed")
		}

		// Live replay cuts last 4 digits of fake phone -> "3331" != recorded "3428".
		liveT1 := [][]byte{[]byte("WRITE sms {\"last4\":\"3331\"}\n")}
		ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, liveT1, mm)
		if err1 != nil || !ok1 || strings.TrimSpace(decodeGenericRespData(t, resp1)) != "SENT 5001" {
			t.Fatalf("test-1 first exchange (n=0 session write): want SENT 5001, got ok=%v resp=%q err=%v",
				ok1, decodeGenericRespData(t, resp1), err1)
		}

		// Extra write in test-1 MUST refuse (never re-serve t1WriteN0 or startupWrite).
		if ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, liveT1, mm); err2 != nil || ok2 {
			t.Fatalf("test-1 extra write must refuse, got ok=%v resp=%q err=%v",
				ok2, decodeGenericRespData(t, resp2), err2)
		}

		// Open test-2 with no Generic write of its own: MUST NOT borrow test-1's
		// session write or startupWrite.
		mm.ServeExactPool("set-masked-fallback", []string{startupWrite.Name, t1WriteN0.Name})
		mm.ServeExactTest("test-2", []*models.Mock{httpT2})
		if !mm.DeleteFilteredMock(*httpT2) {
			t.Fatal("consume httpT2 failed")
		}
		liveT2 := [][]byte{[]byte("WRITE sms {\"last4\":\"0202\"}\n")}
		if ok3, resp3, err3 := generic.FuzzyMatchForTest(ctx, logger, liveT2, mm); err3 != nil || ok3 {
			t.Fatalf("test-2 with no own write must refuse, got ok=%v resp=%q err=%v",
				ok3, decodeGenericRespData(t, resp3), err3)
		}
	})

	t.Run("recorded_order_preserved_when_test1_has_session_n0_and_pertest_n1", func(t *testing.T) {
		httpT1 := mkMaskedHTTP("http-t1-twice", recTS.Add(11*time.Second), "+919845017777")
		t1WriteN0 := mkGenWrite("gen-t1-n0", "WRITE sms {\"last4\":\"4539\"}\n", "SENT 5001\n", recTS.Add(12*time.Second), true)
		t1WriteN1 := mkGenWrite("gen-t1-n1", "WRITE sms {\"last4\":\"4539\"}\n", "SENT 5002\n", recTS.Add(13*time.Second), false)

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: recTS.Add(10 * time.Second), End: recTS.Add(15 * time.Second)},
		})
		mm.SetMocksWithWindow(
			[]*models.Mock{httpT1, t1WriteN1},
			[]*models.Mock{t1WriteN0},
			models.BaseTime,
			recTS.Add(time.Hour),
		)
		mm.ServeExactPool("set-masked-fallback-order", []string{t1WriteN0.Name})
		mm.ServeExactTest("test-1", []*models.Mock{httpT1, t1WriteN1})
		if !mm.DeleteFilteredMock(*httpT1) {
			t.Fatal("consume httpT1 failed")
		}

		live := [][]byte{[]byte("WRITE sms {\"last4\":\"7777\"}\n")}
		ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, live, mm)
		if err1 != nil || !ok1 || strings.TrimSpace(decodeGenericRespData(t, resp1)) != "SENT 5001" {
			t.Fatalf("call 1: want SENT 5001 (n=0 first), got ok=%v resp=%q err=%v",
				ok1, decodeGenericRespData(t, resp1), err1)
		}
		ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, live, mm)
		if err2 != nil || !ok2 || strings.TrimSpace(decodeGenericRespData(t, resp2)) != "SENT 5002" {
			t.Fatalf("call 2: want SENT 5002 (n=1 second), got ok=%v resp=%q err=%v",
				ok2, decodeGenericRespData(t, resp2), err2)
		}
		if ok3, resp3, err3 := generic.FuzzyMatchForTest(ctx, logger, live, mm); err3 != nil || ok3 {
			t.Fatalf("call 3 (one write too many) must refuse, got ok=%v resp=%q err=%v",
				ok3, decodeGenericRespData(t, resp3), err3)
		}
	})
}
