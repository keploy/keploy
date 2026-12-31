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

				// 1. Business change (PAID -> REFUNDED) outside a test:
				// stomp_send (longer header, the released version Jaccard > 0.4): Rule A
				//      answers non-consumingly WITHOUT consuming startup mocks.
				// mqtt_qos1 (compact frame, the released version Jaccard < 0.4): Guard (0)
				//      refuses without consuming startup mocks.
				wantRuleAServe := proto == "stomp_send"
				for i := 0; i < 10; i++ {
					bizID := fmt.Sprintf("aaaaaaaa-2222-4222-8222-2222222222%02d", i+1)
					live := mkWrite(bizID, liveNow.Add(time.Duration(i)*time.Second).Format(time.RFC3339), "REFUNDED")
					ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm)
					if wantRuleAServe {
						if err != nil || !ok {
							t.Fatalf("%s biz_chg call %d/10 outside test MUST serve via Rule A non-consumingly: ok=%v err=%v", proto, i+1, ok, err)
						}
					} else if err == nil && ok {
						t.Fatalf("%s biz_chg call %d/10 below 0.4 bar MUST refuse (Guard 0), got resp=%v", proto, i+1, resp)
					}
				}

				// 2. Dynamic-only startup writes 1..10 MUST still serve 10/10 unused
				// startup worker mocks (proving step 1 consumed zero mocks).
				for i := 0; i < 10; i++ {
					liveID := fmt.Sprintf("bbbbbbbb-2222-4222-8222-2222222222%02d", i+1)
					live := mkWrite(liveID, liveNow.Add(time.Duration(i)*time.Second).Format(time.RFC3339), "PAID")
					if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm); err != nil || !ok {
						t.Fatalf("%s outside_1_10 call %d/10 MUST serve unused startup worker mock: ok=%v err=%v", proto, i+1, ok, err)
					}
				}

				// 3. Calls 11..25 (extra repeat writes outside a test): stomp_send
				// serves via Rule A non-consumingly; mqtt_qos1 refuses under Guard 0;
				// neither steals test-1's mocks or skipped-in-window.
				for i := 10; i < 25; i++ {
					liveID := fmt.Sprintf("cccccccc-2222-4222-8222-2222222222%02d", i+1)
					live := mkWrite(liveID, liveNow.Add(time.Duration(i)*time.Second).Format(time.RFC3339), "PAID")
					ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm)
					if wantRuleAServe {
						if err != nil || !ok {
							t.Fatalf("%s outside_11_25 call %d/25 MUST serve via Rule A non-consumingly: ok=%v err=%v", proto, i+1, ok, err)
						}
					} else if err == nil && ok {
						t.Fatalf("%s outside_11_25 call %d/25 below 0.4 bar MUST refuse (Guard 0), got resp=%v", proto, i+1, resp)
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

		// (c) Identical historical date ("since":"2020-01-01") with a moved
		// timestamp MUST NOT be falsely refused by the outside-to-inside clock
		// guard, while a changed UUID on an outside background read inside a
		// test MUST be refused.
		mBgFixed := mkGenericStrMock("bg-fixed-date-ts",
			`{"op":"poll","since":"2020-01-01","ts":"2026-12-25T10:00:00Z","tenant":"acme"}`,
			"ans-bg-fixed", models.LifetimeSession, false, recAt, nil)
		mmFixed := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmFixed.Close)
		mmFixed.SetExactMatching(true)
		mmFixed.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmFixed.SetMocksWithWindow(nil, []*models.Mock{mBgFixed}, models.BaseTime, liveNow.Add(time.Hour))
		mmFixed.ServeExactBackground(models.RecordedWithS12Routing, []string{mBgFixed.Name}, nil)
		mmFixed.ServeExactTest("T-bg-fixed", nil)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"poll","since":"2020-01-01","ts":"2026-12-26T10:00:00Z","tenant":"acme"}`)}, mmFixed); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ans-bg-fixed" {
			t.Fatalf("identical historical date + moved timestamp MUST serve, ok=%v resp=%v err=%v", ok, resp, err)
		}
		mBgFixedUUID := mkGenericStrMock("bg-fixed-date-uuid",
			`{"op":"poll","since":"2020-01-01","req_id":"f47ac10b-58cc-4372-a567-0e02b2c3d479","tenant":"acme"}`,
			"ans-bg-uuid", models.LifetimeSession, false, recAt, nil)
		mmFixedUUID := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmFixedUUID.Close)
		mmFixedUUID.SetExactMatching(true)
		mmFixedUUID.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmFixedUUID.SetMocksWithWindow(nil, []*models.Mock{mBgFixedUUID}, models.BaseTime, liveNow.Add(time.Hour))
		mmFixedUUID.ServeExactBackground(models.RecordedWithS12Routing, []string{mBgFixedUUID.Name}, nil)
		mmFixedUUID.ServeExactTest("T-bg-fixed-uuid", nil)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"poll","since":"2020-01-01","req_id":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d","tenant":"acme"}`)}, mmFixedUUID); err == nil && ok {
			t.Fatalf("outside background read with changed UUID MUST refuse inside test, got resp=%v", resp)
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

		// 5. Masked/redacted token recording (mock.Noise != nil):
		//    - MockReplaySession=true: MUST miss for both recorded-shape token and another access key
		//  (matches the released version findExactMatch nc=nil behavior, never masked-piece or Last Door).
		//    - MockReplaySession=false (keploy test): matches through masked value with Info notice.
		mkMaskedTokenMock := func(name string, filtered bool) *models.Mock {
			m := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.GENERIC,
				Name:    name,
				Noise:   []string{"^AUTH \\[REDACTED\\]$"},
				Spec: models.MockSpec{
					ReqTimestampMock: recAt,
					ResTimestampMock: recAt.Add(time.Millisecond),
					GenericRequests: []models.Payload{
						{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: "AUTH [REDACTED]"}}},
					},
					GenericResponses: []models.Payload{
						{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "AUTH_OK"}}},
					},
				},
			}
			m.TestModeInfo.IsFiltered = filtered
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			return m
		}
		liveRecToken := []byte("AUTH token-rec1")
		liveOtherKey := []byte("AUTH accesskey9")

		// Non-snapshot MockReplaySession=true (filtered and unfiltered).
		for _, filtered := range []bool{true, false} {
			mmMaskOn := setup(t, []*models.Mock{mkMaskedTokenMock("m-mask-on", filtered)}, true)
			if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveRecToken}, mmMaskOn); ok {
				t.Fatalf("mock replay (filtered=%v) must miss masked token-record instead of matching via Noise", filtered)
			}
			if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveOtherKey}, mmMaskOn); ok {
				t.Fatalf("mock replay (filtered=%v) must miss masked token-accesskey instead of matching via Noise", filtered)
			}
		}

		// Normal keploy test (MockReplaySession=false): masked token still matches with notice.
		mmMaskOff := setup(t, []*models.Mock{mkMaskedTokenMock("m-mask-off", true)}, false)
		coreMask, logsMask := observer.New(zapcore.InfoLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(coreMask), [][]byte{liveRecToken}, mmMaskOff); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "AUTH_OK" {
			t.Fatalf("normal replay masked token must match through Noise: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if logsMask.Len() == 0 {
			t.Fatalf("expected Info notice when normal replay matched through masked token")
		}

		// 6. Default-mode mock replay (KEPLOY_PROVEN unset: SetExactMatching(true) +
		//    SetMockReplaySession(true), NO ServeExactTest -> ExactServing==false):
		//    - Masked/redacted token is SERVED with a notice.
		//    - Spring Boot AMQP connection.start-ok with a new connection_name is SERVED.
		setupDefaultMockReplay := func(t *testing.T, mocks []*models.Mock) *proxy.MockManager {
			t.Helper()
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetMockReplaySession(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SetMocksWithWindow(nil, mocks, recAt.Add(-time.Minute), recAt.Add(time.Minute))
			return mm
		}
		mmDefMask := setupDefaultMockReplay(t, []*models.Mock{mkMaskedTokenMock("m-def-mask", false)})
		coreDefMask, logsDefMask := observer.New(zapcore.InfoLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(coreDefMask), [][]byte{liveRecToken}, mmDefMask); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "AUTH_OK" {
			t.Fatalf("default-mode mock replay (ExactServing=false) must serve masked token: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if logsDefMask.Len() == 0 {
			t.Fatalf("expected Info notice for default-mode mock replay masked token")
		}

		mkSpringAMQPStartOK := func(connName string) []byte {
			var tbl []byte
			appendEntry := func(k, v string) {
				tbl = append(tbl, byte(len(k)))
				tbl = append(tbl, k...)
				tbl = append(tbl, 'S')
				tbl = append(tbl, byte(len(v)>>24), byte(len(v)>>16), byte(len(v)>>8), byte(len(v)))
				tbl = append(tbl, v...)
			}
			appendEntry("product", "RabbitMQ")
			appendEntry("connection_name", connName)
			var pay []byte
			pay = append(pay, 0x00, 0x0a, 0x00, 0x0b) // class=10, method=11
			pay = append(pay, byte(len(tbl)>>24), byte(len(tbl)>>16), byte(len(tbl)>>8), byte(len(tbl)))
			pay = append(pay, tbl...)
			mech := "PLAIN"
			pay = append(pay, byte(len(mech)))
			pay = append(pay, mech...)
			sasl := "\x00guest\x00guest"
			pay = append(pay, byte(len(sasl)>>24), byte(len(sasl)>>16), byte(len(sasl)>>8), byte(len(sasl)))
			pay = append(pay, sasl...)
			loc := "en_US"
			pay = append(pay, byte(len(loc)))
			pay = append(pay, loc...)
			var frame []byte
			frame = append(frame, 0x01, 0x00, 0x00)
			frame = append(frame, byte(len(pay)>>24), byte(len(pay)>>16), byte(len(pay)>>8), byte(len(pay)))
			frame = append(frame, pay...)
			frame = append(frame, 0xce)
			return frame
		}
		mSpring := mkBinMock("m-def-spring-amqp", mkSpringAMQPStartOK("rabbitConnectionFactory#4e7095ac:0"))
		mSpring.TestModeInfo.IsFiltered = false
		mmDefSpring := setupDefaultMockReplay(t, []*models.Mock{mSpring})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSpringAMQPStartOK("rabbitConnectionFactory#9f12ab01:1")}, mmDefSpring); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "OK" {
			t.Fatalf("default-mode mock replay (ExactServing=false) must serve Spring AMQP start-ok with new connection_name: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// Exact-view-open mock replay (KEPLOY_PROVEN=1 -> ExactServing=true):
		// Spring AMQP start-ok with changed connection_name MUST miss (exact-only).
		mSpringExact := mkBinMock("m-exact-spring-amqp", mkSpringAMQPStartOK("rabbitConnectionFactory#4e7095ac:0"))
		mSpringExact.TestModeInfo.IsFiltered = true
		mmExactSpring := setup(t, []*models.Mock{mSpringExact}, true)
		if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSpringAMQPStartOK("rabbitConnectionFactory#9f12ab01:1")}, mmExactSpring); ok {
			t.Fatalf("exact-serving mock replay (KEPLOY_PROVEN=1) must miss Spring AMQP start-ok with changed connection_name")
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

type chKV struct {
	key   string
	value string
}

func mkClickHouseQuery(queryID, initUser, initAddr, osUser, host, clientName, sql string) []byte {
	return mkClickHouseQueryFull(false, queryID, initUser, initAddr, osUser, host, clientName, nil, sql, nil, nil)
}

func mkClickHouseQueryFull(leadingAddendum bool, queryID, initUser, initAddr, osUser, host, clientName string, settings []chKV, sql string, params []chKV, dataBlock []byte) []byte {
	var b []byte
	if leadingAddendum {
		b = append(b, 0x00) // coalesced 1-byte Addendum after Hello
	}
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
	for _, s := range settings {
		b = appendCHString(b, s.key)
		b = appendCHVarint(b, 0x02) // custom/string flag
		b = appendCHString(b, s.value)
	}
	b = appendCHString(b, "") // end of settings
	b = appendCHString(b, "") // interserver_secret
	b = appendCHVarint(b, 2)  // stage = Complete
	b = appendCHVarint(b, 0)  // compression = disabled
	b = appendCHString(b, sql)
	for _, p := range params {
		b = appendCHString(b, p.key)
		b = appendCHVarint(b, 0x02) // custom flag
		b = appendCHString(b, p.value)
	}
	if len(params) > 0 || len(dataBlock) > 0 {
		b = appendCHString(b, "") // end of parameters
		b = append(b, dataBlock...)
	}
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

	if !mm.IsSkippedWorkerMock(skippedMock.Name) {
		t.Fatalf("IsSkippedWorkerMock must be true for ServeExactWorkerSkipped mock")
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

	t.Run("coalesced_addendum_pooled_connection_repeat_and_explain", func(t *testing.T) {
		emptyData := []byte{0x02, 0x00, 0x01, 0x00, 0x02, 0xff, 0xff, 0xff, 0xff, 0x00, 0x00, 0x00}
		q1 := mkClickHouseQueryFull(true, "qid-conn1-a", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go", nil, "SELECT id FROM dashboard WHERE org = 'acme'", nil, emptyData)
		q2 := mkClickHouseQueryFull(false, "qid-conn1-b", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go", nil, "SELECT id FROM dashboard WHERE org = 'acme'", nil, emptyData)
		q3OtherConn := mkClickHouseQueryFull(true, "qid-conn2-c", "default", "127.0.0.1:52999", "jenkins", "ci-node", "clickhouse-go", nil, "SELECT id FROM dashboard WHERE org = 'acme'", nil, emptyData)
		pingWithAddendum := []byte{0x00, 0x04}
		explainQ := mkClickHouseQueryFull(false, "qid-exp-1", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go", nil, "EXPLAIN SELECT id FROM dashboard", nil, emptyData)
		explainLive := mkClickHouseQueryFull(true, "qid-exp-2", "default", "127.0.0.1:53000", "jenkins", "ci-node", "clickhouse-go", nil, "EXPLAIN SELECT id FROM dashboard", nil, emptyData)

		m1 := mkBin("ch-pool-1", q1, "dash-1", recAt)
		m2 := mkBin("ch-pool-2", q2, "dash-2", recAt.Add(time.Second))
		mPing := mkBin("ch-pool-ping", pingWithAddendum, "PONG", recAt.Add(2*time.Second))
		mExp := mkBin("ch-pool-exp", explainQ, "PLAN_OK", recAt.Add(3*time.Second))
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{m1, m2, mPing, mExp}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mm.SetExactMatching(true)
		mm.ServeExactTest("T-ch-pool", []*models.Mock{m1, m2, mPing, mExp})

		// Call 1 (with addendum + renamed CI host/port), Call 2, and Call 3 (repeat on another pooled conn) -> dash-1, dash-2, dash-2.
		for i, req := range [][]byte{q3OtherConn, q2, q3OtherConn} {
			want := "dash-2"
			if i == 0 {
				want = "dash-1"
			}
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{req}, mm)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
				t.Fatalf("pooled SELECT call %d = (ok=%v resp=%+v err=%v), want %s", i+1, ok, resp, err, want)
			}
		}
		for i := 0; i < 2; i++ {
			pingReq := pingWithAddendum
			if i == 1 {
				pingReq = []byte{0x04}
			}
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{pingReq}, mm); err != nil || !ok || resp[0].Message[0].Data != "PONG" {
				t.Fatalf("addendum/bare Ping call %d failed: ok=%v resp=%+v err=%v", i+1, ok, resp, err)
			}
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{explainLive}, mm); err != nil || !ok || resp[0].Message[0].Data != "PLAN_OK" {
				t.Fatalf("EXPLAIN call %d failed: ok=%v resp=%+v err=%v", i+1, ok, resp, err)
			}
		}
	})

	t.Run("query_parameters_and_custom_settings_strict_while_max_execution_time_order_only", func(t *testing.T) {
		emptyData := []byte{0x02, 0x00, 0x01, 0x00, 0x02, 0xff, 0xff, 0xff, 0xff, 0x00, 0x00, 0x00}
		sql := "SELECT id FROM orders WHERE status = {status:String} AND region = {region:String}"
		recPkt := mkClickHouseQueryFull(true, "qid-p-1", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go",
			[]chKV{{key: "SQL_tenant", value: "acme"}, {key: "max_execution_time", value: "10"}},
			sql,
			[]chKV{{key: "status", value: "'completed'"}, {key: "region", value: "'us-east'"}},
			emptyData)
		// Same params/settings in reversed map order + changed max_execution_time + renamed host -> MUST SERVE.
		liveReordered := mkClickHouseQueryFull(false, "qid-p-2", "default", "127.0.0.1:52002", "jenkins", "ci-node", "clickhouse-go",
			[]chKV{{key: "max_execution_time", value: "30"}, {key: "SQL_tenant", value: "acme"}},
			sql,
			[]chKV{{key: "region", value: "'us-east'"}, {key: "status", value: "'completed'"}},
			emptyData)
		// Changed named parameter status='cancelled' -> MUST REFUSE.
		liveDiffParam := mkClickHouseQueryFull(false, "qid-p-3", "default", "127.0.0.1:52003", "john", "laptop", "clickhouse-go",
			[]chKV{{key: "SQL_tenant", value: "acme"}, {key: "max_execution_time", value: "10"}},
			sql,
			[]chKV{{key: "status", value: "'cancelled'"}, {key: "region", value: "'us-east'"}},
			emptyData)
		// Changed custom setting SQL_tenant='globex' -> MUST REFUSE.
		liveDiffTenant := mkClickHouseQueryFull(false, "qid-p-4", "default", "127.0.0.1:52004", "john", "laptop", "clickhouse-go",
			[]chKV{{key: "SQL_tenant", value: "globex"}, {key: "max_execution_time", value: "10"}},
			sql,
			[]chKV{{key: "status", value: "'completed'"}, {key: "region", value: "'us-east'"}},
			emptyData)

		// 1. Different parameter value must refuse (never serve completed rows for cancelled).
		mm1 := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm1.Close()
		m1 := mkBin("ch-param-1", recPkt, "COMPLETED_ROWS", recAt)
		mm1.SetMocksWithWindow([]*models.Mock{m1}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mm1.SetExactMatching(true)
		mm1.ServeExactTest("T-ch-param-1", []*models.Mock{m1})
		if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveDiffParam}, mm1); ok {
			t.Fatalf("ClickHouse query with different named parameter must refuse")
		}
		// 2. Different custom tenant setting must refuse.
		if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveDiffTenant}, mm1); ok {
			t.Fatalf("ClickHouse query with different custom tenant setting must refuse")
		}
		// 3. Same params/settings in different map order + different max_execution_time must serve.
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveReordered}, mm1); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "COMPLETED_ROWS" {
			t.Fatalf("ClickHouse query with reordered settings/params and changed max_execution_time must serve, got ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})

	t.Run("changed_host_two_time_windows_two_uuids_and_select_insert_select_each_get_own_rows", func(t *testing.T) {
		emptyData := []byte{0x02, 0x00, 0x01, 0x00, 0x02, 0xff, 0xff, 0xff, 0xff, 0x00, 0x00, 0x00}
		// 1. Two time windows on a renamed CI host: call 2 must take recording 2, NEVER recording 1 twice.
		rec24h := mkClickHouseQueryFull(false, "qid-t1", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-driver", nil,
			"SELECT count() FROM events WHERE ts >= '2026-12-24T10:00:00Z'", nil, emptyData)
		rec1h := mkClickHouseQueryFull(false, "qid-t2", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-driver", nil,
			"SELECT count() FROM events WHERE ts >= '2026-12-25T09:00:00Z'", nil, emptyData)
		live24h := mkClickHouseQueryFull(false, "qid-lt1", "default", "127.0.0.1:51001", "jenkins", "ci-container-1", "clickhouse-driver", nil,
			"SELECT count() FROM events WHERE ts >= '2026-12-25T10:00:00Z'", nil, emptyData)
		live1h := mkClickHouseQueryFull(false, "qid-lt2", "default", "127.0.0.1:51002", "jenkins", "ci-container-1", "clickhouse-driver", nil,
			"SELECT count() FROM events WHERE ts >= '2026-12-26T09:00:00Z'", nil, emptyData)

		m1 := mkBin("ch-win-1", rec24h, "count-24h", recAt)
		m2 := mkBin("ch-win-2", rec1h, "count-1h", recAt.Add(time.Second))
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		liveClock := recAt.Add(24 * time.Hour)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveClock, true })
		mm.SetMocksWithWindow([]*models.Mock{m1, m2}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mm.SetExactMatching(true)
		mm.ServeExactTest("T-ch-win", []*models.Mock{m1, m2})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live24h}, mm); err != nil || !ok || resp[0].Message[0].Data != "count-24h" {
			t.Fatalf("24h window call got ok=%v resp=%+v err=%v, want count-24h", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live1h}, mm); err != nil || !ok || resp[0].Message[0].Data != "count-1h" {
			t.Fatalf("1h window call got ok=%v resp=%+v err=%v, want count-1h (must not repeat recording 1)", ok, resp, err)
		}

		// 2. Two app-minted UUID lookups on a renamed CI host: each gets its own row.
		recU1 := mkClickHouseQueryFull(false, "qid-u1", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go", nil,
			"SELECT name FROM items WHERE id = '11111111-1111-4111-8111-111111111111'", nil, emptyData)
		recU2 := mkClickHouseQueryFull(false, "qid-u2", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go", nil,
			"SELECT name FROM items WHERE id = '22222222-2222-4222-8222-222222222222'", nil, emptyData)
		liveU1 := mkClickHouseQueryFull(false, "qid-lu1", "default", "127.0.0.1:52001", "jenkins", "ci-node", "clickhouse-go", nil,
			"SELECT name FROM items WHERE id = '33333333-3333-4333-8333-333333333333'", nil, emptyData)
		liveU2 := mkClickHouseQueryFull(false, "qid-lu2", "default", "127.0.0.1:52002", "jenkins", "ci-node", "clickhouse-go", nil,
			"SELECT name FROM items WHERE id = '44444444-4444-4444-8444-444444444444'", nil, emptyData)
		mu1 := mkBin("ch-u-1", recU1, "item-1", recAt)
		mu2 := mkBin("ch-u-2", recU2, "item-2", recAt.Add(time.Second))
		mmU := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmU.Close()
		mmU.SetMocksWithWindow([]*models.Mock{mu1, mu2}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mmU.SetExactMatching(true)
		mmU.ServeExactTest("T-ch-uuid", []*models.Mock{mu1, mu2})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveU1}, mmU); err != nil || !ok || resp[0].Message[0].Data != "item-1" {
			t.Fatalf("UUID lookup 1 got ok=%v resp=%+v err=%v, want item-1", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveU2}, mmU); err != nil || !ok || resp[0].Message[0].Data != "item-2" {
			t.Fatalf("UUID lookup 2 got ok=%v resp=%+v err=%v, want item-2", ok, resp, err)
		}

		// 3. SELECT -> INSERT -> SELECT with timestamps and renamed CI host:
		// Call 1 gets rows-before, Call 2 (INSERT) gets INS_OK, Call 3 gets rows-after.
		recSelBefore := mkClickHouseQueryFull(false, "qid-sis-1", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go", nil,
			"SELECT count() FROM orders WHERE created_at >= '2026-12-24T10:00:00Z'", nil, emptyData)
		recInsMid := mkClickHouseQueryFull(false, "qid-sis-2", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go", nil,
			"INSERT INTO orders (id, created_at) VALUES (1, '2026-12-24T10:00:01Z')", nil, emptyData)
		recSelAfter := mkClickHouseQueryFull(false, "qid-sis-3", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go", nil,
			"SELECT count() FROM orders WHERE created_at >= '2026-12-24T10:00:02Z'", nil, emptyData)
		liveSelBefore := mkClickHouseQueryFull(false, "qid-lsis-1", "default", "127.0.0.1:53001", "jenkins", "ci-node", "clickhouse-go", nil,
			"SELECT count() FROM orders WHERE created_at >= '2026-12-25T10:00:00Z'", nil, emptyData)
		liveInsMid := mkClickHouseQueryFull(false, "qid-lsis-2", "default", "127.0.0.1:53002", "jenkins", "ci-node", "clickhouse-go", nil,
			"INSERT INTO orders (id, created_at) VALUES (1, '2026-12-25T10:00:01Z')", nil, emptyData)
		liveSelAfter := mkClickHouseQueryFull(false, "qid-lsis-3", "default", "127.0.0.1:53003", "jenkins", "ci-node", "clickhouse-go", nil,
			"SELECT count() FROM orders WHERE created_at >= '2026-12-25T10:00:02Z'", nil, emptyData)
		ms1 := mkBin("ch-sis-1", recSelBefore, "rows-before", recAt)
		ms2 := mkBin("ch-sis-2", recInsMid, "INS_OK", recAt.Add(time.Second))
		ms3 := mkBin("ch-sis-3", recSelAfter, "rows-after", recAt.Add(2*time.Second))
		mmSIS := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmSIS.Close()
		mmSIS.SetAppClock(func(time.Time) (time.Time, bool) { return liveClock, true })
		mmSIS.SetMocksWithWindow([]*models.Mock{ms1, ms2, ms3}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mmSIS.SetExactMatching(true)
		mmSIS.ServeExactTest("T-ch-sis", []*models.Mock{ms1, ms2, ms3})

		for i, tc := range []struct {
			req  []byte
			want string
		}{
			{liveSelBefore, "rows-before"},
			{liveInsMid, "INS_OK"},
			{liveSelAfter, "rows-after"},
		} {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tc.req}, mmSIS); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != tc.want {
				t.Fatalf("SELECT->INSERT->SELECT call %d got ok=%v resp=%+v err=%v, want %s", i+1, ok, resp, err, tc.want)
			}
		}

		// 4. WITH CTEs containing quoted mutating words ('create','update','delete')
		// and last_update stay reads across same-connection and pooled repeats.
		withQ := mkClickHouseQueryFull(false, "qid-w1", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go", nil,
			"WITH recent AS (SELECT last_update FROM audit) SELECT last_update FROM recent", nil, emptyData)
		withQuoted1 := mkClickHouseQueryFull(false, "qid-wq1", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go", nil,
			"WITH ev AS (SELECT id FROM audit WHERE action IN ('create','update','delete')) SELECT id FROM ev", nil, emptyData)
		withQuotedPooled := mkClickHouseQueryFull(true, "qid-wq2", "default", "127.0.0.1:54999", "jenkins", "ci-node", "clickhouse-go", nil,
			"WITH ev AS (SELECT id FROM audit WHERE action IN ('create','update','delete')) SELECT id FROM ev", nil, emptyData)
		mw := mkBin("ch-with", withQ, "CTE_OK", recAt)
		mwq := mkBin("ch-with-quoted", withQuoted1, "QUOTED_CTE_OK", recAt.Add(time.Second))
		mmW := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmW.Close()
		mmW.SetMocksWithWindow([]*models.Mock{mw, mwq}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mmW.SetExactMatching(true)
		mmW.ServeExactTest("T-ch-with", []*models.Mock{mw, mwq})

		for i := 0; i < 2; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{withQ}, mmW); err != nil || !ok || resp[0].Message[0].Data != "CTE_OK" {
				t.Fatalf("WITH last_update call %d failed: ok=%v resp=%+v err=%v", i+1, ok, resp, err)
			}
		}
		for i, req := range [][]byte{withQuoted1, withQuoted1, withQuotedPooled} {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{req}, mmW); err != nil || !ok || resp[0].Message[0].Data != "QUOTED_CTE_OK" {
				t.Fatalf("WITH quoted action IN ('create','update','delete') call %d failed: ok=%v resp=%+v err=%v", i+1, ok, resp, err)
			}
		}

		// 5. Hello CI rename with SetRecordedAll installed (matching production):
		//   (A) recorded analytics/default -> live default/default (serves with notice)
		//   (B) recorded default/app_writer -> live default/default (serves with notice)
		//   (C) two pools (analytics/reader_app, billing/billing_app) -> live reader_app for both
		//   (D) two Hellos (analytics + billing) with SetRecordedAll still serve each its own
		//   Plus single recorded Hello with unseen CI names (analytics_ci/jenkins/ci-pass).
		installRecordedAll := func(mm *proxy.MockManager, mocks []*models.Mock) {
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range mocks {
					cp := m.DeepCopy()
					if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
						break
					}
				}
				return nil
			})
		}
		helloRecAnalytics := mkClickHouseHello("clickhouse-go-darwin", "analytics", "default", "rec-pass")
		helloCIRename := mkClickHouseHello("clickhouse-go-linux", "analytics_ci", "jenkins", "ci-pass")
		helloDefaultDefault := mkClickHouseHello("clickhouse-go-linux", "default", "default", "rec-pass")
		helloRecDefWriter := mkClickHouseHello("clickhouse-go-darwin", "default", "app_writer", "rec-pass")

		for _, tc := range []struct {
			name string
			rec  []byte
			live []byte
			want string
		}{
			{"unseen_ci_rename", helloRecAnalytics, helloCIRename, "HELLO_CI_OK"},
			{"caseA_analytics_default_to_default_default", helloRecAnalytics, helloDefaultDefault, "HELLO_CASE_A"},
			{"caseB_default_app_writer_to_default_default", helloRecDefWriter, helloDefaultDefault, "HELLO_CASE_B"},
		} {
			mH := mkBin("ch-hello-"+tc.name, tc.rec, tc.want, recAt)
			mmH := proxy.NewMockManager(nil, nil, zap.NewNop())
			installRecordedAll(mmH, []*models.Mock{mH})
			mmH.SetMocksWithWindow([]*models.Mock{mH}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
			mmH.SetExactMatching(true)
			mmH.ServeExactTest("T-ch-hello-"+tc.name, []*models.Mock{mH})

			coreH, logsH := observer.New(zapcore.InfoLevel)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(coreH), [][]byte{tc.live}, mmH)
			mmH.Close()
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != tc.want {
				t.Fatalf("ClickHouse Hello %s must serve, got ok=%v resp=%+v err=%v", tc.name, ok, resp, err)
			}
			if logsH.Len() == 0 {
				t.Fatalf("expected Info notice for ClickHouse Hello %s", tc.name)
			}
		}

		// Case C: two pools (analytics/reader_app, billing/billing_app) -> live reader_app for both.
		mhPoolA := mkBin("ch-pool-hello-a", mkClickHouseHello("clickhouse-go-darwin", "analytics", "reader_app", "p1"), "POOL_ANALYTICS", recAt)
		mhPoolB := mkBin("ch-pool-hello-b", mkClickHouseHello("clickhouse-go-darwin", "billing", "billing_app", "p2"), "POOL_BILLING", recAt.Add(time.Second))
		mmPoolC := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmPoolC.Close()
		installRecordedAll(mmPoolC, []*models.Mock{mhPoolA, mhPoolB})
		mmPoolC.SetMocksWithWindow([]*models.Mock{mhPoolA, mhPoolB}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mmPoolC.SetExactMatching(true)
		mmPoolC.ServeExactTest("T-ch-hello-caseC", []*models.Mock{mhPoolA, mhPoolB})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkClickHouseHello("clickhouse-go-linux", "analytics", "reader_app", "p1")}, mmPoolC); err != nil || !ok || resp[0].Message[0].Data != "POOL_ANALYTICS" {
			t.Fatalf("Case C analytics/reader_app got ok=%v resp=%+v err=%v, want POOL_ANALYTICS", ok, resp, err)
		}
		coreC, logsC := observer.New(zapcore.InfoLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(coreC), [][]byte{mkClickHouseHello("clickhouse-go-linux", "billing", "reader_app", "p1")}, mmPoolC); err != nil || !ok || resp[0].Message[0].Data != "POOL_BILLING" {
			t.Fatalf("Case C billing/reader_app got ok=%v resp=%+v err=%v, want POOL_BILLING", ok, resp, err)
		}
		if logsC.Len() == 0 {
			t.Fatalf("expected Info notice for Case C billing/reader_app user rename")
		}

		// Case D: two Hellos (analytics + billing) with SetRecordedAll still serve each its own.
		helloRecBilling := mkClickHouseHello("clickhouse-go-darwin", "billing", "default", "rec-pass")
		helloLiveAnalytics := mkClickHouseHello("clickhouse-go-linux", "analytics", "default", "rec-pass")
		helloLiveBilling := mkClickHouseHello("clickhouse-go-linux", "billing", "default", "rec-pass")
		mhA := mkBin("ch-hello-a", helloRecAnalytics, "HELLO_ANALYTICS", recAt)
		mhB := mkBin("ch-hello-b", helloRecBilling, "HELLO_BILLING", recAt.Add(time.Second))
		mmH2 := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmH2.Close()
		installRecordedAll(mmH2, []*models.Mock{mhA, mhB})
		mmH2.SetMocksWithWindow([]*models.Mock{mhA, mhB}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mmH2.SetExactMatching(true)
		mmH2.ServeExactTest("T-ch-hello-two", []*models.Mock{mhA, mhB})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{helloLiveBilling}, mmH2); err != nil || !ok || resp[0].Message[0].Data != "HELLO_BILLING" {
			t.Fatalf("two-Hello billing call got ok=%v resp=%+v err=%v, want HELLO_BILLING", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{helloLiveAnalytics}, mmH2); err != nil || !ok || resp[0].Message[0].Data != "HELLO_ANALYTICS" {
			t.Fatalf("two-Hello analytics call got ok=%v resp=%+v err=%v, want HELLO_ANALYTICS", ok, resp, err)
		}

		// 6. ClickHouse SELECT > 64 KiB (e.g. 70 KiB IN list) is still recognized as a read on repeat.
		hugeSQL := "SELECT id FROM items WHERE id IN (" + strings.Repeat("'aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee',", 1900) + "'00000000-0000-4000-8000-000000000000')"
		hugePkt := mkClickHouseQueryFull(false, "qid-huge", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go", nil, hugeSQL, nil, emptyData)
		if len(hugePkt) <= 65536 {
			t.Fatalf("expected >64 KiB ClickHouse query packet, got %d bytes", len(hugePkt))
		}
		mHuge := mkBin("ch-huge-sel", hugePkt, "HUGE_ROWS_OK", recAt)
		mmHuge := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmHuge.Close()
		mmHuge.SetMocksWithWindow([]*models.Mock{mHuge}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mmHuge.SetExactMatching(true)
		mmHuge.ServeExactTest("T-ch-huge", []*models.Mock{mHuge})
		for i := 0; i < 2; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{hugePkt}, mmHuge); err != nil || !ok || resp[0].Message[0].Data != "HUGE_ROWS_OK" {
				t.Fatalf(">64 KiB ClickHouse SELECT call %d failed: ok=%v resp=%+v err=%v", i+1, ok, resp, err)
			}
		}

		// 7. Neo4j Bolt LOGON & HELLO plain-word credential/principal renames serve with notice,
		//    and two Bolt LOGON recordings serve exact match first.
		mkBoltAuth := func(tag byte, entries [][2]string) []byte {
			var body []byte
			body = append(body, 0xb1, tag) // struct(1), tag (0x01=HELLO, 0x6a=LOGON)
			body = append(body, byte(0xa0|len(entries)))
			for _, kv := range entries {
				body = append(body, byte(0x80|len(kv[0])))
				body = append(body, kv[0]...)
				body = append(body, byte(0x80|len(kv[1])))
				body = append(body, kv[1]...)
			}
			var frame []byte
			frame = append(frame, byte(len(body)>>8), byte(len(body)))
			frame = append(frame, body...)
			frame = append(frame, 0x00, 0x00)
			return frame
		}
		boltLogonRec := mkBoltAuth(0x6a, [][2]string{{"scheme", "basic"}, {"principal", "neo4j"}, {"credentials", "password"}})
		boltLogonCI := mkBoltAuth(0x6a, [][2]string{{"scheme", "basic"}, {"principal", "neo4j"}, {"credentials", "testpassword"}})
		boltLogonOther := mkBoltAuth(0x6a, [][2]string{{"scheme", "basic"}, {"principal", "other"}, {"credentials", "otherpass"}})
		boltHelloRec := mkBoltAuth(0x01, [][2]string{{"user_agent", "neo4j-go/5"}, {"scheme", "basic"}, {"principal", "neo4j"}, {"credentials", "password"}})
		boltHelloCI := mkBoltAuth(0x01, [][2]string{{"user_agent", "neo4j-go/5"}, {"scheme", "basic"}, {"principal", "appuser"}, {"credentials", "testpassword"}})

		mBL1 := mkBin("bolt-logon-1", boltLogonRec, "LOGON_OK", recAt)
		mmBL := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmBL.Close()
		installRecordedAll(mmBL, []*models.Mock{mBL1})
		mmBL.SetMocksWithWindow([]*models.Mock{mBL1}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mmBL.SetExactMatching(true)
		mmBL.ServeExactTest("T-bolt-logon-ci", []*models.Mock{mBL1})
		coreBL, logsBL := observer.New(zapcore.InfoLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(coreBL), [][]byte{boltLogonCI}, mmBL); err != nil || !ok || resp[0].Message[0].Data != "LOGON_OK" {
			t.Fatalf("Bolt LOGON password->testpassword must serve, got ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if logsBL.Len() == 0 {
			t.Fatalf("expected Info notice for Bolt LOGON password rename")
		}

		mBH1 := mkBin("bolt-hello-1", boltHelloRec, "BOLT_HELLO_OK", recAt)
		mmBH := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmBH.Close()
		installRecordedAll(mmBH, []*models.Mock{mBH1})
		mmBH.SetMocksWithWindow([]*models.Mock{mBH1}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mmBH.SetExactMatching(true)
		mmBH.ServeExactTest("T-bolt-hello-ci", []*models.Mock{mBH1})
		coreBH, logsBH := observer.New(zapcore.InfoLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(coreBH), [][]byte{boltHelloCI}, mmBH); err != nil || !ok || resp[0].Message[0].Data != "BOLT_HELLO_OK" {
			t.Fatalf("Bolt HELLO neo4j/password->appuser/testpassword must serve, got ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if logsBH.Len() == 0 {
			t.Fatalf("expected Info notice for Bolt HELLO credential rename")
		}

		mBLTwo1 := mkBin("bolt-logon-two-1", boltLogonRec, "LOGON_NEO4J", recAt)
		mBLTwo2 := mkBin("bolt-logon-two-2", boltLogonOther, "LOGON_OTHER", recAt.Add(time.Second))
		mmBLTwo := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmBLTwo.Close()
		installRecordedAll(mmBLTwo, []*models.Mock{mBLTwo1, mBLTwo2})
		mmBLTwo.SetMocksWithWindow([]*models.Mock{mBLTwo1, mBLTwo2}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mmBLTwo.SetExactMatching(true)
		mmBLTwo.ServeExactTest("T-bolt-logon-two", []*models.Mock{mBLTwo1, mBLTwo2})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{boltLogonOther}, mmBLTwo); err != nil || !ok || resp[0].Message[0].Data != "LOGON_OTHER" {
			t.Fatalf("two Bolt LOGON exact match (other) got ok=%v resp=%+v err=%v, want LOGON_OTHER", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{boltLogonRec}, mmBLTwo); err != nil || !ok || resp[0].Message[0].Data != "LOGON_NEO4J" {
			t.Fatalf("two Bolt LOGON exact match (neo4j) got ok=%v resp=%+v err=%v, want LOGON_NEO4J", ok, resp, err)
		}

		// 8. AMQP connection.start-ok with CI username >= 6 letters that also appears
		//    elsewhere in SetRecordedAll must serve with notice (never refused).
		mkAMQPStartOK := func(mech, saslResp string) []byte {
			var pay []byte
			pay = append(pay, 0x00, 0x0a, 0x00, 0x0b) // class=10, method=11
			pay = append(pay, 0x00, 0x00, 0x00, 0x00) // empty client_properties table
			pay = append(pay, byte(len(mech)))
			pay = append(pay, mech...)
			pay = append(pay, byte(len(saslResp)>>24), byte(len(saslResp)>>16), byte(len(saslResp)>>8), byte(len(saslResp)))
			pay = append(pay, saslResp...)
			locale := "en_US"
			pay = append(pay, byte(len(locale)))
			pay = append(pay, locale...)
			var frame []byte
			frame = append(frame, 0x01, 0x00, 0x00) // method frame, channel 0
			frame = append(frame, byte(len(pay)>>24), byte(len(pay)>>16), byte(len(pay)>>8), byte(len(pay)))
			frame = append(frame, pay...)
			frame = append(frame, 0xce)
			return frame
		}
		amqpRec := mkAMQPStartOK("PLAIN", "\x00guest\x00guest")
		amqpLive := mkAMQPStartOK("PLAIN", "\x00serviceuser\x00testpassword")
		mAMQP := mkBin("amqp-start-ok", amqpRec, "AMQP_TUNE_OK", recAt)
		// Second recorded mock contains "serviceuser" so IsKnownRecordedValue("serviceuser") == true.
		mAMQPOther := mkBin("amqp-known-word", []byte("audit serviceuser login"), "OK", recAt.Add(time.Second))
		mmAMQP := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmAMQP.Close()
		installRecordedAll(mmAMQP, []*models.Mock{mAMQP, mAMQPOther})
		mmAMQP.SetMocksWithWindow([]*models.Mock{mAMQP}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mmAMQP.SetExactMatching(true)
		mmAMQP.ServeExactTest("T-amqp-ci-login", []*models.Mock{mAMQP})
		coreAQ, logsAQ := observer.New(zapcore.InfoLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(coreAQ), [][]byte{amqpLive}, mmAMQP); err != nil || !ok || resp[0].Message[0].Data != "AMQP_TUNE_OK" {
			t.Fatalf("AMQP start-ok with known-word CI username must serve, got ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if logsAQ.Len() == 0 {
			t.Fatalf("expected Info notice for AMQP start-ok CI credentials rename")
		}

		// 9. AMQP basic.publish user_id property: plain/known CI login name serves with notice.
		mkAMQPPubWithUserID := func(userID string) []byte {
			var mPay []byte
			mPay = append(mPay, 0x00, 60, 0x00, 40, 0x00, 0x00)
			mPay = append(mPay, byte(len("orders")))
			mPay = append(mPay, "orders"...)
			mPay = append(mPay, byte(len("order.ev")))
			mPay = append(mPay, "order.ev"...)
			mPay = append(mPay, 0x00)
			body := []byte(`{"ok":true}`)
			var hPay []byte
			hPay = append(hPay, 0x00, 60, 0x00, 0x00)
			hPay = append(hPay, 0, 0, 0, 0, 0, 0, 0, byte(len(body)))
			hPay = append(hPay, 0x00, 0x10) // flags: bit 4 = user-id
			hPay = append(hPay, byte(len(userID)))
			hPay = append(hPay, userID...)
			wrap := func(ft byte, ch uint16, p []byte) []byte {
				var f []byte
				f = append(f, ft, byte(ch>>8), byte(ch))
				f = append(f, byte(len(p)>>24), byte(len(p)>>16), byte(len(p)>>8), byte(len(p)))
				f = append(f, p...)
				f = append(f, 0xce)
				return f
			}
			var out []byte
			out = append(out, wrap(1, 1, mPay)...)
			out = append(out, wrap(2, 1, hPay)...)
			out = append(out, wrap(3, 1, body)...)
			return out
		}
		mUID := mkBin("amqp-uid-1", mkAMQPPubWithUserID("guest"), "PUB_OK", recAt)
		mmUID := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmUID.Close()
		installRecordedAll(mmUID, []*models.Mock{mUID, mAMQPOther})
		mmUID.SetMocksWithWindow([]*models.Mock{mUID}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mmUID.SetExactMatching(true)
		mmUID.ServeExactTest("T-amqp-uid", []*models.Mock{mUID})
		coreUID, logsUID := observer.New(zapcore.InfoLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(coreUID), [][]byte{mkAMQPPubWithUserID("serviceuser")}, mmUID); err != nil || !ok || resp[0].Message[0].Data != "PUB_OK" {
			t.Fatalf("AMQP publish user_id guest->serviceuser must serve, got ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if logsUID.Len() == 0 {
			t.Fatalf("expected Info notice for AMQP user_id rename")
		}

		// 10. STOMP CONNECT login/passcode/host renames serve with notice,
		//     and two STOMP logins serve the exact one first.
		mkSTOMPConnect := func(host, login, passcode string) []byte {
			return []byte(fmt.Sprintf("CONNECT\naccept-version:1.2\nhost:%s\nlogin:%s\npasscode:%s\n\n\x00", host, login, passcode))
		}
		stompRec := mkSTOMPConnect("localhost", "admin", "admin")
		stompPassCI := mkSTOMPConnect("localhost", "admin", "secret")
		stompAllCI := mkSTOMPConnect("activemq", "artemis", "artemis")
		stompOther := mkSTOMPConnect("localhost", "ops", "opspass")

		for _, tc := range []struct {
			name string
			live []byte
		}{
			{"passcode_only", stompPassCI},
			{"login_passcode_host", stompAllCI},
		} {
			mSC := mkBin("stomp-conn-"+tc.name, stompRec, "CONNECTED_OK", recAt)
			mmSC := proxy.NewMockManager(nil, nil, zap.NewNop())
			installRecordedAll(mmSC, []*models.Mock{mSC})
			mmSC.SetMocksWithWindow([]*models.Mock{mSC}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
			mmSC.SetExactMatching(true)
			mmSC.ServeExactTest("T-stomp-conn-"+tc.name, []*models.Mock{mSC})
			coreSC, logsSC := observer.New(zapcore.InfoLevel)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(coreSC), [][]byte{tc.live}, mmSC)
			mmSC.Close()
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "CONNECTED_OK" {
				t.Fatalf("STOMP CONNECT %s must serve, got ok=%v resp=%+v err=%v", tc.name, ok, resp, err)
			}
			if logsSC.Len() == 0 {
				t.Fatalf("expected Info notice for STOMP CONNECT %s", tc.name)
			}
		}
		mSC1 := mkBin("stomp-conn-two-1", stompRec, "STOMP_ADMIN", recAt)
		mSC2 := mkBin("stomp-conn-two-2", stompOther, "STOMP_OPS", recAt.Add(time.Second))
		mmSCTwo := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmSCTwo.Close()
		installRecordedAll(mmSCTwo, []*models.Mock{mSC1, mSC2})
		mmSCTwo.SetMocksWithWindow([]*models.Mock{mSC1, mSC2}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mmSCTwo.SetExactMatching(true)
		mmSCTwo.ServeExactTest("T-stomp-conn-two", []*models.Mock{mSC1, mSC2})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{stompOther}, mmSCTwo); err != nil || !ok || resp[0].Message[0].Data != "STOMP_OPS" {
			t.Fatalf("two STOMP CONNECT exact (ops) got ok=%v resp=%+v err=%v, want STOMP_OPS", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{stompRec}, mmSCTwo); err != nil || !ok || resp[0].Message[0].Data != "STOMP_ADMIN" {
			t.Fatalf("two STOMP CONNECT exact (admin) got ok=%v resp=%+v err=%v, want STOMP_ADMIN", ok, resp, err)
		}

		// 11. MQTT CONNECT username/password/client_id renames serve with notice,
		//     and two MQTT logins serve the exact one first.
		mkMQTTConnect := func(clientID, user, pass string) []byte {
			appendStr := func(dst []byte, s string) []byte {
				dst = append(dst, byte(len(s)>>8), byte(len(s)))
				return append(dst, s...)
			}
			var body []byte
			body = appendStr(body, "MQTT")
			body = append(body, 4)    // protocol level 3.1.1
			body = append(body, 0xc2) // user + pass + clean session
			body = append(body, 0x00, 60)
			body = appendStr(body, clientID)
			body = appendStr(body, user)
			body = appendStr(body, pass)
			var pkt []byte
			pkt = append(pkt, 0x10) // CONNECT
			rem := len(body)
			for {
				b := byte(rem % 128)
				rem /= 128
				if rem > 0 {
					b |= 0x80
				}
				pkt = append(pkt, b)
				if rem == 0 {
					break
				}
			}
			return append(pkt, body...)
		}
		mqttRec := mkMQTTConnect("paho-local-01", "admin", "password")
		mqttCI := mkMQTTConnect("paho-ci-runner-99", "admin", "testpassword")
		mqttOther := mkMQTTConnect("paho-other-02", "worker", "workerpass")

		mMC := mkBin("mqtt-conn-1", mqttRec, "CONNACK_OK", recAt)
		mmMC := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmMC.Close()
		installRecordedAll(mmMC, []*models.Mock{mMC})
		mmMC.SetMocksWithWindow([]*models.Mock{mMC}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mmMC.SetExactMatching(true)
		mmMC.ServeExactTest("T-mqtt-conn-ci", []*models.Mock{mMC})
		coreMC, logsMC := observer.New(zapcore.InfoLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(coreMC), [][]byte{mqttCI}, mmMC); err != nil || !ok || resp[0].Message[0].Data != "CONNACK_OK" {
			t.Fatalf("MQTT CONNECT password->testpassword + client_id rename must serve, got ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if logsMC.Len() == 0 {
			t.Fatalf("expected Info notice for MQTT CONNECT credential/client_id rename")
		}

		mMC1 := mkBin("mqtt-conn-two-1", mqttRec, "MQTT_ADMIN", recAt)
		mMC2 := mkBin("mqtt-conn-two-2", mqttOther, "MQTT_WORKER", recAt.Add(time.Second))
		mmMCTwo := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmMCTwo.Close()
		installRecordedAll(mmMCTwo, []*models.Mock{mMC1, mMC2})
		mmMCTwo.SetMocksWithWindow([]*models.Mock{mMC1, mMC2}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mmMCTwo.SetExactMatching(true)
		mmMCTwo.ServeExactTest("T-mqtt-conn-two", []*models.Mock{mMC1, mMC2})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mqttOther}, mmMCTwo); err != nil || !ok || resp[0].Message[0].Data != "MQTT_WORKER" {
			t.Fatalf("two MQTT CONNECT exact (worker) got ok=%v resp=%+v err=%v, want MQTT_WORKER", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mqttRec}, mmMCTwo); err != nil || !ok || resp[0].Message[0].Data != "MQTT_ADMIN" {
			t.Fatalf("two MQTT CONNECT exact (admin) got ok=%v resp=%+v err=%v, want MQTT_ADMIN", ok, resp, err)
		}

		// 12. LDAP simple bind + uniform inbound-request password rule across login frames:
		//     - Changed password NOT in open test's inbound request (env/CI password) -> SERVED with notice.
		//     - Changed password IN open test's own inbound request (user signing in) -> REFUSED.
		mkLDAPSimpleBind := func(msgID byte, dn, password string) []byte {
			berTLV := func(tag byte, val []byte) []byte {
				var out []byte
				out = append(out, tag)
				if len(val) < 128 {
					out = append(out, byte(len(val)))
				} else {
					out = append(out, 0x81, byte(len(val)))
				}
				return append(out, val...)
			}
			var bindBody []byte
			bindBody = append(bindBody, berTLV(0x02, []byte{0x03})...) // version 3
			bindBody = append(bindBody, berTLV(0x04, []byte(dn))...)
			bindBody = append(bindBody, berTLV(0x80, []byte(password))...) // simple auth
			var msgBody []byte
			msgBody = append(msgBody, berTLV(0x02, []byte{msgID})...)
			msgBody = append(msgBody, berTLV(0x60, bindBody)...)
			return berTLV(0x30, msgBody)
		}
		ldapRec := mkLDAPSimpleBind(1, "cn=admin,dc=example,dc=com", "admin")
		ldapManagerCI := mkLDAPSimpleBind(2, "cn=admin,dc=example,dc=com", "adminpassword")
		ldapUserWrong := mkLDAPSimpleBind(2, "cn=alice,dc=example,dc=com", "wronguserpass")

		// (a) LDAP manager bind with CI password NOT in open test's request -> SERVED with notice.
		mLDAPEnv := mkBin("ldap-bind-env", ldapRec, "BIND_OK", recAt)
		mmLDAPEnv := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmLDAPEnv.Close()
		installRecordedAll(mmLDAPEnv, []*models.Mock{mLDAPEnv})
		mmLDAPEnv.SetMocksWithWindow([]*models.Mock{mLDAPEnv}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mmLDAPEnv.SetExactMatching(true)
		mmLDAPEnv.ServeExactTest("T-ldap-env", []*models.Mock{mLDAPEnv})
		ksEnv := dynamicval.NewKnownSet()
		ksEnv.AddInboundFieldValue("action", "list_users")
		ksEnv.Freeze()
		mmLDAPEnv.SetInboundOrigin(ksEnv, false)
		coreLE, logsLE := observer.New(zapcore.InfoLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(coreLE), [][]byte{ldapManagerCI}, mmLDAPEnv); err != nil || !ok || resp[0].Message[0].Data != "BIND_OK" {
			t.Fatalf("LDAP manager bind with env password not in inbound request must serve, got ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if logsLE.Len() == 0 {
			t.Fatalf("expected Info notice for LDAP manager bind password change")
		}

		// (b) LDAP user bind where live password stands in open test's inbound request -> REFUSED.
		mLDAPUser := mkBin("ldap-bind-user", mkLDAPSimpleBind(1, "cn=alice,dc=example,dc=com", "gooduserpass"), "BIND_OK", recAt)
		mmLDAPUser := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmLDAPUser.Close()
		installRecordedAll(mmLDAPUser, []*models.Mock{mLDAPUser})
		mmLDAPUser.SetMocksWithWindow([]*models.Mock{mLDAPUser}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mmLDAPUser.SetExactMatching(true)
		mmLDAPUser.ServeExactTest("T-ldap-user", []*models.Mock{mLDAPUser})
		ksUser := dynamicval.NewKnownSet()
		ksUser.AddInboundFieldValue("password", "wronguserpass")
		ksUser.Freeze()
		mmLDAPUser.SetInboundOrigin(ksUser, false)
		if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{ldapUserWrong}, mmLDAPUser); ok {
			t.Fatalf("LDAP bind with wrong password from open test inbound request MUST refuse")
		}

		// (c) Real inbound request builder path across ALL 6 logins (ClickHouse, Neo4j,
		//     RabbitMQ, STOMP, MQTT, LDAP):
		//     1. 40 KB request body + changed CI password -> SERVED with notice.
		//     2. JSON body with key "password" + live CI password literally "password" -> SERVED with notice.
		//     3. Real sign-in JSON {"password":"<live>"} -> REFUSED.
		buildRealInbound := func(body string) *dynamicval.KnownSet {
			ks := dynamicval.NewKnownSet()
			ks.AddInbound(body)
			ks.AddInboundTokensFromText(body)
			ks.Freeze()
			return ks
		}
		bigBody40KB := fmt.Sprintf(`{"action":"bulk_import","blob":"%s"}`, strings.Repeat("a", 40960))
		keyNamedPasswordBody := `{"email":"a@b.com","password":"unrelated_user_pass"}`

		allSixLogins := []struct {
			name     string
			rec      []byte
			liveCI   []byte
			liveWord []byte
			liveSign []byte
			signPass string
		}{
			{
				name:     "clickhouse_hello",
				rec:      helloRecAnalytics,
				liveCI:   mkClickHouseHello("clickhouse-go-linux", "analytics", "default", "cienvpass1"),
				liveWord: mkClickHouseHello("clickhouse-go-linux", "analytics", "default", "password"),
				liveSign: mkClickHouseHello("clickhouse-go-linux", "analytics", "default", "userpass5"),
				signPass: "userpass5",
			},
			{
				name:     "bolt_logon",
				rec:      mkBoltAuth(0x6a, [][2]string{{"scheme", "basic"}, {"principal", "neo4j"}, {"credentials", "recsecret"}}),
				liveCI:   mkBoltAuth(0x6a, [][2]string{{"scheme", "basic"}, {"principal", "neo4j"}, {"credentials", "cienvpass2"}}),
				liveWord: mkBoltAuth(0x6a, [][2]string{{"scheme", "basic"}, {"principal", "neo4j"}, {"credentials", "password"}}),
				liveSign: mkBoltAuth(0x6a, [][2]string{{"scheme", "basic"}, {"principal", "neo4j"}, {"credentials", "userpass1"}}),
				signPass: "userpass1",
			},
			{
				name:     "amqp_start_ok",
				rec:      amqpRec,
				liveCI:   mkAMQPStartOK("PLAIN", "\x00guest\x00cienvpass3"),
				liveWord: mkAMQPStartOK("PLAIN", "\x00guest\x00password"),
				liveSign: mkAMQPStartOK("PLAIN", "\x00guest\x00userpass4"),
				signPass: "userpass4",
			},
			{
				name:     "stomp_connect",
				rec:      stompRec,
				liveCI:   mkSTOMPConnect("localhost", "admin", "cienvpass4"),
				liveWord: mkSTOMPConnect("localhost", "admin", "password"),
				liveSign: mkSTOMPConnect("localhost", "admin", "userpass2"),
				signPass: "userpass2",
			},
			{
				name:     "mqtt_connect",
				rec:      mkMQTTConnect("paho-local-01", "admin", "recsecret"),
				liveCI:   mkMQTTConnect("paho-local-01", "admin", "cienvpass5"),
				liveWord: mkMQTTConnect("paho-local-01", "admin", "password"),
				liveSign: mkMQTTConnect("paho-local-01", "admin", "userpass3"),
				signPass: "userpass3",
			},
			{
				name:     "ldap_bind",
				rec:      ldapRec,
				liveCI:   mkLDAPSimpleBind(2, "cn=admin,dc=example,dc=com", "cienvpass6"),
				liveWord: mkLDAPSimpleBind(2, "cn=admin,dc=example,dc=com", "password"),
				liveSign: mkLDAPSimpleBind(2, "cn=admin,dc=example,dc=com", "userpass6"),
				signPass: "userpass6",
			},
		}
		for _, tc := range allSixLogins {
			// Row 1: 40 KB request body + changed CI password -> SERVED with notice.
			m40 := mkBin("inb40-"+tc.name, tc.rec, "LOGIN_OK", recAt)
			mm40 := proxy.NewMockManager(nil, nil, zap.NewNop())
			installRecordedAll(mm40, []*models.Mock{m40})
			mm40.SetMocksWithWindow([]*models.Mock{m40}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
			mm40.SetExactMatching(true)
			mm40.ServeExactTest("T-inb40-"+tc.name, []*models.Mock{m40})
			mm40.SetInboundOrigin(buildRealInbound(bigBody40KB), false)
			core40, logs40 := observer.New(zapcore.InfoLevel)
			ok40, resp40, err40 := generic.FuzzyMatchForTest(ctx, zap.New(core40), [][]byte{tc.liveCI}, mm40)
			mm40.Close()
			if err40 != nil || !ok40 || len(resp40) == 0 || resp40[0].Message[0].Data != "LOGIN_OK" {
				t.Fatalf("%s with 40 KB inbound body must serve CI password: ok=%v resp=%+v err=%v", tc.name, ok40, resp40, err40)
			}
			if logs40.Len() == 0 {
				t.Fatalf("%s with 40 KB inbound body expected Info notice", tc.name)
			}

			// Row 2: JSON body with key "password" + live CI password literally "password" -> SERVED with notice.
			mKey := mkBin("inbkey-"+tc.name, tc.rec, "LOGIN_OK", recAt)
			mmKey := proxy.NewMockManager(nil, nil, zap.NewNop())
			installRecordedAll(mmKey, []*models.Mock{mKey})
			mmKey.SetMocksWithWindow([]*models.Mock{mKey}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
			mmKey.SetExactMatching(true)
			mmKey.ServeExactTest("T-inbkey-"+tc.name, []*models.Mock{mKey})
			mmKey.SetInboundOrigin(buildRealInbound(keyNamedPasswordBody), false)
			coreKey, logsKey := observer.New(zapcore.InfoLevel)
			okKey, respKey, errKey := generic.FuzzyMatchForTest(ctx, zap.New(coreKey), [][]byte{tc.liveWord}, mmKey)
			mmKey.Close()
			if errKey != nil || !okKey || len(respKey) == 0 || respKey[0].Message[0].Data != "LOGIN_OK" {
				t.Fatalf("%s with JSON key 'password' must serve CI password 'password': ok=%v resp=%+v err=%v", tc.name, okKey, respKey, errKey)
			}
			if logsKey.Len() == 0 {
				t.Fatalf("%s with JSON key 'password' expected Info notice", tc.name)
			}

			// Row 3: Real sign-in JSON {"password":"<live>"} -> REFUSED.
			mSign := mkBin("inbsign-"+tc.name, tc.rec, "LOGIN_OK", recAt)
			mmSign := proxy.NewMockManager(nil, nil, zap.NewNop())
			installRecordedAll(mmSign, []*models.Mock{mSign})
			mmSign.SetMocksWithWindow([]*models.Mock{mSign}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
			mmSign.SetExactMatching(true)
			mmSign.ServeExactTest("T-inbsign-"+tc.name, []*models.Mock{mSign})
			mmSign.SetInboundOrigin(buildRealInbound(fmt.Sprintf(`{"email":"alice@example.com","password":"%s"}`, tc.signPass)), false)
			okSign, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tc.liveSign}, mmSign)
			mmSign.Close()
			if okSign {
				t.Fatalf("%s login with changed password standing in sign-in JSON MUST refuse", tc.name)
			}
		}
	})
}
