package generic_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func seedGenericPauseSchedule(mm *proxy.MockManager, baseTS time.Time, testStarts []time.Duration, testDur time.Duration) {
	wins := make([]models.TestWindow, len(testStarts))
	for i, d := range testStarts {
		wins[i] = models.TestWindow{
			TestCase: fmt.Sprintf("test-%d", i+1),
			Start:    baseTS.Add(d),
			End:      baseTS.Add(d + testDur),
		}
	}
	mm.SeedRecordedWindows(wins)
}

func mkGenericPauseTextMock(name, req, resp string, at time.Time, noise []string) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Name:    name,
		Noise:   noise,
		Spec: models.MockSpec{
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
			Metadata:         map[string]string{"type": "config", "connID": "pause-conn"},
			GenericRequests: []models.Payload{{
				Origin:  models.FromClient,
				Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString([]byte(req))}},
			}},
			GenericResponses: []models.Payload{{
				Origin:  models.FromServer,
				Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString([]byte(resp))}},
			}},
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimeSession,
		},
	}
}

func mkTDSInsertPauseGUID(guid [16]byte) []byte {
	body := mkCand2RPCProcHeader(10) // sp_executesql
	body = append(body, mkCand2RPCNVarCharParam("INSERT INTO dbo.outbox_events (event_id, tenant_scope, payload_kind) VALUES (@p1, N'prod-us-east', N'heartbeat-row')")...)
	body = append(body, mkCand2RPCNVarCharParam("@p1 uniqueidentifier")...)
	body = append(body, mkTDSGUIDParam("@p1", guid)...)
	return mkCand2TDSMultiPacket(0x03, body, 4096)
}

func decodeGenericRespData(t *testing.T, resp []models.Payload) string {
	t.Helper()
	if len(resp) == 0 || len(resp[0].Message) == 0 {
		return ""
	}
	m := resp[0].Message[0]
	if m.Type == "binary" || m.Type == "base64" {
		b, err := base64.StdEncoding.DecodeString(m.Data)
		if err == nil {
			return string(b)
		}
	}
	return m.Data
}

func TestGeneric_SharedOutsidePauseGuard_AllFourRowsTDSAndConcurrent(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	baseTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := baseTS.Add(24 * time.Hour)

	t.Run("new_uuid_write_present_pause_recorded_order_no_reuse_and_earlier_tickoff", func(t *testing.T) {
		// Pause 0 (<+10s): p0-1, p0-2
		// Test 1 (+10s..+20s)
		// Pause 1 (+20s..+30s): p1-1, p1-2
		// Test 2 (+30s..+40s)
		// Pause 2 (>+40s): p2-1
		p0a := mkGenericPauseTextMock("p0-1", `POST {"id":"aaaaaaaa-1111-4111-8111-000000000001","op":"enqueue"}`, `{"job":"p0-1"}`, baseTS.Add(2*time.Second), nil)
		p0b := mkGenericPauseTextMock("p0-2", `POST {"id":"99999999-2222-4222-8222-000000000002","op":"enqueue"}`, `{"job":"p0-2"}`, baseTS.Add(4*time.Second), nil)
		p1a := mkGenericPauseTextMock("p1-1", `POST {"id":"bbbbbbbb-3333-4333-8333-000000000003","op":"enqueue"}`, `{"job":"p1-1"}`, baseTS.Add(22*time.Second), nil)
		p1b := mkGenericPauseTextMock("p1-2", `POST {"id":"cccccccc-4444-4444-8444-000000000004","op":"enqueue"}`, `{"job":"p1-2"}`, baseTS.Add(24*time.Second), nil)
		p2a := mkGenericPauseTextMock("p2-1", `POST {"id":"dddddddd-5555-4555-8555-000000000005","op":"enqueue"}`, `{"job":"p2-1"}`, baseTS.Add(42*time.Second), nil)
		pool := []*models.Mock{p0a, p0b, p1a, p1b, p2a}
		poolNames := []string{p0a.Name, p0b.Name, p1a.Name, p1b.Name, p2a.Name}

		t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), baseTS.Add(15*time.Second), models.LifetimePerTest)
		t2Own := mkFinalReviewBinMock("t2-own", []byte("GET /t2"), []byte("t2"), baseTS.Add(35*time.Second), models.LifetimePerTest)

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, baseTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, pool, models.BaseTime, baseTS.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		// Pause 0: recorded order p0-1 then p0-2, then 3rd call REFUSED (no reuse, no Pause 1 steal).
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`POST {"id":"99999999-2222-4222-8222-000000009999","op":"enqueue"}`)}, mm)
		if err != nil || !ok || decodeGenericRespData(t, resp) != `{"job":"p0-1"}` {
			t.Fatalf("pause 0 call 1: want p0-1, got ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
		}
		ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`POST {"id":"aaaaaaaa-1111-4111-8111-000000008888","op":"enqueue"}`)}, mm)
		if err != nil || !ok || decodeGenericRespData(t, resp) != `{"job":"p0-2"}` {
			t.Fatalf("pause 0 call 2: want p0-2, got ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`POST {"id":"eeeeeeee-9999-4999-8999-000000007777","op":"enqueue"}`)}, mm); err == nil && ok {
			t.Fatalf("pause 0 call 3 MUST be refused, got %q", decodeGenericRespData(t, resp))
		}

		// Pause 1: serve p1-1, leave p1-2 unused.
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", poolNames)
		ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`POST {"id":"ffffffff-1111-4111-8111-111111111111","op":"enqueue"}`)}, mm)
		if err != nil || !ok || decodeGenericRespData(t, resp) != `{"job":"p1-1"}` {
			t.Fatalf("pause 1 call 1: want p1-1, got ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
		}

		// Pause 2: unused earlier p1-2 -> call 1 refused & ticked off; equal call for p1-2 still serves; call 2 gets p2-1!
		mm.ServeExactTest("test-2", []*models.Mock{t2Own})
		mm.ServeExactPool("after-test-2", poolNames)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`POST {"id":"11111111-2222-4222-8222-222222222222","op":"enqueue"}`)}, mm); err == nil && ok {
			t.Fatalf("pause 2 call 1 with unused earlier p1-2 MUST refuse, got %q", decodeGenericRespData(t, resp))
		}
		if !integrations.IsTickedOffForChangedOutsideCalls(mm, nil, "p1-2") {
			t.Fatalf("expected p1-2 ticked off after refusal")
		}
		ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`POST {"id":"cccccccc-4444-4444-8444-000000000004","op":"enqueue"}`)}, mm)
		if err != nil || !ok || decodeGenericRespData(t, resp) != `{"job":"p1-2"}` {
			t.Fatalf("equal call for ticked-off p1-2 MUST still serve, got ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
		}
		ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`POST {"id":"22222222-3333-4333-8333-333333333333","op":"enqueue"}`)}, mm)
		if err != nil || !ok || decodeGenericRespData(t, resp) != `{"job":"p2-1"}` {
			t.Fatalf("pause 2 call 2 after earlier ticked off: want p2-1, got ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
		}
	})

	t.Run("time_only_data_obeys_pause_while_heartbeat_timestamp_response_serves_n_plus_1", func(t *testing.T) {
		m1 := mkGenericPauseTextMock("ts-p1", `PUT {"at":"`+baseTS.Add(22*time.Second).Format(time.RFC3339)+`","op":"stamp"}`, `{"row":"row-101"}`, baseTS.Add(22*time.Second), nil)
		m2 := mkGenericPauseTextMock("ts-p2", `PUT {"at":"`+baseTS.Add(42*time.Second).Format(time.RFC3339)+`","op":"stamp"}`, `{"row":"row-102"}`, baseTS.Add(42*time.Second), nil)
		hb1 := mkGenericPauseTextMock("hb-p1", `PUT {"service":"billing-worker","region":"us-east-1","at":"`+baseTS.Add(23*time.Second).Format(time.RFC3339)+`","op":"hb"}`, `{"ok":true,"server_time":"`+baseTS.Add(23*time.Second).Format(time.RFC3339)+`"}`, baseTS.Add(23*time.Second), nil)
		hb2 := mkGenericPauseTextMock("hb-p2", `PUT {"service":"billing-worker","region":"us-east-1","at":"`+baseTS.Add(43*time.Second).Format(time.RFC3339)+`","op":"hb"}`, `{"ok":true,"server_time":"`+baseTS.Add(43*time.Second).Format(time.RFC3339)+`"}`, baseTS.Add(43*time.Second), nil)
		pool := []*models.Mock{m1, m2, hb1, hb2}
		poolNames := []string{m1.Name, m2.Name, hb1.Name, hb2.Name}
		t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), baseTS.Add(15*time.Second), models.LifetimePerTest)
		t2Own := mkFinalReviewBinMock("t2-own", []byte("GET /t2"), []byte("t2"), baseTS.Add(35*time.Second), models.LifetimePerTest)

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, baseTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, pool, models.BaseTime, baseTS.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", poolNames)

		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`PUT {"at":"` + liveNow.Format(time.RFC3339) + `","op":"stamp"}`)}, mm)
		if err != nil || !ok || decodeGenericRespData(t, resp) != `{"row":"row-101"}` {
			t.Fatalf("pause 1 time-only data call 1: want row-101, got ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`PUT {"at":"` + liveNow.Add(time.Second).Format(time.RFC3339) + `","op":"stamp"}`)}, mm); err == nil && ok {
			t.Fatalf("pause 1 extra time-only data call MUST refuse (no Pause 2 steal), got %q", decodeGenericRespData(t, resp))
		}
		for i := 0; i < 3; i++ {
			ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`PUT {"service":"billing-worker","region":"us-east-1","at":"` + liveNow.Add(time.Duration(i)*time.Second).Format(time.RFC3339) + `","op":"hb"}`)}, mm)
			if err != nil || !ok {
				t.Fatalf("heartbeat call %d with server_time response MUST serve, got ok=%v err=%v", i+1, ok, err)
			}
		}
	})

	t.Run("marked_field_and_list_order_with_data_obey_present_pause_and_refuse_extra", func(t *testing.T) {
		mk1 := mkGenericPauseTextMock("mk-p1", `POST {"svc":"api","nonce":"rec-nonce-1"}`, `{"lease":"lease-1"}`, baseTS.Add(22*time.Second), []string{"rec-nonce-1"})
		mk2 := mkGenericPauseTextMock("mk-p2", `POST {"svc":"api","nonce":"rec-nonce-2"}`, `{"lease":"lease-2"}`, baseTS.Add(42*time.Second), []string{"rec-nonce-2"})
		ord1 := mkGenericPauseTextMock("ord-p1", `POST {"tags":["alpha","beta"],"op":"batch"}`, `{"batch":"b-1"}`, baseTS.Add(23*time.Second), nil)
		ord2 := mkGenericPauseTextMock("ord-p2", `POST {"tags":["alpha","beta"],"op":"batch"}`, `{"batch":"b-2"}`, baseTS.Add(43*time.Second), nil)
		pool := []*models.Mock{mk1, mk2, ord1, ord2}
		poolNames := []string{mk1.Name, mk2.Name, ord1.Name, ord2.Name}
		t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), baseTS.Add(15*time.Second), models.LifetimePerTest)
		t2Own := mkFinalReviewBinMock("t2-own", []byte("GET /t2"), []byte("t2"), baseTS.Add(35*time.Second), models.LifetimePerTest)

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, baseTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, pool, models.BaseTime, baseTS.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", poolNames)

		// Marked field: Pause 1 gets lease-1, extra call MUST refuse (never steal Pause 2's lease-2).
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`POST {"svc":"api","nonce":"live-nonce-1"}`)}, mm)
		if err != nil || !ok || decodeGenericRespData(t, resp) != `{"lease":"lease-1"}` {
			t.Fatalf("pause 1 marked call 1: want lease-1, got ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`POST {"svc":"api","nonce":"live-nonce-2"}`)}, mm); err == nil && ok {
			t.Fatalf("pause 1 extra marked call MUST refuse, got %q", decodeGenericRespData(t, resp))
		}

		// List order only: Pause 1 gets b-1, extra call MUST refuse (never steal Pause 2's b-2).
		ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`POST {"tags":["beta","alpha"],"op":"batch"}`)}, mm)
		if err != nil || !ok || decodeGenericRespData(t, resp) != `{"batch":"b-1"}` {
			t.Fatalf("pause 1 list-order call 1: want b-1, got ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`POST {"tags":["beta","alpha"],"op":"batch"}`)}, mm); err == nil && ok {
			t.Fatalf("pause 1 extra list-order call MUST refuse, got %q", decodeGenericRespData(t, resp))
		}
	})

	t.Run("sql_server_tds_insert_new_guid_obeys_pause_and_refuses_extra", func(t *testing.T) {
		g1 := [16]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x47, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0x01}
		g2 := [16]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x47, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0x02}
		gLive1 := [16]byte{0xaa, 0xbb, 0xcc, 0xdd, 0x11, 0x22, 0x33, 0x48, 0x99, 0x88, 0x77, 0x66, 0x55, 0x44, 0x33, 0x11}
		gLive2 := [16]byte{0xaa, 0xbb, 0xcc, 0xdd, 0x11, 0x22, 0x33, 0x48, 0x99, 0x88, 0x77, 0x66, 0x55, 0x44, 0x33, 0x22}

		m1 := mkFinalReviewBinMock("tds-ins-p1", mkTDSInsertPauseGUID(g1), []byte("TDS-REC-101"), baseTS.Add(22*time.Second), models.LifetimeSession)
		m2 := mkFinalReviewBinMock("tds-ins-p2", mkTDSInsertPauseGUID(g2), []byte("TDS-REC-102"), baseTS.Add(42*time.Second), models.LifetimeSession)
		t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), baseTS.Add(15*time.Second), models.LifetimePerTest)
		t2Own := mkFinalReviewBinMock("t2-own", []byte("GET /t2"), []byte("t2"), baseTS.Add(35*time.Second), models.LifetimePerTest)

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, baseTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, []*models.Mock{m1, m2}, models.BaseTime, baseTS.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", []string{m1.Name, m2.Name})

		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSInsertPauseGUID(gLive1)}, mm)
		if err != nil || !ok || decodeGenericRespData(t, resp) != "TDS-REC-101" {
			t.Fatalf("pause 1 TDS INSERT call 1: want TDS-REC-101, got ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSInsertPauseGUID(gLive2)}, mm); err == nil && ok {
			t.Fatalf("pause 1 extra TDS INSERT MUST refuse (no Pause 2 steal), got %q", decodeGenericRespData(t, resp))
		}
	})

	t.Run("concurrent_equal_shaped_writes_never_double_serve_race_free", func(t *testing.T) {
		var pool []*models.Mock
		var poolNames []string
		for i := 0; i < 8; i++ {
			req := fmt.Sprintf(`POST {"id":"aaaaaaaa-1111-4111-8111-0000000000%02d","op":"conc"}`, i)
			resp := fmt.Sprintf(`{"ans":"conc-%02d"}`, i)
			m := mkGenericPauseTextMock(fmt.Sprintf("conc-%d", i), req, resp, baseTS.Add(time.Duration(i+1)*time.Second), nil)
			pool = append(pool, m)
			poolNames = append(poolNames, m.Name)
		}
		t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), baseTS.Add(30*time.Second), models.LifetimePerTest)

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, baseTS, []time.Duration{25 * time.Second}, 10*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, baseTS.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		var mu sync.Mutex
		served := make(map[string]int)
		var wg sync.WaitGroup
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				req := fmt.Sprintf(`POST {"id":"bbbbbbbb-2222-4222-8222-0000000000%02d","op":"conc"}`, id)
				if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(req)}, mm); err == nil && ok {
					ans := decodeGenericRespData(t, resp)
					mu.Lock()
					served[ans]++
					mu.Unlock()
				}
			}(i)
		}
		wg.Wait()
		for ans, cnt := range served {
			if cnt != 1 {
				t.Fatalf("concurrent outside write served %s %d times, want <= 1", ans, cnt)
			}
		}
		if len(served) != 8 {
			t.Fatalf("expected all 8 recordings served once each, got %d", len(served))
		}
	})

	t.Run("two_sets_same_mock_names_reset_cleanly", func(t *testing.T) {
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })

		runSet := func(setNum int) {
			m5 := mkGenericPauseTextMock("mock-5",
				fmt.Sprintf(`POST {"id":"aaaaaaaa-1111-4111-8111-0000000000%02d","op":"setreset"}`, setNum),
				fmt.Sprintf(`{"set":%d,"ans":"mock-5"}`, setNum), baseTS.Add(2*time.Second), nil)
			m6 := mkGenericPauseTextMock("mock-6",
				fmt.Sprintf(`POST {"id":"bbbbbbbb-2222-4222-8222-0000000000%02d","op":"setreset"}`, setNum),
				fmt.Sprintf(`{"set":%d,"ans":"mock-6"}`, setNum), baseTS.Add(4*time.Second), nil)
			t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), baseTS.Add(15*time.Second), models.LifetimePerTest)

			seedGenericPauseSchedule(mm, baseTS, []time.Duration{10 * time.Second}, 10*time.Second)
			mm.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{m5, m6}, models.BaseTime, baseTS.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, []string{m5.Name, m6.Name})

			want5 := fmt.Sprintf(`{"set":%d,"ans":"mock-5"}`, setNum)
			want6 := fmt.Sprintf(`{"set":%d,"ans":"mock-6"}`, setNum)
			ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(fmt.Sprintf(`POST {"id":"cccccccc-3333-4333-8333-0000000001%02d","op":"setreset"}`, setNum))}, mm)
			if err1 != nil || !ok1 || decodeGenericRespData(t, resp1) != want5 {
				t.Fatalf("set %d call 1: want %s, got ok=%v resp=%q err=%v", setNum, want5, ok1, decodeGenericRespData(t, resp1), err1)
			}
			ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(fmt.Sprintf(`POST {"id":"dddddddd-4444-4444-8444-0000000002%02d","op":"setreset"}`, setNum))}, mm)
			if err2 != nil || !ok2 || decodeGenericRespData(t, resp2) != want6 {
				t.Fatalf("set %d call 2: want %s, got ok=%v resp=%q err=%v", setNum, want6, ok2, decodeGenericRespData(t, resp2), err2)
			}
			if ok3, resp3, err3 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(fmt.Sprintf(`POST {"id":"eeeeeeee-5555-4555-8555-0000000003%02d","op":"setreset"}`, setNum))}, mm); err3 == nil && ok3 {
				t.Fatalf("set %d call 3 MUST be refused, got %q", setNum, decodeGenericRespData(t, resp3))
			}
		}

		runSet(1)
		runSet(2)
	})

	t.Run("tds_between_tests_quarter_label_q4_to_q1_over_130b_answered_while_u7_u11_refused", func(t *testing.T) {
		recAt := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
		liveAt := time.Date(2027, 1, 10, 10, 0, 0, 0, time.UTC)

		mkTDSBatch := func(sqlText string) []byte {
			var utf16 []byte
			for _, r := range sqlText {
				utf16 = append(utf16, byte(r), byte(r>>8))
			}
			return mkCand2TDSMultiPacket(0x01, utf16, 4096)
		}

		reqQ3 := mkTDSBatch("EXEC sp_executesql N'SELECT [reports].[id], [reports].[quarter], [reports].[summary_text] FROM [reports] WHERE [reports].[quarter] = @0 AND [reports].[tenant] = ''acme-prod-analytics-warehouse''', N'@0 nvarchar(4000)', @0 = N'Q3'")
		reqQ4 := mkTDSBatch("EXEC sp_executesql N'SELECT [reports].[id], [reports].[quarter], [reports].[summary_text] FROM [reports] WHERE [reports].[quarter] = @0 AND [reports].[tenant] = ''acme-prod-analytics-warehouse''', N'@0 nvarchar(4000)', @0 = N'Q4'")
		reqQ1 := mkTDSBatch("EXEC sp_executesql N'SELECT [reports].[id], [reports].[quarter], [reports].[summary_text] FROM [reports] WHERE [reports].[quarter] = @0 AND [reports].[tenant] = ''acme-prod-analytics-warehouse''', N'@0 nvarchar(4000)', @0 = N'Q1'")
		if len(reqQ4) <= 130 || len(reqQ1) <= 130 {
			t.Fatalf("expected >130B TDS requests, got %d/%d", len(reqQ4), len(reqQ1))
		}
		mQ3 := mkFinalReviewBinMock("tds-q3", reqQ3, []byte("QUARTER-ROW-Q3"), recAt.Add(21*time.Second), models.LifetimeSession)
		mQ4 := mkFinalReviewBinMock("tds-q4", reqQ4, []byte("QUARTER-ROW-Q4"), recAt.Add(22*time.Second), models.LifetimeSession)

		reqU7 := mkTDSBatch("EXEC sp_executesql N'SELECT [uaccounts].[id], [uaccounts].[name], [uaccounts].[profile_blob] FROM [uaccounts] WHERE [uaccounts].[id] = @0 AND [uaccounts].[tenant] = ''acme-prod-analytics-warehouse''', N'@0 nvarchar(4000)', @0 = N'U7'")
		reqU8 := mkTDSBatch("EXEC sp_executesql N'SELECT [uaccounts].[id], [uaccounts].[name], [uaccounts].[profile_blob] FROM [uaccounts] WHERE [uaccounts].[id] = @0 AND [uaccounts].[tenant] = ''acme-prod-analytics-warehouse''', N'@0 nvarchar(4000)', @0 = N'U8'")
		reqU11 := mkTDSBatch("EXEC sp_executesql N'SELECT [uaccounts].[id], [uaccounts].[name], [uaccounts].[profile_blob] FROM [uaccounts] WHERE [uaccounts].[id] = @0 AND [uaccounts].[tenant] = ''acme-prod-analytics-warehouse''', N'@0 nvarchar(4000)', @0 = N'U11'")
		mU7 := mkFinalReviewBinMock("tds-u7", reqU7, []byte("USER-ROW-U7"), recAt.Add(23*time.Second), models.LifetimeSession)
		mU8 := mkFinalReviewBinMock("tds-u8", reqU8, []byte("USER-ROW-U8"), recAt.Add(24*time.Second), models.LifetimeSession)

		t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), recAt.Add(15*time.Second), models.LifetimePerTest)

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveAt, true })
		seedGenericPauseSchedule(mm, recAt, []time.Duration{10 * time.Second}, 10*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{mQ3, mQ4, mU7, mU8}, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", []string{mQ3.Name, mQ4.Name, mU7.Name, mU8.Name})

		okQ, respQ, errQ := generic.FuzzyMatchForTest(ctx, logger, [][]byte{reqQ1}, mm)
		if errQ != nil || !okQ || (decodeGenericRespData(t, respQ) != "QUARTER-ROW-Q4" && decodeGenericRespData(t, respQ) != "QUARTER-ROW-Q3") {
			t.Fatalf("between-tests TDS quarter label Q4->Q1 (Dec->Jan, >130B) MUST be answered even with 2 quarters recorded, got ok=%v resp=%q err=%v", okQ, decodeGenericRespData(t, respQ), errQ)
		}
		if okU, respU, errU := generic.FuzzyMatchForTest(ctx, logger, [][]byte{reqU11}, mm); errU == nil && okU {
			t.Fatalf("between-tests TDS short entity code U7/U8->U11 MUST stay refused, got %q", decodeGenericRespData(t, respU))
		}
	})

	t.Run("q18_three_between_tests_calls_answered_like_3_13_23", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		mkBatch := func(sqlText string) []byte {
			var utf16 []byte
			for _, r := range sqlText {
				utf16 = append(utf16, byte(r), byte(r>>8))
			}
			return mkCand2TDSMultiPacket(0x01, utf16, 4096)
		}
		recRead := mkBatch("EXEC sp_executesql N'SELECT [orders].[id], [orders].[status] FROM [orders] WHERE [orders].[id] = @0', N'@0 uniqueidentifier', @0 = '11111111-1111-4111-8111-111111111111'")
		liveRead := mkBatch("EXEC sp_executesql N'SELECT [orders].[id], [orders].[status] FROM [orders] WHERE [orders].[id] = @0', N'@0 uniqueidentifier', @0 = '99999999-9999-4999-8999-999999999999'")
		mRead := mkFinalReviewBinMock("q18-read", recRead, []byte("ORDER-OK"), base.Add(2*time.Second), models.LifetimeSession)

		recHB1 := []byte("PUBLISH topic/hb-worker-1 {\"ts\":\"2026-12-27T10:00:03Z\",\"state\":\"alive\"}\n")
		recHB2 := []byte("PUBLISH topic/hb-worker-1 {\"ts\":\"2026-12-27T10:00:04Z\",\"state\":\"alive\"}\n")
		liveHB1 := []byte("PUBLISH topic/hb-worker-1 {\"ts\":\"2026-12-27T10:00:31Z\",\"state\":\"alive\"}\n")
		liveHB2 := []byte("PUBLISH topic/hb-worker-1 {\"ts\":\"2026-12-27T10:00:32Z\",\"state\":\"alive\"}\n")
		liveHB3 := []byte("PUBLISH topic/hb-worker-1 {\"ts\":\"2026-12-27T10:00:33Z\",\"state\":\"alive\"}\n")
		mHB1 := mkFinalReviewBinMock("q18-hb-1", recHB1, []byte("ok"), base.Add(3*time.Second), models.LifetimeSession)
		mHB2 := mkFinalReviewBinMock("q18-hb-2", recHB2, []byte("ok"), base.Add(4*time.Second), models.LifetimeSession)

		recLogin := []byte("CONNECT\naccept-version:1.2\nhost:broker.internal\nlogin:ci-recorder-svc\npasscode:rec-secret-0001\nheart-beat:10000,10000\n\n\x00")
		liveLogin := []byte("CONNECT\naccept-version:1.2\nhost:broker.internal\nlogin:ci-replay-other\npasscode:new-secret-9999\nheart-beat:10000,10000\n\n\x00")
		mLogin := mkFinalReviewBinMock("q18-login", recLogin, []byte("CONNECTED\nversion:1.2\nsession:sess-1\n\n\x00"), base.Add(1*time.Second), models.LifetimeSession)

		t1Own := mkFinalReviewBinMock("q18-t1", []byte("GET /t1"), []byte("t1"), base.Add(15*time.Second), models.LifetimePerTest)

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		seedGenericPauseSchedule(mm, base, []time.Duration{10 * time.Second}, 10*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{mLogin, mRead, mHB1, mHB2}, models.BaseTime, base.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", []string{mLogin.Name, mRead.Name, mHB1.Name, mHB2.Name})

		// 1. Read with new unknown UUID between tests -> answered.
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveRead}, mm); err != nil || !ok || decodeGenericRespData(t, resp) != "ORDER-OK" {
			t.Fatalf("Q18 read with new UUID between tests MUST answer, got ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
		}
		// 2. Heartbeat answered with plain "ok" asked once more than recorded (3 calls vs 2 recorded) -> all 3 answered.
		for idx, hb := range [][]byte{liveHB1, liveHB2, liveHB3} {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{hb}, mm); err != nil || !ok || decodeGenericRespData(t, resp) != "ok" {
				t.Fatalf("Q18 heartbeat #%d answered with plain ok MUST answer, got ok=%v resp=%q err=%v", idx+1, ok, decodeGenericRespData(t, resp), err)
			}
		}
		// 3. Second sign-in with other credentials between tests -> answered.
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveLogin}, mm); err != nil || !ok || decodeGenericRespData(t, resp) != "CONNECTED\nversion:1.2\nsession:sess-1\n\n\x00" {
			t.Fatalf("Q18 second sign-in with other credentials between tests MUST answer, got ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
		}
	})

	t.Run("single_recording_pause0_answers_two_calls_in_pause1_time_guid_marked", func(t *testing.T) {
		mkTDSUpdateTime := func(ts string) []byte {
			sqlText := fmt.Sprintf("EXEC sp_executesql N'UPDATE [dbo].[Workers] SET [LastSeen] = @p0 WHERE [WorkerName] = ''billing-worker-east-01'' AND [Region] = ''us-east-1''', N'@p0 nvarchar(64)', @p0 = N'%s'", ts)
			var utf16 []byte
			for _, r := range sqlText {
				utf16 = append(utf16, byte(r), byte(r>>8))
			}
			return mkCand2TDSMultiPacket(0x01, utf16, 4096)
		}
		// Realistic 21-byte TDS 0x04 DONE reply (SPID=52).
		tdsDone := []byte{
			0x04, 0x01, 0x00, 0x15, 0x00, 0x34, 0x01, 0x00,
			0xfd, 0x10, 0x00, 0xc3, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		}
		t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), baseTS.Add(15*time.Second), models.LifetimePerTest)

		// 1. Single moved-time TDS UPDATE in Pause 0 -> 2 calls in Pause 1 MUST both serve.
		mTime := mkFinalReviewBinMock("single-time-p0", mkTDSUpdateTime(baseTS.Add(2*time.Second).Format(time.RFC3339)), tdsDone, baseTS.Add(2*time.Second), models.LifetimeSession)
		mm1 := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm1.Close)
		mm1.SetExactMatching(true)
		mm1.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm1, baseTS, []time.Duration{10 * time.Second}, 10*time.Second)
		mm1.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{mTime}, models.BaseTime, baseTS.Add(time.Hour))
		mm1.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm1.ServeExactPool("after-test-1", []string{mTime.Name})
		for i := 1; i <= 2; i++ {
			ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSUpdateTime(liveNow.Add(time.Duration(i) * time.Second).Format(time.RFC3339))}, mm1)
			if err != nil || !ok {
				t.Fatalf("single-recording moved-time Pause 1 call %d/2 MUST serve, got ok=%v err=%v", i, ok, err)
			}
		}

		// 2. Single new-GUID TDS INSERT in Pause 0 -> 2 calls in Pause 1 MUST both serve.
		g0 := [16]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x47, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0x01}
		gL1 := [16]byte{0xaa, 0xbb, 0xcc, 0xdd, 0x11, 0x22, 0x33, 0x48, 0x99, 0x88, 0x77, 0x66, 0x55, 0x44, 0x33, 0x11}
		gL2 := [16]byte{0xaa, 0xbb, 0xcc, 0xdd, 0x11, 0x22, 0x33, 0x48, 0x99, 0x88, 0x77, 0x66, 0x55, 0x44, 0x33, 0x22}
		mGuid := mkFinalReviewBinMock("single-guid-p0", mkTDSInsertPauseGUID(g0), tdsDone, baseTS.Add(2*time.Second), models.LifetimeSession)
		mm2 := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm2.Close)
		mm2.SetExactMatching(true)
		mm2.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm2, baseTS, []time.Duration{10 * time.Second}, 10*time.Second)
		mm2.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{mGuid}, models.BaseTime, baseTS.Add(time.Hour))
		mm2.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm2.ServeExactPool("after-test-1", []string{mGuid.Name})
		for idx, g := range [][16]byte{gL1, gL2} {
			ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSInsertPauseGUID(g)}, mm2)
			if err != nil || !ok {
				t.Fatalf("single-recording new-GUID Pause 1 call %d/2 MUST serve, got ok=%v err=%v", idx+1, ok, err)
			}
		}

		// 3. Single marked-field write in Pause 0 -> 2 calls in Pause 1 MUST both serve.
		mMark := mkGenericPauseTextMock("single-mark-p0", `POST {"service":"billing-worker-east","region":"us-east-1","nonce":"rec-nonce-1"}`, `{"lease":"lease-single"}`, baseTS.Add(2*time.Second), []string{"rec-nonce-1"})
		mm3 := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm3.Close)
		mm3.SetExactMatching(true)
		mm3.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm3, baseTS, []time.Duration{10 * time.Second}, 10*time.Second)
		mm3.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{mMark}, models.BaseTime, baseTS.Add(time.Hour))
		mm3.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm3.ServeExactPool("after-test-1", []string{mMark.Name})
		for i := 1; i <= 2; i++ {
			ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(fmt.Sprintf(`POST {"service":"billing-worker-east","region":"us-east-1","nonce":"live-nonce-%d"}`, i))}, mm3)
			if err != nil || !ok {
				t.Fatalf("single-recording marked Pause 1 call %d/2 MUST serve, got ok=%v err=%v", i, ok, err)
			}
		}
	})

	t.Run("sql_server_tds_done_replies_with_different_spids_serve_three_heartbeats", func(t *testing.T) {
		mkTDSHeartbeat := func(ts string) []byte {
			sqlText := fmt.Sprintf("EXEC sp_executesql N'UPDATE [dbo].[Workers] SET [LastSeen] = @p0 WHERE [WorkerName] = ''billing-worker-east-01'' AND [Region] = ''us-east-1''', N'@p0 nvarchar(64)', @p0 = N'%s'", ts)
			var utf16 []byte
			for _, r := range sqlText {
				utf16 = append(utf16, byte(r), byte(r>>8))
			}
			return mkCand2TDSMultiPacket(0x01, utf16, 4096)
		}
		// Two real 21-byte TDS 0x04 DONE replies differing ONLY in SPID (52 vs 55) & PacketID (1 vs 2).
		tdsDoneSPID52 := []byte{
			0x04, 0x01, 0x00, 0x15, 0x00, 0x34, 0x01, 0x00,
			0xfd, 0x10, 0x00, 0xc3, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		}
		tdsDoneSPID55 := []byte{
			0x04, 0x01, 0x00, 0x15, 0x00, 0x37, 0x02, 0x00,
			0xfd, 0x10, 0x00, 0xc3, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		}
		m1 := mkFinalReviewBinMock("tds-hb-spid52", mkTDSHeartbeat(baseTS.Add(2*time.Second).Format(time.RFC3339)), tdsDoneSPID52, baseTS.Add(2*time.Second), models.LifetimeSession)
		m2 := mkFinalReviewBinMock("tds-hb-spid55", mkTDSHeartbeat(baseTS.Add(4*time.Second).Format(time.RFC3339)), tdsDoneSPID55, baseTS.Add(4*time.Second), models.LifetimeSession)
		t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), baseTS.Add(15*time.Second), models.LifetimePerTest)

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, baseTS, []time.Duration{10 * time.Second}, 10*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{m1, m2}, models.BaseTime, baseTS.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{m1.Name, m2.Name})

		// Consume 1 at start-up, then move to Pause 1 and send 3 moved-time heartbeats -> ALL MUST serve!
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSHeartbeat(liveNow.Format(time.RFC3339))}, mm); err != nil || !ok {
			t.Fatalf("startup TDS heartbeat call 1 failed: ok=%v err=%v", ok, err)
		}
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", []string{m1.Name, m2.Name})
		for i := 1; i <= 3; i++ {
			ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSHeartbeat(liveNow.Add(time.Duration(i) * time.Second).Format(time.RFC3339))}, mm)
			if err != nil || !ok {
				t.Fatalf("Pause 1 TDS heartbeat call %d/3 across SPID 52/55 MUST serve, got ok=%v err=%v", i, ok, err)
			}
		}
	})

	// Multi-shape pool (unrelated reads + second write endpoint alongside the
	// target write shape) must still share a non-empty ShapeKey across calls
	// so earlier-pause leftover tick-off persists and distinct write shapes
	// never collide.
	t.Run("multi_shape_pool_preserves_shape_key_and_isolates_distinct_writes", func(t *testing.T) {
		t1Own := mkGenericPauseTextMock("t1-own", "GET /t1", "t1", baseTS.Add(15*time.Second), nil)
		recRead := mkGenericPauseTextMock("read-startup",
			`{"op":"health_check","service":"billing"}`,
			`{"status":"healthy"}`,
			baseTS.Add(1*time.Second), nil)
		recOrderBoot := mkGenericPauseTextMock("order-boot",
			`POST {"op":"create_order","orderId":"11111111-1111-4111-8111-111111111111","ts":"2026-01-01T00:00:02Z"}`,
			`{"orderRef":"ORD-BOOT"}`,
			baseTS.Add(2*time.Second), nil)
		recOrderP1 := mkGenericPauseTextMock("order-p1",
			`POST {"op":"create_order","orderId":"22222222-2222-4222-8222-222222222222","ts":"2026-01-01T00:00:22Z"}`,
			`{"orderRef":"ORD-P1"}`,
			baseTS.Add(22*time.Second), nil)
		recAuditP1a := mkGenericPauseTextMock("audit-p1-a",
			`POST {"auditId":"33333333-3333-4333-8333-333333333333","event":"boot"}`,
			`{"auditSeq":101}`,
			baseTS.Add(23*time.Second), nil)
		recAuditP1b := mkGenericPauseTextMock("audit-p1-b",
			`POST {"auditId":"44444444-4444-4444-8444-444444444444","event":"boot"}`,
			`{"auditSeq":102}`,
			baseTS.Add(24*time.Second), nil)

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, baseTS, []time.Duration{10 * time.Second}, 10*time.Second)
		pool := []*models.Mock{recRead, recOrderBoot, recOrderP1, recAuditP1a, recAuditP1b}
		mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, baseTS.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{recRead.Name, recOrderBoot.Name, recOrderP1.Name, recAuditP1a.Name, recAuditP1b.Name})
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", []string{recRead.Name, recOrderBoot.Name, recOrderP1.Name, recAuditP1a.Name, recAuditP1b.Name})

		// Order call 1 in Pause 1 with mixed new UUID + moved timestamp: ticks off order-boot and refuses.
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(
			`POST {"op":"create_order","orderId":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","ts":"2026-06-01T12:00:01Z"}`,
		)}, mm); err != nil || ok {
			t.Fatalf("multi-shape order call 1 must tick off order-boot and refuse, got ok=%v err=%v", ok, err)
		}
		// Order call 2 in Pause 1 serves order-p1 (ORD-P1).
		ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(
			`POST {"op":"create_order","orderId":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","ts":"2026-06-01T12:00:02Z"}`,
		)}, mm)
		if err2 != nil || !ok2 || decodeGenericRespData(t, resp2) != `{"orderRef":"ORD-P1"}` {
			t.Fatalf("multi-shape order call 2 expected ORD-P1, got ok=%v resp=%q err=%v", ok2, decodeGenericRespData(t, resp2), err2)
		}
		// Distinct write shape (audit) in Pause 1 is unaffected and serves audit-p1-a then audit-p1-b.
		okA, respA, errA := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(
			`POST {"auditId":"cccccccc-cccc-4ccc-8ccc-cccccccccccc","event":"boot"}`,
		)}, mm)
		if errA != nil || !okA || decodeGenericRespData(t, respA) != `{"auditSeq":101}` {
			t.Fatalf("multi-shape audit call 1 expected auditSeq 101, got ok=%v resp=%q err=%v", okA, decodeGenericRespData(t, respA), errA)
		}
		// Order call 3 in Pause 1 must refuse (exhausted, never reusing order-p1).
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(
			`POST {"op":"create_order","orderId":"dddddddd-dddd-4ddd-8ddd-dddddddddddd","ts":"2026-06-01T12:00:03Z"}`,
		)}, mm); err != nil || ok {
			t.Fatalf("multi-shape order call 3 must refuse, got ok=%v err=%v", ok, err)
		}
	})

	// Multi-table SQL Server TDS pool with EF Core [bracketed] identifiers,
	// SET NOCOUNT ON;, and >1024-byte statements: distinct tables must NEVER
	// share one shapeKey or cross-contaminate "has data" across tables.
	t.Run("sql_server_tds_bracketed_multi_table_isolated_shape_keys", func(t *testing.T) {
		mkTDSBatch := func(sqlText string) []byte {
			var utf16 []byte
			for _, r := range sqlText {
				utf16 = append(utf16, byte(r), byte(r>>8))
			}
			return mkCand2TDSMultiPacket(0x01, utf16, 4096)
		}
		tdsDone := []byte{
			0x04, 0x01, 0x00, 0x15, 0x00, 0x34, 0x01, 0x00,
			0xfd, 0x10, 0x00, 0xc3, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		}
		tdsRowID := func(id byte) []byte {
			return []byte{
				0x04, 0x01, 0x00, 0x10, 0x00, 0x34, 0x01, 0x00,
				0xd1, id, 0x00, 0x00, 0x00, 0xfd, 0x00, 0x00,
			}
		}

		runScenario := func(t *testing.T, prefix, pad string, oneHB, hbFirst bool) {
			t.Helper()
			hbSQL := func(ts string) string {
				return fmt.Sprintf("%sUPDATE [dbo].[Workers] SET [LastSeen] = '%s', [Notes] = '%s' WHERE [WorkerName] = 'billing-worker-east-01'", prefix, ts, pad)
			}
			insSQL := func(guid string) string {
				return fmt.Sprintf("%sINSERT INTO [dbo].[JobRuns] ([RunGuid], [Notes]) OUTPUT INSERTED.[Id] VALUES ('%s', '%s')", prefix, guid, pad)
			}
			t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), baseTS.Add(15*time.Second), models.LifetimePerTest)
			hb1 := mkFinalReviewBinMock("tds-hb-1", mkTDSBatch(hbSQL(baseTS.Add(2*time.Second).Format(time.RFC3339))), tdsDone, baseTS.Add(2*time.Second), models.LifetimeSession)
			hb2 := mkFinalReviewBinMock("tds-hb-2", mkTDSBatch(hbSQL(baseTS.Add(4*time.Second).Format(time.RFC3339))), tdsDone, baseTS.Add(4*time.Second), models.LifetimeSession)
			ins1 := mkFinalReviewBinMock("tds-ins-1", mkTDSBatch(insSQL("550e8400-e29b-41d4-a716-446655440000")), tdsRowID(101), baseTS.Add(22*time.Second), models.LifetimeSession)
			ins2 := mkFinalReviewBinMock("tds-ins-2", mkTDSBatch(insSQL("6ba7b810-9dad-41d1-80b4-00c04fd430c8")), tdsRowID(102), baseTS.Add(24*time.Second), models.LifetimeSession)

			pool := []*models.Mock{hb1, ins1, ins2}
			names := []string{hb1.Name, ins1.Name, ins2.Name}
			if !oneHB {
				pool = []*models.Mock{hb1, hb2, ins1, ins2}
				names = []string{hb1.Name, hb2.Name, ins1.Name, ins2.Name}
			}

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			seedGenericPauseSchedule(mm, baseTS, []time.Duration{10 * time.Second}, 10*time.Second)
			mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, baseTS.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, names)

			// Consume startup heartbeat(s) in Pause 0, then advance past test-1 into Pause 1.
			if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSBatch(hbSQL(liveNow.Format(time.RFC3339)))}, mm); err != nil || !ok {
				t.Fatalf("startup heartbeat 1 failed: ok=%v err=%v", ok, err)
			}
			if !oneHB {
				if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSBatch(hbSQL(liveNow.Add(time.Second).Format(time.RFC3339)))}, mm); err != nil || !ok {
					t.Fatalf("startup heartbeat 2 failed: ok=%v err=%v", ok, err)
				}
			}
			mm.ServeExactTest("test-1", []*models.Mock{t1Own})
			mm.ServeExactPool("after-test-1", names)

			if hbFirst {
				// (e) Heartbeats first in Pause 1, then 3 inserts: MUST serve 101, 102, REFUSE 3rd.
				for i := 1; i <= 2; i++ {
					if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSBatch(hbSQL(liveNow.Add(time.Duration(10+i) * time.Second).Format(time.RFC3339)))}, mm); err != nil || !ok {
						t.Fatalf("hbFirst heartbeat %d failed: ok=%v err=%v", i, ok, err)
					}
				}
				ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSBatch(insSQL("9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"))}, mm)
				if err1 != nil || !ok1 || decodeGenericRespData(t, resp1) != string(tdsRowID(101)) {
					t.Fatalf("hbFirst insert 1 expected id 101, got ok=%v err=%v", ok1, err1)
				}
				ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSBatch(insSQL("f47ac10b-58cc-4372-a567-0e02b2c3d479"))}, mm)
				if err2 != nil || !ok2 || decodeGenericRespData(t, resp2) != string(tdsRowID(102)) {
					t.Fatalf("hbFirst insert 2 expected id 102, got ok=%v err=%v", ok2, err2)
				}
				if ok3, _, err3 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSBatch(insSQL("7c9e6679-7425-40de-944b-e07fc1f90ae7"))}, mm); err3 != nil || ok3 {
					t.Fatalf("hbFirst insert 3 MUST refuse (no reuse of data-bearing id), got ok=%v err=%v", ok3, err3)
				}
				return
			}

			// (a)-(d) Insert first in Pause 1, then 3 heartbeats: ALL MUST serve!
			ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSBatch(insSQL("9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"))}, mm)
			if err1 != nil || !ok1 || decodeGenericRespData(t, resp1) != string(tdsRowID(101)) {
				t.Fatalf("insert 1 expected id 101, got ok=%v err=%v", ok1, err1)
			}
			for i := 1; i <= 3; i++ {
				if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSBatch(hbSQL(liveNow.Add(time.Duration(20+i) * time.Second).Format(time.RFC3339)))}, mm); err != nil || !ok {
					t.Fatalf("Pause 1 heartbeat %d/3 after data-bearing insert MUST serve, got ok=%v err=%v", i, ok, err)
				}
			}
		}

		padBytes := make([]byte, 700)
		for i := range padBytes {
			padBytes[i] = 'a' + byte(i%26)
		}
		longPad := string(padBytes) // >1400 bytes in UTF-16LE (>1024B packet)

		t.Run("a_two_hb_then_insert_then_three_hb", func(t *testing.T) {
			runScenario(t, "", "short-pad", false, false)
		})
		t.Run("b_one_hb_then_insert_then_three_hb", func(t *testing.T) {
			runScenario(t, "", "short-pad", true, false)
		})
		t.Run("c_set_nocount_on_prefix", func(t *testing.T) {
			runScenario(t, "SET NOCOUNT ON; ", "short-pad", false, false)
		})
		t.Run("d_over_1024_bytes_utf16_packet", func(t *testing.T) {
			runScenario(t, "SET NOCOUNT ON; ", longPad, false, false)
		})
		t.Run("e_heartbeats_first_then_three_inserts_101_102_refused", func(t *testing.T) {
			runScenario(t, "SET NOCOUNT ON; ", "short-pad", false, true)
		})
		t.Run("f_two_bracketed_updates_workers_hb_and_orders_data", func(t *testing.T) {
			workersSQL := func(ts string) string {
				return fmt.Sprintf("UPDATE [dbo].[Workers] SET [LastSeen] = '%s' WHERE [WorkerName] = 'billing-worker-east-01'", ts)
			}
			ordersSQL := func(guid string) string {
				return fmt.Sprintf("UPDATE [dbo].[Orders] SET [Status] = 'paid', [TraceId] = '%s' OUTPUT INSERTED.[Version] WHERE [OrderNo] = 'ORD-1'", guid)
			}
			t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), baseTS.Add(15*time.Second), models.LifetimePerTest)
			hb1 := mkFinalReviewBinMock("tds-w-hb-1", mkTDSBatch(workersSQL(baseTS.Add(2*time.Second).Format(time.RFC3339))), tdsDone, baseTS.Add(2*time.Second), models.LifetimeSession)
			hb2 := mkFinalReviewBinMock("tds-w-hb-2", mkTDSBatch(workersSQL(baseTS.Add(4*time.Second).Format(time.RFC3339))), tdsDone, baseTS.Add(4*time.Second), models.LifetimeSession)
			ord1 := mkFinalReviewBinMock("tds-ord-1", mkTDSBatch(ordersSQL("550e8400-e29b-41d4-a716-446655440000")), tdsRowID(21), baseTS.Add(22*time.Second), models.LifetimeSession)
			ord2 := mkFinalReviewBinMock("tds-ord-2", mkTDSBatch(ordersSQL("6ba7b810-9dad-41d1-80b4-00c04fd430c8")), tdsRowID(22), baseTS.Add(24*time.Second), models.LifetimeSession)

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			seedGenericPauseSchedule(mm, baseTS, []time.Duration{10 * time.Second}, 10*time.Second)
			names := []string{hb1.Name, hb2.Name, ord1.Name, ord2.Name}
			mm.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{hb1, hb2, ord1, ord2}, models.BaseTime, baseTS.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, names)

			for i := 0; i < 2; i++ {
				if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSBatch(workersSQL(liveNow.Add(time.Duration(i) * time.Second).Format(time.RFC3339)))}, mm); err != nil || !ok {
					t.Fatalf("startup Workers heartbeat %d failed: ok=%v err=%v", i+1, ok, err)
				}
			}
			mm.ServeExactTest("test-1", []*models.Mock{t1Own})
			mm.ServeExactPool("after-test-1", names)

			// Data-bearing UPDATE [dbo].[Orders] first -> serves 21, then 3 heartbeats on UPDATE [dbo].[Workers] MUST ALL serve!
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSBatch(ordersSQL("9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"))}, mm); err != nil || !ok || decodeGenericRespData(t, resp) != string(tdsRowID(21)) {
				t.Fatalf("Orders update 1 expected 21, got ok=%v err=%v", ok, err)
			}
			for i := 1; i <= 3; i++ {
				if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSBatch(workersSQL(liveNow.Add(time.Duration(30+i) * time.Second).Format(time.RFC3339)))}, mm); err != nil || !ok {
					t.Fatalf("Workers heartbeat %d/3 after Orders update MUST serve, got ok=%v err=%v", i, ok, err)
				}
			}
		})
	})

	// TDS RPC sp_prepexec (pyodbc / mssql-jdbc) and sp_executesql (EF Core):
	// distinct tables with IDENTICAL parameter type declarations
	// (@P1 datetime2,@P2 int) MUST hash the SQL statement (param 2 for
	// sp_prepexec, param 0 for sp_executesql), NEVER the parameter type list.
	// Also verifies rising sp_prepexec prepared handles (0xAC RETURNVALUE) are
	// treated as receipt noise (not data) and 2,000 outbox inserts stay fast.
	t.Run("sql_server_tds_sp_prepexec_and_executesql_isolated_keys", func(t *testing.T) {
		encodeU16 := func(s string) []byte {
			out := make([]byte, 0, len(s)*2)
			for _, r := range s {
				out = append(out, byte(r), byte(r>>8))
			}
			return out
		}
		mkAllHdrs := func() []byte {
			// TotalLength=22 (4B), HeaderLen=18 (4B), Type=2 (2B), TxDesc=1 (8B), OutReq=1 (4B).
			b := make([]byte, 22)
			binary.LittleEndian.PutUint32(b[0:4], 22)
			binary.LittleEndian.PutUint32(b[4:8], 18)
			binary.LittleEndian.PutUint16(b[8:10], 2)
			binary.LittleEndian.PutUint64(b[10:18], 1)
			binary.LittleEndian.PutUint32(b[18:22], 1)
			return b
		}
		appendNVar := func(dst []byte, name, val string) []byte {
			dst = append(dst, byte(len(name)))
			dst = append(dst, encodeU16(name)...)
			dst = append(dst, 0x00, 0xe7) // StatusFlags=0, NVARCHARTYPE=0xE7
			u := encodeU16(val)
			var ml [2]byte
			binary.LittleEndian.PutUint16(ml[:], 4000)
			dst = append(dst, ml[:]...)
			dst = append(dst, 0x09, 0x04, 0xd0, 0x00, 0x34) // Collation
			var vl [2]byte
			binary.LittleEndian.PutUint16(vl[:], uint16(len(u)))
			dst = append(dst, vl[:]...)
			return append(dst, u...)
		}
		appendDT2 := func(dst []byte, name string, tm time.Time) []byte {
			dst = append(dst, byte(len(name)))
			dst = append(dst, encodeU16(name)...)
			dst = append(dst, 0x00, 0x2a, 0x07, 0x08)
			u := tm.UTC()
			// Days since 0001-01-01 without overflowing time.Duration (292y cap):
			// 1970-01-01 is day 719162 since 0001-01-01.
			days := uint32(u.Unix()/86400 + 719162)
			sinceMidnight := u.Sub(time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC))
			ticks := uint64(sinceMidnight / 100)
			return append(dst,
				byte(ticks), byte(ticks>>8), byte(ticks>>16), byte(ticks>>24), byte(ticks>>32),
				byte(days), byte(days>>8), byte(days>>16),
			)
		}
		appendI32 := func(dst []byte, name string, v int32) []byte {
			dst = append(dst, byte(len(name)))
			dst = append(dst, encodeU16(name)...)
			dst = append(dst, 0x00, 0x26, 0x04, 0x04)
			var buf [4]byte
			binary.LittleEndian.PutUint32(buf[:], uint32(v))
			return append(dst, buf[:]...)
		}
		mkTDSRawPkt := func(pktType byte, payload []byte) []byte {
			pkt := make([]byte, 8+len(payload))
			pkt[0] = pktType
			pkt[1] = 0x01 // EOM
			binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
			pkt[6] = 1
			copy(pkt[8:], payload)
			return pkt
		}
		mkSpPrepExec := func(stmt string, tm time.Time, workerID int32) []byte {
			body := mkAllHdrs()
			body = append(body, 0xff, 0xff, 0x0d, 0x00, 0x00, 0x00) // sp_prepexec (13)
			body = append(body, 0x00, 0x01, 0x26, 0x04, 0x00)       // Param 0: @handle OUT NULL
			body = appendNVar(body, "", "@P1 datetime2,@P2 int")    // Param 1: param list
			body = appendNVar(body, "", stmt)                       // Param 2: SQL statement
			body = appendDT2(body, "@P1", tm)
			body = appendI32(body, "@P2", workerID)
			return mkTDSRawPkt(0x03, body)
		}
		mkSpExecuteSQL := func(stmt string, tm time.Time, workerID int32) []byte {
			body := mkAllHdrs()
			body = append(body, 0xff, 0xff, 0x0a, 0x00, 0x00, 0x00) // sp_executesql (10)
			body = appendNVar(body, "", stmt)                       // Param 0: SQL statement
			body = appendNVar(body, "", "@P1 datetime2,@P2 int")    // Param 1: param list
			body = appendDT2(body, "@P1", tm)
			body = appendI32(body, "@P2", workerID)
			return mkTDSRawPkt(0x03, body)
		}
		// TDS 0x04 response with TDS 7.2+ 0xAC RETURNVALUE carrying prepared handle.
		mkSpPrepExecHandleResp := func(handle int32, rowID byte, includeRow bool) []byte {
			var payload []byte
			// 0xAC RETURNVALUE: ParamOrdinal=0x0000, NameLen=0, Status=0x01 (OUTPUT),
			// UserType=4B, Flags=2B, Type=0x26 (INTN), MaxLen=4, Len=4, Handle=4B.
			payload = append(payload, 0xac, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x26, 0x04, 0x04)
			var hbuf [4]byte
			binary.LittleEndian.PutUint32(hbuf[:], uint32(handle))
			payload = append(payload, hbuf[:]...)
			if includeRow {
				payload = append(payload, 0xd1, rowID, 0x00, 0x00, 0x00)
			}
			payload = append(payload, 0xfd, 0x10, 0x00, 0xc3, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00)
			return mkTDSRawPkt(0x04, payload)
		}

		hbStmt := "UPDATE Workers SET LastSeen=@P1 WHERE Id=@P2"
		insStmt := "INSERT INTO JobRuns(StartedAt,WorkerId) OUTPUT INSERTED.Id VALUES(@P1,@P2)"

		runRPCScenario := func(t *testing.T, mkCall func(string, time.Time, int32) []byte, oneHB, hbFirst, risingHandle bool) {
			t.Helper()
			t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), baseTS.Add(15*time.Second), models.LifetimePerTest)
			h1Val, h2Val := int32(1), int32(1)
			if risingHandle {
				h2Val = 2
			}
			hb1 := mkFinalReviewBinMock("rpc-hb-1", mkCall(hbStmt, baseTS.Add(2*time.Second), 7), mkSpPrepExecHandleResp(h1Val, 0, false), baseTS.Add(2*time.Second), models.LifetimeSession)
			hb2 := mkFinalReviewBinMock("rpc-hb-2", mkCall(hbStmt, baseTS.Add(4*time.Second), 7), mkSpPrepExecHandleResp(h2Val, 0, false), baseTS.Add(4*time.Second), models.LifetimeSession)
			ins1 := mkFinalReviewBinMock("rpc-ins-1", mkCall(insStmt, baseTS.Add(22*time.Second), 7), mkSpPrepExecHandleResp(11, 101, true), baseTS.Add(22*time.Second), models.LifetimeSession)
			ins2 := mkFinalReviewBinMock("rpc-ins-2", mkCall(insStmt, baseTS.Add(24*time.Second), 7), mkSpPrepExecHandleResp(12, 102, true), baseTS.Add(24*time.Second), models.LifetimeSession)

			pool := []*models.Mock{hb1, ins1, ins2}
			names := []string{hb1.Name, ins1.Name, ins2.Name}
			if !oneHB {
				pool = []*models.Mock{hb1, hb2, ins1, ins2}
				names = []string{hb1.Name, hb2.Name, ins1.Name, ins2.Name}
			}

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			seedGenericPauseSchedule(mm, baseTS, []time.Duration{10 * time.Second}, 10*time.Second)
			mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, baseTS.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, names)

			// Consume startup heartbeat(s) in Pause 0, then advance to Pause 1.
			if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkCall(hbStmt, liveNow, 7)}, mm); err != nil || !ok {
				t.Fatalf("startup rpc heartbeat 1 failed: ok=%v err=%v", ok, err)
			}
			if !oneHB {
				if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkCall(hbStmt, liveNow.Add(time.Second), 7)}, mm); err != nil || !ok {
					t.Fatalf("startup rpc heartbeat 2 failed: ok=%v err=%v", ok, err)
				}
			}
			mm.ServeExactTest("test-1", []*models.Mock{t1Own})
			mm.ServeExactPool("after-test-1", names)

			if hbFirst {
				for i := 1; i <= 2; i++ {
					if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkCall(hbStmt, liveNow.Add(time.Duration(10+i)*time.Second), 7)}, mm); err != nil || !ok {
						t.Fatalf("hbFirst rpc heartbeat %d failed: ok=%v err=%v", i, ok, err)
					}
				}
				ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkCall(insStmt, liveNow.Add(20*time.Second), 7)}, mm)
				if err1 != nil || !ok1 || decodeGenericRespData(t, resp1) != string(mkSpPrepExecHandleResp(11, 101, true)) {
					t.Fatalf("hbFirst rpc insert 1 expected id 101, got ok=%v err=%v", ok1, err1)
				}
				ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkCall(insStmt, liveNow.Add(21*time.Second), 7)}, mm)
				if err2 != nil || !ok2 || decodeGenericRespData(t, resp2) != string(mkSpPrepExecHandleResp(12, 102, true)) {
					t.Fatalf("hbFirst rpc insert 2 expected id 102, got ok=%v err=%v", ok2, err2)
				}
				if ok3, _, err3 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkCall(insStmt, liveNow.Add(22*time.Second), 7)}, mm); err3 != nil || ok3 {
					t.Fatalf("hbFirst rpc insert 3 MUST refuse (no reuse of data-bearing id), got ok=%v err=%v", ok3, err3)
				}
				return
			}

			// Insert first in Pause 1, then 3 heartbeats MUST ALL serve the heartbeat response!
			ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkCall(insStmt, liveNow.Add(20*time.Second), 7)}, mm)
			if err1 != nil || !ok1 || decodeGenericRespData(t, resp1) != string(mkSpPrepExecHandleResp(11, 101, true)) {
				t.Fatalf("rpc insert 1 expected id 101, got ok=%v err=%v", ok1, err1)
			}
			wantHB1 := string(mkSpPrepExecHandleResp(h1Val, 0, false))
			wantHB2 := string(mkSpPrepExecHandleResp(h2Val, 0, false))
			for i := 1; i <= 3; i++ {
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkCall(hbStmt, liveNow.Add(time.Duration(30+i)*time.Second), 7)}, mm)
				got := ""
				if resp != nil {
					got = decodeGenericRespData(t, resp)
				}
				if err != nil || !ok || (got != wantHB1 && got != wantHB2) {
					t.Fatalf("Pause 1 rpc heartbeat %d/3 after data-bearing insert MUST serve heartbeat (not insert!), got ok=%v err=%v sameHB=%v", i, ok, err, got == wantHB1 || got == wantHB2)
				}
			}
		}

		t.Run("sp_prepexec_a_two_hb_then_insert_then_three_hb", func(t *testing.T) {
			runRPCScenario(t, mkSpPrepExec, false, false, false)
		})
		t.Run("sp_prepexec_b_one_hb_then_insert_then_three_hb", func(t *testing.T) {
			runRPCScenario(t, mkSpPrepExec, true, false, false)
		})
		t.Run("sp_prepexec_e_heartbeats_first_then_three_inserts", func(t *testing.T) {
			runRPCScenario(t, mkSpPrepExec, false, true, false)
		})
		t.Run("sp_prepexec_rising_prepared_handle_receipt_not_data", func(t *testing.T) {
			runRPCScenario(t, mkSpPrepExec, false, false, true)
		})
		t.Run("sp_executesql_ef_core_isolated_tables", func(t *testing.T) {
			runRPCScenario(t, mkSpExecuteSQL, false, false, false)
		})
		t.Run("sp_prepexec_2000_outbox_inserts_cached_shape_key", func(t *testing.T) {
			const n = 2000
			outboxStmt := "INSERT INTO Outbox(CreatedAt,ShardId) VALUES(@P1,@P2)"
			pool := make([]*models.Mock, 0, n)
			names := make([]string, 0, n)
			for i := 0; i < n; i++ {
				m := mkFinalReviewBinMock(
					fmt.Sprintf("outbox-%04d", i),
					mkSpPrepExec(outboxStmt, baseTS.Add(time.Duration(100+i)*time.Millisecond), int32(i%8)),
					mkSpPrepExecHandleResp(int32(i+1), 0, false),
					baseTS.Add(time.Duration(100+i)*time.Millisecond),
					models.LifetimeSession,
				)
				pool = append(pool, m)
				names = append(names, m.Name)
			}
			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			seedGenericPauseSchedule(mm, baseTS, []time.Duration{10 * time.Second}, 10*time.Second)
			mm.SetMocksWithWindow(nil, pool, models.BaseTime, baseTS.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, names)

			t0 := time.Now()
			for i := 0; i < 10; i++ {
				ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkSpPrepExec(outboxStmt, liveNow.Add(time.Duration(i)*time.Second), 0)}, mm)
				if err != nil || !ok {
					t.Fatalf("outbox insert %d failed: ok=%v err=%v", i, ok, err)
				}
			}
			t.Logf("GENERIC_OUTBOX_2000_10CALLS=%v", time.Since(t0))
		})

		t.Run("used_better_fit_never_hides_unused_recordings_of_same_shape_q16", func(t *testing.T) {
			t.Run("data_bearing_used_fewer_diffs_does_not_hide_unused_in_pause", func(t *testing.T) {
				stmt := "INSERT INTO [dbo].[OutboxItems] ([CreatedAt], [JobKey]) VALUES (@P1, @P2)"
				mkOutbox := func(ts time.Time, jobKey int32) []byte {
					return mkSpPrepExec(stmt, ts, jobKey)
				}
				// Pause 1 has 2 data-bearing recordings (distinct returned IDs 101, 102);
				// Pause 2 has 1 recording (ID 201) that Pause 1 must never steal.
				p1a := mkFinalReviewBinMock("q16-p1-1", mkOutbox(baseTS.Add(15*time.Second), 1), mkSpPrepExecHandleResp(1, 101, true), baseTS.Add(15*time.Second), models.LifetimeSession)
				p1b := mkFinalReviewBinMock("q16-p1-2", mkOutbox(baseTS.Add(16*time.Second), 2), mkSpPrepExecHandleResp(2, 102, true), baseTS.Add(16*time.Second), models.LifetimeSession)
				p2a := mkFinalReviewBinMock("q16-p2-1", mkOutbox(baseTS.Add(35*time.Second), 3), mkSpPrepExecHandleResp(3, 201, true), baseTS.Add(35*time.Second), models.LifetimeSession)
				t1Own := mkFinalReviewBinMock("q16-t1-own", []byte("TEST1-OWN-Q16-PAYLOAD"), []byte("T1-OK"), baseTS.Add(5*time.Second), models.LifetimePerTest)

				pool := []*models.Mock{p1a, p1b, p2a}
				names := []string{p1a.Name, p1b.Name, p2a.Name}
				all := append([]*models.Mock{t1Own}, pool...)

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range all {
						cp := m.DeepCopy()
						if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
							break
						}
					}
					return nil
				})
				seedGenericPauseSchedule(mm, baseTS, []time.Duration{5 * time.Second, 25 * time.Second}, 5*time.Second)
				mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, baseTS.Add(time.Hour))
				mm.ServeExactPool(models.PoolKeyNone, names)
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactPool("after-test-1", names)

				// Call 1: JobKey=1 matches p1a (1 diff on CreatedAt) -> serves ID 101; p1a is now USED.
				ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkOutbox(liveNow, 1)}, mm)
				if err1 != nil || !ok1 || len(resp1) == 0 || resp1[0].Message[0].Data != base64.StdEncoding.EncodeToString(mkSpPrepExecHandleResp(1, 101, true)) {
					t.Fatalf("call 1 must serve p1a (101): ok=%v err=%v", ok1, err1)
				}
				// Call 2: JobKey=1 again -> USED p1a fits better (1 diff) than UNUSED p1b (JobKey=2);
				// USED p1a must NOT hide UNUSED p1b of the same shape in Pause 1!
				ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkOutbox(liveNow.Add(time.Second), 1)}, mm)
				if err2 != nil || !ok2 || len(resp2) == 0 || resp2[0].Message[0].Data != base64.StdEncoding.EncodeToString(mkSpPrepExecHandleResp(2, 102, true)) {
					t.Fatalf("call 2 must serve unused p1b (102), not be hidden by used p1a: ok=%v err=%v", ok2, err2)
				}
				// Call 3: Pause 1 is now exhausted (data-bearing) -> must refuse, never steal Pause 2 (201).
				if ok3, resp3, err3 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkOutbox(liveNow.Add(2*time.Second), 1)}, mm); err3 == nil && ok3 {
					t.Fatalf("call 3 in exhausted Pause 1 must be refused, got resp=%+v", resp3)
				}
			})

			t.Run("status_only_used_exact_does_not_hide_unused_plain_number_120_121_122", func(t *testing.T) {
				stmt := "INSERT INTO [dbo].[WorkerProgress] ([Worker], [Seq]) VALUES (N'alpha', @P2)"
				mkProg := func(seq int32) []byte {
					return mkSpPrepExec(stmt, baseTS, seq)
				}
				b1 := mkFinalReviewBinMock("q16-prog-120", mkProg(120), mkSpPrepExecHandleResp(1, 0, false), baseTS.Add(1*time.Second), models.LifetimeSession)
				b2 := mkFinalReviewBinMock("q16-prog-121", mkProg(121), mkSpPrepExecHandleResp(2, 0, false), baseTS.Add(2*time.Second), models.LifetimeSession)
				b3 := mkFinalReviewBinMock("q16-prog-122", mkProg(122), mkSpPrepExecHandleResp(3, 0, false), baseTS.Add(3*time.Second), models.LifetimeSession)
				pool := []*models.Mock{b1, b2, b3}
				names := []string{b1.Name, b2.Name, b3.Name}

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range pool {
						cp := m.DeepCopy()
						if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
							break
						}
					}
					return nil
				})
				seedGenericPauseSchedule(mm, baseTS, []time.Duration{20 * time.Second}, 5*time.Second)
				mm.SetMocksWithWindow(nil, pool, models.BaseTime, baseTS.Add(time.Hour))
				mm.ServeExactPool(models.PoolKeyNone, names)

				// Live sends 118, 119, 120: 118 takes b1 (handle 1), 119 takes b2 (handle 2),
				// and 120 (exact bytes of USED b1!) must take UNUSED b3 (handle 3), never refuse or hide b3.
				for i, seq := range []int32{118, 119, 120} {
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkProg(seq)}, mm)
					want := base64.StdEncoding.EncodeToString(mkSpPrepExecHandleResp(int32(i+1), 0, false))
					if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
						t.Fatalf("call %d (seq=%d): want unused handle %d, got ok=%v err=%v", i+1, seq, i+1, ok, err)
					}
				}
			})
		})
	})
}
