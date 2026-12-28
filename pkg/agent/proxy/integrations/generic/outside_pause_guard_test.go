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
		seedRecordedAllForTest(mm, append([]*models.Mock{t1Own, t2Own}, pool...))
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
		seedRecordedAllForTest(mm, append([]*models.Mock{t1Own, t2Own}, pool...))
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
		seedRecordedAllForTest(mm, append([]*models.Mock{t1Own, t2Own}, pool...))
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
		seedRecordedAllForTest(mm, append([]*models.Mock{t1Own}, pool...))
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
			seedRecordedAllForTest(mm, []*models.Mock{t1Own, m5, m6})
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
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(31 * time.Second), true })
		seedGenericPauseSchedule(mm, base, []time.Duration{10 * time.Second}, 10*time.Second)
		seedRecordedAllForTest(mm, []*models.Mock{t1Own, mLogin, mRead, mHB1, mHB2})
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
		seedRecordedAllForTest(mm1, []*models.Mock{t1Own, mTime})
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
		seedRecordedAllForTest(mm2, []*models.Mock{t1Own, mGuid})
		mm2.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{mGuid}, models.BaseTime, baseTS.Add(time.Hour))
		mm2.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm2.ServeExactPool("after-test-1", []string{mGuid.Name})
		for idx, g := range [][16]byte{gL1, gL2} {
			ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSInsertPauseGUID(g)}, mm2)
			if err != nil || !ok {
				t.Fatalf("single-recording new-GUID Pause 1 call %d/2 MUST serve, got ok=%v err=%v", idx+1, ok, err)
			}
		}

		// 3. Single marked-field receipt write in Pause 0 -> 2 calls in Pause 1 MUST both serve;
		// a single marked-field data-carrying write in Pause 0 MUST NOT repeat in Pause 1.
		mMark := mkGenericPauseTextMock("single-mark-p0", `POST {"service":"billing-worker-east","region":"us-east-1","nonce":"rec-nonce-1"}`, `OK`, baseTS.Add(2*time.Second), []string{"rec-nonce-1"})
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
				t.Fatalf("single-recording marked receipt Pause 1 call %d/2 MUST serve, got ok=%v err=%v", i, ok, err)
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
		seedRecordedAllForTest(mm, []*models.Mock{t1Own, m1, m2})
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
		seedRecordedAllForTest(mm, append([]*models.Mock{t1Own}, pool...))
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
			seedRecordedAllForTest(mm, append([]*models.Mock{t1Own}, pool...))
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
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow.Add(12 * time.Second), true })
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
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow.Add(22 * time.Second), true })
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
			seedRecordedAllForTest(mm, []*models.Mock{t1Own, hb1, hb2, ord1, ord2})
			mm.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{hb1, hb2, ord1, ord2}, models.BaseTime, baseTS.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, names)

			for i := 0; i < 2; i++ {
				if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSBatch(workersSQL(liveNow.Add(time.Duration(i) * time.Second).Format(time.RFC3339)))}, mm); err != nil || !ok {
					t.Fatalf("startup Workers heartbeat %d failed: ok=%v err=%v", i+1, ok, err)
				}
			}
			mm.ServeExactTest("test-1", []*models.Mock{t1Own})
			mm.ServeExactPool("after-test-1", names)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow.Add(32 * time.Second), true })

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
			seedRecordedAllForTest(mm, append([]*models.Mock{t1Own}, pool...))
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
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow.Add(12 * time.Second), true })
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
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow.Add(32 * time.Second), true })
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
				mkOutbox := func(ts time.Time, reqID string) []byte {
					return []byte(fmt.Sprintf("PUBLISH outbox/items {\"createdAt\":\"%s\",\"requestId\":\"%s\",\"worker\":\"alpha\"}\n", ts.UTC().Format(time.RFC3339), reqID))
				}
				// Pause 1 has 2 fitting data-bearing recordings (IDs 101, 102):
				// p1a shares requestId with live (1 diff: createdAt); p1b differs in
				// both createdAt and requestId (2 diffs). Pause 2 has 1 recording (201).
				reqID1 := "11111111-1111-4111-8111-111111111101"
				reqID2 := "22222222-2222-4222-8222-222222222202"
				reqID3 := "33333333-3333-4333-8333-333333333303"
				p1a := mkFinalReviewBinMock("q16-p1-1", mkOutbox(baseTS.Add(15*time.Second), reqID1), []byte(`{"id":101}`), baseTS.Add(15*time.Second), models.LifetimeSession)
				p1b := mkFinalReviewBinMock("q16-p1-2", mkOutbox(baseTS.Add(16*time.Second), reqID2), []byte(`{"id":102}`), baseTS.Add(16*time.Second), models.LifetimeSession)
				p2a := mkFinalReviewBinMock("q16-p2-1", mkOutbox(baseTS.Add(35*time.Second), reqID3), []byte(`{"id":201}`), baseTS.Add(35*time.Second), models.LifetimeSession)
				t1Own := mkFinalReviewBinMock("q16-t1-own", []byte("SELECT id FROM accounts WHERE code = 't1'\n"), []byte("T1-OK"), baseTS.Add(5*time.Second), models.LifetimePerTest)

				pool := []*models.Mock{p1a, p1b, p2a}
				names := []string{p1a.Name, p1b.Name, p2a.Name}

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, baseTS, []time.Duration{5 * time.Second, 25 * time.Second}, 5*time.Second)
				mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, baseTS.Add(time.Hour))
				mm.ServeExactPool(models.PoolKeyNone, names)
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactPool("after-test-1", names)

				// Call 1: reqID1 matches p1a (1 diff on createdAt) -> serves 101; p1a is now USED.
				ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkOutbox(liveNow, reqID1)}, mm)
				if err1 != nil || !ok1 || decodeGenericRespData(t, resp1) != `{"id":101}` {
					t.Fatalf("call 1 must serve p1a (101): ok=%v resp=%q err=%v", ok1, decodeGenericRespData(t, resp1), err1)
				}
				// Call 2: reqID1 again -> USED p1a fits better (1 diff) than UNUSED p1b (2 diffs);
				// USED p1a must NOT hide UNUSED p1b of the same shape in Pause 1!
				ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkOutbox(liveNow.Add(time.Second), reqID1)}, mm)
				if err2 != nil || !ok2 || decodeGenericRespData(t, resp2) != `{"id":102}` {
					t.Fatalf("call 2 must serve unused p1b (102), not be hidden by used p1a: ok=%v resp=%q err=%v", ok2, decodeGenericRespData(t, resp2), err2)
				}
				// Call 3: Pause 1 is now exhausted (data-bearing) -> must refuse, never steal Pause 2 (201).
				if ok3, resp3, err3 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkOutbox(liveNow.Add(2*time.Second), reqID1)}, mm); err3 == nil && ok3 {
					t.Fatalf("call 3 in exhausted Pause 1 must be refused, got resp=%q", decodeGenericRespData(t, resp3))
				}
			})

			t.Run("status_only_used_exact_does_not_hide_unused_fitting_siblings", func(t *testing.T) {
				stmt := "INSERT INTO [dbo].[WorkerProgress] ([Worker], [UpdatedAt], [Seq]) VALUES (N'alpha', @P1, @P2)"
				mkProg := func(ts time.Time) []byte {
					return mkSpPrepExec(stmt, ts, 120)
				}
				t1 := baseTS.Add(1 * time.Second)
				t2 := baseTS.Add(2 * time.Second)
				t3 := baseTS.Add(3 * time.Second)
				b1 := mkFinalReviewBinMock("q16-prog-1", mkProg(t1), mkSpPrepExecHandleResp(1, 0, false), t1, models.LifetimeSession)
				b2 := mkFinalReviewBinMock("q16-prog-2", mkProg(t2), mkSpPrepExecHandleResp(2, 0, false), t2, models.LifetimeSession)
				b3 := mkFinalReviewBinMock("q16-prog-3", mkProg(t3), mkSpPrepExecHandleResp(3, 0, false), t3, models.LifetimeSession)
				pool := []*models.Mock{b1, b2, b3}
				names := []string{b1.Name, b2.Name, b3.Name}

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, baseTS, []time.Duration{20 * time.Second}, 5*time.Second)
				seedRecordedAllForTest(mm, pool)
				mm.SetMocksWithWindow(nil, pool, models.BaseTime, baseTS.Add(time.Hour))
				mm.ServeExactPool(models.PoolKeyNone, names)

				// Sending b1's exact bytes 3 times consumes b1 (handle 1), then UNUSED fitting b2 (handle 2),
				// then UNUSED fitting b3 (handle 3) without letting USED exact b1 hide b2/b3.
				for i := 0; i < 3; i++ {
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkProg(t1)}, mm)
					want := base64.StdEncoding.EncodeToString(mkSpPrepExecHandleResp(int32(i+1), 0, false))
					if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
						t.Fatalf("call %d: want unused handle %d, got ok=%v err=%v", i+1, i+1, ok, err)
					}
				}
			})
		})

		t.Run("equal_write_repeat_never_steals_sibling_or_refuses_b1", func(t *testing.T) {
			mkRange := func(name string) []byte {
				return []byte(fmt.Sprintf("UPDATE NumberRange SET NextValue = NextValue + 1 OUTPUT inserted.NextValue WHERE RangeName = '%s'\n", name))
			}
			for _, placement := range []string{"same_pause", "earlier_pause", "later_pause"} {
				t.Run(placement, func(t *testing.T) {
					orderAt := baseTS.Add(15 * time.Second) // Pause 1
					invAt := baseTS.Add(16 * time.Second)   // Pause 1
					switch placement {
					case "earlier_pause":
						invAt = baseTS.Add(2 * time.Second) // Pause 0
					case "later_pause":
						invAt = baseTS.Add(35 * time.Second) // Pause 2
					}
					mOrder := mkFinalReviewBinMock("b1-order", mkRange("order"), []byte("101"), orderAt, models.LifetimeSession)
					mInv := mkFinalReviewBinMock("b1-invoice", mkRange("invoice"), []byte("501"), invAt, models.LifetimeSession)
					t1Own := mkFinalReviewBinMock("b1-t1", []byte("SELECT 1 FROM accounts WHERE id = 1\n"), []byte("T1"), baseTS.Add(6*time.Second), models.LifetimePerTest)

					pool := []*models.Mock{mOrder, mInv}
					names := []string{mOrder.Name, mInv.Name}

					mm := proxy.NewMockManager(nil, nil, logger)
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
					seedGenericPauseSchedule(mm, baseTS, []time.Duration{5 * time.Second, 25 * time.Second}, 5*time.Second)
					mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, baseTS.Add(time.Hour))
					mm.ServeExactTest("test-1", []*models.Mock{t1Own})
					mm.ServeExactPool("after-test-1", names)

					// Call 1: order -> 101.
					if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkRange("order")}, mm); err != nil || !ok || decodeGenericRespData(t, resp) != "101" {
						t.Fatalf("%s call 1 order: want 101, got ok=%v resp=%q err=%v", placement, ok, decodeGenericRespData(t, resp), err)
					}
					// Call 2: equal order repeat with data answer between tests -> MUST refuse
					// (never repeat data answer 101 and never steal invoice=501).
					if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkRange("order")}, mm); err != nil || ok {
						t.Fatalf("%s call 2 equal order repeat with data answer: want refused, got ok=%v resp=%q err=%v", placement, ok, decodeGenericRespData(t, resp), err)
					}
					// Call 3: invoice -> 501 (still unused and intact).
					if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkRange("invoice")}, mm); err != nil || !ok || decodeGenericRespData(t, resp) != "501" {
						t.Fatalf("%s call 3 invoice: want 501, got ok=%v resp=%q err=%v", placement, ok, decodeGenericRespData(t, resp), err)
					}
				})
			}
		})

		t.Run("between_tests_n_plus_1_write_then_select_new_uuid_answers_b3", func(t *testing.T) {
			mkBatch := func(sqlText string) []byte {
				var utf16 []byte
				for _, r := range sqlText {
					utf16 = append(utf16, byte(r), byte(r>>8))
				}
				return mkCand2TDSMultiPacket(0x01, utf16, 4096)
			}
			recID := "9f3c7e1a-4b2d-48e5-9c10-7a6b5d4e3f21"
			live1 := "e4a1b8c2-7d3f-49a6-8b5e-1c2d3e4f5a60"
			live2 := "7c9e6679-7425-40de-944b-e07fc1f90ae7"
			mkIns := func(id string) []byte {
				return mkBatch(fmt.Sprintf("EXEC sp_executesql N'INSERT INTO [dbo].[Jobs] ([Id], [State]) VALUES (@0, ''queued'')', N'@0 uniqueidentifier', @0 = '%s'", id))
			}
			mkSel := func(id string) []byte {
				return mkBatch(fmt.Sprintf("EXEC sp_executesql N'SELECT [Id], [State] FROM [dbo].[Jobs] WHERE [Id] = @0', N'@0 uniqueidentifier', @0 = '%s'", id))
			}
			for _, phase := range []string{"startup", "after_test_1"} {
				t.Run(phase, func(t *testing.T) {
					mIns := mkFinalReviewBinMock("b3-ins", mkIns(recID), []byte("OK"), baseTS.Add(1*time.Second), models.LifetimeSession)
					mSel := mkFinalReviewBinMock("b3-sel", mkSel(recID), []byte("JOB-ROW"), baseTS.Add(2*time.Second), models.LifetimeSession)
					t1Own := mkFinalReviewBinMock("b3-t1", []byte("SELECT id FROM accounts WHERE code = 'b3'\n"), []byte("T1"), baseTS.Add(10*time.Second), models.LifetimePerTest)

					pool := []*models.Mock{mIns, mSel}
					names := []string{mIns.Name, mSel.Name}

					mm := proxy.NewMockManager(nil, nil, logger)
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					seedGenericPauseSchedule(mm, baseTS, []time.Duration{8 * time.Second}, 5*time.Second)
					seedRecordedAllForTest(mm, append([]*models.Mock{t1Own}, pool...))
					mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, baseTS.Add(time.Hour))
					if phase == "startup" {
						mm.ServeExactPool(models.PoolKeyNone, names)
					} else {
						mm.ServeExactTest("test-1", []*models.Mock{t1Own})
						mm.ServeExactPool("after-test-1", names)
					}
					// Cycle 1: INSERT L1 binds R1->L1, SELECT L1 answers.
					if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkIns(live1)}, mm); err != nil || !ok {
						t.Fatalf("%s cycle 1 INSERT L1 failed: ok=%v err=%v", phase, ok, err)
					}
					if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkSel(live1)}, mm); err != nil || !ok || decodeGenericRespData(t, resp) != "JOB-ROW" {
						t.Fatalf("%s cycle 1 SELECT L1 failed: ok=%v resp=%q err=%v", phase, ok, decodeGenericRespData(t, resp), err)
					}
					// Cycle 2 (N+1): INSERT L2 repeats R1 (unbound), SELECT L2 MUST STILL ANSWER (not refused by R1->L1 forward binding!).
					if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkIns(live2)}, mm); err != nil || !ok {
						t.Fatalf("%s cycle 2 INSERT L2 failed: ok=%v err=%v", phase, ok, err)
					}
					if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkSel(live2)}, mm); err != nil || !ok || decodeGenericRespData(t, resp) != "JOB-ROW" {
						t.Fatalf("%s cycle 2 SELECT L2 (N+1) MUST answer, got ok=%v resp=%q err=%v", phase, ok, decodeGenericRespData(t, resp), err)
					}
				})
			}
		})

		t.Run("open_test_not_held_background_writes_obey_pause_guard_b2", func(t *testing.T) {
			mkBeat := func(worker string, ts time.Time) []byte {
				return []byte(fmt.Sprintf("PUBLISH more/beat {\"worker\":\"%s\",\"ts\":\"%s\"}\n", worker, ts.UTC().Format(time.RFC3339)))
			}
			// Pause 0 (before test-1) has 2 data-bearing beat recordings (IDs 1, 2);
			// Pause 1 (after test-1) has 2 data-bearing beat recordings (IDs 3, 4).
			p0a := mkFinalReviewBinMock("b2-p0-1", mkBeat("mailer", baseTS.Add(1*time.Second)), []byte(`{"n":1}`), baseTS.Add(1*time.Second), models.LifetimeSession)
			p0b := mkFinalReviewBinMock("b2-p0-2", mkBeat("mailer", baseTS.Add(2*time.Second)), []byte(`{"n":2}`), baseTS.Add(2*time.Second), models.LifetimeSession)
			p1a := mkFinalReviewBinMock("b2-p1-1", mkBeat("mailer", baseTS.Add(15*time.Second)), []byte(`{"n":3}`), baseTS.Add(15*time.Second), models.LifetimeSession)
			p1b := mkFinalReviewBinMock("b2-p1-2", mkBeat("mailer", baseTS.Add(16*time.Second)), []byte(`{"n":4}`), baseTS.Add(16*time.Second), models.LifetimeSession)
			t1Own := mkFinalReviewBinMock("b2-t1-own", []byte("SELECT id FROM accounts WHERE code = 'open-b2'\n"), []byte("T1"), baseTS.Add(7*time.Second), models.LifetimePerTest)

			pool := []*models.Mock{p0a, p0b, p1a, p1b}
			names := []string{p0a.Name, p0b.Name, p1a.Name, p1b.Name}

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			seedGenericPauseSchedule(mm, baseTS, []time.Duration{5 * time.Second, 25 * time.Second}, 5*time.Second)
			mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, baseTS.Add(time.Hour))
			mm.ServeExactWorker(names)
			// NOT-held mode: test-1 opens BEFORE Pause 0's background writes arrive!
			mm.ServeExactTest("test-1", []*models.Mock{t1Own})

			// Calls 1 & 2 serve Pause 0's own recordings 1 & 2 in order.
			for i, want := range []string{`{"n":1}`, `{"n":2}`} {
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkBeat("mailer", liveNow.Add(time.Duration(i)*time.Second))}, mm)
				if err != nil || !ok || decodeGenericRespData(t, resp) != want {
					t.Fatalf("NOT-held open-test beat #%d: want %s, got ok=%v resp=%q err=%v", i+1, want, ok, decodeGenericRespData(t, resp), err)
				}
			}
			// Call 3 (extra) MUST refuse (never repeat 1/2 and never steal Pause 1's 3/4!).
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkBeat("mailer", liveNow.Add(3*time.Second))}, mm); err == nil && ok {
				t.Fatalf("NOT-held open-test extra beat #3 MUST refuse, got %q", decodeGenericRespData(t, resp))
			}
		})

		t.Run("outside_pause_shape_key_and_exact_used_differential_q17", func(t *testing.T) {
			mkCmd := func(topic, worker, id string) []byte {
				return []byte(fmt.Sprintf("PUBLISH %s {\"worker\":\"%s\",\"id\":\"%s\"}\n", topic, worker, id))
			}
			// Two distinct shapes (topicA, topicB), 2 recordings each in Pause 0,
			// compared against an oracle run with only the target topic's recordings.
			runSeq := func(includeNoiseShape bool) (results []string) {
				a1 := mkFinalReviewBinMock("q17-a1", mkCmd("topicA", "w1", "11111111-1111-4111-8111-111111111101"), []byte("A1"), baseTS.Add(1*time.Second), models.LifetimeSession)
				a2 := mkFinalReviewBinMock("q17-a2", mkCmd("topicA", "w1", "11111111-1111-4111-8111-111111111102"), []byte("A2"), baseTS.Add(2*time.Second), models.LifetimeSession)
				pool := []*models.Mock{a1, a2}
				if includeNoiseShape {
					b1 := mkFinalReviewBinMock("q17-b1", mkCmd("topicB", "w1", "22222222-2222-4222-8222-222222222201"), []byte("B1"), baseTS.Add(3*time.Second), models.LifetimeSession)
					b2 := mkFinalReviewBinMock("q17-b2", mkCmd("topicB", "w2", "22222222-2222-4222-8222-222222222202"), []byte("B2"), baseTS.Add(4*time.Second), models.LifetimeSession)
					pool = append(pool, b1, b2)
				}
				names := make([]string, len(pool))
				for i, m := range pool {
					names[i] = m.Name
				}
				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, baseTS, []time.Duration{20 * time.Second}, 5*time.Second)
				seedRecordedAllForTest(mm, pool)
				mm.SetMocksWithWindow(nil, pool, models.BaseTime, baseTS.Add(time.Hour))
				mm.ServeExactPool(models.PoolKeyNone, names)

				calls := [][]byte{
					mkCmd("topicA", "w1", "11111111-1111-4111-8111-111111111101"), // exact a1 -> A1
					mkCmd("topicA", "w1", "11111111-1111-4111-8111-111111111101"), // equal UUID repeat -> stays A1 (never steals a2)
					mkCmd("topicA", "w1", "99999999-9999-4999-8999-999999999902"), // new UUID -> unused fitting a2 -> A2
					mkCmd("topicA", "w1", "99999999-9999-4999-8999-999999999903"), // exhausted -> refuse
					mkCmd("topicA", "w1", "11111111-1111-4111-8111-111111111101"), // equal repeat after exhausted -> A1
					mkCmd("topicA", "w2", "99999999-9999-4999-8999-999999999904"), // non-fitting worker -> refuse
				}
				for _, c := range calls {
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{c}, mm)
					if err != nil || !ok {
						results = append(results, "REFUSE")
					} else {
						results = append(results, decodeGenericRespData(t, resp))
					}
				}
				return results
			}
			gotWithNoise := runSeq(true)
			gotOracle := runSeq(false)
			want := []string{"A1", "A1", "A2", "REFUSE", "A1", "REFUSE"}
			for i := range want {
				if gotWithNoise[i] != want[i] || gotOracle[i] != want[i] {
					t.Fatalf("Q17 differential step %d: want=%s gotWithNoise=%v gotOracle=%v", i+1, want[i], gotWithNoise, gotOracle)
				}
			}
		})

		t.Run("q19_non_fitting_shape_sibling_never_served_silently", func(t *testing.T) {
			mkOrder := func(worker, status, id, ts string) []byte {
				return []byte(fmt.Sprintf("PUBLISH orders/create {\"worker\":\"%s\",\"status\":\"%s\",\"id\":\"%s\",\"ts\":\"%s\"}\n", worker, status, id, ts))
			}

			t.Run("between_tests_pause1_nonfit_workerB_not_served_when_pause2_workerA_fits", func(t *testing.T) {
				// Pause 1 has an UNUSED recording for worker-B (does NOT fit worker-A).
				// Pause 2 has an UNUSED recording for worker-A (fits dynamically).
				// Under approved shared cure 3e6973018e + FallbackReleased, Pause 1
				// worker-A answers with worker-A's own recording (orderId:201) WITHOUT
				// consuming Pause 2's recording and NEVER serving worker-B (orderId:101);
				// Pause 1 worker-B still gets 101 and Pause 2 worker-A still gets 201.
				p1WrongWorker := mkFinalReviewBinMock("q19-p1-workerB",
					mkOrder("worker-B", "PAID", "11111111-1111-4111-8111-111111111101", "2026-12-27T10:00:15Z"),
					[]byte(`{"orderId":101,"worker":"worker-B"}`), baseTS.Add(15*time.Second), models.LifetimeSession)
				p2RightWorker := mkFinalReviewBinMock("q19-p2-workerA",
					mkOrder("worker-A", "PAID", "11111111-1111-4111-8111-111111111102", "2026-12-27T10:00:35Z"),
					[]byte(`{"orderId":201,"worker":"worker-A"}`), baseTS.Add(35*time.Second), models.LifetimeSession)
				t1Own := mkFinalReviewBinMock("q19-t1-own-a", []byte("TEST1-OWN-Q19-A"), []byte("T1-OK"), baseTS.Add(5*time.Second), models.LifetimePerTest)
				t2Own := mkFinalReviewBinMock("q19-t2-own-a", []byte("TEST2-OWN-Q19-A"), []byte("T2-OK"), baseTS.Add(25*time.Second), models.LifetimePerTest)

				pool := []*models.Mock{p1WrongWorker, p2RightWorker}
				names := []string{p1WrongWorker.Name, p2RightWorker.Name}

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, baseTS, []time.Duration{5 * time.Second, 25 * time.Second}, 5*time.Second)
				mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, pool, models.BaseTime, baseTS.Add(time.Hour))
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactPool("after-test-1", names)

				live := mkOrder("worker-A", "PAID", "99999999-9999-4999-8999-999999999901", "2026-12-27T11:00:15Z")
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
				if err != nil || ok {
					t.Fatalf("Pause 1 worker-A has no unused data recording in Pause 1: want refused (never worker-B 101 or Pause 2 201), got ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
				}
				// Pause 1 worker-B MUST still get its own unused recording (101).
				liveB := mkOrder("worker-B", "PAID", "99999999-9999-4999-8999-999999999902", "2026-12-27T11:00:16Z")
				okB, respB, errB := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveB}, mm)
				if errB != nil || !okB || decodeGenericRespData(t, respB) != `{"orderId":101,"worker":"worker-B"}` {
					t.Fatalf("Q19: Pause 1 worker-B MUST still get orderId:101, got ok=%v resp=%q err=%v", okB, decodeGenericRespData(t, respB), errB)
				}
				// Pause 2 MUST still have p2RightWorker unused (not consumed by Pause 1).
				mm.ServeExactTest("test-2", []*models.Mock{t2Own})
				mm.ServeExactPool("after-test-2", names)
				liveA2 := mkOrder("worker-A", "PAID", "99999999-9999-4999-8999-999999999903", "2026-12-27T11:00:35Z")
				okA2, respA2, errA2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveA2}, mm)
				if errA2 != nil || !okA2 || decodeGenericRespData(t, respA2) != `{"orderId":201,"worker":"worker-A"}` {
					t.Fatalf("Q19: Pause 2 worker-A MUST still get orderId:201, got ok=%v resp=%q err=%v", okA2, decodeGenericRespData(t, respA2), errA2)
				}
			})

			t.Run("between_tests_pause1_earlier_nonfit_refunded_skipped_for_fitting_paid", func(t *testing.T) {
				// Pause 1 has an earlier non-fitting REFUNDED recording and a later
				// fitting PAID recording of the same shape. Live sends PAID: MUST serve
				// the fitting PAID recording (102), never the earlier non-fitting REFUNDED (101).
				p1Refund := mkFinalReviewBinMock("q19-p1-refund",
					mkOrder("worker-A", "REFUNDED", "11111111-1111-4111-8111-111111111111", "2026-12-27T10:00:14Z"),
					[]byte(`{"orderId":101,"status":"REFUNDED"}`), baseTS.Add(14*time.Second), models.LifetimeSession)
				p1Paid := mkFinalReviewBinMock("q19-p1-paid",
					mkOrder("worker-A", "PAID", "11111111-1111-4111-8111-111111111112", "2026-12-27T10:00:16Z"),
					[]byte(`{"orderId":102,"status":"PAID"}`), baseTS.Add(16*time.Second), models.LifetimeSession)
				t1Own := mkFinalReviewBinMock("q19-t1-own-b", []byte("TEST1-OWN-Q19-B"), []byte("T1-OK"), baseTS.Add(5*time.Second), models.LifetimePerTest)

				pool := []*models.Mock{p1Refund, p1Paid}
				names := []string{p1Refund.Name, p1Paid.Name}

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, baseTS, []time.Duration{5 * time.Second, 25 * time.Second}, 5*time.Second)
				mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, baseTS.Add(time.Hour))
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactPool("after-test-1", names)

				live := mkOrder("worker-A", "PAID", "99999999-9999-4999-8999-999999999912", "2026-12-27T11:00:16Z")
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
				if err != nil || !ok || decodeGenericRespData(t, resp) != `{"orderId":102,"status":"PAID"}` {
					t.Fatalf("Q19: Pause 1 fitting PAID must be served, not earlier non-fitting REFUNDED: ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
				}
			})

			t.Run("open_test_nonfit_sibling_in_shape_never_served_silently", func(t *testing.T) {
				// While test-1 is OPEN, a late background write arrives for status=PAID.
				// Pause 0 holds a USED PAID recording and an UNUSED non-fitting REFUNDED
				// recording of the same shape (with Jaccard > 0.4). With a test open, the
				// non-fitting REFUNDED sibling MUST be reported as used and refused.
				p0PaidUsed := mkFinalReviewBinMock("q19-open-p0-paid",
					mkOrder("worker-A", "PAID", "11111111-1111-4111-8111-111111111121", "2026-12-27T10:00:01Z"),
					[]byte(`{"orderId":301,"status":"PAID"}`), baseTS.Add(1*time.Second), models.LifetimeSession)
				p0RefundUnused := mkFinalReviewBinMock("q19-open-p0-refund",
					mkOrder("worker-A", "REFUNDED", "11111111-1111-4111-8111-111111111122", "2026-12-27T10:00:02Z"),
					[]byte(`{"orderId":302,"status":"REFUNDED"}`), baseTS.Add(2*time.Second), models.LifetimeSession)
				t1Own := mkFinalReviewBinMock("q19-t1-own-c", []byte("SELECT id, name FROM accounts WHERE account_code = 'acct-test-1'\n"), []byte("T1-OK"), baseTS.Add(10*time.Second), models.LifetimePerTest)

				pool := []*models.Mock{p0PaidUsed, p0RefundUnused}
				names := []string{p0PaidUsed.Name, p0RefundUnused.Name}

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, baseTS, []time.Duration{8 * time.Second, 25 * time.Second}, 5*time.Second)
				seedRecordedAllForTest(mm, append([]*models.Mock{t1Own}, pool...))
				mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, baseTS.Add(time.Hour))
				mm.ServeExactWorker(names)
				mm.ServeExactPool(models.PoolKeyNone, names)
				// Consume p0PaidUsed in Pause 0 first.
				firstPaid := mkOrder("worker-A", "PAID", "99999999-9999-4999-8999-999999999921", "2026-12-27T11:00:01Z")
				if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{firstPaid}, mm); err != nil || !ok || decodeGenericRespData(t, resp) != `{"orderId":301,"status":"PAID"}` {
					t.Fatalf("setup call 1 must consume p0PaidUsed: ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
				}
				// Now open test-1 and send a late background PAID write -> MUST NOT serve p0RefundUnused!
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				latePaid := mkOrder("worker-A", "PAID", "99999999-9999-4999-8999-999999999922", "2026-12-27T11:00:10Z")
				if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{latePaid}, mm); err == nil && ok {
					t.Fatalf("Q19: with test-1 open, non-fitting REFUNDED recording MUST NOT be served to PAID write, got %q", decodeGenericRespData(t, resp))
				}
			})

			t.Run("open_test_ok_heartbeat_two_workers_same_address_answered", func(t *testing.T) {
				// INBOX 13:51 #2: "ok" heartbeat, two workers, same address, test open = answered.
				mkHB := func(worker, ts string) []byte {
					return []byte(fmt.Sprintf("PUBLISH hb/cluster-nodes {\"worker\":\"%s\",\"ts\":\"%s\",\"state\":\"alive\"}\n", worker, ts))
				}
				hb1 := mkFinalReviewBinMock("hb-open-w1", mkHB("worker-alpha", "2026-12-27T10:00:01Z"), []byte("ok"), baseTS.Add(1*time.Second), models.LifetimeSession)
				hb2 := mkFinalReviewBinMock("hb-open-w2", mkHB("worker-bravo", "2026-12-27T10:00:02Z"), []byte("ok"), baseTS.Add(2*time.Second), models.LifetimeSession)
				t1Own := mkFinalReviewBinMock("hb-open-t1", []byte("SELECT id FROM accounts WHERE code = 'hb-open'\n"), []byte("T1"), baseTS.Add(10*time.Second), models.LifetimePerTest)

				pool := []*models.Mock{hb1, hb2}
				names := []string{hb1.Name, hb2.Name}

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, baseTS, []time.Duration{8 * time.Second, 25 * time.Second}, 5*time.Second)
				seedRecordedAllForTest(mm, append([]*models.Mock{t1Own}, pool...))
				mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, baseTS.Add(time.Hour))
				mm.ServeExactWorker(names)
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})

				// Worker 1 calls twice (2nd call after hb1 is used while worker-bravo's hb2 is unused),
				// then Worker 2 calls twice: all 4 open-test "ok" heartbeats MUST be answered.
				for i, tc := range []struct {
					worker string
					offset time.Duration
				}{
					{"worker-alpha", 0},
					{"worker-alpha", time.Second},
					{"worker-bravo", 2 * time.Second},
					{"worker-bravo", 3 * time.Second},
				} {
					if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkHB(tc.worker, liveNow.Add(tc.offset).UTC().Format(time.RFC3339))}, mm); err != nil || !ok || decodeGenericRespData(t, resp) != "ok" {
						t.Fatalf("open-test %s ok heartbeat #%d MUST answer: ok=%v resp=%q err=%v", tc.worker, i+1, ok, decodeGenericRespData(t, resp), err)
					}
				}
			})
		})
	})
}
