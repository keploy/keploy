package generic_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func mkMQTTQoS1Publish(topic, payload string, pktID uint16) []byte {
	remLen := 2 + len(topic) + 2 + len(payload)
	out := make([]byte, 0, 1+4+remLen)
	out = append(out, 0x32) // PUBLISH QoS 1
	x := remLen
	for {
		b := byte(x % 128)
		x /= 128
		if x > 0 {
			b |= 0x80
		}
		out = append(out, b)
		if x == 0 {
			break
		}
	}
	var tl [2]byte
	binary.BigEndian.PutUint16(tl[:], uint16(len(topic)))
	out = append(out, tl[:]...)
	out = append(out, topic...)
	var pid [2]byte
	binary.BigEndian.PutUint16(pid[:], pktID)
	out = append(out, pid[:]...)
	out = append(out, payload...)
	return out
}

func mkMQTTConnect(clientID string) []byte {
	var body []byte
	body = append(body, 0x00, 0x04, 'M', 'Q', 'T', 'T', 0x04, 0x02, 0x00, 0x3c)
	var cl [2]byte
	binary.BigEndian.PutUint16(cl[:], uint16(len(clientID)))
	body = append(body, cl[:]...)
	body = append(body, clientID...)
	out := []byte{0x10, byte(len(body))}
	return append(out, body...)
}

func mkGenericBinMock(name string, req, resp []byte, life models.Lifetime, filtered bool, ts time.Time, meta map[string]string) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Name:    name,
		Spec: models.MockSpec{
			Metadata:         meta,
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			GenericRequests: []models.Payload{{
				Origin: models.FromClient,
				Message: []models.OutputBinary{{
					Type: "binary",
					Data: base64.StdEncoding.EncodeToString(req),
				}},
			}},
			GenericResponses: []models.Payload{{
				Origin: models.FromServer,
				Message: []models.OutputBinary{{
					Type: "binary",
					Data: base64.StdEncoding.EncodeToString(resp),
				}},
			}},
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:   life,
			IsFiltered: filtered,
		},
	}
}

func mkGenericStrMock(name, req, resp string, life models.Lifetime, filtered bool, ts time.Time, meta map[string]string) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Name:    name,
		Spec: models.MockSpec{
			Metadata:         meta,
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			GenericRequests: []models.Payload{{
				Origin:  models.FromClient,
				Message: []models.OutputBinary{{Type: models.String, Data: req}},
			}},
			GenericResponses: []models.Payload{{
				Origin:  models.FromServer,
				Message: []models.OutputBinary{{Type: models.String, Data: resp}},
			}},
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:   life,
			IsFiltered: filtered,
		},
	}
}

// TestGeneric_OutsideWorkerStartupAndCrossZoneClock pins:
//  1. App-startup outside writes staged by replay's newExactPlan into
//     ServeExactWorker (while ServeExactPool holds only protocol-phase CONNECT
//     mocks): 10 outside MQTT QoS1 PUBLISH and STOMP SEND writes with changing
//     UUID+timestamp serve 10/10, calls 11..25 refuse 0/15, business-value
//     changes refuse 0/10, skipped-test in-window worker mocks stay refused,
//     and in-test mocks serve untouched once test-1 opens.
//  2. Cross-zone replay: BST (+01:00) -> GMT (+00:00) and IST (+05:30)
//     -> UTC (+00:00) keep recorded offsets intact without .UTC()/.In()
//     stripping so SameClockDistanceAcrossZones picks the right hour/day.
//  3. Outside-to-inside clock mismatch guard: single background recording with
//     mismatched timestamp or date refuses inside a test while matching or
//     identical historical dates still serve.
//  4. Bulk similar writes (200 and 1,000) stay fast via cached payload prep
//     and O(1) staged snapshots.
func TestGeneric_OutsideWorkerStartupAndCrossZoneClock(t *testing.T) {
	ctx := context.Background()

	t.Run("worker_scope_startup_writes_mqtt_qos1_and_stomp", func(t *testing.T) {
		recAt := time.Date(2026, 12, 25, 23, 30, 0, 0, time.UTC)
		liveNow := recAt.Add(30 * time.Minute)
		test1Start := recAt.Add(5 * time.Minute)
		test1End := recAt.Add(6 * time.Minute)
		skippedStart := recAt.Add(7 * time.Minute)
		skippedEnd := recAt.Add(8 * time.Minute)

		for _, proto := range []string{"mqtt_qos1", "stomp_send"} {
			t.Run(proto, func(t *testing.T) {
				var allMocks []*models.Mock
				var workerNames []string
				var poolNames []string
				var test1Mocks []*models.Mock

				mkWrite := func(id, tsStr, status string) []byte {
					body := fmt.Sprintf(`{"id":"%s","ts":"%s","status":"%s","tenant":"acme"}`, id, tsStr, status)
					if proto == "mqtt_qos1" {
						return mkMQTTQoS1Publish("events/startup", body, 1)
					}
					return []byte(fmt.Sprintf("SEND\ndestination:/queue/startup\nreceipt:r-1\ncontent-type:application/json\n\n%s\x00", body))
				}

				// 10 outside startup exchanges recorded BEFORE test-1:
				// CONNECT goes to pool (protocol phase); PUBLISH/SEND goes to
				// worker (newExactPlan puts non-test data-plane mocks in
				// derived.Worker, NOT in pool).
				for i := 0; i < 10; i++ {
					ts := recAt.Add(time.Duration(i) * time.Second)
					connMock := mkGenericBinMock(
						fmt.Sprintf("%s-conn-%02d", proto, i+1),
						mkMQTTConnect("boot-client"),
						[]byte{0x20, 0x02, 0x00, 0x00},
						models.LifetimeSession, false, ts,
						map[string]string{"type": "config"},
					)
					allMocks = append(allMocks, connMock)
					poolNames = append(poolNames, connMock.Name)

					id := fmt.Sprintf("%08d-1111-4111-8111-1111111111%02d", i+1, i+1)
					wReq := mkWrite(id, ts.Format(time.RFC3339), "PAID")
					wMock := mkGenericBinMock(
						fmt.Sprintf("%s-out-write-%02d", proto, i+1),
						wReq, []byte{0x40, 0x02, 0x00, 0x01},
						models.LifetimePerTest, false, ts.Add(10*time.Millisecond),
						map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
					)
					allMocks = append(allMocks, wMock)
					workerNames = append(workerNames, wMock.Name)
				}

				// 2 in-test writes owned by test-1 (inside test1Start..test1End).
				for i := 0; i < 2; i++ {
					ts := test1Start.Add(time.Duration(i+1) * time.Second)
					id := fmt.Sprintf("9999990%d-1111-4111-8111-111111111199", i+1)
					m := mkGenericBinMock(
						fmt.Sprintf("%s-test1-write-%02d", proto, i+1),
						mkWrite(id, ts.Format(time.RFC3339), "PAID"),
						[]byte{0x40, 0x02, 0x00, 0x01},
						models.LifetimePerTest, true, ts,
						map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
					)
					allMocks = append(allMocks, m)
					test1Mocks = append(test1Mocks, m)
				}

				// 1 skipped-test mock staged via ServeExactWorkerSkipped inside
				// skippedStart..skippedEnd: MUST remain refused outside a test.
				skippedTS := skippedStart.Add(5 * time.Second)
				skippedMock := mkGenericBinMock(
					proto+"-skipped-in-window",
					mkWrite("88888888-1111-4111-8111-111111111188", skippedTS.Format(time.RFC3339), "PAID"),
					[]byte{0x40, 0x02, 0x00, 0x01},
					models.LifetimePerTest, false, skippedTS,
					map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				)
				allMocks = append(allMocks, skippedMock)
				workerWithSkipped := append(append([]string(nil), workerNames...), skippedMock.Name)

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "test-1", Start: test1Start, End: test1End},
					{TestCase: "test-skipped", Start: skippedStart, End: skippedEnd},
				})
				mm.SetMocksWithWindow(nil, allMocks, models.BaseTime, skippedEnd.Add(time.Minute))
				mm.ServeExactWorkerSkipped(workerWithSkipped, []string{skippedMock.Name})
				mm.ServeExactPool(models.PoolKeyNone, poolNames)

				// 1. Business change (PAID -> REFUNDED) MUST refuse 0/10 without
				// consuming any startup worker mock.
				for i := 0; i < 10; i++ {
					bizID := fmt.Sprintf("aaaaaaaa-2222-4222-8222-2222222222%02d", i+1)
					live := mkWrite(bizID, liveNow.Add(time.Duration(i)*time.Second).Format(time.RFC3339), "REFUNDED")
					if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm); err == nil && ok {
						t.Fatalf("%s biz_chg call %d/10 MUST refuse, got resp=%v", proto, i+1, resp)
					}
				}

				// 2. Dynamic-only startup writes 1..10 MUST serve 10/10.
				for i := 0; i < 10; i++ {
					liveID := fmt.Sprintf("bbbbbbbb-2222-4222-8222-2222222222%02d", i+1)
					live := mkWrite(liveID, liveNow.Add(time.Duration(i)*time.Second).Format(time.RFC3339), "PAID")
					if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm); err != nil || !ok {
						t.Fatalf("%s outside_1_10 call %d/10 MUST serve unused startup worker mock: ok=%v err=%v", proto, i+1, ok, err)
					}
				}

				// 3. Calls 11..25 MUST refuse 0/15 (all 10 startup mocks spent;
				// neither test-1's mocks nor skipped-in-window may be stolen).
				for i := 10; i < 25; i++ {
					liveID := fmt.Sprintf("cccccccc-2222-4222-8222-2222222222%02d", i+1)
					live := mkWrite(liveID, liveNow.Add(time.Duration(i)*time.Second).Format(time.RFC3339), "PAID")
					if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm); err == nil && ok {
						t.Fatalf("%s outside_11_25 call %d/25 MUST refuse, got resp=%v", proto, i+1, resp)
					}
				}

				// 4. Open test-1: both in-test mocks must still be untouched and serve 2/2.
				mm.SetMocksWithWindow(test1Mocks, nil, test1Start, test1End)
				mm.ServeExactTest("test-1", test1Mocks)
				for i := 0; i < 2; i++ {
					liveID := fmt.Sprintf("dddddddd-3333-4333-8333-3333333333%02d", i+1)
					live := mkWrite(liveID, liveNow.Add(time.Duration(i)*time.Second).Format(time.RFC3339), "PAID")
					if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm); err != nil || !ok {
						t.Fatalf("%s test-1 call %d/2 MUST serve untouched own mock: ok=%v err=%v", proto, i+1, ok, err)
					}
				}
			})
		}
	})

	t.Run("cross_zone_bst_to_gmt_preserves_recorded_offset", func(t *testing.T) {
		bst := time.FixedZone("BST", 1*3600)
		gmt := time.FixedZone("GMT", 0)
		recAt := time.Date(2026, 7, 15, 15, 20, 0, 0, bst)    // 15:20+01:00 (14:20Z)
		liveNow := time.Date(2026, 12, 26, 12, 50, 0, 0, gmt) // 12:50+00:00

		// mWrongHour has hour=14 (1h behind BST 15:20, though equal to UTC 14:20);
		// mRightHour has hour=15 (0h from BST 15:20 local clock!).
		// Wait: live asks hour=12 at 12:50+00:00 (0h from GMT local clock AND UTC).
		// To isolate BST (+01:00) local->local pairing from UTC->UTC, record two
		// mocks where ONLY the +01:00 local hour matches live local hour:
		//   recAt   = 2026-07-15 15:20+01:00 (UTC=14:20)
		//   liveNow = 2026-12-26 12:50+00:00 (GMT=12:50)
		//   recVal  = "metrics/hour=15" (15 in BST = current local hour; +1h in UTC!)
		//   liveVal = "metrics/hour=12" (12 in GMT = current local hour; 0h in UTC!)
		// Without preserving recAt's +01:00 offset, normalizing recAt to GMT
		// turns 15:20+01:00 into 14:20+00:00 so hour=15 looks +1h away and loses!
		mWrong := mkGenericStrMock("bst-wrong", "GET metrics/hour=13", "ans-wrong", models.LifetimePerTest, true, recAt, nil)
		mRight := mkGenericStrMock("bst-right", "GET metrics/hour=15", "ans-right", models.LifetimePerTest, true, recAt.Add(time.Second), nil)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow([]*models.Mock{mWrong, mRight}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mm.ServeExactTest("T-bst-gmt", []*models.Mock{mWrong, mRight})

		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("GET metrics/hour=12")}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ans-right" {
			got := ""
			if len(resp) > 0 && len(resp[0].Message) > 0 {
				got = resp[0].Message[0].Data
			}
			t.Fatalf("BST(+01:00)->GMT(+00:00) hour=15->hour=12: ok=%v got=%q err=%v, want ans-right", ok, got, err)
		}
	})

	t.Run("cross_zone_ist_to_utc_preserves_recorded_offset", func(t *testing.T) {
		ist := time.FixedZone("IST", 5*3600+30*60)
		// Recorded in IST at 2026-12-25 02:00+05:30 (= 2026-12-24 20:30Z):
		//   IST local date is 2026-12-25 (0d), while UTC date is 2026-12-24!
		// Replayed in UTC at 2026-12-26 10:00Z:
		//   UTC date is 2026-12-26 (0d).
		// With recAt's +05:30 offset preserved, 2026-12-25 -> 2026-12-26 is 0d->0d
		// (SameClockDistanceAcrossZones Pair 4: rec local -> live UTC) and MUST
		// beat the UTC-date recording 2026-12-24 -> 2026-12-26 (+1d in UTC, +1d in IST?
		// No: 2026-12-24 in IST is -1d, so for live=2026-12-26 (0d), 2026-12-25 (0d in IST)
		// MUST match when rec=2026-12-23 (-2d in IST, -1d in UTC) is the alternative!).
		recAt := time.Date(2026, 12, 25, 2, 0, 0, 0, ist) // 2026-12-24T20:30:00Z
		liveNow := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

		mPrev := mkGenericStrMock("ist-minus1", "GET report-2026-12-23", "ans-prev", models.LifetimePerTest, true, recAt, nil)
		mTodayIST := mkGenericStrMock("ist-today", "GET report-2026-12-25", "ans-today-ist", models.LifetimePerTest, true, recAt.Add(time.Second), nil)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow([]*models.Mock{mPrev, mTodayIST}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mm.ServeExactTest("T-ist-utc", []*models.Mock{mPrev, mTodayIST})

		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("GET report-2026-12-26")}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ans-today-ist" {
			got := ""
			if len(resp) > 0 && len(resp[0].Message) > 0 {
				got = resp[0].Message[0].Data
			}
			t.Fatalf("IST(+05:30)->UTC report-2026-12-25->2026-12-26: ok=%v got=%q err=%v, want ans-today-ist", ok, got, err)
		}
	})

	t.Run("outside_to_inside_single_bg_clock_mismatch_refused", func(t *testing.T) {
		recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		liveNow := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

		// (a) Single outside/background recording with full ISO timestamp (0h from recAt):
		// inside a test, asking -1h (2026-12-26T09:00:00Z) MUST REFUSE even when
		// VerdictAppMinted and only 1 outside recording exists; asking 0h MUST SERVE.
		mBgTS := mkGenericStrMock("bg-single-ts",
			`{"op":"poll","since":"2026-12-25T10:00:00Z","tenant":"acme"}`,
			"ans-bg-ts", models.LifetimeSession, false, recAt, nil)
		mmTS := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmTS.Close)
		mmTS.SetExactMatching(true)
		mmTS.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmTS.SetMocksWithWindow(nil, []*models.Mock{mBgTS}, models.BaseTime, liveNow.Add(time.Hour))
		mmTS.ServeExactBackground(models.RecordedWithS12Routing, []string{mBgTS.Name}, nil)
		mmTS.ServeExactTest("T-bg-ts", nil)

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"poll","since":"2026-12-26T09:00:00Z","tenant":"acme"}`)}, mmTS); err == nil && ok {
			t.Fatalf("single bg recording with mismatched timestamp distance (-1h vs 0h) MUST refuse inside test, got=%v", resp)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"poll","since":"2026-12-26T10:00:00Z","tenant":"acme"}`)}, mmTS); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ans-bg-ts" {
			t.Fatalf("single bg recording with matching timestamp distance (0h vs 0h) MUST serve, ok=%v resp=%v err=%v", ok, resp, err)
		}

		// (b) Single outside/background recording with bare calendar date (0d from recAt):
		// inside a test, asking tomorrow (+1d: 2026-12-27) MUST REFUSE; asking today (2026-12-26) MUST SERVE.
		mBgDate := mkGenericStrMock("bg-single-date",
			"GET ledger:2026-12-25",
			"ans-bg-date", models.LifetimeSession, false, recAt, nil)
		mmDate := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmDate.Close)
		mmDate.SetExactMatching(true)
		mmDate.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmDate.SetMocksWithWindow(nil, []*models.Mock{mBgDate}, models.BaseTime, liveNow.Add(time.Hour))
		mmDate.ServeExactBackground(models.RecordedWithS12Routing, []string{mBgDate.Name}, nil)
		mmDate.ServeExactTest("T-bg-date", nil)

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("GET ledger:2026-12-27")}, mmDate); err == nil && ok {
			t.Fatalf("single bg recording with mismatched date distance (+1d vs 0d) MUST refuse inside test, got=%v", resp)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("GET ledger:2026-12-26")}, mmDate); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ans-bg-date" {
			t.Fatalf("single bg recording with matching date distance (0d vs 0d) MUST serve, ok=%v resp=%v err=%v", ok, resp, err)
		}

		// (c) Identical historical date ("since":"2020-01-01") with only a changing
		// UUID MUST NOT be falsely refused by the outside-to-inside clock guard.
		mBgFixed := mkGenericStrMock("bg-fixed-date-uuid",
			`{"op":"poll","since":"2020-01-01","req_id":"11111111-1111-4111-8111-111111111111","tenant":"acme"}`,
			"ans-bg-fixed", models.LifetimeSession, false, recAt, nil)
		mmFixed := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmFixed.Close)
		mmFixed.SetExactMatching(true)
		mmFixed.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmFixed.SetMocksWithWindow(nil, []*models.Mock{mBgFixed}, models.BaseTime, liveNow.Add(time.Hour))
		mmFixed.ServeExactBackground(models.RecordedWithS12Routing, []string{mBgFixed.Name}, nil)
		mmFixed.ServeExactTest("T-bg-fixed", nil)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"poll","since":"2020-01-01","req_id":"22222222-2222-4222-8222-222222222222","tenant":"acme"}`)}, mmFixed); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ans-bg-fixed" {
			t.Fatalf("identical historical date + changing UUID MUST serve, ok=%v resp=%v err=%v", ok, resp, err)
		}

		// (d) Capture-lagged background poller (25s behind recAt, within the 5m
		// OutsideToInsideClockMismatch tolerance) MUST still serve.
		recAtLag := time.Date(2026, 12, 25, 10, 0, 45, 0, time.UTC)
		mBgLag := mkGenericStrMock("bg-lag-ts",
			`{"op":"poll","since":"2026-12-25T10:00:20Z","tenant":"acme"}`,
			"ans-bg-lag", models.LifetimeSession, false, recAtLag, nil)
		mmLag := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmLag.Close)
		mmLag.SetExactMatching(true)
		mmLag.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmLag.SetMocksWithWindow(nil, []*models.Mock{mBgLag}, models.BaseTime, liveNow.Add(time.Hour))
		mmLag.ServeExactBackground(models.RecordedWithS12Routing, []string{mBgLag.Name}, nil)
		mmLag.ServeExactTest("T-bg-lag", nil)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"poll","since":"2026-12-26T10:00:00Z","tenant":"acme"}`)}, mmLag); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ans-bg-lag" {
			t.Fatalf("25s capture-lag background poller MUST stay served, ok=%v resp=%v err=%v", ok, resp, err)
		}

		// (e) Inbound test request naming today's date (2026-12-26) when only
		// yesterday (2026-12-25) was recorded outside a test MUST stay refused
		// via OutsideToInsideClockMismatchWithOptions (inbound-day guard).
		mBgInb := mkGenericStrMock("bg-other-day-inb",
			"GET ledger:2026-12-25",
			"ans-bg-other-day", models.LifetimeSession, false, recAt, nil)
		mmInb := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmInb.Close)
		mmInb.SetExactMatching(true)
		mmInb.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmInb.SetMocksWithWindow(nil, []*models.Mock{mBgInb}, models.BaseTime, liveNow.Add(time.Hour))
		mmInb.ServeExactBackground(models.RecordedWithS12Routing, []string{mBgInb.Name}, nil)
		mmInb.ServeExactTest("T-bg-inb-day", nil)
		ksInbDay := dynamicval.NewKnownSet()
		ksInbDay.AddInbound("2026-12-26")
		ksInbDay.Freeze()
		mmInb.SetInboundOrigin(ksInbDay, false)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("GET ledger:2026-12-26")}, mmInb); err == nil && ok {
			t.Fatalf("outside recording from another day when test inbound names 2026-12-26 MUST stay refused, got=%v", resp)
		}

		// (f) Cross-zone business date known from the open test's inbound
		// request MUST NOT be overridden by sameCrossZoneClock.
		bst := time.FixedZone("BST", 3600)
		gmt := time.FixedZone("GMT", 0)
		recBST := time.Date(2026, 7, 15, 15, 0, 0, 0, bst)
		liveGMT := time.Date(2026, 12, 26, 12, 0, 0, 0, gmt)
		mKnownDate := mkGenericStrMock("own-known-date",
			`{"op":"report","date":"2026-07-14"}`,
			"ans-known-date", models.LifetimePerTest, true, recBST, nil)
		mmKnown := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmKnown.Close)
		mmKnown.SetExactMatching(true)
		mmKnown.SetAppClock(func(time.Time) (time.Time, bool) { return liveGMT, true })
		mmKnown.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			cp := mKnownDate.DeepCopy()
			visit(cp.Name, func() (*models.Mock, error) { return cp, nil })
			return nil
		})
		mmKnown.SetMocksWithWindow([]*models.Mock{mKnownDate}, nil, recBST.Add(-time.Minute), recBST.Add(time.Minute))
		mmKnown.ServeExactTest("T-known-date", []*models.Mock{mKnownDate})
		ksKnown := dynamicval.NewKnownSet()
		ksKnown.AddInboundFieldValue("date", "2026-07-14")
		ksKnown.Freeze()
		mmKnown.SetInboundOrigin(ksKnown, false)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"report","date":"2026-12-25"}`)}, mmKnown); err == nil && ok {
			t.Fatalf("inbound-known cross-zone date shifted by app MUST stay refused, got=%v", resp)
		}
	})

	t.Run("bulk_200_and_1000_similar_writes_stay_fast", func(t *testing.T) {
		recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		liveNow := recAt.Add(time.Hour)
		for _, tc := range []struct {
			name        string
			n           int
			changeProse bool
		}{
			{"dyn_only_n200", 200, false},
			{"dyn_only_n1000", 1000, false},
			{"logline_prose_n200", 200, true},
			{"logline_prose_n1000", 1000, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mocks := make([]*models.Mock, tc.n)
				for i := 0; i < tc.n; i++ {
					id := fmt.Sprintf("%08d-1111-4111-8111-11111111%04d", i+1, i+1)
					note := fmt.Sprintf("bulk log line for item %d processed cleanly during recorded run", i+1)
					body := fmt.Sprintf(`{"id":"%s","ts":"%s","seq":%d,"note":"%s"}`,
						id, recAt.Add(time.Duration(i)*time.Millisecond).Format(time.RFC3339Nano), i+1, note)
					mocks[i] = mkGenericBinMock(fmt.Sprintf("bulk-%04d", i+1),
						mkMQTTQoS1Publish("events/bulk", body, uint16(i+1)),
						[]byte{0x40, 0x02, byte((i + 1) >> 8), byte(i + 1)},
						models.LifetimePerTest, true, recAt.Add(time.Duration(i)*time.Millisecond), nil)
				}
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range mocks {
						cp := m.DeepCopy()
						if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
							break
						}
					}
					return nil
				})
				mm.SetMocksWithWindow(mocks, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
				mm.ServeExactTest("T-bulk-"+tc.name, mocks)
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)

				start := time.Now()
				for i := 0; i < tc.n; i++ {
					liveID := fmt.Sprintf("%08d-2222-4222-8222-22222222%04d", i+1, i+1)
					note := fmt.Sprintf("bulk log line for item %d processed cleanly during recorded run", i+1)
					if tc.changeProse {
						note = fmt.Sprintf("fresh replay narrative entry number %d written after worker restart", i+1)
					}
					body := fmt.Sprintf(`{"id":"%s","ts":"%s","seq":%d,"note":"%s"}`,
						liveID, liveNow.Add(time.Duration(i)*time.Millisecond).Format(time.RFC3339Nano), i+1, note)
					live := mkMQTTQoS1Publish("events/bulk", body, uint16(i+1))
					if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm); err != nil || !ok {
						t.Fatalf("bulk %s call %d/%d failed: ok=%v err=%v", tc.name, i+1, tc.n, ok, err)
					}
				}
				elapsed := time.Since(start)
				stgGen, hasStgGen := integrations.StagingGenerationOf(mm, models.GENERIC)
				stgEp, hasStgEp := integrations.StagingEpochOf(mm)
				t.Logf("bulk similar writes %s elapsed=%v (%.3f ms/call) stgGen=%d(%v) stgEp=%d(%v)", tc.name, elapsed, float64(elapsed.Microseconds())/float64(tc.n)/1000.0, stgGen, hasStgGen, stgEp, hasStgEp)
				// Allow 30s ceiling to accommodate Go -race instrumentation on
				// busy runners while still catching O(N^2) regressions cleanly.
				if elapsed > 30*time.Second {
					t.Fatalf("bulk similar writes %s took %v (>30s budget)", tc.name, elapsed)
				}
			})
		}
	})
}

type elsewhereRevWrapDB struct {
	*proxy.MockManager
}

func (w *elsewhereRevWrapDB) OutsidePoolRevision(models.Kind) uint64 {
	return integrations.ElsewhereGeneration
}

func TestGeneric_MockReplaySessionExactOnlyAndStoreViewKept(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	mkMock := func(name string, req []byte, resp []byte) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				ResTimestampMock: recAt.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: string(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: string(resp)}}}},
			},
		}
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		return m
	}

	setup := func(t *testing.T, mocks []*models.Mock, mockReplay bool) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetMockReplaySession(mockReplay)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow(mocks, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mm.ServeExactTest("T-mr", mocks)
		return mm
	}

	t.Run("exact_matches_while_app_minted_binary_and_clock_refuse_under_mock_replay", func(t *testing.T) {
		recJSON := []byte(`{"id":"11111111-1111-4111-8111-111111111111","ts":"2026-07-14T12:00:00Z","val":"alpha-1"}`)
		liveExact := []byte(`{"id":"11111111-1111-4111-8111-111111111111","ts":"2026-07-14T12:00:00Z","val":"alpha-1"}`)
		liveUUID := []byte(`{"id":"22222222-2222-4222-8222-222222222222","ts":"2026-07-14T12:00:00Z","val":"alpha-1"}`)
		liveClock := []byte(`{"id":"11111111-1111-4111-8111-111111111111","ts":"2026-12-26T12:00:00Z","val":"alpha-1"}`)

		// 1. Control: exact byte-for-byte matches under MockReplaySession=true.
		mmExact := setup(t, []*models.Mock{mkMock("m-exact", recJSON, []byte("OK"))}, true)
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveExact}, mmExact); err != nil || !ok {
			t.Fatalf("mock replay exact byte-for-byte call must match: ok=%v err=%v", ok, err)
		}

		// 2. App-minted UUID differs: refused under MockReplaySession=true, served when false.
		mmUUIDOff := setup(t, []*models.Mock{mkMock("m-uuid-off", recJSON, []byte("OK"))}, false)
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveUUID}, mmUUIDOff); err != nil || !ok {
			t.Fatalf("normal replay UUID diff must serve: ok=%v err=%v", ok, err)
		}
		mmUUIDOn := setup(t, []*models.Mock{mkMock("m-uuid-on", recJSON, []byte("OK"))}, true)
		if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveUUID}, mmUUIDOn); ok {
			t.Fatalf("mock replay must refuse differing UUID (no app-minted acceptance)")
		}

		// 3. Clock shift differs: refused under MockReplaySession=true, served when false.
		mmClockOff := setup(t, []*models.Mock{mkMock("m-clk-off", recJSON, []byte("OK"))}, false)
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveClock}, mmClockOff); err != nil || !ok {
			t.Fatalf("normal replay clock shift must serve: ok=%v err=%v", ok, err)
		}
		mmClockOn := setup(t, []*models.Mock{mkMock("m-clk-on", recJSON, []byte("OK"))}, true)
		if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveClock}, mmClockOn); ok {
			t.Fatalf("mock replay must refuse clock-shifted timestamp")
		}

		// 4. Differing PNG binary object payload (matchBinaryObjectPayload):
		// refused under MockReplaySession=true, served as Unclear when false.
		pngRec := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x01, 0x02, 0x03}
		pngLive := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x09, 0x08, 0x07}
		mkBinMock := func(name string, raw []byte) *models.Mock {
			m := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.GENERIC,
				Name:    name,
				Spec: models.MockSpec{
					ReqTimestampMock: recAt,
					ResTimestampMock: recAt.Add(time.Millisecond),
					GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(raw)}}}},
					GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "OK"}}}},
				},
			}
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			return m
		}
		mmBinOff := setup(t, []*models.Mock{mkBinMock("m-png-off", pngRec)}, false)
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{pngLive}, mmBinOff); err != nil || !ok {
			t.Fatalf("normal replay differing PNG binary object must serve: ok=%v err=%v", ok, err)
		}
		mmBinOn := setup(t, []*models.Mock{mkBinMock("m-png-on", pngRec)}, true)
		if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{pngLive}, mmBinOn); ok {
			t.Fatalf("mock replay must refuse differing PNG binary object (no unclear acceptance)")
		}
	})

	t.Run("non_kept_store_view_never_leaks_cached_snapshot_across_tests", func(t *testing.T) {
		m1 := mkMock("m-t1", []byte("GET key-shared\r\n"), []byte("ans-test-1"))
		m2 := mkMock("m-t2", []byte("GET key-shared\r\n"), []byte("ans-test-2"))
		mm := setup(t, []*models.Mock{m1}, false)
		wrapped := &elsewhereRevWrapDB{MockManager: mm}

		ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("GET key-shared\r\n")}, wrapped)
		if err1 != nil || !ok1 || len(resp1) == 0 || resp1[0].Message[0].Data != "ans-test-1" {
			t.Fatalf("test 1 expected ans-test-1, got ok=%v resp=%+v err=%v", ok1, resp1, err1)
		}
		// Swap test view to m2 without advancing StagingGeneration if a scoped view
		// kept a flat generation: OutsidePoolRevision=ElsewhereGeneration must bypass
		// stagedSnaps so Test 2 never receives Test 1's cached answer.
		mm.SetMocksWithWindow([]*models.Mock{m2}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mm.ServeExactTest("T-mr-2", []*models.Mock{m2})
		ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("GET key-shared\r\n")}, wrapped)
		if err2 != nil || !ok2 || len(resp2) == 0 || resp2[0].Message[0].Data != "ans-test-2" {
			t.Fatalf("test 2 expected ans-test-2 (no cross-test cache leak), got ok=%v resp=%+v err=%v", ok2, resp2, err2)
		}
	})
}

func appendCHVarint(dst []byte, v uint64) []byte {
	var tmp [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(tmp[:], v)
	return append(dst, tmp[:n]...)
}

func appendCHString(dst []byte, s string) []byte {
	dst = appendCHVarint(dst, uint64(len(s)))
	return append(dst, s...)
}

func mkClickHouseHello(clientName, db, user, pass string) []byte {
	var b []byte
	b = append(b, 0x00) // Client::Hello
	b = appendCHString(b, clientName)
	b = appendCHVarint(b, 2)
	b = appendCHVarint(b, 30)
	b = appendCHVarint(b, 54460)
	b = appendCHString(b, db)
	b = appendCHString(b, user)
	b = appendCHString(b, pass)
	return b
}

func mkClickHouseQuery(queryID, initUser, initAddr, osUser, host, clientName, sql string) []byte {
	var b []byte
	b = append(b, 0x01) // Client::Query
	b = appendCHString(b, queryID)
	b = append(b, 0x01) // INITIAL_QUERY
	b = appendCHString(b, initUser)
	b = appendCHString(b, queryID)
	b = appendCHString(b, initAddr)
	var ts [8]byte
	binary.LittleEndian.PutUint64(ts[:], 1735171200000000)
	b = append(b, ts[:]...)
	b = append(b, 0x01) // TCP interface
	b = appendCHString(b, osUser)
	b = appendCHString(b, host)
	b = appendCHString(b, clientName)
	b = appendCHVarint(b, 2)
	b = appendCHVarint(b, 30)
	b = appendCHVarint(b, 54460)
	b = appendCHString(b, "") // quota_key
	b = appendCHVarint(b, 0)  // distributed_depth
	b = appendCHVarint(b, 1)  // version_patch
	b = append(b, 0x00)       // opentelemetry = off
	b = appendCHVarint(b, 0)  // collaborate_with_initiator
	b = appendCHVarint(b, 0)  // count_participating_replicas
	b = appendCHVarint(b, 0)  // number_of_current_replica
	b = appendCHString(b, "") // empty settings terminator
	b = appendCHString(b, "") // interserver_secret
	b = appendCHVarint(b, 2)  // stage = Complete
	b = appendCHVarint(b, 0)  // compression = disabled
	b = appendCHString(b, sql)
	return b
}

func TestGeneric_OutsideWriteShapeNeverLogsSecretsOrTopics(t *testing.T) {
	compactJSON := []byte(`{"op":"insert","email":"alice@acme.example","token":"sk_live_SECRET999"}`)
	if got := generic.GenericOutsideWriteShapeForTest([][]byte{compactJSON}); got != "json" {
		t.Fatalf("compact JSON shape = %q, want %q", got, "json")
	}
	mqttFrame := mkMQTTQoS1Publish("customers/acme-9912/orders/secret-sku", `{"qty":1}`, 1)
	if got := generic.GenericOutsideWriteShapeForTest([][]byte{mqttFrame}); got != "mqtt:publish" {
		t.Fatalf("MQTT shape = %q, want %q", got, "mqtt:publish")
	}
	stompFrame := []byte("SEND\ndestination:/queue/tenant-secret-42/payments\ncontent-type:application/json\n\n{\"amt\":50}\x00")
	if got := generic.GenericOutsideWriteShapeForTest([][]byte{stompFrame}); got != "stomp:send" {
		t.Fatalf("STOMP shape = %q, want %q", got, "stomp:send")
	}
	plainSQL := []byte("INSERT INTO secrets(tok) VALUES('topsecret')")
	if got := generic.GenericOutsideWriteShapeForTest([][]byte{plainSQL}); got != "text:insert" {
		t.Fatalf("SQL insert shape = %q, want %q", got, "text:insert")
	}
	unrecognized := []byte("my_secret_token_without_spaces")
	if got := generic.GenericOutsideWriteShapeForTest([][]byte{unrecognized}); got != "text" {
		t.Fatalf("unrecognized text shape = %q, want %q", got, "text")
	}
}

func TestGeneric_WorkLimitFailsClosedAndStillServesExactEqual(t *testing.T) {
	restore := generic.SetGenericDynamicTotalNodesLimitForTest(2)
	defer restore()

	ctx := context.Background()
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	mkStr := func(name, req, resp string) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				ResTimestampMock: recAt.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: req}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
			},
		}
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		return m
	}

	t.Run("unmatched_call_past_work_limit_refuses_instead_of_serving_unexamined_mock", func(t *testing.T) {
		m1 := mkStr("wl-1", `{"a":1,"b":2,"c":3,"d":4}`, "ans-1")
		m2 := mkStr("wl-2", `{"a":9,"b":8,"c":7,"d":6}`, "ans-2")
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{m1, m2}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mm.SetExactMatching(true)
		mm.ServeExactTest("T-wl-refuse", []*models.Mock{m1, m2})

		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"a":100,"b":200,"c":300,"d":400}`)}, mm)
		if err != nil || ok || len(resp) > 0 {
			t.Fatalf("must fail closed past work limit, got ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})

	t.Run("exact_equal_recording_past_work_limit_still_serves", func(t *testing.T) {
		m1 := mkStr("wl-eq-1", `{"a":1,"b":2,"c":3,"d":4}`, "ans-1")
		m2 := mkStr("wl-eq-2", `{"a":10,"b":20,"c":30,"d":40}`, "ans-2")
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{m1, m2}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mm.SetExactMatching(true)
		mm.ServeExactTest("T-wl-eq", []*models.Mock{m1, m2})

		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"a":10,"b":20,"c":30,"d":40}`)}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ans-2" {
			t.Fatalf("exact equal recording past work limit must serve ans-2, got ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})
}

func TestGeneric_SkippedWorkerMockVetoedFromOutsideWrites(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	pubRec := mkMQTTQoS1Publish("orders/events", `{"id":"11111111-1111-4111-8111-111111111111","status":"paid"}`, 1)
	pubLive := mkMQTTQoS1Publish("orders/events", `{"id":"22222222-2222-4222-8222-222222222222","status":"paid"}`, 2)
	skippedMock := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Name:    "skipped-test-mqtt-write",
		Spec: models.MockSpec{
			GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(pubRec)}}}},
			GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "PUBACK"}}}},
		},
	}
	skippedMock.TestModeInfo.Lifetime = models.LifetimePerTest

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetMocksWithWindow(nil, []*models.Mock{skippedMock}, recAt.Add(-time.Hour), recAt.Add(time.Hour))
	mm.SetExactMatching(true)
	mm.ServeExactWorkerSkipped([]string{skippedMock.Name}, []string{skippedMock.Name})
	mm.ServeExactPool(models.PoolKeyNone, nil)

	if mm.IsWorkerScopeMock(skippedMock.Name) {
		t.Fatalf("IsWorkerScopeMock must be false for ServeExactWorkerSkipped mock")
	}
	ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{pubLive}, mm)
	if err != nil || ok || len(resp) > 0 {
		t.Fatalf("outside changed write must NOT consume skipped-test mock, got ok=%v resp=%+v err=%v", ok, resp, err)
	}
}

func TestGeneric_ClickHouseNativeReadsAndClientMetadata(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	mkBin := func(name string, raw []byte, resp string, at time.Time) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(raw)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
			},
		}
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		return m
	}

	t.Run("select_recorded_twice_called_thrice_returns_1_2_2", func(t *testing.T) {
		q := mkClickHouseQuery("qid-1", "default", "0.0.0.0:0", "john", "johns-macbook-pro", "clickhouse-go", "SELECT id, total FROM orders WHERE region = 'us-east' LIMIT 10")
		m1 := mkBin("ch-sel-1", q, "rows-1", recAt)
		m2 := mkBin("ch-sel-2", q, "rows-2", recAt.Add(time.Second))
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{m1, m2}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mm.SetExactMatching(true)
		mm.ServeExactTest("T-ch-sel", []*models.Mock{m1, m2})

		wants := []string{"rows-1", "rows-2", "rows-2"}
		for i, want := range wants {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{q}, mm)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
				t.Fatalf("SELECT call %d = (ok=%v resp=%+v err=%v), want %s", i+1, ok, resp, err, want)
			}
		}
	})

	t.Run("ping_and_hello_repeat_while_insert_refuses_second_call", func(t *testing.T) {
		ping := []byte{0x04}
		hello := mkClickHouseHello("clickhouse-driver", "default", "default", "")
		ins := mkClickHouseQuery("qid-ins", "default", "0.0.0.0:0", "john", "johns-macbook-pro", "clickhouse-go", "INSERT INTO events (id, name) VALUES (1, 'signup')")
		mPing := mkBin("ch-ping", ping, "PONG", recAt)
		mHello := mkBin("ch-hello", hello, "HELLO_OK", recAt.Add(time.Second))
		mIns := mkBin("ch-ins", ins, "INS_OK", recAt.Add(2*time.Second))
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{mPing, mHello, mIns}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mm.SetExactMatching(true)
		mm.ServeExactTest("T-ch-rw", []*models.Mock{mPing, mHello, mIns})

		for i := 0; i < 2; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{ping}, mm); err != nil || !ok || resp[0].Message[0].Data != "PONG" {
				t.Fatalf("Ping call %d failed: ok=%v resp=%+v err=%v", i+1, ok, resp, err)
			}
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{hello}, mm); err != nil || !ok || resp[0].Message[0].Data != "HELLO_OK" {
				t.Fatalf("Hello call %d failed: ok=%v resp=%+v err=%v", i+1, ok, resp, err)
			}
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{ins}, mm); err != nil || !ok || resp[0].Message[0].Data != "INS_OK" {
			t.Fatalf("INSERT call 1 failed: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{ins}, mm); ok {
			t.Fatalf("INSERT call 2 must be refused (write cannot repeat)")
		}
	})

	t.Run("long_select_with_renamed_os_user_and_host_serves_with_notice_while_sql_change_refuses", func(t *testing.T) {
		cols := make([]string, 0, 30)
		for i := 1; i <= 30; i++ {
			cols = append(cols, fmt.Sprintf("metric_column_%02d_value", i))
		}
		baseSQL := "SELECT " + strings.Join(cols, ", ") + " FROM analytics_events WHERE tenant_slug = 'acme' AND status = 'active' ORDER BY metric_column_01_value DESC LIMIT 100"
		if len(baseSQL) < 800 {
			t.Fatalf("expected >=800-byte SQL, got %d", len(baseSQL))
		}
		recPkt := mkClickHouseQuery("qid-rec", "default", "0.0.0.0:0", "john", "johns-macbook-pro", "clickhouse-go", baseSQL)
		liveRenamed := mkClickHouseQuery("qid-live", "default", "0.0.0.0:0", "jenkins", "jenkins-agent", "clickhouse-go", baseSQL)
		liveChangedTable := mkClickHouseQuery("qid-live-tbl", "default", "0.0.0.0:0", "jenkins", "jenkins-agent", "clickhouse-go", strings.Replace(baseSQL, "analytics_events", "billing_events", 1))
		liveChangedWhere := mkClickHouseQuery("qid-live-wh", "default", "0.0.0.0:0", "jenkins", "jenkins-agent", "clickhouse-go", strings.Replace(baseSQL, "'acme'", "'globex'", 1))

		m := mkBin("ch-long-sel", recPkt, "ANALYTICS_OK", recAt)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{m}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mm.SetExactMatching(true)
		mm.ServeExactTest("T-ch-meta", []*models.Mock{m})

		core, logs := observer.New(zapcore.InfoLevel)
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{liveRenamed}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ANALYTICS_OK" {
			t.Fatalf("800-byte ClickHouse SELECT with changed os_user/host must serve, got ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if logs.Len() == 0 {
			t.Fatalf("expected Info notice when ClickHouse client metadata changed")
		}

		// Changed table name or WHERE word must still refuse.
		mm2 := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm2.Close()
		m2 := mkBin("ch-long-sel-2", recPkt, "ANALYTICS_OK", recAt)
		mm2.SetMocksWithWindow([]*models.Mock{m2}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mm2.SetExactMatching(true)
		mm2.ServeExactTest("T-ch-meta-2", []*models.Mock{m2})
		if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveChangedTable}, mm2); ok {
			t.Fatalf("ClickHouse SELECT with changed table name must refuse")
		}
		if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveChangedWhere}, mm2); ok {
			t.Fatalf("ClickHouse SELECT with changed WHERE tenant must refuse")
		}
	})
}
