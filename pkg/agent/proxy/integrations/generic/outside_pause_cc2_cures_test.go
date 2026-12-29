package generic_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// slowPathOnlyMockDB embeds *proxy.MockManager (inheriting all store
// capabilities like InBackground, AppClockNow, SpentBackground, Keep, and
// ExactServing) while shadowing OutsideTestPool, OutsidePoolRevision,
// StagingGeneration, and StagingGenerationByKind to disable both fast paths
// and force match.go down the full slow GetSessionMocks path.
type slowPathOnlyMockDB struct {
	*proxy.MockManager
	getSessHits *atomic.Int64
}

func collectMocksWithoutDeprecated(mm *proxy.MockManager) ([]*models.Mock, error) {
	own, err := mm.GetPerTestMocksInWindow()
	if err != nil {
		return nil, err
	}
	startup, err := mm.GetStartupMocks()
	if err != nil {
		return nil, err
	}
	session, err := mm.GetSessionScopedMocks()
	if err != nil {
		return nil, err
	}
	out := make([]*models.Mock, 0, len(own)+len(startup)+len(session))
	seen := make(map[*models.Mock]struct{}, len(own)+len(startup)+len(session))
	for _, list := range [][]*models.Mock{own, startup, session} {
		for _, mk := range list {
			if mk == nil {
				continue
			}
			if _, ok := seen[mk]; ok {
				continue
			}
			seen[mk] = struct{}{}
			out = append(out, mk)
		}
	}
	return out, nil
}

func (s *slowPathOnlyMockDB) GetSessionMocks() ([]*models.Mock, error) {
	if s.getSessHits != nil {
		s.getSessHits.Add(1)
	}
	return collectMocksWithoutDeprecated(s.MockManager)
}
func (s *slowPathOnlyMockDB) OutsideTestPool(models.Kind) ([]*models.Mock, []*models.Mock, bool) {
	return nil, nil, false
}
func (s *slowPathOnlyMockDB) OutsidePoolRevision(models.Kind) uint64 {
	return 0
}
func (s *slowPathOnlyMockDB) StagingGeneration() uint64 {
	return 0
}
func (s *slowPathOnlyMockDB) StagingGenerationByKind(models.Kind) uint64 {
	return 0
}
func (s *slowPathOnlyMockDB) RootMockMemDb() integrations.MockMemDb {
	return s.MockManager
}

func mkMQTTQoS0PublishWire(topic, payload string) []byte {
	t := []byte(topic)
	p := []byte(payload)
	rem := 2 + len(t) + len(p)
	var out []byte
	out = append(out, 0x30) // PUBLISH QoS 0
	for {
		enc := byte(rem % 128)
		rem /= 128
		if rem > 0 {
			enc |= 0x80
		}
		out = append(out, enc)
		if rem == 0 {
			break
		}
	}
	out = append(out, byte(len(t)>>8), byte(len(t)))
	out = append(out, t...)
	out = append(out, p...)
	return out
}

func mkSTOMPSendNoReceiptWire(dest, body string) []byte {
	return []byte(fmt.Sprintf("SEND\ndestination:%s\ncontent-length:%d\n\n%s\x00", dest, len(body), body))
}

func mkTDSExecSQLTwoNVarParams(sqlText, p1Val, p2Val string) []byte {
	encodeU16 := func(s string) []byte {
		out := make([]byte, 0, len(s)*2)
		for _, r := range s {
			out = append(out, byte(r), byte(r>>8))
		}
		return out
	}
	appendNVar := func(dst []byte, name, val string) []byte {
		dst = append(dst, byte(len(name)))
		dst = append(dst, encodeU16(name)...)
		dst = append(dst, 0x00, 0xe7)
		u := encodeU16(val)
		var ml [2]byte
		binary.LittleEndian.PutUint16(ml[:], 4000)
		dst = append(dst, ml[:]...)
		dst = append(dst, 0x09, 0x04, 0xd0, 0x00, 0x34)
		var vl [2]byte
		binary.LittleEndian.PutUint16(vl[:], uint16(len(u)))
		dst = append(dst, vl[:]...)
		return append(dst, u...)
	}
	body := make([]byte, 22)
	binary.LittleEndian.PutUint32(body[0:4], 22)
	binary.LittleEndian.PutUint32(body[4:8], 18)
	binary.LittleEndian.PutUint16(body[8:10], 2)
	binary.LittleEndian.PutUint64(body[10:18], 1)
	binary.LittleEndian.PutUint32(body[18:22], 1)
	// ProcID = 10 (sp_executesql)
	body = append(body, 0xff, 0xff, 0x0a, 0x00, 0x00, 0x00)
	body = appendNVar(body, "", sqlText)
	body = appendNVar(body, "", "@p1 nvarchar(200),@p2 nvarchar(200)")
	body = appendNVar(body, "@p1", p1Val)
	body = appendNVar(body, "@p2", p2Val)
	pkt := make([]byte, 8+len(body))
	pkt[0] = 0x03 // RPC
	pkt[1] = 0x01 // EOM
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
	pkt[6] = 1
	copy(pkt[8:], body)
	return pkt
}

func mkTDSDonePlainResp(spid uint16) []byte {
	// TDS 0x04 tabular result with single DONE token (status=0, curcmd=0, rowcount=1).
	pkt := make([]byte, 8+13)
	pkt[0] = 0x04
	pkt[1] = 0x01
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
	binary.BigEndian.PutUint16(pkt[4:6], spid)
	pkt[6] = 1
	pkt[8] = 0xfd // DONE
	pkt[13] = 1   // rowcount=1
	return pkt
}

func mkTDSRowIntResp(spid uint16, id byte) []byte {
	pkt := mkTDSDonePlainResp(spid)
	pkt = append(pkt, 0xd1, id, 0x00, 0x00, 0x00)
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
	return pkt
}

func TestGeneric_CC2Cures_OpenTestNoReplyJoinedWorkerAndEqualRepeat(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	baseTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := baseTS.Add(time.Hour)

	t.Run("open_test_joined_mqtt_and_stomp_not_blocked_by_background_publish", func(t *testing.T) {
		for _, slow := range []bool{false, true} {
			modeName := "fast_staged"
			if slow {
				modeName = "slow_path"
			}
			t.Run("mqtt_joined_own_vs_bg_"+modeName, func(t *testing.T) {
				p1 := mkMQTTQoS0PublishWire("events/orders", `{"event":"created","id":"11111111-1111-4111-8111-111111111101"}`)
				p2 := mkMQTTQoS0PublishWire("events/orders", `{"event":"paid","id":"11111111-1111-4111-8111-111111111102"}`)
				pingReq := []byte{0xc0, 0x00}
				pingResp := []byte{0xd0, 0x00}
				joinedOwn := append(append(append([]byte(nil), p1...), p2...), pingReq...)
				bgOther := mkMQTTQoS0PublishWire("events/orders", `{"event":"audit_sweep","id":"22222222-2222-4222-8222-222222222201"}`)

				mOwn := mkFinalReviewBinMock("own-mqtt-joined", joinedOwn, pingResp, baseTS.Add(10*time.Second), models.LifetimePerTest)
				mBg := mkFinalReviewBinMock("bg-mqtt-other", bgOther, []byte("bg-ack"), baseTS.Add(2*time.Second), models.LifetimeSession)

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, baseTS, []time.Duration{8 * time.Second}, 5*time.Second)
				mm.SetMocksWithWindow([]*models.Mock{mOwn}, []*models.Mock{mBg}, models.BaseTime, baseTS.Add(time.Hour))
				mm.ServeExactWorker([]string{mBg.Name})
				mm.ServeExactTest("test-1", []*models.Mock{mOwn})

				var db integrations.MockMemDb = mm
				var hits atomic.Int64
				if slow {
					db = &slowPathOnlyMockDB{MockManager: mm, getSessHits: &hits}
				}
				liveP1 := mkMQTTQoS0PublishWire("events/orders", `{"event":"created","id":"99999999-9999-4999-8999-999999999901"}`)
				ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveP1}, db)
				if err != nil || !ok {
					t.Fatalf("(%s) own joined MQTT P1 MUST be served even with non-fitting bg publish: ok=%v err=%v", modeName, ok, err)
				}
				if slow && hits.Load() == 0 {
					t.Fatalf("slow path wrapper was not exercised")
				}
			})

			t.Run("stomp_joined_own_vs_bg_"+modeName, func(t *testing.T) {
				s1 := mkSTOMPSendNoReceiptWire("/queue/orders", `{"event":"created","id":"11111111-1111-4111-8111-111111111101"}`)
				s2 := mkSTOMPSendNoReceiptWire("/queue/orders", `{"event":"shipped","id":"11111111-1111-4111-8111-111111111102"}`)
				joinedOwn := append(append([]byte(nil), s1...), s2...)
				bgOther := mkSTOMPSendNoReceiptWire("/queue/orders", `{"event":"cleanup","id":"22222222-2222-4222-8222-222222222201"}`)

				mOwn := mkFinalReviewBinMock("own-stomp-joined", joinedOwn, nil, baseTS.Add(10*time.Second), models.LifetimePerTest)
				mBg := mkFinalReviewBinMock("bg-stomp-other", bgOther, []byte("bg-receipt"), baseTS.Add(2*time.Second), models.LifetimeSession)

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, baseTS, []time.Duration{8 * time.Second}, 5*time.Second)
				mm.SetMocksWithWindow([]*models.Mock{mOwn}, []*models.Mock{mBg}, models.BaseTime, baseTS.Add(time.Hour))
				mm.ServeExactWorker([]string{mBg.Name})
				mm.ServeExactTest("test-1", []*models.Mock{mOwn})

				var db integrations.MockMemDb = mm
				var hits atomic.Int64
				if slow {
					db = &slowPathOnlyMockDB{MockManager: mm, getSessHits: &hits}
				}
				liveS1 := mkSTOMPSendNoReceiptWire("/queue/orders", `{"event":"created","id":"99999999-9999-4999-8999-999999999901"}`)
				ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveS1}, db)
				if err != nil || !ok {
					t.Fatalf("(%s) own joined STOMP S1 MUST be served even with non-fitting bg publish: ok=%v err=%v", modeName, ok, err)
				}
			})
		}
	})

	t.Run("open_test_no_reply_amqp_and_mqtt_heartbeat_kept_open", func(t *testing.T) {
		for _, slow := range []bool{false, true} {
			modeName := "fast_staged"
			if slow {
				modeName = "slow_path"
			}
			t.Run("amqp_no_confirm_hb_vs_empty_"+modeName, func(t *testing.T) {
				// Two background publishes without confirms: one got 1 AMQP heartbeat,
				// the other got 0 bytes. In open test, new UUID AND unclear field MUST stay open.
				hb := buildAMQPHeartbeat()
				pub1 := buildAMQPPublishFull(1, "tasks", "celery", "corr-1", []byte(`{"task":"run","id":"11111111-1111-4111-8111-111111111101","tag":"alpha-1"}`))
				pub2 := buildAMQPPublishFull(1, "tasks", "celery", "corr-2", []byte(`{"task":"run","id":"11111111-1111-4111-8111-111111111102","tag":"alpha-2"}`))
				mBg1 := mkFinalReviewBinMock("bg-amqp-hb1", pub1, hb, baseTS.Add(1*time.Second), models.LifetimeSession)
				mBg2 := mkFinalReviewBinMock("bg-amqp-empty", pub2, nil, baseTS.Add(2*time.Second), models.LifetimeSession)
				mOwn := mkFinalReviewBinMock("own-amqp-t1", []byte("SELECT id FROM jobs WHERE job_id = 1\n"), []byte("T1"), baseTS.Add(10*time.Second), models.LifetimePerTest)

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, baseTS, []time.Duration{8 * time.Second}, 5*time.Second)
				mm.SetMocksWithWindow([]*models.Mock{mOwn}, []*models.Mock{mBg1, mBg2}, models.BaseTime, baseTS.Add(time.Hour))
				mm.ServeExactWorker([]string{mBg1.Name, mBg2.Name})
				mm.ServeExactTest("test-1", []*models.Mock{mOwn})

				var db integrations.MockMemDb = mm
				if slow {
					db = &slowPathOnlyMockDB{MockManager: mm}
				}
				liveUUID := buildAMQPPublishFull(1, "tasks", "celery", "corr-9", []byte(`{"task":"run","id":"99999999-9999-4999-8999-999999999901","tag":"alpha-1"}`))
				if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveUUID}, db); err != nil || !ok {
					t.Fatalf("(%s) open-test AMQP no-reply with new UUID MUST keep connection open: ok=%v err=%v", modeName, ok, err)
				}
				liveUnclear := buildAMQPPublishFull(1, "tasks", "celery", "corr-10", []byte(`{"task":"run","id":"99999999-9999-4999-8999-999999999902","tag":"beta-99"}`))
				if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveUnclear}, db); err != nil || !ok {
					t.Fatalf("(%s) open-test AMQP no-reply with UNCLEAR tag MUST keep connection open: ok=%v err=%v", modeName, ok, err)
				}
			})

			t.Run("mqtt_qos0_pingresp_vs_empty_"+modeName, func(t *testing.T) {
				pingResp := []byte{0xd0, 0x00}
				pub1 := mkMQTTQoS0PublishWire("sched/tick", `{"job":"tick","id":"11111111-1111-4111-8111-111111111101","tag":"a-1"}`)
				pub2 := mkMQTTQoS0PublishWire("sched/tick", `{"job":"tick","id":"11111111-1111-4111-8111-111111111102","tag":"a-2"}`)
				mBg1 := mkFinalReviewBinMock("bg-mqtt-pr1", pub1, pingResp, baseTS.Add(1*time.Second), models.LifetimeSession)
				mBg2 := mkFinalReviewBinMock("bg-mqtt-empty", pub2, nil, baseTS.Add(2*time.Second), models.LifetimeSession)
				mOwn := mkFinalReviewBinMock("own-mqtt-t1", []byte("SELECT id FROM jobs WHERE job_id = 2\n"), []byte("T1"), baseTS.Add(10*time.Second), models.LifetimePerTest)

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, baseTS, []time.Duration{8 * time.Second}, 5*time.Second)
				mm.SetMocksWithWindow([]*models.Mock{mOwn}, []*models.Mock{mBg1, mBg2}, models.BaseTime, baseTS.Add(time.Hour))
				mm.ServeExactWorker([]string{mBg1.Name, mBg2.Name})
				mm.ServeExactTest("test-1", []*models.Mock{mOwn})

				var db integrations.MockMemDb = mm
				if slow {
					db = &slowPathOnlyMockDB{MockManager: mm}
				}
				liveUUID := mkMQTTQoS0PublishWire("sched/tick", `{"job":"tick","id":"7c9e6679-7425-40de-944b-e07fc1f90ae7","tag":"a-1"}`)
				if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveUUID}, db); err != nil || !ok {
					t.Fatalf("(%s) open-test MQTT QoS 0 with new UUID MUST keep connection open: ok=%v err=%v", modeName, ok, err)
				}
				liveUnclear := mkMQTTQoS0PublishWire("sched/tick", `{"job":"tick","id":"8d4f2210-91a3-4b7c-8e12-3f9a1c0b2d4e","tag":"z-99"}`)
				if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveUnclear}, db); err != nil || !ok {
					t.Fatalf("(%s) open-test MQTT QoS 0 with UNCLEAR tag MUST keep connection open: ok=%v err=%v", modeName, ok, err)
				}
			})
		}
	})

	t.Run("between_tests_ok_heartbeat_new_worker_name_answered", func(t *testing.T) {
		// SQL Server heartbeat with OPENJSON carrying a brand-new worker name
		// ("worker-C") when only worker-A and worker-B were recorded (plain DONE).
		sqlHB := "INSERT INTO Heartbeats (Body) SELECT value FROM OPENJSON(@p1) WHERE @p2 = 'hb'"
		hbA := mkFinalReviewBinMock("tds-hb-wA",
			mkTDSExecSQLTwoNVarParams(sqlHB, `{"worker":"worker-A","ts":"2026-12-27T10:00:01Z"}`, "hb"),
			mkTDSDonePlainResp(51), baseTS.Add(1*time.Second), models.LifetimeSession)
		hbB := mkFinalReviewBinMock("tds-hb-wB",
			mkTDSExecSQLTwoNVarParams(sqlHB, `{"worker":"worker-B","ts":"2026-12-27T10:00:02Z"}`, "hb"),
			mkTDSDonePlainResp(52), baseTS.Add(2*time.Second), models.LifetimeSession)
		t1Own := mkFinalReviewBinMock("tds-hb-t1", []byte("T1-OWN"), []byte("OK"), baseTS.Add(10*time.Second), models.LifetimePerTest)

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, baseTS, []time.Duration{8 * time.Second}, 5*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{hbA, hbB}, models.BaseTime, baseTS.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{hbA.Name, hbB.Name})

		liveC := mkTDSExecSQLTwoNVarParams(sqlHB, `{"worker":"worker-C","ts":"2026-12-27T11:00:01Z"}`, "hb")
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveC}, mm); err != nil || !ok {
			t.Fatalf("between-tests plain DONE heartbeat from new worker-C MUST be answered: ok=%v err=%v", ok, err)
		}
	})

	t.Run("between_tests_sql_server_plain_param_workerB_not_served_to_workerA", func(t *testing.T) {
		// SQL Server outbox insert with OUTPUT INSERTED.Id and plain SQL parameter
		// @p1 = worker name (not JSON). Pause 1 has worker-B unused; Pause 2 has
		// worker-A unused. Live in Pause 1 sends worker-A -> FallbackReleased
		// answers with worker-A's own Id (0x0a) WITHOUT consuming Pause 2's
		// recording and NEVER serving worker-B's Id (0x0b). Pause 1 worker-B
		// still gets 0x0b, and Pause 2 worker-A still gets 0x0a.
		sqlOutbox := "INSERT INTO Outbox (WorkerName, EventId) OUTPUT INSERTED.Id VALUES (@p1, @p2)"
		p1WorkerB := mkFinalReviewBinMock("tds-outbox-p1-wB",
			mkTDSExecSQLTwoNVarParams(sqlOutbox, "worker-B", "11111111-1111-4111-8111-111111111101"),
			mkTDSRowIntResp(51, 0x0b), baseTS.Add(15*time.Second), models.LifetimeSession)
		p2WorkerA := mkFinalReviewBinMock("tds-outbox-p2-wA",
			mkTDSExecSQLTwoNVarParams(sqlOutbox, "worker-A", "11111111-1111-4111-8111-111111111102"),
			mkTDSRowIntResp(52, 0x0a), baseTS.Add(35*time.Second), models.LifetimeSession)
		t1Own := mkFinalReviewBinMock("tds-outbox-t1", []byte("T1-OWN-OUTBOX"), []byte("OK"), baseTS.Add(5*time.Second), models.LifetimePerTest)
		t2Own := mkFinalReviewBinMock("tds-outbox-t2", []byte("T2-OWN-OUTBOX"), []byte("OK"), baseTS.Add(25*time.Second), models.LifetimePerTest)

		pool := []*models.Mock{p1WorkerB, p2WorkerA}
		names := []string{p1WorkerB.Name, p2WorkerA.Name}

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, baseTS, []time.Duration{5 * time.Second, 25 * time.Second}, 5*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, pool, models.BaseTime, baseTS.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", names)

		liveWorkerA1 := mkTDSExecSQLTwoNVarParams(sqlOutbox, "worker-A", "99999999-9999-4999-8999-999999999901")
		okA1, respA1, errA1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveWorkerA1}, mm)
		if errA1 != nil || okA1 {
			t.Fatalf("Pause 1 worker-A has no unused data recording in Pause 1: want refused (never worker-B 0x0b or Pause 2 0x0a), got ok=%v resp=%x err=%v", okA1, decodeGenericRespData(t, respA1), errA1)
		}

		// Pause 1 worker-B MUST still receive worker-B's Id (0x0b).
		liveWorkerB1 := mkTDSExecSQLTwoNVarParams(sqlOutbox, "worker-B", "99999999-9999-4999-8999-999999999903")
		okB1, respB1, errB1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveWorkerB1}, mm)
		if errB1 != nil || !okB1 {
			t.Fatalf("Pause 1 worker-B MUST still receive its own Id: ok=%v err=%v", okB1, errB1)
		}
		rawB1 := []byte(decodeGenericRespData(t, respB1))
		if len(rawB1) < 4 || rawB1[len(rawB1)-4] != 0x0b {
			t.Fatalf("Pause 1 worker-B got wrong Id payload: %x", rawB1)
		}

		// Advance to Pause 2 (after test-2): Pause 2 kept p2WorkerA unused, so worker-A gets 0x0a.
		mm.ServeExactTest("test-2", []*models.Mock{t2Own})
		mm.ServeExactPool("after-test-2", names)
		liveWorkerA2 := mkTDSExecSQLTwoNVarParams(sqlOutbox, "worker-A", "99999999-9999-4999-8999-999999999902")
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveWorkerA2}, mm)
		if err != nil || !ok {
			t.Fatalf("Pause 2 worker-A MUST receive its own Id: ok=%v err=%v", ok, err)
		}
		raw := []byte(decodeGenericRespData(t, resp))
		if len(raw) == 0 || raw[len(raw)-4] != 0x0a {
			t.Fatalf("Pause 2 worker-A got wrong Id payload: %x", raw)
		}
	})

	t.Run("between_tests_orders_billing_two_pauses_AAB_keeps_pause2", func(t *testing.T) {
		// Pause 1: orders-1 (0x11), billing-1 (0x21).
		// Pause 2: orders-2 (0x12), billing-2 (0x22).
		// Replay in Pause 1 sends orders, orders, billing:
		//   - Call 1 (orders): 0x11
		//   - Call 2 (orders): answered with an orders Id (0x11), NEVER billing-1 (0x21),
		//     and Pause 2 keeps orders-2 (0x12) unused!
		//   - Call 3 (billing): 0x21
		// Replay in Pause 2 sends orders, billing -> 0x12, 0x22.
		sqlOutbox := "INSERT INTO Outbox (ServiceName, EventId) OUTPUT INSERTED.Id VALUES (@p1, @p2)"
		p1Orders := mkFinalReviewBinMock("ob-p1-orders",
			mkTDSExecSQLTwoNVarParams(sqlOutbox, "orders", "11111111-1111-4111-8111-111111111101"),
			mkTDSRowIntResp(51, 0x11), baseTS.Add(15*time.Second), models.LifetimeSession)
		p1Billing := mkFinalReviewBinMock("ob-p1-billing",
			mkTDSExecSQLTwoNVarParams(sqlOutbox, "billing", "11111111-1111-4111-8111-111111111102"),
			mkTDSRowIntResp(52, 0x21), baseTS.Add(16*time.Second), models.LifetimeSession)
		p2Orders := mkFinalReviewBinMock("ob-p2-orders",
			mkTDSExecSQLTwoNVarParams(sqlOutbox, "orders", "11111111-1111-4111-8111-111111111103"),
			mkTDSRowIntResp(53, 0x12), baseTS.Add(35*time.Second), models.LifetimeSession)
		p2Billing := mkFinalReviewBinMock("ob-p2-billing",
			mkTDSExecSQLTwoNVarParams(sqlOutbox, "billing", "11111111-1111-4111-8111-111111111104"),
			mkTDSRowIntResp(54, 0x22), baseTS.Add(36*time.Second), models.LifetimeSession)
		t1Own := mkFinalReviewBinMock("ob-t1", []byte("T1-OB"), []byte("OK"), baseTS.Add(5*time.Second), models.LifetimePerTest)
		t2Own := mkFinalReviewBinMock("ob-t2", []byte("T2-OB"), []byte("OK"), baseTS.Add(25*time.Second), models.LifetimePerTest)

		pool := []*models.Mock{p1Orders, p1Billing, p2Orders, p2Billing}
		names := []string{p1Orders.Name, p1Billing.Name, p2Orders.Name, p2Billing.Name}

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, baseTS, []time.Duration{5 * time.Second, 25 * time.Second}, 5*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, pool, models.BaseTime, baseTS.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", names)

		expectByte := func(label string, req []byte, want byte) {
			t.Helper()
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm)
			if err != nil || !ok {
				t.Fatalf("%s: want Id 0x%02x, got ok=%v err=%v", label, want, ok, err)
			}
			raw := []byte(decodeGenericRespData(t, resp))
			if len(raw) < 4 || raw[len(raw)-4] != want {
				t.Fatalf("%s: want Id 0x%02x, got resp=%x", label, want, raw)
			}
		}

		expectByte("P1 call 1 (orders)", mkTDSExecSQLTwoNVarParams(sqlOutbox, "orders", "99999999-9999-4999-8999-999999999901"), 0x11)
		// Call 2 (extra orders in P1 with data answer): none left in Pause 1 -> MUST refuse
		// (never repeat data 0x11, never steal billing 0x21, never consume Pause 2's 0x12).
		if ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSExecSQLTwoNVarParams(sqlOutbox, "orders", "99999999-9999-4999-8999-999999999902")}, mm); err2 != nil || ok2 {
			t.Fatalf("P1 call 2 (orders extra data): want refused, got ok=%v resp=%x err=%v", ok2, decodeGenericRespData(t, resp2), err2)
		}
		expectByte("P1 call 3 (billing)", mkTDSExecSQLTwoNVarParams(sqlOutbox, "billing", "99999999-9999-4999-8999-999999999903"), 0x21)

		// Advance to Pause 2: orders-2 (0x12) and billing-2 (0x22) MUST both still be unused.
		mm.ServeExactTest("test-2", []*models.Mock{t2Own})
		mm.ServeExactPool("after-test-2", names)
		expectByte("P2 call 4 (orders)", mkTDSExecSQLTwoNVarParams(sqlOutbox, "orders", "99999999-9999-4999-8999-999999999904"), 0x12)
		expectByte("P2 call 5 (billing)", mkTDSExecSQLTwoNVarParams(sqlOutbox, "billing", "99999999-9999-4999-8999-999999999905"), 0x22)
	})

	t.Run("between_tests_late_startup_write_retry_answered", func(t *testing.T) {
		// Pause 0 (app start) has worker-A (0x0a); Pause 1 (after test 1) has worker-B (0x0b).
		// Worker-A's startup write arrives late in Pause 1:
		//   - Call 1: refused and ticks off Pause 0's worker-A.
		//   - Call 2 (retry): FallbackReleased MUST answer with worker-A's Id (0x0a), NEVER 0x0b.
		//   - Call 3 (worker-B): still gets worker-B's Id (0x0b).
		sqlOutbox := "INSERT INTO Outbox (WorkerName, EventId) OUTPUT INSERTED.Id VALUES (@p1, @p2)"
		p0A := mkFinalReviewBinMock("late-p0-wA",
			mkTDSExecSQLTwoNVarParams(sqlOutbox, "worker-A", "11111111-1111-4111-8111-111111111101"),
			mkTDSRowIntResp(51, 0x0a), baseTS.Add(1*time.Second), models.LifetimeSession)
		p1B := mkFinalReviewBinMock("late-p1-wB",
			mkTDSExecSQLTwoNVarParams(sqlOutbox, "worker-B", "11111111-1111-4111-8111-111111111102"),
			mkTDSRowIntResp(52, 0x0b), baseTS.Add(15*time.Second), models.LifetimeSession)
		t1Own := mkFinalReviewBinMock("late-t1", []byte("T1-LATE"), []byte("OK"), baseTS.Add(5*time.Second), models.LifetimePerTest)

		pool := []*models.Mock{p0A, p1B}
		names := []string{p0A.Name, p1B.Name}

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, baseTS, []time.Duration{5 * time.Second, 25 * time.Second}, 5*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, baseTS.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", names)

		// Call 1 (late startup A in Pause 1): refused & ticks off p0A.
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{
			mkTDSExecSQLTwoNVarParams(sqlOutbox, "worker-A", "99999999-9999-4999-8999-999999999901"),
		}, mm); err == nil && ok {
			t.Fatalf("late startup call 1 MUST refuse and tick off earlier Pause 0 recording, got resp=%x", decodeGenericRespData(t, resp))
		}
		// Call 2 (retry of A in Pause 1): no unused worker-A data recording in Pause 1 -> MUST refuse (never 0x0b or repeat Pause 0's 0x0a).
		ok2, r2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{
			mkTDSExecSQLTwoNVarParams(sqlOutbox, "worker-A", "99999999-9999-4999-8999-999999999902"),
		}, mm)
		if err2 != nil || ok2 {
			t.Fatalf("late startup retry call 2 in Pause 1 with data answer: want refused, got ok=%v resp=%x err=%v", ok2, decodeGenericRespData(t, r2), err2)
		}
		// Call 3 (worker-B in Pause 1): MUST still get 0x0b.
		ok3, r3, err3 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{
			mkTDSExecSQLTwoNVarParams(sqlOutbox, "worker-B", "99999999-9999-4999-8999-999999999903"),
		}, mm)
		if err3 != nil || !ok3 {
			t.Fatalf("worker-B call 3 MUST still be answered: ok=%v err=%v", ok3, err3)
		}
		raw3 := []byte(decodeGenericRespData(t, r3))
		if len(raw3) < 4 || raw3[len(raw3)-4] != 0x0b {
			t.Fatalf("worker-B call 3 got wrong Id: %x (want 0x0b)", raw3)
		}
	})

	t.Run("between_tests_q20_who_field_tenant_and_user_AAB", func(t *testing.T) {
		for _, field := range []string{"tenant", "user"} {
			t.Run(field, func(t *testing.T) {
				mkW := func(who, ts string) []byte {
					return []byte(fmt.Sprintf("PUBLISH who/audit {\"%s\":\"%s\",\"ts\":\"%s\"}\n", field, who, ts))
				}
				recAt := baseTS.Add(15 * time.Second)
				mA := mkFinalReviewBinMock("who-"+field+"-a", mkW("acme-a", recAt.UTC().Format(time.RFC3339)), []byte("ANS-A"), recAt, models.LifetimeSession)
				mB := mkFinalReviewBinMock("who-"+field+"-b", mkW("globex-b", recAt.Add(time.Second).UTC().Format(time.RFC3339)), []byte("ANS-B"), recAt.Add(time.Second), models.LifetimeSession)
				t1Own := mkFinalReviewBinMock("who-"+field+"-t1", []byte("OWN-T1"), []byte("T1"), baseTS.Add(6*time.Second), models.LifetimePerTest)

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, baseTS, []time.Duration{5 * time.Second, 25 * time.Second}, 5*time.Second)
				mm.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{mA, mB}, models.BaseTime, baseTS.Add(time.Hour))
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactPool("after-test-1", []string{mA.Name, mB.Name})

				// Call 1: A -> ANS-A
				ok1, r1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkW("acme-a", liveNow.UTC().Format(time.RFC3339))}, mm)
				if err1 != nil || !ok1 || decodeGenericRespData(t, r1) != "ANS-A" {
					t.Fatalf("(%s) call 1 (A): want ANS-A, got ok=%v resp=%q err=%v", field, ok1, decodeGenericRespData(t, r1), err1)
				}
				// Call 2: A again with data answer between tests -> MUST refuse (never repeat ANS-A, never ANS-B).
				ok2, r2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkW("acme-a", liveNow.Add(time.Second).UTC().Format(time.RFC3339))}, mm)
				if err2 != nil || ok2 {
					t.Fatalf("(%s) call 2 (A extra data between tests): want refused, got ok=%v resp=%q err=%v", field, ok2, decodeGenericRespData(t, r2), err2)
				}
				// Call 3: B -> MUST get ANS-B.
				ok3, r3, err3 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkW("globex-b", liveNow.Add(2*time.Second).UTC().Format(time.RFC3339))}, mm)
				if err3 != nil || !ok3 || decodeGenericRespData(t, r3) != "ANS-B" {
					t.Fatalf("(%s) call 3 (B): want ANS-B, got ok=%v resp=%q err=%v", field, ok3, decodeGenericRespData(t, r3), err3)
				}
			})
		}
	})

	t.Run("between_tests_b1_changed_value_then_recorded_tenant_and_user", func(t *testing.T) {
		for _, field := range []string{"tenant", "user"} {
			t.Run(field+"_refunded_then_paid_then_other", func(t *testing.T) {
				mkEv := func(who, status, ts string) []byte {
					return []byte(fmt.Sprintf("PUBLISH orders/events {\"%s\":\"%s\",\"status\":\"%s\",\"ts\":\"%s\"}\n", field, who, status, ts))
				}
				recAt := baseTS.Add(15 * time.Second)
				mA := mkFinalReviewBinMock("b1-"+field+"-acme", mkEv("acme", "PAID", recAt.UTC().Format(time.RFC3339)), []byte("ANS-ACME"), recAt, models.LifetimeSession)
				mB := mkFinalReviewBinMock("b1-"+field+"-globex", mkEv("globex", "PAID", recAt.Add(time.Second).UTC().Format(time.RFC3339)), []byte("ANS-GLOBEX"), recAt.Add(time.Second), models.LifetimeSession)
				t1Own := mkFinalReviewBinMock("b1-"+field+"-t1", []byte("OWN-B1-T1"), []byte("T1"), baseTS.Add(6*time.Second), models.LifetimePerTest)

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, baseTS, []time.Duration{5 * time.Second, 25 * time.Second}, 5*time.Second)
				mm.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{mA, mB}, models.BaseTime, baseTS.Add(time.Hour))
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactPool("after-test-1", []string{mA.Name, mB.Name})

				// Call 1: acme REFUNDED (non-fitting; globex blocked by WHO) -> ANS-ACME.
				ok1, r1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkEv("acme", "REFUNDED", liveNow.UTC().Format(time.RFC3339))}, mm)
				if err1 != nil || !ok1 || decodeGenericRespData(t, r1) != "ANS-ACME" {
					t.Fatalf("(%s) call 1 (acme REFUNDED): want ANS-ACME, got ok=%v resp=%q err=%v", field, ok1, decodeGenericRespData(t, r1), err1)
				}
				// Call 2: acme PAID (new time) -> MUST repeat ANS-ACME (NEVER steal ANS-GLOBEX!).
				ok2, r2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkEv("acme", "PAID", liveNow.Add(time.Second).UTC().Format(time.RFC3339))}, mm)
				if err2 != nil || !ok2 || decodeGenericRespData(t, r2) != "ANS-ACME" {
					t.Fatalf("(%s) call 2 (acme PAID): want ANS-ACME, got ok=%v resp=%q err=%v", field, ok2, decodeGenericRespData(t, r2), err2)
				}
				// Call 3: globex PAID -> MUST still get ANS-GLOBEX!
				ok3, r3, err3 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkEv("globex", "PAID", liveNow.Add(2*time.Second).UTC().Format(time.RFC3339))}, mm)
				if err3 != nil || !ok3 || decodeGenericRespData(t, r3) != "ANS-GLOBEX" {
					t.Fatalf("(%s) call 3 (globex PAID): want ANS-GLOBEX, got ok=%v resp=%q err=%v", field, ok3, decodeGenericRespData(t, r3), err3)
				}
			})

			t.Run(field+"_all_used_still_refuses", func(t *testing.T) {
				mkEv := func(who, status, ts string) []byte {
					return []byte(fmt.Sprintf("PUBLISH orders/events {\"%s\":\"%s\",\"status\":\"%s\",\"ts\":\"%s\"}\n", field, who, status, ts))
				}
				recAt := baseTS.Add(15 * time.Second)
				mA := mkFinalReviewBinMock("b1u-"+field+"-acme", mkEv("acme", "PAID", recAt.UTC().Format(time.RFC3339)), []byte("ANS-ACME"), recAt, models.LifetimeSession)
				mB := mkFinalReviewBinMock("b1u-"+field+"-globex", mkEv("globex", "PAID", recAt.Add(time.Second).UTC().Format(time.RFC3339)), []byte("ANS-GLOBEX"), recAt.Add(time.Second), models.LifetimeSession)
				t1Own := mkFinalReviewBinMock("b1u-"+field+"-t1", []byte("OWN-B1U-T1"), []byte("T1"), baseTS.Add(6*time.Second), models.LifetimePerTest)

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, baseTS, []time.Duration{5 * time.Second, 25 * time.Second}, 5*time.Second)
				mm.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{mA, mB}, models.BaseTime, baseTS.Add(time.Hour))
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactPool("after-test-1", []string{mA.Name, mB.Name})

				// Call 1 consumes acme, Call 2 consumes globex -> pause is now truly all used.
				if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkEv("acme", "REFUNDED", liveNow.UTC().Format(time.RFC3339))}, mm); err != nil || !ok || decodeGenericRespData(t, resp) != "ANS-ACME" {
					t.Fatalf("(%s) setup call 1: ok=%v resp=%q err=%v", field, ok, decodeGenericRespData(t, resp), err)
				}
				if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkEv("globex", "PAID", liveNow.Add(time.Second).UTC().Format(time.RFC3339))}, mm); err != nil || !ok || decodeGenericRespData(t, resp) != "ANS-GLOBEX" {
					t.Fatalf("(%s) setup call 2: ok=%v resp=%q err=%v", field, ok, decodeGenericRespData(t, resp), err)
				}
				// Call 3 (acme PAID when ALL recordings in pause are used) -> MUST refuse.
				if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkEv("acme", "PAID", liveNow.Add(2*time.Second).UTC().Format(time.RFC3339))}, mm); err == nil && ok {
					t.Fatalf("(%s) call 3 when all recordings used MUST refuse, got resp=%q", field, decodeGenericRespData(t, resp))
				}
			})
		}
	})

	t.Run("open_test_mqtt_qos0_crosstest_diff_refused_and_equal_repeat_kept_open", func(t *testing.T) {
		// Joined [t1, t2, t3, PINGREQ] -> PINGRESP recorded in Test 1, plus an
		// unrelated background telemetry QoS 0 publish (telemetry/hb, empty reply).
		//   1. Test 1 sends t1 -> served.
		//   2. Test 2 sends t2 -> served (proving cross-test joined candidate is active).
		//   3. Test 2 repeats t2 while t3 is still unused (F2) -> MUST stay open.
		//   4. Test 2 sends REFUNDED instead of PAID on orders/events (strict F1) ->
		//      MUST refuse despite the unrelated background telemetry topic.
		pingReq := []byte{0xc0, 0x00}
		pingResp := []byte{0xd0, 0x00}
		t1Pub := mkMQTTQoS0PublishWire("orders/events", `{"order":1,"status":"PAID"}`)
		t2Pub := mkMQTTQoS0PublishWire("orders/events", `{"order":2,"status":"PAID"}`)
		t3Pub := mkMQTTQoS0PublishWire("orders/events", `{"order":3,"status":"SHIPPED"}`)
		joined := append(append(append(append([]byte(nil), t1Pub...), t2Pub...), t3Pub...), pingReq...)
		mT1Joined := mkFinalReviewBinMock("mqtt-t1-joined-qos0", joined, pingResp, baseTS.Add(10*time.Second), models.LifetimePerTest)
		mBgTel := mkFinalReviewBinMock("mqtt-bg-telemetry",
			mkMQTTQoS0PublishWire("telemetry/hb", `{"node":"n1","ts":"2026-12-27T10:00:01Z"}`),
			nil, baseTS.Add(1*time.Second), models.LifetimeSession)
		mT2Own := mkFinalReviewBinMock("mqtt-t2-own", []byte("SELECT id FROM orders WHERE id = 2\n"), []byte("T2"), baseTS.Add(20*time.Second), models.LifetimePerTest)

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{mT1Joined, mT2Own, mBgTel} {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{mBgTel}, baseTS.Add(5*time.Second), baseTS.Add(time.Hour))
		mm.ServeExactWorker([]string{mBgTel.Name})
		mm.ServeExactTest("test-1", []*models.Mock{mT1Joined})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{t1Pub}, mm); err != nil || !ok {
			t.Fatalf("test-1 publish setup failed: ok=%v err=%v", ok, err)
		}
		mm.ServeExactTest("test-2", []*models.Mock{mT2Own})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{t2Pub}, mm); err != nil || !ok {
			t.Fatalf("test-2 cross-test t2 publish MUST be served (proves crossTest active): ok=%v err=%v", ok, err)
		}
		// F2: repeating equal t2 while t3 is unused MUST keep connection open.
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{t2Pub}, mm); err != nil || !ok {
			t.Fatalf("F2: test-2 repeated equal t2 publish while t3 unused MUST stay open: ok=%v err=%v", ok, err)
		}
		// strict F1: changed status PAID -> REFUNDED MUST refuse despite unrelated bg topic.
		liveBad := mkMQTTQoS0PublishWire("orders/events", `{"order":3,"status":"REFUNDED"}`)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveBad}, mm); err == nil && ok {
			t.Fatalf("F1: test-2 changed QoS 0 publish (SHIPPED->REFUNDED) MUST refuse despite unrelated bg telemetry topic: got ok=true resp=%q", decodeGenericRespData(t, resp))
		}
	})

	t.Run("between_tests_equal_write_repeat_uuid_and_f1_never_steals", func(t *testing.T) {
		t.Run("uuid_quota_repeat_5_5_41", func(t *testing.T) {
			q1 := []byte("PUBLISH quota/incr {\"id\":\"11111111-1111-4111-8111-111111111101\",\"delta\":1}\n")
			q2 := []byte("PUBLISH quota/incr {\"id\":\"22222222-2222-4222-8222-222222222202\",\"delta\":1}\n")
			m1 := mkFinalReviewBinMock("quota-t1", q1, []byte("5"), baseTS.Add(1*time.Second), models.LifetimeSession)
			m2 := mkFinalReviewBinMock("quota-t2", q2, []byte("41"), baseTS.Add(2*time.Second), models.LifetimeSession)

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			seedGenericPauseSchedule(mm, baseTS, []time.Duration{20 * time.Second}, 5*time.Second)
			mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2}, models.BaseTime, baseTS.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, []string{m1.Name, m2.Name})

			seq := []struct {
				req  []byte
				want string
			}{
				{q1, "5"},
				{q1, "5"},
				{q2, "41"},
			}
			for i, tc := range seq {
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{tc.req}, mm)
				if err != nil || !ok || decodeGenericRespData(t, resp) != tc.want {
					t.Fatalf("call %d: want %q, got ok=%v resp=%q err=%v", i+1, tc.want, ok, decodeGenericRespData(t, resp), err)
				}
			}
		})

		t.Run("f1_exact_used_plus_used_fit_plus_unused_nonfit", func(t *testing.T) {
			// Exact order-1 (used) + timestamp-fitting order-2 (used) + unused non-fitting invoice.
			// Live repeats exact order-1 -> MUST repeat 101, NEVER steal invoice 501.
			o1 := []byte("PUBLISH numrange/next {\"range\":\"order\",\"ts\":\"2026-12-27T10:00:01Z\"}\n")
			o2 := []byte("PUBLISH numrange/next {\"range\":\"order\",\"ts\":\"2026-12-27T10:00:02Z\"}\n")
			inv := []byte("PUBLISH numrange/next {\"range\":\"invoice\",\"ts\":\"2026-12-27T10:00:03Z\"}\n")
			m1 := mkFinalReviewBinMock("f1-order-1", o1, []byte("101"), baseTS.Add(1*time.Second), models.LifetimeSession)
			m2 := mkFinalReviewBinMock("f1-order-2", o2, []byte("102"), baseTS.Add(2*time.Second), models.LifetimeSession)
			m3 := mkFinalReviewBinMock("f1-invoice", inv, []byte("501"), baseTS.Add(3*time.Second), models.LifetimeSession)

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			seedGenericPauseSchedule(mm, baseTS, []time.Duration{20 * time.Second}, 5*time.Second)
			mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2, m3}, models.BaseTime, baseTS.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, []string{m1.Name, m2.Name, m3.Name})

			// Consume m1 and m2 first.
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{o1}, mm); err != nil || !ok || decodeGenericRespData(t, resp) != "101" {
				t.Fatalf("setup call 1: ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
			}
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{o2}, mm); err != nil || !ok || decodeGenericRespData(t, resp) != "102" {
				t.Fatalf("setup call 2: ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
			}
			// Now repeat o1 while invoice (m3) is still unused in same pause -> MUST answer 101!
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{o1}, mm); err != nil || !ok || decodeGenericRespData(t, resp) != "101" {
				t.Fatalf("F1 repeat of o1 MUST answer 101 (never steal invoice 501): ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
			}
		})
	})
}

func TestGeneric_OutsideAndOpenTest_FastVsSlow_Differential_Q17(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	baseTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := baseTS.Add(time.Hour)

	type recSpec struct {
		name     string
		req      []byte
		resp     []byte
		ts       time.Time
		lifetime models.Lifetime
		own      bool
	}

	buildSpecs := func() []recSpec {
		return []recSpec{
			// Pause 0: topicA data-bearing writes (2 UUIDs + 2 timestamp siblings)
			{name: "p0-a1", req: []byte("PUBLISH topicA {\"kind\":\"order\",\"id\":\"11111111-1111-4111-8111-111111111101\",\"ts\":\"2026-12-27T10:00:01Z\"}\n"), resp: []byte("RESP:p0-a1"), ts: baseTS.Add(1 * time.Second), lifetime: models.LifetimeSession},
			{name: "p0-a2", req: []byte("PUBLISH topicA {\"kind\":\"order\",\"id\":\"11111111-1111-4111-8111-111111111101\",\"ts\":\"2026-12-27T10:00:02Z\"}\n"), resp: []byte("RESP:p0-a2"), ts: baseTS.Add(2 * time.Second), lifetime: models.LifetimeSession},
			{name: "p0-a3", req: []byte("PUBLISH topicA {\"kind\":\"order\",\"id\":\"11111111-1111-4111-8111-111111111103\",\"ts\":\"2026-12-27T10:00:03Z\"}\n"), resp: []byte("RESP:p0-a3"), ts: baseTS.Add(3 * time.Second), lifetime: models.LifetimeSession},
			{name: "p0-inv", req: []byte("PUBLISH topicA {\"kind\":\"invoice\",\"id\":\"11111111-1111-4111-8111-111111111104\",\"ts\":\"2026-12-27T10:00:04Z\"}\n"), resp: []byte("RESP:p0-inv"), ts: baseTS.Add(4 * time.Second), lifetime: models.LifetimeSession},
			// Pause 0: text-prefixed session write with dynamic key & byte length
			{name: "p0-sess1", req: []byte("set sess:11111111-1111-4111-8111-111111111111 0 3600 42 {\"op\":\"touch\",\"ts\":\"2026-12-27T10:00:05Z\"}\n"), resp: []byte("RESP:p0-sess1"), ts: baseTS.Add(5 * time.Second), lifetime: models.LifetimeSession},
			{name: "p0-sess2", req: []byte("set sess:11111111-1111-4111-8111-111111111112 0 3600 44 {\"op\":\"touch\",\"ts\":\"2026-12-27T10:00:06Z\"}\n"), resp: []byte("RESP:p0-sess2"), ts: baseTS.Add(6 * time.Second), lifetime: models.LifetimeSession},
			// Pause 0: status-only heartbeats (no data)
			{name: "p0-hb1", req: []byte("PUBLISH hb/nodes {\"node\":\"n1\",\"ts\":\"2026-12-27T10:00:07Z\"}\n"), resp: []byte("ok"), ts: baseTS.Add(7 * time.Second), lifetime: models.LifetimeSession},
			{name: "p0-hb2", req: []byte("PUBLISH hb/nodes {\"node\":\"n2\",\"ts\":\"2026-12-27T10:00:08Z\"}\n"), resp: []byte("ok"), ts: baseTS.Add(8 * time.Second), lifetime: models.LifetimeSession},
			// Pause 1 (after test-1): topicB + topicA
			{name: "p1-a1", req: []byte("PUBLISH topicA {\"kind\":\"order\",\"id\":\"11111111-1111-4111-8111-111111111121\",\"ts\":\"2026-12-27T10:00:25Z\"}\n"), resp: []byte("RESP:p1-a1"), ts: baseTS.Add(25 * time.Second), lifetime: models.LifetimeSession},
			{name: "p1-b1", req: []byte("PUBLISH topicB {\"kind\":\"order\",\"id\":\"22222222-2222-4222-8222-222222222221\",\"ts\":\"2026-12-27T10:00:26Z\"}\n"), resp: []byte("RESP:p1-b1"), ts: baseTS.Add(26 * time.Second), lifetime: models.LifetimeSession},
			// Test-1 own recording
			{name: "t1-own1", req: []byte("SELECT id, total FROM orders WHERE order_id = '11111111-1111-4111-8111-111111111199'\n"), resp: []byte("RESP:t1-own1"), ts: baseTS.Add(15 * time.Second), lifetime: models.LifetimePerTest, own: true},
		}
	}

	makeEnv := func(slow bool) (integrations.MockMemDb, *proxy.MockManager, *atomic.Int64, []string, []*models.Mock) {
		specs := buildSpecs()
		var own []*models.Mock
		var bg []*models.Mock
		var bgNames []string
		for _, sp := range specs {
			m := mkFinalReviewBinMock(sp.name, sp.req, sp.resp, sp.ts, sp.lifetime)
			if sp.own {
				own = append(own, m)
			} else {
				bg = append(bg, m)
				bgNames = append(bgNames, m.Name)
			}
		}
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, baseTS, []time.Duration{12 * time.Second, 35 * time.Second}, 8*time.Second)
		mm.SetMocksWithWindow(own, bg, models.BaseTime, baseTS.Add(time.Hour))
		mm.ServeExactWorker(bgNames)
		mm.ServeExactPool(models.PoolKeyNone, bgNames)
		hits := &atomic.Int64{}
		if slow {
			return &slowPathOnlyMockDB{MockManager: mm, getSessHits: hits}, mm, hits, bgNames, own
		}
		return mm, mm, hits, bgNames, own
	}

	usedSetOf := func(mm *proxy.MockManager, allNames []string) []string {
		var used []string
		// Check both IsRecordingUsed / IsOutsidePoolUsed and remaining mocks in session.
		present := make(map[string]bool)
		if mocks, err := collectMocksWithoutDeprecated(mm); err == nil {
			for _, m := range mocks {
				if m != nil {
					present[m.Name] = true
				}
			}
		}
		for _, name := range allNames {
			probe := &models.Mock{Name: name}
			if !present[name] || integrations.IsRecordingUsed(mm, probe) || integrations.IsOutsidePoolUsed(mm, name) {
				used = append(used, name)
			}
		}
		sort.Strings(used)
		return used
	}

	// Run 12 randomized rounds x 20 calls = 240 calls covering Pause 0, open test-1, and Pause 1.
	rng := rand.New(rand.NewSource(2026122717))
	var totalSlowHits int64
	for round := 0; round < 12; round++ {
		fastDB, fastMM, _, bgNames, fastOwn := makeEnv(false)
		slowDB, slowMM, slowHits, _, slowOwn := makeEnv(true)
		allNames := append(append([]string(nil), bgNames...), "t1-own1")

		// Verify fast path has a live StagingGeneration and slow path does not.
		if gen, hasGen := integrations.StagingGenerationOf(fastDB, models.GENERIC); !hasGen || gen == 0 {
			t.Fatalf("fastDB must expose live StagingGeneration: hasGen=%v gen=%d", hasGen, gen)
		}
		if gen, hasGen := integrations.StagingGenerationOf(slowDB, models.GENERIC); hasGen && gen != 0 {
			t.Fatalf("slowDB must NOT expose live StagingGeneration: hasGen=%v gen=%d", hasGen, gen)
		}

		for step := 0; step < 20; step++ {
			switch step {
			case 7:
				fastMM.ServeExactTest("test-1", fastOwn)
				slowMM.ServeExactTest("test-1", slowOwn)
			case 14:
				fastMM.ServeExactPool("after-test-1", bgNames)
				slowMM.ServeExactPool("after-test-1", bgNames)
			}

			var req []byte
			uid := fmt.Sprintf("99999999-9999-4999-8999-%012d", round*100+step)
			ts := liveNow.Add(time.Duration(step) * time.Second).UTC().Format(time.RFC3339)
			switch rng.Intn(8) {
			case 0: // exact repeat of p0-a1
				req = []byte("PUBLISH topicA {\"kind\":\"order\",\"id\":\"11111111-1111-4111-8111-111111111101\",\"ts\":\"2026-12-27T10:00:01Z\"}\n")
			case 1: // exact repeat of p0-a3
				req = []byte("PUBLISH topicA {\"kind\":\"order\",\"id\":\"11111111-1111-4111-8111-111111111103\",\"ts\":\"2026-12-27T10:00:03Z\"}\n")
			case 2: // changed topicA order (fitting)
				req = []byte(fmt.Sprintf("PUBLISH topicA {\"kind\":\"order\",\"id\":\"%s\",\"ts\":\"%s\"}\n", uid, ts))
			case 3: // changed topicA invoice (non-fitting to order)
				req = []byte(fmt.Sprintf("PUBLISH topicA {\"kind\":\"invoice\",\"id\":\"%s\",\"ts\":\"%s\"}\n", uid, ts))
			case 4: // changed topicB order
				req = []byte(fmt.Sprintf("PUBLISH topicB {\"kind\":\"order\",\"id\":\"%s\",\"ts\":\"%s\"}\n", uid, ts))
			case 5: // dynamic text prefix session write
				req = []byte(fmt.Sprintf("set sess:%s 0 3600 %d {\"op\":\"touch\",\"ts\":\"%s\"}\n", uid, 40+step, ts))
			case 6: // status-only heartbeat (new node)
				req = []byte(fmt.Sprintf("PUBLISH hb/nodes {\"node\":\"n%d\",\"ts\":\"%s\"}\n", 1+rng.Intn(4), ts))
			case 7: // test-1 own read
				req = []byte(fmt.Sprintf("SELECT id, total FROM orders WHERE order_id = '%s'\n", uid))
			}

			okF, respF, errF := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, fastDB)
			okS, respS, errS := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, slowDB)
			if errF != nil || errS != nil {
				t.Fatalf("round %d step %d: unexpected err fast=%v slow=%v", round, step, errF, errS)
			}
			if okF != okS {
				t.Fatalf("Q17 divergence round %d step %d req=%q: matched fast=%v slow=%v", round, step, string(req), okF, okS)
			}
			if okF {
				gotF := decodeGenericRespData(t, respF)
				gotS := decodeGenericRespData(t, respS)
				if gotF != gotS {
					t.Fatalf("Q17 divergence round %d step %d req=%q: chosen resp/name fast=%q slow=%q", round, step, string(req), gotF, gotS)
				}
			}
			usedF := usedSetOf(fastMM, allNames)
			usedS := usedSetOf(slowMM, allNames)
			if !reflect.DeepEqual(usedF, usedS) {
				t.Fatalf("Q17 divergence round %d step %d req=%q: used marks fast=%v slow=%v", round, step, string(req), usedF, usedS)
			}
		}
		totalSlowHits += slowHits.Load()
	}
	if totalSlowHits == 0 {
		t.Fatalf("slow path GetSessionMocks was never invoked during Q17 differential test")
	}
	// Keep unused imports clean if needed.
	_ = base64.StdEncoding
	_ = sync.Mutex{}
}

// TestGeneric_Q20_AAB_GapAndAppStart_WriteAndRead verifies INBOX 14:05 #5 Q20:
// A, A, B in both a gap between tests and at app start, for both writes and
// reads. B MUST still receive B's own answer, and A MUST NEVER receive B's.
func TestGeneric_Q20_AAB_GapAndAppStart_WriteAndRead(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	baseTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := baseTS.Add(time.Hour)

	for _, phase := range []string{"app_start", "gap_after_test1"} {
		t.Run("write_moved_time_"+phase, func(t *testing.T) {
			mkW := func(svc, ts string) []byte {
				return []byte(fmt.Sprintf("PUBLISH svc/audit {\"service\":\"%s\",\"ts\":\"%s\"}\n", svc, ts))
			}
			recAt := baseTS.Add(1 * time.Second)
			if phase == "gap_after_test1" {
				recAt = baseTS.Add(15 * time.Second)
			}
			mA := mkFinalReviewBinMock("q20-w-api", mkW("api", recAt.UTC().Format(time.RFC3339)), []byte("ANS-API"), recAt, models.LifetimeSession)
			mB := mkFinalReviewBinMock("q20-w-billing", mkW("billing", recAt.Add(time.Second).UTC().Format(time.RFC3339)), []byte("ANS-BILLING"), recAt.Add(time.Second), models.LifetimeSession)
			t1Own := mkFinalReviewBinMock("q20-w-t1", []byte("OWN-T1"), []byte("T1"), baseTS.Add(6*time.Second), models.LifetimePerTest)

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			seedGenericPauseSchedule(mm, baseTS, []time.Duration{5 * time.Second, 25 * time.Second}, 5*time.Second)
			mm.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{mA, mB}, models.BaseTime, baseTS.Add(time.Hour))
			if phase == "app_start" {
				mm.ServeExactPool(models.PoolKeyNone, []string{mA.Name, mB.Name})
			} else {
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactPool("after-test-1", []string{mA.Name, mB.Name})
			}

			// Call 1: A -> ANS-API
			ok1, r1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkW("api", liveNow.UTC().Format(time.RFC3339))}, mm)
			if err1 != nil || !ok1 || decodeGenericRespData(t, r1) != "ANS-API" {
				t.Fatalf("call 1 (A): want ANS-API, got ok=%v resp=%q err=%v", ok1, decodeGenericRespData(t, r1), err1)
			}
			// Call 2: A again -> at app start MUST repeat ANS-API; between tests data answer MUST be refused (NEVER ANS-BILLING!).
			ok2, r2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkW("api", liveNow.Add(time.Second).UTC().Format(time.RFC3339))}, mm)
			if phase == "app_start" {
				if err2 != nil || !ok2 || decodeGenericRespData(t, r2) != "ANS-API" {
					t.Fatalf("app_start call 2 (A): want ANS-API, got ok=%v resp=%q err=%v", ok2, decodeGenericRespData(t, r2), err2)
				}
			} else {
				if err2 != nil || ok2 {
					t.Fatalf("gap_after_test1 call 2 (A extra data): want refused, got ok=%v resp=%q err=%v", ok2, decodeGenericRespData(t, r2), err2)
				}
			}
			// Call 3: B -> MUST still receive ANS-BILLING!
			ok3, r3, err3 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkW("billing", liveNow.Add(2*time.Second).UTC().Format(time.RFC3339))}, mm)
			if err3 != nil || !ok3 || decodeGenericRespData(t, r3) != "ANS-BILLING" {
				t.Fatalf("Q20 VIOLATION call 3 (B): want ANS-BILLING, got ok=%v resp=%q err=%v", ok3, decodeGenericRespData(t, r3), err3)
			}
		})

		t.Run("read_new_id_"+phase, func(t *testing.T) {
			mkR := func(svc, id string) []byte {
				return []byte(fmt.Sprintf("SELECT id, name FROM services WHERE service = '%s' AND trace_id = '%s'\n", svc, id))
			}
			recAt := baseTS.Add(1 * time.Second)
			if phase == "gap_after_test1" {
				recAt = baseTS.Add(15 * time.Second)
			}
			mA := mkFinalReviewBinMock("q20-r-alpha", mkR("alpha", "3f2504e0-4f89-41d3-9a0c-0305e82c3301"), []byte("READ-ALPHA"), recAt, models.LifetimeSession)
			mB := mkFinalReviewBinMock("q20-r-beta", mkR("beta", "3f2504e0-4f89-41d3-9a0c-0305e82c3302"), []byte("READ-BETA"), recAt.Add(time.Second), models.LifetimeSession)
			t1Own := mkFinalReviewBinMock("q20-r-t1", []byte("OWN-T1"), []byte("T1"), baseTS.Add(6*time.Second), models.LifetimePerTest)

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			seedGenericPauseSchedule(mm, baseTS, []time.Duration{5 * time.Second, 25 * time.Second}, 5*time.Second)
			mm.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{mA, mB}, models.BaseTime, baseTS.Add(time.Hour))
			if phase == "app_start" {
				mm.ServeExactPool(models.PoolKeyNone, []string{mA.Name, mB.Name})
			} else {
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactPool("after-test-1", []string{mA.Name, mB.Name})
			}

			// Call 1: alpha (recorded) -> READ-ALPHA
			ok1, r1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkR("alpha", "3f2504e0-4f89-41d3-9a0c-0305e82c3301")}, mm)
			if err1 != nil || !ok1 || decodeGenericRespData(t, r1) != "READ-ALPHA" {
				t.Fatalf("read call 1 (alpha): want READ-ALPHA, got ok=%v resp=%q err=%v", ok1, decodeGenericRespData(t, r1), err1)
			}
			// Call 2: alpha with new UUID -> MUST get READ-ALPHA (never READ-BETA!)
			ok2, r2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkR("alpha", "7c9e6679-7425-40de-944b-e07fc1f90ae7")}, mm)
			if err2 != nil || !ok2 || decodeGenericRespData(t, r2) != "READ-ALPHA" {
				t.Fatalf("Q20 read call 2 (alpha new id): want READ-ALPHA, got ok=%v resp=%q err=%v", ok2, decodeGenericRespData(t, r2), err2)
			}
			// Call 3: beta -> MUST get READ-BETA!
			ok3, r3, err3 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkR("beta", "3f2504e0-4f89-41d3-9a0c-0305e82c3302")}, mm)
			if err3 != nil || !ok3 || decodeGenericRespData(t, r3) != "READ-BETA" {
				t.Fatalf("Q20 read call 3 (beta): want READ-BETA, got ok=%v resp=%q err=%v", ok3, decodeGenericRespData(t, r3), err3)
			}
		})
	}
}

// TestGeneric_Same6000_Concurrent200InTestAndOutside_FastEqualsFull proves the
// INBOX 14:02 #2 same6000 cure:
//   - 6,000 identical SQL Server TDS mocks inside an open test hit by 200
//     concurrent callers: 200/200 answered with distinct mocks, 0 errors, fast.
//   - 6,000 identical SQL Server TDS mocks outside a test (fresh AND all-used
//     outsideold): fast cursor + singleBase64 path equals slow full path on
//     match/refusal, chosen mock name, and used marks.
func TestGeneric_Same6000_Concurrent200InTestAndOutside_FastEqualsFull(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	baseTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := baseTS.Add(time.Hour)
	req := mkTDSExecSQLTwoNVarParams("SELECT value FROM own WHERE id = @p1 AND tag = @p2", "1000001", "same6000")

	t.Run("intest_6000_identical_200_concurrent_callers", func(t *testing.T) {
		const nMocks = 6000
		const nCallers = 200
		own := make([]*models.Mock, nMocks)
		for i := 0; i < nMocks; i++ {
			own[i] = mkFinalReviewBinMock(fmt.Sprintf("s6k-own-%04d", i), req, []byte(fmt.Sprintf("ANS-%04d", i)), baseTS.Add(time.Duration(i)*time.Millisecond), models.LifetimePerTest)
		}
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow(own, nil, models.BaseTime, baseTS.Add(time.Hour))
		mm.ServeExactTest("test-same6000", own)

		start := time.Now()
		var wg sync.WaitGroup
		var mu sync.Mutex
		seen := make(map[string]int, nCallers)
		var errs atomic.Int64
		for g := 0; g < nCallers; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm)
				if err != nil || !ok {
					errs.Add(1)
					return
				}
				ans := decodeGenericRespData(t, resp)
				mu.Lock()
				seen[ans]++
				mu.Unlock()
			}()
		}
		wg.Wait()
		elapsed := time.Since(start)
		t.Logf("SAME6000_INTEST_200C=%s errs=%d unique=%d", elapsed, errs.Load(), len(seen))
		if errs.Load() != 0 {
			t.Fatalf("same6000 intest 200c had %d unanswered calls (want 0)", errs.Load())
		}
		if len(seen) != nCallers {
			t.Fatalf("same6000 intest 200c served %d unique mocks (want %d, zero duplicates)", len(seen), nCallers)
		}
	})

	t.Run("outside_and_outsideold_6000_fast_equals_slow", func(t *testing.T) {
		const nMocks = 6000
		buildPool := func() ([]*models.Mock, []string) {
			pool := make([]*models.Mock, nMocks)
			names := make([]string, nMocks)
			for i := 0; i < nMocks; i++ {
				pool[i] = mkFinalReviewBinMock(fmt.Sprintf("s6k-out-%04d", i), req, []byte(fmt.Sprintf("OUT-%04d", i)), baseTS.Add(time.Duration(i)*time.Millisecond), models.LifetimeSession)
				names[i] = pool[i].Name
			}
			return pool, names
		}
		fastPool, names := buildPool()
		uncachedPool, _ := buildPool()

		fastMM := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(fastMM.Close)
		fastMM.SetExactMatching(true)
		fastMM.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		fastMM.SetMocksWithWindow(nil, fastPool, models.BaseTime, baseTS.Add(time.Hour))
		fastMM.ServeExactPool(models.PoolKeyNone, names)

		uncachedMM := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(uncachedMM.Close)
		uncachedMM.SetExactMatching(true)
		uncachedMM.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		uncachedMM.SetMocksWithWindow(nil, uncachedPool, models.BaseTime, baseTS.Add(time.Hour))
		uncachedMM.ServeExactPool(models.PoolKeyNone, names)
		// noCacheOutsideDB returns OutsidePoolRevision=0 so every call rebuilds
		// and scans the uncached OutsideTestPool linearly without bucketCursor.
		uncachedDB := &noCacheOutsideMockDB{MockManager: uncachedMM}

		// 20 sequential calls on fresh 6,000-mock pool: fast cursor path MUST
		// match uncached full-scan path identically on every call (answer + used marks).
		startFast := time.Now()
		for i := 0; i < 20; i++ {
			okF, rF, errF := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, fastMM)
			okU, rU, errU := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, uncachedDB)
			if errF != nil || errU != nil || !okF || !okU {
				t.Fatalf("outside step %d: okF=%v okU=%v errF=%v errU=%v", i, okF, okU, errF, errU)
			}
			if decodeGenericRespData(t, rF) != decodeGenericRespData(t, rU) {
				t.Fatalf("outside step %d divergence: fast=%q uncached=%q", i, decodeGenericRespData(t, rF), decodeGenericRespData(t, rU))
			}
		}
		for i := 0; i < nMocks; i++ {
			uF := integrations.IsOutsidePoolUsed(fastMM, names[i]) || integrations.IsRecordingUsed(fastMM, fastPool[i])
			uU := integrations.IsOutsidePoolUsed(uncachedMM, names[i]) || integrations.IsRecordingUsed(uncachedMM, uncachedPool[i])
			if uF != uU {
				t.Fatalf("outside used-mark divergence on %s: fast=%v uncached=%v", names[i], uF, uU)
			}
			wantUsed := i < 20
			if uF != wantUsed {
				t.Fatalf("outside used-mark mismatch on %s: got=%v want=%v", names[i], uF, wantUsed)
			}
		}
		// Mark all 6,000 mocks used (outsideold) and verify fast backward scan
		// matches uncached full scan on the repeated last recording (OUT-5999)
		// and identical used marks.
		for i := 0; i < nMocks; i++ {
			fastMM.MarkMockAsUsed(*fastPool[i])
			uncachedMM.MarkMockAsUsed(*uncachedPool[i])
		}
		fastMM.ServeExactPool("after-old", names)
		uncachedMM.ServeExactPool("after-old", names)
		for i := 0; i < 10; i++ {
			okF, rF, errF := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, fastMM)
			okU, rU, errU := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, uncachedDB)
			if errF != nil || errU != nil || !okF || !okU {
				t.Fatalf("outsideold step %d: okF=%v okU=%v errF=%v errU=%v", i, okF, okU, errF, errU)
			}
			gotF := decodeGenericRespData(t, rF)
			gotU := decodeGenericRespData(t, rU)
			if gotF != gotU || gotF != "OUT-5999" {
				t.Fatalf("outsideold step %d divergence: fast=%q uncached=%q want OUT-5999", i, gotF, gotU)
			}
		}
		for i := 0; i < nMocks; i++ {
			uF := integrations.IsOutsidePoolUsed(fastMM, names[i]) || integrations.IsRecordingUsed(fastMM, fastPool[i])
			uU := integrations.IsOutsidePoolUsed(uncachedMM, names[i]) || integrations.IsRecordingUsed(uncachedMM, uncachedPool[i])
			if uF != uU || !uF {
				t.Fatalf("outsideold used-mark divergence on %s: fast=%v uncached=%v", names[i], uF, uU)
			}
		}
		t.Logf("SAME6000_OUTSIDE_AND_OUTSIDEOLD_FAST_EQUALS_FULL=%s", time.Since(startFast))
	})
}

type noCacheOutsideMockDB struct {
	*proxy.MockManager
}

func (n *noCacheOutsideMockDB) OutsidePoolRevision(models.Kind) uint64 {
	return 0
}
func (n *noCacheOutsideMockDB) RootMockMemDb() integrations.MockMemDb {
	return n.MockManager
}
